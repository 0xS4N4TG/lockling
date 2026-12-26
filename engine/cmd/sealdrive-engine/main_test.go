package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests run the real program: this test binary, started again with
// runEngine set, is the engine.
const runEngine = "LOCKLING_TEST_RUN_ENGINE"

func TestMain(m *testing.M) {
	if os.Getenv(runEngine) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

const token = "0123456789abcdef0123"

type proc struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	port  chan int
	exit  chan struct{}
	url   string
}

func start(t *testing.T, dir string, cacheDir string) *proc {
	t.Helper()
	p := &proc{t: t, cmd: exec.Command(os.Args[0]), port: make(chan int, 1), exit: make(chan struct{})}
	p.cmd.Env = append(os.Environ(), runEngine+"=1")
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]string{"apiToken": token, "supportDir": filepath.Join(dir, "support"),
		"cacheDir": filepath.Join(dir, cacheDir), "oldCacheDir": filepath.Join(dir, "old-cache"), "localDir": filepath.Join(dir, "cloud")})
	fmt.Fprintf(p.stdin, "%s\n", cfg)
	go func() {
		line, _ := bufio.NewReader(out).ReadBytes('\n')
		var r struct{ Port int }
		if json.Unmarshal(line, &r) == nil && r.Port != 0 {
			p.port <- r.Port
		}
		_, _ = io.Copy(io.Discard, out)
		_ = p.cmd.Wait()
		close(p.exit)
	}()
	t.Cleanup(func() { _ = p.cmd.Process.Kill(); <-p.exit })
	return p
}

func (p *proc) ready(within time.Duration) {
	p.t.Helper()
	select {
	case n := <-p.port:
		p.url = fmt.Sprintf("http://127.0.0.1:%d", n)
	case <-time.After(within):
		p.t.Fatal("the engine didn't start in time")
	}
}

func (p *proc) gone(within time.Duration) {
	p.t.Helper()
	select {
	case <-p.exit:
	case <-time.After(within):
		p.t.Fatal("the engine didn't exit in time")
	}
}

func (p *proc) do(method, path, body string, out any) []byte {
	p.t.Helper()
	req, _ := http.NewRequest(method, p.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		p.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			p.t.Fatal(err)
		}
	}
	return b
}

// connect signs in and opens the drive, making it on the first call.
func (p *proc) connect(masterKey string) string {
	p.t.Helper()
	p.do("POST", "/session", `{"token":"{}"}`, nil)
	if masterKey == "" {
		var k struct{ MasterKey string }
		p.do("POST", "/vault/create", `{"password":"a good long password"}`, &k)
		masterKey = k.MasterKey
	}
	p.do("POST", "/drive/connect", `{"masterKey":"`+masterKey+`"}`, nil)
	return masterKey
}

// addWaiting pauses uploads and adds a file, and returns its Finder ID.
func (p *proc) addWaiting(body string) string {
	p.t.Helper()
	p.do("POST", "/uploads/pause", "", nil)
	var made struct{ Item struct{ ID string } }
	p.do("PUT", "/fp/content?parent=root&name=photo.jpg", body, &made)
	return made.Item.ID
}

// arrives resumes uploads, which stay paused after a restart, waits for the
// file, and checks the file, its ID and the warning
// about files changed outside Lockling.
func (p *proc) arrives(id, body string) {
	p.t.Helper()
	p.do("POST", "/uploads/resume", "", nil)
	deadline := time.Now().Add(30 * time.Second)
	for {
		var s struct {
			PendingUploads int
			Integrity      struct {
				Checking bool
				Problems []any
			}
		}
		p.do("GET", "/status", "", &s)
		if s.PendingUploads == 0 && !s.Integrity.Checking {
			if len(s.Integrity.Problems) > 0 {
				p.t.Errorf("warned about its own files: %v", s.Integrity.Problems)
			}
			break
		}
		if time.Now().After(deadline) {
			p.t.Fatal("the file never uploaded")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := p.do("GET", "/fp/content?id="+id, "", nil); !bytes.Equal(got, []byte(body)) {
		p.t.Errorf("read back %q, want %q", got, body)
	}
}

// A crash, a power cut or Force Quit of the engine: nothing gets to run.
func TestKilledEngineKeepsWaitingFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := start(t, dir, "staging")
	a.ready(30 * time.Second)
	key := a.connect("")
	id := a.addWaiting("only copy")
	_ = a.cmd.Process.Kill()
	a.gone(10 * time.Second)

	b := start(t, dir, "staging")
	b.ready(30 * time.Second)
	b.connect(key)
	b.arrives(id, "only copy")
}

// Force Quit of the app, opened again at once: the engine is left behind
// for a moment, and the new one must wait for it.
func TestReopenedAppWaitsForTheOldEngine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := start(t, dir, "staging")
	a.ready(30 * time.Second)
	key := a.connect("")
	id := a.addWaiting("only copy")

	b := start(t, dir, "staging")
	select {
	case <-b.port:
		t.Fatal("two engines were running at once")
	case <-time.After(2 * time.Second):
	}
	_ = a.stdin.Close() // the app is gone
	a.gone(20 * time.Second)
	b.ready(30 * time.Second)
	b.connect(key)
	b.arrives(id, "only copy")
}

// The quit gives uploads two minutes. Force Quit during it cuts that short.
func TestForceQuitCutsAQuitShort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := start(t, dir, "staging")
	a.ready(30 * time.Second)
	key := a.connect("")
	id := a.addWaiting("only copy")
	a.do("POST", "/shutdown", "", nil)
	_ = a.stdin.Close()
	a.gone(20 * time.Second)

	b := start(t, dir, "staging")
	b.ready(30 * time.Second)
	b.connect(key)
	b.arrives(id, "only copy")
}

// An update from a version that kept waiting files in ~/Library/Caches.
func TestWaitingFilesMoveOutOfCaches(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a := start(t, dir, "old-cache")
	a.ready(30 * time.Second)
	key := a.connect("")
	id := a.addWaiting("only copy")
	_ = a.cmd.Process.Kill()
	a.gone(10 * time.Second)
	leaveAsOldVersion(t, dir, "only copy")

	b := start(t, dir, "staging")
	b.ready(30 * time.Second)
	b.connect(key)
	if left, _ := filepath.Glob(filepath.Join(dir, "old-cache", "*")); len(left) != 0 {
		t.Errorf("still in the old place: %v", left)
	}
	b.arrives(id, "only copy")
}

// leaveAsOldVersion turns the upload queue of an engine that ran in
// "old-cache" into what versions up to 0.1.7 left: the file in rclone's
// cache, with a note that it still has to upload.
func leaveAsOldVersion(t *testing.T, dir, body string) {
	t.Helper()
	vaults, _ := filepath.Glob(filepath.Join(dir, "old-cache Queue", "*"))
	if len(vaults) != 1 {
		t.Fatalf("queues: %v", vaults)
	}
	if err := os.RemoveAll(vaults[0]); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "old-cache", filepath.Base(vaults[0]))
	for sub, text := range map[string]string{"vfs": body, "vfsMeta": fmt.Sprintf(`{"Size":%d,"Dirty":true}`, len(body))} {
		f := filepath.Join(cache, sub, "sealdrive", "photo.jpg")
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
