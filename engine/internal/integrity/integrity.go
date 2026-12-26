// Package integrity notices files in Google Drive that were swapped,
// rolled back or deleted by someone other than Sealdrive.
//
// Rclone's encryption checks each file's content, but not which name a
// file has or whether it is the newest version: someone with access to
// the Drive account could put an old copy of a file back, or give one
// file another file's name, and it would still decrypt.
//
// Every encrypted file starts with a random 24-byte nonce that the rest
// of the file is tied to. Sealdrive keeps a list (the manifest) of the
// nonce and size each file should have, signed with a key derived from
// the master key, in Drive's hidden app data folder. Every download is
// checked against it before any of the file is used. The manifest has a
// version number, and each Mac remembers the highest one it has seen, so
// an old manifest put back is noticed too.
//
// The manifest is split into shards named after a hash of their content,
// so two Macs writing at once never damage each other's shards; the small
// signed index says which shards are current.
package integrity

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// HeaderSize and the magic match rclone's crypt format.
const (
	HeaderSize = 32
	nonceSize  = 24
	numShards  = 16
	indexName  = "manifest.json"
	shardPre   = "manifest-"
	shardExt   = ".json.gz"
	format     = "sealdrive-manifest-v1"
)

var magic = []byte("RCLONE\x00\x00")

// reloadEvery is the shortest time between two reads for a file that
// doesn't match.
var reloadEvery = 3 * time.Second

// flushEvery is the shortest time between two writes to the cloud.
var flushEvery = time.Minute

// shardReaders is how many manifest shards are read from Drive at once.
var shardReaders = 16

// Errors.
var (
	// ErrTampered means the manifest in Drive isn't one this key signed,
	// or is older than one this Mac has already seen.
	ErrTampered = errors.New("the list of your files in cloud storage was changed outside Lockling")
	// ErrChanged means a file in Drive isn't the one Sealdrive last wrote.
	ErrChanged = errors.New("this file was changed in Google Drive outside Lockling, so Lockling blocked it")
	// ErrNotFound is returned by a Store for a missing item.
	ErrNotFound = errors.New("not found")
)

// Store keeps the manifest's files (Drive's app data folder in normal use).
type Store interface {
	Get(ctx context.Context, name string) ([]byte, error)
	Put(ctx context.Context, name string, b []byte) error
	Delete(ctx context.Context, name string) error
	List(ctx context.Context) ([]Item, error)
}

// Item is one file in a Store.
type Item struct {
	Name    string
	ModTime time.Time
}

// Entry is what one encrypted file should be.
type Entry struct {
	Nonce string `json:"n"`           // base64 of the 24-byte nonce
	Prev  string `json:"p,omitempty"` // an upload that may not have finished: either is fine
	Size  int64  `json:"s"`           // encrypted size, -1 if unknown
	Gen   uint64 `json:"g"`           // manifest version that last set it
	Del   bool   `json:"d,omitempty"` // deleted (kept so a restore from the bin is accepted)
}

type index struct {
	Format   string            `json:"format"`
	VaultID  string            `json:"vaultId"`
	Seq      uint64            `json:"seq"`
	Complete bool              `json:"complete"`
	Writer   string            `json:"writer"`
	Written  time.Time         `json:"written"`
	Shards   [numShards]string `json:"shards"`
	MAC      string            `json:"mac,omitempty"`
}

