package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/rclone/rclone/fs/operations"
)

// block makes the cloud folder of a drive folder refuse new files.
func (a *advEnv) block(drivePath string) (unblock func()) {
	a.t.Helper()
	dir := a.cloudPath(drivePath)
	if err := os.Chmod(dir, 0o500); err != nil {
		a.t.Fatalf("block %s: %v", dir, err)
	}
	var done bool
	un := func() {
		if !done {
			done = true
			_ = os.Chmod(dir, 0o700)
		}
	}
	a.t.Cleanup(un)
	return un
}

func (a *advEnv) uploadedHeld(ids ...string) bool {
	for _, id := range ids {
		it, code := a.item(id)
		// Uploaded, but still in the queue for the rest of its folder: Finder
		// sees it as waiting until all of it is safe.
		if code != 200 || !it.Waiting {
			return false
		}
		held := false
		for _, q := range a.e.queue().List() {
			if r, err := a.e.fpTree.S.Get(id); err == nil && q.Path == r.Path && q.Cloud != nil {
				held = true
			}
		}
		if !held {
			return false
		}
	}
	return true
}

// SPEC 1: a file on this Mac goes only when it is in the cloud and so is the
// whole top-level folder.
func TestAdvFolderIsHeldUntilWholeFolderUploaded(t *testing.T) {
	a := advNew(t)
	a1, a2 := advBytes(1, 70000), advBytes(2, 65536)
	b1 := advBytes(3, 4096)
	first := a.save("F/sub/a1.bin", a1)
	second := a.save("F/a2.bin", a2)
	other := a.save("G/other.bin", b1) // a different top-level folder
	a.waitFor("everything uploaded and released", 20*time.Second, a.settled)

	// Now a folder with one file that cannot upload.
	a.mkdirs("H")
	a.mkdirs("H/sub")
	unblock := a.block("H/sub")
	h1, h2 := advBytes(4, 100000), advBytes(5, 100001)
	f1 := a.save("H/h1.bin", h1)
	f2 := a.save("H/sub/h2.bin", h2) // cannot upload
	a.waitFor("h1 to upload", 20*time.Second, func() bool { return a.uploadedHeld(f1.ID) })
	anchor := a.anchor()
	// Far longer than the quiet time of the folder (300 ms here).
	time.Sleep(2500 * time.Millisecond)
	if got := a.onDisk(h1); len(got) != 1 {
		t.Fatalf("h1 was uploaded but its folder is not finished: it must stay on this Mac; found %d copies in the queue", len(got))
	}
	if got := a.onDisk(h2); len(got) != 1 {
		t.Fatalf("h2 has not uploaded and must stay on this Mac; found %d copies", len(got))
	}
	if !a.uploadedHeld(f1.ID) {
		it, _ := a.item(f1.ID)
		t.Fatalf("h1 should be uploaded and held (Held=true): %+v", it)
	}
	if it, _ := a.item(f2.ID); !it.Waiting {
		t.Fatalf("h2 should show as waiting: %+v", it)
	}
	if gone := a.deletedSince(anchor); len(gone) != 0 {
		t.Fatalf("Finder was told these are gone while the folder was unfinished: %v", gone)
	}
	st := a.status()
	if st.PendingUploads != 1 || st.LastError == "" {
		t.Logf("status while h2 can't upload: pending %d lastError %q", st.PendingUploads, st.LastError)
	}
	unblock()
	a.waitFor("folder H to finish", 30*time.Second, a.settled)
	for _, id := range []string{first.ID, second.ID, other.ID, f1.ID, f2.ID} {
		// The mark goes a moment after the files left the queue.
		a.waitFor("Finder to hear that everything uploaded", 5*time.Second, func() bool {
			it, code := a.item(id)
			return code == 200 && !it.Waiting
		})
	}
	fresh := a.fresh()
	for p, want := range map[string][]byte{"F/sub/a1.bin": a1, "F/a2.bin": a2, "G/other.bin": b1, "H/h1.bin": h1, "H/sub/h2.bin": h2} {
		if !bytes.Equal(fresh[p], want) {
			t.Errorf("cloud has %d bytes for %s, want %d", len(fresh[p]), p, len(want))
		}
	}
}

