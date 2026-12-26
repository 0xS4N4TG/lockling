package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fastBackup(t testing.TB) {
	a, b := backupSettle, backupPoll
	backupSettle, backupPoll = 0, 50*time.Millisecond
	t.Cleanup(func() { backupSettle, backupPoll = a, b })
}

// round waits for the round that began after now to end, however it ends.
func (m *mac) round(t *testing.T, within time.Duration) BackupView {
	t.Helper()
	after := time.Now()
	_ = m.e.RunBackups()
	time.Sleep(100 * time.Millisecond)
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		v := m.backup(t)
		if v.State == "idle" && v.Done.After(after) || v.State == "partial" && v.Tried.After(after) || v.State == "error" || v.State == "missing" {
			return v
		}
	}
	t.Fatalf("no round ended: %+v", m.backup(t))
	return BackupView{}
}

func writeAt(t testing.TB, p string, body []byte, when time.Time) {
	t.Helper()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, when, when)
}

// A round that couldn't copy a file still sets "Done" (= last backed up).
func TestBreakBackupDoneDespiteFailedFile(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(src, "good.txt"), []byte("good"), old)
	writeAt(t, filepath.Join(src, "unreadable.txt"), []byte("secret thing"), old)
	if err := os.Chmod(filepath.Join(src, "unreadable.txt"), 0); err != nil {
		t.Fatal(err)
	}
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	t.Logf("view: state=%s done=%v files=%d copied=%d failed=%d problems=%v", v.State, v.Done, v.Files, v.Copied, v.Failed, v.Problems)
	if v.Failed > 0 && !v.Done.IsZero() {
		t.Errorf("Done (last backed up) is set although %d file(s) failed: %v", v.Failed, v.Problems)
	}
}

// A file that keeps growing is never backed up, yet the round says it is done.
func TestBreakBackupGrowingFileNeverCopied(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(src, "a.txt"), []byte("a"), old)
	log := filepath.Join(src, "app.log")
	writeAt(t, log, bytes.Repeat([]byte("x"), 1<<20), old)
	stop := make(chan struct{})
	go func() {
		f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		defer f.Close()
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = f.Write([]byte("line\n"))
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer close(stop)
	backupSettle = 0
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		v := m.round(t, 60*time.Second)
		t.Logf("round %d: state=%s done=%v copied=%d failed=%d problems=%v", i, v.State, !v.Done.IsZero(), v.Copied, v.Failed, v.Problems)
		if v.Failed > 0 && !v.Done.IsZero() {
			t.Errorf("round %d claims done with %d failed: %v", i, v.Failed, v.Problems)
			break
		}
	}
	if _, err := load(m.e, path.Join(m.backup(t).Folder, "app.log")); err != nil {
		t.Logf("app.log is not in the cloud after 3 rounds: %v", err)
	}
}

// The upload queue gives up a copy whose bytes went bad on this Mac, on the
// grounds that the app sends it again from Finder's copy. A backup copy has
// no Finder copy: the file is then never uploaded, and later rounds skip it.
func TestBreakBackupDamagedQueueCopyIsNeverResent(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	body := random(50_000)
	writeAt(t, filepath.Join(src, "important.bin"), body, old)
	writeAt(t, filepath.Join(src, "other.bin"), random(1000), old)
	m.pauseUp(t)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	// wait for the copy to be in the queue
	for end := time.Now().Add(20 * time.Second); m.e.up.q.Count() < 2 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	hit := 0
	for _, e := range m.e.up.q.List() {
		if e.Name == "important.bin" {
			f := m.e.up.q.File(e)
			b, _ := os.ReadFile(f)
			b[10] ^= 0xff // same size, other content: a bad sector
			if err := os.WriteFile(f, b, 0o600); err != nil {
				t.Fatal(err)
			}
			hit++
		}
	}
	if hit != 1 {
		t.Fatalf("queue: %+v", m.e.up.q.List())
	}
	m.resumeUp(t)
	v := m.round(t, 60*time.Second)
	t.Logf("after damage: state=%s done=%v copied=%d failed=%d problems=%v", v.State, !v.Done.IsZero(), v.Copied, v.Failed, v.Problems)
	v = m.round(t, 60*time.Second)
	t.Logf("second round: state=%s done=%v copied=%d failed=%d", v.State, !v.Done.IsZero(), v.Copied, v.Failed)
	m.idle(t, 30*time.Second)
	got, err := load(m.e, path.Join(v.Folder, "important.bin"))
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("important.bin isn't in the backup (%d bytes, err=%v) but the round says Done=%v state=%s failed=%d", len(got), err, v.Done, v.State, v.Failed)
	}
	raw := rawCloud(t, m)
	t.Logf("cloud objects: %d", len(raw))
}

