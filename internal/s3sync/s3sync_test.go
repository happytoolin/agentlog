package s3sync

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/store"
)

// fakeS3 is an in-memory bucket with the calls s3sync makes. Listings have two keys per
// page, so pagination is always used.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]string
	log     []string // "PUT key", "COPY key", "DELETE key" in order
	// hook runs before each request without the lock held; true means it answered.
	hook func(w http.ResponseWriter, method, key string) bool
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/")
	if f.hook != nil && f.hook(w, r.Method, key) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == "GET" && key == "":
		f.list(w, r.URL.Query())
	case r.Method == "GET":
		body, ok := f.objects[key]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>gone</Message></Error>`)
			return
		}
		io.WriteString(w, body)
	case r.Method == "PUT" && r.Header.Get("X-Amz-Copy-Source") != "":
		src, _ := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
		body, ok := f.objects[strings.TrimPrefix(strings.TrimPrefix(src, "/"), "bucket/")]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		f.objects[key] = body
		f.log = append(f.log, "COPY "+key)
		io.WriteString(w, `<CopyObjectResult><ETag>"x"</ETag></CopyObjectResult>`)
	case r.Method == "PUT":
		b, _ := io.ReadAll(r.Body)
		f.objects[key] = string(b)
		f.log = append(f.log, "PUT "+key)
	case r.Method == "DELETE":
		delete(f.objects, key)
		f.log = append(f.log, "DELETE "+key)
		w.WriteHeader(204)
	default:
		w.WriteHeader(501)
	}
}

func (f *fakeS3) list(w http.ResponseWriter, q url.Values) {
	type item struct {
		Key  string
		Size int
	}
	var res struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		IsTruncated           bool
		NextContinuationToken string `xml:",omitempty"`
		Contents              []item
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, q.Get("prefix")) && k > q.Get("continuation-token") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > 2 {
		keys = keys[:2]
		res.IsTruncated, res.NextContinuationToken = true, keys[1]
	}
	for _, k := range keys {
		res.Contents = append(res.Contents, item{k, len(f.objects[k])})
	}
	xml.NewEncoder(w).Encode(res)
}

const dirA = "agent=claude/machine=a/month=2026-01/"

func setup(t *testing.T) (*fakeS3, *Client) {
	t.Helper()
	f := &fakeS3{objects: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := &config.Config{S3: config.S3{Enabled: true, Endpoint: srv.URL, Region: "auto", Bucket: "bucket",
		Prefix: "p", PathStyle: true, AccessKeyID: "id", SecretAccessKey: "secret"}}
	cl, err := New(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return f, cl
}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// replace does what compaction does: old files out, a new one in, the old names listed.
func replace(t *testing.T, root, dir, out string, old ...string) {
	t.Helper()
	write(t, root, dir+out, "new "+out)
	write(t, root, dir+store.SupersededFile, strings.Join(old, "\n")+"\n")
	for _, o := range old {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(dir+o))); err != nil {
			t.Fatal(err)
		}
	}
}

func files(t *testing.T, root string) string {
	t.Helper()
	m, err := localFiles(root, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func push(t *testing.T, c *Client, root, m string) Stats {
	t.Helper()
	st, err := c.Push(context.Background(), root, m)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func pull(t *testing.T, c *Client, root, m string) Stats {
	t.Helper()
	st, err := c.Pull(context.Background(), root, m)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestPushPullRoundTrip(t *testing.T) {
	f, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	write(t, a, "agent=claude/machine=a.box/month=2026-01/part-1.parquet", "sandbox")
	write(t, a, "agent=claude/machine=b/month=2026-01/part-1.parquet", "not mine")
	if st := push(t, c, a, "a"); st.Uploaded != 3 || st.Deleted != 0 {
		t.Fatalf("push: %+v", st)
	}
	if _, ok := f.objects["p/agent=claude/machine=b/month=2026-01/part-1.parquet"]; ok {
		t.Error("push uploaded another machine's file")
	}
	if st := push(t, c, a, "a"); st.Uploaded != 0 {
		t.Errorf("second push uploaded again: %+v", st)
	}
	if st := pull(t, c, b, "b"); st.Downloaded != 3 {
		t.Fatalf("pull: %+v", st)
	}
	got, _ := os.ReadFile(filepath.Join(b, filepath.FromSlash(dirA+"part-2.parquet")))
	if string(got) != "two" {
		t.Errorf("content %q", got)
	}
	if st := pull(t, c, b, "b"); st.Downloaded+st.Deleted != 0 {
		t.Errorf("second pull did something: %+v", st)
	}
}

func TestPushKeepsFilesLostLocally(t *testing.T) {
	f, c := setup(t)
	a := t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	push(t, c, a, "a")
	lost := t.TempDir() // the store folder is gone
	if st := push(t, c, lost, "a"); st.Deleted != 0 {
		t.Fatalf("push deleted remote files after a local loss: %+v", st)
	}
	if len(f.objects) != 2 {
		t.Fatalf("remote: %v", f.objects)
	}
	if st := pull(t, c, lost, "a"); st.Restored != 2 || files(t, lost) != files(t, a) {
		t.Errorf("restore: %+v, have %s", st, files(t, lost))
	}
}

func TestPushOrderAndTrash(t *testing.T) {
	f, c := setup(t)
	a := t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	push(t, c, a, "a")
	replace(t, a, dirA, "compact-1.parquet", "part-1.parquet", "part-2.parquet")
	f.log = nil
	if st := push(t, c, a, "a"); st.Uploaded != 1 || st.Deleted != 2 {
		t.Fatalf("push: %+v", st)
	}
	if len(f.log) != 6 || f.log[0] != "PUT p/"+dirA+"compact-1.parquet" || f.log[1] != "PUT p/"+dirA+store.SupersededFile {
		t.Errorf("want the new file, then the list, then the trash; got %q", f.log)
	}
	days, err := c.Trash(context.Background())
	if err != nil || len(days) != 1 || days[0].Objects != 2 {
		t.Fatalf("trash: %v %v", days, err)
	}
	ctx := context.Background()
	if n, _, err := c.EmptyTrash(ctx, days[0].Date); err != nil || n != 0 {
		t.Errorf("empty --before the same day deleted %d, %v", n, err)
	}
	if n, _, err := c.EmptyTrash(ctx, ""); err != nil || n != 2 {
		t.Errorf("empty: %d %v", n, err)
	}
	if left, _, err := c.list(ctx); err != nil || len(left) != 1 {
		t.Errorf("live files after emptying the trash: %v %v", left, err)
	}
}

// One machine pulls while the other has uploaded the new file and its list but has not
// removed the old files yet.
func TestPullDuringReplace(t *testing.T) {
	f, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	replace(t, a, dirA, "compact-1.parquet", "part-1.parquet", "part-2.parquet")
	f.hook = func(w http.ResponseWriter, method, key string) bool {
		if method == "DELETE" || strings.Contains(key, ".trash/") {
			w.WriteHeader(403) // push stops before the trash step
			return true
		}
		return false
	}
	if _, err := c.Push(context.Background(), a, "a"); err == nil {
		t.Fatal("push should have failed at the trash step")
	}
	f.hook = nil
	if st := pull(t, c, b, "b"); st.Downloaded != 1 || st.Deleted != 2 {
		t.Errorf("pull: %+v", st)
	}
	if got := files(t, b); got != dirA+"compact-1.parquet" {
		t.Errorf("have %s, want only the new file", got)
	}
	// A new machine must not download the old files either, and the next push finishes.
	fresh := t.TempDir()
	pull(t, c, fresh, "z")
	if got := files(t, fresh); got != dirA+"compact-1.parquet" {
		t.Errorf("new machine has %s", got)
	}
	if st := push(t, c, a, "a"); st.Deleted != 2 {
		t.Errorf("next push: %+v", st)
	}
}

// The replacement finishes between pull's listing and its read of the list: the old files
// must not be left out without the new one.
func TestPullListsAgain(t *testing.T) {
	f, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	write(t, a, dirA+store.SupersededFile, "part-0.parquet\n")
	push(t, c, a, "a")
	var once sync.Once
	f.hook = func(_ http.ResponseWriter, method, key string) bool {
		if method == "GET" && strings.HasSuffix(key, store.SupersededFile) {
			once.Do(func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.objects["p/"+dirA+"compact-1.parquet"] = "new"
				f.objects["p/"+dirA+store.SupersededFile] = "part-0.parquet\npart-1.parquet\npart-2.parquet\n"
			})
		}
		return false
	}
	pull(t, c, b, "b")
	if got := files(t, b); got != dirA+"compact-1.parquet" {
		t.Errorf("have %q, want the new file", got)
	}
}

// The owner merges again during a pull: the new file is gone before it is here, so the old one stays.
func TestPullSkipsVanishedObject(t *testing.T) {
	f, c := setup(t)
	b := t.TempDir()
	write(t, b, dirA+"part-1.parquet", "old")
	f.objects["p/"+dirA+"compact-1.parquet"] = "new"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\n"
	f.hook = func(_ http.ResponseWriter, method, key string) bool {
		if method == "GET" && strings.HasSuffix(key, "compact-1.parquet") {
			f.mu.Lock()
			delete(f.objects, key)
			f.mu.Unlock()
		}
		return false
	}
	if st := pull(t, c, b, "b"); st.Downloaded+st.Deleted != 0 || files(t, b) != dirA+"part-1.parquet" {
		t.Errorf("pull: %+v, have %q", st, files(t, b))
	}
}

// The bucket is emptied, or another one is set. What this machine has of the others may be the
// last copy.
func TestPullKeepsFilesOfAnEmptyBucket(t *testing.T) {
	f, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	clear(f.objects)
	if st := pull(t, c, b, "b"); st.Deleted != 0 || files(t, b) != files(t, a) {
		t.Errorf("pull: %+v, have %q", st, files(t, b))
	}
}

func TestPushKeepsTheBucketCopyOfADamagedFile(t *testing.T) {
	f, c := setup(t)
	a := t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	push(t, c, a, "a")
	write(t, a, dirA+"part-1.parquet", "")
	write(t, a, dirA+"part-2.parquet", "two")
	if _, err := c.Push(t.Context(), a, "a"); err == nil || f.objects["p/"+dirA+"part-1.parquet"] != "one" || f.objects["p/"+dirA+"part-2.parquet"] != "two" {
		t.Errorf("%v; bucket: %v", err, f.objects)
	}
}

func TestSyncDeletionsSharesLists(t *testing.T) {
	f, cl := setup(t)
	ctx := context.Background()
	a, b := t.TempDir(), t.TempDir()
	sync := func(root, m string) {
		t.Helper()
		if err := cl.SyncDeletions(ctx, root, m); err != nil {
			t.Fatal(err)
		}
	}
	list := func(root, m string) string { x, _ := os.ReadFile(deletions.File(root, m)); return string(x) }
	deletions.AppendRaw(a, "a", []byte("one\n"))
	sync(a, "a")
	sync(b, "b")
	if list(b, "a") != "one\n" {
		t.Fatalf("b has %q; bucket %v", list(b, "a"), f.objects)
	}
	deletions.AppendRaw(a, "a", []byte("two\n"))
	sync(a, "a")
	sync(b, "b")
	if list(b, "a") != "one\ntwo\n" {
		t.Fatalf("b has %q", list(b, "a"))
	}
	// Machine a loses its store and deletes something: nothing is forgotten.
	a = t.TempDir()
	deletions.AppendRaw(a, "a", []byte("three\n"))
	sync(a, "a")
	sync(b, "b")
	if got := list(b, "a"); got != "three\none\ntwo\n" {
		t.Fatalf("after loss b has %q", got)
	}
}

func TestPullChecksSizeAndLayout(t *testing.T) {
	f, c := setup(t)
	root := t.TempDir()
	k := dirA + "part-1.parquet"
	write(t, root, k, "good")
	f.objects["p/"+k] = "longer"
	f.objects["p/unrelated.parquet"] = "x"
	f.hook = func(w http.ResponseWriter, method, key string) bool {
		if method == "GET" && key == "p/"+k {
			io.WriteString(w, "bad")
			return true
		}
		return false
	}
	if _, err := c.Pull(context.Background(), root, "b"); err == nil {
		t.Fatal("accepted incomplete download")
	}
	b, _ := os.ReadFile(filepath.Join(root, k))
	if string(b) != "good" {
		t.Fatal("overwrote original")
	}
	if _, err := os.Stat(filepath.Join(root, "unrelated.parquet")); !os.IsNotExist(err) {
		t.Fatal("downloaded unrelated object")
	}
}
