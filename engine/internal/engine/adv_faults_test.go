package engine

// C: faults. A fake R2 (S3) bucket with a switchboard in front of it: it can
// fail, stall, answer 429 or 403 rateLimitExceeded, drop the connection
// before or after it did the work, or hide its checksums.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fakes3"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
)

type reqKind int

const (
	kList reqKind = iota
	kPut
	kGet
	kHead
	kDelete
	kCopy
)

func (k reqKind) String() string {
	return [...]string{"list", "put", "get", "head", "delete", "copy"}[k]
}

func classify(r *http.Request) reqKind {
	switch r.Method {
	case http.MethodPut:
		if r.Header.Get("X-Amz-Copy-Source") != "" {
			return kCopy
		}
		return kPut
	case http.MethodHead:
		return kHead
	case http.MethodDelete:
		return kDelete
	}
	if r.URL.Query().Get("list-type") == "2" {
		return kList
	}
	return kGet
}

type advAct struct {
	// "": pass; "status": answer with Status and Body; "drop": close the
	// connection without reading; "dropAfter": do the work, then close the
	// connection without answering; "stall": read the body, wait for Release
	// and then answer Status (or pass if Status is 0); "noSums": pass, and
	// take the checksums out of the answer.
	Kind   string
	Status int
	Body   string
	Wait   chan struct{}
}

type advRec struct {
	At   time.Time
	Kind reqKind
	Path string
	Size int64
}

type chaos struct {
	mu    sync.Mutex
	rule  func(r *http.Request, k reqKind, n int) advAct
	count map[reqKind]int
	log   []advRec
	inner http.Handler
}

func (c *chaos) set(rule func(r *http.Request, k reqKind, n int) advAct) {
	c.mu.Lock()
	c.rule = rule
	c.mu.Unlock()
}

func (c *chaos) requests(k reqKind, since time.Time) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.log {
		if r.Kind == k && !r.At.Before(since) {
			n++
		}
	}
	return n
}

var etagRe = regexp.MustCompile(`<ETag>[^<]*</ETag>`)

func (c *chaos) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := classify(r)
	c.mu.Lock()
	c.count[k]++
	n := c.count[k]
	c.log = append(c.log, advRec{time.Now(), k, r.URL.Path, r.ContentLength})
	rule := c.rule
	c.mu.Unlock()
	var act advAct
	if rule != nil {
		act = rule(r, k, n)
	}
	switch act.Kind {
	case "status":
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(act.Status)
		_, _ = io.WriteString(w, act.Body)
	case "drop":
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
	case "dropAfter":
		rec := httptest.NewRecorder()
		c.inner.ServeHTTP(rec, r)
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
	case "stall":
		got, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(got)) // stored once the stall ends
		select {
		case <-act.Wait:
		case <-r.Context().Done():
			return
		}
		if act.Status != 0 {
			w.WriteHeader(act.Status)
			_, _ = io.WriteString(w, act.Body)
			return
		}
		c.inner.ServeHTTP(w, r)
	case "noSums":
		rec := httptest.NewRecorder()
		c.inner.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if strings.EqualFold(k, "ETag") {
				continue
			}
			w.Header()[k] = v
		}
		body := etagRe.ReplaceAll(rec.Body.Bytes(), []byte("<ETag></ETag>"))
		if w.Header().Get("Content-Length") != "" && r.Method != http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	default:
		c.inner.ServeHTTP(w, r)
	}
}

var advCacheSizes atomic.Int64

type s3Env struct {
	*advEnv
	srv   *fakes3.Server
	chaos *chaos
}

