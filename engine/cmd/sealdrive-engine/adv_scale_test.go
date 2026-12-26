package main

// A: the scale run. LOCKLING_SCALE=1 go test -run TestAdvScale -timeout 6h ./cmd/sealdrive-engine
//
// 20,000 files, about 2 GB, are saved through the real engine process (one
// folder with 5,000+ files, odd names, deep folders, big files, boundary
// sizes) while the process is killed with SIGKILL at random moments, in
// the middle of saving, of uploading and of starting. Then every file is
// read back and compared by SHA-256, through the same engine and through a
// second engine that has an empty cache and no item store. The content is
// made from a seed, so the source files are never stored.

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type sFile struct {
	idx  int
	dir  string
	name string
	size int64
}

func (f sFile) path() string {
	if f.dir == "" {
		return f.name
	}
	return f.dir + "/" + f.name
}

var nameTemplates = []string{
	"f%05d.txt",
	"résumé-%d-ünïcödé.pdf",
	"re\u0301sume\u0301-%d-nfd.pdf",
	"📦🎉-%d 🚀.bin",
	"日本語のファイル-%d.txt",
	"very-long-name-segment-very-long-name-segment-very-long-name-segment-very-long-name-segment-very-long-name-%d.dat",
	"a  b   c %d .txt",
	"#?%%&=+;'\"!@$^()[]{}~`-%d",
	".hidden-%d",
	"README-%d",
	"trailing space %d ",
	"ملف-%d.txt",
	"Å-%d-ǅ-ß.txt",
	"name with: colon %d",
	"ALLCAPS-%d.TXT",
	"back\\slash-%d.txt",
}

var dirNames = []string{"docs", "Photos 2024", "日本", "📁 stuff", "müll", "a b c", "dir.with.dots", "deep", "ünï", "x"}

type scalePlanT struct {
	files []sFile
	dirs  []string // every folder, parents before children
	empty []string
}

func scalePlan(seed uint64, n int) scalePlanT {
	r := rand.New(rand.NewPCG(seed, 99))
	var p scalePlanT
	// folders: 60 at the top, 400 in all, no deeper than 12
	dirs := []string{}
	depth := map[string]int{}
	for i := 0; i < 60; i++ {
		d := fmt.Sprintf("%s-%02d", dirNames[i%len(dirNames)], i)
		dirs = append(dirs, d)
		depth[d] = 1
	}
	for len(dirs) < 400 {
		par := dirs[r.IntN(len(dirs))]
		if depth[par] >= 12 {
			continue
		}
		d := par + "/" + fmt.Sprintf("%s-%d", dirNames[r.IntN(len(dirNames))], len(dirs))
		dirs = append(dirs, d)
		depth[d] = depth[par] + 1
	}
	bulk := "bulk-5200"
	p.dirs = append([]string{bulk}, dirs...)
	for i := 0; i < 20; i++ {
		e := fmt.Sprintf("%s/empty-%02d", dirs[r.IntN(len(dirs))], i)
		p.dirs = append(p.dirs, e)
		p.empty = append(p.empty, e)
	}
	pick := func() string {
		if r.IntN(100) < 3 {
			return ""
		}
		return dirs[r.IntN(len(dirs))]
	}
	idx := 0
	add := func(dir string, size int64) {
		name := fmt.Sprintf(nameTemplates[idx%len(nameTemplates)], idx)
		p.files = append(p.files, sFile{idx: idx, dir: dir, name: name, size: size})
		idx++
	}
	// big files, 50-300 MB (scaled down when n is small)
	bigs := []int64{300, 250, 200, 150, 100, 100, 75, 50}
	if n < 5000 {
		bigs = bigs[:2]
	}
	for _, mb := range bigs {
		add(pick(), mb<<20)
	}
	bulkN := 5200
	if n < 5000 {
		bulkN = n / 4
	}
	for i := 0; i < bulkN; i++ {
		add(bulk, int64(r.IntN(4097)))
	}
	boundary := []int64{0, 1, 2, 4095, 4096, 4097, 65535, 65536, 65537, 65535 + 65536, 1 << 20, 1<<20 + 1}
	for i := 0; i < 300*n/20000; i++ {
		add(pick(), boundary[i%len(boundary)])
	}
	for i := 0; i < 200*n/20000; i++ {
		add(pick(), 0)
	}
	for i := 0; i < 2500*n/20000; i++ {
		add(pick(), 50<<10+int64(r.IntN(500<<10)))
	}
	for len(p.files) < n {
		add(pick(), 1+int64(r.IntN(20<<10)))
	}
	r.Shuffle(len(p.files), func(i, j int) { p.files[i], p.files[j] = p.files[j], p.files[i] })
	return p
}

