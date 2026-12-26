package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

func (m *mac) pauseUp(t *testing.T)  { t.Helper(); m.c.raw("POST", "/uploads/pause", nil, nil) }
func (m *mac) resumeUp(t *testing.T) { t.Helper(); m.c.raw("POST", "/uploads/resume", nil, nil) }

// leaks lists cloud objects that hold the marker bytes or whose name shows a
// private name, outside the folder that is meant to be plain.
func leaks(raw map[string][]byte, marker []byte, names ...string) []string {
	var out []string
	for n, b := range raw {
		if bytes.Contains(b, marker) {
			out = append(out, "content@"+n)
		}
		for _, nm := range names {
			if strings.Contains(n, nm) {
				out = append(out, "name@"+n)
			}
		}
	}
	return out
}

// BUG 1: a private file deleted before it uploaded (kept in the upload
// queue's bin) is put back under the path "Not Encrypted/..." after the
// switch was turned on; it then uploads without encryption.
func TestBreakPlainQueuedBinRestoreLeaks(t *testing.T) {
	for _, p := range []string{"drive", "r2"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			secret := append([]byte("TOP-SECRET-MARKER-"), random(5000)...)
			a.pauseUp(t)
			save(t, a.e, "Not Encrypted/secret-diary.txt", secret) // switch is off: private
			if err := a.e.Delete("Not Encrypted/secret-diary.txt"); err != nil {
				t.Fatal(err)
			}
			if err := a.e.Delete("Not Encrypted"); err != nil {
				t.Logf("delete folder: %v", err)
			}
			code, _, b := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": true}), nil)
			t.Logf("switch on: %d %s", code, b)
			if code != 200 {
				t.Skip("refused, nothing to prove")
			}
			items, err := a.e.Trash(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			id := ""
			for _, it := range items {
				if it.Name == "secret-diary.txt" {
					id = it.ID
				}
			}
			if id == "" {
				t.Fatalf("not in the bin: %+v", items)
			}
			if err := a.e.RestoreDeleted(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			a.resumeUp(t)
			a.idle(t, 60*time.Second)
			raw := rawCloud(t, a)
			if l := leaks(raw, secret[:32], "secret-diary"); len(l) > 0 {
				t.Errorf("PRIVATE FILE STORED UNENCRYPTED: %v", l)
			}
		})
	}
}

func (m *mac) trashID(t *testing.T, name string) string {
	t.Helper()
	items, err := m.e.Trash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Name == name {
			return it.ID
		}
	}
	return ""
}

// The other way: deleted from the plain folder, switch turned off, restored.
func TestBreakPlainBinRestoreWhileOff(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			body := append([]byte("PUBLIC-"), random(3000)...)
			save(t, a.e, "Not Encrypted/pub.txt", body)
			a.idle(t, 60*time.Second)
			if err := a.e.Delete("Not Encrypted/pub.txt"); err != nil {
				t.Fatal(err)
			}
			a.plain(t, false)
			id := a.trashID(t, "pub.txt")
			t.Logf("in bin while off: %v", id != "")
			if id == "" {
				return
			}
			if err := a.e.RestoreDeleted(context.Background(), id); err != nil {
				t.Logf("restore: %v", err)
				return
			}
			a.idle(t, 60*time.Second)
			t.Logf("drive after restore while off: %q", a.paths(t))
			if got, err := load(a.e, "Not Encrypted/pub.txt"); err != nil || !bytes.Equal(got, body) {
				t.Errorf("restored file isn't readable while off: %d bytes err=%v (restore said OK)", len(got), err)
			}
			a.plain(t, true)
			t.Logf("drive after switch on: %q", a.paths(t))
		})
	}
}

// ---- moves in and out ----------------------------------------------------

type treeFile struct {
	rel  string
	body []byte
}

func makeTree(t *testing.T, a *mac, root string, n int, marker string) []treeFile {
	t.Helper()
	var out []treeFile
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("d%d/e%d/f%03d.bin", i%4, i%3, i)
		size := 100 + i*37
		if i%17 == 0 {
			size = 0
		}
		if i == 5 {
			size = 1_500_000
		}
		body := append([]byte(marker), random(size)...)
		if size == 0 {
			body = nil
		}
		out = append(out, treeFile{rel, body})
		save(t, a.e, root+"/"+rel, body)
	}
	for _, d := range []string{"empty1", "d0/emptyIn", "d1/e1/x/y/z"} {
		makeEmptyDir(t, a, root+"/"+d)
	}
	return out
}

