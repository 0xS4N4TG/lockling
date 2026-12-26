package engine

// Helpers for the independent adversarial tests of the upload queue
// (adv_*_test.go). They talk to the engine only through its HTTP API and
// look at the queue folder as it is on disk.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
)

// advTimers makes every wait of the uploader short. Call it before the
// engine is made; the old values come back when the test is over, after
// the engine has been ejected.
func advTimers(t *testing.T) {
	t.Helper()
	o := [8]time.Duration{uploadTick, groupQuiet, groupAgain, retryFirst, retryMost, limitFirst, limitMost}
	t.Cleanup(func() {
		uploadTick, groupQuiet, groupAgain, retryFirst, retryMost, limitFirst, limitMost = o[0], o[1], o[2], o[3], o[4], o[5], o[6]
	})
	uploadTick, groupQuiet, groupAgain = 30*time.Millisecond, 300*time.Millisecond, 400*time.Millisecond
	retryFirst, retryMost, limitFirst, limitMost = 200*time.Millisecond, 800*time.Millisecond, 1*time.Second, 2*time.Second
}

type advEnv struct {
	t    *testing.T
	e    *Engine
	c    client
	cfg  Config
	keys Keys
	srv  *httptest.Server
}

// advNew is an engine on a local-folder cloud with a vault, connected.
func advNew(t *testing.T, mod ...func(*Config)) *advEnv {
	t.Helper()
	advTimers(t)
	dir := t.TempDir()
	cfg := Config{
		APIToken:   "0123456789abcdef0123",
		SupportDir: filepath.Join(dir, "support"),
		CacheDir:   filepath.Join(dir, "cache"),
		LocalDir:   filepath.Join(dir, "cloud"),
	}
	for _, m := range mod {
		m(&cfg)
	}
	a := &advEnv{t: t, cfg: cfg}
	a.start()
	if code := a.c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &a.keys); code != 200 {
		t.Fatalf("create vault: %d", code)
	}
	a.connect()
	return a
}

func (a *advEnv) start() {
	a.e = New(a.cfg)
	a.srv = httptest.NewServer(a.e.Handler(func() {}))
	a.t.Cleanup(a.srv.Close)
	a.t.Cleanup(func() { _ = a.e.Eject() })
	a.c = client{a.t, a.srv.URL, a.cfg.APIToken}
	if code := a.c.do("POST", "/session", map[string]string{"token": "{}"}, nil); code != 200 {
		a.t.Fatalf("session: %d", code)
	}
}

func (a *advEnv) connect() {
	a.t.Helper()
	if code := a.c.do("POST", "/drive/connect", map[string]string{"masterKey": a.keys.MasterKey}, nil); code != 200 {
		a.t.Fatalf("connect: %d", code)
	}
}

// reopen ejects the drive and connects it again (an orderly quit and start).
func (a *advEnv) reopen() {
	a.t.Helper()
	if _, err := a.e.eject(50 * time.Millisecond); err != nil {
		a.t.Fatalf("eject: %v", err)
	}
	a.connect()
}

// abandon drops the engine without any orderly close, as a crash would, and
// starts a new one on the same folders. It doesn't stop the old engine's
// goroutines; they are told to stop only when the test ends. What was
// flushed to disk is what the new engine sees.
func (a *advEnv) pause()  { a.c.do("POST", "/uploads/pause", nil, nil) }
func (a *advEnv) resume() { a.c.do("POST", "/uploads/resume", nil, nil) }

func (a *advEnv) status() Status {
	var s Status
	a.c.do("GET", "/status", nil, &s)
	return s
}

func (a *advEnv) queueDir() string { return a.e.queueDir(a.keys.VaultID) }

// qEntry is an entry as it is on disk.
type qEntry struct {
	ID      string
	Path    string
	Name    string
	Size    int64
	SHA256  string
	Base    string
	Cloud   *struct{ Tag string }
	Deleted time.Time
	Dir     string // folder of the entry
}

func (q qEntry) content() ([]byte, error) { return os.ReadFile(filepath.Join(q.Dir, "file", q.Name)) }

// readQueueDir lists what is on disk in a queue folder.
func readQueueDir(dir string) (live, deleted []qEntry) {
	ents, _ := os.ReadDir(dir)
	for _, d := range ents {
		raw, err := os.ReadFile(filepath.Join(dir, d.Name(), "entry.json"))
		if err != nil {
			continue
		}
		var e qEntry
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		e.Dir = filepath.Join(dir, d.Name())
		if e.Deleted.IsZero() {
			live = append(live, e)
		} else {
			deleted = append(deleted, e)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].Path < live[j].Path })
	return
}

func (a *advEnv) queued() (live, deleted []qEntry) { return readQueueDir(a.queueDir()) }