// Two Macs with the same name back up folders with the same name: they write
// into one folder in the cloud.
func TestBreakBackupSameMacNameCollides(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	a := open(nil)
	b := open(&a.keys)
	srcA, _ := filepath.EvalSymlinks(t.TempDir())
	srcB, _ := filepath.EvalSymlinks(t.TempDir())
	srcA, srcB = filepath.Join(srcA, "Documents"), filepath.Join(srcB, "Documents")
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(srcA, "notes.txt"), []byte("A's notes - precious"), old)
	writeAt(t, filepath.Join(srcB, "notes.txt"), []byte("B's notes - different!!"), old.Add(time.Minute))
	if err := a.e.AddBackup(srcA); err != nil {
		t.Fatal(err)
	}
	if err := b.e.AddBackup(srcB); err != nil {
		t.Fatal(err)
	}
	va := a.round(t, 60*time.Second)
	a.idle(t, 30*time.Second)
	vb := b.round(t, 60*time.Second)
	b.idle(t, 30*time.Second)
	t.Logf("A folder %q, B folder %q", va.Folder, vb.Folder)
	for i := 0; i < 2; i++ {
		va = a.round(t, 60*time.Second)
		a.idle(t, 30*time.Second)
		vb = b.round(t, 60*time.Second)
		b.idle(t, 30*time.Second)
		t.Logf("again: A copied %d, B copied %d", va.Copied, vb.Copied)
	}
	t.Logf("A sees %q", a.paths(t))
	t.Logf("B sees %q", b.paths(t))
	if va.Folder == vb.Folder {
		raw := rawCloud(t, a)
		var all []string
		for k, v := range raw {
			all = append(all, fmt.Sprintf("%s=%d", k, len(v)))
		}
		t.Logf("both Macs write to %q (test artefact unless two real Macs share a name); objects: %s", va.Folder, strings.Join(all, ","))
	}
	_ = context.Background
	_ = runtime.NumGoroutine
}

// attachDisk makes a small disk image and mounts it at mnt.
func attachDisk(t testing.TB, mnt string, mb int) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "d.dmg")
	if out, err := exec.Command("hdiutil", "create", "-size", fmt.Sprintf("%dm", mb), "-fs", "HFS+", "-volname", "BrkDisk", img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create: %v %s", err, out)
	}
	_ = os.MkdirAll(mnt, 0o755)
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil attach: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("hdiutil", "detach", "-force", mnt).Run() })
}

// A folder on another disk inside the chosen one is skipped without a word.
func TestBreakBackupOtherDiskSilentlySkipped(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(src, "a.txt"), []byte("a"), old)
	attachDisk(t, filepath.Join(src, "usb"), 10)
	for i := 0; i < 5; i++ {
		writeAt(t, filepath.Join(src, "usb", fmt.Sprintf("photo%d.jpg", i)), random(2000), old)
	}
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	t.Logf("view: state=%s done=%v files=%d copied=%d skipped=%d failed=%d cloudOnly=%d problems=%v", v.State, !v.Done.IsZero(), v.Files, v.Copied, v.Skipped, v.Failed, v.CloudOnly, v.Problems)
	m.idle(t, 30*time.Second)
	missing := 0
	for i := 0; i < 5; i++ {
		if _, err := load(m.e, path.Join(v.Folder, "usb", fmt.Sprintf("photo%d.jpg", i))); err != nil {
			missing++
		}
	}
	if missing > 0 && !v.Done.IsZero() && v.Skipped+v.OtherDisk == 0 && v.Failed == 0 && len(v.Problems) == 0 {
		t.Errorf("%d files of the other disk are not in the backup; the round says done and mentions nothing", missing)
	}
}