func (ix *index) mac(key []byte) string {
	c := *ix
	c.MAC = ""
	b, _ := json.Marshal(c)
	h := hmac.New(sha256.New, key)
	h.Write([]byte(format + "\x00"))
	h.Write(b)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// Problem is one file that failed a check.
type Problem struct {
	Remote string `json:"remote"` // encrypted path
	Kind   string `json:"kind"`   // "changed", "unknown" or "missing"
}

// Options open a Manifest.
type Options struct {
	Store    Store
	Key      []byte // 32 bytes, from the master key
	VaultID  string
	StateDir string // this Mac's version mark and journal live here
	Writer   string // a name for this Mac in the index
	// Fresh says Drive holds no files yet, so an empty manifest is
	// complete from the start.
	Fresh bool
	// Recheck is how long Verify waits before it looks a second time; 0 is
	// not at all.
	Recheck time.Duration
	// Now is for tests.
	Now func() time.Time
}

// Manifest is the in-memory manifest of one vault.
type Manifest struct {
	opt Options

	mu       sync.Mutex
	entries  map[string]Entry
	pending  map[string]uint64 // path -> change number, not yet in Drive
	changeNo uint64
	inflight map[string]uint64 // path -> gen we wrote, not yet seen confirmed
	seq      uint64
	shards   [numShards]string
	complete bool
	// completeDirty: complete changed and isn't in Drive yet.
	completeDirty bool
	problems      map[string]string
	reloaded      time.Time

	flushMu sync.Mutex // one flush at a time
	kick    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	lastErr error
}

func (o *Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (m *Manifest) markFile() string {
	return filepath.Join(m.opt.StateDir, "integrity-"+m.opt.VaultID+".seq")
}

func (m *Manifest) journalFile() string {
	return filepath.Join(m.opt.StateDir, "integrity-"+m.opt.VaultID+".journal")
}

// Open loads the manifest from the store. It returns ErrTampered when the
// manifest is signed with another key, damaged, older than the newest one
// this Mac has seen, or gone after this Mac has seen one.
func Open(ctx context.Context, opt Options) (*Manifest, error) {
	if len(opt.Key) != 32 || opt.Store == nil || opt.VaultID == "" || opt.StateDir == "" {
		return nil, errors.New("integrity: bad options")
	}
	if opt.Writer == "" {
		opt.Writer = "mac"
	}
	m := &Manifest{
		opt:      opt,
		entries:  map[string]Entry{},
		pending:  map[string]uint64{},
		inflight: map[string]uint64{},
		problems: map[string]string{},
		kick:     make(chan struct{}, 1),
	}
	if err := os.MkdirAll(opt.StateDir, 0o700); err != nil {
		return nil, err
	}
	ix, err := m.readIndex(ctx)
	switch {
	case errors.Is(err, ErrNotFound):
		if m.mark() > 0 {
			return nil, fmt.Errorf("%w: it is missing", ErrTampered)
		}
		m.complete = opt.Fresh
		m.completeDirty = true // write the first index soon
	case err != nil:
		return nil, err
	default:
		if err := m.apply(ctx, ix); err != nil {
			return nil, err
		}
	}
	if err := m.replayJournal(); err != nil {
		return nil, err
	}
	if len(m.pending) > 0 || ix == nil {
		m.signal()
	}
	return m, nil
}

// Reset trusts what is in Drive now: it writes a new, empty manifest that
// is filled in again from the files (see Adopt). Use it after the person
// has looked at a warning and chosen to keep the current files.
func Reset(ctx context.Context, opt Options) (*Manifest, error) {
	m := &Manifest{opt: opt}
	seq := m.mark()
	if ix, err := m.readIndexUnchecked(ctx); err == nil && ix.Seq > seq {
		seq = ix.Seq
	}
	_ = os.Remove(m.journalFile())
	ix := &index{Format: format, VaultID: opt.VaultID, Seq: seq + 1, Complete: false, Writer: opt.Writer, Written: opt.now().UTC()}
	if t := m.lastWritten(); !ix.Written.After(t) {
		ix.Written = t.Add(time.Millisecond)
	}
	if err := m.writeIndex(ctx, ix); err != nil {
		return nil, err
	}
	if err := m.setMark(ix); err != nil {
		return nil, err
	}
	return Open(ctx, opt)
}

// ---- reading ------------------------------------------------------------

func (m *Manifest) readIndexUnchecked(ctx context.Context) (*index, error) {
	b, err := m.opt.Store.Get(ctx, indexName)
	if err != nil {
		return nil, err
	}
	var ix index
	if err := json.Unmarshal(b, &ix); err != nil {
		return nil, fmt.Errorf("%w: it is damaged", ErrTampered)
	}
	return &ix, nil
}

func (m *Manifest) readIndex(ctx context.Context) (*index, error) {
	ix, err := m.readIndexUnchecked(ctx)
	if err != nil {
		return nil, err
	}
	if ix.Format != format || !hmac.Equal([]byte(ix.MAC), []byte(ix.mac(m.opt.Key))) {
		return nil, fmt.Errorf("%w: it isn't signed by your key", ErrTampered)
	}
	if ix.VaultID != m.opt.VaultID {
		return nil, fmt.Errorf("%w: it belongs to another drive", ErrTampered)
	}
	if !m.fresh(ix) {
		return nil, fmt.Errorf("%w: an older copy was put back (version %d, this Mac has seen %d)", ErrTampered, ix.Seq, m.mark())
	}
	for _, s := range ix.Shards {
		if s != "" && !validShardName(s) {
			return nil, fmt.Errorf("%w: it is damaged", ErrTampered)
		}
	}
	return ix, nil
}

func validShardName(s string) bool {
	if !strings.HasPrefix(s, shardPre) || !strings.HasSuffix(s, shardExt) {
		return false
	}
	h := strings.TrimSuffix(strings.TrimPrefix(s, shardPre), shardExt)
	b, err := hex.DecodeString(h)
	return err == nil && len(b) == sha256.Size
}

func (m *Manifest) readShard(ctx context.Context, name string) (map[string]Entry, error) {
	b, err := m.opt.Store.Get(ctx, name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("%w: part of it is missing", ErrTampered)
		}
		return nil, err
	}
	sum := sha256.Sum256(b)
	if shardPre+hex.EncodeToString(sum[:])+shardExt != name {
		return nil, fmt.Errorf("%w: part of it was changed", ErrTampered)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%w: part of it is damaged", ErrTampered)
	}
	raw, err := io.ReadAll(io.LimitReader(zr, 512<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: part of it is damaged", ErrTampered)
	}
	out := map[string]Entry{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%w: part of it is damaged", ErrTampered)
	}
	return out, nil
}

// apply merges a checked index and its changed shards into memory.
func (m *Manifest) apply(ctx context.Context, ix *index) error {
	m.mu.Lock()
	cur := m.shards
	curSeq := m.seq
	m.mu.Unlock()
	_ = curSeq
	// The shards are separate files in Drive, each a couple of round
	// trips. Reading the 16 of them one after another was most of the
	// wait after entering the password (about 30 s), so read them side
	// by side.
	type read struct {
		es  map[string]Entry
		err error
	}
	reads := make([]*read, len(ix.Shards))
	var wg sync.WaitGroup
	sem := make(chan struct{}, shardReaders)
	for i, name := range ix.Shards {
		if name == "" || name == cur[i] {
			continue
		}
		r := &read{}
		reads[i] = r
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			es, err := m.readShard(ctx, name)
			if err == nil {
				for p := range es {
					if shardOf(p) != i {
						err = fmt.Errorf("%w: part of it is damaged", ErrTampered)
						break
					}
				}
			}
			r.es, r.err = es, err
		}(i, name)
	}
	wg.Wait()
	got := map[int]map[string]Entry{}
	var firstErr error
	for i, r := range reads {
		if r == nil {
			continue
		}
		if r.err != nil {
			// Tampering outranks a network error: it must not be hidden
			// behind another shard's timeout.
			if firstErr == nil || (errors.Is(r.err, ErrTampered) && !errors.Is(firstErr, ErrTampered)) {
				firstErr = r.err
			}
			continue
		}
		got[i] = r.es
	}
	if firstErr != nil {
		return firstErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, es := range got {
		for p, e := range es {
			if _, mine := m.pending[p]; mine {
				continue // our newer change wins
			}
			old, ok := m.entries[p]
			if ok && old.Gen > e.Gen {
				continue
			}
			if !ok || old != e {
				delete(m.problems, p) // judged by the old entry
			}
			m.entries[p] = e
		}
	}
	// Changes we wrote earlier that another Mac's write may have lost:
	// if the shard holding one was replaced without it, write it again.
	for p, gen := range m.inflight {
		i := shardOf(p)
		if ix.Shards[i] == cur[i] {
			delete(m.inflight, p) // our shard is still the current one
			continue
		}
		if re, ok := got[i][p]; ok && re.Gen >= gen {
			delete(m.inflight, p)
			continue
		}
		if _, ok := m.entries[p]; ok {
			m.changeNo++
			m.pending[p] = m.changeNo
		}
		delete(m.inflight, p)
	}
	m.shards = ix.Shards
	m.seq = ix.Seq
	m.complete = m.complete || ix.Complete
	m.reloaded = m.opt.now()
	return m.setMark(ix)
}

// Reload reads the manifest from the store again.
// reloadSince makes sure the manifest was read after t. Callers that come
// together share one read.
func (m *Manifest) reloadSince(ctx context.Context, t time.Time) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	last := m.reloaded
	m.mu.Unlock()
	if last.After(t) {
		return nil
	}
	if wait := reloadEvery - m.opt.now().Sub(last); wait > 0 && wait <= reloadEvery {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return m.reload(ctx)
}

func (m *Manifest) Reload(ctx context.Context) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	return m.reload(ctx)
}

func (m *Manifest) reload(ctx context.Context) error {
	ix, err := m.readIndex(ctx)
	if errors.Is(err, ErrNotFound) {
		m.mu.Lock()
		seen := m.seq
		m.mu.Unlock()
		if seen > 0 || m.mark() > 0 {
			return fmt.Errorf("%w: it is missing", ErrTampered)
		}
		return nil
	}
	if err != nil {
		return err
	}
	return m.apply(ctx, ix)
}

// ---- this Mac's mark and journal -----------------------------------------

// The mark is the highest manifest version this Mac has seen and the
// newest time any manifest it accepted was written.
func (m *Manifest) mark() uint64 {
	n, _ := m.markFull()
	return n
}

func (m *Manifest) markFull() (uint64, time.Time) {
	b, err := os.ReadFile(m.markFile())
	if err != nil {
		return 0, time.Time{}
	}
	var n uint64
	var t int64
	_, _ = fmt.Sscan(strings.TrimSpace(string(b)), &n, &t)
	if t == 0 {
		return n, time.Time{}
	}
	return n, time.Unix(0, t)
}

// fresh says whether an index may be accepted: a newer version, or (after
// two Macs wrote at once and one write was lost) one written later than
// anything this Mac has seen. An old index put back fails both, because
// its version and time are signed.
func (m *Manifest) fresh(ix *index) bool {
	n, t := m.markFull()
	return ix.Seq >= n || ix.Written.After(t)
}

func (m *Manifest) setMark(ix *index) error {
	n, t := m.markFull()
	if ix.Seq <= n && !ix.Written.After(t) {
		return nil
	}
	n = max(n, ix.Seq)
	if ix.Written.After(t) {
		t = ix.Written
	}
	tmp := m.markFile() + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d %d\n", n, t.UnixNano())), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.markFile())
}

type journalLine struct {
	Path  string `json:"p"`
	Entry Entry  `json:"e"`
}

func (m *Manifest) journal(lines []journalLine) {
	f, err := os.OpenFile(m.journalFile(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		m.lastErr = err
		return
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, l := range lines {
		_ = enc.Encode(l)
	}
	if err := errors.Join(w.Flush(), syscall.Fsync(int(f.Fd()))); err != nil {
		m.lastErr = err
	}
}

func (m *Manifest) replayJournal() error {
	f, err := os.Open(m.journalFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var l journalLine
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.Path == "" {
			continue // a line cut short by a crash
		}
		m.entries[l.Path] = l.Entry
		m.changeNo++
		m.pending[l.Path] = m.changeNo
	}
	return nil
}

// rewriteJournal keeps only changes not yet in Drive. Call with mu held.
func (m *Manifest) rewriteJournal() {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	paths := make([]string, 0, len(m.pending))
	for p := range m.pending {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		_ = enc.Encode(journalLine{Path: p, Entry: m.entries[p]})
	}
	tmp := m.journalFile() + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err == nil {
		_ = os.Rename(tmp, m.journalFile())
	}
}

// ---- changes (gate.Tracker) ---------------------------------------------

func nonceOf(header []byte) (string, bool) {
	if len(header) != HeaderSize || !bytes.Equal(header[:len(magic)], magic) {
		return "", false
	}
	return base64.StdEncoding.EncodeToString(header[len(magic):]), true
}

// set changes entries and remembers them. Call with mu held.
func (m *Manifest) set(changes map[string]Entry) {
	lines := make([]journalLine, 0, len(changes))
	for p, e := range changes {
		m.entries[p] = e
		m.changeNo++
		m.pending[p] = m.changeNo
		delete(m.problems, p)
		lines = append(lines, journalLine{Path: p, Entry: e})
	}
	m.journal(lines)
	m.signal()
}

func (m *Manifest) signal() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Intent records an upload whose header has been sent.
func (m *Manifest) Intent(remote string, header []byte, size int64) {
	n, ok := nonceOf(header)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e := Entry{Nonce: n, Size: -1}
	if old, ok := m.entries[remote]; ok && !old.Del && old.Nonce != n {
		e.Prev = old.Nonce
	}
	m.set(map[string]Entry{remote: e})
}

// Commit records a finished upload.
func (m *Manifest) Commit(remote string, header []byte, size int64) {
	n, ok := nonceOf(header)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.set(map[string]Entry{remote: {Nonce: n, Size: size}})
}

// Abort records an upload that failed: the earlier version is still there.
func (m *Manifest) Abort(remote string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[remote]
	if !ok {
		return
	}
	if e.Prev != "" {
		m.set(map[string]Entry{remote: {Nonce: e.Prev, Size: -1}})
	} else if e.Size == -1 {
		// A new file that never arrived.
		m.set(map[string]Entry{remote: {Nonce: e.Nonce, Size: -1, Del: true}})
	}
}

// Moved records a rename.
func (m *Manifest) Moved(src, dst string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[src]
	if !ok {
		return
	}
	d := e
	d.Del = false
	e.Del = true
	m.set(map[string]Entry{dst: d, src: e})
}

// Copied records a copy made in Drive (the same encrypted bytes).
func (m *Manifest) Copied(src, dst string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[src]; ok {
		e.Del = false
		m.set(map[string]Entry{dst: e})
	}
}

func under(p, dir string) bool {
	return dir == "" || strings.HasPrefix(p, dir+"/")
}

// DirMoved records a folder rename.
func (m *Manifest) DirMoved(src, dst string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := map[string]Entry{}
	for p, e := range m.entries {
		if e.Del || !under(p, src) {
			continue
		}
		d := e
		ch[dst+strings.TrimPrefix(p, src)] = d
		e.Del = true
		ch[p] = e
	}
	if len(ch) > 0 {
		m.set(ch)
	}
}

// Removed records a delete.
func (m *Manifest) Removed(remote string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[remote]; ok && !e.Del {
		e.Del = true
		m.set(map[string]Entry{remote: e})
	}
}

// Purged records a folder deleted with everything in it.
func (m *Manifest) Purged(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := map[string]Entry{}
	for p, e := range m.entries {
		if !e.Del && under(p, dir) {
			e.Del = true
			ch[p] = e
		}
	}
	if len(ch) > 0 {
		m.set(ch)
	}
}

// consumed is the nonce a deleted file's entry gets once it has been
// restored or removed for good. No real nonce looks like it.
const consumed = "consumed"

// checkTrashed says whether header and size are those of the file a delete
// kept under the key from. Call with mu held. Only an upload that was
// still on its way when the file was deleted may show its older nonce.
func (m *Manifest) checkTrashed(from string, header []byte, size int64) (string, error) {
	n, ok := nonceOf(header)
	if !ok {
		return "", ErrChanged
	}
	e, have := m.entries[from]
	switch {
	case have && e.Nonce == n || have && e.Size == -1 && e.Prev != "" && e.Prev == n:
		if e.Size >= 0 && size >= 0 && e.Size != size {
			return "", ErrChanged
		}
	case have || m.complete:
		// Not the file that was deleted, one the list never knew, or
		// one that was already restored or removed.
		return "", ErrChanged
	}
	return n, nil
}

// CheckTrashed checks a file in Recently Deleted against the signed list,
// without changing it.
func (m *Manifest) CheckTrashed(from string, header []byte, size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.checkTrashed(from, header, size)
	return err
}

// Restored records a file coming back from Recently Deleted. The delete
// kept its entry under the key from (see Moved and Removed); the file has
// to be the one that entry describes. The entry is used up: the same
// deleted file can't be restored again.
func (m *Manifest) Restored(from, to string, header []byte, size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, err := m.checkTrashed(from, header, size)
	if err != nil {
		return err
	}
	m.set(map[string]Entry{to: {Nonce: n, Size: size}, from: {Nonce: consumed, Size: 0, Del: true}})
	return nil
}

// Discarded uses up the entries of a deleted file or folder kept under
// the key dir, after it was removed for good or restored.
func (m *Manifest) Discarded(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := map[string]Entry{}
	for p, e := range m.entries {
		if (p == dir || under(p, dir)) && e.Nonce != consumed {
			ch[p] = Entry{Nonce: consumed, Size: 0, Del: true}
		}
	}
	if len(ch) > 0 {
		m.set(ch)
	}
}

// CheckOpen checks a download's header against the manifest.
func (m *Manifest) CheckOpen(ctx context.Context, remote string, header []byte, size int64) error {
	n, ok := nonceOf(header)
	if !ok {
		return m.fail(remote, "changed")
	}
	asked := m.opt.now()
	if verdict := m.verdict(remote, n, size); verdict == "" {
		return nil
	}
	// Another Mac may have changed it a moment ago: read the manifest again
	// before calling it a problem. Not more than every few seconds, so wait
	// for that rather than refuse the file on old knowledge.
	if err := m.reloadSince(ctx, asked); err != nil {
		if errors.Is(err, ErrTampered) {
			m.setProblem(remote, "changed")
			return err
		}
		// Drive can't be reached: don't let the file through unchecked.
		return fmt.Errorf("couldn't check this file against Google Drive: %w", err)
	}
	if verdict := m.verdict(remote, n, size); verdict != "" {
		return m.fail(remote, verdict)
	}
	return nil
}

// verdict is "" when the header is what the manifest expects.
func (m *Manifest) verdict(remote, n string, size int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[remote]
	if !ok {
		if m.complete {
			return "unknown"
		}
		// Files from before this Mac kept a manifest are trusted the first
		// time they are seen.
		m.set(map[string]Entry{remote: {Nonce: n, Size: size}})
		return ""
	}
	switch {
	case e.Nonce == n:
		if e.Size >= 0 && size >= 0 && e.Size != size {
			return "changed"
		}
		if e.Size < 0 && size >= 0 {
			e.Size = size
			e.Prev = ""
			m.set(map[string]Entry{remote: e})
		}
		return ""
	case e.Prev != "" && e.Prev == n:
		return ""
	}
	return "changed"
}

func (m *Manifest) fail(remote, kind string) error {
	m.setProblem(remote, kind)
	return ErrChanged
}

func (m *Manifest) setProblem(remote, kind string) {
	m.mu.Lock()
	m.problems[remote] = kind
	m.mu.Unlock()
}

// Problems returns the files that failed a check, sorted by path.
func (m *Manifest) Problems() []Problem {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Problem, 0, len(m.problems))
	for p, k := range m.problems {
		out = append(out, Problem{Remote: p, Kind: k})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Remote < out[j].Remote })
	return out
}

// Complete reports whether every file is in the manifest.
func (m *Manifest) Complete() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.complete
}

