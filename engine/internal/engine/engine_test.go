package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
)

func init() {
	// Tests never talk to the real expiry service. This one always says
	// yes and remembers each link's half, so keyFromURL can put a key
	// back together; a test that wants more puts a fakeWorker in KeyAPI.
	KeyAPI = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/api/k" {
			var in struct{ ID, Half string }
			if json.NewDecoder(r.Body).Decode(&in) == nil {
				testHalves.Store(in.ID, in.Half)
			}
			w.WriteHeader(201)
			return
		}
		w.WriteHeader(204)
	})).URL + "/api"
	vault.DefaultKDF = vault.KDFParams{Time: 1, Memory: 8 * 1024, Threads: 1}
	vault.KDFTarget = 0
}

// testHalves is every key half a test's expiry service was given, by share ID.
var testHalves sync.Map

type client struct {
	t   *testing.T
	url string
	tok string
}

func (c client) do(method, path string, body any, out any) int {
	c.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, c.url+path, &buf)
	req.Header.Set("Authorization", "Bearer "+c.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestEngineFlow(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		APIToken:   "0123456789abcdef0123",
		SupportDir: filepath.Join(dir, "support"),
		CacheDir:   filepath.Join(dir, "cache"),
		LocalDir:   filepath.Join(dir, "cloud"),
	}
	e := New(cfg)
	srv := httptest.NewServer(e.Handler(func() {}))
	defer srv.Close()
	c := client{t, srv.URL, cfg.APIToken}

	// Auth is required.
	if code := (client{t, srv.URL, "wrong-token-wrong-token"}).do("GET", "/status", nil, nil); code != 401 {
		t.Fatalf("no auth: %d", code)
	}
	if code := c.do("GET", "/vault", nil, nil); code != 401 {
		t.Fatalf("vault before sign-in: %d", code)
	}
	if code := c.do("POST", "/session", map[string]string{"token": "{}"}, nil); code != 200 {
		t.Fatalf("session: %d", code)
	}
	var vi VaultInfo
	c.do("GET", "/vault", nil, &vi)
	if vi.Exists {
		t.Fatal("vault exists before setup")
	}
	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "short"}, nil); code != 403 {
		t.Fatalf("weak password: %d", code)
	}
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 || keys.MasterKey == "" || keys.RecoveryKey == "" {
		t.Fatalf("create: %d %+v", code, keys)
	}

	// A "second Mac": fresh engine, same cloud, unlocks with the password.
	e2 := New(cfg)
	srv2 := httptest.NewServer(e2.Handler(func() {}))
	defer srv2.Close()
	c2 := client{t, srv2.URL, cfg.APIToken}
	c2.do("POST", "/session", map[string]string{"token": "{}"}, nil)
	if code := c2.do("POST", "/vault/unlock", map[string]string{"password": "wrong password here"}, nil); code != 403 {
		t.Fatalf("wrong password: %d", code)
	}
	var k2 Keys
	if code := c2.do("POST", "/vault/unlock", map[string]string{"password": "a good long password"}, &k2); code != 200 || k2.MasterKey != keys.MasterKey {
		t.Fatalf("unlock: %d", code)
	}
	// Forgotten password: recovery key, then a new password.
	var k3 Keys
	if code := c2.do("POST", "/vault/recover", map[string]string{"recoveryKey": strings.ToLower(keys.RecoveryKey), "newPassword": "another long password"}, &k3); code != 200 || k3.MasterKey != keys.MasterKey {
		t.Fatalf("recover: %d", code)
	}

	// Connect on the first Mac (it reloads the vault after the change).
	e.mu.Lock()
	e.vf = nil
	e.mu.Unlock()
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	st, _ := e.stackOrErr()
	_ = st.VFS.MkdirAll("Projects/Film", 0o777)
	_ = st.VFS.WriteFile("Projects/Film/harbor-reel.mov", bytes.Repeat([]byte("x"), 200000), 0o666)
	_ = st.VFS.WriteFile("Projects/notes.txt", []byte("hi"), 0o666)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var s Status
		c.do("GET", "/status", nil, &s)
		if s.Connected && s.PendingUploads == 0 && len(s.Uploads) == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	var files []FileInfo
	if code := c.do("GET", "/files?path=Projects", nil, &files); code != 200 || len(files) != 2 || !files[0].IsDir {
		t.Fatalf("list: %d %+v", code, files)
	}
	// Search reads the item store, which Finder's writes and the change
	// watcher keep current. This test wrote straight to the VFS, so list
	// the drive into the store first.
	if tr, err := e.fpTreeOrErr(); err != nil {
		t.Fatal(err)
	} else if err := tr.SyncAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	var hits []SearchHit
	c.do("GET", "/search?q=reel", nil, &hits)
	if len(hits) != 1 || hits[0].Path != "Projects/Film/harbor-reel.mov" {
		t.Fatalf("search: %+v", hits)
	}
	if code, _, b := c.raw("POST", "/offline", strings.NewReader(`{"path":"Projects/Film","keep":true}`), nil); code != 200 {
		t.Fatalf("offline: %d %s", code, b)
	}
	var off []string
	c.do("GET", "/offline", nil, &off)
	if len(off) != 1 {
		t.Fatalf("offline list: %v", off)
	}
	c.do("GET", "/files?path=Projects/Film", nil, &files)
	if !files[0].Offline {
		t.Fatal("pinned file not marked offline")
	}
	if code := c.do("POST", "/files/delete", map[string]string{"path": "Projects/notes.txt"}, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	c.do("GET", "/search?q=notes", nil, &hits)
	if len(hits) != 0 {
		t.Fatalf("deleted file still found: %+v", hits)
	}
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": vault.NewMasterKey().String()}, nil); code != 403 {
		t.Fatalf("wrong key while connected: %d", code)
	}
	if code := c2.do("POST", "/drive/connect", map[string]string{"masterKey": vault.NewMasterKey().String()}, nil); code != 403 {
		t.Fatalf("wrong master key connect: %d", code)
	}
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
}

