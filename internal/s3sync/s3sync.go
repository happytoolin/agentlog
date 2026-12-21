// Package s3sync mirrors the local store with an S3-compatible bucket.
//
// Each machine owns its partitions (machine=<id> and machine=<id>.<sandbox>): it uploads
// them and is the only writer of those keys. Pull downloads every other machine's
// partitions. Objects that push deletes (merged by compaction) are first copied to
// .trash/<date>/ in the same bucket.
package s3sync

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spa5k/agentlog/internal/config"
	"github.com/spa5k/agentlog/internal/store"
)

type Client struct {
	s3     *s3.Client
	bucket string
	prefix string
}

func New(ctx context.Context, c *config.Config) (*Client, error) {
	id, secret, err := c.S3Keys()
	if err != nil {
		return nil, err
	}
	region := c.S3.Region
	if region == "" {
		region = "auto"
	}
	opts := []func(*awscfg.LoadOptions) error{awscfg.WithRegion(region)}
	if id != "" && secret != "" {
		opts = append(opts, awscfg.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(id, secret, "")))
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

// List returns every Parquet object under the prefix (excluding .trash/).
func (c *Client) List(ctx context.Context) (map[string]Object, error) {
	out := map[string]Object{}
	p := s3.NewListObjectsV2Paginator(c.s3, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(c.prefix)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, o := range page.Contents {
			k := strings.TrimPrefix(aws.ToString(o.Key), c.prefix)
			if strings.HasPrefix(k, ".trash/") || !strings.HasSuffix(k, ".parquet") {
				continue
			}
			out[k] = Object{Key: k, Size: aws.ToInt64(o.Size)}
		}
	}
	return out, nil
}

// Check verifies the bucket can be listed and written.
func (c *Client) Check(ctx context.Context) error {
	if _, err := c.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: aws.String(c.prefix), MaxKeys: aws.Int32(1)}); err != nil {
		return fmt.Errorf("list s3://%s/%s: %w", c.bucket, c.prefix, err)
	}
	k := c.prefix + ".agentlog-check"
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
		if !keep(machineOf(rel)) {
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

// Push uploads this machine's files that are missing or differ on the bucket, and
// removes this machine's remote files that no longer exist locally.
func (c *Client) Push(ctx context.Context, root, machine string) (Stats, error) {
	local, err := localFiles(root, func(m string) bool { return store.IsOwn(m, machine) })
	if err != nil {
		return Stats{}, err
	}
	remote, err := c.List(ctx)
	if err != nil {
		return Stats{}, err
	}
	var st Stats
	var todo []string
	for k, size := range local {
		if r, ok := remote[k]; !ok || r.Size != size {
			todo = append(todo, k)
		}
	}
	err = parallel(ctx, todo, 8, func(k string) error {
		f, err := os.Open(filepath.Join(root, filepath.FromSlash(k)))
		if err != nil {
			return err
		}
		defer f.Close()
		fi, _ := f.Stat()
		key := c.prefix + k
		if _, err := c.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: &c.bucket, Key: &key, Body: f, ContentLength: aws.Int64(fi.Size())}); err != nil {
			return fmt.Errorf("upload %s: %w", k, err)
		}
		st.add(&st.Uploaded, fi.Size())
		return nil
	})
	if err != nil {
		return st, err
	}
	// Remote files of this machine that compaction merged into another file. Files that are
	// only missing locally (a lost, moved or unmounted store) are kept: pull restores them.
	sup := store.NewSuperseded(root)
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
	return st, nil
}

// Pull downloads the other machines' files that are missing or differ locally, and
// removes local copies of other machines' files that are gone remotely. It also restores
// this machine's own files that are on the bucket but missing locally and were not merged
// by compaction (for example after the store folder was lost).
func (c *Client) Pull(ctx context.Context, root, machine string) (Stats, error) {
	remote, err := c.List(ctx)
	if err != nil {
		return Stats{}, err
	}
	local, err := localFiles(root, func(m string) bool { return !store.IsOwn(m, machine) })
	if err != nil {
		return Stats{}, err
	}
	sup := store.NewSuperseded(root)
	var st Stats
	var todo []string
	for k, r := range remote {
		if store.IsOwn(machineOf(k), machine) {
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(k))); os.IsNotExist(err) && !sup.Has(k) {
				todo = append(todo, k)
				st.Restored++
			}
			continue
		}
		if size, ok := local[k]; !ok || size != r.Size {
			todo = append(todo, k)
		}
	}
	err = parallel(ctx, todo, 8, func(k string) error {
		key := c.prefix + k
		out, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
		if err != nil {
			return fmt.Errorf("download %s: %w", k, err)
		}
		defer out.Body.Close()
		dst := filepath.Join(root, filepath.FromSlash(k))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		tmp := dst + ".tmp"
		f, err := os.Create(tmp)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, out.Body)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
		st.add(&st.Downloaded, n)
		return nil
	})
	if err != nil {
		return st, err
	}
	for k := range local {
		if _, ok := remote[k]; !ok {
			os.Remove(filepath.Join(root, filepath.FromSlash(k)))
			st.Deleted++
		}
	}
	return st, nil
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