// scaleEnv: what the run is told.
func envInt(t *testing.T, key string, def int) int {
	if v := os.Getenv(key); v != "" {
		var n int
		if _, err := fmt.Sscan(v, &n); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		return n
	}
	return def
}

// fleet owns the engine process that gets killed and restarted.
type fleet struct {
	t        *testing.T
	d        advDirs
	key      string
	mu       sync.Mutex
	cond     *sync.Cond
	p        *advProc
	ready    bool
	gen      int
	paused   bool // keep uploads paused after every start
	kills    int
	starts   []time.Duration
	abort    atomic.Bool
	abortWhy atomic.Value
}

func newFleet(t *testing.T, d advDirs) *fleet {
	f := &fleet{t: t, d: d}
	f.cond = sync.NewCond(&f.mu)
	return f
}

func (f *fleet) fatalf(format string, a ...any) {
	f.abort.Store(true)
	f.abortWhy.Store(fmt.Sprintf(format, a...))
	f.mu.Lock()
	f.cond.Broadcast()
	f.mu.Unlock()
}

// begin starts the first engine and makes the vault.
func (f *fleet) begin() error {
	p := advStart(f.t, f.d, nil)
	if err := p.waitReady(5 * time.Minute); err != nil {
		return err
	}
	key, err := p.signIn("", false)
	if err != nil {
		return err
	}
	f.key = key
	f.mu.Lock()
	f.p, f.ready = p, true
	f.cond.Broadcast()
	f.mu.Unlock()
	return nil
}

// cur waits for an engine that is ready.
func (f *fleet) cur() (*advProc, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for !f.ready && !f.abort.Load() {
		f.cond.Wait()
	}
	return f.p, f.gen
}

func (f *fleet) generation() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gen
}

// restart kills the engine (if killAfter >= 0, after that long, counted from
// when it became ready; midStart kills it that long after it was started)
// and starts the next one.
func (f *fleet) kill(why string) {
	f.mu.Lock()
	p := f.p
	f.ready = false
	f.gen++
	f.mu.Unlock()
	if p != nil {
		p.kill()
	}
	f.kills++
	advLog(f.t, "kill -9 #%d (%s)", f.kills, why)
}

// startNext starts an engine; midStart > 0 kills it that long after the start
// (a crash during startup) and starts another one.
func (f *fleet) startNext(midStart time.Duration) error {
	for {
		t0 := time.Now()
		p := advStart(f.t, f.d, nil)
		if midStart > 0 {
			time.Sleep(midStart)
			p.kill()
			f.kills++
			advLog(f.t, "kill -9 #%d (%v into the start)", f.kills, midStart.Round(time.Millisecond))
			midStart = 0
			continue
		}
		if err := p.waitReady(10 * time.Minute); err != nil {
			return err
		}
		if _, err := p.signIn(f.key, false); err != nil {
			return err
		}
		if f.paused {
			if err := p.pause(true); err != nil {
				return err
			}
		}
		d := time.Since(t0)
		f.mu.Lock()
		f.p, f.ready = p, true
		f.starts = append(f.starts, d)
		f.cond.Broadcast()
		f.mu.Unlock()
		return nil
	}
}

