package engine

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ---- the fix for B1: kept files, refused restores ----------------------------

// A private file deleted before it uploaded, with the folder name of the
// plain folder, nested, with a replaced version and a taken "(private)" name.
func TestBreakFixKeptFilesMovedAside(t *testing.T) {
	for _, p := range []string{"drive", "r2"} {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			a.pauseUp(t)
			s1 := append([]byte("SECRET-ONE-"), random(3000)...)
			s2 := append([]byte("SECRET-TWO-"), random(3000)...)
			s2b := append([]byte("SECRET-TWO-EDITED-"), random(3000)...)
			save(t, a.e, "Not Encrypted/diary.txt", s1)
			save(t, a.e, "Not Encrypted/deep/er/notes.txt", s2)
			save(t, a.e, "Not Encrypted/deep/er/notes.txt", s2b) // the first version is kept as replaced
			save(t, a.e, "Not Encrypted (private)/mine.txt", []byte("already here"))
			if err := a.e.Delete("Not Encrypted/diary.txt"); err != nil {
				t.Fatal(err)
			}
			if err := a.e.Delete("Not Encrypted/deep"); err != nil {
				t.Fatal(err)
			}
			if err := a.e.Delete("Not Encrypted"); err != nil {
				t.Logf("delete folder: %v", err)
			}
			code, _, b := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": true}), nil)
			t.Logf("switch on: %d %.100s", code, b)
			if code != 200 {
				return
			}
			items, err := a.e.Trash(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, it := range items {
				t.Logf("bin: %q dir=%v size=%d", it.Name, it.IsDir, it.Size)
			}
			for _, name := range []string{"diary.txt", "notes.txt", "deep"} {
				if id := a.trashID(t, name); id != "" {
					if err := a.e.RestoreDeleted(context.Background(), id); err != nil {
						t.Logf("restore %s: %v", name, err)
					}
				}
			}
			a.resumeUp(t)
			a.idle(t, 90*time.Second)
			for n, bb := range rawCloud(t, a) {
				if bytes.Contains(bb, []byte("SECRET-")) {
					t.Errorf("secret content in the clear at %q", n)
				}
				if strings.Contains(n, "diary") || strings.Contains(n, "notes") {
					t.Errorf("secret name in the clear at %q", n)
				}
			}
			t.Logf("drive: %s", a.paths(t))
			found := 0
			for _, pth := range strings.Split(a.paths(t), "|") {
				if strings.HasSuffix(pth, "diary.txt") || strings.HasSuffix(pth, "notes.txt") {
					found++
					if strings.HasPrefix(pth, "Not Encrypted/") {
						t.Errorf("restored into the clear folder: %s", pth)
					}
				}
			}
			if found < 2 {
				t.Errorf("restored files are missing from the drive: %d", found)
			}
		})
	}
}

// Restores that are now refused must be possible once the switch is right,
// with the content intact, on every provider.
func TestBreakFixRefusedRestoreThenRecover(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			ctx := context.Background()
			secret := append([]byte("TOP-SECRET-MARKER-"), random(5000)...)
			save(t, a.e, "Not Encrypted/diary.txt", secret) // private
			a.idle(t, 60*time.Second)
			if err := a.e.Delete("Not Encrypted/diary.txt"); err != nil {
				t.Fatal(err)
			}
			if err := a.e.Delete("Not Encrypted"); err != nil {
				t.Fatal(err)
			}
			a.plain(t, true)
			name := "diary.txt"
			if p == "drive" {
				name = "Not Encrypted" // Google lists the deleted folder
			}
			id := a.trashID(t, name)
			if id == "" {
				items, _ := a.e.Trash(ctx)
				t.Fatalf("not in the bin: %+v", items)
			}
			err := a.e.RestoreDeleted(ctx, id)
			t.Logf("restore with the switch on: %v", err)
			a.idle(t, 60*time.Second)
			for n, bb := range rawCloud(t, a) {
				if bytes.Contains(bb, secret[:32]) {
					t.Errorf("private content in the clear: %q", n)
				}
			}
			// switch off, try again
			a.plain(t, false)
			if err != nil {
				id = a.trashID(t, name)
				if id == "" {
					t.Fatalf("gone from the bin after a refusal")
				}
				if err := a.e.RestoreDeleted(ctx, id); err != nil {
					t.Fatalf("restore with the switch off: %v", err)
				}
			}
			a.idle(t, 60*time.Second)
			if p == "drive" { // the file went to the bin on its own before the folder did
				if fid := a.trashID(t, "diary.txt"); fid != "" {
					if err := a.e.RestoreDeleted(ctx, fid); err != nil {
						t.Logf("restore file: %v", err)
					}
				}
			}
			for i := 0; i < 20 && !strings.Contains(a.paths(t), "diary.txt"); i++ {
				a.e.fpResyncAll()
				time.Sleep(500 * time.Millisecond)
			}
			got, lerr := load(a.e, "Not Encrypted/diary.txt")
			if lerr != nil || !bytes.Equal(got, secret) {
				t.Errorf("not recovered: %d bytes, %v; drive: %s", len(got), lerr, a.paths(t))
			}
			t.Logf("drive: %s", a.paths(t))
		})
	}
}

