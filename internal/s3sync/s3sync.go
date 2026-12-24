// Package s3sync mirrors the local store with an S3-compatible bucket.
//
// Each machine owns its partitions (machine=<id> and machine=<id>.<sandbox>): it uploads
// them and is the only writer of those keys. Pull downloads every other machine's
// partitions. Objects that push deletes (replaced by compaction or redaction) are first
// copied to .trash/<date>/ in the same bucket.
//
// Replacing files is not atomic, so push works folder by folder in a fixed order: the new
// files, then the folder's .superseded list, and after that the old files go to the trash.
// Pull ignores files named in that list, so a machine that pulls in the middle does not
// keep both the old and the new copy of the same rows.
package s3sync

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/store"
)

type Client struct {
	s3     *s3.Client
	bucket string
	prefix string
	// BeforeRestore, if set, runs before Pull brings back files of this machine. These can be
	// older than the last redaction or purge.
	BeforeRestore func() error
}

func New(ctx context.Context, c *config.Config) (*Client, error) {
	if c.S3.Endpoint != "" {
		u, err := url.Parse(c.S3.Endpoint)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("invalid S3 endpoint")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback() || c.S3.AllowHTTP)) {
			return nil, errors.New("use HTTPS for S3 or explicitly allow unencrypted HTTP with s3.allow_http")
		}
	}
	keys, err := c.S3Keys()
	if err != nil {
		return nil, err
	}
	region := c.S3.Region
	if region == "" {
		region = "auto"
	}
	// Without a limit, a server that takes requests and never answers would hold the lock for good.
	client := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) { t.ResponseHeaderTimeout = 2 * time.Minute })
	opts := []func(*awscfg.LoadOptions) error{awscfg.WithRegion(region), awscfg.WithHTTPClient(client)}
	if keys.ID != "" {
		opts = append(opts, awscfg.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(keys.ID, keys.Secret, keys.Token)))
	}
	ac, err := awscfg.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	cl := s3.NewFromConfig(ac, func(o *s3.Options) {
		if c.S3.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.S3.Endpoint)
		}
		o.UsePathStyle = c.S3.PathStyle
		// R2 and most S3-compatible stores reject the newer default checksum headers.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})
	p := strings.Trim(c.S3.Prefix, "/")
	if p != "" {
		p += "/"
	}
	return &Client{s3: cl, bucket: c.S3.Bucket, prefix: p}, nil
}

// Object is a remote file: key relative to the prefix, and its size.
type Object struct {
	Key  string
	Size int64
}

// Accept only the layout agentlog writes, even in a shared bucket.
var partitionKey = regexp.MustCompile(`^agent=[a-zA-Z0-9_-]+/machine=[a-z0-9-]+(?:\.[^/\\:\x00-\x1f]+)?/month=(?:[0-9]{4}-(?:0[1-9]|1[0-2])|unknown)/(?:\.superseded|(?:part|compact)-[a-zA-Z0-9_.-]+\.parquet)$`)
var deletionMachine = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")

// list returns the Parquet objects, and the size of each folder's .superseded list.
func (c *Client) list(ctx context.Context) (map[string]Object, map[string]int64, error) {
	out, lists := map[string]Object{}, map[string]int64{}
	p := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(c.prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range page.Contents {
			k := strings.TrimPrefix(aws.ToString(o.Key), c.prefix)
			switch {
			case !partitionKey.MatchString(k):
			case strings.HasSuffix(k, ".parquet"):
				out[k] = Object{Key: k, Size: aws.ToInt64(o.Size)}
			case path.Base(k) == store.SupersededFile:
				lists[path.Dir(k)] = aws.ToInt64(o.Size)
			}
		}
	}
	return out, lists, nil
}

// replaced returns the files that the .superseded lists of these folders name.
func (c *Client) replaced(ctx context.Context, dirs []string) (map[string]bool, error) {
	var mu sync.Mutex
	out := map[string]bool{}
	return out, parallel(ctx, dirs, 8, func(dir string) error {
		key := c.prefix + dir + "/" + store.SupersededFile
		o, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
		if err != nil {
			return fmt.Errorf("download %s: %w", key, err)
		}
		defer o.Body.Close()
		b, err := io.ReadAll(o.Body)
		mu.Lock()
		defer mu.Unlock()
		for _, n := range strings.Fields(string(b)) {
			out[dir+"/"+n] = true
		}
		return err
	})
}

