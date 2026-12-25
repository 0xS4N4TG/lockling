package storage

import (
	"context"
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