func makeEmptyDir(t *testing.T, a *mac, p string) {
	t.Helper()
	tr := a.tree(t)
	ctx := context.Background()
	parent := ""
	cur := ""
	for _, part := range strings.Split(p, "/") {
		cur = path.Join(cur, part)
		r, err := tr.Lookup(ctx, cur)
		if err != nil {
			pid := fp.RootID
			if parent != "" {
				pr, _ := tr.Lookup(ctx, parent)
				pid = pr.ID
			}
			if r, err = tr.MakeDir(ctx, pid, part); err != nil {
				t.Fatal(err)
			}
		}
		_ = r
		parent = cur
	}
}

func checkTree(t *testing.T, a *mac, root string, files []treeFile, emptyDirs []string) {
	t.Helper()
	for _, f := range files {
		got, err := load(a.e, root+"/"+f.rel)
		if err != nil || !bytes.Equal(got, f.body) {
			t.Errorf("%s/%s: %d bytes (want %d), %v", root, f.rel, len(got), len(f.body), err)
		}
	}
	for _, d := range emptyDirs {
		if _, err := a.tree(t).Lookup(context.Background(), root+"/"+d); err != nil {
			t.Errorf("empty folder %s/%s is gone: %v", root, d, err)
		}
	}
}

var emptyDirs = []string{"empty1", "d0/emptyIn", "d1/e1/x/y/z"}

func TestBreakPlainMoveBigNestedBothWays(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			marker := "PRIVATE-MARKER-0123456789abcdef-"
			files := makeTree(t, a, "Secret", 60, marker)
			a.idle(t, 120*time.Second)
			start := time.Now()
			if err := a.moveTo(t, "Secret", "Not Encrypted", "Moved"); err != nil {
				t.Fatalf("move in: %v", err)
			}
			t.Logf("move in took %v", time.Since(start).Round(time.Millisecond))
			checkTree(t, a, "Not Encrypted/Moved", files, emptyDirs)
			a.idle(t, 120*time.Second)
			raw := rawCloud(t, a)
			plainN := 0
			for n := range raw {
				if strings.HasPrefix(n, "Not Encrypted/") {
					plainN++
				}
			}
			t.Logf("plain objects after move in: %d (of %d files)", plainN, len(files))
			checkTree(t, a, "Not Encrypted/Moved", files, emptyDirs)
			if _, err := a.tree(t).Lookup(context.Background(), "Secret"); err == nil {
				t.Errorf("Secret is still there after the move")
			}
			// and back out
			start = time.Now()
			if err := a.moveTo(t, "Not Encrypted/Moved", "", "Back"); err != nil {
				t.Fatalf("move out: %v", err)
			}
			t.Logf("move out took %v", time.Since(start).Round(time.Millisecond))
			checkTree(t, a, "Back", files, emptyDirs)
			a.idle(t, 120*time.Second)
			checkTree(t, a, "Back", files, emptyDirs)
			if err := a.tree(t).SyncBin(context.Background()); err != nil {
				t.Fatal(err)
			}
			checkTree(t, a, "Back", files, emptyDirs)
			raw = rawCloud(t, a)
			live := 0
			for n, b := range raw {
				if strings.HasPrefix(n, "Not Encrypted/") && len(b) > 0 {
					live++
				}
			}
			t.Logf("live plain objects after moving everything out: %d", live)
			// everything back in the same step as the item store sees it
			if got := strings.Count(a.paths(t), "|") + 1; got != len(files) {
				t.Errorf("the drive lists %d files, want %d", got, len(files))
			}
			// a second Mac cold
			_ = a.e.man.Flush(context.Background())
			b := open(&a.keys)
			for i := 0; i < 50 && b.paths(t) == ""; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			b.plain(t, true)
			checkTree(t, b, "Back", files, emptyDirs)
			if t.Failed() {
				return
			}
		})
	}
}

