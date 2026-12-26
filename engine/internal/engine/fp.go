package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/integrity"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
)

// File Provider support: the item store and /fp/* API the Finder
// extension uses.

// How often other Macs' changes are looked for, and how often the whole
// drive is listed again as a safety net.
var (
	fpPoll = 30 * time.Second
	fpFull = time.Hour
)

func (e *Engine) itemsFile(vaultID string) string {
	return filepath.Join(e.cfg.SupportDir, "items-"+vaultID+".db")
}

// startFP opens the item store for the connected drive and starts
// following changes.
func (e *Engine) startFP(vf *vault.File, st *storage.Stack) error {
	if err := os.MkdirAll(e.cfg.SupportDir, 0o700); err != nil {
		return err
	}
	s, err := fp.OpenStore(e.itemsFile(vf.VaultID))
	if err != nil {
		return err
	}
	t := fp.NewTree(s, st.VFS)
	host, _ := os.Hostname()
	host = strings.TrimSuffix(strings.TrimSuffix(host, ".local"), ".lan")
	opt := fp.Options{HostName: host, Room: e.room}
	e.mu.Lock()
	up := e.up
	supportsTrash := e.backend != nil && e.backend.Provider().Capabilities().RecentlyDeleted && !e.cfg.isLocal()
	e.mu.Unlock()
	if supportsTrash {
		opt.Bin = engineBin{e}
		// A bin kept in the person's own storage makes its IDs when it
		// is deleted into.
		opt.SyncBinAfterTrash = st.Trash != nil
	}
	if up != nil {
		opt.Queue, opt.Hold, opt.HasSame, opt.HandoffDir = up.q, up.hold, st.HasSame, e.cfg.HandoffDir
		opt.NameFits = st.NameFits
		opt.Plain, opt.Exposed, opt.Stayed = st.Plain, e.exposed, e.stayed
		opt.ReadOnly = inBackup
		opt.KeepOld = st.Trash != nil && e.backendIs(storage.Cloudflare, storage.Backblaze)
		opt.Fixed = func(p string) bool { return p == storage.PlainFolder && st.Plain(p) }
	}
	t.SetOptions(opt)
	if up != nil {
		up.setTree(t)
		up.reconcile(t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.fpStore, e.fpTree, e.fpCancel = s, t, cancel
	e.mu.Unlock()
	go e.shareLoop(ctx.Done()) // remove expired share copies
	go e.trashLoop(ctx, st)    // empty the bin after 30 days
	go func() {
		if err := t.SyncAll(ctx); err != nil && ctx.Err() == nil {
			e.setErr(errors.New("couldn't list the drive: " + err.Error()))
		}
		_ = t.SyncBin(ctx)
		e.migratePins(ctx, t, vf.VaultID)
		t.Watch(ctx, fpPoll, fpFull, func(err error) { e.setErr(errors.New("couldn't check for changes: " + err.Error())) })
	}()
	return nil
}

func (c Config) isLocal() bool { return c.LocalDir != "" }

// stopFP stops following changes and closes the item store.
func (e *Engine) stopFP() {
	e.mu.Lock()
	s, cancel, up := e.fpStore, e.fpCancel, e.up
	e.fpStore, e.fpTree, e.fpCancel = nil, nil, nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if up != nil {
		up.setTree(nil)
	}
	if s != nil {
		_ = s.Close()
	}
}

func (e *Engine) fpTreeOrErr() (*fp.Tree, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend == nil {
		return nil, ErrNotSignedIn
	}
	if e.fpTree == nil {
		return nil, ErrNotConnected
	}
	return e.fpTree, nil
}

// fpResync lists again the folders holding paths the app changed through
// the control API (Files tab, versions, Recently Deleted), so Finder sees
// the change at once instead of at the next poll.
func (e *Engine) fpResync(paths ...string) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return
	}
	var ids []string
	for _, p := range paths {
		dir := path.Dir(clean(p))
		if dir == "." {
			dir = ""
		}
		if r, err := t.S.ByPath(dir); err == nil {
			ids = append(ids, r.ID)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if root, err := t.V.Root(); err == nil {
			for _, p := range paths {
				root.ForgetPath(clean(p), 0)
			}
		}
		_ = t.SyncIDs(ctx, ids...)
	}()
}

// fpResyncAll lists the whole drive again, after a restore from Recently
// Deleted put something back wherever it was.
func (e *Engine) fpResyncAll() {
	e.allSync.run(func() {
		t, err := e.fpTreeOrErr()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		_ = t.SyncAll(ctx)
	})
}

// fpSyncBin refreshes Finder's Trash after a change to Recently Deleted.
func (e *Engine) fpSyncBin() {
	e.binSync.run(func() {
		t, err := e.fpTreeOrErr()
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = t.SyncBin(ctx)
	})
}

// room refuses a write Google Drive has no space for. The account's
// usage is as of sign-in or the last refresh, so it's a first check;
// Drive's own refusal still stops the upload.
func (e *Engine) room(n int64) error {
	e.mu.Lock()
	a, b, stack, up := e.account, e.backend, e.stack, e.up
	e.mu.Unlock()
	if b != nil && b.R2 != nil && stack != nil &&
		(n > r2.MaxObjectSize || stack.Cipher.EncryptedSize(n) > r2.MaxObjectSize) {
		return r2.ErrObjectTooLarge
	}
	if a == nil || a.LimitBytes <= 0 {
		return nil
	}
	if up != nil {
		_, coming := up.q.Totals()
		n += coming
	}
	if a.UsageBytes+n > a.LimitBytes {
		return fp.ErrNoRoom
	}
	return nil
}

// engineBin is the Drive bin as Finder's Trash sees it.
type engineBin struct{ e *Engine }

func (b engineBin) Entries(ctx context.Context) ([]fp.BinEntry, error) {
	items, err := b.e.Trash(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fp.BinEntry, 0, len(items))
	for _, it := range items {
		out = append(out, fp.BinEntry{DriveID: it.ID, Name: it.Name, Dir: it.IsDir, Size: it.Size, Trashed: it.DeletedAt, Origin: it.origin})
	}
	return out, nil
}

// OpenBin reads a file in the Drive bin and decrypts it.
func (b engineBin) OpenBin(ctx context.Context, id string) (io.ReadCloser, error) {
	st, err := b.e.stackOrErr()
	if err != nil {
		return nil, err
	}
	_, ops, _, err := b.e.session()
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(id, queuedBin) {
		if q := b.e.queue(); q != nil {
			for _, f := range q.Bin() {
				if queuedBin+f.ID == id {
					return os.Open(q.File(f))
				}
			}
		}
		return nil, os.ErrNotExist
	}
	if st.Trash != nil {
		return st.Trash.OpenPlain(ctx, id)
	}
	rc, err := ops.Download(ctx, id)
	if err != nil || b.e.plainInTrash(id) {
		return rc, err
	}
	return st.Cipher.DecryptData(rc)
}

// known makes sure id is one the bin listing showed, listing the bin
// again only when it isn't. Emptying Finder's Trash asks about every item
// in turn; listing the whole bin for each made that n listings of n.
func (b engineBin) known(ctx context.Context, id string) error {
	if b.e.listedInTrash(id) == nil {
		return nil
	}
	_, err := b.e.Trash(ctx)
	return err
}

func (b engineBin) Restore(ctx context.Context, id string) error {
	if err := b.known(ctx, id); err != nil {
		return err
	}
	return b.e.restoreDeleted(ctx, id)
}

// RestoredPath says where a restored item went (see fp.BinPlacer).
func (b engineBin) RestoredPath(id string) (string, bool) {
	b.e.mu.Lock()
	defer b.e.mu.Unlock()
	p, ok := b.e.restoredTo[id]
	return p, ok
}

func (b engineBin) DeleteForever(ctx context.Context, id string) error {
	if err := b.known(ctx, id); err != nil {
		return err
	}
	return b.e.DeleteForever(ctx, id)
}

// classifyFP maps engine errors for the extension.
func classifyFP(err error) (int, string) {
	switch {
	case errors.Is(err, ErrNotSignedIn):
		return http.StatusUnauthorized, "notAuthenticated"
	case errors.Is(err, ErrNotConnected):
		return http.StatusServiceUnavailable, "notConnected"
	case errors.Is(err, integrity.ErrTampered), errors.Is(err, integrity.ErrChanged):
		return http.StatusUnprocessableEntity, "integrity"
	}
	return 0, ""
}

// Endpoint is what the extension reads to find the engine.
type Endpoint struct {
	Port      int    `json:"port"`
	Token     string `json:"token"`
	EngineGen string `json:"engineGen"`
}

// WriteEndpoint saves fp-endpoint.json (owner-only) in the support
// folder. It is written to a temporary file first so the extension never
// reads half of it.
func WriteEndpoint(supportDir string, ep Endpoint) error {
	if err := os.MkdirAll(supportDir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(supportDir, ".fp-endpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(supportDir, "fp-endpoint.json"))
}

// RemoveEndpoint deletes fp-endpoint.json when the engine stops, so the
// extension reports the drive as unreachable instead of trying a dead
// port. It only deletes the file if it is still this engine's: when the
// app restarts, the old engine often stops after the new one wrote its
// endpoint, and deleting that left Finder unable to reach the engine (new
// files dropped in Finder never uploaded).
func RemoveEndpoint(supportDir string, mine Endpoint) {
	p := filepath.Join(supportDir, "fp-endpoint.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var cur Endpoint
	if json.Unmarshal(b, &cur) != nil || cur.Port != mine.Port || cur.EngineGen != mine.EngineGen {
		return
	}
	_ = os.Remove(p)
}

// trashEvery is how often Recently Deleted is checked for items older than
// 30 days (and once when the drive connects). Tests shorten it.
var trashEvery = 4 * time.Hour

// trashLoop removes Recently Deleted items after 30 days, for storage that
// keeps the bin itself (Google Drive empties its own).
func (e *Engine) trashLoop(ctx context.Context, st *storage.Stack) {
	if st.Trash == nil {
		return
	}
	e.mu.Lock()
	now := e.trashNow
	e.mu.Unlock()
	if now != nil {
		st.Trash.SetClock(now)
	}
	tick := time.NewTicker(trashEvery)
	defer tick.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		n, err := st.Trash.PurgeExpired(pctx)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("recently deleted: couldn't remove old items: %v", err)
		}
		if n > 0 {
			e.fpSyncBin()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