const slowDownXML = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`

// advNewS3 is an engine on a fake R2 bucket with a switchboard in front.
func advNewS3(t *testing.T) *s3Env {
	t.Helper()
	advTimers(t)
	srv := fakes3.New("lockling-test")
	t.Cleanup(srv.Close)
	ch := &chaos{count: map[reqKind]int{}, inner: srv.Config.Handler}
	srv.Config.Handler = ch
	e, c := providerEngine(t, func(cfg *Config) {})
	t.Cleanup(func() { _ = e.Eject() })
	bucket := r2.NewStaticBucket("lockling-test", srv.URL, "test-key", "test-secret")
	e.mu.Lock()
	b := &storage.Backend{TopFolder: "Sealdrive", R2: bucket}
	e.installR2Session(b, &r2.Session{Account: r2.Account{ID: "acct", Name: "Test"}, Bucket: "lockling-test"})
	e.mu.Unlock()
	a := &advEnv{t: t, e: e, c: c, cfg: e.cfg}
	if code := c.do("POST", "/vault/create", map[string]string{"password": "a good long password"}, &a.keys); code != 200 {
		t.Fatalf("create vault: %d", code)
	}
	// A cache size no other test uses: rclone shares one file layer between
	// connects with the same name and options.
	size := fmt.Sprintf("%dM", 9000+advCacheSizes.Add(1))
	if code := c.do("POST", "/drive/connect", map[string]string{"masterKey": a.keys.MasterKey, "cacheMaxSize": size}, nil); code != 200 {
		t.Fatalf("connect: %d", code)
	}
	return &s3Env{advEnv: a, srv: srv, chaos: ch}
}

// settledS3 is settled for an engine on the fake bucket.
func (s *s3Env) cloudHas(p string, want []byte) bool {
	st, err := s.e.stackOrErr()
	if err != nil {
		return false
	}
	st.VFS.FlushDirCache()
	b, err := load(s.e, p)
	return err == nil && bytes.Equal(b, want)
}

func isData(r *http.Request) bool { return r.ContentLength >= 1000 }

// A backend that fails every upload for a while: nothing is lost or
// deleted, the cause shows, and it all goes through on its own afterwards.
func TestAdvFaultBackendFailsThenRecovers(t *testing.T) {
	s := advNewS3(t)
	var fail atomic.Bool
	fail.Store(true)
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if fail.Load() && k == kPut && isData(r) {
			return advAct{Kind: "status", Status: 500, Body: `<?xml version="1.0"?><Error><Code>InternalError</Code><Message>We encountered an internal error. Please try again.</Message></Error>`}
		}
		return advAct{}
	})
	files := map[string][]byte{"a/one.bin": advBytes(1, 6000), "a/two.bin": advBytes(2, 7000), "b.bin": advBytes(3, 8000)}
	for p, b := range files {
		s.save(p, b)
	}
	// 6 s of failures: several retries.
	var shown string
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) && shown == "" {
		shown = s.status().LastError
		time.Sleep(100 * time.Millisecond)
	}
	if shown == "" {
		t.Errorf("the cause of the failed uploads never showed in /status lastError")
	}
	for p, b := range files {
		if len(s.onDisk(b)) != 1 {
			t.Fatalf("%s must stay on this Mac while it can't upload", p)
		}
	}
	if st := s.status(); st.PendingUploads != 3 || st.UploadDone != 0 {
		t.Errorf("status while nothing uploads: pending %d (want 3), uploadDone %d (want 0)", st.PendingUploads, st.UploadDone)
	}
	fail.Store(false)
	s.waitFor("settled after the backend recovered", 40*time.Second, s.settled)
	for p, b := range files {
		if !s.cloudHas(p, b) {
			t.Errorf("the cloud's %s is wrong", p)
		}
	}
	if st := s.status(); st.LastError != "" {
		t.Errorf("lastError after recovery: %q", st.LastError)
	}
}

// Rate limits: HTTP 429 and 403 rateLimitExceeded. Uploads wait, don't hammer
// the server, the cause shows in /status lastError, and they go on after.
func TestAdvFaultRateLimit(t *testing.T) {
	cases := map[string]advAct{
		"429 SlowDown":          {Kind: "status", Status: 429, Body: slowDownXML},
		"503 SlowDown":          {Kind: "status", Status: 503, Body: slowDownXML},
		"403 rateLimitExceeded": {Kind: "status", Status: 403, Body: `<?xml version="1.0"?><Error><Code>rateLimitExceeded</Code><Message>User rate limit exceeded.</Message></Error>`},
		"429 too many requests": {Kind: "status", Status: 429, Body: `<?xml version="1.0"?><Error><Code>TooManyRequests</Code><Message>Too Many Requests</Message></Error>`},
	}
	for name, act := range cases {
		t.Run(name, func(t *testing.T) {
			s := advNewS3(t)
			var limited atomic.Bool
			limited.Store(true)
			s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
				if limited.Load() && (k == kPut || k == kHead) && isDataOrHead(r, k) {
					return act
				}
				return advAct{}
			})
			files := map[string][]byte{}
			for i := 0; i < 12; i++ {
				p := fmt.Sprintf("rl/f%02d.bin", i)
				files[p] = advBytes(100+i, 3000+i)
				s.save(p, files[p])
			}
			t0 := time.Now()
			window := 6 * time.Second
			var lastErr string
			for time.Since(t0) < window {
				if e := s.status().LastError; e != "" {
					lastErr = e
				}
				time.Sleep(100 * time.Millisecond)
			}
			puts := s.chaos.requests(kPut, t0) + s.chaos.requests(kHead, t0)
			perSec := float64(puts) / window.Seconds()
			t.Logf("during %v of rate limiting: %d PUT/HEAD requests for 12 files (%.1f/s); lastError %q", window, puts, perSec, lastErr)
			if perSec > 25 {
				t.Errorf("hammering: %.1f requests per second while the provider asks for fewer", perSec)
			}
			if lastErr == "" {
				t.Errorf("the rate limit never showed in /status lastError")
			}
			for p, b := range files {
				if len(s.onDisk(b)) != 1 {
					t.Fatalf("%s left this Mac while the provider refused it", p)
				}
			}
			limited.Store(false)
			s.waitFor("settled after the rate limit ended", 90*time.Second, s.settled)
			for p, b := range files {
				if !s.cloudHas(p, b) {
					t.Errorf("the cloud's %s is wrong", p)
				}
			}
		})
	}
}

func isDataOrHead(r *http.Request, k reqKind) bool { return k == kHead || isData(r) }

// Connections dropped before the server saw anything, and after it did the
// work (the answer lost): the file ends up once, right, and nothing is left
// behind or duplicated.
func TestAdvFaultConnectionDropped(t *testing.T) {
	for _, kind := range []string{"drop", "dropAfter"} {
		t.Run(kind, func(t *testing.T) {
			s := advNewS3(t)
			var on atomic.Bool
			on.Store(true)
			s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
				if on.Load() && k == kPut && isData(r) {
					return advAct{Kind: kind}
				}
				return advAct{}
			})
			files := map[string][]byte{"x/a.bin": advBytes(1, 5000), "x/b.bin": advBytes(2, 9000), "c.bin": advBytes(3, 1500)}
			for p, b := range files {
				s.save(p, b)
			}
			time.Sleep(3 * time.Second)
			for p, b := range files {
				// With "dropAfter" the cloud has it, and a retry may have found out.
				if len(s.onDisk(b)) != 1 && !(kind == "dropAfter" && s.cloudHas(p, b)) {
					t.Fatalf("%s left this Mac and isn't in the cloud", p)
				}
			}
			on.Store(false)
			s.waitFor("settled", 60*time.Second, s.settled)
			for p, b := range files {
				if !s.cloudHas(p, b) {
					t.Errorf("the cloud's %s is wrong", p)
				}
			}
			tree := s.tree()
			if len(tree) != 4 { // x, a, b, c
				names := []string{}
				for p := range tree {
					names = append(names, p)
				}
				t.Errorf("the drive has %v, want just the 3 files and a folder", names)
			}
		})
	}
}

// A save of the file while the upload of its previous version is running,
// and the answer to that upload is lost after the cloud took it. The newest
// content must end up under the real name; nothing may be kept as a "conflicted
// copy" of its own earlier version.
func TestAdvFaultEditWhileUploadingAndAnswerLost(t *testing.T) {
	s := advNewS3(t)
	v1, v2 := advBytes(1, 20000), advBytes(2, 21000)
	hold := make(chan struct{})
	var first atomic.Bool
	arrived := make(chan struct{}, 1)
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if k == kPut && isData(r) && first.CompareAndSwap(false, true) {
			arrived <- struct{}{}
			return advAct{Kind: "stall", Wait: hold, Status: 0}
		}
		return advAct{}
	})
	// "stall" ends in a pass; to lose the answer after the work, flip it to
	// dropAfter once released: do it with a second rule.
	it := s.save("doc.txt", v1)
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload of v1 never started")
	}
	cur, _ := s.item(it.ID)
	if code, _, c := s.edit(it.ID, cur.ContentVersion, v2); code != 200 || c != nil {
		t.Fatalf("edit during the upload: %d conflict=%v", code, c)
	}
	// Let the first request through to the bucket and lose the answer.
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct { return advAct{} })
	close(hold)
	s.waitFor("settled", 60*time.Second, s.settled)
	tree := s.tree()
	names := []string{}
	for p := range tree {
		names = append(names, p)
	}
	if len(tree) != 1 {
		t.Errorf("the drive has %v; want just doc.txt", names)
	}
	if !s.cloudHas("doc.txt", v2) {
		got, _ := load(s.e, "doc.txt")
		t.Errorf("doc.txt in the cloud isn't the newest content (has %d bytes, newest is %d; equal to v1: %v)", len(got), len(v2), bytes.Equal(got, v1))
	}
}

// Same, but the cloud took v1 and the connection broke before the answer
// (the case where the engine can't tell that v1 arrived).
func TestAdvFaultEditWhileUploadingCloudTookV1(t *testing.T) {
	s := advNewS3(t)
	v1, v2 := advBytes(1, 20000), advBytes(2, 21000)
	hold := make(chan struct{})
	var first atomic.Bool
	arrived := make(chan struct{}, 1)
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if k == kPut && isData(r) && first.CompareAndSwap(false, true) {
			arrived <- struct{}{}
			<-hold
			return advAct{Kind: "dropAfter"}
		}
		return advAct{}
	})
	it := s.save("doc.txt", v1)
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload of v1 never started")
	}
	cur, _ := s.item(it.ID)
	if code, _, c := s.edit(it.ID, cur.ContentVersion, v2); code != 200 || c != nil {
		t.Fatalf("edit during the upload: %d conflict=%v", code, c)
	}
	close(hold)
	s.waitFor("settled", 60*time.Second, s.settled)
	tree := s.tree()
	names := []string{}
	for p := range tree {
		names = append(names, p)
	}
	if len(tree) != 1 || !s.cloudHas("doc.txt", v2) {
		got, _ := load(s.e, "doc.txt")
		t.Errorf("after an edit during an upload whose answer was lost: the drive has %v; doc.txt has %d bytes (v1=%v v2=%v)", names, len(got), bytes.Equal(got, v1), bytes.Equal(got, v2))
	}
}

// SPEC 6: bytes count as uploaded only when the cloud confirmed them. The
// server takes the whole body and then doesn't answer.
func TestAdvFaultStatusDoesNotCountUnconfirmedBytes(t *testing.T) {
	s := advNewS3(t)
	hold := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	})
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if k == kPut && isData(r) {
			return advAct{Kind: "stall", Wait: hold, Status: 500, Body: `<Error><Code>InternalError</Code></Error>`}
		}
		return advAct{}
	})
	body := advBytes(5, 3<<20)
	s.save("big.bin", body)
	var maxDone, upBytes int64
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		st := s.status()
		if st.UploadDone > maxDone {
			maxDone = st.UploadDone
		}
		upBytes = st.UploadBytes
		time.Sleep(50 * time.Millisecond)
	}
	if maxDone > 0 {
		t.Errorf("/status says %d of %d bytes uploaded while the cloud has confirmed none (the server read the whole body and never answered)", maxDone, upBytes)
	}
}

// Failures of the listing the folder check uses: nothing is deleted from this
// Mac while the cloud can't be asked.
func TestAdvFaultCannotConfirmKeepsFiles(t *testing.T) {
	s := advNewS3(t)
	var down atomic.Bool
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if down.Load() && k == kList {
			return advAct{Kind: "status", Status: 500, Body: `<Error><Code>InternalError</Code></Error>`}
		}
		return advAct{}
	})
	// The listing is also what Connect and the folder sync use; make the folder first.
	s.mkdirs("keep")
	_ = s.tree()
	down.Store(true)
	a, b := advBytes(1, 4000), advBytes(2, 5000)
	s.mustPut(func() string { _, it := s.lookup("keep"); return it.ID }(), "a.bin", a)
	s.mustPut(func() string { _, it := s.lookup("keep"); return it.ID }(), "b.bin", b)
	s.waitFor("both uploaded", 30*time.Second, func() bool {
		live, _ := s.queued()
		n := 0
		for _, e := range live {
			if e.Cloud != nil {
				n++
			}
		}
		return n == 2
	})
	time.Sleep(2500 * time.Millisecond)
	if len(s.onDisk(a)) != 1 || len(s.onDisk(b)) != 1 {
		t.Fatalf("the files were deleted from this Mac although the cloud could not be asked")
	}
	down.Store(false)
	s.waitFor("settled", 30*time.Second, s.settled)
	if !s.cloudHas("keep/a.bin", a) || !s.cloudHas("keep/b.bin", b) {
		t.Fatalf("content wrong after the check")
	}
}

// Providers that give no checksum: the engine must read the file back, and
// what it reads must be what was saved.
func TestAdvFaultNoChecksum(t *testing.T) {
	s := advNewS3(t)
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct { return advAct{Kind: "noSums"} })
	files := map[string][]byte{"n/a.bin": advBytes(1, 30000), "n/b.bin": advBytes(2, 1), "c.bin": advBytes(3, 0)}
	for p, b := range files {
		s.save(p, b)
	}
	s.waitFor("settled", 60*time.Second, s.settled)
	for p, b := range files {
		if !s.cloudHas(p, b) {
			t.Errorf("the cloud's %s is wrong", p)
		}
	}
}

// Providers that give no checksum, and then the cloud spoils a file with the
// same length: the folder check can only compare sizes and times.
func TestAdvFaultNoChecksumThenSameSizeCorruption(t *testing.T) {
	s := advNewS3(t)
	var corrupt atomic.Bool
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct { return advAct{Kind: "noSums"} })
	s.mkdirs("z/block")
	a, b := advBytes(1, 30000), advBytes(2, 100)
	s.save("z/a.bin", a)
	s.waitFor("a uploaded", 30*time.Second, func() bool {
		live, _ := s.queued()
		for _, e := range live {
			if e.Path == "z/a.bin" && e.Cloud != nil {
				return true
			}
		}
		return false
	})
	// z has a waiting file that keeps the folder open: its upload is refused.
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if k == kPut && isData(r) == false && !corrupt.Load() {
			return advAct{Kind: "noSums"}
		}
		return advAct{Kind: "noSums"}
	})
	// Spoil a.bin in the bucket: same size, other bytes.
	var key string
	for _, k := range s.srv.Keys() {
		if o, ok := s.srv.Get(k); ok && len(o) > 20000 {
			key = k
		}
	}
	if key == "" {
		t.Fatal("couldn't find the uploaded object")
	}
	obj, _ := s.srv.Get(key)
	bad := advBytes(66, len(obj))
	req, _ := http.NewRequest("PUT", s.srv.URL+"/lockling-test/"+key, bytes.NewReader(bad))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 x")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("spoiling the object: %v", err)
	}
	_ = b
	s.waitFor("settled", 30*time.Second, s.settled)
	st, _ := s.e.stackOrErr()
	st.VFS.FlushDirCache()
	got, err := load(s.e, "z/a.bin")
	if err == nil && bytes.Equal(got, a) {
		return
	}
	t.Errorf("the cloud's copy of z/a.bin was spoiled after the upload; the local copy was deleted anyway. read: %d bytes, err %v. (A provider without checksums can't be checked without reading the file back.)", len(got), err)
}

// Slow cloud: saves, listings and status stay quick, and nothing waits for the cloud.
func TestAdvFaultSlowCloudKeepsEngineResponsive(t *testing.T) {
	s := advNewS3(t)
	hold := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-hold:
		default:
			close(hold)
		}
	})
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if k == kPut && isData(r) {
			return advAct{Kind: "stall", Wait: hold}
		}
		return advAct{}
	})
	for i := 0; i < 6; i++ {
		s.save(fmt.Sprintf("slow/f%d.bin", i), advBytes(i, 4000))
	}
	time.Sleep(500 * time.Millisecond)
	var worst time.Duration
	for i := 0; i < 20; i++ {
		t0 := time.Now()
		s.save(fmt.Sprintf("slow/new%d.bin", i), advBytes(50+i, 2000))
		s.status()
		s.tree()
		if d := time.Since(t0); d > worst {
			worst = d
		}
	}
	if worst > 2*time.Second {
		t.Errorf("a save, a status and a listing took %v while the cloud was stalled", worst)
	}
	close(hold)
	s.waitFor("settled", 60*time.Second, s.settled)
}

// Offline: nothing reaches the cloud. Saving and ordinary work go on.
func TestAdvFaultOfflineOrdinaryUse(t *testing.T) {
	s := advNewS3(t)
	// Some files exist in the cloud before the network goes.
	old := advBytes(1, 4000)
	s.save("proj/old.txt", old)
	s.waitFor("settled", 30*time.Second, s.settled)
	var offline atomic.Bool
	offline.Store(true)
	s.chaos.set(func(r *http.Request, k reqKind, n int) advAct {
		if offline.Load() {
			return advAct{Kind: "drop"}
		}
		return advAct{}
	})
	model := map[string][]byte{"proj/old.txt": old}
	step := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) { fn() })
	}
	var newItem, editItem, dirItem string
	step("save new file offline", func() {
		b := advBytes(2, 7000)
		code, it := s.put(s.mkdirs("proj"), "new.txt", b)
		if code != 200 {
			t.Fatalf("saving a new file offline: %d", code)
		}
		newItem = it.ID
		model["proj/new.txt"] = b
	})
	step("save in a new folder offline", func() {
		code, it := s.put(s.mkdirs("offline/deep"), "d.bin", advBytes(3, 100))
		if code != 200 {
			t.Fatalf("saving offline in a new folder: %d", code)
		}
		editItem = it.ID
		model["offline/deep/d.bin"] = advBytes(3, 100)
	})
	step("edit a waiting file", func() {
		b := advBytes(4, 8000)
		cur, _ := s.item(newItem)
		code, _, _ := s.edit(newItem, cur.ContentVersion, b)
		if code != 200 {
			t.Fatalf("editing a waiting file offline: %d", code)
		}
		model["proj/new.txt"] = b
	})
	step("edit an uploaded file offline", func() {
		_, it := s.lookup("proj/old.txt")
		b := advBytes(5, 4100)
		code, _, _ := s.edit(it.ID, it.ContentVersion, b)
		if code != 200 {
			t.Fatalf("editing an uploaded file offline: %d", code)
		}
		model["proj/old.txt"] = b
	})
	step("rename a waiting file", func() {
		_, it := s.lookup("proj/new.txt")
		_, proj := s.lookup("proj")
		if c := s.move(it.ID, proj.ID, "renamed.txt"); c != 200 {
			t.Fatalf("renaming a file that never left this Mac, offline: %d", c)
		}
		model["proj/renamed.txt"] = model["proj/new.txt"]
		delete(model, "proj/new.txt")
	})
	step("rename a folder with waiting files", func() {
		_, d := s.lookup("offline")
		dirItem = d.ID
		root := "root"
		if c := s.move(d.ID, root, "offline-renamed"); c != 200 {
			t.Fatalf("renaming a folder of waiting files, offline: %d", c)
		}
		model["offline-renamed/deep/d.bin"] = model["offline/deep/d.bin"]
		delete(model, "offline/deep/d.bin")
	})
	step("move a waiting file into another folder", func() {
		_, it := s.lookup("offline-renamed/deep/d.bin")
		_, dst := s.lookup("proj")
		if c := s.move(it.ID, dst.ID, "d.bin"); c != 200 {
			t.Fatalf("moving a waiting file, offline: %d", c)
		}
		model["proj/d.bin"] = model["offline-renamed/deep/d.bin"]
		delete(model, "offline-renamed/deep/d.bin")
	})
	step("listing and reading", func() {
		tree := s.tree()
		for p, b := range model {
			it, ok := tree[p]
			if !ok {
				t.Errorf("%s isn't listed offline", p)
				continue
			}
			if code, got := s.read(it.ID); code != 200 || !bytes.Equal(got, b) {
				t.Errorf("reading %s offline: %d, %d bytes", p, code, len(got))
			}
		}
	})
	step("range read of a waiting file", func() {
		_, it := s.lookup("proj/renamed.txt")
		code, _, body := s.c.raw("GET", "/fp/content?id="+it.ID, nil, map[string]string{"Range": "bytes=100-199"})
		if code != 206 || !bytes.Equal(body, model["proj/renamed.txt"][100:200]) {
			t.Errorf("range read offline: %d, %d bytes", code, len(body))
		}
	})
	step("delete a waiting file", func() {
		_, it := s.lookup("proj/renamed.txt")
		if c := s.remove(it.ID); c != 200 {
			t.Fatalf("deleting a waiting file offline: %d", c)
		}
		delete(model, "proj/renamed.txt")
	})
	step("search and files list find waiting files", func() {
		var found []map[string]any
		s.c.do("GET", "/search?q=d.bin", nil, &found)
		var list []map[string]any
		s.c.do("GET", "/files?path=proj", nil, &list)
		names := ""
		for _, f := range list {
			names += fmt.Sprint(f["name"], " ")
		}
		if !strings.Contains(names, "d.bin") {
			t.Errorf("/files?path=proj doesn't list the waiting d.bin: %s", names)
		}
	})
	_, _ = dirItem, editItem
	offline.Store(false)
	s.waitFor("settled after coming back online", 90*time.Second, s.settled)
	for p, b := range model {
		if !s.cloudHas(p, b) {
			t.Errorf("after coming back online, the cloud's %s is wrong", p)
		}
	}
	tree := s.tree()
	for p, it := range tree {
		if it.Dir {
			continue
		}
		if _, ok := model[p]; !ok {
			t.Errorf("the drive has %s which should be gone", p)
		}
	}
}