// Files that haven't uploaded yet when they move: nothing may be uploaded in
// the wrong form, nothing lost, and the switch can't be flipped under them.
func TestBreakPlainMoveWhileWaiting(t *testing.T) {
	for _, p := range []string{"r2", "drive"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			priv, pub := "PRIVATE-MARK-aaaaaaaaaaaaaaaa-", "PUBLIC-MARK-bbbbbbbbbbbbbbbbb-"
			a.pauseUp(t)
			privFiles := makeTree(t, a, "Secret", 20, priv)
			pubFiles := makeTree(t, a, "Not Encrypted/Pub", 20, pub)
			// part of Secret uploaded earlier: save one, let it go... (all paused here)
			if err := a.moveTo(t, "Secret", "Not Encrypted", "In"); err != nil {
				t.Fatalf("in: %v", err)
			}
			if err := a.moveTo(t, "Not Encrypted/Pub", "", "Out"); err != nil {
				t.Fatalf("out: %v", err)
			}
			// the switch can't go off with plain files waiting
			if code, _, _ := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": false}), nil); code == 200 {
				t.Errorf("switch went off while files of the plain folder wait")
			}
			a.resumeUp(t)
			a.idle(t, 120*time.Second)
			checkTree(t, a, "Not Encrypted/In", privFiles, emptyDirs)
			checkTree(t, a, "Out", pubFiles, emptyDirs)
			raw := rawCloud(t, a)
			for n, b := range raw {
				if bytes.Contains(b, []byte(pub)) {
					t.Errorf("moved-out content %q is in the clear at %q", pub, n)
				}
				if strings.HasPrefix(n, "Not Encrypted/") && !bytes.Contains(b, []byte(priv)) && len(b) > 0 {
					t.Errorf("plain object without private marker %q", n)
				}
			}
			cnt := 0
			for n, b := range raw {
				if bytes.Contains(b, []byte(priv)) {
					cnt++
					if !strings.HasPrefix(n, "Not Encrypted/In/") {
						t.Errorf("private content in the clear outside the folder: %q", n)
					}
				}
			}
			t.Logf("plain objects with the moved-in content: %d of %d", cnt, len(privFiles))
		})
	}
}

// Edits to files and new files while their folder moves across.
func TestBreakPlainEditsDuringMove(t *testing.T) {
	for _, p := range []string{"r2", "drive"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			files := makeTree(t, a, "Secret", 40, "EDITDURING-")
			a.idle(t, 120*time.Second)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var mu sync.Mutex
			latest := map[string][]byte{}
			errs := map[string]error{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					f := files[(i*7)%len(files)]
					body := append([]byte("EDIT-"+fmt.Sprint(i)+"-"), random(300)...)
					// Finder keeps writing to wherever the file is.
					for _, root := range []string{"Secret", "Not Encrypted/Moved"} {
						tr := a.tree(t)
						r, err := tr.Lookup(context.Background(), root+"/"+f.rel)
						if err != nil {
							continue
						}
						_, _, err = tr.WriteContent(context.Background(), r.ID, "", bytes.NewReader(body), int64(len(body)), time.Now())
						mu.Lock()
						if err == nil {
							latest[f.rel] = body
						} else {
							errs[f.rel] = err
						}
						mu.Unlock()
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
			}()
			time.Sleep(50 * time.Millisecond)
			err := a.moveTo(t, "Secret", "Not Encrypted", "Moved")
			time.Sleep(100 * time.Millisecond)
			close(stop)
			wg.Wait()
			if err != nil {
				t.Fatalf("move: %v", err)
			}
			a.idle(t, 120*time.Second)
			lost := 0
			for rel, want := range latest {
				got, err := load(a.e, "Not Encrypted/Moved/"+rel)
				if err != nil || !bytes.Equal(got, want) {
					// maybe a conflict copy holds it
					lost++
					t.Logf("%s: acknowledged edit %q not at the new path (%d bytes, %v)", rel, want[:8], len(got), err)
				}
			}
			t.Logf("edits acknowledged: %d files; write errors: %d; not found at new path: %d", len(latest), len(errs), lost)
			t.Logf("drive now: %s", a.paths(t))
		})
	}
}

// flaky wraps the fake provider behind wire: it refuses requests picked by rule.
type flaky struct {
	next http.Handler
	rule atomic.Value // func(r *http.Request) bool
	hits atomic.Int64
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if fn, _ := f.rule.Load().(func(*http.Request) bool); fn != nil && fn(r) {
		f.hits.Add(1)
		io.Copy(io.Discard, r.Body)
		http.Error(w, `<Error><Code>AccessDenied</Code><Message>injected</Message></Error>`, 403)
		return
	}
	f.next.ServeHTTP(w, r)
}

func injectR2(n *wire) *flaky {
	f := &flaky{next: n.next}
	n.next = f
	return f
}