// Check verifies the bucket can be listed and written.
func (c *Client) Check(ctx context.Context) error {
	if _, err := c.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(c.prefix), MaxKeys: aws.Int32(1)}); err != nil {
		return fmt.Errorf("list s3://%s/%s: %w", c.bucket, c.prefix, err)
	}
	k := c.prefix + ".agentlog-check-" + rand.Text()
	if _, err := c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: &c.bucket, Key: &k, Body: strings.NewReader(time.Now().UTC().String())}); err != nil {
		return fmt.Errorf("write s3://%s/%s: %w", c.bucket, k, err)
	}
	_, err := c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: &k})
	return err
}

// localFiles maps store-relative keys (forward slashes) to sizes, filtered by keep.
func localFiles(root string, keep func(machine string) bool) (map[string]int64, error) {
	out := map[string]int64{}
	matches, _ := filepath.Glob(filepath.Join(root, "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, m := range matches {
		rel, _ := filepath.Rel(root, m)
		rel = filepath.ToSlash(rel)
		if !partitionKey.MatchString(rel) || !keep(machineOf(rel)) {
			continue
		}
		fi, err := os.Stat(m)
		if err != nil {
			return nil, err
		}
		out[rel] = fi.Size()
	}
	return out, nil
}

func machineOf(key string) string {
	parts := strings.Split(key, "/")
	if len(parts) < 2 {
		return ""
	}
	return strings.TrimPrefix(parts[1], "machine=")
}

// Stats counts what a sync did.
type Stats struct{ Uploaded, Downloaded, Deleted, Restored, Bytes int64 }

// Push uploads this machine's files that are missing on the bucket, and moves this machine's
// remote files that compaction or redaction replaced to the trash. A store file never changes, so
// if the bucket has it with another size, one of them is damaged: push reports it and keeps both.
func (c *Client) Push(ctx context.Context, root, machine string) (Stats, error) {
	local, err := localFiles(root, func(m string) bool { return store.IsOwn(m, machine) })
	if err != nil {
		return Stats{}, err
	}
	remote, lists, err := c.list(ctx)
	if err != nil {
		return Stats{}, err
	}
	sup := store.NewSuperseded(root, func(k string) bool { _, ok := remote[k]; return ok })
	var st Stats
	var todo []string
	left := map[string]int{} // uploads left per folder
	dirs := map[string]bool{}
	var damaged []error
	for k, size := range local {
		dirs[path.Dir(k)] = true
		if r, ok := remote[k]; !ok {
			todo = append(todo, k)
			left[path.Dir(k)]++
		} else if r.Size != size {
			damaged = append(damaged, fmt.Errorf("%s has %d bytes here and %d in the bucket, so one is damaged. Remove that one and sync again", k, size, r.Size))
		}
	}
	for d := range dirs {
		if err := sup.Correct(d); err != nil {
			return st, err
		}
	}
	// Folder by folder, so that each .superseded list follows its new files closely.
	sort.Strings(todo)
	pushList := func(dir string) error {
		k := dir + "/" + store.SupersededFile
		fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(k)))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		// The list only grows, so an equal size means it is already there.
		if size, ok := lists[dir]; ok && size == fi.Size() {
			return nil
		}
		_, err = c.upload(ctx, root, k)
		return err
	}
	var lmu sync.Mutex
	err = parallel(ctx, todo, 8, func(k string) error {
		n, err := c.upload(ctx, root, k)
		if err != nil {
			return err
		}
		st.add(&st.Uploaded, n)
		dir := path.Dir(k)
		lmu.Lock()
		left[dir]--
		last := left[dir] == 0
		lmu.Unlock()
		if last {
			return pushList(dir)
		}
		return nil
	})
	if err != nil {
		return st, err
	}
	var quiet []string // folders without new files, whose list may still be missing
	for d := range dirs {
		if _, ok := left[d]; !ok {
			quiet = append(quiet, d)
		}
	}
	if err := parallel(ctx, quiet, 8, pushList); err != nil {
		return st, err
	}
	// Remote files of this machine that compaction merged into another file. Files that are
	// only missing locally (a lost, moved or unmounted store) are kept: pull restores them.
	trash := c.prefix + ".trash/" + time.Now().UTC().Format("2006-01-02") + "/"
	for k := range remote {
		if _, ok := local[k]; ok || !store.IsOwn(machineOf(k), machine) || !sup.Has(k) {
			continue
		}
		src := c.bucket + "/" + c.prefix + k
		dst := trash + k
		if _, err := c.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: &c.bucket, Key: &dst, CopySource: aws.String(pathEscape(src))}); err != nil {
			return st, fmt.Errorf("trash %s: %w", k, err)
		}
		key := c.prefix + k
		if _, err := c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: &key}); err != nil {
			return st, err
		}
		st.Deleted++
	}
	return st, errors.Join(damaged...)
}