func isTransport(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, m := range []string{"EOF", "connection reset", "connection refused", "broken pipe", "use of closed", "Client.Timeout", "i/o timeout", "forcibly closed"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// run repeats fn, against the next engine, while the failure is a dead engine.
func (f *fleet) run(fn func(p *advProc) error) error {
	for {
		if f.abort.Load() {
			return errors.New("aborted")
		}
		p, gen := f.cur()
		if f.abort.Load() {
			return errors.New("aborted")
		}
		err := fn(p)
		if err == nil {
			return nil
		}
		if f.generation() != gen || isTransport(err) {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		return err
	}
}

// ---- the run -------------------------------------------------------------

type latencies []time.Duration

func (l latencies) String() string {
	if len(l) == 0 {
		return "none"
	}
	s := append(latencies(nil), l...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return fmt.Sprintf("n=%d p50=%v p95=%v max=%v", len(s), s[len(s)/2].Round(time.Microsecond), s[len(s)*95/100].Round(time.Microsecond), s[len(s)-1].Round(time.Microsecond))
}

func TestAdvScale(t *testing.T) {
	if os.Getenv("LOCKLING_SCALE") == "" {
		t.Skip("set LOCKLING_SCALE=1 to run the 20,000 file run (it takes a long time and about 4 GB of disk)")
	}
	n := envInt(t, "LOCKLING_SCALE_FILES", 20000)
	seed := uint64(envInt(t, "LOCKLING_SCALE_SEED", 20260101))
	floor := int64(envInt(t, "LOCKLING_SCALE_FLOOR_MB", 5500)) << 20
	base := os.Getenv("LOCKLING_SCALE_DIR")
	if base == "" {
		base = t.TempDir()
	}
	root := filepath.Join(base, "scale")
	_ = os.RemoveAll(root)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("LOCKLING_SCALE_KEEP") == "" {
		t.Cleanup(func() { _ = os.RemoveAll(root) })
	}
	d := newAdvDirs(filepath.Join(root, "main"))
	plan := scalePlan(seed, n)
	var total int64
	for _, f := range plan.files {
		total += f.size
	}
	advLog(t, "seed %d: %d files, %.2f GB, %d folders, free disk %.1f GB", seed, len(plan.files), float64(total)/1e9, len(plan.dirs), float64(freeBytes(root))/1e9)
	if freeBytes(root) < floor+total*2+(1<<30) {
		t.Fatalf("not enough free disk: %.1f GB free, the run needs about %.1f GB above the %.1f GB floor",
			float64(freeBytes(root))/1e9, float64(total*2)/1e9, float64(floor)/1e9)
	}

	f := newFleet(t, d)
	f.paused = true
	t0 := time.Now()
	if err := f.begin(); err != nil {
		t.Fatal(err)
	}
	if err := f.run(func(p *advProc) error { return p.pause(true) }); err != nil {
		t.Fatal(err)
	}

	// Disk guard and process sampler.
	var (
		minFree atomic.Int64
		maxRSS  atomic.Int64
		stopMon = make(chan struct{})
		monDone sync.WaitGroup
	)
	minFree.Store(1 << 60)
	monDone.Add(1)
	go func() {
		defer monDone.Done()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stopMon:
				return
			case <-tick.C:
			}
			fr := freeBytes(root)
			if fr < minFree.Load() {
				minFree.Store(fr)
			}
			if fr < floor {
				f.fatalf("free disk fell to %.2f GB, below the %.2f GB floor: stopped", float64(fr)/1e9, float64(floor)/1e9)
				f.mu.Lock()
				p := f.p
				f.mu.Unlock()
				if p != nil {
					p.kill()
				}
				return
			}
			f.mu.Lock()
			p, ready := f.p, f.ready
			f.mu.Unlock()
			if p != nil && ready {
				if rss, cpu, err := psSample(p.pid()); err == nil {
					_ = cpu
					if rss > maxRSS.Load() {
						maxRSS.Store(rss)
					}
				}
			}
		}
	}()
	defer func() { close(stopMon); monDone.Wait() }()

	// Folders.
	ids := map[string]string{"": "root"}
	var idMu sync.Mutex
	for _, dir := range plan.dirs {
		dir := dir
		err := f.run(func(p *advProc) error {
			if code, it, err := p.lookup(dir); err == nil && code == 200 && it.Dir {
				idMu.Lock()
				ids[dir] = it.ID
				idMu.Unlock()
				return nil
			}
			idMu.Lock()
			parent := ids[path.Dir(dir)]
			if path.Dir(dir) == "." {
				parent = "root"
			}
			idMu.Unlock()
			code, it, err := p.mkdir(parent, path.Base(dir))
			if err != nil {
				return err
			}
			if code != 200 {
				return fmt.Errorf("mkdir %s: %d", dir, code)
			}
			idMu.Lock()
			ids[dir] = it.ID
			idMu.Unlock()
			return nil
		})
		if err != nil {
			t.Fatalf("folder %q: %v (%v)", dir, err, f.abortWhy.Load())
		}
	}
	advLog(t, "folders made: %d", len(plan.dirs))

	// Killer for phase 1: crashes while saving, and while starting.
	kr := rand.New(rand.NewPCG(seed, 7))
	stopKill := make(chan struct{})
	var killDone sync.WaitGroup
	killDone.Add(1)
	go func() {
		defer killDone.Done()
		for i := 0; ; i++ {
			wait := time.Duration(200+kr.IntN(8000)) * time.Millisecond
			select {
			case <-stopKill:
				return
			case <-time.After(wait):
			}
			f.kill("saving")
			var mid time.Duration
			if i%3 == 2 {
				mid = time.Duration(20+kr.IntN(1500)) * time.Millisecond
			}
			if err := f.startNext(mid); err != nil {
				f.fatalf("restart: %v", err)
				return
			}
		}
	}()

	// Savers.
	var (
		next     atomic.Int64
		acked    atomic.Int64
		resent   sync.Map
		wg       sync.WaitGroup
		errMu    sync.Mutex
		saveErrs []string
	)
	ingest0 := time.Now()
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(plan.files) || f.abort.Load() {
					return
				}
				sf := plan.files[i]
				idMu.Lock()
				parent := ids[sf.dir]
				idMu.Unlock()
				attempts := 0
				err := f.run(func(p *advProc) error {
					attempts++
					code, _, err := p.put(parent, sf.name, newGen(seed, sf.idx, sf.size), sf.size)
					if err != nil {
						return err
					}
					if code != 200 {
						return fmt.Errorf("PUT %d", code)
					}
					return nil
				})
				if attempts > 1 {
					resent.Store(sf.idx, true)
				}
				if err != nil {
					errMu.Lock()
					saveErrs = append(saveErrs, fmt.Sprintf("%s: %v", sf.path(), err))
					errMu.Unlock()
					continue
				}
				if c := acked.Add(1); c%2000 == 0 {
					advLog(t, "saved %d/%d, %d kills, %.0fs", c, len(plan.files), f.kills, time.Since(ingest0).Seconds())
				}
			}
		}()
	}
	wg.Wait()
	close(stopKill)
	killDone.Wait()
	ingest := time.Since(ingest0)
	if f.abort.Load() {
		t.Fatalf("aborted: %v", f.abortWhy.Load())
	}
	if len(saveErrs) > 0 {
		for i, e := range saveErrs {
			if i < 20 {
				t.Errorf("save failed for good: %s", e)
			}
		}
		t.Fatalf("%d saves failed", len(saveErrs))
	}
	advLog(t, "ingest done: %d files in %v with %d kills (%d files were sent more than once)", acked.Load(), ingest.Round(time.Second), f.kills, countMap(&resent))

	// The state with everything waiting: measure.
	p, _ := f.cur()
	if st, err := p.status(); err != nil {
		t.Fatal(err)
	} else {
		advLog(t, "status after ingest: pending %d, waitingBytes %.2f GB, paused %v, lastError %q", st.PendingUploads, float64(st.WaitingBytes)/1e9, st.Paused, st.LastError)
		if st.PendingUploads < len(plan.files)*9/10 {
			t.Errorf("only %d of %d files are waiting after the ingest (uploads were paused)", st.PendingUploads, len(plan.files))
		}
	}
	var rep strings.Builder
	fmt.Fprintf(&rep, "files %d, bytes %d, folders %d, seed %d\n", len(plan.files), total, len(plan.dirs), seed)
	fmt.Fprintf(&rep, "ingest: %v, kills during ingest: %d, resent files: %d\n", ingest.Round(time.Second), f.kills, countMap(&resent))
	fmt.Fprintf(&rep, "restarts (kill to connected, ms): %v\n", durs(f.starts))

	measureWaiting(t, p, plan, ids, seed, &rep)
	fmt.Fprintf(&rep, "max RSS during ingest: %.0f MB\n", float64(maxRSS.Load())/1024)

	// Phase 2: upload, with kills.
	f.paused = false
	if err := f.run(func(p *advProc) error { return p.pause(false) }); err != nil {
		t.Fatal(err)
	}
	up0 := time.Now()
	killsBefore := f.kills
	kill2 := make(chan struct{})
	killDone.Add(1)
	go func() {
		defer killDone.Done()
		for i := 0; ; i++ {
			wait := time.Duration(1000+kr.IntN(20000)) * time.Millisecond
			select {
			case <-kill2:
				return
			case <-time.After(wait):
			}
			f.kill("uploading")
			var mid time.Duration
			if i%3 == 2 {
				mid = time.Duration(20+kr.IntN(3000)) * time.Millisecond
			}
			if err := f.startNext(mid); err != nil {
				f.fatalf("restart: %v", err)
				return
			}
		}
	}()
	lastProgress, lastCount := time.Now(), -1
	var statusLat latencies
	for {
		if f.abort.Load() {
			t.Fatalf("aborted: %v", f.abortWhy.Load())
		}
		time.Sleep(3 * time.Second)
		left := len(queueEntries(d.queue))
		if left != lastCount {
			lastCount, lastProgress = left, time.Now()
		}
		if p, _ := f.cur(); p != nil {
			s0 := time.Now()
			if st, err := p.status(); err == nil {
				statusLat = append(statusLat, time.Since(s0))
				if int(time.Since(up0).Seconds())%30 < 3 {
					advLog(t, "uploading: %d in the queue, pending %d, done %.2f/%.2f GB, lastError %q, free %.1f GB, kills %d",
						left, st.PendingUploads, float64(st.UploadDone)/1e9, float64(st.UploadBytes)/1e9, st.LastError, float64(freeBytes(root))/1e9, f.kills-killsBefore)
				}
			}
		}
		if left == 0 {
			break
		}
		if time.Since(lastProgress) > 25*time.Minute {
			close(kill2)
			killDone.Wait()
			p, _ := f.cur()
			st, _ := p.status()
			t.Fatalf("no progress for 25 minutes: %d entries still in the queue; status %+v", left, st)
		}
	}
	close(kill2)
	killDone.Wait()
	upTime := time.Since(up0)
	fmt.Fprintf(&rep, "upload with kills: %v, kills during upload: %d\n", upTime.Round(time.Second), f.kills-killsBefore)
	fmt.Fprintf(&rep, "/status latency while uploading: %v\n", statusLat)
	fmt.Fprintf(&rep, "restarts (kill to connected, ms), all: %v\n", durs(f.starts))
	fmt.Fprintf(&rep, "max RSS overall: %.0f MB; minimum free disk seen: %.2f GB\n", float64(maxRSS.Load())/1024, float64(minFree.Load())/1e9)
	advLog(t, "queue empty after %v; %d kills in all", upTime.Round(time.Second), f.kills)

	// Quiet engine: wait for the status to settle.
	p, _ = f.cur()
	settle := time.Now().Add(2 * time.Minute)
	for time.Now().Before(settle) {
		st, err := p.status()
		if err == nil && st.PendingUploads == 0 && !st.Integrity.Checking {
			break
		}
		time.Sleep(time.Second)
	}
	if st, err := p.status(); err == nil {
		fmt.Fprintf(&rep, "final status: pending %d, lastError %q, integrity problems %d, kept-deleted %d\n", st.PendingUploads, st.LastError, len(st.Integrity.Problems), st.KeptDeleted)
		if st.PendingUploads != 0 {
			t.Errorf("pendingUploads %d after the queue emptied", st.PendingUploads)
		}
		if len(st.Integrity.Problems) > 0 {
			t.Errorf("integrity problems after the run: %v", st.Integrity.Problems)
		}
	}
	if un, err := p.unsent(); err != nil || len(un) != 0 {
		t.Errorf("/fp/unsent after everything uploaded: %d items, %v", len(un), err)
	}

	// Verify: through the same engine.
	v0 := time.Now()
	bad := verifyAll(t, p, plan, seed, "same engine", floor, root)
	fmt.Fprintf(&rep, "verify through the API of the same engine: %v, problems: %d\n", time.Since(v0).Round(time.Second), bad)

	// Verify: a second engine with an empty cache and no item store.
	p.kill()
	f.mu.Lock()
	f.ready = false
	f.mu.Unlock()
	_ = os.RemoveAll(d.cache) // the decrypted copies the reads left; the cloud is what is checked now
	fd := newAdvDirs(filepath.Join(root, "fresh"))
	fd.cloud = d.cloud
	fp2 := advStart(t, fd, nil)
	if err := fp2.waitReady(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := fp2.signIn("", true); err != nil {
		t.Fatalf("fresh engine: %v", err)
	}
	v1 := time.Now()
	bad2 := verifyAll(t, fp2, plan, seed, "fresh engine", floor, root)
	fmt.Fprintf(&rep, "verify through a fresh second engine (empty cache): %v, problems: %d\n", time.Since(v1).Round(time.Second), bad2)
	fmt.Fprintf(&rep, "whole run: %v\n", time.Since(t0).Round(time.Second))
	_ = os.WriteFile(filepath.Join(base, "scale-result.txt"), []byte(rep.String()), 0o644)
	t.Log("\n" + rep.String())
}