func TestBreakPlainMoveCloudErrorsPartway(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "r2")
	a := open(nil)
	f := injectR2(n)
	a.plain(t, true)
	files := makeTree(t, a, "Secret", 30, "PRIV-")
	a.idle(t, 120*time.Second)
	a.e.stack.VFS.FlushDirCache()
	// 1. GETs fail after 10 succeed: the carry fails
	var gets atomic.Int64
	f.rule.Store(func(r *http.Request) bool {
		return r.Method == "GET" && !strings.Contains(r.URL.RawQuery, "list-type") && gets.Add(1) > 10
	})
	err := a.moveTo(t, "Secret", "Not Encrypted", "Moved")
	t.Logf("move with failing downloads: %v (blocked requests %d)", err, f.hits.Load())
	f.rule.Store((func(*http.Request) bool)(nil))
	if err == nil {
		t.Errorf("a move whose downloads fail reported success")
	}
	checkTree(t, a, "Secret", files, emptyDirs)
	if _, e2 := a.tree(t).Lookup(context.Background(), "Not Encrypted/Moved"); e2 == nil {
		t.Logf("partial target exists after a failed move: %s", a.paths(t))
	}
	if a.e.up.q.Count() != 0 {
		t.Errorf("queue has %d entries after a move that failed before it began", a.e.up.q.Count())
	}
	// 2. downloads fine, removal of the old copy fails
	f.hits.Store(0)
	f.rule.Store(func(r *http.Request) bool {
		return r.Method == "DELETE" || (r.Method == "PUT" && r.Header.Get("X-Amz-Copy-Source") != "")
	})
	err = a.moveTo(t, "Secret", "Not Encrypted", "Moved2")
	t.Logf("move with failing bin: %v (blocked requests %d)", err, f.hits.Load())
	f.rule.Store((func(*http.Request) bool)(nil))
	a.idle(t, 120*time.Second)
	p := a.paths(t)
	t.Logf("drive after: %d entries; under Secret: %d; under Moved2: %d", strings.Count(p, "|")+1, strings.Count(p, "Secret/"), strings.Count(p, "Moved2/"))
	checkTree(t, a, "Not Encrypted/Moved2", files, emptyDirs)
	if err == nil && strings.Contains(p, "Secret/") && !strings.Contains(a.e.Status().LastError, "old copy") {
		t.Errorf("move reported success, but the private originals are still in the drive (%d files)", strings.Count(p, "Secret/"))
	}
	// the stranded data: is the old copy readable and is anything private exposed twice?
	raw := rawCloud(t, a)
	enc, plain := 0, 0
	for k, b := range raw {
		if strings.HasPrefix(k, "Not Encrypted/") && bytes.Contains(b, []byte("PRIV-")) {
			plain++
		} else if !strings.HasPrefix(k, "Not Encrypted/") {
			enc++
		}
	}
	t.Logf("cloud: %d plain, %d encrypted objects", plain, enc)
}

// Moving OUT of the plain folder to hide something again, while the cloud
// refuses to delete: the move says it worked, the clear copy stays.
func TestBreakPlainMoveOutLeavesClearCopyOnDeleteError(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "r2")
	a := open(nil)
	f := injectR2(n)
	a.plain(t, true)
	files := makeTree(t, a, "Not Encrypted/Pics", 10, "WAS-PUBLIC-NOW-WANTED-PRIVATE-")
	a.idle(t, 120*time.Second)
	f.rule.Store(func(r *http.Request) bool {
		return r.Method == "DELETE" || (r.Method == "PUT" && r.Header.Get("X-Amz-Copy-Source") != "")
	})
	err := a.moveTo(t, "Not Encrypted/Pics", "", "Hidden")
	f.rule.Store((func(*http.Request) bool)(nil))
	a.idle(t, 120*time.Second)
	t.Logf("move out said: %v", err)
	checkTree(t, a, "Hidden", files, nil)
	left := 0
	for k, b := range rawCloud(t, a) {
		if strings.HasPrefix(k, "Not Encrypted/") && bytes.Contains(b, []byte("WAS-PUBLIC")) {
			left++
		}
	}
	p := a.paths(t)
	t.Logf("clear copies still in the cloud: %d; drive still lists %d under Not Encrypted", left, strings.Count(p, "Not Encrypted/"))
	if err == nil && left > 0 && !strings.Contains(a.e.Status().LastError, "readable copy") {
		t.Errorf("move out reported success but %d files are still stored in the clear (and %d listed in Not Encrypted)", left, strings.Count(p, "Not Encrypted/"))
	}
}

