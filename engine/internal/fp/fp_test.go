package fp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

type env struct {
	t     *testing.T
	cloud string
	tree  *Tree
	srv   *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cloud := filepath.Join(dir, "cloud")
	if err := os.MkdirAll(cloud, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.SetCacheDir(filepath.Join(dir, "cache")); err != nil {
		t.Fatal(err)
	}
	f, err := fs.NewFs(ctx, cloud)
	if err != nil {
		t.Fatal(err)
	}
	opt := vfscommon.Opt
	opt.CacheMode = vfscommon.CacheModeFull
	opt.WriteBack = fs.Duration(50 * time.Millisecond)
	opt.DirCacheTime = fs.Duration(time.Minute)
	opt.Init(ctx)
	v := vfs.New(ctx, f, &opt)
	t.Cleanup(func() { v.Shutdown(); v.CleanUp() })
	s, err := OpenStore(filepath.Join(dir, "items.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	tr := NewTree(s, v)
	tr.SetOptions(Options{HostName: "Test Mac"})
	srv := httptest.NewServer(Handler(func() (*Tree, error) { return tr, nil }, nil))
	t.Cleanup(srv.Close)
	return &env{t: t, cloud: cloud, tree: tr, srv: srv}
}

func (e *env) do(method, path string, q url.Values, body io.Reader, hdr map[string]string, out any) (int, http.Header, []byte) {
	e.t.Helper()
	u := e.srv.URL + path
	if q != nil {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return res.StatusCode, res.Header, b
}

func (e *env) writeCloud(p string, data []byte) {
	e.t.Helper()
	full := filepath.Join(e.cloud, filepath.FromSlash(p))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) children(id string) []Item {
	e.t.Helper()
	var all []Item
	pg := ""
	for {
		var p page
		code, _, b := e.do("GET", "/fp/children", url.Values{"id": {id}, "page": {pg}}, nil, nil, &p)
		if code != 200 {
			e.t.Fatalf("children: %d %s", code, b)
		}
		all = append(all, p.Items...)
		if p.Next == "" {
			return all
		}
		pg = p.Next
	}
}

func byName(items []Item, name string) *Item {
	for i := range items {
		if items[i].Name == name {
			return &items[i]
		}
	}
	return nil
}

func TestChildrenPagination(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 450; i++ {
		e.writeCloud(fmt.Sprintf("big/f%03d.txt", i), []byte("x"))
	}
	root := e.children(RootID)
	big := byName(root, "big")
	if big == nil || !big.Dir {
		t.Fatalf("no folder: %+v", root)
	}
	var sizes []int
	seen := map[string]bool{}
	pg := ""
	for {
		var p page
		code, _, b := e.do("GET", "/fp/children", url.Values{"id": {big.ID}, "page": {pg}}, nil, nil, &p)
		if code != 200 {
			t.Fatalf("%d %s", code, b)
		}
		sizes = append(sizes, len(p.Items))
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatalf("%s twice", it.Name)
			}
			seen[it.ID] = true
			if it.Parent != big.ID || it.ContentVersion == "" || it.MetadataVersion == "" {
				t.Fatalf("bad item %+v", it)
			}
		}
		if p.Next == "" {
			break
		}
		pg = p.Next
	}
	if fmt.Sprint(sizes) != "[200 200 50]" || len(seen) != 450 {
		t.Fatalf("pages %v, %d items", sizes, len(seen))
	}
	// The working set has every item.
	var ws []Item
	pg = ""
	for {
		var p page
		e.do("GET", "/fp/workingset", url.Values{"page": {pg}}, nil, nil, &p)
		ws = append(ws, p.Items...)
		if p.Next == "" {
			break
		}
		pg = p.Next
	}
	if len(ws) != 451 {
		t.Fatalf("working set has %d items", len(ws))
	}
}

func TestRenameAndMoveKeepID(t *testing.T) {
	e := newEnv(t)
	e.writeCloud("a/doc.txt", []byte("hello"))
	e.writeCloud("b/keep.txt", []byte("b"))
	root := e.children(RootID)
	a, b := byName(root, "a"), byName(root, "b")
	doc := byName(e.children(a.ID), "doc.txt")

	var out Item
	body, _ := json.Marshal(map[string]any{"id": doc.ID, "name": "renamed.txt"})
	if code, _, msg := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &out); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	if out.ID != doc.ID || out.Name != "renamed.txt" || out.MetadataVersion == doc.MetadataVersion || out.ContentVersion != doc.ContentVersion {
		t.Fatalf("rename: %+v vs %+v", out, doc)
	}
	// Move folder a into b; the file inside keeps its ID and gets a new path.
	body, _ = json.Marshal(map[string]any{"id": a.ID, "parent": b.ID})
	if code, _, msg := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &out); code != 200 {
		t.Fatalf("%d %s", code, msg)
	}
	if out.ID != a.ID || out.Parent != b.ID {
		t.Fatalf("move: %+v", out)
	}
	rec, err := e.tree.S.Get(doc.ID)
	if err != nil || rec.Path != "b/a/renamed.txt" {
		t.Fatalf("path after move: %+v %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(e.cloud, "b", "a", "renamed.txt")); err != nil {
		// writes reach the backend after the write-back delay
		time.Sleep(500 * time.Millisecond)
		if _, err := os.Stat(filepath.Join(e.cloud, "b", "a", "renamed.txt")); err != nil {
			t.Fatal(err)
		}
	}
	// Listing again (as after a restart) keeps every ID.
	if err := e.tree.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	again, err := e.tree.S.ByPath("b/a/renamed.txt")
	if err != nil || again.ID != doc.ID {
		t.Fatalf("after sync: %+v %v", again, err)
	}
	// Moving a folder into itself is refused.
	body, _ = json.Marshal(map[string]any{"id": b.ID, "parent": a.ID})
	if code, _, _ := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, nil); code == 200 {
		t.Fatal("folder moved into itself")
	}
}

