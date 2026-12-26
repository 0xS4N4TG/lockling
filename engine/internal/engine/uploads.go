package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aws/smithy-go"
	"google.golang.org/api/googleapi"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
)

// The uploader sends what is in the upload queue (package queue) to the
// cloud, a few files at a time, and has a folder's files deleted from the
// queue once all of them are there.

var (
	uploadTick = 500 * time.Millisecond
	// groupQuiet is how long a folder must have been left alone before it
	// counts as finished: Finder may still be copying into it.
	groupQuiet = 15 * time.Second
	// groupAgain is the wait before looking once more for files the cloud
	// didn't list: storage can take a moment to show a new one.
	groupAgain = 20 * time.Second
	groupTries = 3

	retryFirst = 5 * time.Second
	retryMost  = 5 * time.Minute
	// When the provider says "too many requests", everything waits.
	limitFirst = 15 * time.Second
	limitMost  = 15 * time.Minute
	fullWait   = 5 * time.Minute
)

// Small files are mostly waiting for the provider's answers, so more of them
// go at once. A few big ones fill the line, and each holds a buffer.
const (
	uploadsAtOnce = 16
	bigAtOnce     = 3
	bigFile       = 8 << 20
)

// queueDir is where a vault's upload queue is. Nothing but package queue
// deletes anything in it.
func (e *Engine) queueDir(vaultID string) string {
	dir := e.cfg.QueueDir
	if dir == "" {
		dir = e.cfg.CacheDir + " Queue"
	}
	return filepath.Join(dir, vaultID)
}

type uploader struct {
	q  *queue.Queue
	st *storage.Stack
	// paused says whether the person paused uploads.
	paused func() bool
	// saveList writes the signed list of files to the cloud, if it changed.
	saveList func(context.Context) error

	cancel context.CancelFunc
	ctx    context.Context
	wg     sync.WaitGroup
	kick   chan struct{}

	mu      sync.Mutex
	idle    *sync.Cond // a running upload ended
	tree    *fp.Tree   // nil until the item store is open, and after it closed
	running map[string]*runningUpload
	held    map[string]int
	retry   map[string]*retryState // by entry ID
	groups  map[string]*retryState
	busy    map[string]bool // groups being checked
	limit   time.Duration   // the last wait for a rate limit
	until   time.Time       // nothing starts before this
	lastErr string
}

type runningUpload struct {
	big    bool
	cancel context.CancelFunc
}

type retryState struct {
	tries int
	wait  time.Duration
	next  time.Time
}

func (r *retryState) again(first, most time.Duration) {
	r.tries++
	r.wait = min(max(2*r.wait, first), most)
	r.next = time.Now().Add(r.wait)
}

func newUploader(q *queue.Queue, st *storage.Stack, paused func() bool, saveList func(context.Context) error) *uploader {
	u := &uploader{q: q, st: st, paused: paused, saveList: saveList, kick: make(chan struct{}, 1),
		running: map[string]*runningUpload{}, held: map[string]int{}, retry: map[string]*retryState{},
		groups: map[string]*retryState{}, busy: map[string]bool{}}
	u.idle = sync.NewCond(&u.mu)
	u.ctx, u.cancel = context.WithCancel(context.Background())
	return u
}

func (u *uploader) setTree(t *fp.Tree) {
	u.mu.Lock()
	u.tree = t
	u.mu.Unlock()
}

func (u *uploader) getTree() *fp.Tree {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.tree
}

// run works through the queue until stop.
func (u *uploader) run() {
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		tick := time.NewTicker(uploadTick)
		defer tick.Stop()
		expire := time.Time{}
		for {
			if time.Since(expire) > time.Hour {
				u.q.Expire(time.Now())
				expire = time.Now()
			}
			u.step(groupQuiet)
			select {
			case <-u.ctx.Done():
				return
			case <-tick.C:
			case <-u.kick:
			}
		}
	}()
}