func newTestEngine(t *testing.T) (*Engine, client, Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		APIToken:   "0123456789abcdef0123",
		SupportDir: filepath.Join(dir, "support"),
		CacheDir:   filepath.Join(dir, "cache"),
		LocalDir:   filepath.Join(dir, "cloud"),
	}
	e := New(cfg)
	srv := httptest.NewServer(e.Handler(func() {}))
	t.Cleanup(srv.Close)
	// A drive left connected would be picked up by the next test's engine.
	t.Cleanup(func() { _ = e.Eject() })
	c := client{t, srv.URL, cfg.APIToken}
	if code := c.do("POST", "/session", map[string]string{"token": "{}"}, nil); code != 200 {
		t.Fatalf("session: %d", code)
	}
	return e, c, cfg
}

// If vault.json can't be seen but encrypted files (or the marker) are in
// Drive, setup must refuse rather than make a new key.
func TestNoNewKeyOverExistingFiles(t *testing.T) {
	_, c, cfg := newTestEngine(t)
	data := filepath.Join(cfg.LocalDir, "Sealdrive", "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(data, "a3kq9"), []byte("ciphertext"), 0o600)
	var out map[string]string
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &out); code != 409 || out["kind"] != "orphanData" {
		t.Fatalf("create over files: %d %v", code, out)
	}
	_ = os.RemoveAll(data)
	_ = os.WriteFile(filepath.Join(cfg.LocalDir, "Sealdrive", "sealdrive.json"), []byte(`{"vaultId":"old"}`), 0o600)
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &out); code != 409 || out["kind"] != "orphanData" {
		t.Fatalf("create over marker: %d %v", code, out)
	}
}

func TestMarkerMismatchStopsConnect(t *testing.T) {
	e, c, cfg := newTestEngine(t)
	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
		t.Fatalf("create: %d", code)
	}
	marker := filepath.Join(cfg.LocalDir, "Sealdrive", "sealdrive.json")
	b, err := os.ReadFile(marker)
	if err != nil || !strings.Contains(string(b), keys.VaultID) {
		t.Fatalf("marker: %s %v", b, err)
	}
	_ = os.WriteFile(marker, []byte(`{"vaultId":"someone-else"}`), 0o600)
	var out map[string]string
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, &out); code != 409 || out["kind"] != "vaultMismatch" {
		t.Fatalf("connect with wrong marker: %d %v", code, out)
	}
	if _, err := e.stackOrErr(); err == nil {
		t.Fatal("connected anyway")
	}
}

func TestTrashOnlyListedIDsAndSignOutClearsCache(t *testing.T) {
	_, c, cfg := newTestEngine(t)
	var keys Keys
	c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	for _, p := range []string{"/trash/restore", "/trash/delete"} {
		if code := c.do("POST", p, map[string]string{"id": "some-drive-file-id"}, nil); code != 400 {
			t.Fatalf("%s with unlisted id: %d", p, code)
		}
	}
	// Many at once: 200, with the unlisted one reported as failed.
	var batch struct {
		Failed []DeleteFailure `json:"failed"`
	}
	if code := c.do("POST", "/trash/delete", map[string]any{"ids": []string{"some-drive-file-id"}}, &batch); code != 200 || len(batch.Failed) != 1 || batch.Failed[0].Path != "some-drive-file-id" {
		t.Fatalf("/trash/delete with ids: %d %+v", code, batch)
	}
	cache := filepath.Join(cfg.CacheDir, keys.VaultID)
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("no cache after connect: %v", err)
	}
	if code := c.do("POST", "/signout", nil, nil); code != 200 {
		t.Fatalf("signout: %d", code)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("cache left after sign-out: %v", err)
	}
}