// onDisk finds every file in the queue folder whose bytes are exactly want.
func (a *advEnv) onDisk(want []byte) []string {
	var out []string
	_ = filepath.Walk(a.queueDir(), func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() && fi.Size() == int64(len(want)) && filepath.Base(p) != "entry.json" && filepath.Base(p) != ".entry.json" {
			if b, err := os.ReadFile(p); err == nil && bytes.Equal(b, want) {
				out = append(out, p)
			}
		}
		return nil
	})
	return out
}

func (a *advEnv) raw(method, path string, body io.Reader) (int, []byte) {
	a.t.Helper()
	code, _, b := a.c.raw(method, path, body, nil)
	return code, b
}

func (a *advEnv) put(parent, name string, data []byte) (int, fp.Item) {
	a.t.Helper()
	code, b := a.raw("PUT", "/fp/content?parent="+url.QueryEscape(parent)+"&name="+url.QueryEscape(name), bytes.NewReader(data))
	var out struct{ Item fp.Item }
	_ = json.Unmarshal(b, &out)
	if code != 200 {
		a.t.Logf("PUT %s: %d %s", name, code, strings.TrimSpace(string(b)))
	}
	return code, out.Item
}

func (a *advEnv) mustPut(parent, name string, data []byte) fp.Item {
	a.t.Helper()
	code, it := a.put(parent, name, data)
	if code != 200 {
		a.t.Fatalf("saving %s: %d", name, code)
	}
	return it
}

// edit saves new content over an item; the conflicted copy, if any, comes back.
func (a *advEnv) edit(id, base string, data []byte) (int, fp.Item, *fp.Item) {
	a.t.Helper()
	code, b := a.raw("PUT", "/fp/content?id="+url.QueryEscape(id)+"&base="+url.QueryEscape(base), bytes.NewReader(data))
	var out struct {
		Item     fp.Item
		Conflict *fp.Item
	}
	_ = json.Unmarshal(b, &out)
	return code, out.Item, out.Conflict
}

func (a *advEnv) mkdir(parent, name string) string {
	a.t.Helper()
	code, b := a.raw("POST", "/fp/item", strings.NewReader(fmt.Sprintf(`{"dir":true,"name":%q,"parent":%q}`, name, parent)))
	if code != 200 {
		a.t.Fatalf("mkdir %s: %d %s", name, code, b)
	}
	var it fp.Item
	_ = json.Unmarshal(b, &it)
	return it.ID
}

// mkdirs makes the folders of a path and returns the ID of the last.
func (a *advEnv) mkdirs(p string) string {
	a.t.Helper()
	id := "root"
	cur := ""
	for _, part := range strings.Split(p, "/") {
		if part == "" {
			continue
		}
		cur += part + "/"
		if code, it := a.lookup(strings.TrimSuffix(cur, "/")); code == 200 {
			id = it.ID
			continue
		}
		id = a.mkdir(id, part)
	}
	return id
}

// save puts a file at a path (making its folders) and returns its item.
func (a *advEnv) save(p string, data []byte) fp.Item {
	a.t.Helper()
	dir, name := filepath.Split(p)
	parent := "root"
	if dir != "" {
		parent = a.mkdirs(strings.TrimSuffix(dir, "/"))
	}
	return a.mustPut(parent, name, data)
}

func (a *advEnv) lookup(p string) (int, fp.Item) {
	code, b := a.raw("GET", "/fp/lookup?path="+url.QueryEscape(p), nil)
	var it fp.Item
	if code == 200 {
		_ = json.Unmarshal(b, &it)
	}
	return code, it
}

func (a *advEnv) item(id string) (fp.Item, int) {
	code, b := a.raw("GET", "/fp/item?id="+url.QueryEscape(id), nil)
	var it fp.Item
	if code == 200 {
		_ = json.Unmarshal(b, &it)
	}
	return it, code
}

func (a *advEnv) move(id, parent, name string) int {
	a.t.Helper()
	code, b := a.raw("POST", "/fp/item", strings.NewReader(fmt.Sprintf(`{"id":%q,"name":%q,"parent":%q}`, id, name, parent)))
	if code != 200 {
		a.t.Logf("move %s: %d %s", id, code, strings.TrimSpace(string(b)))
	}
	return code
}

func (a *advEnv) remove(id string) int {
	a.t.Helper()
	code, b := a.raw("POST", "/fp/delete?id="+url.QueryEscape(id), nil)
	if code != 200 {
		a.t.Logf("delete %s: %d %s", id, code, strings.TrimSpace(string(b)))
	}
	return code
}

func (a *advEnv) read(id string) (int, []byte) {
	code, b := a.raw("GET", "/fp/content?id="+url.QueryEscape(id), nil)
	return code, b
}