// With the switch on, every spelling of the folder's name that isn't exactly
// it is a private folder (or refused). Nothing private may be stored in the
// clear, and no clear folder may be named after a private one.
func TestBreakPlainNameVariants(t *testing.T) {
	for _, p := range []string{"r2", "drive"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			variants := []string{"not encrypted", "NOT ENCRYPTED", "Not encrypted", "Not Encrypted ", " Not Encrypted", "Not\u00a0Encrypted", "Not Encrypted.", "Not  Encrypted", "Not%20Encrypted", "Not Encrypted\u200b", "Ｎot Encrypted"}
			ok := map[string]bool{}
			for i, v := range variants {
				body := append([]byte(fmt.Sprintf("VARIANT-SECRET-%02d-", i)), random(500)...)
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Logf("%q panicked: %v", v, r)
						}
					}()
					tr := a.tree(t)
					d, err := tr.MakeDir(context.Background(), "root", v)
					if err != nil {
						t.Logf("variant %q: mkdir refused: %v", v, err)
						return
					}
					if _, err := tr.CreateFile(context.Background(), d.ID, "s.txt", bytes.NewReader(body), int64(len(body)), time.Now()); err != nil {
						t.Logf("variant %q: save refused: %v", v, err)
						return
					}
					ok[v] = true
				}()
			}
			a.idle(t, 120*time.Second)
			raw := rawCloud(t, a)
			for n, b := range raw {
				if bytes.Contains(b, []byte("VARIANT-SECRET")) {
					t.Errorf("private variant content stored in the clear at %q", n)
				}
				if strings.HasPrefix(n, "Not Encrypted") || strings.Contains(n, "s.txt") {
					t.Errorf("clear name in the cloud: %q", n)
				}
			}
			t.Logf("variants that worked: %d of %d; drive lists: %s", len(ok), len(variants), a.paths(t))
			for v := range ok {
				if got, err := load(a.e, v+"/s.txt"); err != nil || !bytes.HasPrefix(got, []byte("VARIANT-SECRET")) {
					t.Errorf("variant %q not readable back: %v", v, err)
				}
			}
			// and with the switch off then on again, are they still there?
			a.plain(t, false)
			p1 := a.paths(t)
			a.plain(t, true)
			t.Logf("after off: %d entries; after on: %d entries", strings.Count(p1, "|")+1, strings.Count(a.paths(t), "|")+1)
		})
	}
}

// A second Mac (switch off) holds a private folder of that name when this
// Mac turns the switch on.
func TestBreakPlainTwoMacsPrivateFolderOfSameName(t *testing.T) {
	for _, p := range []string{"r2", "drive"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			b := open(&a.keys)
			secret := append([]byte("B-PRIVATE-SECRET-"), random(2000)...)
			save(t, b.e, "Not Encrypted/diary.txt", secret) // off on B: private
			b.idle(t, 60*time.Second)
			_ = b.e.man.Flush(context.Background())
			for i := 0; i < 50 && a.paths(t) == ""; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			t.Logf("A sees: %q", a.paths(t))
			code, _, body := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": true}), nil)
			t.Logf("A switch on: %d %.80s", code, body)
			// A now saves into the plain folder; B keeps editing its private one.
			pub := append([]byte("A-PUBLIC-"), random(1000)...)
			if code == 200 {
				save(t, a.e, "Not Encrypted/pub.txt", pub)
			}
			save(t, b.e, "Not Encrypted/diary2.txt", append([]byte("B-PRIVATE-SECRET-2-"), random(100)...))
			a.idle(t, 60*time.Second)
			b.idle(t, 60*time.Second)
			for n, bb := range rawCloud(t, a) {
				if bytes.Contains(bb, []byte("B-PRIVATE-SECRET")) {
					t.Errorf("Mac B's private content is in the clear at %q", n)
				}
			}
			_ = a.tree(t).SyncAll(context.Background())
			t.Logf("A drive: %q", a.paths(t))
			t.Logf("B drive: %q", b.paths(t))
			// integrity on both
			time.Sleep(time.Second)
			for _, m := range []*mac{a, b} {
				st := m.e.Status()
				if st.Integrity != nil && len(st.Integrity.Problems) > 0 {
					t.Errorf("integrity problems: %+v", st.Integrity.Problems)
				}
			}
		})
	}
}

// Big, empty, odd-named, edited and conflicting files in the plain folder.
func TestBreakPlainBigEditConflict(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			b := open(&a.keys)
			a.plain(t, true)
			b.plain(t, true)
			big := random(21 << 20)
			save(t, a.e, "Not Encrypted/big file.bin", big)
			save(t, a.e, "Not Encrypted/zero", nil)
			save(t, a.e, "Not Encrypted/ünï cödé 😀/deep/x y.txt", []byte("odd"))
			a.idle(t, 180*time.Second)
			raw := rawCloud(t, a)
			if !bytes.Equal(raw["Not Encrypted/big file.bin"], big) {
				t.Errorf("big plain file not stored as is (%d bytes)", len(raw["Not Encrypted/big file.bin"]))
			}
			// edit larger then smaller
			big2 := random(3 << 20)
			save(t, a.e, "Not Encrypted/big file.bin", big2)
			a.idle(t, 180*time.Second)
			raw = rawCloud(t, a)
			if !bytes.Equal(raw["Not Encrypted/big file.bin"], big2) {
				t.Errorf("edited plain file not stored as is")
			}
			// two Macs edit the same plain file from the same base
			_ = a.e.man.Flush(context.Background())
			for i := 0; i < 60 && !strings.Contains(b.paths(t), "big file.bin"); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			bodyA, bodyB := append([]byte("EDIT-A-"), random(4000)...), append([]byte("EDIT-B-"), random(4001)...)
			a.pauseUp(t)
			b.pauseUp(t)
			save(t, a.e, "Not Encrypted/big file.bin", bodyA)
			save(t, b.e, "Not Encrypted/big file.bin", bodyB)
			a.resumeUp(t)
			a.idle(t, 120*time.Second)
			b.resumeUp(t)
			b.idle(t, 120*time.Second)
			raw = rawCloud(t, a)
			var haveA, haveB bool
			for n, bb := range raw {
				if bytes.HasPrefix(bb, []byte("EDIT-A-")) {
					haveA = true
					t.Logf("A's edit at %q", n)
				}
				if bytes.HasPrefix(bb, []byte("EDIT-B-")) {
					haveB = true
					t.Logf("B's edit at %q", n)
				}
			}
			if !haveA || !haveB {
				t.Errorf("an edit was lost: A %v B %v", haveA, haveB)
			}
			st := a.e.Status()
			if st.Integrity != nil && len(st.Integrity.Problems) > 0 {
				t.Errorf("integrity: %+v", st.Integrity.Problems)
			}
		})
	}
}