func (m *mac) has(t *testing.T, p string, want []byte) bool {
	t.Helper()
	got, err := load(m.e, p)
	return err == nil && bytes.Equal(got, want)
}

// File -> folder and folder -> file, renames, case changes, odd names.
func TestBreakBackupShapeChanges(t *testing.T) {
	fastBackup(t)
	quick(t)
	for _, prov := range []string{"r2", "drive"} {
		t.Run(prov, func(t *testing.T) {
			open, _ := cloudFor(t, prov)
			m := open(nil)
			src, _ := filepath.EvalSymlinks(t.TempDir())
			old := time.Now().Add(-time.Hour)
			content := map[string][]byte{}
			put := func(rel string, body []byte) {
				content[rel] = body
				writeAt(t, filepath.Join(src, rel), body, old)
			}
			put("thing", []byte("was a file"))
			put("dir/inner.txt", []byte("inner"))
			put("Case.txt", []byte("case"))
			put("emoji 😀 – ünï.txt", []byte("emoji"))
			put("nfd-é.txt", []byte("nfd"))         // NFD
			put("trailing space .txt", []byte("x")) // odd
			put(".hidden", []byte("hidden"))
			put("._appledouble", []byte("this is a user file called ._appledouble"))
			put("name with : colon.txt", []byte("colon"))
			put("a/b/c/d/e/f/g/h/deep.txt", []byte("deep"))
			if err := m.e.AddBackup(src); err != nil {
				t.Fatal(err)
			}
			v := m.round(t, 60*time.Second)
			m.idle(t, 30*time.Second)
			folder := v.Folder
			t.Logf("first: files=%d copied=%d failed=%d problems=%v", v.Files, v.Copied, v.Failed, v.Problems)
			for rel, b := range content {
				if !m.has(t, path.Join(folder, rel), b) {
					t.Logf("MISSING after round 1: %q", rel)
				}
			}
			// shape changes
			_ = os.Remove(filepath.Join(src, "thing"))
			put("thing/new1.txt", []byte("now a folder"))
			put("thing/new2.txt", []byte("now a folder 2"))
			_ = os.RemoveAll(filepath.Join(src, "dir"))
			put("dir", []byte("was a folder"))
			_ = os.Rename(filepath.Join(src, "Case.txt"), filepath.Join(src, "case.txt"))
			content["case.txt"] = content["Case.txt"]
			v = m.round(t, 60*time.Second)
			m.idle(t, 30*time.Second)
			t.Logf("second: state=%s done=%v files=%d copied=%d failed=%d problems=%v", v.State, !v.Done.IsZero(), v.Files, v.Copied, v.Failed, v.Problems)
			miss := []string{}
			for _, rel := range []string{"thing/new1.txt", "thing/new2.txt", "dir", "case.txt"} {
				if !m.has(t, path.Join(folder, rel), content[rel]) {
					miss = append(miss, rel)
				}
			}
			if len(miss) > 0 {
				t.Logf("not in backup after shape change: %v (failed=%d, done set=%v)", miss, v.Failed, !v.Done.IsZero())
			}
			// the old content must still be recoverable somewhere
			if len(miss) > 0 && v.Failed == 0 {
				t.Errorf("files missing from the backup with nothing reported: %v", miss)
			}
			if len(miss) > 0 && !v.Done.IsZero() && v.Failed > 0 {
				t.Errorf("Done set although %d files couldn't be copied (%v): %v", v.Failed, miss, v.Problems)
			}
			// a third round: does it get better?
			v = m.round(t, 60*time.Second)
			m.idle(t, 30*time.Second)
			miss = nil
			for rel, b := range content {
				if rel == "thing" || strings.HasPrefix(rel, "dir/") {
					continue
				}
				if !m.has(t, path.Join(folder, rel), b) {
					miss = append(miss, rel)
				}
			}
			t.Logf("third: failed=%d missing=%v problems=%v", v.Failed, miss, v.Problems)
		})
	}
}