// SPEC 1+3: what was uploaded is checked in the cloud before its folder
// goes. A file the cloud lost, cut short, spoiled or swapped is put right
// from the copy on this Mac.
func TestAdvCloudCopyDamagedAfterUpload(t *testing.T) {
	modes := map[string]func(t *testing.T, a *advEnv, p string, data []byte){
		"deleted": func(t *testing.T, a *advEnv, p string, data []byte) {
			if err := os.Remove(a.cloudPath(p)); err != nil {
				t.Fatal(err)
			}
		},
		"truncated": func(t *testing.T, a *advEnv, p string, data []byte) {
			cp := a.cloudPath(p)
			b, _ := os.ReadFile(cp)
			if err := os.WriteFile(cp, b[:len(b)/2], 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"garbage same size": func(t *testing.T, a *advEnv, p string, data []byte) {
			cp := a.cloudPath(p)
			st, _ := os.Stat(cp)
			if err := os.WriteFile(cp, advBytes(99, int(st.Size())), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"one flipped byte": func(t *testing.T, a *advEnv, p string, data []byte) {
			cp := a.cloudPath(p)
			b, _ := os.ReadFile(cp)
			b[len(b)-3] ^= 0x40
			if err := os.WriteFile(cp, b, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"empty": func(t *testing.T, a *advEnv, p string, data []byte) {
			if err := os.WriteFile(a.cloudPath(p), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, damage := range modes {
		t.Run(name, func(t *testing.T) {
			a := advNew(t)
			x, y := advBytes(10, 150000), advBytes(11, 3000)
			a.mkdirs("D/sub")
			unblock := a.block("D/sub")
			xi := a.save("D/x.bin", x)
			a.save("D/sub/y.bin", y) // keeps the folder open
			a.waitFor("x to upload", 20*time.Second, func() bool { return a.uploadedHeld(xi.ID) })
			damage(t, a, "D/x.bin", x)
			unblock()
			// Until the cloud has x again, it must stay here.
			deadline := time.Now().Add(40 * time.Second)
			for time.Now().Before(deadline) {
				if a.settled() {
					break
				}
				live, _ := a.queued()
				if len(live) > 0 {
					if len(a.onDisk(x)) == 0 {
						// x left the queue: it must be right in the cloud now.
						fresh := a.fresh()
						if !bytes.Equal(fresh["D/x.bin"], x) {
							t.Fatalf("x was deleted from this Mac but the cloud has %d bytes of %d (equal=%v)", len(fresh["D/x.bin"]), len(x), bytes.Equal(fresh["D/x.bin"], x))
						}
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !a.settled() {
				live, _ := a.queued()
				t.Fatalf("never settled: %d live entries, status %+v", len(live), a.status())
			}
			fresh := a.fresh()
			if !bytes.Equal(fresh["D/x.bin"], x) {
				t.Errorf("the cloud has %d bytes for D/x.bin, want %d, equal=%v", len(fresh["D/x.bin"]), len(x), bytes.Equal(fresh["D/x.bin"], x))
			}
			if !bytes.Equal(fresh["D/sub/y.bin"], y) {
				t.Errorf("the cloud's D/sub/y.bin is wrong")
			}
			if len(fresh) != 2 {
				names := []string{}
				for k := range fresh {
					names = append(names, k)
				}
				t.Errorf("the cloud holds %v, want just the two files", names)
			}
		})
	}
}

// cloudPut puts a valid Lockling file straight into the cloud, as another
// Mac would have.
func (a *advEnv) cloudPut(p string, data []byte) {
	a.t.Helper()
	st, err := a.e.stackOrErr()
	if err != nil {
		a.t.Fatal(err)
	}
	if _, err := operations.Rcat(context.Background(), st.Crypt, p, io.NopCloser(bytes.NewReader(data)), time.Now(), nil); err != nil {
		a.t.Fatalf("cloudPut %s: %v", p, err)
	}
}

// SPEC 3: a cloud file that is garbage (cut off, or not a Lockling file) where
// a new file is going is put right; a valid different file is never
// overwritten, and both are kept.
func TestAdvExistingCloudFileAtThePath(t *testing.T) {
	t.Run("someone else's valid file is kept", func(t *testing.T) {
		a := advNew(t)
		mine := advBytes(21, 7000)
		other := advBytes(20, 5000)
		a.mkdirs("docs")
		_ = a.tree()                    // the engine has listed docs: empty
		a.cloudPut("docs/a.txt", other) // another Mac got there first
		a.save("docs/a.txt", mine)
		a.waitFor("settled", 30*time.Second, a.settled)
		fresh := a.fresh()
		var haveOther, haveMine bool
		for p, c := range fresh {
			if bytes.Equal(c, other) {
				haveOther = true
				if p != "docs/a.txt" {
					t.Errorf("the other file moved to %s", p)
				}
			}
			if bytes.Equal(c, mine) {
				haveMine = true
			}
		}
		if !haveOther || !haveMine || len(fresh) != 2 {
			names := map[string]int{}
			for p, c := range fresh {
				names[p] = len(c)
			}
			t.Fatalf("both files must be kept: other=%v mine=%v; cloud has %v", haveOther, haveMine, names)
		}
	})
	for _, kind := range []string{"garbage", "truncated", "empty"} {
		t.Run("a "+kind+" cloud file is replaced", func(t *testing.T) {
			a := advNew(t)
			mine := advBytes(31, 21000)
			a.mkdirs("d")
			_ = a.tree()
			// What the cloud has at that path: first a real file, to learn its size.
			a.cloudPut("d/x.bin", advBytes(33, 21000))
			cp := a.cloudPath("d/x.bin")
			raw, _ := os.ReadFile(cp)
			switch kind {
			case "garbage":
				_ = os.WriteFile(cp, advBytes(32, len(raw)), 0o600)
			case "truncated":
				_ = os.WriteFile(cp, raw[:len(raw)/3], 0o600)
			case "empty":
				_ = os.WriteFile(cp, nil, 0o600)
			}
			a.save("d/x.bin", mine)
			a.waitFor("settled", 30*time.Second, a.settled)
			fresh := a.fresh()
			if !bytes.Equal(fresh["d/x.bin"], mine) || len(fresh) != 1 {
				names := map[string]int{}
				for p, c := range fresh {
					names[p] = len(c)
				}
				t.Fatalf("the cloud's d/x.bin has %d bytes (want the saved %d); cloud: %v", len(fresh["d/x.bin"]), len(mine), names)
			}
		})
	}
}

func (a *advEnv) lookupItem(p string) (fp.Item, int) {
	code, it := a.lookup(p)
	return it, code
}

func (a *advEnv) addr() string { return a.srv.Listener.Addr().String() }

// rawPut sends a save whose body stops after sent bytes, and then the
// connection is closed.
func (a *advEnv) rawPut(query string, declared int, chunked bool, body []byte) {
	a.t.Helper()
	conn, err := net.Dial("tcp", a.addr())
	if err != nil {
		a.t.Fatal(err)
	}
	var req strings.Builder
	fmt.Fprintf(&req, "PUT /fp/content?%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n", query, a.cfg.APIToken)
	if chunked {
		req.WriteString("Transfer-Encoding: chunked\r\n\r\n")
		if len(body) > 0 {
			fmt.Fprintf(&req, "%x\r\n", len(body))
		}
	} else {
		fmt.Fprintf(&req, "Content-Length: %d\r\n\r\n", declared)
	}
	_, _ = conn.Write([]byte(req.String()))
	_, _ = conn.Write(body)
	time.Sleep(50 * time.Millisecond)
	_ = conn.Close()
}

func (a *advEnv) noLeftovers(label string) {
	a.t.Helper()
	ents, _ := os.ReadDir(a.queueDir())
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".new-") || strings.HasPrefix(e.Name(), ".done-") {
			a.t.Errorf("%s: leftover %s in the queue folder", label, e.Name())
		}
	}
}

// SPEC 5: a save cut off halfway leaves nothing, and the old version stays.
func TestAdvCutOffSaveLeavesNothing(t *testing.T) {
	for _, paused := range []bool{false, true} {
		for _, chunked := range []bool{false, true} {
			t.Run(fmt.Sprintf("paused=%v chunked=%v", paused, chunked), func(t *testing.T) {
				a := advNew(t)
				v1 := advBytes(40, 120000)
				it := a.save("keep.txt", v1)
				if !paused {
					a.waitFor("settled", 20*time.Second, a.settled)
				}
				if paused {
					a.pause()
				}
				before, _ := a.queued()
				half := advBytes(41, 300000)
				// A new file cut off.
				a.rawPut("parent=root&name=new.txt", 1000000, chunked, half)
				// An edit cut off.
				a.rawPut("id="+it.ID+"&base="+it.ContentVersion, 1000000, chunked, half)
				// And one cut off straight after the headers.
				a.rawPut("parent=root&name=empty-cut.txt", 500, chunked, nil)
				time.Sleep(600 * time.Millisecond)
				a.noLeftovers("after cut-off saves")
				if code, _ := a.lookup("new.txt"); code == 200 {
					t.Errorf("new.txt exists after its save was cut off")
				}
				if code, _ := a.lookup("empty-cut.txt"); code == 200 {
					t.Errorf("empty-cut.txt exists after its save was cut off")
				}
				code, got := a.read(it.ID)
				if code != 200 || !bytes.Equal(got, v1) {
					t.Errorf("the old version of keep.txt isn't there any more: %d, %d bytes", code, len(got))
				}
				after, _ := a.queued()
				if len(after) != len(before) {
					t.Errorf("the queue went from %d to %d entries", len(before), len(after))
				}
				if un := a.unsent(); len(un) != 0 {
					t.Errorf("unsent: %v", un)
				}
				if paused {
					a.resume()
				}
				a.waitFor("settled", 20*time.Second, a.settled)
				fresh := a.fresh()
				if len(fresh) != 1 || !bytes.Equal(fresh["keep.txt"], v1) {
					t.Errorf("the cloud has %d files; keep.txt right: %v", len(fresh), bytes.Equal(fresh["keep.txt"], v1))
				}
			})
		}
	}
}

// SPEC 7: a file deleted before it uploaded stays on disk for seven days.
func TestAdvDeletedBeforeUploadIsKeptSevenDays(t *testing.T) {
	a := advNew(t)
	a.pause()
	f := advBytes(50, 30000)
	g := advBytes(51, 40000)
	h := advBytes(52, 50000)
	fi := a.save("f.bin", f)
	a.save("dir/g.bin", g)
	a.save("dir/deeper/h.bin", h)
	dir := a.tree()["dir"]
	if code := a.remove(fi.ID); code != 200 {
		t.Fatalf("delete f: %d", code)
	}
	if code := a.remove(dir.ID); code != 200 {
		t.Fatalf("delete dir: %d", code)
	}
	if st := a.status(); st.KeptDeleted != 3 || st.PendingUploads != 0 {
		t.Fatalf("keptDeleted %d (want 3), pending %d (want 0)", st.KeptDeleted, st.PendingUploads)
	}
	for name, b := range map[string][]byte{"f": f, "g": g, "h": h} {
		if len(a.onDisk(b)) != 1 {
			t.Fatalf("%s deleted before upload must stay on disk", name)
		}
	}
	a.reopen()
	for name, b := range map[string][]byte{"f": f, "g": g, "h": h} {
		if len(a.onDisk(b)) != 1 {
			t.Fatalf("%s: after a restart the deleted-before-upload file is gone", name)
		}
	}
	if st := a.status(); st.KeptDeleted != 3 {
		t.Fatalf("after a restart keptDeleted is %d", st.KeptDeleted)
	}
	// Uploading must not bring them back.
	a.resume()
	time.Sleep(1200 * time.Millisecond)
	if fresh := a.fresh(); len(fresh) != 0 {
		t.Fatalf("deleted files came back in the cloud: %d files", len(fresh))
	}
	if len(a.onDisk(f)) != 1 {
		t.Fatalf("f was removed within a second of resuming")
	}
	// A week less a minute: kept. A week and a minute: gone.
	q := a.e.up.q
	q.Expire(time.Now().Add(7*24*time.Hour - 2*time.Minute))
	for name, b := range map[string][]byte{"f": f, "g": g, "h": h} {
		if len(a.onDisk(b)) != 1 {
			t.Fatalf("%s was removed before seven days", name)
		}
	}
	q.Expire(time.Now().Add(7*24*time.Hour + 2*time.Minute))
	for name, b := range map[string][]byte{"f": f, "g": g, "h": h} {
		if len(a.onDisk(b)) != 0 {
			t.Errorf("%s is still there after seven days", name)
		}
	}
}

// SPEC 7 (continued): a same-named file saved again after the delete doesn't
// take the old bytes' place on disk.
func TestAdvDeletedThenSavedAgain(t *testing.T) {
	a := advNew(t)
	a.pause()
	v1, v2 := advBytes(60, 1000), advBytes(61, 2000)
	it := a.save("same.txt", v1)
	a.remove(it.ID)
	a.save("same.txt", v2)
	if len(a.onDisk(v1)) != 1 {
		t.Fatalf("the deleted version vanished when the name was used again")
	}
	a.resume()
	a.waitFor("settled", 20*time.Second, a.settled)
	fresh := a.fresh()
	if !bytes.Equal(fresh["same.txt"], v2) || len(fresh) != 1 {
		t.Fatalf("cloud: %d files, same.txt right=%v", len(fresh), bytes.Equal(fresh["same.txt"], v2))
	}
	if len(a.onDisk(v1)) != 1 {
		t.Fatalf("the deleted version didn't stay for the week")
	}
}

// SPEC 4: the queue folder is wiped, or damaged: nothing waiting may be
// listed as gone, and it appears in /fp/unsent.
func TestAdvDamagedQueueNeverMakesWaitingFilesLookGone(t *testing.T) {
	type damage struct {
		name string
		do   func(t *testing.T, q string, live []qEntry)
	}
	each := func(live []qEntry, fn func(e qEntry)) {
		for _, e := range live {
			fn(e)
		}
	}
	damages := []damage{
		{"whole queue folder removed", func(t *testing.T, q string, live []qEntry) {
			if err := os.RemoveAll(q); err != nil {
				t.Fatal(err)
			}
		}},
		{"queue folder replaced by a file", func(t *testing.T, q string, live []qEntry) {
			_ = os.RemoveAll(q)
			if err := os.WriteFile(q, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"entry folders removed", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) { _ = os.RemoveAll(e.Dir) })
		}},
		{"entry.json removed", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) { _ = os.Remove(filepath.Join(e.Dir, "entry.json")) })
		}},
		{"entry.json empty", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) { _ = os.WriteFile(filepath.Join(e.Dir, "entry.json"), nil, 0o600) })
		}},
		{"entry.json garbage", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) {
				_ = os.WriteFile(filepath.Join(e.Dir, "entry.json"), []byte("{{{ not json \x00\xff"), 0o600)
			})
		}},
		{"entry.json truncated", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) {
				raw, _ := os.ReadFile(filepath.Join(e.Dir, "entry.json"))
				_ = os.WriteFile(filepath.Join(e.Dir, "entry.json"), raw[:len(raw)/2], 0o600)
			})
		}},
		{"content removed", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) { _ = os.Remove(filepath.Join(e.Dir, "file", e.Name)) })
		}},
		{"content truncated", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) { _ = os.Truncate(filepath.Join(e.Dir, "file", e.Name), e.Size/2) })
		}},
		{"content replaced by other bytes of the same size", func(t *testing.T, q string, live []qEntry) {
			each(live, func(e qEntry) {
				_ = os.WriteFile(filepath.Join(e.Dir, "file", e.Name), advBytes(77, int(e.Size)), 0o600)
			})
		}},
	}
	for _, d := range damages {
		t.Run(d.name, func(t *testing.T) {
			a := advNew(t)
			a.pause()
			files := map[string][]byte{"top.bin": advBytes(70, 9000), "dir/a.bin": advBytes(71, 33000), "dir/sub/b.bin": advBytes(72, 70000)}
			ids := map[string]string{}
			for p, b := range files {
				ids[p] = a.save(p, b).ID
			}
			anchor := a.anchor()
			live, _ := a.queued()
			if len(live) != 3 {
				t.Fatalf("expected 3 queued, have %d", len(live))
			}
			if _, err := a.e.eject(30 * time.Millisecond); err != nil {
				t.Fatal(err)
			}
			d.do(t, a.queueDir(), live)
			a.connect()
			// The root and the folders are listed: that is when the cloud's list is compared.
			_ = a.tree()
			time.Sleep(300 * time.Millisecond)
			gone := a.deletedSince(anchor)
			for _, id := range gone {
				for p, fid := range ids {
					if fid == id {
						t.Errorf("Finder was told %s is gone (it never uploaded)", p)
					}
				}
			}
			unsent := map[string]bool{}
			for _, it := range a.unsent() {
				unsent[it.ID] = true
			}
			tree := a.tree()
			for p := range files {
				if _, ok := tree[p]; !ok {
					t.Errorf("%s isn't listed any more", p)
				}
				if !unsent[ids[p]] {
					// it may still be queued (damage didn't hit it): then it uploads
					if _, code := a.item(ids[p]); code != 200 {
						t.Errorf("%s: not in /fp/unsent and the item is gone (%d)", p, code)
					}
				}
			}
			// Open must not have destroyed what was damaged.
			if strings.Contains(d.name, "folder removed") || strings.Contains(d.name, "replaced by a file") || strings.Contains(d.name, "entry folders removed") {
				return
			}
			for _, e := range live {
				if _, err := os.Stat(e.Dir); err != nil {
					t.Errorf("%s: the damaged entry folder %s was deleted: %v", d.name, filepath.Base(e.Dir), err)
				}
			}
		})
	}
}

