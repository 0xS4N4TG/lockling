package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/vfs"
)

// slowDrive stands in for the network: every delete the drive is asked
// for takes delay, as a Google Drive call does, and is counted.
type slowDrive struct {
	gate.Tracker
	delay   time.Duration
	removes atomic.Int64
	purges  atomic.Int64
}

func (s *slowDrive) Removed(remote string) {
	s.removes.Add(1)
	time.Sleep(s.delay)
	s.Tracker.Removed(remote)
}

func (s *slowDrive) Purged(dir string) {
	s.purges.Add(1)
	time.Sleep(s.delay)
	s.Tracker.Purged(dir)
}

// connectSlow is connectTest with slowDrive between the drive and the
// integrity list.
func connectSlow(t *testing.T, delay time.Duration) (*Engine, client, *slowDrive) {
	t.Helper()
	e, c, _ := newTestEngine(t)
	slow := &slowDrive{delay: delay}
	e.trackerWrap = func(tr gate.Tracker) gate.Tracker { slow.Tracker = tr; return slow }
	var keys Keys
	c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	t.Cleanup(func() { c.do("POST", "/drive/eject", nil, nil) })
	return e, c, slow
}

// fill uploads folders*files small files straight through the encryption
// layer (no upload queue to wait for) and lists them into the item store.
func fill(t *testing.T, e *Engine, prefix string, folders, files int) []string {
	t.Helper()
	st, _ := e.stackOrErr()
	ctx := context.Background()
	var tops []string
	for d := 0; d < folders; d++ {
		top := fmt.Sprintf("%s%02d", prefix, d)
		tops = append(tops, top)
		for f := 0; f < files; f++ {
			p := path.Join(top, fmt.Sprintf("sub%d", f%3), fmt.Sprintf("f%03d.txt", f))
			if _, err := operations.Rcat(ctx, st.Crypt, p, io.NopCloser(bytes.NewReader([]byte("hello "+p))), time.Now(), nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	st.VFS.FlushDirCache()
	tr, err := e.fpTreeOrErr()
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.SyncAll(ctx); err != nil {
		t.Fatal(err)
	}
	return tops
}

func names(t *testing.T, c client, p string) map[string]bool {
	t.Helper()
	var list []FileInfo
	if code := c.do("GET", "/files?path="+p, nil, &list); code != 200 {
		t.Fatalf("list %q: %d", p, code)
	}
	out := map[string]bool{}
	for _, f := range list {
		out[f.Name] = true
	}
	return out
}

// The bug: 26 folders selected in the Files tab and deleted hung, because
// each went in its own request and every file inside was its own Drive
// call, one after another.
func TestDeleteManyBatch(t *testing.T) {
	e, c, slow := connectSlow(t, 5*time.Millisecond)
	tops := fill(t, e, "dir", 26, 6)
	save(t, e, "keep.txt", []byte("stay"))
	waitUploads(t, c)

	var out struct {
		Failed []DeleteFailure `json:"failed"`
	}
	req := append(append([]string{}, tops...), "dir00/sub0", "no-such-thing", "dir01")
	start := time.Now()
	if code := c.do("POST", "/files/delete", map[string]any{"paths": req}, &out); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	t.Logf("26 folders (156 files): %v, %d purge calls, %d file deletes", time.Since(start).Round(time.Millisecond), slow.purges.Load(), slow.removes.Load())
	if len(out.Failed) != 1 || out.Failed[0].Path != "no-such-thing" {
		t.Fatalf("failures: %+v", out.Failed)
	}
	if n := slow.purges.Load(); n != 26 {
		t.Fatalf("each folder should be one Drive call, got %d purges and %d removes", n, slow.removes.Load())
	}
	got := names(t, c, "")
	if len(got) != 1 || !got["keep.txt"] {
		t.Fatalf("after delete: %v", got)
	}
	// Finder's view: nothing left but the file, and nothing comes back.
	tr, _ := e.fpTreeOrErr()
	if err := tr.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	kids, _, err := tr.S.Children(fp.RootID, "", 100)
	if err != nil || len(kids) != 1 || kids[0].Name != "keep.txt" {
		t.Fatalf("store after delete: %v %v", kids, err)
	}
	// The whole drive can't go in a batch either.
	if code := c.do("POST", "/files/delete", map[string]any{"paths": []string{"keep.txt", "/"}}, nil); code != 400 {
		t.Fatalf("deleting the root: %d", code)
	}
	// The single form still answers with the error itself.
	if code := c.do("POST", "/files/delete", map[string]string{"path": "nope"}, nil); code != 404 {
		t.Fatalf("single missing: %d", code)
	}
	if code := c.do("POST", "/files/delete", map[string]string{"path": "keep.txt"}, nil); code != 200 {
		t.Fatalf("single: %d", code)
	}
	if got := names(t, c, ""); len(got) != 0 {
		t.Fatalf("after single delete: %v", got)
	}
}

// A folder deleted in one Drive call must leave the signed file list
// knowing every file in it is gone: no "missing" warnings, now or after
// the next unlock (which replays the journal on this Mac).
func TestPurgeKeepsIntegrityListRight(t *testing.T) {
	e, c, cfg := connectTest(t)
	fill(t, e, "gone", 2, 9)
	fill(t, e, "stay", 1, 4)
	if failed, err := e.DeleteMany(context.Background(), []string{"gone00", "gone01/sub1"}); err != nil || len(failed) != 0 {
		t.Fatalf("delete: %v %v", failed, err)
	}
	check := func(when string) {
		t.Helper()
		st, _ := e.stackOrErr()
		e.mu.Lock()
		man := e.man
		e.mu.Unlock()
		if err := man.Verify(context.Background(), st.ListData); err != nil {
			t.Fatal(err)
		}
		if p := man.Problems(); len(p) != 0 {
			t.Fatalf("%s: integrity problems after purge: %+v", when, p)
		}
		// What is left still opens (its entry is intact).
		if b, err := load(e, "stay00/sub0/f000.txt"); err != nil || string(b) != "hello stay00/sub0/f000.txt" {
			t.Fatalf("%s: read kept file: %q %v", when, b, err)
		}
		if b, err := load(e, "gone01/sub0/f000.txt"); err != nil || len(b) == 0 {
			t.Fatalf("%s: read sibling of a deleted folder: %v", when, err)
		}
		if _, err := st.VFS.Stat("gone01/sub1"); err == nil {
			t.Fatalf("%s: deleted folder is still there", when)
		}
	}
	check("right away")

	// Lock and unlock: the journal is replayed, then Drive is compared.
	var keys Keys
	c.do("POST", "/vault/unlock", map[string]string{"password": "a good long password"}, &keys)
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("reconnect: %d", code)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		s := e.Status()
		if s.Integrity != nil && !s.Integrity.Checking {
			if len(s.Integrity.Problems) != 0 || s.Integrity.Error != "" {
				t.Fatalf("after unlock: %+v", s.Integrity)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("integrity check didn't finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
	check("after unlock")
	_ = cfg
}

// Deleting a folder with a file in it that hasn't uploaded: the upload is
// held off, so the folder still goes in one call and nothing comes back. The
// file itself is kept on this Mac, because no bin has it.
func TestDeleteFolderWithUploadPending(t *testing.T) {
	e, c, slow := connectSlow(t, 5*time.Millisecond)
	fill(t, e, "busy", 1, 24)
	st, _ := e.stackOrErr()
	e.SetPaused(true)
	save(t, e, "busy00/new.txt", []byte("not uploaded yet"))
	if e.Status().PendingUploads != 1 {
		t.Fatal("expected the new file to be waiting to upload")
	}
	start := time.Now()
	if failed, err := e.DeleteMany(context.Background(), []string{"busy00"}); err != nil || len(failed) != 0 {
		t.Fatalf("delete: %v %v", failed, err)
	}
	took := time.Since(start)
	t.Logf("24 files with an upload pending: %v, %d file deletes, %d purges", took.Round(time.Millisecond), slow.removes.Load(), slow.purges.Load())
	if slow.purges.Load() != 1 || slow.removes.Load() != 0 {
		t.Fatalf("want one purge and no file deletes, got %d and %d", slow.purges.Load(), slow.removes.Load())
	}
	if s := e.Status(); s.PendingUploads != 0 || s.KeptDeleted != 1 {
		t.Fatalf("%d waiting and %d kept, want 0 and 1", s.PendingUploads, s.KeptDeleted)
	}
	e.SetPaused(false)
	waitUploads(t, c)
	time.Sleep(300 * time.Millisecond)
	st.VFS.FlushDirCache()
	if got := names(t, c, ""); len(got) != 0 {
		t.Fatalf("something came back: %v", got)
	}
}

// removeAllOld is the delete the Files tab used before: one Drive call
// per file, one after another.
func removeAllOld(v *vfs.VFS, p string) error {
	infos, err := v.ReadDir(p)
	if err != nil {
		return err
	}
	for _, fi := range infos {
		c := path.Join(p, fi.Name())
		if fi.IsDir() {
			err = removeAllOld(v, c)
		} else {
			err = v.Remove(c)
		}
		if err != nil {
			return err
		}
	}
	return v.Remove(p)
}

// TestDeleteSpeed measures the same delete three ways with a 20 ms
// "Drive call": the old way, the new way, and the new way when an upload
// forces file-by-file removal. Run with -v to see the numbers.
func TestDeleteSpeed(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	const folders, files, delay = 26, 20, 20 * time.Millisecond
	e, c, slow := connectSlow(t, delay)
	st, _ := e.stackOrErr()

	tops := fill(t, e, "old", folders, files)
	start := time.Now()
	for _, p := range tops {
		if err := removeAllOld(st.VFS, p); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Since(start)
	oldCalls := slow.removes.Swap(0)

	tops = fill(t, e, "new", folders, files)
	start = time.Now()
	if failed, err := e.DeleteMany(context.Background(), tops); err != nil || len(failed) != 0 {
		t.Fatalf("delete: %v %v", failed, err)
	}
	fast := time.Since(start)
	fastCalls := slow.purges.Swap(0) + slow.removes.Swap(0)

	tops = fill(t, e, "mid", folders, files)
	save(t, e, "uploading.bin", bytes.Repeat([]byte("x"), 1000))
	// Make every folder count as busy: put the pending file inside each.
	for _, p := range tops {
		save(t, e, p+"/pending.txt", []byte("x"))
	}
	start = time.Now()
	if failed, err := e.DeleteMany(context.Background(), tops); err != nil || len(failed) != 0 {
		t.Fatalf("delete: %v %v", failed, err)
	}
	mid := time.Since(start)
	midCalls := slow.purges.Swap(0) + slow.removes.Swap(0)
	waitUploads(t, c)

	t.Logf("delete %d folders, %d files, %v per Drive call", folders, folders*files, delay)
	t.Logf("  before (one file at a time):        %8v  %4d calls", old.Round(time.Millisecond), oldCalls)
	t.Logf("  after  (folder = one call, 8 wide): %8v  %4d calls  %.0fx", fast.Round(time.Millisecond), fastCalls, float64(old)/float64(fast))
	t.Logf("  after, uploads pending (8 wide):    %8v  %4d calls  %.1fx", mid.Round(time.Millisecond), midCalls, float64(old)/float64(mid))
	if fast*2 > old || mid*2 > old {
		t.Fatalf("not 2x faster: before %v, after %v / %v", old, fast, mid)
	}
}
