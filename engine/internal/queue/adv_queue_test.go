package queue_test

// Adversarial tests of the upload queue, written by someone who didn't write
// it. They check the SPEC, not the comments: a file that hasn't uploaded is
// never deleted by anything but the person deleting or replacing it, a
// damaged queue is never "repaired" by deleting what can't be read, and
// Release only ever deletes whole, uploaded, found groups.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
)

// ---- helpers ------------------------------------------------------------

func advSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func advOpen(t testing.TB, dir string) *queue.Queue {
	t.Helper()
	q, err := queue.Open(dir)
	if err != nil {
		t.Fatalf("Open(%s): %v", dir, err)
	}
	return q
}

func advCommit(t testing.TB, q *queue.Queue, p string, body []byte, base string) queue.Entry {
	t.Helper()
	s, err := q.Stage(path.Base(p), bytes.NewReader(body), int64(len(body)), time.Time{})
	if err != nil {
		t.Fatalf("Stage %s: %v", p, err)
	}
	e, err := s.Commit(p, base)
	if err != nil {
		t.Fatalf("Commit %s: %v", p, err)
	}
	return e
}

func advUp(t testing.TB, q *queue.Queue, e queue.Entry) {
	t.Helper()
	ok, err := q.Uploaded(e.ID, queue.Cloud{Tag: "md5:" + e.SHA256[:16], ModTime: time.Now()})
	if err != nil || !ok {
		t.Fatalf("Uploaded(%s): %v %v", e.Path, ok, err)
	}
}

func advAt(t testing.TB, q *queue.Queue, p string) queue.Entry {
	t.Helper()
	e, ok := q.At(p)
	if !ok {
		t.Fatalf("%s isn't in the queue", p)
	}
	return e
}

func advRead(t testing.TB, q *queue.Queue, e queue.Entry) []byte {
	t.Helper()
	b, err := os.ReadFile(q.File(e))
	if err != nil {
		t.Fatalf("read the content of %s: %v", e.Path, err)
	}
	return b
}

// advSnapshot reads every file under dir (by relative path) and the folders.
func advSnapshot(t testing.TB, dir string) (files map[string][]byte, dirs map[string]bool) {
	t.Helper()
	files, dirs = map[string][]byte{}, map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			dirs[rel] = true
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[rel] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

func advTemp(rel string) bool {
	return strings.HasPrefix(rel, ".new-") || strings.HasPrefix(rel, ".done-")
}

// advFindBytes says whether some file in an entry folder (not a temporary
// one) has this content.
func advFindBytes(t testing.TB, dir, sha string) bool {
	t.Helper()
	files, _ := advSnapshot(t, dir)
	for rel, b := range files {
		if advTemp(rel) || strings.HasSuffix(rel, "entry.json") {
			continue
		}
		if advSHA(b) == sha {
			return true
		}
	}
	return false
}

func advEntryJSON(t testing.TB, dir, id string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, id, "entry.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func advSetEntryJSON(t testing.TB, dir, id string, m map[string]any) {
	t.Helper()
	raw, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, id, "entry.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func advCopyTree(t testing.TB, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// advEntryDirs counts the entry folders of a queue (the ones not starting with a dot).
func advEntryDirs(t testing.TB, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			n++
		}
	}
	return n
}

func advBody(seed int, n int) []byte {
	r := rand.New(rand.NewPCG(uint64(seed), 1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.UintN(256))
	}
	return b
}

// ---- 1. Open() on a damaged queue --------------------------------------

func TestAdvOpenDamagedQueueDeletesNothingReadable(t *testing.T) {
	type tc struct {
		name    string
		damage  func(t *testing.T, dir string, victim queue.Entry)
		visible bool // the victim still loads
	}
	cases := []tc{
		{"entry.json truncated", func(t *testing.T, dir string, v queue.Entry) {
			p := filepath.Join(dir, v.ID, "entry.json")
			b, _ := os.ReadFile(p)
			_ = os.WriteFile(p, b[:len(b)/2], 0o600)
		}, false},
		{"entry.json garbage", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, v.ID, "entry.json"), []byte("\x00\xff not json {{{ ["), 0o600)
		}, false},
		{"entry.json empty", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, v.ID, "entry.json"), nil, 0o600)
		}, false},
		{"entry.json missing", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.Remove(filepath.Join(dir, v.ID, "entry.json"))
		}, false},
		{"entry.json is a folder", func(t *testing.T, dir string, v queue.Entry) {
			p := filepath.Join(dir, v.ID, "entry.json")
			_ = os.Remove(p)
			_ = os.Mkdir(p, 0o700)
		}, false},
		{"entry.json is JSON null", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, v.ID, "entry.json"), []byte("null"), 0o600)
		}, false},
		{"content missing", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.Remove(filepath.Join(dir, v.ID, "file", v.Name))
		}, false},
		{"content truncated (size wrong)", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.Truncate(filepath.Join(dir, v.ID, "file", v.Name), v.Size/2)
		}, false},
		{"content longer (size wrong)", func(t *testing.T, dir string, v queue.Entry) {
			f, _ := os.OpenFile(filepath.Join(dir, v.ID, "file", v.Name), os.O_APPEND|os.O_WRONLY, 0)
			_, _ = f.WriteString("extra")
			_ = f.Close()
		}, false},
		{"content same size, one bit flipped", func(t *testing.T, dir string, v queue.Entry) {
			p := filepath.Join(dir, v.ID, "file", v.Name)
			b, _ := os.ReadFile(p)
			b[len(b)/2] ^= 1
			_ = os.WriteFile(p, b, 0o600)
		}, true}, // not detectable by Open: the uploader's SHA-256 check has to catch it
		{"id doesn't match the folder", func(t *testing.T, dir string, v queue.Entry) {
			m := advEntryJSON(t, dir, v.ID)
			m["id"] = "0123456789abcdef01234567"
			advSetEntryJSON(t, dir, v.ID, m)
		}, false},
		{"name with a path separator", func(t *testing.T, dir string, v queue.Entry) {
			m := advEntryJSON(t, dir, v.ID)
			m["name"] = "../x"
			advSetEntryJSON(t, dir, v.ID, m)
		}, false},
		{"empty name", func(t *testing.T, dir string, v queue.Entry) {
			m := advEntryJSON(t, dir, v.ID)
			m["name"] = ""
			advSetEntryJSON(t, dir, v.ID, m)
		}, false},
		{"empty path", func(t *testing.T, dir string, v queue.Entry) {
			m := advEntryJSON(t, dir, v.ID)
			m["path"] = ""
			advSetEntryJSON(t, dir, v.ID, m)
		}, false},
		{"a leftover entry.json tmp beside a good entry.json", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, v.ID, ".entry.json"), []byte("{half"), 0o600)
		}, true},
		{"loose file in the queue folder", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("stray"), 0o600)
		}, true},
		{"folder without an entry", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.MkdirAll(filepath.Join(dir, "abcdef", "file"), 0o700)
			_ = os.WriteFile(filepath.Join(dir, "abcdef", "file", "orphan.bin"), []byte("orphan content"), 0o600)
		}, true},
		{"entry folder is a file", func(t *testing.T, dir string, v queue.Entry) {
			_ = os.WriteFile(filepath.Join(dir, "0123456789abcdef01234567"), []byte("not a folder"), 0o600)
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			q := advOpen(t, dir)
			good := advCommit(t, q, "g/good.txt", []byte("the good file"), "")
			victim := advCommit(t, q, "v/victim.txt", advBody(7, 4096), "")
			c.damage(t, dir, victim)
			before, beforeDirs := advSnapshot(t, dir)

			q2 := advOpen(t, dir) // must not panic or fail

			after, afterDirs := advSnapshot(t, dir)
			for rel, b := range before {
				if advTemp(rel) {
					continue
				}
				got, ok := after[rel]
				if !ok {
					t.Errorf("Open deleted %s (%d bytes)", rel, len(b))
				} else if !bytes.Equal(got, b) {
					t.Errorf("Open changed %s", rel)
				}
			}
			for rel := range beforeDirs {
				if !advTemp(rel) && !afterDirs[rel] {
					t.Errorf("Open deleted the folder %s", rel)
				}
			}
			if g := advAt(t, q2, "g/good.txt"); !g.Waiting() || g.ID != good.ID {
				t.Errorf("the good file didn't load as waiting: %+v", g)
			}
			_, ok := q2.At("v/victim.txt")
			if ok != c.visible {
				t.Errorf("the victim loads = %v, want %v", ok, c.visible)
			}
			if !ok {
				// Never silently invisible AND unrecoverable: its bytes (when
				// they were there) must still be on disk.
				if c.name != "content missing" && !advFindBytes(t, dir, victim.SHA256) && !strings.Contains(c.name, "content") && !strings.Contains(c.name, "flipped") {
					t.Errorf("the victim's bytes are gone from %s", dir)
				}
			}
		})
	}
}