func TestBreakBackupThousandsOfSmallFiles(t *testing.T) {
	fastBackup(t)
	quick(t)
	n := 3000
	if s := os.Getenv("BREAK_N"); s != "" {
		fmt.Sscan(s, &n)
	}
	prov := "r2"
	if s := os.Getenv("BREAK_P"); s != "" {
		prov = s
	}
	open, _ := cloudFor(t, prov)
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	want := map[string][]byte{}
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("d%02d/sub%d/f%05d.txt", i%20, i%7, i)
		b := []byte(fmt.Sprintf("file %d %x", i, random(8)))
		want[rel] = b
		writeAt(t, filepath.Join(src, rel), b, old)
	}
	before := runtime.NumGoroutine()
	start := time.Now()
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 10*time.Minute)
	t.Logf("%s: first round of %d files: %v (copied %d, failed %d, state %s)", prov, n, time.Since(start).Round(time.Millisecond), v.Copied, v.Failed, v.State)
	m.idle(t, 10*time.Minute)
	t.Logf("%s: all uploaded after %v", prov, time.Since(start).Round(time.Millisecond))
	time.Sleep(2 * time.Second)
	t.Logf("goroutines before %d, after backup and upload, before any read: %d", before, runtime.NumGoroutine())
	start = time.Now()
	v = m.round(t, 10*time.Minute)
	t.Logf("no-change round: %v (copied %d)", time.Since(start).Round(time.Millisecond), v.Copied)
	if v.Copied != 0 {
		t.Errorf("copied %d again", v.Copied)
	}
	bad := 0
	for rel, b := range want {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d files missing or wrong", bad, n)
	}
	// edit 100 files, delete 100
	for i := 0; i < 100; i++ {
		rel := fmt.Sprintf("d%02d/sub%d/f%05d.txt", i%20, i%7, i)
		b := []byte(fmt.Sprintf("edited %d %x", i, random(8)))
		want[rel] = b
		writeAt(t, filepath.Join(src, rel), b, old.Add(time.Minute))
		_ = os.Remove(filepath.Join(src, fmt.Sprintf("d%02d/sub%d/f%05d.txt", (i+100)%20, (i+100)%7, i+100)))
	}
	start = time.Now()
	v = m.round(t, 10*time.Minute)
	m.idle(t, 10*time.Minute)
	t.Logf("100 edits round: %v copied=%d", time.Since(start).Round(time.Millisecond), v.Copied)
	bad = 0
	for rel, b := range want {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("after edits %d of %d files missing or wrong", bad, n)
	}
	time.Sleep(time.Second)
	t.Logf("goroutines before %d after %d", before, runtime.NumGoroutine())
}