func TestBreakFixRefusedRestorePlainOff(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			ctx := context.Background()
			a.plain(t, true)
			body := append([]byte("PUBLIC-"), random(3000)...)
			save(t, a.e, "Not Encrypted/pub.txt", body)
			a.idle(t, 60*time.Second)
			if err := a.e.Delete("Not Encrypted/pub.txt"); err != nil {
				t.Fatal(err)
			}
			a.plain(t, false)
			id := a.trashID(t, "pub.txt")
			if id == "" {
				t.Skip("not listed while off")
			}
			err := a.e.RestoreDeleted(ctx, id)
			t.Logf("restore while off: %v", err)
			a.plain(t, true)
			if err != nil {
				id = a.trashID(t, "pub.txt")
				if id == "" {
					t.Fatalf("gone from the bin after a refusal")
				}
				if err := a.e.RestoreDeleted(ctx, id); err != nil {
					t.Fatalf("restore with it on: %v", err)
				}
			}
			a.idle(t, 60*time.Second)
			deadline := time.Now().Add(10 * time.Second)
			var got []byte
			var lerr error
			for time.Now().Before(deadline) {
				a.e.fpResyncAll()
				if !strings.Contains(a.paths(t), "pub.txt") {
					time.Sleep(500 * time.Millisecond)
					continue
				}
				break
			}
			got, lerr = load(a.e, "Not Encrypted/pub.txt")
			if lerr != nil || !bytes.Equal(got, body) || !strings.Contains(a.paths(t), "Not Encrypted/pub.txt") {
				t.Errorf("not back: %d bytes %v listing %q", len(got), lerr, a.paths(t))
			}
		})
	}
}

// ---- backups -----------------------------------------------------------------

// The queue loses a copy and the original is deleted before the next round.
// The round says so each time; it must not spin.
func TestBreakFixLostCopyOriginalGoneNoSpin(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	body := random(40_000)
	writeAt(t, filepath.Join(src, "gone.bin"), body, old)
	writeAt(t, filepath.Join(src, "stay.bin"), random(100), old)
	m.pauseUp(t)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); m.e.up.q.Count() < 2 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	for _, e := range m.e.up.q.List() {
		if e.Name == "gone.bin" {
			f := m.e.up.q.File(e)
			b, _ := os.ReadFile(f)
			b[5] ^= 0xff
			_ = os.WriteFile(f, b, 0o600)
		}
	}
	_ = os.Remove(filepath.Join(src, "gone.bin"))
	m.resumeUp(t)
	time.Sleep(12 * time.Second)
	v := m.backup(t)
	t.Logf("after 12 s: state=%s done=%v tried=%v err=%q copied=%d", v.State, !v.Done.IsZero(), !v.Tried.IsZero(), v.Error, v.Copied)
	if !v.Done.IsZero() {
		t.Errorf("claims done although gone.bin's content is nowhere")
	}
	// how many rounds ran in 6 s? A round sets Files to what it found; count state changes at 5 ms
	changes, last := 0, ""
	seen := map[string]int{}
	var ru0, ru1 syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru0)
	defer func() {
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru1)
		cpu := time.Duration(ru1.Utime.Nano()-ru0.Utime.Nano()) + time.Duration(ru1.Stime.Nano()-ru0.Stime.Nano())
		t.Logf("cpu used by the whole test process during the 6 s window plus teardown: %v", cpu)
		if cpu > 3*time.Second {
			t.Errorf("the backup spins: %v of CPU in a 6 s window with a 2-file source and an unrecoverable lost copy", cpu)
		}
	}()
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		s := m.backup(t).State
		seen[s]++
		if s != last {
			changes++
			last = s
		}
	}
	t.Logf("state changes in 6 s: %d; samples by state: %v", changes, seen)
	if changes > 40 {
		t.Errorf("the backup spins: %d state changes in 6 s", changes)
	}
}