// What Open and the uploader's checks do with a same-size corrupted file.
func TestAdvSameSizeCorruptionIsNotNoticedByTheQueue(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	e := advCommit(t, q, "x/f.bin", advBody(1, 5000), "")
	p := q.File(e)
	b, _ := os.ReadFile(p)
	b[100] ^= 0xff
	_ = os.WriteFile(p, b, 0o600)
	q2 := advOpen(t, dir)
	got := advAt(t, q2, "x/f.bin")
	t.Logf("a same-size flipped file loads as Waiting=%v, stored sha %s, actual sha %s: Open can't see it; only storage.Upload's SHA-256 check (ErrDamaged) can",
		got.Waiting(), got.SHA256[:12], advSHA(advRead(t, q2, got))[:12])
	if got.SHA256 == advSHA(advRead(t, q2, got)) {
		t.Fatal("test flaw: the file wasn't corrupted")
	}
	// It must stay waiting, never be released as if uploaded.
	if !got.Waiting() {
		t.Fatal("a damaged waiting file stopped waiting")
	}
}

func TestAdvLeftoverTempFoldersAreRemovedByDesign(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	e := advCommit(t, q, "a/one.txt", []byte("one"), "")
	// A complete folder under the temporary names (a Commit that didn't reach its rename).
	advCopyTree(t, filepath.Join(dir, e.ID), filepath.Join(dir, ".new-deadbeef"))
	advCopyTree(t, filepath.Join(dir, e.ID), filepath.Join(dir, ".done-deadbeef"))
	q2 := advOpen(t, dir)
	if _, err := os.Stat(filepath.Join(dir, ".new-deadbeef")); err == nil {
		t.Error(".new- folder survived Open")
	}
	if _, err := os.Stat(filepath.Join(dir, ".done-deadbeef")); err == nil {
		t.Error(".done- folder survived Open")
	}
	if got := advAt(t, q2, "a/one.txt"); got.ID != e.ID || !got.Waiting() {
		t.Errorf("the real entry changed: %+v", got)
	}
	if q2.Count() != 1 {
		t.Errorf("count %d, want 1", q2.Count())
	}
}

// Queue-level latent problem: a name with a separator is accepted by Stage
// and Commit (the API refuses such names first), and the entry can't be read
// after a restart: it is "left alone", so the file is silently invisible.
func TestAdvStageAcceptsNameThatOpenCannotReadBack(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	s, err := q.Stage("../x", strings.NewReader("hello"), 5, time.Time{})
	if err != nil {
		t.Skipf("Stage refuses such a name, fine: %v", err)
	}
	e, err := s.Commit("d/x", "")
	if err != nil {
		t.Skipf("Commit refuses: %v", err)
	}
	q2 := advOpen(t, dir)
	if _, ok := q2.At("d/x"); !ok {
		t.Errorf("Commit answered success for %q but the entry %s is invisible after a restart (queue.go Open: read() rejects Base(name)!=name; Stage/Commit don't check it)", e.Name, e.ID)
	}
}

// ---- 2. crash states ------------------------------------------------------

func TestAdvCrashTwoWaitingVersionsOfOnePath(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f.txt", []byte("version one"), "")
	saved := filepath.Join(t.TempDir(), "v1")
	advCopyTree(t, filepath.Join(dir, v1.ID), saved)
	time.Sleep(2 * time.Millisecond)
	v2 := advCommit(t, q, "a/f.txt", []byte("version two!"), "")
	// crash between the rename of v2 and the removal of v1:
	advCopyTree(t, saved, filepath.Join(dir, v1.ID))

	q2 := advOpen(t, dir)
	got := advAt(t, q2, "a/f.txt")
	if got.ID != v2.ID || !got.Waiting() {
		t.Fatalf("the newer version should win: %+v", got)
	}
	if !advFindBytes(t, dir, v1.SHA256) {
		t.Error("the older waiting version's bytes were deleted, not kept")
	}
	if n, _ := q2.Deleted(); n != 1 {
		t.Errorf("deleted-kept %d, want 1", n)
	}
	if len(q2.Waiting()) != 1 {
		t.Errorf("waiting %d, want 1", len(q2.Waiting()))
	}
}

func TestAdvCrashUploadedThenNewerWaiting(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f.txt", []byte("version one"), "")
	advUp(t, q, v1)
	saved := filepath.Join(t.TempDir(), "v1")
	advCopyTree(t, filepath.Join(dir, v1.ID), saved)
	time.Sleep(2 * time.Millisecond)
	v2 := advCommit(t, q, "a/f.txt", []byte("version two!"), "")
	advCopyTree(t, saved, filepath.Join(dir, v1.ID))
	q2 := advOpen(t, dir)
	got := advAt(t, q2, "a/f.txt")
	if got.ID != v2.ID || !got.Waiting() {
		t.Fatalf("the newer waiting version should win: %+v", got)
	}
	if got.Base == "" {
		t.Logf("note: v2 has Base %q though v1 (uploaded) was the cloud version when it was committed", got.Base)
	}
	if q2.Count() != 1 {
		t.Errorf("count %d, want 1", q2.Count())
	}
}