func countMap(m *sync.Map) (n int) {
	m.Range(func(any, any) bool { n++; return true })
	return
}

func durs(l []time.Duration) []int64 {
	out := make([]int64, len(l))
	for i, d := range l {
		out[i] = d.Milliseconds()
	}
	return out
}

// measureWaiting reports the engine's cost with every file waiting.
func measureWaiting(t *testing.T, p *advProc, plan scalePlanT, ids map[string]string, seed uint64, rep *strings.Builder) {
	rss, cpu0, err := psSample(p.pid())
	if err != nil {
		t.Errorf("ps: %v", err)
		return
	}
	time.Sleep(10 * time.Second)
	rss2, cpu1, _ := psSample(p.pid())
	fmt.Fprintf(rep, "engine with %d files waiting (uploads paused, idle): RSS %.0f MB (then %.0f MB), CPU %.1f%% over 10 s\n", len(plan.files), float64(rss)/1024, float64(rss2)/1024, (cpu1-cpu0)/10*100)

	var st, list, children, files, saves latencies
	for i := 0; i < 50; i++ {
		s := time.Now()
		_, _ = p.status()
		st = append(st, time.Since(s))
	}
	bulk := ids["bulk-5200"]
	nb := 0
	for _, f := range plan.files {
		if f.dir == "bulk-5200" {
			nb++
		}
	}
	for i := 0; i < 10; i++ {
		s := time.Now()
		items, err := p.children(bulk)
		list = append(list, time.Since(s))
		if err != nil || len(items) < nb {
			t.Errorf("listing the 5,200 file folder gave %d items, want %d, %v", len(items), nb, err)
		}
	}
	for i := 0; i < 30; i++ {
		s := time.Now()
		var pg struct{ Items []advItem }
		_, _ = p.json("GET", "/fp/children?id="+url.QueryEscape(bulk), nil, &pg)
		children = append(children, time.Since(s))
	}
	for i := 0; i < 5; i++ {
		s := time.Now()
		var out []map[string]any
		_, _ = p.json("GET", "/files?path="+url.QueryEscape("bulk-5200"), nil, &out)
		files = append(files, time.Since(s))
		if len(out) < nb {
			t.Errorf("/files of the big folder gave %d entries", len(out))
		}
	}
	for i := 0; i < 100; i++ {
		body := genBytes(seed, 1000000+i, 5000)
		s := time.Now()
		code, _, err := p.put("root", fmt.Sprintf("latency-probe-%03d.bin", i), strings.NewReader(string(body)), int64(len(body)))
		saves = append(saves, time.Since(s))
		if err != nil || code != 200 {
			t.Errorf("probe save: %d %v", code, err)
		}
	}
	_, cpu2, _ := psSample(p.pid())
	_ = cpu2
	fmt.Fprintf(rep, "latency with %d waiting: /status %v\n", len(plan.files), st)
	fmt.Fprintf(rep, "latency with %d waiting: full listing of the 5,200 file folder via /fp/children (27 pages) %v\n", len(plan.files), list)
	fmt.Fprintf(rep, "latency with %d waiting: first page /fp/children %v\n", len(plan.files), children)
	fmt.Fprintf(rep, "latency with %d waiting: /files?path=bulk (5,200 entries) %v\n", len(plan.files), files)
	fmt.Fprintf(rep, "latency with %d waiting: save of a 5 KB file %v\n", len(plan.files), saves)
	rss3, _, _ := psSample(p.pid())
	fmt.Fprintf(rep, "RSS after those requests: %.0f MB\n", float64(rss3)/1024)
}