func (c *Client) upload(ctx context.Context, root, k string) (int64, error) {
	f, err := os.OpenInRoot(root, filepath.FromSlash(k))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	key := c.prefix + k
	if _, err := c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: &c.bucket, Key: &key, Body: f, ContentLength: aws.Int64(fi.Size()), Metadata: map[string]string{"agentlog-sha256": fmt.Sprintf("%x", h.Sum(nil))}}); err != nil {
		return 0, fmt.Errorf("upload %s: %w", k, err)
	}
	return fi.Size(), nil
}

// Pull downloads the other machines' files that are missing or differ locally. It removes a local
// copy only if the list of its owner says that it was replaced and the new file is here: that a
// file is missing in the bucket is not enough, because the copy may then be the last one. Pull
// also restores this machine's own files that are on the bucket but missing locally and were not
// merged by compaction (for example after the store folder was lost).
func (c *Client) Pull(ctx context.Context, root, machine string) (Stats, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return Stats{}, err
	}
	archive, err := os.OpenRoot(root)
	if err != nil {
		return Stats{}, err
	}
	defer archive.Close()
	remote, lists, err := c.list(ctx)
	if err != nil {
		return Stats{}, err
	}
	own := func(k string) bool { return store.IsOwn(machineOf(k), machine) }
	local, err := localFiles(root, func(string) bool { return true })
	if err != nil {
		return Stats{}, err
	}
	differ := map[string]bool{} // folders
	for k, r := range remote {
		if size, ok := local[k]; !ok || !own(k) && size != r.Size {
			differ[path.Dir(k)] = true
		}
	}
	for k := range local {
		if _, ok := remote[k]; !ok && !own(k) {
			differ[path.Dir(k)] = true
		}
	}
	var read []string
	for d := range differ {
		if _, ok := lists[d]; ok {
			read = append(read, d)
		}
	}
	replaced, err := c.replaced(ctx, read)
	if err != nil {
		return Stats{}, err
	}
	if len(read) > 0 {
		// Push uploads a new file before the list that names the old ones. So a listing made after
		// reading the lists has every file that replaced another.
		if remote, _, err = c.list(ctx); err != nil {
			return Stats{}, err
		}
	}
	sup := store.NewSuperseded(root, func(k string) bool { _, ok := remote[k]; return ok })
	var st Stats
	var todo []string
	complete := map[string]bool{} // folders with every file that is not replaced
	for k, r := range remote {
		if replaced[k] {
			continue
		}
		if own(k) {
			if _, err := archive.Stat(filepath.FromSlash(k)); err != nil && !os.IsNotExist(err) {
				return st, err
			} else if os.IsNotExist(err) && !sup.Has(k) {
				todo = append(todo, k)
				st.Restored++
			}
			continue
		}
		complete[path.Dir(k)] = true
		if size, ok := local[k]; !ok || size != r.Size {
			todo = append(todo, k)
		}
	}
	if st.Restored > 0 && c.BeforeRestore != nil {
		if err := c.BeforeRestore(); err != nil {
			return Stats{}, err
		}
	}
	err = parallel(ctx, todo, 8, func(k string) error {
		key := c.prefix + k
		out, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
		var gone *types.NoSuchKey
		if errors.As(err, &gone) { // replaced since the listing: the next pull gets the new file
			mu.Lock()
			complete[path.Dir(k)] = false
			mu.Unlock()
			return nil
		}
		if err != nil {
			return fmt.Errorf("download %s: %w", k, err)
		}
		defer out.Body.Close()
		dst := filepath.FromSlash(k)
		if err := archive.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		tmp := dst + "." + rand.Text() + ".tmp"
		f, err := archive.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer archive.Remove(tmp)
		h := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(out.Body, remote[k].Size+1))
		if want := out.Metadata["agentlog-sha256"]; err == nil && want != "" && fmt.Sprintf("%x", h.Sum(nil)) != want {
			err = fmt.Errorf("checksum mismatch for %s. Existing file preserved", k)
		}
		if err == nil && n != remote[k].Size {
			err = fmt.Errorf("size mismatch for %s. Retry sync", k)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if err := archive.Rename(tmp, dst); err != nil {
			return err
		}
		st.add(&st.Downloaded, n)
		return nil
	})
	if err != nil {
		return st, err
	}
	for k := range local {
		if !own(k) && replaced[k] && complete[path.Dir(k)] {
			if err := archive.Remove(filepath.FromSlash(k)); err != nil {
				return st, err
			}
			st.Deleted++
		}
	}
	return st, nil
}

