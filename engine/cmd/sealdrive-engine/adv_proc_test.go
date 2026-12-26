package main

// Independent adversarial tests for the upload queue: helpers that run the
// real engine as a child process which the tests kill with SIGKILL.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const advPassword = "a good long password"

// advDirs is where one test keeps everything.
type advDirs struct {
	root    string
	support string
	cache   string
	queue   string
	cloud   string
}

func newAdvDirs(root string) advDirs {
	return advDirs{root: root, support: filepath.Join(root, "support"), cache: filepath.Join(root, "cache"),
		queue: filepath.Join(root, "queue"), cloud: filepath.Join(root, "cloud")}
}

// advProc is one engine process.
type advProc struct {
	t       testing.TB
	d       advDirs
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	url     string
	exited  chan struct{}
	started time.Time
	cl      *http.Client
	logf    *os.File
}

var advTransport = &http.Transport{MaxIdleConnsPerHost: 32, MaxConnsPerHost: 0, IdleConnTimeout: 30 * time.Second,
	DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext}

// advStart starts an engine. It doesn't wait for it to be ready.
func advStart(t testing.TB, d advDirs, extra map[string]any) *advProc {
	t.Helper()
	p := &advProc{t: t, d: d, exited: make(chan struct{}), started: time.Now(),
		cl: &http.Client{Transport: advTransport, Timeout: 20 * time.Minute}}
	p.cmd = exec.Command(os.Args[0])
	p.cmd.Env = append(os.Environ(), runEngine+"=1")
	cfg := map[string]any{"apiToken": token, "supportDir": d.support, "cacheDir": d.cache, "queueDir": d.queue, "localDir": d.cloud}
	for k, v := range extra {
		cfg[k] = v
	}
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(d.root, 0o700)
	if p.logf, err = os.OpenFile(filepath.Join(d.root, "engine.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
		t.Fatal(err)
	}
	p.cmd.Stderr = p.logf
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	fmt.Fprintf(p.stdin, "%s\n", raw)
	portc := make(chan int, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadBytes('\n')
		var r struct{ Port int }
		if json.Unmarshal(line, &r) == nil && r.Port != 0 {
			portc <- r.Port
		}
		_, _ = io.Copy(io.Discard, out)
		_ = p.cmd.Wait()
		_ = p.logf.Close()
		close(p.exited)
	}()
	go func() {
		select {
		case n := <-portc:
			p.url = fmt.Sprintf("http://127.0.0.1:%d", n)
			portc <- n
		case <-p.exited:
		}
	}()
	t.Cleanup(func() { p.kill() })
	return p
}

// waitReady waits until the engine prints its port.
func (p *advProc) waitReady(within time.Duration) error {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		select {
		case <-p.exited:
			return errors.New("the engine exited while starting")
		default:
		}
		if p.url != "" {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the engine didn't start in time")
}

// kill sends SIGKILL and waits for the process to be gone.
func (p *advProc) kill() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(syscall.SIGKILL)
	}
	select {
	case <-p.exited:
	case <-time.After(30 * time.Second):
	}
}

func (p *advProc) pid() int { return p.cmd.Process.Pid }