// Delete "Report.txt", create a different "report.txt": the case-only
// rename logic must not make the old content vanish.
func TestBreakFixCaseRenameThenOtherContent(t *testing.T) {
	fastBackup(t)
	quick(t)
	for _, prov := range []string{"r2", "b2", "drive"} {
		t.Run(prov, func(t *testing.T) {
			open, _ := cloudFor(t, prov)
			m := open(nil)
			src, _ := filepath.EvalSymlinks(t.TempDir())
			old := time.Now().Add(-2 * time.Hour)
			a1 := append([]byte("OLD-REPORT-"), random(3000)...)
			writeAt(t, filepath.Join(src, "Report.txt"), a1, old)
			if err := m.e.AddBackup(src); err != nil {
				t.Fatal(err)
			}
			v := m.round(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			_ = os.Remove(filepath.Join(src, "Report.txt"))
			a2 := append([]byte("NEW-REPORT-"), random(3001)...)
			writeAt(t, filepath.Join(src, "report.txt"), a2, old.Add(time.Hour))
			v = m.round(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			p := m.paths(t)
			t.Logf("backup now: %s", p)
			// is the old content anywhere?
			found := false
			for _, pp := range strings.Split(p, "|") {
				if got, err := load(m.e, pp); err == nil && bytes.Equal(got, a1) {
					found = true
				}
			}
			bin, _ := m.e.Trash(context.Background())
			for _, it := range bin {
				t.Logf("bin: %s size %d", it.Name, it.Size)
				if strings.HasPrefix(it.Name, "report") || strings.HasPrefix(it.Name, "Report") {
					if err := m.e.RestoreDeleted(context.Background(), it.ID); err == nil {
						m.idle(t, 30*time.Second)
						for _, pp := range strings.Split(m.paths(t), "|") {
							if got, err := load(m.e, pp); err == nil && bytes.Equal(got, a1) {
								found = true
							}
						}
					}
				}
			}
			vers, _ := m.e.Versions(context.Background(), path.Join(v.Folder, "report.txt"))
			t.Logf("versions: %d", len(vers))
			if !found && len(vers) < 2 && prov != "drive" {
				t.Errorf("the backup of the deleted Report.txt (old content) is gone: nothing in the backup, the bin or the versions (%s)", prov)
			}
		})
	}
}

// Keep-old through the bin: how often, what is kept, can it be restored.
func TestBreakFixKeepOldOncePerDay(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(src, "thesis.doc")
	base := time.Now().Add(-5 * time.Hour)
	var vs [][]byte
	for i := 0; i < 4; i++ {
		b := append([]byte(fmt.Sprintf("VERSION-%d-", i)), random(2000+i)...)
		vs = append(vs, b)
	}
	writeAt(t, f, vs[0], base)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	dst := path.Join(v.Folder, "thesis.doc")
	for i := 1; i < 4; i++ {
		writeAt(t, f, vs[i], base.Add(time.Duration(i)*time.Hour))
		v = m.round(t, 60*time.Second)
		m.idle(t, 60*time.Second)
		bin, _ := m.e.Trash(context.Background())
		t.Logf("after version %d: bin has %d items; copy ok=%v", i, len(bin), m.has(t, dst, vs[i]))
		if !m.has(t, dst, vs[i]) {
			t.Errorf("the copy isn't version %d", i)
		}
	}
	bin, _ := m.e.Trash(context.Background())
	if len(bin) != 1 {
		t.Logf("bin holds %d items", len(bin))
	}
	for _, it := range bin {
		if err := m.e.RestoreDeleted(context.Background(), it.ID); err != nil {
			t.Errorf("restore: %v", err)
		}
	}
	m.idle(t, 30*time.Second)
	found := map[int]bool{}
	for _, pp := range strings.Split(m.paths(t), "|") {
		got, err := load(m.e, pp)
		if err != nil {
			continue
		}
		for i, b := range vs {
			if bytes.Equal(got, b) {
				found[i] = true
			}
		}
	}
	t.Logf("versions recoverable after restoring the bin: %v (of 0..3)", found)
	if !found[0] {
		t.Errorf("the first version isn't recoverable")
	}
	lost := []int{}
	for i := 0; i < 3; i++ {
		if !found[i] {
			lost = append(lost, i)
		}
	}
	if len(lost) > 0 {
		t.Logf("DESIGN LIMIT: versions %v were overwritten within the day and are nowhere", lost)
	}
}

// File <-> folder flips, several times, with contents.
func TestBreakFixSetAsideFlips(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-3 * time.Hour)
	x := filepath.Join(src, "x")
	contents := map[string][]byte{}
	put := func(rel string, b []byte, k int) {
		contents[rel+fmt.Sprint(k)] = b
		writeAt(t, filepath.Join(src, rel), b, old.Add(time.Duration(k)*time.Minute))
	}
	put("x", []byte("version A: a file"), 0)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	for k := 1; k <= 4; k++ {
		_ = os.RemoveAll(x)
		if k%2 == 1 {
			put("x/one.txt", []byte(fmt.Sprintf("folder round %d one", k)), k)
			put("x/sub/two.txt", []byte(fmt.Sprintf("folder round %d two", k)), k)
		} else {
			put("x", []byte(fmt.Sprintf("file round %d", k)), k)
		}
		v = m.round(t, 90*time.Second)
		m.idle(t, 60*time.Second)
		t.Logf("flip %d: state=%s done=%v failed=%d problems=%v", k, v.State, !v.Done.IsZero(), v.Failed, v.Problems)
		if v.Failed > 0 {
			t.Errorf("flip %d failed: %v", k, v.Problems)
		}
	}
	p := m.paths(t)
	t.Logf("backup: %s", p)
	missing := 0
	for rel, b := range contents {
		found := false
		for _, pp := range strings.Split(p, "|") {
			if got, err := load(m.e, pp); err == nil && bytes.Equal(got, b) {
				found = true
			}
		}
		if !found {
			t.Logf("content of %q is nowhere", rel)
			missing++
		}
	}
	if missing > 0 {
		t.Errorf("%d of %d versions of x are nowhere in the backup", missing, len(contents))
	}
	// the final state is right
	if !m.has(t, path.Join(v.Folder, "x"), []byte("file round 4")) {
		t.Errorf("the final x isn't a file with the last content")
	}
}

// Case-only rename of a file and of a folder with files.
func TestBreakFixFollowRename(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-2 * time.Hour)
	writeAt(t, filepath.Join(src, "Photo.JPG"), []byte("photo"), old)
	for i := 0; i < 20; i++ {
		writeAt(t, filepath.Join(src, "Albums", fmt.Sprintf("p%02d.txt", i)), []byte(fmt.Sprintf("p%d", i)), old)
	}
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	_ = os.Rename(filepath.Join(src, "Photo.JPG"), filepath.Join(src, "photo.jpg"))
	_ = os.Rename(filepath.Join(src, "Albums"), filepath.Join(src, "albums"))
	for i := 0; i < 3; i++ {
		v = m.round(t, 60*time.Second)
		m.idle(t, 60*time.Second)
		t.Logf("round %d: copied=%d failed=%d state=%s problems=%v", i, v.Copied, v.Failed, v.State, v.Problems)
	}
	p := m.paths(t)
	t.Logf("backup: %s", p)
	if n := strings.Count(p, "|") + 1; n != 21 {
		t.Errorf("the backup has %d files, want 21", n)
	}
	if strings.Contains(p, "conflicted") {
		t.Errorf("conflicted copies: %s", p)
	}
	if v.State != "idle" || v.Done.IsZero() {
		t.Errorf("state %s done %v", v.State, v.Done)
	}
}

