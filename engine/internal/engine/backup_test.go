package engine

import (
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func (m *mac) backup(t *testing.T) BackupView {
	t.Helper()
	list, err := m.e.Backups()
	if err != nil || len(list) == 0 {
		t.Fatalf("backups: %v %v", list, err)
	}
	return list[0]
}

// backedUp starts a round and waits for its end.
func (m *mac) backedUp(t *testing.T) BackupView {
	t.Helper()
	after := time.Now()
	_ = m.e.RunBackups()
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if v := m.backup(t); v.Done.After(after) && v.State == "idle" || v.Tried.After(after) && v.State == "partial" {
			return v
		}
	}
	t.Fatalf("no round finished: %+v", m.backup(t))
	return BackupView{}
}

func TestBackupCopiesOneWay(t *testing.T) {
	a, b := backupSettle, backupPoll
	backupSettle, backupPoll = 0, 50*time.Millisecond
	t.Cleanup(func() { backupSettle, backupPoll = a, b })
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			m := open(nil)
			src, _ := filepath.EvalSymlinks(t.TempDir())
			old := time.Now().Add(-48 * time.Hour)
			want := map[string][]byte{"a.txt": []byte("one"), "deep/er/b.bin": random(90_000), "empty": {}, "locked.bin": random(3000), "deep/read only.txt": []byte("ro")}
			put := func(rel string, body []byte, when time.Time) {
				f := filepath.Join(src, rel)
				_ = os.MkdirAll(filepath.Dir(f), 0o755)
				if err := os.WriteFile(f, body, 0o644); err != nil {
					t.Fatal(err)
				}
				_ = os.Chtimes(f, when, when)
			}
			for rel, body := range want {
				put(rel, body, old)
			}
			_ = os.Chmod(filepath.Join(src, "deep/read only.txt"), 0o444)
			_ = unix.Chflags(filepath.Join(src, "locked.bin"), unix.UF_IMMUTABLE)
			t.Cleanup(func() { _ = unix.Chflags(filepath.Join(src, "locked.bin"), 0) })
			_ = os.MkdirAll(filepath.Join(src, "no files"), 0o755)
			_ = os.Symlink("/etc/hosts", filepath.Join(src, "link"))
			put("secret.txt", []byte("x"), old)
			_ = os.Chmod(filepath.Join(src, "secret.txt"), 0)

			if err := m.e.AddBackup(src); err != nil {
				t.Fatal(err)
			}
			v := m.backedUp(t)
			if v.Skipped != 1 || v.Failed != 1 || v.Files != 6 {
				t.Errorf("first round: %+v", v)
			}
			check := func(m *mac, when string) {
				t.Helper()
				for rel, body := range want {
					if got, err := load(m.e, path.Join(v.Folder, rel)); err != nil || !bytes.Equal(got, body) {
						t.Errorf("%s: %s: %d bytes, %v", when, rel, len(got), err)
					}
				}
			}
			check(m, "first")
			if _, err := m.tree(t).Lookup(context.Background(), v.Folder+"/no files"); err != nil {
				t.Errorf("an empty folder is missing: %v", err)
			}

			// Nothing changed, nothing is copied, not after a restart either.
			if v = m.backedUp(t); v.Copied != 0 {
				t.Errorf("copied %d files again", v.Copied)
			}
			_ = m.e.Eject()
			m.connect(t)
			if v = m.backedUp(t); v.Copied != 0 {
				t.Errorf("copied %d files again after a restart", v.Copied)
			}

			// One changed, one new, one deleted: its copy stays.
			want["a.txt"], want["new.txt"] = []byte("two"), []byte("new")
			put("a.txt", want["a.txt"], old.Add(time.Hour))
			put("new.txt", want["new.txt"], old)
			_ = os.Remove(filepath.Join(src, "empty"))
			if v = m.backedUp(t); v.Copied != 2 {
				t.Errorf("copied %d files, not 2", v.Copied)
			}
			check(m, "changed")
			if b, err := os.ReadFile(filepath.Join(src, "deep/er/b.bin")); err != nil || !bytes.Equal(b, want["deep/er/b.bin"]) {
				t.Errorf("an original changed: %v", err)
			}

			// The folder goes missing: the copies stay.
			_ = os.Rename(src, src+"-away")
			t.Cleanup(func() { _ = os.Rename(src+"-away", src) })
			_ = m.e.RunBackups()
			for end := time.Now().Add(10 * time.Second); m.backup(t).State != "missing" && time.Now().Before(end); {
				time.Sleep(20 * time.Millisecond)
			}
			if v := m.backup(t); v.State != "missing" {
				t.Errorf("state %q", v.State)
			}
			_ = m.e.man.Flush(context.Background())
			other := open(&m.keys)
			for i := 0; i < 50 && other.paths(t) == ""; i++ {
				time.Sleep(100 * time.Millisecond)
			}
			check(other, "another Mac")
			if err := m.e.RemoveBackup(v.ID); err != nil {
				t.Fatal(err)
			}
			check(m, "not backed up any more")
		})
	}
}

func TestBackupRefusesItsOwnFolders(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	m := open(nil)
	src := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "in"), 0o755)
	for _, bad := range []string{m.cfg.SupportDir, src + "/none", "/etc/hosts"} {
		if err := m.e.AddBackup(bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	if err := m.e.AddBackup(filepath.Join(src, "in")); err == nil {
		t.Errorf("a folder inside a backed up one was accepted")
	}
}