func TestRemoteChangeShowsInChanges(t *testing.T) {
	e := newEnv(t)
	e.writeCloud("old.txt", []byte("1"))
	root := e.children(RootID)
	old := byName(root, "old.txt")
	var a struct{ Anchor string }
	e.do("GET", "/fp/anchor", nil, nil, nil, &a)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.tree.Watch(ctx, 100*time.Millisecond, time.Hour, func(err error) { t.Log(err) })

	// Another Mac adds a file, edits one and removes nothing.
	e.writeCloud("new.txt", []byte("from another mac"))
	time.Sleep(1100 * time.Millisecond) // a new modification second
	e.writeCloud("old.txt", []byte("22"))

	deadline := time.Now().Add(10 * time.Second)
	for {
		var ch struct {
			Updated    []Item
			Deleted    []string
			Anchor     string
			MoreComing bool
		}
		code, _, b := e.do("GET", "/fp/changes", url.Values{"anchor": {a.Anchor}}, nil, nil, &ch)
		if code != 200 {
			t.Fatalf("%d %s", code, b)
		}
		n, o := byName(ch.Updated, "new.txt"), byName(ch.Updated, "old.txt")
		if n != nil && o != nil && o.ContentVersion != old.ContentVersion && o.ID == old.ID {
			if ch.Anchor == a.Anchor {
				t.Fatal("anchor didn't move")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("change not seen: %+v", ch)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Removed elsewhere: reported as deleted.
	if err := os.Remove(filepath.Join(e.cloud, "new.txt")); err != nil {
		t.Fatal(err)
	}
	newID := ""
	if r, err := e.tree.S.ByPath("new.txt"); err == nil {
		newID = r.ID
	}
	e.do("GET", "/fp/anchor", nil, nil, nil, &a)
	deadline = time.Now().Add(10 * time.Second)
	for {
		var ch struct{ Deleted []string }
		e.do("GET", "/fp/changes", url.Values{"anchor": {a.Anchor}}, nil, nil, &ch)
		if len(ch.Deleted) == 1 && ch.Deleted[0] == newID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delete not seen: %+v", ch)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAnchorExpired(t *testing.T) {
	e := newEnv(t)
	if code, _, _ := e.do("GET", "/fp/changes", url.Values{"anchor": {"nope.1"}}, nil, nil, nil); code != http.StatusGone {
		t.Fatalf("other epoch: %d", code)
	}
	old := MaxJournal
	MaxJournal = 5
	defer func() { MaxJournal = old }()
	var a struct{ Anchor string }
	e.do("GET", "/fp/anchor", nil, nil, nil, &a)
	for i := 0; i < 10; i++ {
		e.writeCloud(fmt.Sprintf("f%d", i), []byte("x"))
	}
	e.children(RootID)
	if code, _, _ := e.do("GET", "/fp/changes", url.Values{"anchor": {a.Anchor}}, nil, nil, nil); code != http.StatusGone {
		t.Fatalf("trimmed journal: %d", code)
	}
}

func TestChangesPaging(t *testing.T) {
	e := newEnv(t)
	var a struct{ Anchor string }
	e.do("GET", "/fp/anchor", nil, nil, nil, &a)
	for i := 0; i < 250; i++ {
		e.writeCloud(fmt.Sprintf("f%03d", i), []byte("x"))
	}
	e.children(RootID)
	total, anchor := 0, a.Anchor
	for {
		var ch struct {
			Updated    []Item
			Anchor     string
			MoreComing bool
		}
		e.do("GET", "/fp/changes", url.Values{"anchor": {anchor}}, nil, nil, &ch)
		total += len(ch.Updated)
		anchor = ch.Anchor
		if !ch.MoreComing {
			break
		}
	}
	if total != 250 {
		t.Fatalf("%d changes", total)
	}
}

func TestRangeReadsMatch(t *testing.T) {
	e := newEnv(t)
	data := make([]byte, 3*1024*1024+17)
	_, _ = rand.Read(data)
	e.writeCloud("movie.bin", data)
	it := byName(e.children(RootID), "movie.bin")
	q := url.Values{"id": {it.ID}, "version": {it.ContentVersion}}
	code, h, b := e.do("GET", "/fp/content", q, nil, nil, nil)
	if code != 200 || !bytes.Equal(b, data) || h.Get("X-Sealdrive-Content-Version") != it.ContentVersion {
		t.Fatalf("full read: %d, %d bytes", code, len(b))
	}
	for _, c := range []struct {
		rng        string
		start, end int
	}{
		{"bytes=0-0", 0, 0},
		{"bytes=1000-200000", 1000, 200000},
		{"bytes=2097152-", 2097152, len(data) - 1},
		{"bytes=-500", len(data) - 500, len(data) - 1},
		{fmt.Sprintf("bytes=%d-%d", len(data)-10, len(data)+100), len(data) - 10, len(data) - 1},
	} {
		code, h, b := e.do("GET", "/fp/content", q, nil, map[string]string{"Range": c.rng}, nil)
		if code != http.StatusPartialContent || !bytes.Equal(b, data[c.start:c.end+1]) {
			t.Fatalf("%s: %d, %d bytes", c.rng, code, len(b))
		}
		if want := fmt.Sprintf("bytes %d-%d/%d", c.start, c.end, len(data)); h.Get("Content-Range") != want {
			t.Fatalf("%s: Content-Range %q", c.rng, h.Get("Content-Range"))
		}
	}
	if code, _, _ := e.do("GET", "/fp/content", q, nil, map[string]string{"Range": "bytes=99999999-"}, nil); code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("past the end: %d", code)
	}
	q.Set("version", "stale")
	if code, _, _ := e.do("GET", "/fp/content", q, nil, nil, nil); code != http.StatusConflict {
		t.Fatalf("stale version: %d", code)
	}
}

func TestWritesAndConflicts(t *testing.T) {
	e := newEnv(t)
	root := e.children(RootID)
	_ = root
	var made struct{ Item, Conflict *Item }
	code, _, b := e.do("PUT", "/fp/content", url.Values{"parent": {RootID}, "name": {"notes.txt"}}, strings.NewReader("v1"), nil, &made)
	if code != 200 || made.Item == nil || made.Item.Name != "notes.txt" || made.Item.Size != 2 {
		t.Fatalf("create: %d %s", code, b)
	}
	first := *made.Item
	// Same name again: kept as a conflicted copy, never overwritten.
	e.do("PUT", "/fp/content", url.Values{"parent": {RootID}, "name": {"notes.txt"}}, strings.NewReader("other"), nil, &made)
	if made.Item.ID == first.ID || !strings.Contains(made.Item.Name, "conflicted copy, Test Mac") || !strings.HasSuffix(made.Item.Name, ".txt") {
		t.Fatalf("second create: %+v", made.Item)
	}
	// Edit with the right base.
	e.do("PUT", "/fp/content", url.Values{"id": {first.ID}, "base": {first.ContentVersion}}, strings.NewReader("v1"), nil, &made)
	if made.Conflict != nil || made.Item.ID != first.ID || made.Item.ContentVersion == first.ContentVersion {
		t.Fatalf("edit: %+v %+v", made.Item, made.Conflict)
	}
	second := *made.Item
	// Edit based on the old version: the edit becomes a conflicted copy.
	made.Conflict = nil
	e.do("PUT", "/fp/content", url.Values{"id": {first.ID}, "base": {first.ContentVersion}}, strings.NewReader("stale edit"), nil, &made)
	if made.Conflict == nil || made.Item.ContentVersion != second.ContentVersion || !strings.Contains(made.Conflict.Name, "conflicted copy") {
		t.Fatalf("stale edit: %+v %+v", made.Item, made.Conflict)
	}
	_, _, got := e.do("GET", "/fp/content", url.Values{"id": {first.ID}}, nil, nil, nil)
	if string(got) != "v1" {
		t.Fatalf("file overwritten: %q", got)
	}
	// Folders.
	var dir Item
	body, _ := json.Marshal(map[string]any{"parent": RootID, "name": "Photos", "dir": true})
	if code, _, b := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &dir); code != 200 || !dir.Dir {
		t.Fatalf("mkdir: %d %s", code, b)
	}
	var again Item
	e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &again)
	if again.ID != dir.ID {
		t.Fatal("mkdir twice made two folders")
	}
	// Delete.
	var a struct{ Anchor string }
	e.do("GET", "/fp/anchor", nil, nil, nil, &a)
	if code, _, b := e.do("POST", "/fp/delete", url.Values{"id": {first.ID}}, nil, nil, nil); code != 200 {
		t.Fatalf("delete: %d %s", code, b)
	}
	var ch struct{ Deleted []string }
	e.do("GET", "/fp/changes", url.Values{"anchor": {a.Anchor}}, nil, nil, &ch)
	if len(ch.Deleted) != 1 || ch.Deleted[0] != first.ID {
		t.Fatalf("delete not in changes: %+v", ch)
	}
	if code, _, _ := e.do("GET", "/fp/item", url.Values{"id": {first.ID}}, nil, nil, nil); code != 404 {
		t.Fatalf("deleted item: %d", code)
	}
	// Keep Downloaded changes the metadata version.
	var pinned Item
	e.do("POST", "/fp/pin", url.Values{"id": {made.Conflict.ID}, "keep": {"true"}}, nil, nil, &pinned)
	if !pinned.Pinned || pinned.MetadataVersion == made.Conflict.MetadataVersion {
		t.Fatalf("pin: %+v", pinned)
	}
}

// fakeBin is a Drive bin for the test.
type fakeBin struct {
	entries  []BinEntry
	restored []string
	forever  []string
	onRest   func(id string)
}

func (b *fakeBin) Entries(context.Context) ([]BinEntry, error) { return b.entries, nil }
func (b *fakeBin) Restore(_ context.Context, id string) error {
	b.restored = append(b.restored, id)
	if b.onRest != nil {
		b.onRest(id)
	}
	return nil
}
func (b *fakeBin) DeleteForever(_ context.Context, id string) error {
	b.forever = append(b.forever, id)
	return nil
}

func TestMovesMatchedByDriveIDAndBin(t *testing.T) {
	e := newEnv(t)
	// A listing with Drive IDs, as Google Drive gives.
	tree := map[string][]entry{
		"":  {{Name: "x", Dir: true, DriveID: "dx"}, {Name: "y", Dir: true, DriveID: "dy"}},
		"x": {{Name: "a.txt", Size: 1, ModTime: time.Unix(100, 0), DriveID: "da"}},
		"y": {},
	}
	e.tree.listFn = func(_ context.Context, p string) ([]entry, error) {
		l, ok := tree[p]
		if !ok {
			return nil, vfs.ENOENT
		}
		return l, nil
	}
	ctx := context.Background()
	if err := e.tree.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ := e.tree.S.ByPath("x/a.txt")
	// Another Mac moves and renames a.txt into y.
	tree["x"] = nil
	tree["y"] = []entry{{Name: "b.txt", Size: 1, ModTime: time.Unix(100, 0), DriveID: "da"}}
	if err := e.tree.SyncIDs(ctx, e.idOf("x"), e.idOf("y")); err != nil {
		t.Fatal(err)
	}
	b, err := e.tree.S.ByPath("y/b.txt")
	if err != nil || b.ID != a.ID || b.ContentVersion != a.ContentVersion {
		t.Fatalf("move: %+v %v (was %+v)", b, err, a)
	}
	// Listing the old folder alone first still keeps the ID when the
	// new folder is listed in the same batch, in either order.
	tree["y"] = nil
	tree["x"] = []entry{{Name: "a.txt", Size: 1, ModTime: time.Unix(100, 0), DriveID: "da"}}
	if err := e.tree.SyncIDs(ctx, e.idOf("y"), e.idOf("x")); err != nil {
		t.Fatal(err)
	}
	if back, _ := e.tree.S.ByPath("x/a.txt"); back == nil || back.ID != a.ID {
		t.Fatalf("move back: %+v", back)
	}

	// The bin: deleting moves to the Drive bin, which shows in Trash.
	bin := &fakeBin{}
	e.tree.SetOptions(Options{Bin: bin, HostName: "Test Mac"})
	tree["x"] = nil
	bin.entries = []BinEntry{{DriveID: "da", Name: "a.txt", Size: 1, Trashed: time.Unix(200, 0)}, {DriveID: "dz", Name: "a.txt", Trashed: time.Unix(300, 0)}}
	if err := e.tree.SyncIDs(ctx, e.idOf("x")); err != nil {
		t.Fatal(err)
	}
	trash := e.children(TrashID)
	if len(trash) != 2 {
		t.Fatalf("trash: %+v", trash)
	}
	// Restore from Finder's Trash: Drive puts it back, the ID stays.
	bin.onRest = func(id string) {
		tree["x"] = []entry{{Name: "a.txt", Size: 1, ModTime: time.Unix(100, 0), DriveID: id}}
		bin.entries = bin.entries[1:]
	}
	restoredID := ""
	for _, it := range trash {
		if it.Trashed != nil && it.Trashed.Unix() == 200 {
			restoredID = it.ID
		}
	}
	body, _ := json.Marshal(map[string]any{"id": restoredID, "parent": e.idOf("x")})
	var out Item
	if code, _, msg := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &out); code != 200 {
		t.Fatalf("restore: %d %s", code, msg)
	}
	if out.ID != restoredID || out.Parent != e.idOf("x") || len(bin.restored) != 1 || bin.restored[0] != "da" {
		t.Fatalf("restore: %+v %v", out, bin.restored)
	}
	// Deleting from the bin is for good.
	trash = e.children(TrashID)
	if len(trash) != 1 {
		t.Fatalf("trash after restore: %+v", trash)
	}
	if code, _, msg := e.do("POST", "/fp/delete", url.Values{"id": {trash[0].ID}}, nil, nil, nil); code != 200 || len(bin.forever) != 1 || bin.forever[0] != "dz" {
		t.Fatalf("delete forever: %d %s %v", code, msg, bin.forever)
	}
}

