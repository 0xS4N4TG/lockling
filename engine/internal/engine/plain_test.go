package engine

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/operations"
)

// rawCloud is every file under the data folder as the cloud has it.
func rawCloud(t *testing.T, m *mac) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	ctx := context.Background()
	err := operations.ListFn(ctx, m.e.stack.Gate.UnWrap(), func(o fs.Object) {
		in, err := o.Open(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		defer in.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(in)
		out[o.Remote()] = b.Bytes()
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (m *mac) plain(t *testing.T, on bool) {
	t.Helper()
	if code, _, b := m.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": on}), nil); code != 200 {
		t.Fatalf("switch to %v: %d %s", on, code, b)
	}
}

func (m *mac) moveTo(t *testing.T, p, parent, name string) error {
	t.Helper()
	tr := m.tree(t)
	r, err := tr.Lookup(context.Background(), p)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	dir, err := tr.Lookup(context.Background(), parent)
	if err != nil {
		t.Fatalf("%s: %v", parent, err)
	}
	_, err = tr.Update(context.Background(), r.ID, fp.ItemChange{Parent: &dir.ID, Name: &name})
	return err
}

func (m *mac) paths(t *testing.T) string {
	t.Helper()
	if err := m.tree(t).SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out []string
	_ = m.tree(t).S.Each(func(r *fp.Record) bool {
		if r.Path != "" && !r.Dir {
			out = append(out, r.Path)
		}
		return true
	})
	sort.Strings(out)
	return strings.Join(out, "|")
}

func TestPlainFolder(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			private, public := random(200_000), random(70_001)
			save(t, a.e, "Secret/s.bin", private)
			a.plain(t, true)
			save(t, a.e, "Not Encrypted/Pics/p.bin", public)
			save(t, a.e, "Not Encrypted/empty.txt", nil)
			save(t, a.e, "Not Encrypted/tiny.txt", []byte("hi"))
			a.idle(t, 60*time.Second)

			raw := rawCloud(t, a)
			if !bytes.Equal(raw["Not Encrypted/Pics/p.bin"], public) || string(raw["Not Encrypted/tiny.txt"]) != "hi" {
				t.Fatalf("not stored as it is: %d files", len(raw))
			}
			for n, b := range raw {
				if bytes.Contains(b, private[:64]) || strings.Contains(n, "Secret") || strings.Contains(n, "s.bin") {
					t.Fatalf("private content or name in the clear at %q", n)
				}
			}
			if st := a.e.Status(); st.Integrity == nil || len(st.Integrity.Problems) > 0 {
				t.Errorf("integrity: %+v", st.Integrity)
			}

			// An edit, a rename inside, and an edit of a private file.
			public = random(70_500)
			save(t, a.e, "Not Encrypted/Pics/p.bin", public)
			a.idle(t, 60*time.Second)
			if err := a.moveTo(t, "Not Encrypted/Pics", "Not Encrypted", "Photos"); err != nil {
				t.Fatal(err)
			}

			// Out and in, a whole folder at once.
			if err := a.moveTo(t, "Not Encrypted/Photos", "Secret", "Photos"); err != nil {
				t.Fatal(err)
			}
			if err := a.moveTo(t, "Secret/s.bin", "Not Encrypted", "s.bin"); err != nil {
				t.Fatal(err)
			}
			if st := a.e.Status(); st.Exposed != 1 || st.ExposedName != "s.bin" {
				t.Errorf("exposed: %d %q", st.Exposed, st.ExposedName)
			}
			a.idle(t, 60*time.Second)
			raw = rawCloud(t, a)
			if !bytes.Equal(raw["Not Encrypted/s.bin"], private) {
				t.Errorf("moved in, but not there as it is")
			}
			for n, b := range raw {
				if bytes.Contains(b, public[:64]) {
					t.Errorf("moved out, but still in the clear at %q", n)
				}
			}
			want := "Not Encrypted/empty.txt|Not Encrypted/s.bin|Not Encrypted/tiny.txt|Secret/Photos/p.bin"
			if got := a.paths(t); got != want {
				t.Errorf("the drive has %s", got)
			}
			// The bin must not take the moved ones with it.
			if err := a.tree(t).SyncBin(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := a.paths(t); got != want {
				t.Errorf("after a look at the bin the drive has %s", got)
			}
			for n, body := range map[string][]byte{"Not Encrypted/s.bin": private, "Secret/Photos/p.bin": public} {
				if got, err := load(a.e, n); err != nil || !bytes.Equal(got, body) {
					t.Errorf("%s: %d bytes, %v", n, len(got), err)
				}
			}

			// Deleted, seen in Recently Deleted by its name, and put back.
			if err := a.e.Delete("Not Encrypted/s.bin"); err != nil {
				t.Fatal(err)
			}
			items, err := a.e.Trash(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			back := ""
			for _, it := range items {
				if back == "" && it.Name == "s.bin" && it.Size == int64(len(private)) { // the newest first
					back = it.ID
				}
			}
			if back == "" {
				t.Fatalf("not in Recently Deleted: %+v", items)
			}
			if err := a.e.RestoreDeleted(context.Background(), back); err != nil {
				t.Fatal(err)
			}

			// The folder itself stays.
			if err := a.e.Delete("Not Encrypted"); err == nil {
				t.Errorf("the folder itself was deleted")
			}
			if err := a.moveTo(t, "Not Encrypted", "", "Other"); err == nil {
				t.Errorf("the folder itself was renamed")
			}

			// Off hides it, on another Mac it was never on, and back on it is all there.
			a.plain(t, false)
			if got := a.paths(t); got != "Secret/Photos/p.bin" {
				t.Errorf("off, the drive has %s", got)
			}
			_ = a.e.man.Flush(context.Background())
			b := open(&a.keys)
			for i := 0; i < 50 && b.paths(t) == ""; i++ { // its own first listing is running
				time.Sleep(100 * time.Millisecond)
			}
			if got := b.paths(t); got != "Secret/Photos/p.bin" {
				t.Errorf("another Mac has %s", got)
			}
			b.plain(t, true)
			if got := b.paths(t); got != want {
				t.Errorf("turned on, another Mac has %s", got)
			}
			if got, err := load(b.e, "Not Encrypted/s.bin"); err != nil || !bytes.Equal(got, private) {
				t.Errorf("another Mac reads %d bytes, %v", len(got), err)
			}
		})
	}
}

// Off, a folder of that name is private like any other, and it isn't turned
// into the other kind by the switch.
func TestPlainNameWhileOff(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	a := open(nil)
	body := random(5000)
	save(t, a.e, "Not Encrypted/x.bin", body)
	a.idle(t, 30*time.Second)
	for n, b := range rawCloud(t, a) {
		if bytes.Contains(b, body[:64]) || strings.Contains(n, "Not Encrypted") {
			t.Fatalf("in the clear at %q", n)
		}
	}
	if code, _, b := a.c.raw("POST", "/unencrypted", jsonBody(map[string]bool{"on": true}), nil); code != 400 {
		t.Errorf("turned on over a private folder of that name: %d %s", code, b)
	}
	if got, err := load(a.e, "Not Encrypted/x.bin"); err != nil || !bytes.Equal(got, body) {
		t.Errorf("the private folder is unreadable: %v", err)
	}
}

// Something deleted on one side of the switch must not come back on the
// other, where it would be out of sight, or in the clear.
func TestPlainPutBackOnTheOtherSide(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			body := random(5000)
			for _, on := range []bool{false, true} {
				a.plain(t, on)
				save(t, a.e, "Not Encrypted/f.bin", body)
				a.idle(t, 30*time.Second)
				if err := a.e.Delete("Not Encrypted/f.bin"); err != nil {
					t.Fatal(err)
				}
				if !on {
					if err := a.e.Delete("Not Encrypted"); err != nil {
						t.Fatal(err)
					}
				}
				a.plain(t, !on)
				id := inBinFile(t, a)
				if err := a.e.RestoreDeleted(context.Background(), id); err == nil {
					t.Errorf("deleted with the switch %v, it was put back with it %v", on, !on)
				}
				for n, b := range rawCloud(t, a) {
					if !on && bytes.Contains(b, body[:64]) {
						t.Errorf("in the clear at %q", n)
					}
				}
				a.plain(t, on)
				if err := a.e.RestoreDeleted(context.Background(), inBinFile(t, a)); err != nil {
					t.Errorf("not put back on its own side (switch %v): %v", on, err)
				}
				// A file deleted before its folder is in Google's bin on its own
				// once the folder is back.
				for _, it := range must(a.e.Trash(context.Background())) {
					_ = a.e.RestoreDeleted(context.Background(), it.ID)
				}
				if got, err := load(a.e, "Not Encrypted/f.bin"); err != nil || !bytes.Equal(got, body) {
					t.Errorf("switch %v: %d bytes, %v", on, len(got), err)
				}
				if err := a.e.Delete("Not Encrypted/f.bin"); err != nil {
					t.Fatal(err)
				}
				if !on {
					_ = a.e.Delete("Not Encrypted")
				}
				for _, it := range must(a.e.Trash(context.Background())) {
					_ = a.e.DeleteForever(context.Background(), it.ID)
				}
			}
		})
	}
}