// SPEC 4/2: after the queue was wiped, Finder's copy is sent again through
// PUT ?id= and then uploads by itself.
func TestAdvWipedQueueResendFromFinder(t *testing.T) {
	a := advNew(t)
	a.pause()
	body := advBytes(80, 120000)
	it := a.save("photos/img.raw", body)
	if _, err := a.e.eject(30 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(a.queueDir()); err != nil {
		t.Fatal(err)
	}
	a.connect()
	a.pause()
	un := a.unsent()
	if len(un) != 1 || un[0].ID != it.ID {
		t.Fatalf("unsent = %+v, want the one file %s", un, it.ID)
	}
	if code, b := a.read(it.ID); code == 200 {
		t.Fatalf("reading a file only Finder has gave %d bytes with status 200", len(b))
	}
	cur, _ := a.item(it.ID)
	code, _, conflict := a.edit(it.ID, cur.ContentVersion, body)
	if code != 200 || conflict != nil {
		t.Fatalf("resend: %d conflict=%v", code, conflict)
	}
	if un := a.unsent(); len(un) != 0 {
		t.Fatalf("still unsent after the resend: %+v", un)
	}
	a.resume()
	a.waitFor("settled", 20*time.Second, a.settled)
	fresh := a.fresh()
	if len(fresh) != 1 || !bytes.Equal(fresh["photos/img.raw"], body) {
		names := map[string]int{}
		for p, c := range fresh {
			names[p] = len(c)
		}
		t.Fatalf("cloud after resend: %v", names)
	}
	if after, _ := a.item(it.ID); after.Waiting {
		t.Errorf("still waiting after upload: %+v", after)
	}
}

// SPEC 4: the item database is gone. Files that wait must still be listed,
// still upload, and nothing may be uploaded twice or lost.
func TestAdvItemDatabaseGone(t *testing.T) {
	a := advNew(t)
	a.pause()
	files := map[string][]byte{"one.bin": advBytes(90, 5000), "d/two.bin": advBytes(91, 66000), "d/e/three.bin": advBytes(92, 100)}
	for p, b := range files {
		a.save(p, b)
	}
	if _, err := a.e.eject(30 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.e.itemsFile(a.keys.VaultID)); err != nil {
		t.Fatal(err)
	}
	a.connect()
	a.pause()
	tree := a.tree()
	for p := range files {
		it, ok := tree[p]
		if !ok {
			t.Errorf("%s waits in the queue but isn't listed after the item database was lost", p)
			continue
		}
		if !it.Waiting {
			t.Errorf("%s should show as waiting: %+v", p, it)
		}
		if code, b := a.read(it.ID); code != 200 || !bytes.Equal(b, files[p]) {
			t.Errorf("%s: can't be read from the queue: %d (%d bytes)", p, code, len(b))
		}
	}
	a.resume()
	a.waitFor("settled", 30*time.Second, a.settled)
	fresh := a.fresh()
	if len(fresh) != len(files) {
		t.Errorf("cloud has %d files, want %d", len(fresh), len(files))
	}
	for p, b := range files {
		if !bytes.Equal(fresh[p], b) {
			t.Errorf("cloud's %s is wrong (%d bytes)", p, len(fresh[p]))
		}
	}
}

// SPEC 4: a file the cloud never got, in an item database that survived, in a
// folder that the cloud doesn't list: the next full listing mustn't remove it.
func TestAdvListingDoesNotDropUnsentRecords(t *testing.T) {
	a := advNew(t)
	a.pause()
	it := a.save("zz/inner/only.bin", advBytes(95, 777))
	tr, _ := a.e.fpTreeOrErr()
	anchor := a.anchor()
	for i := 0; i < 3; i++ {
		if err := tr.SyncAll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gone := a.deletedSince(anchor); len(gone) != 0 {
		t.Fatalf("a full listing told Finder these are gone while unsent: %v", gone)
	}
	if got, code := a.item(it.ID); code != 200 || !got.Waiting {
		t.Fatalf("item: %d %+v", code, got)
	}
}