// verifyAll walks the drive and compares every file with the plan.
func verifyAll(t *testing.T, p *advProc, plan scalePlanT, seed uint64, label string, floor int64, root string) (problems int) {
	t.Helper()
	want := map[string]sFile{}
	for _, f := range plan.files {
		want[f.path()] = f
	}
	for i := 0; i < 100; i++ {
		want[fmt.Sprintf("latency-probe-%03d.bin", i)] = sFile{idx: 1000000 + i, name: fmt.Sprintf("latency-probe-%03d.bin", i), size: 5000}
	}
	wantDirs := map[string]bool{}
	for _, d := range plan.dirs {
		wantDirs[d] = true
	}
	type found struct {
		it   advItem
		path string
	}
	var files []found
	gotDirs := map[string]bool{}
	queue := []found{{advItem{ID: "root", Dir: true}, ""}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		kids, err := p.children(cur.it.ID)
		if err != nil {
			t.Errorf("[%s] listing %q: %v", label, cur.path, err)
			problems++
			continue
		}
		for _, k := range kids {
			kp := k.Name
			if cur.path != "" {
				kp = cur.path + "/" + k.Name
			}
			if k.Dir {
				gotDirs[kp] = true
				queue = append(queue, found{k, kp})
			} else {
				files = append(files, found{k, kp})
			}
		}
	}
	report := func(format string, a ...any) {
		problems++
		if problems <= 40 {
			t.Errorf("[%s] "+format, append([]any{label}, a...)...)
		}
	}
	seen := map[string]bool{}
	var dup []string
	for _, f := range files {
		if seen[f.path] {
			dup = append(dup, f.path)
		}
		seen[f.path] = true
	}
	for _, d := range dup {
		report("listed twice: %q", d)
	}
	for pth := range want {
		if !seen[pth] {
			report("MISSING %q (size %d)", pth, want[pth].size)
		}
	}
	for d := range wantDirs {
		if !gotDirs[d] {
			report("MISSING folder %q", d)
		}
	}
	for _, f := range files {
		if _, ok := want[f.path]; !ok {
			report("UNEXPECTED file %q (size %d)", f.path, f.it.Size)
		}
	}
	// content
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	var (
		wg   sync.WaitGroup
		work = make(chan found)
		done atomic.Int64
		mu   sync.Mutex
	)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range work {
				w, ok := want[f.path]
				if !ok {
					continue
				}
				code, got, n, err := p.contentHash(f.it.ID)
				exp := genHash(seed, w.idx, w.size)
				mu.Lock()
				switch {
				case err != nil || code != 200:
					report("READ %q: %d %v", f.path, code, err)
				case n != w.size || got != exp:
					report("CORRUPT %q: read %d bytes (want %d), sha %s want %s", f.path, n, w.size, got[:12], exp[:12])
				case f.it.Size != w.size:
					report("listed size of %q is %d, content is %d", f.path, f.it.Size, w.size)
				}
				mu.Unlock()
				if c := done.Add(1); c%4000 == 0 {
					advLog(t, "[%s] verified %d/%d (free %.1f GB)", label, c, len(files), float64(freeBytes(root))/1e9)
				}
				if fr := freeBytes(root); fr < floor {
					mu.Lock()
					report("free disk fell to %.2f GB: stopped", float64(fr)/1e9)
					mu.Unlock()
					return
				}
			}
		}()
	}
	for _, f := range files {
		work <- f
	}
	close(work)
	wg.Wait()
	// range reads on the big ones and some others
	r := rand.New(rand.NewPCG(seed, 5))
	for i := 0; i < 60 && len(files) > 0; i++ {
		f := files[r.IntN(len(files))]
		w, ok := want[f.path]
		if !ok || w.size < 10 {
			continue
		}
		a := r.Int64N(w.size)
		b := a + r.Int64N(min(w.size-a, 300000))
		code, got, err := p.contentBytes(f.it.ID, fmt.Sprintf("bytes=%d-%d", a, b))
		var full []byte
		if err == nil && w.size <= 64<<20 {
			full = genBytes(seed, w.idx, w.size)[a : b+1]
		} else if err == nil {
			rd := newGen(seed, w.idx, w.size)
			skip := make([]byte, a)
			_, _ = readFull(rd, skip)
			full = make([]byte, b-a+1)
			_, _ = readFull(rd, full)
		}
		if err != nil || code != 206 || string(got) != string(full) {
			report("RANGE %q bytes=%d-%d: code %d, %v, equal %v", f.path, a, b, code, err, string(got) == string(full))
		}
	}
	advLog(t, "[%s] %d files and %d folders compared, %d problems", label, len(files), len(gotDirs), problems)
	return problems
}

func readFull(r interface{ Read([]byte) (int, error) }, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := r.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