func TestClearCacheNeedsEject(t *testing.T) {
	_, c, cfg := newTestEngine(t)
	var keys Keys
	c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys)
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	cache := filepath.Join(cfg.CacheDir, keys.VaultID)
	if code := c.do("POST", "/cache/clear", nil, nil); code != 400 {
		t.Fatalf("clear while connected: %d", code)
	}
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
	if code := c.do("POST", "/cache/clear", nil, nil); code != 200 {
		t.Fatalf("clear: %d", code)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("cache still there: %v", err)
	}
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("reconnect: %d", code)
	}
}

func TestTamperedManifestStopsConnect(t *testing.T) {
	_, c, cfg := newTestEngine(t)
	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
		t.Fatalf("create: %d", code)
	}
	connect := func() (int, map[string]any) {
		var out map[string]any
		code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey}, &out)
		return code, out
	}
	if code, out := connect(); code != 200 {
		t.Fatalf("connect: %d %v", code, out)
	}
	var st Status
	c.do("GET", "/status", nil, &st)
	if st.Integrity == nil {
		t.Fatal("no integrity in status")
	}
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
	idx := filepath.Join(cfg.LocalDir, ".appdata", "manifest.json")
	if _, err := os.Stat(idx); err != nil {
		t.Fatalf("manifest not written: %v", err)
	}
	// The list in Drive is replaced with junk.
	_ = os.WriteFile(idx, []byte(`{"format":"sealdrive-manifest-v1","vaultId":"x","seq":99}`), 0o600)
	if code, out := connect(); code != 409 || out["kind"] != "tampered" {
		t.Fatalf("tampered connect: %d %v", code, out)
	}
	if code := c.do("POST", "/integrity/trust", map[string]string{"masterKey": "bad"}, nil); code == 200 {
		t.Fatal("trust with a bad key")
	}
	if code := c.do("POST", "/integrity/trust", map[string]string{"masterKey": keys.MasterKey}, nil); code != 200 {
		t.Fatalf("trust: %d", code)
	}
	if code, out := connect(); code != 200 {
		t.Fatalf("connect after trust: %d %v", code, out)
	}
	// Trusting needs the drive ejected.
	if code := c.do("POST", "/integrity/trust", map[string]string{"masterKey": keys.MasterKey}, nil); code != 400 {
		t.Fatalf("trust while connected: %d", code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.do("GET", "/status", nil, &st)
		if st.Integrity != nil && !st.Integrity.Checking {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check never finished")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(st.Integrity.Problems) != 0 || st.Integrity.Error != "" {
		t.Fatalf("integrity: %+v", st.Integrity)
	}
}

func TestPasswordStrengthRoute(t *testing.T) {
	_, c, _ := newTestEngine(t)
	var st vault.Strength
	if code := c.do("POST", "/password/strength", map[string]string{"password": "qwerty123456!"}, &st); code != 200 || st.OK || st.Warning == "" {
		t.Fatalf("weak: %d %+v", code, st)
	}
	if code := c.do("POST", "/password/strength", map[string]string{"password": "violet tractor cinnamon"}, &st); code != 200 || !st.OK || st.Score != 4 {
		t.Fatalf("strong: %d %+v", code, st)
	}
	var out map[string]string
	if code := c.do("POST", "/vault/create", map[string]string{"password": "January2026!!"}, &out); code != 403 || out["kind"] != "badKey" {
		t.Fatalf("guessable password accepted: %d %v", code, out)
	}
}

// Two Connects at once (a double click on Unlock, or the app reconnecting
// while the person unlocks) must open the drive once. Before driveMu both
// opened it and the second failed with "open item store: timeout".
func TestConcurrentConnectsOpenTheDriveOnce(t *testing.T) {
	e, c, _ := newTestEngine(t)
	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
		t.Fatalf("create: %d", code)
	}
	const n = 6
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		go func() {
			<-start
			errs <- e.Connect(context.Background(), ConnectOptions{MasterKey: keys.MasterKey})
		}()
	}
	close(start)
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
	}
	if s := e.Status(); s.LastError != "" {
		t.Fatalf("connected with an error: %s", s.LastError)
	}
	if _, err := e.fpTreeOrErr(); err != nil {
		t.Fatalf("Finder item list: %v", err)
	}
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
}