func TestBreakFixDriveRestoreDebug(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	a := open(nil)
	ctx := context.Background()
	secret := append([]byte("TOP-SECRET-MARKER-"), random(5000)...)
	save(t, a.e, "Not Encrypted/diary.txt", secret)
	a.idle(t, 60*time.Second)
	_ = a.e.Delete("Not Encrypted/diary.txt")
	_ = a.e.Delete("Not Encrypted")
	a.plain(t, true)
	id := a.trashID(t, "Not Encrypted")
	t.Logf("restore on: %v", a.e.RestoreDeleted(ctx, id))
	a.plain(t, false)
	items, _ := a.e.Trash(ctx)
	for _, it := range items {
		t.Logf("bin: %q dir=%v id=%s", it.Name, it.IsDir, it.ID)
	}
	id = a.trashID(t, "Not Encrypted")
	t.Logf("restore off: %v", a.e.RestoreDeleted(ctx, id))
	items, _ = a.e.Trash(ctx)
	for _, it := range items {
		t.Logf("bin after: %q dir=%v", it.Name, it.IsDir)
	}
	for k := range rawCloud(t, a) {
		t.Logf("raw: %s", k)
	}
	t.Logf("drive: %q", a.paths(t))
	_, err := a.tree(t).Lookup(ctx, "Not Encrypted")
	t.Logf("lookup folder: %v", err)
}