// A damaged original (zeroed, truncated, encrypted by something nasty) replaces
// the good copy at the next round. Is the good one still recoverable?
func TestBreakBackupOverwriteKeepsOldVersion(t *testing.T) {
	fastBackup(t)
	quick(t)
	for _, prov := range which(t) {
		t.Run(prov, func(t *testing.T) {
			open, _ := cloudFor(t, prov)
			m := open(nil)
			src, _ := filepath.EvalSymlinks(t.TempDir())
			old := time.Now().Add(-2 * time.Hour)
			good := append([]byte("GOOD-VERSION-"), random(5000)...)
			writeAt(t, filepath.Join(src, "thesis.doc"), good, old)
			if err := m.e.AddBackup(src); err != nil {
				t.Fatal(err)
			}
			v := m.round(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			dst := path.Join(v.Folder, "thesis.doc")
			if !m.has(t, dst, good) {
				t.Fatalf("first copy missing")
			}
			bad := make([]byte, len(good)) // zeroed: same size, new time
			writeAt(t, filepath.Join(src, "thesis.doc"), bad, old.Add(time.Hour))
			v = m.round(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			if !m.has(t, dst, bad) {
				t.Logf("the copy was not replaced")
			}
			vers, err := m.e.Versions(context.Background(), dst)
			t.Logf("versions of the copy: %d (%v)", len(vers), err)
			trash, _ := m.e.Trash(context.Background())
			t.Logf("bin entries: %d", len(trash))
			recoverable := false
			for _, ver := range vers {
				if !ver.Current {
					recoverable = true
				}
			}
			for _, it := range trash {
				if it.Name == "thesis.doc" {
					recoverable = true
				}
			}
			if !recoverable && prov != "r2" {
				t.Logf("(%s: the fake keeps no versions here; the real service does, so not counted)", prov)
			}
			if !recoverable && prov == "r2" {
				t.Errorf("the only good copy of thesis.doc was overwritten by a zeroed original at the next round, and no old version or bin entry is left (%s)", prov)
			}
		})
	}
}

func manyFiles(t *testing.T, src string, n int, tag string) map[string][]byte {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	out := map[string][]byte{}
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("d%d/f%04d.txt", i%10, i)
		b := []byte(fmt.Sprintf("%s %d %x", tag, i, random(6)))
		out[rel] = b
		writeAt(t, filepath.Join(src, rel), b, old)
	}
	return out
}

// Quit (eject) in the middle of a round, start again: everything must end up
// in the backup, no goroutines are left behind, nothing claims "done" early.
func TestBreakBackupQuitMidRound(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	want := manyFiles(t, src, 400, "quit")
	g0 := runtime.NumGoroutine()
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if v := m.backup(t); v.State == "copying" || v.State == "uploading" {
			break
		}
	}
	v := m.backup(t)
	t.Logf("quitting while %s (copied %d)", v.State, v.Copied)
	if !v.Done.IsZero() {
		t.Errorf("Done set before the first round finished: %+v", v)
	}
	start := time.Now()
	_ = m.e.Eject()
	t.Logf("eject took %v", time.Since(start))
	time.Sleep(500 * time.Millisecond)
	m.connect(t)
	v = m.round(t, 120*time.Second)
	m.idle(t, 120*time.Second)
	bad := 0
	for rel, b := range want {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d files missing from the backup after quitting mid-round and starting again (done=%v failed=%d)", bad, len(want), !v.Done.IsZero(), v.Failed)
	}
	_ = m.e.Eject()
	time.Sleep(time.Second)
	t.Logf("goroutines: %d before, %d after eject", g0, runtime.NumGoroutine())
}

// The copies are deleted in Lockling while a round runs.
func TestBreakBackupCopiesDeletedDuringRound(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	want := manyFiles(t, src, 300, "del")
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if v := m.backup(t); v.Copied > 20 || v.State == "uploading" {
			break
		}
	}
	v := m.backup(t)
	t.Logf("deleting the whole backup folder while %s (copied %d)", v.State, v.Copied)
	err := m.e.Delete(path.Dir(v.Folder))
	t.Logf("delete: %v", err)
	v2 := m.round(t, 120*time.Second)
	t.Logf("round after: state=%s copied=%d failed=%d problems=%v", v2.State, v2.Copied, v2.Failed, v2.Problems)
	v3 := m.round(t, 120*time.Second)
	m.idle(t, 120*time.Second)
	t.Logf("next round: state=%s copied=%d failed=%d problems=%v", v3.State, v3.Copied, v3.Failed, v3.Problems)
	bad := 0
	for rel, b := range want {
		if !m.has(t, path.Join(v3.Folder, rel), b) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d files missing after the copies were deleted and two rounds ran", bad, len(want))
	}
}