// Integrity: files of the plain folder are edited, added and removed in the
// cloud by someone else, with the switch on and off, on two Macs. None of it
// may raise an alarm about the encrypted files, or block reading them.
func TestBreakPlainIntegrityFalseAlarms(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			b := open(&a.keys)
			a.plain(t, true)
			priv := append([]byte("PRIV-"), random(3000)...)
			save(t, a.e, "Docs/private.txt", priv)
			save(t, a.e, "Not Encrypted/pub.txt", []byte("public v1"))
			a.idle(t, 60*time.Second)
			_ = a.e.man.Flush(context.Background())
			// someone edits, adds and removes plain files directly in the cloud
			ctx := context.Background()
			raw := a.e.stack.Gate.UnWrap()
			put := func(name string, body []byte) {
				info := &rawInfo{name: name, size: int64(len(body)), mod: time.Now(), f: raw}
				if _, err := raw.Put(ctx, bytes.NewReader(body), info); err != nil {
					t.Fatalf("raw put %s: %v", name, err)
				}
			}
			put("Not Encrypted/pub.txt", []byte("public v2 edited in the cloud!"))
			put("Not Encrypted/added-by-hand.txt", []byte("hi"))
			put("Not Encrypted/sub/also.txt", []byte("nested"))
			a.e.fpResyncAll()
			time.Sleep(time.Second)
			for _, m := range []*mac{a, b} {
				_ = m.tree(t).SyncAll(ctx)
			}
			for name, m := range map[string]*mac{"A": a, "B": b} {
				if name == "B" {
					m.plain(t, true)
				}
				got, err := load(m.e, "Not Encrypted/pub.txt")
				t.Logf("%s reads pub.txt: %q %v", name, got, err)
				if err != nil || string(got) != "public v2 edited in the cloud!" {
					t.Errorf("%s: edit made in the cloud isn't seen: %q %v", name, got, err)
				}
				if g, err := load(m.e, "Docs/private.txt"); err != nil || !bytes.Equal(g, priv) {
					t.Errorf("%s: private file unreadable after plain edits: %v", name, err)
				}
			}
			// off on A, then everything again
			a.plain(t, false)
			for name, m := range map[string]*mac{"A": a, "B": b} {
				if g, err := load(m.e, "Docs/private.txt"); err != nil || !bytes.Equal(g, priv) {
					t.Errorf("%s: private file unreadable: %v", name, err)
				}
				time.Sleep(500 * time.Millisecond)
				st := m.e.Status()
				if st.Integrity != nil && len(st.Integrity.Problems) > 0 {
					t.Errorf("%s: integrity: %+v", name, st.Integrity)
				}
			}
			// a plain file removed in the cloud
			if o, err := raw.NewObject(ctx, "Not Encrypted/added-by-hand.txt"); err != nil {
				t.Logf("remove: %v", err)
			} else if err := o.Remove(ctx); err != nil {
				t.Logf("remove: %v", err)
			}
			a.plain(t, true)
			for _, m := range []*mac{a, b} {
				st := m.e.Status()
				if st.Integrity != nil && len(st.Integrity.Problems) > 0 {
					t.Errorf("integrity after removal: %+v", st.Integrity)
				}
			}
		})
	}
}

type rawInfo struct {
	name string
	size int64
	mod  time.Time
	f    fs.Info
}