func must[T any](v T, _ error) T { return v }

func inBinFile(t *testing.T, m *mac) string {
	t.Helper()
	items := must(m.e.Trash(context.Background()))
	for _, it := range items {
		if !it.IsDir {
			return it.ID
		}
	}
	if len(items) == 0 {
		t.Fatal("nothing in the bin")
	}
	return items[0].ID // Google shows a deleted folder and not what was in it
}

// The same for a folder with files in it.
func TestPutBackAFolderWhileTheNameIsTaken(t *testing.T) {
	quick(t)
	open, _ := cloudFor(t, "drive")
	a := open(nil)
	v1, v2 := random(4000), random(4100)
	save(t, a.e, "Work/deep/plan.txt", v1)
	a.idle(t, 30*time.Second)
	if err := a.e.Delete("Work"); err != nil {
		t.Fatal(err)
	}
	save(t, a.e, "Work/deep/plan.txt", v2)
	a.idle(t, 30*time.Second)
	if err := a.e.RestoreDeleted(context.Background(), inBinFile(t, a)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && len(got) < 2; time.Sleep(100 * time.Millisecond) {
		got = strings.Split(a.paths(t), "|")
	}
	seen := map[string]bool{}
	for _, f := range got {
		b, err := load(a.e, f)
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		seen[string(b)] = true
	}
	if len(got) != 2 || !seen[string(v1)] || !seen[string(v2)] {
		t.Errorf("the drive has %v", got)
	}
}

// Google lets two files have one name. Put back next to a new one, the old
// one must show.
func TestPutBackWhileTheNameIsTaken(t *testing.T) {
	for _, p := range which(t) {
		t.Run(p, func(t *testing.T) {
			quick(t)
			open, _ := cloudFor(t, p)
			a := open(nil)
			v1, v2 := random(4000), random(4100)
			save(t, a.e, "Work/plan.txt", v1)
			a.idle(t, 30*time.Second)
			if err := a.e.Delete("Work/plan.txt"); err != nil {
				t.Fatal(err)
			}
			save(t, a.e, "Work/plan.txt", v2)
			a.idle(t, 30*time.Second)
			if err := a.e.RestoreDeleted(context.Background(), inBinFile(t, a)); err != nil {
				t.Fatal(err)
			}
			var got []string
			for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && len(got) < 2; time.Sleep(100 * time.Millisecond) {
				got = strings.Split(a.paths(t), "|")
			}
			seen := map[string]bool{}
			for _, f := range got {
				b, err := load(a.e, f)
				if err != nil {
					t.Logf("%s: %v", f, err)
				}
				seen[string(b)] = true
			}
			if len(got) != 2 || !seen[string(v1)] || !seen[string(v2)] {
				t.Errorf("the drive has %v; old there %v, new there %v", got, seen[string(v1)], seen[string(v2)])
			}
		})
	}
}
