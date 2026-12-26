package engine

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakeb2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakedropbox"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
	"github.com/rclone/rclone/fs"
)

const (
	b2KeyID  = "000123456789abcdef0000001"
	b2KeyVal = "K000aBcDeFgHiJkLmNoPqRsTuVwXyZ12"
)

func providerEngine(t *testing.T, mod func(*Config)) (*Engine, client) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		APIToken:   "0123456789abcdef0123",
		SupportDir: filepath.Join(dir, "support"),
		CacheDir:   filepath.Join(dir, "cache"),
		TopFolder:  "Sealdrive",
	}
	mod(&cfg)
	e := New(cfg)
	srv := httptest.NewServer(e.Handler(func() {}))
	t.Cleanup(srv.Close)
	return e, client{t, srv.URL, cfg.APIToken}
}

func errorKind(b []byte) (msg, kind string) {
	var out struct{ Error, Kind string }
	_ = json.Unmarshal(b, &out)
	return out.Error, out.Kind
}

func waitIdle(t *testing.T, c client) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var s Status
		c.do("GET", "/status", nil, &s)
		if s.Connected && s.PendingUploads == 0 && len(s.Uploads) == 0 {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("uploads did not finish")
}

// waitFor polls until cond is true. Uploads start a moment after a file is
// written, so "no uploads pending" right after a write proves nothing.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestBackblazeKeyCheck(t *testing.T) {
	srv := fakeb2.New(b2KeyID, b2KeyVal, "lockling-test")
	defer srv.Close()
	srv.Restricted = true
	_, c := providerEngine(t, func(cfg *Config) { cfg.b2Endpoint = srv.URL })
	good := map[string]string{"keyId": b2KeyID, "applicationKey": b2KeyVal}

	var res B2Check
	if code := c.do("POST", "/auth/backblaze/check", good, &res); code != 200 || !res.Restricted || len(res.Buckets) != 1 || res.Buckets[0] != "lockling-test" {
		t.Fatalf("restricted key: %d %+v", code, res)
	}
	// A key for the whole account lists the buckets through B2.
	srv.Restricted = false
	res = B2Check{}
	if code := c.do("POST", "/auth/backblaze/check", good, &res); code != 200 || res.Restricted || len(res.Buckets) != 1 {
		t.Fatalf("account key: %d %+v", code, res)
	}
	// Without listBuckets the person types the name.
	srv.Capabilities = []string{"listFiles", "readFiles", "writeFiles", "deleteFiles"}
	res = B2Check{}
	if code := c.do("POST", "/auth/backblaze/check", good, &res); code != 200 || len(res.Buckets) != 0 {
		t.Fatalf("no listBuckets: %d %+v", code, res)
	}

	// Mistakes get a plain message and never repeat the key.
	srv.Capabilities = []string{"listBuckets", "listFiles", "readFiles"}
	for name, tc := range map[string]struct {
		body map[string]string
		want string
	}{
		"wrong key":         {map[string]string{"keyId": b2KeyID, "applicationKey": "K000wrongwrongwrongwrongwrong12"}, "didn't accept"},
		"empty":             {map[string]string{}, "enter both"},
		"junk key id":       {map[string]string{"keyId": "not valid!", "applicationKey": b2KeyVal}, "Key ID"},
		"read-only key":     {good, "write files"},
		"read-only, spaces": {map[string]string{"keyId": " " + b2KeyID + " ", "applicationKey": b2KeyVal + "\n"}, "delete files"},
	} {
		code, _, body := c.raw("POST", "/auth/backblaze/check", strings.NewReader(mustJSON(tc.body)), nil)
		msg, kind := errorKind(body)
		if code != 400 || kind != "badRequest" || !strings.Contains(msg, tc.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
		if strings.Contains(string(body), b2KeyVal) {
			t.Errorf("%s: the response repeats the application key", name)
		}
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestBackblazeEndToEnd(t *testing.T) {
	srv := fakeb2.New(b2KeyID, b2KeyVal, "lockling-test")
	defer srv.Close()
	srv.Restricted = true
	cfgMod := func(cfg *Config) { cfg.b2Endpoint = srv.URL }
	e, c := providerEngine(t, cfgMod)
	connect := map[string]string{"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "lockling-test"}

	// The wrong bucket for a key limited to one.
	code, _, body := c.raw("POST", "/auth/backblaze/connect", strings.NewReader(mustJSON(map[string]string{
		"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "someone-elses"})), nil)
	if msg, _ := errorKind(body); code != 400 || !strings.Contains(msg, "limited to") {
		t.Fatalf("wrong bucket: %d %s", code, body)
	}
	// A bucket that does not exist, with a key that can see everything.
	srv.Restricted = false
	code, _, body = c.raw("POST", "/auth/backblaze/connect", strings.NewReader(mustJSON(map[string]string{
		"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "no-such-bucket"})), nil)
	if msg, _ := errorKind(body); code != 400 && code != 500 || !strings.Contains(msg, "no-such-bucket") {
		t.Fatalf("missing bucket: %d %s", code, body)
	}
	srv.Restricted = true
	if e.backend != nil {
		t.Fatal("a failed connect left a session behind")
	}

	var res struct {
		Token   string
		Account struct{ Bucket, Name string }
	}
	if code := c.do("POST", "/auth/backblaze/connect", connect, &res); code != 200 || res.Account.Bucket != "lockling-test" {
		t.Fatalf("connect: %d %+v", code, res)
	}
	var saved struct{ KeyID, ApplicationKey, Bucket string }
	if err := json.Unmarshal([]byte(res.Token), &saved); err != nil || saved.KeyID != b2KeyID || saved.ApplicationKey != b2KeyVal || saved.Bucket != "lockling-test" {
		t.Fatalf("token for the Keychain: %s", res.Token)
	}
	var tok map[string]any
	c.do("GET", "/session/token", nil, &tok)
	if tok["provider"] != "backblaze" || tok["token"] != res.Token {
		t.Fatalf("session token: %v", tok)
	}

	// Another provider can't take over a signed-in engine.
	if code, _, body := c.raw("POST", "/auth/dropbox/start", nil, nil); code != 400 || !strings.Contains(string(body), "sign out") {
		t.Fatalf("dropbox over b2: %d %s", code, body)
	}
	if code := c.do("POST", "/session", map[string]string{"token": "{}", "provider": "google"}, nil); code == 200 {
		t.Fatal("google session replaced a B2 session")
	}

	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
		t.Fatalf("create vault: %d", code)
	}
	// A cache size no other test uses: rclone hands out one shared file
	// layer to every connect with the same name and options, and a test
	// that never ejected would otherwise hand its old one to this test.
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey, "cacheMaxSize": "3G"}, nil); code != 200 {
		t.Fatalf("connect drive: %d", code)
	}
	st, _ := e.stackOrErr()
	_ = st.VFS.MkdirAll("Projects", 0o777)
	save(t, e, "Projects/notes.txt", []byte("secret notes"))
	waitFor(t, "the file to reach B2", func() bool {
		for _, n := range srv.Names() {
			if strings.HasPrefix(n, "Sealdrive/data/") && !strings.HasSuffix(n, ".lockling-dir") {
				return true
			}
		}
		return false
	})
	waitIdle(t, c)

	// Share links need Google. Recently Deleted starts empty, and Finder is
	// told items can go to the Trash.
	if code, _, body := c.raw("POST", "/share", strings.NewReader(`{"path":"Projects/notes.txt"}`), nil); code != 400 || !strings.Contains(string(body), "Google Drive") {
		t.Fatalf("share: %d %s", code, body)
	}
	var trash []any
	if code := c.do("GET", "/trash", nil, &trash); code != 200 || len(trash) != 0 {
		t.Fatalf("trash: %d %v", code, trash)
	}
	var item struct{ NoTrash bool }
	if code := c.do("GET", "/fp/lookup?path=Projects/notes.txt", nil, &item); code != 200 || item.NoTrash {
		t.Fatalf("noTrash: %d %+v", code, item)
	}

	// Changing the password replaces vault.json; the old sealed copy must
	// not stay in B2.
	if n := srv.Versions()["Sealdrive/.appdata/vault.json"]; n != 1 {
		t.Fatalf("vault.json versions before: %d", n)
	}
	if code := c.do("POST", "/vault/password", map[string]string{"masterKey": keys.MasterKey, "newPassword": "another long password"}, nil); code != 200 {
		t.Fatalf("change password: %d", code)
	}
	if n := srv.Versions()["Sealdrive/.appdata/vault.json"]; n != 1 {
		t.Fatalf("an older copy of the key stayed in B2 (%d versions)", n)
	}

	// A delete moves the file to Recently Deleted: nothing hidden is left
	// in the drive.
	if code := c.do("POST", "/files/delete", map[string]string{"path": "Projects/notes.txt"}, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	waitIdle(t, c)
	if srv.Calls["hide"] != 0 {
		t.Fatalf("delete hid the file %d times", srv.Calls["hide"])
	}
	for name := range srv.Versions() {
		if strings.HasPrefix(name, "Sealdrive/data/") && !strings.HasSuffix(name, ".lockling-dir") {
			t.Fatalf("%s survived the delete", name)
		}
	}
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
	if code := c.do("POST", "/signout", nil, nil); code != 200 {
		t.Fatalf("signout: %d", code)
	}

	// A fresh engine (the next launch) restores the session from the
	// Keychain token and finds the same vault.
	_, c2 := providerEngine(t, cfgMod)
	var open struct{ Account struct{ Bucket string } }
	if code := c2.do("POST", "/session", map[string]string{"provider": "backblaze", "token": res.Token}, &open); code != 200 || open.Account.Bucket != "lockling-test" {
		t.Fatalf("resume: %d %+v", code, open)
	}
	var vi VaultInfo
	if c2.do("GET", "/vault", nil, &vi); !vi.Exists {
		t.Fatal("vault not found after resume")
	}
	var again Keys
	if code := c2.do("POST", "/vault/unlock", map[string]string{"password": "another long password"}, &again); code != 200 || again.MasterKey != keys.MasterKey {
		t.Fatalf("unlock on the new engine: %d", code)
	}

	// A key that was deleted in Backblaze sends the person back to sign in.
	srv.Key = "K000somethingelsesomethingelse12"
	_, c3 := providerEngine(t, cfgMod)
	code, _, body = c3.raw("POST", "/session", strings.NewReader(mustJSON(map[string]string{"provider": "backblaze", "token": res.Token})), nil)
	if msg, kind := errorKind(body); code != 400 || kind != "badRequest" || !strings.Contains(msg, "didn't accept") {
		t.Fatalf("revoked key: %d %s", code, body)
	}
	if code, _, _ := c3.raw("POST", "/session", strings.NewReader(`{"provider":"backblaze","token":"{\"keyId\":\"x\"}"}`), nil); code != 400 {
		t.Fatalf("damaged token: %d", code)
	}
}

func TestDropboxEndToEnd(t *testing.T) {
	srv := fakedropbox.New(t, "appkey123456", "refresh-secret-1")
	// rclone's Dropbox backend always goes to api.dropboxapi.com over
	// HTTPS; send it to the fake for this test.
	ci := fs.GetConfig(context.Background())
	oldProxy, oldCA := ci.HTTPProxy, ci.CaCert
	ci.HTTPProxy, ci.CaCert = srv.Proxy.URL, srv.CACertFiles()
	t.Cleanup(func() { ci.HTTPProxy, ci.CaCert = oldProxy, oldCA })
	cfgMod := func(cfg *Config) { cfg.DropboxAppKey, cfg.dropboxAPIBase = "appkey123456", srv.HTTP.URL }
	e, c := providerEngine(t, cfgMod)

	var open struct {
		Account struct {
			UserID, Email, Name    string
			UsageBytes, LimitBytes int64
		}
	}
	token := srv.Token()
	if code := c.do("POST", "/session", map[string]string{"provider": "dropbox", "token": token}, &open); code != 200 {
		t.Fatalf("session: %d", code)
	}
	if open.Account.UserID != "dropbox:dbid:AAFake" || open.Account.Email != "person@example.invalid" || open.Account.Name != "Test Person" || open.Account.LimitBytes != 2<<30 {
		t.Fatalf("account: %+v", open.Account)
	}
	// The expired token was refreshed while checking, and the new one is
	// what the app is told to keep.
	var tok map[string]any
	c.do("GET", "/session/token", nil, &tok)
	if tok["provider"] != "dropbox" || tok["token"] == token || !strings.Contains(tok["token"].(string), "refresh-secret-1") {
		t.Fatalf("session token: %v", tok)
	}
	if srv.Refreshes != 1 {
		t.Fatalf("refreshes: %d", srv.Refreshes)
	}

	// Opening again with the saved token is harmless; a different provider is not allowed.
	if code := c.do("POST", "/session", map[string]string{"provider": "dropbox", "token": token}, nil); code != 200 {
		t.Fatalf("second session: %d", code)
	}
	if code := c.do("POST", "/session", map[string]string{"token": "{}"}, nil); code == 200 {
		t.Fatal("google session replaced a Dropbox session")
	}
	if code, _, _ := c.raw("POST", "/auth/backblaze/connect", strings.NewReader(mustJSON(map[string]string{
		"keyId": b2KeyID, "applicationKey": b2KeyVal, "bucket": "lockling-test"})), nil); code == 200 {
		t.Fatal("B2 replaced a Dropbox session")
	}

	var keys Keys
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &keys); code != 200 {
		t.Fatalf("create vault: %d", code)
	}
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": keys.MasterKey, "cacheMaxSize": "4G"}, nil); code != 200 {
		t.Fatalf("connect drive: %d", code)
	}
	st, _ := e.stackOrErr()
	_ = st.VFS.MkdirAll("Projects", 0o777)
	save(t, e, "Projects/notes.txt", []byte("secret notes"))
	// Count the encrypted data files (the signed file list changes too).
	dataFiles := func() int {
		n := 0
		for _, f := range srv.Files() {
			if strings.HasPrefix(f, "/Sealdrive/data/") {
				n++
			}
		}
		return n
	}
	waitFor(t, "the file to reach Dropbox", func() bool { return dataFiles() > 0 })
	waitIdle(t, c)
	for _, f := range srv.Files() {
		if !strings.HasPrefix(f, "/Sealdrive/") || strings.Contains(f, "notes") || strings.Contains(f, "Projects") {
			t.Fatalf("unexpected file in Dropbox: %s", f)
		}
	}

	if code, _, body := c.raw("POST", "/share", strings.NewReader(`{"path":"Projects/notes.txt"}`), nil); code != 400 || !strings.Contains(string(body), "Google Drive") {
		t.Fatalf("share: %d %s", code, body)
	}
	var item struct{ NoTrash bool }
	if code := c.do("GET", "/fp/lookup?path=Projects/notes.txt", nil, &item); code != 200 || item.NoTrash {
		t.Fatalf("noTrash: %d %+v", code, item)
	}
	before := dataFiles()
	if code := c.do("POST", "/files/delete", map[string]string{"path": "Projects/notes.txt"}, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	waitFor(t, "the delete to reach Dropbox", func() bool { return dataFiles() == before-1 })
	waitIdle(t, c)
	if code := c.do("POST", "/drive/eject", nil, nil); code != 200 {
		t.Fatalf("eject: %d", code)
	}
	if code := c.do("POST", "/signout", nil, nil); code != 200 {
		t.Fatalf("signout: %d", code)
	}

	// Sign-in needs this build's app key.
	_, none := providerEngine(t, func(*Config) {})
	if code, _, body := none.raw("POST", "/auth/dropbox/start", nil, nil); code == 200 || !strings.Contains(string(body), "docs/dropbox-setup.md") {
		t.Fatalf("no app key: %d %s", code, body)
	}
	if code, _, body := none.raw("POST", "/session", strings.NewReader(mustJSON(map[string]string{"provider": "dropbox", "token": token})), nil); code == 200 || !strings.Contains(string(body), "docs/dropbox-setup.md") {
		t.Fatalf("session without an app key: %d %s", code, body)
	}
	if code, _, _ := none.raw("POST", "/auth/dropbox/wait", nil, nil); code == 200 {
		t.Fatal("wait without a sign-in")
	}
}

func TestProviderCapabilities(t *testing.T) {
	g := storage.Google.Capabilities()
	if !g.RecentlyDeleted || !g.Versions || !g.ShareLinks {
		t.Fatalf("google: %+v", g)
	}
	for _, p := range []storage.Provider{storage.Cloudflare, storage.Backblaze, storage.Dropbox} {
		if c := p.Capabilities(); !c.RecentlyDeleted || c.Versions || c.ShareLinks {
			t.Errorf("%s should have Recently Deleted and nothing else: %+v", p, c)
		}
	}
	for b, want := range map[*storage.Backend]storage.Provider{
		{}:                      storage.Google,
		{B2Bucket: "x"}:         storage.Backblaze,
		{DropboxAppKey: "x"}:    storage.Dropbox,
		{LocalDir: t.TempDir()}: storage.Google,
	} {
		if got := b.Provider(); got != want {
			t.Errorf("%+v is %s, want %s", b, got, want)
		}
	}
}