// The item store is rebuilt (deleted) between rounds.
func TestBreakBackupItemStoreRebuilt(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	want := manyFiles(t, src, 30, "rebuild")
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	folder := v.Folder
	_ = m.e.Eject()
	_ = os.Remove(m.e.itemsFile(m.keys.VaultID))
	m.connect(t)
	v = m.round(t, 120*time.Second)
	t.Logf("after rebuild: state=%s copied=%d failed=%d", v.State, v.Copied, v.Failed)
	// edit one file but keep its size and (to the second) its time
	rel := "d3/f0003.txt"
	body := bytes.Repeat([]byte("Z"), len(want[rel]))
	st, _ := os.Stat(filepath.Join(src, rel))
	writeAt(t, filepath.Join(src, rel), body, st.ModTime().Add(300*time.Millisecond))
	_ = m.e.Eject()
	_ = os.Remove(m.e.itemsFile(m.keys.VaultID))
	m.connect(t)
	v = m.round(t, 120*time.Second)
	m.idle(t, 120*time.Second)
	t.Logf("after second rebuild: copied=%d", v.Copied)
	if got, _ := load(m.e, path.Join(folder, rel)); !bytes.Equal(got, body) {
		t.Errorf("an edit within the same second (same size) isn't in the backup after the item store was rebuilt: done=%v copied=%d", !v.Done.IsZero(), v.Copied)
	}
}

// Same size, same time to the nanosecond, other content (cp -p, rsync -t,
// restoring from another backup, touch -r).
func TestBreakBackupSameSizeSameTimeMissed(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	f := filepath.Join(src, "ledger.xlsx")
	writeAt(t, f, bytes.Repeat([]byte("A"), 4096), old)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	writeAt(t, f, bytes.Repeat([]byte("B"), 4096), old) // content changed, time put back
	v = m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	got, _ := load(m.e, path.Join(v.Folder, "ledger.xlsx"))
	if !bytes.Equal(got, bytes.Repeat([]byte("B"), 4096)) {
		t.Errorf("content changed with size and mtime kept: the backup still has the old content, round says done=%v copied=%d failed=%d", !v.Done.IsZero(), v.Copied, v.Failed)
	}
}

// How long does quitting take while a round copies, against quitting while idle?
func TestBreakBackupEjectTime(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	start := time.Now()
	_ = m.e.Eject()
	idleT := time.Since(start)
	m.connect(t)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	manyFiles(t, src, 400, "ejt")
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if v := m.backup(t); v.State == "copying" || v.State == "uploading" {
			break
		}
	}
	st := m.backup(t).State
	start = time.Now()
	if os.Getenv("BREAK_DUMP") != "" {
		go func() {
			time.Sleep(6 * time.Second)
			buf := make([]byte, 1<<20)
			n := runtime.Stack(buf, true)
			os.WriteFile(os.Getenv("BREAK_DUMP"), buf[:n], 0o644)
		}()
	}
	_ = m.e.Eject()
	busy := time.Since(start)
	t.Logf("eject idle: %v; eject while backup %s: %v", idleT.Round(time.Millisecond), st, busy.Round(time.Millisecond))
	if busy > 8*time.Second {
		t.Errorf("quitting took %v while a backup round was %s (idle: %v)", busy.Round(time.Millisecond), st, idleT.Round(time.Millisecond))
	}
}

// The cloud is down during the round: nothing may be called backed up; when it
// comes back everything arrives.
func TestBreakBackupOfflineThenOnline(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, n := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	want := manyFiles(t, src, 60, "offline")
	n.down.Store(true)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * time.Second)
	v := m.backup(t)
	t.Logf("while down: state=%s done=%v copied=%d err=%q", v.State, !v.Done.IsZero(), v.Copied, v.Error)
	if !v.Done.IsZero() {
		t.Errorf("claims backed up while the cloud was down")
	}
	n.down.Store(false)
	v = m.round(t, 180*time.Second)
	m.idle(t, 120*time.Second)
	bad := 0
	for rel, b := range want {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			bad++
		}
	}
	t.Logf("after: state=%s done=%v missing=%d", v.State, !v.Done.IsZero(), bad)
	if bad > 0 {
		t.Errorf("%d files missing after the cloud came back", bad)
	}
}