// Pending is the number of changes not yet written to Drive.
func (m *Manifest) Pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending)
}

// LastError is the last error writing the manifest, if any.
func (m *Manifest) LastError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastErr
}

// ---- writing --------------------------------------------------------------

func shardOf(p string) int {
	h := fnv.New32a()
	h.Write([]byte(p))
	return int(h.Sum32() % numShards)
}

func encodeShard(es map[string]Entry) ([]byte, string, error) {
	raw, err := json.Marshal(es) // map keys are sorted, so this is stable
	if err != nil {
		return nil, "", err
	}
	var b bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if _, err := zw.Write(raw); err != nil {
		return nil, "", err
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b.Bytes())
	return b.Bytes(), shardPre + hex.EncodeToString(sum[:]) + shardExt, nil
}

func (m *Manifest) writeIndex(ctx context.Context, ix *index) error {
	ix.MAC = ix.mac(m.opt.Key)
	b, err := json.MarshalIndent(ix, "", "  ")
	if err != nil {
		return err
	}
	return m.opt.Store.Put(ctx, indexName, b)
}

// Flush writes changes to the store.
func (m *Manifest) Flush(ctx context.Context) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	var err error
	for range 4 {
		var again bool
		again, err = m.flushOnce(ctx)
		if !again {
			break
		}
	}
	m.setErr(err)
	return err
}