// ctime is part of the change check now: metadata-only changes (chmod, xattr)
// must not make every round read the cloud copies again.
func TestBreakFixCtimeChurnCost(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, n := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	for i := 0; i < 4; i++ {
		writeAt(t, filepath.Join(src, fmt.Sprintf("big%d.bin", i)), random(6<<20), old)
	}
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	m.round(t, 120*time.Second)
	m.idle(t, 120*time.Second)
	n.reset()
	for k := 0; k < 3; k++ {
		for i := 0; i < 4; i++ {
			_ = os.Chmod(filepath.Join(src, fmt.Sprintf("big%d.bin", i)), os.FileMode(0o600+k))
		}
		time.Sleep(1100 * time.Millisecond)
		v := m.round(t, 120*time.Second)
		m.idle(t, 120*time.Second)
		up, dn, reqs, _ := n.reset()
		t.Logf("chmod round %d: copied=%d state=%s, wire up %d KB, down %d KB, %d requests", k, v.Copied, v.State, up>>10, dn>>10, reqs)
		if dn > 10<<20 {
			t.Errorf("a round after a chmod of 4 files read %d MB from the cloud", dn>>20)
		}
		if v.Copied != 0 || v.Done.IsZero() {
			t.Errorf("round %d: copied=%d done=%v", k, v.Copied, v.Done)
		}
	}
}