// Symlink loop, unreadable folder, a directory that is a mount point of the
// same disk via a firmlink-like alias, hard links, huge name.
func TestBreakBackupHostileTree(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(src, "a/real.txt"), []byte("real"), old)
	_ = os.Symlink("..", filepath.Join(src, "a/loop"))
	_ = os.Symlink(src, filepath.Join(src, "toself"))
	_ = os.Symlink("real.txt", filepath.Join(src, "a/rel-link"))
	writeAt(t, filepath.Join(src, "closed/inside.txt"), []byte("inside a locked folder"), old)
	_ = os.Chmod(filepath.Join(src, "closed"), 0)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, "closed"), 0o755) })
	_ = os.Link(filepath.Join(src, "a/real.txt"), filepath.Join(src, "hard.txt"))
	long := strings.Repeat("n", 250) + ".txt"
	writeAt(t, filepath.Join(src, long), []byte("long name"), old)
	tooLong := strings.Repeat("m", 255)
	writeAt(t, filepath.Join(src, tooLong), []byte("name at the limit"), old)
	_ = os.MkdirAll(filepath.Join(src, strings.Repeat("deep/", 60)), 0o755)
	writeAt(t, filepath.Join(src, strings.Repeat("deep/", 60), "bottom.txt"), []byte("bottom"), old)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	v := m.round(t, 120*time.Second)
	m.idle(t, 120*time.Second)
	t.Logf("round took %v: state=%s done=%v files=%d copied=%d skipped=%d failed=%d problems=%v", time.Since(start).Round(time.Millisecond), v.State, !v.Done.IsZero(), v.Files, v.Copied, v.Skipped, v.Failed, v.Problems)
	for _, rel := range []string{"a/real.txt", "hard.txt", long, tooLong, strings.Repeat("deep/", 60) + "bottom.txt"} {
		if !m.has(t, path.Join(v.Folder, rel), mustRead(t, filepath.Join(src, rel))) {
			t.Logf("not in the backup: %.60s (failed=%d problems=%v)", rel, v.Failed, v.Problems)
		}
	}
	if v.Failed == 0 && !m.has(t, path.Join(v.Folder, "closed/inside.txt"), []byte("inside a locked folder")) {
		t.Errorf("a folder that couldn't be read is silently missing")
	}
}

func mustRead(t *testing.T, p string) []byte {
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// attachCS mounts a case-sensitive disk image at mnt.
func attachCS(t testing.TB, mnt string) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "cs.dmg")
	if out, err := exec.Command("hdiutil", "create", "-size", "10m", "-fs", "Case-sensitive HFS+", "-volname", "BrkCS", img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create: %v %s", err, out)
	}
	_ = os.MkdirAll(mnt, 0o755)
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil attach: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("hdiutil", "detach", "-force", mnt).Run() })
}

// A case-sensitive disk holds Report.txt and report.txt. The drive can't tell
// them apart (like Finder), so the second is saved as a conflicted copy: does
// that happen once, or at every round?
func TestBreakBackupCaseSensitiveDisk(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	mnt, _ := filepath.EvalSymlinks(t.TempDir())
	mnt = filepath.Join(mnt, "cs")
	attachCS(t, mnt)
	old := time.Now().Add(-time.Hour)
	writeAt(t, filepath.Join(mnt, "Report.txt"), []byte("capital"), old)
	writeAt(t, filepath.Join(mnt, "report.txt"), []byte("lower!!"), old)
	writeAt(t, filepath.Join(mnt, "REPORT.txt"), []byte("UPPER!!"), old)
	if err := m.e.AddBackup(mnt); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		v := m.round(t, 60*time.Second)
		m.idle(t, 60*time.Second)
		t.Logf("round %d: state=%s files=%d copied=%d failed=%d problems=%v; cloud has: %s", i, v.State, v.Files, v.Copied, v.Failed, v.Problems, m.paths(t))
	}
	if n := strings.Count(m.paths(t), "|") + 1; n > 3 {
		t.Errorf("3 files became %d copies in the backup after 4 rounds: %s", n, m.paths(t))
	}
}