// flushOnce returns again=true when another Mac wrote in the meantime.
func (m *Manifest) flushOnce(ctx context.Context) (again bool, err error) {
	// Pick up what other Macs wrote first.
	if err := m.reload(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	if len(m.pending) == 0 && !m.completeDirty && m.seq > 0 {
		m.mu.Unlock()
		return false, nil
	}
	wroteComplete := m.complete
	base := m.seq
	newSeq := max(m.seq, m.mark()) + 1
	taken := map[string]uint64{}
	dirty := map[int]bool{}
	for p, c := range m.pending {
		taken[p] = c
		dirty[shardOf(p)] = true
	}
	shardEntries := map[int]map[string]Entry{}
	for p, e := range m.entries {
		i := shardOf(p)
		if !dirty[i] {
			continue
		}
		if _, ok := taken[p]; ok {
			e.Gen = newSeq
		}
		if shardEntries[i] == nil {
			shardEntries[i] = map[string]Entry{}
		}
		shardEntries[i][p] = e
	}
	ix := &index{Format: format, VaultID: m.opt.VaultID, Seq: newSeq, Complete: m.complete, Writer: m.opt.Writer, Written: m.opt.now().UTC(), Shards: m.shards}
	if !ix.Written.After(m.lastWritten()) {
		ix.Written = m.lastWritten().Add(time.Millisecond)
	}
	m.mu.Unlock()

	// Upload the changed shards side by side: deleting a big folder
	// touches all 16, and one after another that kept lock and quit
	// waiting for half a minute.
	var (
		wg     sync.WaitGroup
		putErr error
		putMu  sync.Mutex
		sem    = make(chan struct{}, shardReaders)
	)
	for i := range dirty {
		b, name, err := encodeShard(shardEntries[i])
		if err != nil {
			wg.Wait()
			return false, err
		}
		if name != ix.Shards[i] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := m.opt.Store.Put(ctx, name, b); err != nil {
					putMu.Lock()
					if putErr == nil {
						putErr = err
					}
					putMu.Unlock()
				}
			}()
		}
		ix.Shards[i] = name
	}
	wg.Wait()
	if putErr != nil {
		return false, putErr
	}
	// If another Mac wrote while the shards went up, merge again.
	if cur, err := m.readIndex(ctx); err == nil && cur.Seq != base {
		return true, nil
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if err := m.writeIndex(ctx, ix); err != nil {
		return false, err
	}
	m.mu.Lock()
	for p, c := range taken {
		e := m.entries[p]
		e.Gen = newSeq
		m.entries[p] = e
		if m.pending[p] == c {
			delete(m.pending, p)
		}
		m.inflight[p] = newSeq
	}
	m.seq, m.shards = newSeq, ix.Shards
	if wroteComplete || !m.complete {
		m.completeDirty = false
	}
	m.rewriteJournal()
	m.mu.Unlock()
	return false, m.setMark(ix)
}