// idBin is a bin that has no object IDs of its own: it gives an item an ID
// when the item is deleted, and says where a restored item went.
type idBin struct {
	fakeBin
	placed map[string]string
}

func (b *idBin) RestoredPath(id string) (string, bool) { p, ok := b.placed[id]; return p, ok }

// An item sent to a bin that makes its IDs at delete time keeps its ID in
// Finder's Trash, and again when it is put back.
func TestBinWithoutObjectIDsKeepsTheItemID(t *testing.T) {
	e := newEnv(t)
	e.writeCloud("x/a.txt", []byte("hello"))
	ctx := context.Background()
	if err := e.tree.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := e.tree.S.ByPath("x/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	bin := &idBin{placed: map[string]string{}}
	e.tree.SetOptions(Options{Bin: bin, HostName: "Test Mac", SyncBinAfterTrash: true})

	// The engine's delete makes the bin entry; Finder's item list follows.
	deleted := time.Unix(500, 0)
	bin.entries = []BinEntry{{DriveID: "t1", Name: "a.txt", Size: 5, Trashed: deleted, Origin: "x/a.txt"}}
	if errs := e.tree.TrashMany(ctx, []string{a.ID}); len(errs) != 0 {
		t.Fatalf("trash: %v", errs)
	}
	trash := e.children(TrashID)
	if len(trash) != 1 || trash[0].ID != a.ID || trash[0].Name != "a.txt" || trash[0].Trashed == nil || trash[0].Trashed.Unix() != 500 {
		t.Fatalf("Finder trash: %+v", trash)
	}
	if rec, err := e.tree.S.ByDriveID("t1"); err != nil || rec.ID != a.ID {
		t.Fatalf("bin ID not bound to the record: %+v %v", rec, err)
	}
	// Someone else's deleted item has no record here and gets a new one.
	bin.entries = append(bin.entries, BinEntry{DriveID: "t2", Name: "b.txt", Trashed: time.Unix(600, 0), Origin: "x/b.txt"})
	if err := e.tree.SyncBin(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(e.children(TrashID)); n != 2 {
		t.Fatalf("trash: %d items", n)
	}

	// Put Back: the item returns to x with the same ID, even though the
	// listing alone has nothing to match it by.
	bin.onRest = func(id string) {
		e.writeCloud("x/a.txt", []byte("hello"))
		bin.placed[id] = "x/a.txt"
		bin.entries = bin.entries[1:]
	}
	body, _ := json.Marshal(map[string]any{"id": a.ID, "parent": e.idOf("x")})
	var out Item
	if code, _, msg := e.do("POST", "/fp/item", nil, bytes.NewReader(body), nil, &out); code != 200 {
		t.Fatalf("put back: %d %s", code, msg)
	}
	if out.ID != a.ID || out.Parent != e.idOf("x") || out.Name != "a.txt" {
		t.Fatalf("put back: %+v", out)
	}
	if back, err := e.tree.S.ByPath("x/a.txt"); err != nil || back.ID != a.ID {
		t.Fatalf("path index: %+v %v", back, err)
	}
	if n := len(e.children(TrashID)); n != 1 {
		t.Fatalf("trash after put back: %d items", n)
	}
}

func (e *env) idOf(p string) string {
	e.t.Helper()
	r, err := e.tree.S.ByPath(p)
	if err != nil {
		e.t.Fatalf("%s: %v", p, err)
	}
	return r.ID
}

func TestLookupListsTheWay(t *testing.T) {
	e := newEnv(t)
	e.writeCloud("a/b/c.txt", []byte("hello"))
	var it Item
	code, _, body := e.do("GET", "/fp/lookup", url.Values{"path": {"a/b/c.txt"}}, nil, nil, &it)
	if code != 200 || it.Name != "c.txt" || it.Dir {
		t.Fatalf("lookup: %d %s", code, body)
	}
	if code, _, _ := e.do("GET", "/fp/lookup", url.Values{"path": {"a/nope"}}, nil, nil, nil); code != 404 {
		t.Fatalf("missing path: %d", code)
	}
	var root Item
	if code, _, _ := e.do("GET", "/fp/lookup", url.Values{"path": {""}}, nil, nil, &root); code != 200 || root.ID != RootID {
		t.Fatalf("root: %d %+v", code, root)
	}
}

// A sync lists Drive without holding the tree lock, so a slow listing
// (a big drive, a slow network) doesn't stall Finder's saves, and a file
// saved while the listing runs isn't removed when the listing is applied.
func TestSlowSyncDoesNotBlockOrUndoWrites(t *testing.T) {
	e := newEnv(t)
	e.children(RootID)
	release := make(chan struct{})
	listing := make(chan struct{})
	var once sync.Once
	real := e.tree.list
	e.tree.listFn = func(ctx context.Context, p string) ([]entry, error) {
		out, err := real(ctx, p) // taken before the save below
		held := false
		once.Do(func() { held = true })
		if held { // only the sync's first listing is held open
			listing <- struct{}{}
			<-release
		}
		return out, err
	}
	done := make(chan error, 1)
	go func() { done <- e.tree.SyncAll(context.Background()) }()
	<-listing

	start := time.Now()
	var made struct{ Item *Item }
	code, _, b := e.do("PUT", "/fp/content", url.Values{"parent": {RootID}, "name": {"mid-sync.txt"}}, strings.NewReader("saved during a sync"), nil, &made)
	if code != 200 || made.Item == nil {
		t.Fatalf("save during sync: %d %s", code, b)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("save waited %v behind a slow listing", d)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if byName(e.children(RootID), "mid-sync.txt") == nil {
		t.Fatal("file saved during the sync was removed by the stale listing")
	}
}

// Drive can still list a file for a moment after it was deleted here (the
// Drive delete runs after the local one). A sync in that window must not
// bring the file back.
func TestDeletedItemNotResurrectedBySlowDrive(t *testing.T) {
	e := newEnv(t)
	var made struct{ Item *Item }
	if code, _, b := e.do("PUT", "/fp/content", url.Values{"parent": {RootID}, "name": {"gone.txt"}}, strings.NewReader("bye"), nil, &made); code != 200 {
		t.Fatalf("create: %d %s", code, b)
	}
	stale := entry{Name: "gone.txt", Size: 3, ModTime: time.Now()}
	real := e.tree.list
	e.tree.listFn = func(ctx context.Context, p string) ([]entry, error) {
		out, err := real(ctx, p)
		if p == "" && byEntry(out, "gone.txt") == nil {
			out = append(out, stale) // Drive hasn't caught up yet
		}
		return out, err
	}
	if code, _, b := e.do("POST", "/fp/delete", url.Values{"id": {made.Item.ID}}, nil, nil, nil); code != 200 {
		t.Fatalf("delete: %d %s", code, b)
	}
	if err := e.tree.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if byName(e.children(RootID), "gone.txt") != nil {
		t.Fatal("deleted file came back from a lagging Drive listing")
	}
	// Creating a new file with the same name afterwards is real.
	if code, _, b := e.do("PUT", "/fp/content", url.Values{"parent": {RootID}, "name": {"gone.txt"}}, strings.NewReader("new"), nil, nil); code != 200 {
		t.Fatalf("re-create: %d %s", code, b)
	}
	if byName(e.children(RootID), "gone.txt") == nil {
		t.Fatal("a new file at a just-deleted name was hidden")
	}
}

func byEntry(es []entry, name string) *entry {
	for i := range es {
		if es[i].Name == name {
			return &es[i]
		}
	}
	return nil
}

// Renew moves a file's content version and nothing else, tells the system
// about it, and leaves the content readable under the new version.
func TestRenewMovesOnlyTheContentVersion(t *testing.T) {
	e := newEnv(t)
	data := []byte("same bytes before and after")
	e.writeCloud("movie.bin", data)
	e.writeCloud("other.bin", data)
	items := e.children(RootID)
	it, other := byName(items, "movie.bin"), byName(items, "other.bin")
	anchor := e.tree.S.Anchor()
	n, err := e.tree.Renew([]string{it.ID, "no-such-id", RootID})
	if err != nil || n != 1 {
		t.Fatalf("renewed %d: %v", n, err)
	}
	items = e.children(RootID)
	now := byName(items, "movie.bin")
	if now.ContentVersion == it.ContentVersion || now.ID != it.ID || now.Size != it.Size || !now.ModTime.Equal(it.ModTime) {
		t.Fatalf("before %+v, after %+v", it, now)
	}
	if o := byName(items, "other.bin"); o.ContentVersion != other.ContentVersion {
		t.Fatal("a file that wasn't named changed too")
	}
	up, _, _, _, err := e.tree.S.ChangesSince(anchor, 10)
	if err != nil || len(up) != 1 || up[0].ID != it.ID {
		t.Fatalf("changes: %v %v", up, err)
	}
	q := url.Values{"id": {it.ID}, "version": {now.ContentVersion}}
	if code, _, b := e.do("GET", "/fp/content", q, nil, nil, nil); code != 200 || !bytes.Equal(b, data) {
		t.Fatalf("read after renew: %d", code)
	}
}