// stop ends every upload at once. What didn't finish stays in the queue.
func (u *uploader) stop() {
	u.mu.Lock() // step starts nothing once it sees this
	u.cancel()
	u.mu.Unlock()
	u.wg.Wait()
}

func (u *uploader) poke() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// step starts what can start.
func (u *uploader) step(quiet time.Duration) {
	list := u.q.List()
	groups := map[string][]queue.Entry{}
	waiting := map[string]bool{}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ctx.Err() != nil {
		return
	}
	if len(u.retry) > len(list) { // some were replaced or deleted
		here := make(map[string]bool, len(list))
		for _, e := range list {
			here[e.ID] = true
		}
		for id := range u.retry {
			if !here[id] {
				delete(u.retry, id)
			}
		}
	}
	now := time.Now()
	limited := now.Before(u.until)
	paused := u.paused()
	big := 0
	for _, r := range u.running {
		if r.big {
			big++
		}
	}
	for p := range u.running {
		// Until its record is in step too, the next edit would not know
		// which version it replaces.
		waiting[queue.Entry{Path: p}.Group()] = true
	}
	for _, e := range list {
		g := e.Group()
		if !e.Waiting() {
			groups[g] = append(groups[g], e)
			continue
		}
		waiting[g] = true
		if limited || paused || len(u.running) >= uploadsAtOnce || u.running[e.Path] != nil || u.isHeld(e.Path) {
			continue
		}
		if r := u.retry[e.ID]; r != nil && now.Before(r.next) {
			continue
		}
		isBig := e.Size >= bigFile
		if isBig {
			if big >= bigAtOnce {
				continue // small ones behind it still go
			}
			big++
		}
		ctx, cancel := context.WithCancel(u.ctx)
		u.running[e.Path] = &runningUpload{big: isBig, cancel: cancel}
		u.wg.Add(1)
		go u.upload(ctx, cancel, e)
	}
	if limited || len(u.busy) > 0 {
		return
	}
	ready := map[string][]queue.Entry{}
	for g, files := range groups {
		if waiting[g] || u.isHeld(g) || time.Since(u.q.Touched(g)) < quiet {
			continue
		}
		if r := u.groups[g]; r != nil && now.Before(r.next) {
			continue
		}
		ready[g] = files
		u.busy[g] = true
	}
	if len(ready) > 0 {
		u.wg.Add(1)
		go u.finish(ready)
	}
}

func (u *uploader) isHeld(p string) bool {
	for h := range u.held {
		if queue.Inside(p, h) || queue.Inside(h, p) {
			return true
		}
	}
	return false
}

// hold stops uploads at or under these paths, and waits for the running
// ones to end, until release is called.
func (u *uploader) hold(paths ...string) (release func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, p := range paths {
		u.held[p]++
	}
	for {
		busy := false
		for p, r := range u.running {
			for _, h := range paths {
				if queue.Inside(p, h) {
					r.cancel()
					busy = true
				}
			}
		}
		for g := range u.busy {
			for _, h := range paths {
				busy = busy || queue.Inside(h, g) || queue.Inside(g, h)
			}
		}
		if !busy {
			break
		}
		u.idle.Wait()
	}
	return func() {
		u.mu.Lock()
		for _, p := range paths {
			if u.held[p]--; u.held[p] <= 0 {
				delete(u.held, p)
			}
		}
		u.mu.Unlock()
		u.poke()
	}
}