func (r *rawInfo) Fs() fs.Info                                     { return r.f }
func (r *rawInfo) String() string                                  { return r.name }
func (r *rawInfo) Remote() string                                  { return r.name }
func (r *rawInfo) ModTime(context.Context) time.Time               { return r.mod }
func (r *rawInfo) Size() int64                                     { return r.size }
func (r *rawInfo) Storable() bool                                  { return true }
func (r *rawInfo) Hash(context.Context, hash.Type) (string, error) { return "", hash.ErrUnsupported }

func TestBreakPlainIntegrityErrorBaseline(t *testing.T) {
	for _, p := range []string{"drive", "dropbox"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			save(t, a.e, "Docs/private.txt", []byte("x"))
			a.idle(t, 60*time.Second)
			time.Sleep(time.Second)
			st := a.e.Status()
			t.Logf("before the switch: %+v", st.Integrity)
			a.plain(t, true)
			time.Sleep(time.Second)
			t.Logf("after turning on: %+v", a.e.Status().Integrity)
			save(t, a.e, "Not Encrypted/x.txt", []byte("x"))
			a.idle(t, 60*time.Second)
			a.plain(t, false)
			time.Sleep(time.Second)
			t.Logf("after turning off: %+v", a.e.Status().Integrity)
			t.Logf("(the 'directory not found' integrity error is there before the switch is used: an empty drive at connect; not a finding)")
		})
	}
}

// The switch is turned off while a folder is on its way into the plain folder
// (the move holds no lock while it downloads). Nothing may be lost or leaked.
func TestBreakPlainToggleOffDuringMoveIn(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "r2")
	a := open(nil)
	a.plain(t, true)
	files := makeTree(t, a, "Secret", 90, "TOGGLE-RACE-")
	a.idle(t, 120*time.Second)
	done := make(chan error, 1)
	go func() { done <- a.moveTo(t, "Secret", "Not Encrypted", "Moved") }()
	var offErr error
	for i := 0; i < 200; i++ {
		time.Sleep(10 * time.Millisecond)
		if a.e.up.q.Under("Not Encrypted") || i > 150 {
			break
		}
		// try to flip it as early as possible
		if code, _, b := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": false}), nil); code == 200 {
			t.Logf("switch went off %d ms into the move", (i+1)*10)
			break
		} else {
			offErr = fmt.Errorf("%d %s", code, b)
		}
	}
	err := <-done
	t.Logf("move: %v; last refusal: %v; switch is now %v", err, offErr, a.e.Status().Unencrypted)
	a.idle(t, 120*time.Second)
	raw := rawCloud(t, a)
	nPlain, nLeak := 0, 0
	for n, b := range raw {
		if bytes.Contains(b, []byte("TOGGLE-RACE-")) {
			nPlain++
			if !a.e.Status().Unencrypted {
				nLeak++
				t.Logf("clear content at %q while the switch is off", n)
			}
		}
	}
	t.Logf("%d clear objects with the content; switch on=%v", nPlain, a.e.Status().Unencrypted)
	// every file readable somewhere
	missing := 0
	for _, f := range files {
		if got, err := load(a.e, "Not Encrypted/Moved/"+f.rel); err != nil || !bytes.Equal(got, f.body) {
			if got2, err2 := load(a.e, "Secret/"+f.rel); err2 != nil || !bytes.Equal(got2, f.body) {
				missing++
			}
		}
	}
	t.Logf("files not readable at either path with the switch %v: %d of %d", a.e.Status().Unencrypted, missing, len(files))
	a.plain(t, true)
	missing = 0
	for _, f := range files {
		if got, err := load(a.e, "Not Encrypted/Moved/"+f.rel); err != nil || !bytes.Equal(got, f.body) {
			if got2, err2 := load(a.e, "Secret/"+f.rel); err2 != nil || !bytes.Equal(got2, f.body) {
				missing++
			}
		}
	}
	t.Logf("after turning it on again: not readable: %d of %d", missing, len(files))
	if nLeak > 0 {
		t.Errorf("%d private files in the clear while the switch is off", nLeak)
	}
}

// Quota full: the move is refused cleanly (nothing half done); with the quota
// opened again it works.
func TestBreakPlainMoveQuotaFull(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	a := open(nil)
	a.plain(t, true)
	files := makeTree(t, a, "Secret", 20, "QUOTA-")
	a.idle(t, 120*time.Second)
	a.e.mu.Lock()
	acct := *a.e.account
	acct.LimitBytes = acct.UsageBytes + 1000
	a.e.account = &acct
	a.e.mu.Unlock()
	err := a.moveTo(t, "Secret", "Not Encrypted", "Moved")
	t.Logf("move with a full quota: %v", err)
	if err == nil {
		t.Errorf("a move that needs room the quota doesn't have was accepted")
	}
	checkTree(t, a, "Secret", files, emptyDirs)
	if _, e2 := a.tree(t).Lookup(context.Background(), "Not Encrypted/Moved"); e2 == nil {
		t.Errorf("half a move is there: %s", a.paths(t))
	}
	if a.e.up.q.Count() != 0 {
		t.Errorf("queue has %d entries after a refused move", a.e.up.q.Count())
	}
	a.e.mu.Lock()
	acct.LimitBytes = 0
	a.e.account = &acct
	a.e.mu.Unlock()
	if err := a.moveTo(t, "Secret", "Not Encrypted", "Moved"); err != nil {
		t.Fatalf("after the quota opened: %v", err)
	}
	checkTree(t, a, "Not Encrypted/Moved", files, emptyDirs)
}