// req sends a request and returns the status and body. err is a transport error.
func (p *advProc) req(method, path string, body io.Reader, size int64) (int, []byte, error) {
	r, err := http.NewRequest(method, p.url+path, body)
	if err != nil {
		return 0, nil, err
	}
	if size >= 0 {
		r.ContentLength = size
	}
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.cl.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func (p *advProc) json(method, path string, in any, out any) (int, error) {
	var rd io.Reader
	size := int64(-1)
	if in != nil {
		raw, _ := json.Marshal(in)
		rd, size = bytes.NewReader(raw), int64(len(raw))
	}
	code, b, err := p.req(method, path, rd, size)
	if err != nil {
		return 0, err
	}
	if out != nil && code == 200 {
		if err := json.Unmarshal(b, out); err != nil {
			return code, err
		}
	}
	return code, nil
}

// signIn opens the session and the drive; with key "" it makes the vault.
func (p *advProc) signIn(key string, unlock bool) (string, error) {
	if code, err := p.json("POST", "/session", map[string]string{"token": "{}"}, nil); err != nil || code != 200 {
		return "", fmt.Errorf("session: %d %v", code, err)
	}
	if key == "" {
		var k struct{ MasterKey string }
		path := "/vault/create"
		if unlock {
			path = "/vault/unlock"
		}
		if code, err := p.json("POST", path, map[string]string{"password": advPassword}, &k); err != nil || code != 200 {
			return "", fmt.Errorf("%s: %d %v", path, code, err)
		}
		key = k.MasterKey
	}
	if code, err := p.json("POST", "/drive/connect", map[string]string{"masterKey": key}, nil); err != nil || code != 200 {
		return "", fmt.Errorf("connect: %d %v", code, err)
	}
	return key, nil
}

func (p *advProc) pause(on bool) error {
	path := "/uploads/resume"
	if on {
		path = "/uploads/pause"
	}
	code, err := p.json("POST", path, nil, nil)
	if err != nil || code != 200 {
		return fmt.Errorf("%s: %d %v", path, code, err)
	}
	return nil
}

// advStatus is the part of /status the tests read.
type advStatus struct {
	Connected        bool
	PendingUploads   int
	UploadBytes      int64
	UploadDone       int64
	WaitingBytes     int64
	KeptDeleted      int
	KeptDeletedBytes int64
	LastError        string
	Paused           bool
	Integrity        struct {
		Checking bool
		Problems []any
	}
}

func (p *advProc) status() (advStatus, error) {
	var s advStatus
	code, err := p.json("GET", "/status", nil, &s)
	if err == nil && code != 200 {
		err = fmt.Errorf("status: %d", code)
	}
	return s, err
}

type advItem struct {
	ID, Parent, Name string
	Dir              bool
	Size             int64
	ContentVersion   string
	MetadataVersion  string
	Waiting          bool
	Held             bool
}

// put saves a file the way Finder does. A non-200 answer is returned as code.
func (p *advProc) put(parent, name string, body io.Reader, size int64) (int, advItem, error) {
	code, b, err := p.req("PUT", "/fp/content?parent="+url.QueryEscape(parent)+"&name="+url.QueryEscape(name), body, size)
	var out struct{ Item advItem }
	if err == nil && code == 200 {
		_ = json.Unmarshal(b, &out)
	} else if err == nil {
		err = fmt.Errorf("%s", strings.TrimSpace(string(b)))
	}
	return code, out.Item, err
}

func (p *advProc) putID(id, base string, body io.Reader, size int64) (int, advItem, error) {
	code, b, err := p.req("PUT", "/fp/content?id="+url.QueryEscape(id)+"&base="+url.QueryEscape(base), body, size)
	var out struct{ Item advItem }
	if err == nil && code == 200 {
		_ = json.Unmarshal(b, &out)
	} else if err == nil {
		err = fmt.Errorf("%s", strings.TrimSpace(string(b)))
	}
	return code, out.Item, err
}

func (p *advProc) mkdir(parent, name string) (int, advItem, error) {
	var it advItem
	code, err := p.json("POST", "/fp/item", map[string]any{"dir": true, "name": name, "parent": parent}, &it)
	return code, it, err
}

func (p *advProc) lookup(path string) (int, advItem, error) {
	var it advItem
	code, err := p.json("GET", "/fp/lookup?path="+url.QueryEscape(path), nil, &it)
	return code, it, err
}

func (p *advProc) children(id string) ([]advItem, error) {
	var all []advItem
	page := ""
	for {
		var pg struct {
			Items []advItem
			Next  string
		}
		code, err := p.json("GET", "/fp/children?id="+url.QueryEscape(id)+"&page="+url.QueryEscape(page), nil, &pg)
		if err != nil {
			return nil, err
		}
		if code != 200 {
			return nil, fmt.Errorf("children %s: %d", id, code)
		}
		all = append(all, pg.Items...)
		if pg.Next == "" {
			return all, nil
		}
		page = pg.Next
	}
}

func (p *advProc) unsent() ([]advItem, error) {
	var pg struct{ Items []advItem }
	code, err := p.json("GET", "/fp/unsent", nil, &pg)
	if err == nil && code != 200 {
		err = fmt.Errorf("unsent: %d", code)
	}
	return pg.Items, err
}

// content reads a file and hashes it.
func (p *advProc) contentHash(id string) (int, string, int64, error) {
	r, err := http.NewRequest("GET", p.url+"/fp/content?id="+url.QueryEscape(id), nil)
	if err != nil {
		return 0, "", 0, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.cl.Do(r)
	if err != nil {
		return 0, "", 0, err
	}
	defer resp.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	return resp.StatusCode, hex.EncodeToString(h.Sum(nil)), n, err
}

func (p *advProc) contentBytes(id string, rng string) (int, []byte, error) {
	r, _ := http.NewRequest("GET", p.url+"/fp/content?id="+url.QueryEscape(id), nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if rng != "" {
		r.Header.Set("Range", rng)
	}
	resp, err := p.cl.Do(r)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// ---- deterministic content ---------------------------------------------

// genReader gives the same bytes for the same (seed, idx, size) every time.
type genReader struct {
	c    *rand.ChaCha8
	left int64
}

func newGen(seed uint64, idx int, size int64) *genReader {
	var key [32]byte
	copy(key[:], fmt.Sprintf("lockling-adv-%016x-%08x", seed, idx))
	return &genReader{c: rand.NewChaCha8(key), left: size}
}

func (g *genReader) Read(b []byte) (int, error) {
	if g.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(b)) > g.left {
		b = b[:g.left]
	}
	n, _ := g.c.Read(b)
	g.left -= int64(n)
	return n, nil
}

func genBytes(seed uint64, idx int, size int64) []byte {
	b, _ := io.ReadAll(newGen(seed, idx, size))
	return b
}

func genHash(seed uint64, idx int, size int64) string {
	h := sha256.New()
	_, _ = io.Copy(h, newGen(seed, idx, size))
	return hex.EncodeToString(h.Sum(nil))
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// ---- disk and process measurements -------------------------------------

func freeBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// psSample is the resident memory (KB) and CPU time (seconds) of a process.
func psSample(pid int) (rssKB int64, cpu float64, err error) {
	out, err := exec.Command("ps", "-o", "rss=,time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return 0, 0, errors.New("no ps output")
	}
	rssKB, _ = strconv.ParseInt(f[0], 10, 64)
	// time is [[dd-]hh:]mm:ss.ss
	t := f[1]
	secs := 0.0
	if d, rest, ok := strings.Cut(t, "-"); ok {
		n, _ := strconv.Atoi(d)
		secs += float64(n) * 86400
		t = rest
	}
	mult := 1.0
	parts := strings.Split(t, ":")
	for i := len(parts) - 1; i >= 0; i-- {
		v, _ := strconv.ParseFloat(parts[i], 64)
		secs += v * mult
		mult *= 60
	}
	return rssKB, secs, nil
}

// entryDirs lists the entry folders of a queue (one vault's).
func queueEntries(queueRoot string) []string {
	var out []string
	vaults, _ := os.ReadDir(queueRoot)
	for _, v := range vaults {
		if !v.IsDir() {
			continue
		}
		ents, _ := os.ReadDir(filepath.Join(queueRoot, v.Name()))
		for _, e := range ents {
			out = append(out, filepath.Join(queueRoot, v.Name(), e.Name()))
		}
	}
	return out
}

// queueEntryDirs is the queue folder of the one vault, or "".
func queueVaultDir(queueRoot string) string {
	vaults, _ := os.ReadDir(queueRoot)
	for _, v := range vaults {
		if v.IsDir() {
			return filepath.Join(queueRoot, v.Name())
		}
	}
	return ""
}

type advEntry struct {
	ID      string
	Path    string
	Name    string
	Size    int64
	SHA256  string
	Cloud   *struct{ Tag string }
	Deleted time.Time
}

// readQueue reads the entries a queue has on disk, as the engine wrote them.
func readQueue(dir string) (live []advEntry, deleted []advEntry, names map[string]string) {
	names = map[string]string{}
	ents, _ := os.ReadDir(dir)
	for _, d := range ents {
		raw, err := os.ReadFile(filepath.Join(dir, d.Name(), "entry.json"))
		if err != nil {
			continue
		}
		var e advEntry
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		names[e.ID] = filepath.Join(dir, d.Name(), "file", e.Name)
		if e.Deleted.IsZero() {
			live = append(live, e)
		} else {
			deleted = append(deleted, e)
		}
	}
	return
}

var advLogMu sync.Mutex

func advLog(t testing.TB, format string, args ...any) {
	advLogMu.Lock()
	defer advLogMu.Unlock()
	t.Logf("%s "+format, append([]any{time.Now().Format("15:04:05")}, args...)...)
}
