package engine

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedrive"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
)

// Google takes a folder with more than four levels of folders in it only in
// parts. It must still go, show as one item, and come back whole.
func TestDeleteADeepFolderOnGoogle(t *testing.T) {
	for _, root := range []string{"", "Not Encrypted/"} {
		for _, depth := range []int{3, 4, 5, 6, 10, 17} {
			t.Run(fmt.Sprintf("%s%d", root, depth), func(t *testing.T) {
				quick(t)
				srv := useDrive(t)
				a := driveMac(t, t.TempDir(), nil)
				a.plain(t, true)
				ctx := context.Background()
				want := map[string][]byte{root + "Other/stays.txt": random(500)}
				at := root + "Top"
				for i := 1; i <= depth; i++ {
					at += fmt.Sprintf("/l%d", i)
					want[at+"/f.bin"] = random(1000 + i)
					if i%3 == 0 { // branches, one of them deep as well
						want[at+"/side/x/y/z/w/v/g.bin"] = random(2000 + i)
						want[at+"/flat/h.bin"] = random(3000 + i)
					}
				}
				for p, b := range want {
					save(t, a.e, p, b)
				}
				a.idle(t, 60*time.Second)
				all := a.paths(t)
				// Something in it was deleted before, and must stay so.
				if err := a.e.Delete(root + "Top/l1/f.bin"); err != nil {
					t.Fatal(err)
				}
				delete(want, root+"Top/l1/f.bin")
				before := a.paths(t)
				if before == all {
					t.Fatal("the first delete did nothing")
				}

				if err := a.e.Delete(root + "Top"); err != nil {
					t.Fatalf("delete: %v", err)
				}
				if got := a.paths(t); got != root+"Other/stays.txt" {
					t.Errorf("after the delete the drive has %s", got)
				}
				for _, n := range must(a.tree(t).ReadDir(ctx, strings.TrimSuffix(root, "/"))) {
					if n.Name == "Top" {
						t.Errorf("an empty shell stays")
					}
				}
				shown := ""
				for _, it := range must(a.e.Trash(ctx)) {
					if it.Name != "f.bin" {
						shown += it.Name + " "
					}
					if it.Name == "Top" {
						defer func(id string) {
							if err := a.e.DeleteForever(ctx, id); err != nil {
								t.Errorf("delete for good: %v", err)
							}
						}(it.ID)
						if err := a.e.RestoreDeleted(ctx, it.ID); err != nil {
							t.Fatalf("restore: %v", err)
						}
					}
				}
				if shown != "Top " {
					t.Errorf("Recently Deleted shows %q", shown)
				}
				for end := time.Now().Add(20 * time.Second); a.paths(t) != before && time.Now().Before(end); {
					time.Sleep(100 * time.Millisecond)
				}
				if got := a.paths(t); got != before {
					t.Fatalf("restored: %s\nwant: %s", got, before)
				}
				for p, b := range want {
					if got, err := load(a.e, p); err != nil || !bytes.Equal(got, b) {
						t.Errorf("%s: %d bytes, %v", p, len(got), err)
					}
				}
				srv.Mu.Lock()
				for _, f := range srv.Files {
					for k := range f.Props {
						t.Errorf("%s keeps the mark %s", f.Name, k)
					}
				}
				srv.Mu.Unlock()
				// And again, for good this time (see the defer).
				if err := a.e.Delete(root + "Top"); err != nil {
					t.Fatalf("second delete: %v", err)
				}
				_ = must(a.e.Trash(ctx))
			})
		}
	}
}