func TestBreakPlainMoveNameTaken(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "r2")
	a := open(nil)
	a.plain(t, true)
	files := makeTree(t, a, "Secret", 6, "TAKEN-")
	a.pauseUp(t) // the other one only exists in the queue
	save(t, a.e, "Not Encrypted/Moved/keep.txt", []byte("keep me"))
	for _, name := range []string{"Moved", "moved", "MOVED"} {
		err := a.moveTo(t, "Secret", "Not Encrypted", name)
		t.Logf("move onto %q: %v", name, err)
		if err == nil {
			t.Errorf("moved onto a taken name %q", name)
			break
		}
	}
	checkTree(t, a, "Secret", files, emptyDirs)
	if got, err := load(a.e, "Not Encrypted/Moved/keep.txt"); err != nil || string(got) != "keep me" {
		t.Errorf("the file already there was changed: %q %v", got, err)
	}
	// a file onto a folder's name, and a folder onto a file's name
	save(t, a.e, "Secret/one.txt", []byte("one"))
	save(t, a.e, "Not Encrypted/one.txt", []byte("other one"))
	if err := a.moveTo(t, "Secret/one.txt", "Not Encrypted", "one.txt"); err == nil {
		t.Errorf("file moved over a file")
	}
	if got, _ := load(a.e, "Not Encrypted/one.txt"); string(got) != "other one" {
		t.Errorf("target replaced: %q", got)
	}
	a.resumeUp(t)
	a.idle(t, 60*time.Second)
}

// Back and forth over the boundary with the same names, looking at the bin
// between: the live copy must never be taken, and restoring old copies from
// the bin must not replace it.
func TestBreakPlainPingPongAndBin(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.plain(t, true)
			ctx := context.Background()
			body := append([]byte("PINGPONG-"), random(4000)...)
			save(t, a.e, "Secret/ball.bin", body)
			save(t, a.e, "Secret/keep/also.bin", body[:1000])
			a.idle(t, 60*time.Second)
			at := "Secret"
			for i := 0; i < 4; i++ {
				to, name := "Not Encrypted", "ball.bin"
				from := at + "/ball.bin"
				if strings.HasPrefix(at, "Not Encrypted") {
					to = "Secret"
				}
				if err := a.moveTo(t, from, to, name); err != nil {
					t.Fatalf("round %d: %v", i, err)
				}
				at = to
				a.idle(t, 60*time.Second)
				if err := a.tree(t).SyncBin(ctx); err != nil {
					t.Fatal(err)
				}
				if got, err := load(a.e, at+"/ball.bin"); err != nil || !bytes.Equal(got, body) {
					t.Fatalf("round %d: live copy at %s: %d bytes, %v", i, at, len(got), err)
				}
				a.e.fpResyncAll()
				time.Sleep(300 * time.Millisecond)
				if ps := a.paths(t); !strings.Contains(ps, at+"/ball.bin") || strings.Count(ps, "ball.bin") != 1 {
					t.Fatalf("round %d: drive lists %s", i, ps)
				}
			}
			items, err := a.e.Trash(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("bin has %d items", len(items))
			for _, it := range items {
				if it.Name != "ball.bin" {
					continue
				}
				if err := a.e.RestoreDeleted(ctx, it.ID); err != nil {
					t.Logf("restore %s: %v", it.ID, err)
				}
				a.idle(t, 60*time.Second)
				if got, err := load(a.e, at+"/ball.bin"); err != nil || !bytes.Equal(got, body) {
					t.Errorf("after restoring an old copy the live copy at %s is wrong: %d bytes, %v", at, len(got), err)
				}
			}
			t.Logf("after restores: %s", a.paths(t))
			// delete forever the rest of the bin
			items, _ = a.e.Trash(ctx)
			for _, it := range items {
				_ = a.e.DeleteForever(ctx, it.ID)
			}
			if got, err := load(a.e, at+"/ball.bin"); err != nil || !bytes.Equal(got, body) {
				t.Errorf("after emptying the bin the live copy is gone: %d bytes, %v", len(got), err)
			}
		})
	}
}