func TestAdvCrashOlderWaitingNewerDeleted(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f.txt", []byte("version one"), "")
	saved := filepath.Join(t.TempDir(), "v1")
	advCopyTree(t, filepath.Join(dir, v1.ID), saved)
	time.Sleep(2 * time.Millisecond)
	v2 := advCommit(t, q, "a/f.txt", []byte("version two!"), "")
	if err := q.Remove("a/f.txt"); err != nil { // the person deleted it
		t.Fatal(err)
	}
	advCopyTree(t, saved, filepath.Join(dir, v1.ID))
	q2 := advOpen(t, dir)
	// Whatever it decides, no content may be gone.
	for _, e := range []queue.Entry{v1, v2} {
		if !advFindBytes(t, dir, e.SHA256) {
			t.Errorf("bytes of %s are gone", e.ID)
		}
	}
	e, ok := q2.At("a/f.txt")
	t.Logf("after the crash the path a/f.txt (deleted by the person) is present=%v waiting=%v (v1=%v)", ok, e.Waiting(), e.ID == v1.ID)
}

// Waiting content must never end up neither waiting nor kept: a file moved
// onto a path where an uploaded entry (newer by Added) lingers.
func TestAdvMovedOntoUploadedEntrySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	moving := advCommit(t, q, "m/f.txt", []byte("the waiting file that is moved"), "")
	time.Sleep(2 * time.Millisecond)
	target := advCommit(t, q, "t/f.txt", []byte("uploaded older content"), "")
	advUp(t, q, target)
	if err := q.Moved("m/f.txt", "t/f.txt"); err != nil {
		t.Fatal(err)
	}
	cur := advAt(t, q, "t/f.txt")
	if cur.ID != moving.ID {
		t.Fatalf("the moved file isn't at its new path: %+v", cur)
	}
	q2 := advOpen(t, dir)
	got, ok := q2.At("t/f.txt")
	if !ok || got.ID != moving.ID || !got.Waiting() {
		t.Errorf("after a restart the waiting file is not the one at t/f.txt any more: present=%v id=%s waiting=%v (moved=%s, stale uploaded=%s); "+
			"queue.go:512 Moved leaves the replaced uploaded entry in items on disk and Open (queue.go:117-150) resolves by Added, retiring the moved WAITING file",
			ok, got.ID, got.Waiting(), moving.ID, target.ID)
	}
	if len(q2.Waiting()) != 1 {
		t.Errorf("waiting after restart: %d, want 1 (the moved file would never upload)", len(q2.Waiting()))
	}
}

func TestAdvMovedOntoWaitingEntryKeepsBoth(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	a := advCommit(t, q, "m/f.txt", []byte("moving file"), "")
	b := advCommit(t, q, "t/f.txt", []byte("file at the target"), "")
	if err := q.Moved("m/f.txt", "t/f.txt"); err != nil {
		t.Fatal(err)
	}
	if got := advAt(t, q, "t/f.txt"); got.ID != a.ID {
		t.Fatalf("moved file isn't at the target")
	}
	for i, sha := range []string{a.SHA256, b.SHA256} {
		if !advFindBytes(t, dir, sha) {
			t.Errorf("content %d is gone from disk after a move onto a waiting file", i)
		}
	}
	q2 := advOpen(t, dir)
	if got := advAt(t, q2, "t/f.txt"); got.ID != a.ID || !got.Waiting() {
		t.Errorf("after restart: %+v", got)
	}
	if !advFindBytes(t, dir, b.SHA256) {
		t.Errorf("the overwritten waiting file's bytes vanished after restart")
	}
	if n, _ := q2.Deleted(); n != 1 {
		t.Errorf("kept-deleted %d, want 1", n)
	}
}