func (m *Manifest) lastWritten() time.Time {
	_, t := m.markFull()
	return t
}

func (m *Manifest) setErr(err error) {
	m.mu.Lock()
	m.lastErr = err
	m.mu.Unlock()
}

// Flushed is true when nothing is waiting to be written.
func (m *Manifest) Flushed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pending) == 0 && !m.completeDirty
}

// SetComplete marks the manifest as holding every file.
func (m *Manifest) SetComplete() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.complete {
		m.complete = true
		m.completeDirty = true
		m.signal()
	}
}

// CollectGarbage deletes shard files no index has pointed to for a while.
func (m *Manifest) CollectGarbage(ctx context.Context, olderThan time.Duration) error {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	items, err := m.opt.Store.List(ctx)
	if err != nil {
		return err
	}
	ix, err := m.readIndex(ctx)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, s := range ix.Shards {
		keep[s] = true
	}
	for _, it := range items {
		if validShardName(it.Name) && !keep[it.Name] && m.opt.now().Sub(it.ModTime) > olderThan {
			_ = m.opt.Store.Delete(ctx, it.Name)
		}
	}
	return nil
}

// Run writes changes in the background until Close.
func (m *Manifest) Run() {
	m.mu.Lock()
	if m.stop != nil {
		m.mu.Unlock()
		return
	}
	m.stop, m.done = make(chan struct{}), make(chan struct{})
	stop, done := m.stop, m.done
	m.mu.Unlock()
	go func() {
		defer close(done)
		backoff := time.Second
		written := time.Time{}
		gc := time.NewTicker(time.Hour)
		defer gc.Stop()
		for {
			select {
			case <-stop:
				return
			case <-gc.C:
				_ = m.CollectGarbage(context.Background(), time.Hour)
				continue
			case <-m.kick:
			}
			// Let a burst of changes collect first. A write is up to 17
			// files, so while thousands of files upload it is done once a
			// minute; the journal on this Mac keeps the changes until then.
			wait := time.Second
			every := flushEvery
			if m.Pending() < 50 {
				every /= 4 // a few edits: other Macs want them soon
			}
			if since := time.Since(written); since < every {
				wait = max(wait, every-since)
			}
			select {
			case <-stop:
				return
			case <-time.After(wait):
			}
			written = time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			err := m.Flush(ctx)
			cancel()
			if err != nil && !errors.Is(err, ErrTampered) {
				select {
				case <-stop:
					return
				case <-time.After(backoff):
				}
				backoff = min(backoff*2, time.Minute)
				m.signal()
				continue
			}
			backoff = time.Second
		}
	}()
}