// The cloud loses an object after the round said done. The next round must not
// say done while the file is missing.
func TestBreakFixCloudLostObject(t *testing.T) {
	fastBackup(t)
	quick(t)
	for _, prov := range []string{"r2", "dropbox"} {
		t.Run(prov, func(t *testing.T) {
			open, _ := cloudFor(t, prov)
			m := open(nil)
			src, _ := filepath.EvalSymlinks(t.TempDir())
			old := time.Now().Add(-time.Hour)
			body := append([]byte("LOSTOBJ-"), random(20000)...)
			writeAt(t, filepath.Join(src, "doc.bin"), body, old)
			writeAt(t, filepath.Join(src, "other.bin"), random(2000), old)
			if err := m.e.AddBackup(src); err != nil {
				t.Fatal(err)
			}
			v := m.round(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			m.idle(t, 60*time.Second)
			// remove the cloud's object for doc.bin
			ctx := context.Background()
			raw := m.e.stack.Gate.UnWrap()
			victim := ""
			for k, b := range rawCloud(t, m) {
				if len(b) > 20000 && len(b) < 20200 {
					victim = k
				}
			}
			if victim == "" {
				t.Fatalf("object not found")
			}
			o, err := raw.NewObject(ctx, victim)
			if err != nil {
				t.Fatal(err)
			}
			if err := o.Remove(ctx); err != nil {
				t.Fatal(err)
			}
			// round at once, with no listing in between
			v = m.round(t, 90*time.Second)
			m.idle(t, 90*time.Second)
			inCloud := false
			for _, b := range rawCloud(t, m) {
				if len(b) > 20000 && len(b) < 20200 {
					inCloud = true
				}
			}
			t.Logf("round right after the loss: state=%s done=%v copied=%d, object back in the cloud: %v", v.State, !v.Done.IsZero(), v.Copied, inCloud)
			if !inCloud && !v.Done.IsZero() && v.Done.After(time.Now().Add(-90*time.Second)) {
				// is it still missing after a listing?
				m.e.fpResyncAll()
				time.Sleep(time.Second)
				v2 := m.round(t, 90*time.Second)
				m.idle(t, 90*time.Second)
				back := false
				for _, b := range rawCloud(t, m) {
					if len(b) > 20000 && len(b) < 20200 {
						back = true
					}
				}
				// Something else deleted it in the cloud: known at the next listing.
				if back {
					t.Log("noticed after a listing, and copied again")
					return
				}
				t.Errorf("done was set with doc.bin missing from the cloud; after a listing: state=%s copied=%d back=%v", v2.State, v2.Copied, back)
			}
		})
	}
}

// Keep-old trashes the copy first and stages the new one second. If the new
// one can't be staged (no room), the only copy is in the bin and the backup
// folder lacks the file.
func TestBreakFixKeepOldThenNoRoom(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	f := filepath.Join(src, "thesis.doc")
	base := time.Now().Add(-5 * time.Hour)
	v1 := append([]byte("GOOD-V1-"), random(4000)...)
	writeAt(t, f, v1, base)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	dst := path.Join(v.Folder, "thesis.doc")
	if !m.has(t, dst, v1) {
		t.Fatal("first copy missing")
	}
	// now the quota is full, and the original has changed
	m.e.mu.Lock()
	acct := *m.e.account
	acct.UsageBytes, acct.LimitBytes = 1000, 1100
	m.e.account = &acct
	m.e.mu.Unlock()
	writeAt(t, f, append([]byte("NEW-V2-"), random(5000)...), base.Add(time.Hour))
	v = m.round(t, 60*time.Second)
	t.Logf("round with a full quota: state=%s err=%q done=%v", v.State, v.Error, !v.Done.IsZero())
	live := m.has(t, dst, v1)
	bin, _ := m.e.Trash(context.Background())
	t.Logf("the good copy is still in the backup folder: %v; bin items: %d; listing: %s", live, len(bin), m.paths(t))
	if !live {
		t.Errorf("a full quota left the backup folder without its copy of thesis.doc (it sits in the bin for 30 days)")
	}
}

// A source on another disk can't be cloned: the copy is read in full. A file
// that keeps changing there must not end up torn in the backup, and the round
// must say it didn't get it.
func TestBreakFixNonClonedSourceChangingFile(t *testing.T) {
	for _, fsys := range []string{"HFS+", "APFS", "ExFAT"} {
		t.Run(fsys, func(t *testing.T) { nonCloned(t, fsys) })
	}
}

func nonCloned(t *testing.T, fsys string) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	mnt, _ := filepath.EvalSymlinks(t.TempDir())
	mnt = filepath.Join(mnt, "usb")
	attachDiskFS(t, mnt, 40, fsys)
	old := time.Now().Add(-time.Hour)
	good := map[string][]byte{}
	for i := 0; i < 10; i++ {
		b := random(200_000)
		rel := fmt.Sprintf("f%02d.bin", i)
		good[rel] = b
		writeAt(t, filepath.Join(mnt, rel), b, old)
	}
	// a file rewritten in place, same size, over and over
	hot := filepath.Join(mnt, "hot.bin")
	versions := map[string]bool{}
	var vmu = make(chan struct{}, 1)
	vmu <- struct{}{}
	writeHot := func(k int) {
		b := bytes.Repeat([]byte{byte('a' + k%26)}, 2_000_000)
		<-vmu
		versions[string(b[:1])] = true
		vmu <- struct{}{}
		_ = os.WriteFile(hot, b, 0o644)
	}
	writeHot(0)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for k := 1; ; k++ {
			select {
			case <-stop:
				return
			default:
			}
			writeHot(k)
			time.Sleep(2 * time.Millisecond)
		}
	}()
	if err := m.e.AddBackup(mnt); err != nil {
		close(stop)
		t.Fatal(err)
	}
	var v BackupView
	for i := 0; i < 3; i++ {
		v = m.round(t, 90*time.Second)
		m.idle(t, 90*time.Second)
		t.Logf("round %d: state=%s done=%v copied=%d failed=%d problems=%v", i, v.State, !v.Done.IsZero(), v.Copied, v.Failed, v.Problems)
	}
	close(stop)
	<-done
	// whatever is in the backup for hot.bin must be one whole version
	got, err := load(m.e, path.Join(v.Folder, "hot.bin"))
	if err == nil {
		whole := len(got) == 2_000_000 && bytes.Equal(got, bytes.Repeat(got[:1], len(got)))
		t.Logf("hot.bin in the backup: %d bytes, whole version: %v", len(got), whole)
		if !whole {
			t.Errorf("torn copy of a file that changes while it is copied: %d bytes", len(got))
		}
	} else {
		t.Logf("hot.bin is not in the backup: %v (failed=%d)", err, v.Failed)
		if !v.Done.IsZero() && v.Failed == 0 {
			t.Errorf("done, with hot.bin missing and nothing failed")
		}
	}
	for rel, b := range good {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			t.Errorf("%s missing or wrong", rel)
		}
	}
}

