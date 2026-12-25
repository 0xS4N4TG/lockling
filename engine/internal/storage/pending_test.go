package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
)

// Files that are still waiting to upload when the drive closes exist
// nowhere else: Finder was told they are saved. Closing must keep them, and
// the next open must show and upload them.
func TestCloseKeepsPendingUploads(t *testing.T) {
	dir := t.TempDir()
	master := vault.NewMasterKey()
	ctl := gate.NewController()
	s := openTest(t, dir, master, ctl)
	if err := s.VFS.WriteFile("done.txt", []byte("uploaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitUploads(t, s)
	ctl.SetPaused(true)
	if err := s.VFS.WriteFile("waiting.txt", []byte("only copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if left := s.Close(300 * time.Millisecond); left != 1 {
		t.Fatalf("Close reported %d files left, want 1", left)
	}
	if _, err := os.Stat(filepath.Join(s.CacheRoot(), "done.txt")); !os.IsNotExist(err) {
		t.Errorf("the decrypted copy of an uploaded file was left behind: %v", err)
	}

	s2 := openTest(t, dir, master, gate.NewController())
	if b, err := s2.VFS.ReadFile("waiting.txt"); err != nil || string(b) != "only copy" {
		t.Fatalf("the waiting file after opening again: %q, %v", b, err)
	}
	waitUploads(t, s2)
	if b, err := s2.VFS.ReadFile("waiting.txt"); err != nil || string(b) != "only copy" {
		t.Fatalf("the waiting file once uploaded: %q, %v", b, err)
	}
	if left := s2.Close(5 * time.Second); left != 0 {
		t.Fatalf("Close reported %d files left, want 0", left)
	}
	if _, err := os.Stat(s2.CacheRoot()); !os.IsNotExist(err) {
		t.Errorf("the cache is still there with nothing waiting: %v", err)
	}

	// Read it from the storage alone, with no cache to help.
	if err := os.RemoveAll(filepath.Join(dir, "cache")); err != nil {
		t.Fatal(err)
	}
	s3 := openTest(t, dir, master, gate.NewController())
	defer s3.Close(time.Second)
	if _, err := s3.Crypt.NewObject(context.Background(), "waiting.txt"); err != nil {
		t.Fatalf("the waiting file never reached the storage: %v", err)
	}
}

// The first read after the upload, for a file in a folder, an edited file
// and an empty one.
func TestWaitingFilesReadBackOnceUploaded(t *testing.T) {
	dir := t.TempDir()
	master := vault.NewMasterKey()
	ctl := gate.NewController()
	s := openTest(t, dir, master, ctl)
	if err := s.VFS.WriteFile("edited.txt", []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitUploads(t, s)
	ctl.SetPaused(true)
	if err := s.VFS.MkdirAll("Trip/Day 1", 0o700); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"edited.txt": "new text", "Trip/Day 1/a: b?.txt": "photo", "empty.txt": ""}
	for name, body := range want {
		if err := s.VFS.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if left := s.Close(300 * time.Millisecond); left != len(want) {
		t.Fatalf("Close reported %d files left, want %d", left, len(want))
	}
	s2 := openTest(t, dir, master, gate.NewController())
	defer s2.Close(5 * time.Second)
	waitUploads(t, s2)
	for name, body := range want {
		if b, err := s2.VFS.ReadFile(name); err != nil || string(b) != body {
			t.Errorf("%s: %q, %v, want %q", name, b, err, body)
		}
		if o, err := s2.Crypt.NewObject(context.Background(), name); err != nil || o.Size() != int64(len(body)) {
			t.Errorf("%s in the storage: %v, %v", name, o, err)
		}
	}
}

// putCached writes a cached file the way rclone lays it out.
func putCached(t *testing.T, dir, name, body string, waiting bool) {
	t.Helper()
	for _, f := range [][2]string{
		{filepath.Join(dir, cacheData, cryptName, name), body},
		{filepath.Join(dir, cacheMeta, cryptName, name), fmt.Sprintf(`{"Size":%d,"Dirty":%v}`, len(body), waiting)},
	} {
		if err := os.MkdirAll(filepath.Dir(f[0]), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f[0], []byte(f[1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func cached(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, cacheData, cryptName, name))
	return string(b)
}

func wantWaiting(t *testing.T, dir string, want int) {
	t.Helper()
	if n, err := WaitingInCache(dir); err != nil || n != want {
		t.Errorf("%s: %d files waiting, %v, want %d", filepath.Base(dir), n, err, want)
	}
}

func TestMoveCache(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "old", "v"), filepath.Join(dir, "new", "v")
	if err := MoveCache(from, to); err != nil {
		t.Fatalf("with no old cache: %v", err)
	}
	putCached(t, from, "Trip/a.jpg", "a", true)
	if err := MoveCache(from, to); err != nil {
		t.Fatal(err)
	}
	if got := cached(to, "Trip/a.jpg"); got != "a" {
		t.Fatalf("moved file: %q", got)
	}
	wantWaiting(t, to, 1)

	// Both places in use, as after going back to an older version.
	putCached(t, from, "Trip/a.jpg", "another a", true) // waiting at both
	putCached(t, from, "Trip/b.jpg", "b", true)
	putCached(t, from, "seen.jpg", "seen", false)
	putCached(t, from, "c.jpg", "newer c", true)
	putCached(t, to, "c.jpg", "uploaded c", false)
	// An earlier move that stopped after the note, before the data.
	putCached(t, from, "d.jpg", "d", true)
	putCached(t, to, "d.jpg", "", true)
	if err := os.Remove(filepath.Join(to, cacheData, cryptName, "d.jpg")); err != nil {
		t.Fatal(err)
	}
	for range 2 { // running it again changes nothing
		if err := MoveCache(from, to); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"Trip/a.jpg": "a", "Trip/b.jpg": "b", "c.jpg": "newer c", "d.jpg": "d", "seen.jpg": ""} {
			if got := cached(to, name); got != want {
				t.Errorf("new %s: %q, want %q", name, got, want)
			}
		}
		if got := cached(from, "Trip/a.jpg"); got != "another a" {
			t.Errorf("the file waiting at both places was lost: %q", got)
		}
		wantWaiting(t, to, 4)
		wantWaiting(t, from, 1)
	}
}