func (u *uploader) upload(ctx context.Context, cancel context.CancelFunc, e queue.Entry) {
	defer u.wg.Done()
	defer cancel()
	cloud, err := u.st.Upload(ctx, e, u.q.File(e))
	if errors.Is(err, storage.ErrTaken) {
		// Not someone else's if it is what this Mac sent before the edit.
		if old, ok := u.q.Earlier(e.Path); ok {
			if tag, terr := u.st.SameTag(ctx, old, u.q.File(old)); terr != nil {
				err = terr
			} else if tag != "" {
				e.Base = tag
				cloud, err = u.st.Upload(ctx, e, u.q.File(e))
			}
		}
	}
	if err == nil {
		// The queue first: if this stops halfway, the next start sees that
		// it uploaded and brings the record in step.
		var current bool
		if current, err = u.q.Uploaded(e.ID, cloud); err == nil && current {
			e.Cloud = &cloud
			u.tell(func(t *fp.Tree) error { return t.Uploaded(e) })
		}
	} else if errors.Is(err, storage.ErrTaken) {
		if t := u.getTree(); t != nil {
			err = t.Aside(ctx, e)
		} // else it waits for the item store, which knows the free names
	} else if errors.Is(err, storage.ErrDamaged) {
		// Its record still says it hasn't uploaded, so the app sends it
		// again from Finder's copy.
		log.Printf("uploads: a waiting file went bad on this Mac's disk; taking Finder's copy instead")
		err = u.q.Damaged(e.ID)
	}
	u.mu.Lock()
	delete(u.running, e.Path)
	switch {
	case err == nil:
		delete(u.retry, e.ID)
		u.limit, u.lastErr = 0, ""
	case ctx.Err() != nil:
		// Stopped by a rename, a delete, a pause of the drive or a quit.
	default:
		u.failed(e.ID, fmt.Errorf("couldn't upload %s: %w", path.Base(e.Path), err), err)
	}
	u.idle.Broadcast()
	u.mu.Unlock()
	u.poke()
}

// failed plans the next try. Call with mu held.
func (u *uploader) failed(id string, shown, err error) {
	r := u.retry[id]
	if r == nil {
		r = &retryState{}
		u.retry[id] = r
	}
	r.again(retryFirst, retryMost)
	if isRateLimit(err) {
		u.lastErr = "Your cloud storage asks for fewer requests, so uploads pause for a few minutes and go on by themselves. The files stay on this Mac."
		if !time.Now().Before(u.until) { // several uploads hit it together
			u.limit = min(max(2*u.limit, limitFirst), limitMost)
			u.until = time.Now().Add(u.limit)
			log.Printf("uploads: the provider asks for fewer requests; waiting %v", u.limit)
		}
		return
	}
	if isFull(err) {
		u.lastErr = "Your cloud storage is full, so uploads wait. The files stay on this Mac. Free up space there and they go on by themselves."
		u.until = time.Now().Add(fullWait)
		return
	}
	log.Printf("uploads: try %d failed: %v", r.tries, err)
	if r.tries >= 3 {
		u.lastErr = shown.Error() + " It stays on this Mac and Lockling keeps trying."
	}
}

// isFull says whether the storage has no room left. Sending more only wastes
// the line: every file goes up in full before it is refused.
func isFull(err error) bool {
	s := strings.ToLower(err.Error())
	for _, sign := range []string{"storagequotaexceeded", "storage quota", "insufficient_space", "storage_cap_exceeded", "storage cap exceeded"} {
		if strings.Contains(s, sign) {
			return true
		}
	}
	return false
}