func attachDiskFS(t testing.TB, mnt string, mb int, fsys string) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "d.dmg")
	if out, err := exec.Command("hdiutil", "create", "-size", fmt.Sprintf("%dm", mb), "-fs", fsys, "-volname", "BrkDisk", img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create %s: %v %s", fsys, err, out)
	}
	_ = os.MkdirAll(mnt, 0o755)
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-mountpoint", mnt, img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil attach: %v %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("hdiutil", "detach", "-force", mnt).Run() })
}

// Keep-old puts one bin entry per changed file; how long do the rounds take
// when many files change (a bin sync after each trash would make it slow)?
func TestBreakFixKeepOldManyChanged(t *testing.T) {
	fastBackup(t)
	quick(t)
	n := 400
	if s := os.Getenv("BREAK_N"); s != "" {
		fmt.Sscan(s, &n)
	}
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	want := manyFiles(t, src, n, "v1")
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m.round(t, 10*time.Minute)
	m.idle(t, 10*time.Minute)
	t.Logf("first round of %d files: %v", n, time.Since(start).Round(time.Millisecond))
	old := time.Now().Add(-30 * time.Minute)
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("d%d/f%04d.txt", i%10, i)
		b := []byte(fmt.Sprintf("v2 %d %x", i, random(6)))
		want[rel] = b
		writeAt(t, filepath.Join(src, rel), b, old.Add(time.Duration(i)*time.Second))
	}
	start = time.Now()
	v := m.round(t, 10*time.Minute)
	m.idle(t, 10*time.Minute)
	took := time.Since(start)
	bin, _ := m.e.Trash(context.Background())
	t.Logf("round after %d changes: %v; copied=%d state=%s; bin entries=%d", n, took.Round(time.Millisecond), v.Copied, v.State, len(bin))
	if took > time.Duration(n)*150*time.Millisecond {
		t.Errorf("%d changed files took %v (%v per file)", n, took, took/time.Duration(n))
	}
	bad := 0
	for rel, b := range want {
		if !m.has(t, path.Join(v.Folder, rel), b) {
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d files wrong after the change round", bad)
	}
}

// A folder reached through a link (Documents -> another disk, a common setup)
// and a user file named ._something: not copied, counted as skipped, and the
// round is still "done". Is that what a person who reads "backed up" expects?
func TestBreakFixDoneWithLinkedFolderAndDotUnderscore(t *testing.T) {
	fastBackup(t)
	quick(t)
	open, _ := cloudFor(t, "r2")
	m := open(nil)
	src, _ := filepath.EvalSymlinks(t.TempDir())
	elsewhere, _ := filepath.EvalSymlinks(t.TempDir())
	old := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		writeAt(t, filepath.Join(elsewhere, fmt.Sprintf("thesis%d.doc", i)), random(500), old)
	}
	if err := os.Symlink(elsewhere, filepath.Join(src, "Documents")); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(src, "._notes"), []byte("a real user file"), old)
	writeAt(t, filepath.Join(src, "a.txt"), []byte("a"), old)
	if err := m.e.AddBackup(src); err != nil {
		t.Fatal(err)
	}
	v := m.round(t, 60*time.Second)
	m.idle(t, 60*time.Second)
	t.Logf("state=%s done=%v files=%d skipped=%d otherDisk=%d failed=%d; backup: %s", v.State, !v.Done.IsZero(), v.Files, v.Skipped, v.OtherDisk, v.Failed, m.paths(t))
	if !v.Done.IsZero() && v.Skipped != 2 { // the app names what was left out
		t.Errorf("done is set although %d things (a linked folder with 5 files, a ._ file) were left out", v.Skipped)
	}
}