// Close stops the background writer and writes what is left.
func (m *Manifest) Close(timeout time.Duration) error {
	m.mu.Lock()
	stop, done := m.stop, m.done
	m.stop = nil
	m.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	if m.Pending() == 0 && !m.completeDirtyNow() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return m.Flush(ctx)
}

func (m *Manifest) completeDirtyNow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.completeDirty || m.seq == 0
}

// NewWriterID makes a random name for this Mac.
func NewWriterID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Lister lists every encrypted file in Drive with its size.
type Lister func(ctx context.Context, fn func(remote string, size int64) error) error

// Opener reads the first HeaderSize bytes of an encrypted file.
type Opener func(ctx context.Context, remote string) ([]byte, error)

// Adopt fills in files the manifest doesn't list yet by reading their
// headers, then marks the manifest complete. It is for drives that were
// set up before the manifest existed, and after Reset.
func (m *Manifest) Adopt(ctx context.Context, list Lister, open Opener) error {
	if m.Complete() {
		return nil
	}
	type job struct {
		remote string
		size   int64
	}
	var todo []job
	err := list(ctx, func(remote string, size int64) error {
		m.mu.Lock()
		_, ok := m.entries[remote]
		m.mu.Unlock()
		if !ok {
			todo = append(todo, job{remote, size})
		}
		return nil
	})
	if err != nil {
		return err
	}
	jobs := make(chan job)
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				h, err := open(ctx, j.remote)
				if err != nil {
					select {
					case errs <- err:
					default:
					}
					continue
				}
				n, ok := nonceOf(h)
				if !ok {
					m.setProblem(j.remote, "changed")
					continue
				}
				m.mu.Lock()
				if _, ok := m.entries[j.remote]; !ok {
					m.set(map[string]Entry{j.remote: {Nonce: n, Size: j.size}})
				}
				m.mu.Unlock()
			}
		}()
	}
	for _, j := range todo {
		select {
		case jobs <- j:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.SetComplete()
	return nil
}

// Verify compares the cloud's file list with the manifest. What doesn't fit
// is looked at a second time after Options.Recheck, with the manifest read
// again: the files of another Mac arrive before its manifest does, and a
// warning about tampering must not be about that.
func (m *Manifest) Verify(ctx context.Context, list Lister) error {
	odd, err := m.odd(ctx, list)
	if err != nil {
		return err
	}
	if len(odd) > 0 && m.opt.Recheck > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(m.opt.Recheck):
		}
		if err := m.Reload(ctx); err != nil {
			return err
		}
		still, err := m.odd(ctx, list)
		if err != nil {
			return err
		}
		for p := range odd {
			if still[p] == "" {
				delete(odd, p)
			}
		}
	}
	for p, kind := range odd {
		m.setProblem(p, kind)
	}
	return nil
}

// odd lists what differs between the cloud and the manifest right now.
func (m *Manifest) odd(ctx context.Context, list Lister) (map[string]string, error) {
	odd, seen := map[string]string{}, map[string]bool{}
	err := list(ctx, func(remote string, size int64) error {
		seen[remote] = true
		m.mu.Lock()
		e, ok := m.entries[remote]
		complete := m.complete
		m.mu.Unlock()
		switch {
		case !ok && complete:
			odd[remote] = "unknown"
		case ok && !e.Del && e.Prev == "" && e.Size >= 0 && size >= 0 && e.Size != size:
			odd[remote] = "changed"
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for p, e := range m.entries {
		if !e.Del && !seen[p] {
			if _, mine := m.pending[p]; mine && e.Prev != "" || e.Size == -1 {
				continue // an upload still on its way
			}
			odd[p] = "missing"
		}
	}
	return odd, nil
}