// Moved() of a folder, interrupted halfway: a stale entry.json for one file.
func TestAdvPartlyMovedFolderLosesNothing(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	x := advCommit(t, q, "a/x", []byte("xx"), "")
	y := advCommit(t, q, "a/y", []byte("yy"), "")
	staleY, _ := os.ReadFile(filepath.Join(dir, y.ID, "entry.json"))
	if err := q.Moved("a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, y.ID, "entry.json"), staleY, 0o600); err != nil {
		t.Fatal(err)
	}
	q2 := advOpen(t, dir)
	if len(q2.Waiting()) != 2 {
		t.Fatalf("waiting %d, want 2", len(q2.Waiting()))
	}
	if advAt(t, q2, "b/x").ID != x.ID || advAt(t, q2, "a/y").ID != y.ID {
		t.Errorf("unexpected layout")
	}
	// The newest file moved away and a NEW file was saved at the old path
	// before the stale entry came back: the older (moved) one must not vanish.
	dir2 := t.TempDir()
	r := advOpen(t, dir2)
	moved := advCommit(t, r, "m/f", []byte("moved file, waiting"), "")
	stale, _ := os.ReadFile(filepath.Join(dir2, moved.ID, "entry.json"))
	if err := r.Moved("m/f", "n/f"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	fresh := advCommit(t, r, "m/f", []byte("brand new file at the old path"), "")
	_ = os.WriteFile(filepath.Join(dir2, moved.ID, "entry.json"), stale, 0o600) // stale entry.json back (rename not durable)
	r2 := advOpen(t, dir2)
	for _, e := range []queue.Entry{moved, fresh} {
		if !advFindBytes(t, dir2, e.SHA256) {
			t.Errorf("bytes of %s are gone", e.Path)
		}
	}
	w := map[string]bool{}
	for _, e := range r2.Waiting() {
		w[e.SHA256] = true
	}
	if !w[moved.SHA256] {
		t.Logf("NOTE: the moved waiting file is no longer waiting after a stale entry.json came back: it is kept 7 days but never uploads (retire at queue.go:144). Only reachable if the Moved rename wasn't durable (power cut), not with kill -9.")
	}
}

// If the clock went backwards, the newest content must not lose to older.
func TestAdvCrashDuplicatePathUsesAddedClock(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f.txt", []byte("version one"), "")
	saved := filepath.Join(t.TempDir(), "v1")
	advCopyTree(t, filepath.Join(dir, v1.ID), saved)
	time.Sleep(2 * time.Millisecond)
	v2 := advCommit(t, q, "a/f.txt", []byte("version two (newest)"), "")
	advCopyTree(t, saved, filepath.Join(dir, v1.ID))
	// The wall clock was set back an hour between the two saves.
	m := advEntryJSON(t, dir, v2.ID)
	m["added"] = v1.Added.Add(-time.Hour).Format(time.RFC3339Nano)
	advSetEntryJSON(t, dir, v2.ID, m)
	q2 := advOpen(t, dir)
	got := advAt(t, q2, "a/f.txt")
	if got.ID != v2.ID {
		t.Errorf("after a crash with a clock that went back an hour between two saves of one path, the OLDER version is the live one and the newest content is retired (queue.go:117 sorts by Added, a wall-clock time; queue.go:141-146)")
	}
}

// ---- 3. Release -----------------------------------------------------------

func advIDs(es ...queue.Entry) map[string]bool {
	m := map[string]bool{}
	for _, e := range es {
		m[e.ID] = true
	}
	return m
}

func TestAdvReleaseRefusesWhileAnythingWaits(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	a := advCommit(t, q, "g/a", []byte("aaaa"), "")
	b := advCommit(t, q, "g/sub/b", []byte("bbbb"), "")
	advUp(t, q, a)
	if _, err := q.Release("g", advIDs(a, b)); !errors.Is(err, queue.ErrWaiting) {
		t.Fatalf("Release with a waiting file: %v", err)
	}
	for _, e := range []queue.Entry{a, b} {
		if _, err := os.Stat(q.File(e)); err != nil {
			t.Errorf("Release deleted %s although it refused: %v", e.Path, err)
		}
	}
	advUp(t, q, advAt(t, q, "g/sub/b"))
	// Uploaded, but the cloud didn't show b: not in ids.
	if _, err := q.Release("g", advIDs(a)); !errors.Is(err, queue.ErrWaiting) {
		t.Fatalf("Release without b among the found: %v", err)
	}
	if q.Count() != 2 {
		t.Fatalf("count %d", q.Count())
	}
	got, err := q.Release("g", advIDs(a, b))
	if err != nil || len(got) != 2 {
		t.Fatalf("Release: %v %v", got, err)
	}
	for _, e := range []queue.Entry{a, b} {
		if _, err := os.Stat(filepath.Join(dir, e.ID)); err == nil {
			t.Errorf("%s's folder is still on disk after Release", e.Path)
		}
	}
	if q.Count() != 0 {
		t.Errorf("count %d after release", q.Count())
	}
	q2 := advOpen(t, dir)
	if q2.Count() != 0 {
		t.Errorf("count %d after reopen", q2.Count())
	}
}

func TestAdvReleaseOnlyTouchesItsOwnGroup(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	var up []queue.Entry
	for _, p := range []string{"a/x", "a/d/y", "ab/x", "a.txt", "b/z"} {
		e := advCommit(t, q, p, []byte("content of "+p), "")
		advUp(t, q, e)
		if strings.HasPrefix(p, "a/") {
			up = append(up, advAt(t, q, p))
		}
	}
	waiting := advCommit(t, q, "ab/w", []byte("waiting in the neighbouring group"), "")
	got, err := q.Release("a", advIDs(up...))
	if err != nil || len(got) != 2 {
		t.Fatalf("Release(a): %v %v", got, err)
	}
	for _, p := range []string{"ab/x", "a.txt", "b/z", "ab/w"} {
		e := advAt(t, q, p)
		if _, err := os.Stat(q.File(e)); err != nil {
			t.Errorf("Release(a) deleted %s: %v", p, err)
		}
	}
	if !advFindBytes(t, dir, waiting.SHA256) {
		t.Error("a waiting file was deleted by the release of another group")
	}
	// An uploaded top-level file is its own group.
	f := advAt(t, q, "a.txt")
	if _, err := q.Release("a.txt", advIDs(f)); err != nil {
		t.Errorf("Release of a top-level file: %v", err)
	}
	if _, ok := q.At("ab/x"); !ok {
		t.Error("ab/x vanished with a.txt")
	}
	// An empty group releases nothing and doesn't error.
	if got, err := q.Release("nothing", nil); err != nil || len(got) != 0 {
		t.Errorf("empty group: %v %v", got, err)
	}
}

func TestAdvReleaseSparesNewcomersAndReplacements(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	a := advCommit(t, q, "g/a", []byte("aaaa"), "")
	b := advCommit(t, q, "g/b", []byte("bbbb"), "")
	advUp(t, q, a)
	advUp(t, q, b)
	ids := advIDs(advAt(t, q, "g/a"), advAt(t, q, "g/b")) // the snapshot
	// A file arrives in the group after the snapshot.
	n := advCommit(t, q, "g/new", []byte("newcomer"), "")
	if _, err := q.Release("g", ids); !errors.Is(err, queue.ErrWaiting) {
		t.Fatalf("Release with a newcomer: %v", err)
	}
	if !advFindBytes(t, dir, n.SHA256) || !advFindBytes(t, dir, a.SHA256) || !advFindBytes(t, dir, b.SHA256) {
		t.Fatal("something was deleted although Release refused")
	}
	advUp(t, q, advAt(t, q, "g/new"))
	// An uploaded file is replaced by new waiting content after the snapshot.
	ids = advIDs(advAt(t, q, "g/a"), advAt(t, q, "g/b"), advAt(t, q, "g/new"))
	r := advCommit(t, q, "g/a", []byte("aaaa, edited"), "")
	if _, err := q.Release("g", ids); !errors.Is(err, queue.ErrWaiting) {
		t.Fatalf("Release after a replacement: %v", err)
	}
	if !advFindBytes(t, dir, r.SHA256) {
		t.Fatal("the replacement was deleted")
	}
	// A deleted-kept copy in the group is not a member and is never released.
	adel := advCommit(t, q, "g/gone", []byte("deleted before upload"), "")
	if err := q.Remove("g/gone"); err != nil {
		t.Fatal(err)
	}
	advUp(t, q, advAt(t, q, "g/a"))
	ids = advIDs(advAt(t, q, "g/a"), advAt(t, q, "g/b"), advAt(t, q, "g/new"))
	if got, err := q.Release("g", ids); err != nil || len(got) != 3 {
		t.Fatalf("Release: %v %v", got, err)
	}
	if !advFindBytes(t, dir, adel.SHA256) {
		t.Error("Release deleted a file kept after the person deleted it")
	}
	if n, _ := q.Deleted(); n != 1 {
		t.Errorf("kept-deleted %d, want 1", n)
	}
}

// Everything at once, with -race: committers, uploaders, releasers, removers and movers.
func TestAdvConcurrentUse(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	const workers, rounds = 6, 25
	type st struct {
		state string // "", "waiting", "uploaded"
		sha   string
		body  []byte
	}
	var wg sync.WaitGroup
	fail := make(chan string, 64)
	models := make([]map[string]*st, workers)
	for w := range workers {
		models[w] = map[string]*st{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w)+1, 5))
			mine := func(i int) string { return fmt.Sprintf("g%d/w%d/f%d", w%3, w, i) }
			m := models[w]
			check := func(step string) bool {
				for p, s := range m {
					e, ok := q.At(p)
					switch s.state {
					case "waiting":
						if !ok || !e.Waiting() || e.SHA256 != s.sha {
							fail <- fmt.Sprintf("w%d %s: waiting file %s is %v %+v", w, step, p, ok, e)
							return false
						}
						b, err := os.ReadFile(q.File(e))
						if err != nil || advSHA(b) != s.sha {
							fail <- fmt.Sprintf("w%d %s: content of waiting %s: %v", w, step, p, err)
							return false
						}
					case "uploaded":
						if !ok { // released by someone: allowed
							s.state = ""
							continue
						}
						if e.SHA256 != s.sha || e.Cloud == nil {
							fail <- fmt.Sprintf("w%d %s: uploaded %s changed: %+v", w, step, p, e)
							return false
						}
					case "":
						if ok {
							fail <- fmt.Sprintf("w%d %s: %s shouldn't exist: %+v", w, step, p, e)
							return false
						}
					}
				}
				return true
			}
			for round := range rounds {
				p := mine(r.IntN(5))
				switch op := r.IntN(10); {
				case op < 3:
					body := advBody(w*1000+round, 1+r.IntN(300))
					s, err := q.Stage(path.Base(p), bytes.NewReader(body), int64(len(body)), time.Time{})
					if err != nil {
						fail <- err.Error()
						return
					}
					if _, err := s.Commit(p, ""); err != nil {
						fail <- err.Error()
						return
					}
					m[p] = &st{"waiting", advSHA(body), body}
				case op < 5:
					for p, s := range m {
						if s.state == "waiting" {
							e, _ := q.At(p)
							if ok, err := q.Uploaded(e.ID, queue.Cloud{Tag: "t"}); err != nil || !ok {
								fail <- fmt.Sprintf("Uploaded: %v %v", ok, err)
								return
							}
							s.state = "uploaded"
							break
						}
					}
				case op < 7:
					g := fmt.Sprintf("g%d", r.IntN(3))
					ids := map[string]bool{}
					for _, e := range q.List() {
						if e.Group() == g && e.Cloud != nil {
							ids[e.ID] = true
						}
					}
					if r.IntN(2) == 0 {
						time.Sleep(time.Duration(r.IntN(2000)) * time.Microsecond)
					}
					_, _ = q.Release(g, ids)
				case op < 8:
					if err := q.Remove(p); err != nil {
						fail <- err.Error()
						return
					}
					m[p] = &st{state: ""}
				case op < 9:
					to := mine(r.IntN(5))
					if s := m[p]; s != nil && s.state != "" {
						if o := m[to]; o == nil || o.state == "" {
							// make sure the target is really free
							if _, taken := q.At(to); !taken {
								if err := q.Moved(p, to); err != nil {
									fail <- err.Error()
									return
								}
								m[to], m[p] = s, &st{state: ""}
							}
						}
					}
				default:
					q.List()
					q.Waiting()
					q.In(fmt.Sprintf("g%d", w%3))
					q.Under("g0")
					q.Batch()
					q.Deleted()
				}
				if !check(fmt.Sprintf("round %d", round)) {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(fail)
	for f := range fail {
		t.Error(f)
	}
	if t.Failed() {
		return
	}
	q2 := advOpen(t, dir)
	for w, m := range models {
		for p, s := range m {
			if s.state != "waiting" {
				continue
			}
			e, ok := q2.At(p)
			if !ok || !e.Waiting() || e.SHA256 != s.sha {
				t.Errorf("w%d: after reopen waiting %s is %v %+v", w, p, ok, e)
			}
		}
	}
}

// ---- 4. Remove and Expire ----------------------------------------------

func TestAdvRemoveKeepsAWaitingFileForSevenDays(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	e := advCommit(t, q, "a/f.txt", []byte("never uploaded"), "")
	if err := q.Remove("a/f.txt"); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.At("a/f.txt"); ok {
		t.Error("a removed file is still at its path")
	}
	if len(q.Waiting()) != 0 || q.Count() != 0 {
		t.Errorf("waiting %d count %d", len(q.Waiting()), q.Count())
	}
	if !advFindBytes(t, dir, e.SHA256) {
		t.Fatal("the bytes of a file deleted before it uploaded are gone at once")
	}
	m := advEntryJSON(t, dir, e.ID)
	if d, _ := m["deleted"].(string); d == "" {
		t.Errorf("entry.json has no deleted time: %v", m)
	}
	q2 := advOpen(t, dir)
	if n, b := q2.Deleted(); n != 1 || b != e.Size {
		t.Errorf("after reopen kept-deleted = %d files %d bytes", n, b)
	}
	q2.Expire(time.Now().Add(queue.DeletedFor - time.Minute))
	if n, _ := q2.Deleted(); n != 1 || !advFindBytes(t, dir, e.SHA256) {
		t.Fatalf("Expire at 7 days minus a minute removed it (%d kept)", n)
	}
	q2.Expire(time.Now().Add(queue.DeletedFor + time.Minute))
	if n, _ := q2.Deleted(); n != 0 {
		t.Errorf("Expire at 7 days plus a minute kept it")
	}
	if advFindBytes(t, dir, e.SHA256) {
		t.Errorf("the bytes are still on disk after expiry")
	}
	if advEntryDirs(t, dir) != 0 {
		t.Errorf("entry folders left")
	}
}

func TestAdvRemoveUploadedDropsAndNeverExpiresWaitingEarly(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	up := advCommit(t, q, "a/up", []byte("uploaded already"), "")
	advUp(t, q, up)
	w := advCommit(t, q, "a/w", []byte("still waiting"), "")
	if err := q.Remove("a/up"); err != nil {
		t.Fatal(err)
	}
	if advFindBytes(t, dir, up.SHA256) {
		t.Error("an uploaded file the person deleted is still on disk")
	}
	// Expire must never touch a live waiting file, whatever the clock.
	q.Expire(time.Now().Add(100 * 365 * 24 * time.Hour))
	if got := advAt(t, q, "a/w"); !got.Waiting() || !advFindBytes(t, dir, w.SHA256) {
		t.Fatal("Expire removed a waiting file that wasn't deleted")
	}
}

func TestAdvDeleteThenRecreateKeepsTheOldCopy(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f.txt", []byte("old, deleted before upload"), "")
	if err := q.Remove("a/f.txt"); err != nil {
		t.Fatal(err)
	}
	v2 := advCommit(t, q, "a/f.txt", []byte("new file with the same name"), "")
	check := func(q *queue.Queue, when string) {
		if got := advAt(t, q, "a/f.txt"); got.ID != v2.ID || !got.Waiting() {
			t.Errorf("%s: a/f.txt is %+v", when, got)
		}
		if n, _ := q.Deleted(); n != 1 {
			t.Errorf("%s: kept-deleted %d", when, n)
		}
		if !advFindBytes(t, dir, v1.SHA256) {
			t.Errorf("%s: the deleted copy's bytes are gone", when)
		}
	}
	check(q, "live")
	check(advOpen(t, dir), "reopened")
	if v2.Base != "" {
		t.Errorf("a recreated file inherited base %q", v2.Base)
	}
}

func TestAdvRemoveFolderPrefixIsExact(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	for _, p := range []string{"a/x", "a/d/y", "ab/x", "a.txt", "a"} {
		advCommit(t, q, p, []byte("c:"+p), "")
	}
	if err := q.Remove("a"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"ab/x", "a.txt"} {
		if e, ok := q.At(p); !ok || !e.Waiting() {
			t.Errorf("Remove(a) touched %s", p)
		}
	}
	for _, p := range []string{"a/x", "a/d/y", "a"} {
		if _, ok := q.At(p); ok {
			t.Errorf("%s survived Remove(a)", p)
		}
	}
	if n, _ := q.Deleted(); n != 3 {
		t.Errorf("kept-deleted %d, want 3", n)
	}
	// Remove, then a move of the folder: the kept copies stay put.
	if err := q.Moved("a", "z"); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.Deleted(); n != 3 {
		t.Errorf("kept-deleted %d after Moved", n)
	}
	q2 := advOpen(t, dir)
	if n, _ := q2.Deleted(); n != 3 {
		t.Errorf("kept-deleted %d after reopen", n)
	}
}

func TestAdvUnderAndIn(t *testing.T) {
	q := advOpen(t, t.TempDir())
	for _, p := range []string{"a/x", "a/d/y", "ab/x", "top"} {
		advCommit(t, q, p, []byte(p), "")
	}
	if !q.Under("a") || !q.Under("a/d") || !q.Under("a/x") || q.Under("a/d/y/z") || q.Under("abc") || !q.Under("ab") {
		t.Errorf("Under: a=%v a/d=%v a/x=%v deeper=%v abc=%v", q.Under("a"), q.Under("a/d"), q.Under("a/x"), q.Under("a/d/y/z"), q.Under("abc"))
	}
	files, dirs := q.In("a")
	if len(files) != 1 || files[0].Path != "a/x" || len(dirs) != 1 || dirs[0] != "d" {
		t.Errorf("In(a) = %v %v", files, dirs)
	}
	files, dirs = q.In("")
	sort.Strings(dirs)
	if len(files) != 1 || files[0].Path != "top" || strings.Join(dirs, ",") != "a,ab" {
		t.Errorf("In(root) = %v %v", files, dirs)
	}
}

// ---- 5. Stage and Commit -----------------------------------------------

type errAfter struct {
	left int
	err  error
}

func (e *errAfter) Read(b []byte) (int, error) {
	if e.left <= 0 {
		return 0, e.err
	}
	n := min(len(b), e.left)
	for i := range n {
		b[i] = 'x'
	}
	e.left -= n
	return n, nil
}

func TestAdvStageShortBodyLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	old := advCommit(t, q, "a/f", []byte("previous version"), "")
	if _, err := q.Stage("f", strings.NewReader("12345"), 10, time.Time{}); err == nil {
		t.Fatal("a body shorter than the declared size was accepted")
	}
	if _, err := q.Stage("f", strings.NewReader("123456789012"), 10, time.Time{}); err == nil {
		t.Fatal("a body longer than the declared size was accepted")
	}
	if _, err := q.Stage("f", io.MultiReader(strings.NewReader("abc"), &errAfter{err: errors.New("connection reset")}), -1, time.Time{}); err == nil {
		t.Fatal("a body that failed halfway was accepted")
	}
	if _, err := q.Stage("f", &errAfter{left: 1 << 20, err: io.ErrUnexpectedEOF}, -1, time.Time{}); err == nil {
		t.Fatal("a cut-off body was accepted")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 || ents[0].Name() != old.ID {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Errorf("leftovers after failed saves: %v", names)
	}
	if got := advAt(t, q, "a/f"); got.ID != old.ID || string(advRead(t, q, got)) != "previous version" {
		t.Errorf("the previous version was touched")
	}
}

func TestAdvStageUnknownSizeAndZeroBytes(t *testing.T) {
	q := advOpen(t, t.TempDir())
	e := advCommit(t, q, "z/empty", nil, "")
	if e.Size != 0 || e.SHA256 != advSHA(nil) {
		t.Errorf("empty file: %+v", e)
	}
	s, err := q.Stage("u", strings.NewReader("unknown length"), -1, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := s.Commit("z/u", "")
	if err != nil || e2.Size != 14 {
		t.Errorf("unknown-size stage: %+v %v", e2, err)
	}
}

func TestAdvReplaceWhileOldIsUploading(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	v1 := advCommit(t, q, "a/f", []byte("one"), "")
	v2 := advCommit(t, q, "a/f", []byte("two!"), "base-ignored-because-one-waits")
	if v2.Base != "" {
		t.Errorf("a replacement of a waiting file takes the waiting one's base (%q), got %q", "", v2.Base)
	}
	// The upload of v1 finishes after v2 replaced it.
	cur, err := q.Uploaded(v1.ID, queue.Cloud{Tag: "md5:v1tag"})
	if err != nil || cur {
		t.Fatalf("Uploaded(old) = %v %v, want false nil", cur, err)
	}
	got := advAt(t, q, "a/f")
	if got.ID != v2.ID || !got.Waiting() || got.Base != "md5:v1tag" {
		t.Errorf("after the old upload: %+v", got)
	}
	// persisted
	if got := advAt(t, advOpen(t, dir), "a/f"); got.Base != "md5:v1tag" || !got.Waiting() {
		t.Errorf("after reopen: %+v", got)
	}
	// a chain of replacements
	v3 := advCommit(t, q, "a/f", []byte("three"), "")
	v4 := advCommit(t, q, "a/f", []byte("four"), "")
	_ = v3
	if _, err := q.Uploaded(v3.ID, queue.Cloud{Tag: "md5:v3tag"}); err != nil {
		t.Fatal(err)
	}
	if got := advAt(t, q, "a/f"); got.ID != v4.ID || got.Base != "md5:v3tag" {
		t.Errorf("chain: %+v", got)
	}
	// replacing an uploaded file takes the cloud's tag as base
	advUp(t, q, advAt(t, q, "a/f"))
	up := advAt(t, q, "a/f")
	v5 := advCommit(t, q, "a/f", []byte("five"), "caller-base")
	if v5.Base != up.Cloud.Tag {
		t.Errorf("replacement of an uploaded file has base %q, want %q", v5.Base, up.Cloud.Tag)
	}
}

func TestAdvUploadedOfUnknownOrDeleted(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	if ok, err := q.Uploaded("no-such-id", queue.Cloud{Tag: "t"}); ok || err != nil {
		t.Errorf("unknown id: %v %v", ok, err)
	}
	e := advCommit(t, q, "a/f", []byte("data"), "")
	if err := q.Remove("a/f"); err != nil {
		t.Fatal(err)
	}
	if ok, err := q.Uploaded(e.ID, queue.Cloud{Tag: "t"}); ok || err != nil {
		t.Errorf("deleted entry: %v %v", ok, err)
	}
	m := advEntryJSON(t, dir, e.ID)
	if m["cloud"] != nil {
		t.Errorf("an upload finishing after the delete wrote a cloud record on the kept file: %v", m["cloud"])
	}
	if n, _ := q.Deleted(); n != 1 {
		t.Errorf("kept-deleted %d", n)
	}
}

func TestAdvAgain(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	e := advCommit(t, q, "a/f", []byte("data"), "")
	advUp(t, q, e)
	if err := q.Again(e.ID); err != nil {
		t.Fatal(err)
	}
	got := advAt(t, q, "a/f")
	if !got.Waiting() || got.Base != "" {
		t.Errorf("after Again: %+v", got)
	}
	if got := advAt(t, advOpen(t, dir), "a/f"); !got.Waiting() {
		t.Errorf("after reopen it isn't waiting: %+v", got)
	}
	if err := q.Again("nope"); err != nil {
		t.Errorf("Again of an unknown id: %v", err)
	}
}

func TestAdvMoveFolderOfManyFilesSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	want := map[string]string{}
	for i := range 40 {
		p := fmt.Sprintf("src/d%d/f%d", i%4, i)
		b := advBody(i, 10+i)
		advCommit(t, q, p, b, "")
		want["dst/"+strings.TrimPrefix(p, "src/")] = advSHA(b)
	}
	if err := q.Moved("src", "dst"); err != nil {
		t.Fatal(err)
	}
	for _, qq := range []*queue.Queue{q, advOpen(t, dir)} {
		if len(qq.Waiting()) != 40 {
			t.Fatalf("waiting %d", len(qq.Waiting()))
		}
		for p, sha := range want {
			e, ok := qq.At(p)
			if !ok || e.SHA256 != sha || !e.Waiting() {
				t.Errorf("%s: %v %+v", p, ok, e)
			}
		}
		if _, ok := qq.At("src/d0/f0"); ok {
			t.Error("old path still there")
		}
		if qq.Under("src") {
			t.Error("Under(src)")
		}
	}
}

func TestAdvSetModTimeAndStageFile(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "from.bin")
	body := advBody(3, 70000)
	_ = os.WriteFile(src, body, 0o644)
	mod := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	s, err := q.StageFile("from.bin", src, mod)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Commit("x/from.bin", "")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(src); !bytes.Equal(b, body) {
		t.Error("StageFile used up or changed the source")
	}
	if e.SHA256 != advSHA(body) || e.Size != int64(len(body)) || !e.ModTime.Equal(mod) {
		t.Errorf("entry: %+v", e)
	}
	// the copy doesn't share bytes with the source (clone or copy): editing the source later changes nothing
	_ = os.WriteFile(src, []byte("changed afterwards"), 0o644)
	if !bytes.Equal(advRead(t, q, e), body) {
		t.Error("the queued copy changed when the source did")
	}
	m2 := mod.Add(time.Hour)
	if err := q.SetModTime("x/from.bin", m2); err != nil {
		t.Fatal(err)
	}
	if got := advAt(t, advOpen(t, dir), "x/from.bin"); !got.ModTime.Equal(m2) {
		t.Errorf("modTime after reopen %v", got.ModTime)
	}
	if err := q.SetModTime("nope", m2); err != nil {
		t.Errorf("SetModTime of an unknown path: %v", err)
	}
	if _, err := q.StageFile("x", filepath.Join(srcDir, "missing"), mod); err == nil {
		t.Error("StageFile of a missing file succeeded")
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("leftovers: %d entries", len(ents))
	}
}

func TestAdvOddNames(t *testing.T) {
	dir := t.TempDir()
	q := advOpen(t, dir)
	names := []string{
		"résumé-ünïcödé.pdf", "re\u0301sume\u0301.pdf", "📦🎉 🚀.bin", "日本語.txt", "a  b   c .txt", "#?%&=+;'\"!@$^()[]{}~`",
		".hidden", "trailing space ", "ملف.txt", "back\\slash.txt", "colon: here", strings.Repeat("n", 255), strings.Repeat("é", 127),
	}
	for i, n := range names {
		p := "odd/" + n
		b := advBody(i, 100+i)
		s, err := q.Stage(n, bytes.NewReader(b), int64(len(b)), time.Time{})
		if err != nil {
			t.Errorf("Stage(%q): %v", n, err)
			continue
		}
		if _, err := s.Commit(p, ""); err != nil {
			t.Errorf("Commit(%q): %v", n, err)
		}
	}
	q2 := advOpen(t, dir)
	for i, n := range names {
		e, ok := q2.At("odd/" + n)
		if !ok {
			// only count it if the first Commit worked
			if _, ok0 := q.At("odd/" + n); ok0 {
				t.Errorf("%q accepted but invisible after a restart", n)
			}
			continue
		}
		if e.SHA256 != advSHA(advBody(i, 100+i)) {
			t.Errorf("%q: wrong content", n)
		}
	}
}

func TestAdvBatchAccounting(t *testing.T) {
	q := advOpen(t, t.TempDir())
	a := advCommit(t, q, "a/a", make([]byte, 10), "")
	advCommit(t, q, "a/b", make([]byte, 20), "")
	advCommit(t, q, "a/c", make([]byte, 30), "")
	if q.Batch() != 60 {
		t.Fatalf("batch %d, want 60", q.Batch())
	}
	_ = q.Remove("a/b")
	if q.Batch() != 40 {
		t.Errorf("after a delete: %d, want 40", q.Batch())
	}
	advCommit(t, q, "a/a", make([]byte, 5), "")
	if q.Batch() != 35 {
		t.Errorf("after a replacement: %d, want 35", q.Batch())
	}
	_ = a
	// A move onto a waiting file retires the target's file; its bytes are no longer to be uploaded.
	q2 := advOpen(t, t.TempDir())
	advCommit(t, q2, "m/f", make([]byte, 100), "")
	advCommit(t, q2, "t/f", make([]byte, 1000), "")
	if err := q2.Moved("m/f", "t/f"); err != nil {
		t.Fatal(err)
	}
	var waiting int64
	for _, e := range q2.Waiting() {
		waiting += e.Size
	}
	if q2.Batch() != waiting {
		t.Errorf("after a move onto a waiting file Batch() = %d but only %d bytes are waiting: status would count %d never-uploaded bytes as done (queue.go:526-529, retire doesn't adjust batch)", q2.Batch(), waiting, q2.Batch()-waiting)
	}
}

// ---- 6. Disk ----------------------------------------------------------------

func TestAdvRoom(t *testing.T) {
	q := advOpen(t, t.TempDir())
	if err := q.Room(1, 1<<62); err == nil {
		t.Error("Room with an impossible spare said yes")
	}
	if err := q.Room(0, 1<<62); err != nil {
		t.Errorf("an empty file needs no room: %v", err)
	}
	if err := q.Room(-1, 1<<62); err != nil {
		t.Errorf("unknown size: %v", err)
	}
	if err := q.Room(10, 0); err != nil {
		t.Errorf("10 bytes with no spare: %v", err)
	}
	if err := q.Room(1<<62, 0); err == nil {
		t.Error("an exabyte fits?")
	}
}

func TestAdvCommitIntoReadOnlyFolderFailsCleanly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	dir := t.TempDir()
	q := advOpen(t, dir)
	old := advCommit(t, q, "a/f", []byte("previous version"), "")
	s, err := q.Stage("f", strings.NewReader("replacement"), 11, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	_, cerr := s.Commit("a/f", "")
	_ = os.Chmod(dir, 0o700)
	if cerr == nil {
		t.Fatal("Commit into a read-only queue folder succeeded")
	}
	s.Discard()
	if got := advAt(t, q, "a/f"); got.ID != old.ID || !got.Waiting() || string(advRead(t, q, got)) != "previous version" {
		t.Errorf("the previous version changed: %+v", got)
	}
	if n := advEntryDirs(t, dir); n != 1 {
		t.Errorf("%d entry folders after a failed commit, want 1", n)
	}
	q2 := advOpen(t, dir)
	if got := advAt(t, q2, "a/f"); got.ID != old.ID {
		t.Errorf("after reopen: %+v", got)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("leftovers after reopen: %d", len(ents))
	}
}

// ---- 7. randomized model ------------------------------------------------

type mFile struct {
	sha      string
	size     int
	uploaded bool
}

func inside(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }

func TestAdvRandomModel(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("LOCKLING_SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		seed = n
	}
	steps := 400
	if v := os.Getenv("LOCKLING_STEPS"); v != "" {
		steps, _ = strconv.Atoi(v)
	}
	t.Logf("seed %d (LOCKLING_SEED=%d to repeat), %d steps", seed, seed, steps)
	r := rand.New(rand.NewPCG(seed, 42))
	dir := t.TempDir()
	q := advOpen(t, dir)
	files := map[string]*mFile{}
	var deleted []string            // sha of each kept-deleted file
	replaced := map[string]string{} // path -> sha of the last unsent version saved over
	var log []string
	note := func(f string, a ...any) {
		log = append(log, fmt.Sprintf(f, a...))
		if len(log) > 25 {
			log = log[1:]
		}
	}
	die := func(f string, a ...any) {
		t.Helper()
		t.Fatalf("seed %d: %s\nlast operations:\n  %s", seed, fmt.Sprintf(f, a...), strings.Join(log, "\n  "))
	}
	sortedKeys := func() []string {
		k := make([]string, 0, len(files))
		for p := range files {
			k = append(k, p)
		}
		sort.Strings(k)
		return k
	}
	groups := []string{"ga", "gb", "gc"}
	randPath := func() string {
		if r.IntN(8) == 0 {
			return fmt.Sprintf("top%d", r.IntN(4))
		}
		p := groups[r.IntN(len(groups))]
		for range r.IntN(3) {
			p += fmt.Sprintf("/d%d", r.IntN(4))
		}
		return p + fmt.Sprintf("/f%d", r.IntN(6))
	}
	check := func(q *queue.Queue, dir, label string) {
		t.Helper()
		list := q.List()
		if len(list) != len(files) {
			die("%s: queue has %d files, model %d", label, len(list), len(files))
		}
		waiting := 0
		for p, m := range files {
			e, ok := q.At(p)
			if !ok {
				die("%s: %s is missing from the queue (uploaded=%v)", label, p, m.uploaded)
			}
			if e.SHA256 != m.sha || e.Size != int64(m.size) {
				die("%s: %s has the wrong content", label, p)
			}
			if e.Waiting() == m.uploaded {
				die("%s: %s waiting=%v, model uploaded=%v", label, p, e.Waiting(), m.uploaded)
			}
			b, err := os.ReadFile(q.File(e))
			if err != nil || advSHA(b) != m.sha {
				die("%s: bytes of %s: %v", label, p, err)
			}
			if !m.uploaded {
				waiting++
			}
		}
		if len(q.Waiting()) != waiting {
			die("%s: Waiting() %d, model %d", label, len(q.Waiting()), waiting)
		}
		if n := len(q.Bin()); n != len(deleted) {
			die("%s: kept-deleted %d, model %d", label, n, len(deleted))
		}
		for p, sha := range replaced {
			if !advFindBytes(t, dir, sha) {
				die("%s: the unsent version of %s that was saved over is gone", label, p)
			}
		}
		for _, sha := range deleted {
			if !advFindBytes(t, dir, sha) {
				die("%s: a file the person deleted before upload is gone from disk (%s)", label, sha[:10])
			}
		}
		if n := advEntryDirs(t, dir); n != len(files)+len(deleted)+len(replaced) {
			die("%s: %d entry folders on disk, model has %d live + %d kept", label, n, len(files), len(deleted))
		}
	}
	for step := 0; step < steps; step++ {
		switch op := r.IntN(100); {
		case op < 32: // save
			p := randPath()
			b := advBody(int(r.Uint32()), r.IntN(3000))
			if r.IntN(10) == 0 {
				b = nil
			}
			note("commit %s (%d bytes)", p, len(b))
			if old := files[p]; old != nil && !old.uploaded && old.size > 0 && old.sha != advSHA(b) {
				replaced[p] = old.sha
			}
			advCommit(t, q, p, b, "")
			files[p] = &mFile{sha: advSHA(b), size: len(b)}
		case op < 48: // uploaded
			for _, p := range sortedKeys() {
				if !files[p].uploaded && r.IntN(3) == 0 {
					e := advAt(t, q, p)
					note("uploaded %s", p)
					if ok, err := q.Uploaded(e.ID, queue.Cloud{Tag: "t"}); !ok || err != nil {
						die("Uploaded %s: %v %v", p, ok, err)
					}
					files[p].uploaded = true
					break
				}
			}
		case op < 53: // the cloud lost it
			for _, p := range sortedKeys() {
				if files[p].uploaded && r.IntN(3) == 0 {
					note("again %s", p)
					if err := q.Again(advAt(t, q, p).ID); err != nil {
						die("Again: %v", err)
					}
					files[p].uploaded = false
					break
				}
			}
		case op < 63: // release
			g := groups[r.IntN(len(groups))]
			if r.IntN(6) == 0 {
				g = fmt.Sprintf("top%d", r.IntN(4))
			}
			all, n := true, 0
			ids := map[string]bool{}
			for p, m := range files {
				if inside(p, g) {
					n++
					if !m.uploaded {
						all = false
					} else {
						ids[advAt(t, q, p).ID] = true
					}
				}
			}
			note("release %s (%d files, all uploaded %v)", g, n, all)
			got, err := q.Release(g, ids)
			if all {
				if err != nil || len(got) != n {
					die("Release(%s): %d files, %v, want %d", g, len(got), err, n)
				}
				for p := range files {
					if inside(p, g) {
						delete(files, p)
					}
				}
			} else if !errors.Is(err, queue.ErrWaiting) || len(got) != 0 {
				die("Release(%s) with waiting files: %v %v", g, got, err)
			}
		case op < 72: // delete a file or a folder
			keys := sortedKeys()
			if len(keys) == 0 {
				continue
			}
			p := keys[r.IntN(len(keys))]
			if r.IntN(3) == 0 {
				p = path.Dir(p)
				if p == "." {
					continue
				}
			}
			note("remove %s", p)
			if err := q.Remove(p); err != nil {
				die("Remove: %v", err)
			}
			for _, k := range sortedKeys() {
				if inside(k, p) {
					if !files[k].uploaded {
						deleted = append(deleted, files[k].sha)
					}
					delete(files, k)
				}
			}
		case op < 82: // move
			keys := sortedKeys()
			if len(keys) == 0 {
				continue
			}
			src := keys[r.IntN(len(keys))]
			var to string
			if d := path.Dir(src); d != "." && r.IntN(2) == 0 {
				src = d
				to = groups[r.IntN(len(groups))] + fmt.Sprintf("/d%d", 10+r.IntN(30))
			} else {
				to = randPath()
			}
			free := !inside(to, src)
			for p := range files {
				if inside(p, to) || inside(to, p) {
					free = false
				}
			}
			if !free {
				continue
			}
			note("move %s -> %s", src, to)
			if err := q.Moved(src, to); err != nil {
				die("Moved: %v", err)
			}
			for _, k := range sortedKeys() {
				if inside(k, src) {
					files[to+strings.TrimPrefix(k, src)] = files[k]
					delete(files, k)
				}
			}
		case op < 86: // clock
			var off time.Duration
			switch r.IntN(3) {
			case 0:
				off = queue.DeletedFor + time.Minute
			case 1:
				off = queue.DeletedFor - time.Minute
			}
			note("expire +%v", off)
			q.Expire(time.Now().Add(off))
			if off > queue.DeletedFor {
				deleted = nil
				clear(replaced)
			}
		case op < 93: // crash and restart
			note("REOPEN")
			q = advOpen(t, dir)
			check(q, dir, "after a restart")
		case op < 97: // a copy of the folder at this instant is what a crash would leave
			note("COPY+OPEN")
			cp := filepath.Join(t.TempDir(), "copy")
			advCopyTree(t, dir, cp)
			check(advOpen(t, cp), cp, "a restart from a copy")
			_ = os.RemoveAll(cp)
		default:
			if n, _ := q.Deleted(); n != len(deleted)+len(replaced) {
				die("kept-deleted %d, model %d", n, len(deleted)+len(replaced))
			}
		}
		if step%25 == 0 {
			check(q, dir, "live")
		}
	}
	check(q, dir, "at the end")
	check(advOpen(t, dir), dir, "at the end after a restart")
}