// SyncDeletions shares the lists of deleted sessions: it downloads the other machines'
// lists and uploads this machine's own. Lines of the own list that exist only in the
// bucket (after the store folder was lost) are added back.
func (c *Client) SyncDeletions(ctx context.Context, root, machine string) error {
	remote := map[string]int64{}
	base := c.prefix + deletions.Dir + "/"
	p := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(base)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			name := strings.TrimPrefix(aws.ToString(o.Key), base)
			if m, ok := strings.CutSuffix(name, ".jsonl"); ok && deletionMachine.MatchString(m) {
				remote[m] = aws.ToInt64(o.Size)
			}
		}
	}
	read := func(m string) ([]byte, error) {
		key := base + m + ".jsonl"
		o, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", key, err)
		}
		defer o.Body.Close()
		return io.ReadAll(o.Body)
	}
	for m, size := range remote {
		p := deletions.File(root, m)
		if fi, err := os.Stat(p); err == nil && fi.Size() == size {
			continue // lists only grow
		}
		b, err := read(m)
		if err != nil {
			return err
		}
		if m == machine {
			own, err := os.ReadFile(p)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			have := map[string]bool{}
			for _, l := range strings.Split(string(own), "\n") {
				have[l] = true
			}
			var add strings.Builder
			for _, l := range strings.Split(string(b), "\n") {
				if l != "" && !have[l] {
					add.WriteString(l + "\n")
				}
			}
			if err := deletions.AppendRaw(root, machine, []byte(add.String())); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
			return err
		}
		if err := os.Rename(p+".tmp", p); err != nil {
			return err
		}
	}
	fi, err := os.Stat(deletions.File(root, machine))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if size, ok := remote[machine]; ok && size == fi.Size() {
		return nil
	}
	_, err = c.upload(ctx, root, deletions.Dir+"/"+machine+".jsonl")
	return err
}

var mu sync.Mutex

func (s *Stats) add(counter *int64, bytes int64) {
	mu.Lock()
	*counter++
	s.Bytes += bytes
	mu.Unlock()
}

func parallel(ctx context.Context, items []string, n int, fn func(string) error) error {
	ch := make(chan string)
	errc := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range ch {
				if err := fn(k); err != nil {
					errc <- err
					return
				}
			}
		}()
	}
	var err error
loop:
	for _, k := range items {
		select {
		case ch <- k:
		case err = <-errc:
			break loop
		case <-ctx.Done():
			err = ctx.Err()
			break loop
		}
	}
	close(ch)
	wg.Wait()
	close(errc)
	if err == nil {
		err = <-errc
	}
	return err
}

// pathEscape escapes each segment of bucket/key for the CopySource header.
func pathEscape(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// TrashDay is one day's folder in .trash/: the files push replaced that day.
type TrashDay struct {
	Date    string `json:"date"`
	Objects int    `json:"objects"`
	Bytes   int64  `json:"bytes"`
}

func (c *Client) trashKeys(ctx context.Context) (map[string][]string, map[string]int64, error) {
	keys, sizes := map[string][]string{}, map[string]int64{}
	base := c.prefix + ".trash/"
	p := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(base)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			day, _, _ := strings.Cut(strings.TrimPrefix(k, base), "/")
			keys[day] = append(keys[day], k)
			sizes[day] += aws.ToInt64(o.Size)
		}
	}
	return keys, sizes, nil
}

// Trash lists the trash folders, oldest first.
func (c *Client) Trash(ctx context.Context) ([]TrashDay, error) {
	keys, sizes, err := c.trashKeys(ctx)
	if err != nil {
		return nil, err
	}
	var out []TrashDay
	for d, ks := range keys {
		out = append(out, TrashDay{Date: d, Objects: len(ks), Bytes: sizes[d]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

// EmptyTrash deletes the trash folders dated before `before` (YYYY-MM-DD), or all of
// them when before is empty. Trash is shared by every machine of the bucket.
func (c *Client) EmptyTrash(ctx context.Context, before string) (int, int64, error) {
	keys, sizes, err := c.trashKeys(ctx)
	if err != nil {
		return 0, 0, err
	}
	var todo []string
	var bytes int64
	for d, ks := range keys {
		if before == "" || d < before {
			todo = append(todo, ks...)
			bytes += sizes[d]
		}
	}
	err = parallel(ctx, todo, 8, func(k string) error {
		_, err := c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: aws.String(k)})
		return err
	})
	return len(todo), bytes, err
}

// OpenObject streams an owned archive object for an explicit integrity audit.
func (c *Client) OpenObject(ctx context.Context, rel string) (io.ReadCloser, error) {
	if !partitionKey.MatchString(rel) {
		return nil, fmt.Errorf("invalid archive object %q", rel)
	}
	o, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: aws.String(c.prefix + rel)})
	if err != nil {
		return nil, err
	}
	return o.Body, nil
}
