package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Finder drops its own copy of any file the engine stops listing. So a file
// that hadn't uploaded when Lockling quit (to install an update, say) must
// come back under the same ID, and upload.
func TestFilesWaitingAtQuitSurviveARestart(t *testing.T) {
	e, c, cfg := newTestEngine(t)
	var keys Keys
	c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
	connect := map[string]string{"masterKey": keys.MasterKey}
	if code := c.do("POST", "/drive/connect", connect, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	c.do("POST", "/uploads/pause", nil, nil)
	code, _, body := c.raw("PUT", "/fp/content?parent=root&name=thesis.txt", strings.NewReader("only copy"), nil)
	if code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	var made struct{ Item struct{ ID string } }
	if err := json.Unmarshal(body, &made); err != nil || made.Item.ID == "" {
		t.Fatalf("create reply: %s %v", body, err)
	}
	// Give up before the upload starts, as a quit does after two minutes.
	if left, err := e.eject(50 * time.Millisecond); left != 1 || err != nil {
		t.Fatalf("eject: %d left, %v", left, err)
	}
	// Neither of these may take the waiting file with it.
	if code := c.do("POST", "/cache/clear", nil, nil); code != 200 {
		t.Fatalf("clear cache: %d", code)
	}
	if code := c.do("POST", "/signout", nil, nil); code != 409 {
		t.Fatalf("sign-out with a file waiting: %d", code)
	}

	if code := c.do("POST", "/drive/connect", connect, nil); code != 200 {
		t.Fatalf("reconnect: %d", code)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		tree, err := e.fpTreeOrErr()
		if err != nil {
			t.Fatal(err)
		}
		if tree.FullSynced() && e.Status().PendingUploads == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the file never uploaded")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// The first read after the upload: rclone would call the file empty.
	code, _, body = c.raw("GET", "/fp/content?id="+made.Item.ID, nil, nil)
	if code != 200 || string(body) != "only copy" {
		t.Fatalf("read back by its Finder ID: %d %q", code, body)
	}
	if up, _ := os.ReadDir(filepath.Join(cfg.LocalDir, "Sealdrive", "data")); len(up) != 1 {
		t.Fatalf("want 1 file in the storage, got %d", len(up))
	}
}