func isRateLimit(err error) bool {
	var (
		s3  smithy.APIError
		api *googleapi.Error
	)
	if errors.As(err, &s3) {
		switch strings.ToLower(s3.ErrorCode()) {
		case "slowdown", "toomanyrequests", "throttling", "requestlimitexceeded", "ratelimitexceeded":
			return true
		}
	}
	if errors.As(err, &api) && api.Code == http.StatusTooManyRequests {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, sign := range []string{"ratelimit", "rate limit", "too many requests", "error 429", "error 429", "statuscode: 429", "slowdown", "slow down", "too_many_requests", "too_many_write_operations", "statuscode: 503"} {
		if strings.Contains(s, sign) {
			return true
		}
	}
	return false
}

func (u *uploader) tell(fn func(*fp.Tree) error) {
	if t := u.getTree(); t != nil {
		if err := fn(t); err != nil {
			log.Printf("uploads: update the item store: %v", err)
		}
	}
}

// finish asks the cloud whether it has every file of these groups, and only
// then lets the queue delete them. All that are ready go together: files at
// the top are a group each, and would list the same folder one by one.
func (u *uploader) finish(groups map[string][]queue.Entry) {
	defer u.wg.Done()
	ctx, cancel := context.WithTimeout(u.ctx, 10*time.Minute)
	defer cancel()
	var all []queue.Entry
	for _, files := range groups {
		all = append(all, files...)
	}
	found, err := u.st.Found(ctx, all, u.q.File)
	if err == nil {
		// Another Mac can open the files only once the signed list with
		// them is in the cloud, so it goes before the copies here do.
		err = u.saveList(ctx)
	}
	var (
		released []queue.Entry
		missing  = map[string][]queue.Entry{}
		done     = map[string]bool{}
	)
	if err == nil {
		paths := make([]string, len(all))
		for i, f := range all {
			paths[i] = f.Path
		}
		fp.Forget(u.st.VFS, paths...) // first, so that nothing reads an old listing
		for g, files := range groups {
			for _, f := range files {
				if !found[f.ID] {
					missing[g] = append(missing[g], f)
				}
			}
			if len(missing[g]) > 0 {
				continue
			}
			gone, rerr := u.q.Release(g, found)
			if rerr == nil { // else a file was added meanwhile
				done[g] = true
				released = append(released, gone...)
			}
		}
		if len(released) > 0 {
			u.tell(func(t *fp.Tree) error { return t.Released(released) })
		}
	}
	var again []queue.Entry
	u.mu.Lock()
	for g := range groups {
		delete(u.busy, g)
		if done[g] {
			delete(u.groups, g)
			continue
		}
		r := u.groups[g]
		if r == nil {
			r = &retryState{}
			u.groups[g] = r
		}
		switch {
		case err != nil:
			if ctx.Err() == nil {
				tries := r.tries
				r.again(retryFirst, retryMost)
				r.tries = tries // a failed question says nothing about the files
			}
		case len(missing[g]) > 0:
			r.tries++
			r.next = time.Now().Add(groupAgain)
			if r.tries >= groupTries {
				delete(u.groups, g)
				again = append(again, missing[g]...)
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("uploads: couldn't confirm finished files: %v", err)
		u.lastErr = "Your files uploaded, but Lockling couldn't confirm them yet: " + err.Error() + ". They stay on this Mac and Lockling keeps trying."
	} else if err == nil && len(released) > 0 {
		u.lastErr = ""
	}
	u.idle.Broadcast()
	u.mu.Unlock()
	if len(again) > 0 {
		log.Printf("uploads: the cloud no longer has %d uploaded files as they were sent; uploading them again", len(again))
	}
	for _, f := range again {
		if err := u.q.Again(f.ID); err != nil {
			log.Printf("uploads: %v", err)
			continue
		}
		u.tell(func(t *fp.Tree) error { return t.Requeued(f.Path) })
	}
	u.poke()
}

// flush uploads and checks everything, until ctx ends. It reports whether
// the queue is empty.
func (u *uploader) flush(ctx context.Context) bool {
	for u.q.Count() > 0 && ctx.Err() == nil && u.ctx.Err() == nil {
		u.step(0)
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	return u.q.Count() == 0
}

// reconcile brings the item store in step with the queue after a start: a
// crash can have come between the two.
func (u *uploader) reconcile(t *fp.Tree) {
	if err := t.Reconcile(u.q.List()); err != nil {
		log.Printf("uploads: update the item store: %v", err)
	}
}

func (u *uploader) problem() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastErr
}

// sweepQueues removes files deleted over a week ago from the queues of
// vaults that aren't open.
func (e *Engine) sweepQueues(open string) {
	root := filepath.Dir(e.queueDir(open))
	dirs, _ := os.ReadDir(root)
	for _, d := range dirs {
		if d.IsDir() && d.Name() != open {
			queue.Sweep(filepath.Join(root, d.Name()), time.Now())
		}
	}
}