func (a *advEnv) children(id string) []fp.Item {
	a.t.Helper()
	var all []fp.Item
	page := ""
	for {
		code, b := a.raw("GET", "/fp/children?id="+url.QueryEscape(id)+"&page="+url.QueryEscape(page), nil)
		if code != 200 {
			a.t.Fatalf("children of %s: %d %s", id, code, b)
		}
		var pg struct {
			Items []fp.Item
			Next  string
		}
		_ = json.Unmarshal(b, &pg)
		all = append(all, pg.Items...)
		if pg.Next == "" {
			return all
		}
		page = pg.Next
	}
}

// tree lists the whole drive as Finder would see it: path -> item.
func (a *advEnv) tree() map[string]fp.Item {
	a.t.Helper()
	out := map[string]fp.Item{}
	var walk func(id, prefix string)
	walk = func(id, prefix string) {
		for _, it := range a.children(id) {
			out[prefix+it.Name] = it
			if it.Dir {
				walk(it.ID, prefix+it.Name+"/")
			}
		}
	}
	walk("root", "")
	return out
}

func (a *advEnv) unsent() []fp.Item {
	a.t.Helper()
	code, b := a.raw("GET", "/fp/unsent", nil)
	if code != 200 {
		a.t.Fatalf("unsent: %d %s", code, b)
	}
	var pg struct{ Items []fp.Item }
	_ = json.Unmarshal(b, &pg)
	return pg.Items
}

func (a *advEnv) anchor() string {
	var out struct{ Anchor string }
	a.c.do("GET", "/fp/anchor", nil, &out)
	return out.Anchor
}

// deletedSince lists the IDs that Finder would be told are gone since anchor.
func (a *advEnv) deletedSince(anchor string) []string {
	a.t.Helper()
	var all []string
	for {
		var ch struct {
			Deleted    []string
			Anchor     string
			MoreComing bool
		}
		if code := a.c.do("GET", "/fp/changes?anchor="+url.QueryEscape(anchor), nil, &ch); code != 200 {
			a.t.Fatalf("changes: %d", code)
		}
		all = append(all, ch.Deleted...)
		if !ch.MoreComing {
			return all
		}
		anchor = ch.Anchor
	}
}

func (a *advEnv) waitFor(what string, within time.Duration, cond func() bool) {
	a.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.t.Fatalf("timed out after %v waiting for %s", within, what)
}

// settled says whether nothing waits and the queue folder holds no live entry.
func (a *advEnv) settled() bool {
	st := a.status()
	live, _ := a.queued()
	return st.Connected && st.PendingUploads == 0 && len(live) == 0
}

// cloudData is where the local-folder cloud keeps the encrypted files.
func (a *advEnv) cloudData() string { return filepath.Join(a.cfg.LocalDir, "Sealdrive", "data") }

func (a *advEnv) cloudFiles() []string {
	var out []string
	_ = filepath.Walk(a.cloudData(), func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// cloudPath is the encrypted file of a drive path in the local-folder cloud.
func (a *advEnv) cloudPath(p string) string {
	st, err := a.e.stackOrErr()
	if err != nil {
		a.t.Fatal(err)
	}
	return filepath.Join(a.cloudData(), filepath.FromSlash(st.Cipher.EncryptFileName(p)))
}

// fresh opens the same cloud with a second engine that has no cache and no
// item store, and returns what the cloud holds: the content of every file by
// path.
func (a *advEnv) fresh() map[string][]byte {
	a.t.Helper()
	dir := a.t.TempDir()
	cfg := Config{APIToken: a.cfg.APIToken, SupportDir: filepath.Join(dir, "support"), CacheDir: filepath.Join(dir, "cache"), LocalDir: a.cfg.LocalDir}
	e := New(cfg)
	srv := httptest.NewServer(e.Handler(func() {}))
	defer srv.Close()
	defer func() { _ = e.Eject() }()
	c := client{a.t, srv.URL, cfg.APIToken}
	c.do("POST", "/session", map[string]string{"token": "{}"}, nil)
	if code := c.do("POST", "/vault/unlock", map[string]string{"password": "a good long password"}, nil); code != 200 {
		a.t.Fatalf("fresh unlock: %d", code)
	}
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": a.keys.MasterKey}, nil); code != 200 {
		a.t.Fatalf("fresh connect: %d", code)
	}
	fa := &advEnv{t: a.t, e: e, c: c, cfg: cfg, keys: a.keys}
	out := map[string][]byte{}
	for p, it := range fa.tree() {
		if it.Dir {
			continue
		}
		code, data := fa.read(it.ID)
		if code != 200 {
			a.t.Errorf("fresh read of %s: %d %s", p, code, data)
			continue
		}
		out[p] = data
	}
	return out
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// advBytes is deterministic content.
func advBytes(seed, n int) []byte {
	b := make([]byte, n)
	x := uint32(seed)*2654435761 + 12345
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return b
}

var _ = http.StatusOK