// The sign-in is renewed about every hour, long after the request that
// connected the drive is over. The signed list needs that as well.
func TestSignInIsRenewedForTheSignedList(t *testing.T) {
	quick(t)
	srv := useDrive(t)
	a := driveMac(t, t.TempDir(), nil)
	save(t, a.e, "a.txt", []byte("one"))
	a.idle(t, 30*time.Second)
	renewed := 0
	srv.Hook = func(kind string, w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/token") {
			renewed++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"next","token_type":"Bearer","expires_in":1}`)
			return true
		}
		return false
	}
	code, _, b := a.c.raw("POST", "/drive/eject", nil, nil)
	if code != 200 {
		t.Fatalf("eject: %d %s", code, b)
	}
	old := strings.Replace(fakedrive.Token(), "20", "19", 1) // long expired
	if code, _, b := a.c.raw("POST", "/session", jsonBody(map[string]string{"token": old, "provider": "google"}), nil); code != 200 {
		t.Fatalf("session: %d %s (token %s)", code, b, old)
	}
	a.connect(t)
	time.Sleep(1500 * time.Millisecond) // it expires again, with no request open
	n := renewed
	save(t, a.e, "b.txt", []byte("two"))
	a.idle(t, 20*time.Second)
	if err := a.e.man.Flush(context.Background()); err != nil {
		t.Errorf("save the signed list: %v", err)
	}
	if renewed == n {
		t.Errorf("the sign-in was never renewed, so this proves nothing")
	}
	if p := a.e.up.problem(); p != "" {
		t.Errorf("problem: %s", p)
	}
}

// Google's lists run behind: a part isn't found right after the delete, and
// what is inside a restored folder shows up late. All of it must come back
// without anyone doing anything.
func TestRestoreADeepFolderWhileGoogleLags(t *testing.T) {
	quick(t)
	old := relistAfter
	relistAfter = []time.Duration{time.Second, 3 * time.Second, 6 * time.Second, 12 * time.Second, 25 * time.Second}
	t.Cleanup(func() { relistAfter = old })
	for _, lag := range []time.Duration{2 * time.Second, 5 * time.Second, 18 * time.Second} { // the last is longer than Restore looks
		t.Run(lag.String(), func(t *testing.T) {
			srv := useDrive(t)
			a := driveMac(t, t.TempDir(), nil)
			ctx := context.Background()
			want := map[string][]byte{}
			at := "Top"
			for i := 1; i <= 12; i++ {
				at += fmt.Sprintf("/l%d", i)
				want[at+"/f.bin"] = random(1000 + i)
			}
			for p, b := range want {
				save(t, a.e, p, b)
			}
			a.idle(t, 60*time.Second)
			before := a.paths(t)
			srv.Mu.Lock()
			srv.Lag = lag
			srv.Mu.Unlock()
			if err := a.e.Delete("Top"); err != nil {
				t.Fatal(err)
			}
			if err := a.e.RestoreDeleted(ctx, inBinFile(t, a)); err != nil {
				t.Fatal(err)
			}
			listed := func() string { // what Finder has, without asking the cloud
				var out []string
				_ = a.tree(t).S.Each(func(r *fp.Record) bool {
					if r.Path != "" && !r.Dir {
						out = append(out, r.Path)
					}
					return true
				})
				sort.Strings(out)
				return strings.Join(out, "|")
			}
			for end := time.Now().Add(50 * time.Second); listed() != before && time.Now().Before(end); {
				time.Sleep(200 * time.Millisecond)
			}
			if got := listed(); got != before {
				t.Fatalf("Finder has %s\nwant %s", got, before)
			}
			for p, b := range want {
				if got, err := load(a.e, p); err != nil || !bytes.Equal(got, b) {
					t.Errorf("%s: %d bytes, %v", p, len(got), err)
				}
			}
		})
	}
}

// A new folder without a network: an answer soon, and it works afterwards.
func TestNewFolderOfflineAnswersSoon(t *testing.T) {
	quick(t)
	open, n := cloudFor(t, "drive")
	a := open(nil)
	save(t, a.e, "seed.txt", []byte("s"))
	a.idle(t, 30*time.Second)
	n.down.Store(true)
	for range 2 {
		t0 := time.Now()
		code, _, b := a.c.raw("POST", "/fp/item", strings.NewReader(`{"dir":true,"name":"New","parent":"root"}`), nil)
		if d := time.Since(t0); code < 500 || d > 40*time.Second {
			t.Errorf("offline: %d %s after %v", code, b, d)
		}
	}
	n.down.Store(false)
	for end := time.Now().Add(4 * time.Minute); ; time.Sleep(time.Second) {
		code, _, b := a.c.raw("POST", "/fp/item", strings.NewReader(`{"dir":true,"name":"New","parent":"root"}`), nil)
		if code == 200 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("back online it still fails: %d %s", code, b)
		}
	}
	save(t, a.e, "New/in it.txt", []byte("hello"))
	a.idle(t, 60*time.Second)
	if got := a.paths(t); got != "New/in it.txt|seed.txt" {
		t.Errorf("the drive has %s", got)
	}
}
