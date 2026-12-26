package engine

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/share"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/object"
)

// ShareBase is the page that opens share links. The part after # (Drive
// file ID, share ID and half of the key) never reaches any server. SEALDRIVE_SHARE_BASE
// overrides it (for testing against another host).
var ShareBase = func() string {
	if v := os.Getenv("SEALDRIVE_SHARE_BASE"); v != "" {
		return v
	}
	return "https://actuallyopenmount.space/s"
}()

// shareFolder holds the share copies, next to the encrypted data in the
// Sealdrive folder of My Drive.
const shareFolder = "shares"

// How far along a share link is.
//
//	preparing  the link exists and is on its way to the clipboard, but the
//	           copy is still being encrypted and uploaded; opening it
//	           shows "not found" until then
//	ready      the copy is uploaded and public; the link works
//	failed     it couldn't be made; the half-made copy was removed and the
//	           link will never work
//
// A share goes preparing -> ready or preparing -> failed, and never back.
// Links stored before states existed have none and count as ready.
const (
	SharePreparing = "preparing"
	ShareReady     = "ready"
	ShareFailed    = "failed"
)

// failedKeep is how long a failed share stays listed, so the app can say
// what went wrong, before it is dropped like an expired one.
const failedKeep = time.Hour

// ShareInfo is one share link.
type ShareInfo struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Name    string    `json:"name"` // what the recipient sees; "<folder>.zip" for a folder
	Size    int64     `json:"size"` // 0 for a folder until it is ready (then the zip's size)
	Dir     bool      `json:"dir,omitempty"`
	DriveID string    `json:"driveID"`
	URL     string    `json:"url"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires"`
	State   string    `json:"state"`
	Error   string    `json:"error,omitempty"`
	// Escrow is true when the link carries only half of the key (v2) and
	// the expiry service holds the other half, so the link stops working at
	// its time even with this Mac off. False for links that carry the whole
	// key: made before the service existed, or while it couldn't be reached.
	Escrow bool `json:"escrow"`
	// RevokeToken turns the service's entry off. It never leaves this Mac
	// (Shares() blanks it); the service keeps only its hash.
	RevokeToken string `json:"revokeToken,omitempty"`
}

// sharesMu guards the shares file and shareJobs.
var sharesMu sync.Mutex

func (e *Engine) sharesFile() (string, error) {
	e.mu.Lock()
	vf := e.vf
	e.mu.Unlock()
	if vf == nil {
		return "", ErrNoVault
	}
	return filepath.Join(e.cfg.SupportDir, "shares-"+vf.VaultID+".json"), nil
}

// loadShares reads the shares file. Call with sharesMu held.
func (e *Engine) loadShares() ([]ShareInfo, error) {
	p, err := e.sharesFile()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ShareInfo
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].State == "" {
			out[i].State = ShareReady
		}
	}
	return out, nil
}

// saveShares writes the shares file. Call with sharesMu held.
func (e *Engine) saveShares(list []ShareInfo) error {
	p, err := e.sharesFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(e.cfg.SupportDir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(list, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// updateShare changes one share in the file. It reports false when the
// share is gone (revoked).
func (e *Engine) updateShare(id string, change func(*ShareInfo)) (bool, error) {
	sharesMu.Lock()
	defer sharesMu.Unlock()
	list, err := e.loadShares()
	if err != nil {
		return false, err
	}
	for i := range list {
		if list[i].ID == id {
			change(&list[i])
			return true, e.saveShares(list)
		}
	}
	return false, nil
}

// Share makes an expiring share link for the file or folder at p and
// returns at once.
//
// The link is built before anything is uploaded: Drive reserves the ID of
// the copy first (files.generateIds), and the link is that ID plus the
// key. The share is saved as "preparing" and the copy is encrypted,
// uploaded and made public in the background (prepareShare). The key in
// the link opens only this one copy, never the rest of the drive.
//
// The link carries only half of the key (A); the expiry service holds the
// other half (B = key xor A) until the link's time is up. If the service
// can't be reached no link is made (ErrLinkService). Older links that
// carry the whole key still open and can still be turned off.
func (e *Engine) Share(ctx context.Context, p string, ttl time.Duration) (*ShareInfo, error) {
	if ttl <= 0 || ttl > 90*24*time.Hour {
		return nil, errors.New("a share link can last from a few minutes up to 90 days")
	}
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	b, ops, _, err := e.session()
	if err != nil {
		return nil, err
	}
	if !b.Provider().Capabilities().ShareLinks {
		return nil, badRequest{errors.New("share links are available with Google Drive")}
	}
	p = clean(p)
	if p == "" {
		return nil, errors.New("the whole drive can't be shared; pick a folder or a file")
	}
	n, err := e.drive(st).Stat(p)
	if err != nil {
		return nil, err
	}
	name, size, dir := path.Base(p), n.Size, n.Dir
	if dir {
		name, size = name+".zip", 0 // the zip's size is known only after it is made
	}
	key, err := share.NewKey()
	if err != nil {
		return nil, err
	}
	var rid [16]byte
	if _, err := rand.Read(rid[:]); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(rid[:])
	// Two independent round trips: Drive reserves the copy's ID while the
	// expiry service takes its half of the key. Side by side, so Copy
	// Link in Finder waits for the slower one, not both.
	type escrow struct {
		a   *[share.KeySize]byte
		tok string
		err error
	}
	now := time.Now().UTC()
	expires := now.Add(ttl)
	reg := make(chan escrow, 1)
	go func() {
		a, bHalf, err := share.Split(key)
		var tok string
		if err == nil {
			tok, err = registerHalf(ctx, id, bHalf, expires)
		}
		reg <- escrow{a, tok, err}
	}()
	driveID := id // the local test backend keeps copies by this name
	if !b.IsLocal() {
		if driveID, err = ops.ReserveID(ctx); err != nil {
			if r := <-reg; r.err == nil {
				_ = revokeHalf(ctx, ShareInfo{ID: id, Escrow: true, RevokeToken: r.tok})
			}
			return nil, fmt.Errorf("reserve the share link: %w", err)
		}
	}
	// Every link expires on the server: the link holds half the key and
	// the service the other half. Without the service there is no link.
	// Nothing has been uploaded or recorded yet (a reserved ID costs
	// nothing), so there is nothing to undo.
	r := <-reg
	if r.err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Printf("share: the link service refused or didn't answer: %v", r.err)
		return nil, ErrLinkService
	}
	s := ShareInfo{
		ID: id, Path: p, Name: name, Size: size, Dir: dir, DriveID: driveID,
		URL:     ShareBase + "#" + driveID + "." + id + "." + base64.RawURLEncoding.EncodeToString(r.a[:]),
		Created: now, Expires: expires, State: SharePreparing,
		Escrow: true, RevokeToken: r.tok,
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	sharesMu.Lock()
	list, err := e.loadShares()
	if err == nil {
		err = e.saveShares(append(list, s))
	}
	if err != nil {
		sharesMu.Unlock()
		cancel()
		if s.Escrow {
			_ = revokeHalf(ctx, s) // nobody gets this link, so don't leave its half there
		}
		return nil, err
	}
	if e.shareJobs == nil {
		e.shareJobs = map[string]context.CancelFunc{}
	}
	e.shareJobs[id] = cancel
	sharesMu.Unlock()

	go e.prepareShare(jobCtx, s, key)
	out := s
	out.RevokeToken = "" // the caller (the app) never needs it
	return &out, nil
}

// prepareShare makes the copy behind a share: encrypts it, uploads it
// under the reserved ID and makes it public, then marks the share ready.
// On any failure the half-made copy is removed and the share is marked
// failed.
func (e *Engine) prepareShare(ctx context.Context, s ShareInfo, key *[share.KeySize]byte) {
	defer func() {
		sharesMu.Lock()
		if cancel := e.shareJobs[s.ID]; cancel != nil {
			cancel()
		}
		delete(e.shareJobs, s.ID)
		sharesMu.Unlock()
	}()
	if e.shareHold != nil {
		e.shareHold(s.ID) // tests
	}
	size, err := e.buildShareCopy(ctx, s, key)
	if err != nil {
		e.discardShareCopy(s) // not ctx: it may be the reason we failed
		e.revokeShareHalf(s)
		msg := err.Error()
		if errors.Is(err, context.Canceled) {
			msg = "The link was turned off before it was ready."
		}
		_, _ = e.updateShare(s.ID, func(x *ShareInfo) {
			x.State, x.Error = ShareFailed, msg
			x.Expires = time.Now().UTC().Add(failedKeep)
		})
		return
	}
	ok, err := e.updateShare(s.ID, func(x *ShareInfo) {
		x.State, x.Error = ShareReady, ""
		if x.Dir {
			x.Size = size
		}
	})
	if err != nil || !ok {
		// Revoked while uploading (or the shares file is unwritable):
		// nobody can have the link, so don't leave a public copy.
		e.discardShareCopy(s)
		e.revokeShareHalf(s)
	}
}

// buildShareCopy encrypts the file or folder of s into its copy and
// uploads it. It returns how many plain bytes the copy holds.
func (e *Engine) buildShareCopy(ctx context.Context, s ShareInfo, key *[share.KeySize]byte) (int64, error) {
	st, err := e.stackOrErr()
	if err != nil {
		return 0, err
	}
	b, ops, _, err := e.session()
	if err != nil {
		return 0, err
	}
	top, err := b.Top(ctx)
	if err != nil {
		return 0, err
	}

	// Producer: the plain file, or a zip of the folder, sealed into the
	// share format and written into the pipe the upload reads from.
	pr, pw := io.Pipe()
	var plain int64
	go func() {
		var err error
		if s.Dir {
			plain, err = e.zipShare(ctx, e.drive(st), s, key, pw)
		} else {
			plain = s.Size
			err = e.sealFile(ctx, e.drive(st), s, key, pw)
		}
		pw.CloseWithError(err)
	}()

	var uerr error
	if b.IsLocal() {
		size := int64(-1)
		if !s.Dir {
			size = share.EncryptedSize(s.Name, s.Size)
		}
		info := object.NewStaticObjectInfo(shareFolder+"/"+s.ID+".sds", time.Now(), size, true, nil, top)
		_, uerr = top.Put(ctx, pr, info)
	} else {
		var folder string
		if folder, uerr = e.shareFolderID(ctx, top); uerr == nil {
			if uerr = ops.Upload(ctx, s.DriveID, s.ID+".sds", folder, pr); uerr != nil {
				e.forgetShareFolder() // it may be gone; look it up again next time
			}
		}
	}
	_ = pr.CloseWithError(uerr) // unblocks the producer if the upload stopped early
	if uerr != nil {
		return 0, fmt.Errorf("upload the share copy: %w", uerr)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !b.IsLocal() {
		if err := ops.Publish(ctx, s.DriveID); err != nil {
			return 0, fmt.Errorf("make the share copy viewable by link: %w", err)
		}
	}
	return plain, nil
}

// sealFile writes the share copy of one file to w.
func (e *Engine) sealFile(ctx context.Context, v *fp.Tree, s ShareInfo, key *[share.KeySize]byte, w io.Writer) error {
	h, _, err := v.Open(s.Path)
	if err != nil {
		return err
	}
	defer h.Close()
	return share.Encrypt(w, &ctxReader{ctx, h}, s.Name, s.Size, key)
}

// zipShare writes the share copy of a folder to w: a zip (stored, not
// compressed, so it is fast and size-for-size) of every file in it,
// sealed as a stream (SDSHARE3 with no size in its meta) because the length
// isn't known until it is done.
func (e *Engine) zipShare(ctx context.Context, v *fp.Tree, s ShareInfo, key *[share.KeySize]byte, w io.Writer) (int64, error) {
	sw, err := share.NewWriter(w, s.Name, -1, key)
	if err != nil {
		return 0, err
	}
	zw := zip.NewWriter(sw)
	if err := zipTree(ctx, v, zw, s.Path, path.Base(s.Path)+"/"); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if err := sw.Close(); err != nil {
		return 0, err
	}
	return sw.Size(), nil
}

// zipTree adds the folder at dir to zw under the name prefix.
func zipTree(ctx context.Context, v *fp.Tree, zw *zip.Writer, dir, prefix string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := v.Stat(dir)
	if err != nil {
		return err
	}
	if !n.Dir {
		return fmt.Errorf("%s is not a folder", dir)
	}
	kids, err := v.ReadDir(ctx, dir)
	if err != nil {
		return err
	}
	// The folder itself, so empty folders survive.
	if _, err := zw.CreateHeader(&zip.FileHeader{Name: prefix, Method: zip.Store, Modified: n.ModTime}); err != nil {
		return err
	}
	for _, k := range kids {
		p := path.Join(dir, k.Name)
		if k.Dir {
			if err := zipTree(ctx, v, zw, p, prefix+k.Name+"/"); err != nil {
				return err
			}
			continue
		}
		if err := zipFile(ctx, v, zw, p, prefix+k.Name, k.ModTime); err != nil {
			return err
		}
	}
	return nil
}

func zipFile(ctx context.Context, v *fp.Tree, zw *zip.Writer, p, name string, mod time.Time) error {
	h, _, err := v.Open(p)
	if err != nil {
		return err
	}
	defer h.Close()
	w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: mod})
	if err != nil {
		return err
	}
	_, err = io.Copy(w, &ctxReader{ctx, h})
	return err
}

// ctxReader stops a copy when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// shareFolderID returns the Drive ID of the shares folder, making the
// folder if needed. The ID is remembered while the drive is connected.
func (e *Engine) shareFolderID(ctx context.Context, top fs.Fs) (string, error) {
	e.shareDirMu.Lock()
	defer e.shareDirMu.Unlock()
	if e.shareDirID != "" {
		return e.shareDirID, nil
	}
	if err := top.Mkdir(ctx, shareFolder); err != nil {
		return "", err
	}
	entries, err := top.List(ctx, "")
	if err != nil {
		return "", err
	}
	for _, en := range entries {
		if d, ok := en.(fs.Directory); ok && d.Remote() == shareFolder {
			if ider, ok := en.(fs.IDer); ok && ider.ID() != "" {
				e.shareDirID = ider.ID()
				return e.shareDirID, nil
			}
		}
	}
	return "", errors.New("couldn't find the shares folder in Google Drive")
}

func (e *Engine) forgetShareFolder() {
	e.shareDirMu.Lock()
	e.shareDirID = ""
	e.shareDirMu.Unlock()
}

// cancelShareJobs stops copies still being made (the drive is going away).
func (e *Engine) cancelShareJobs() {
	sharesMu.Lock()
	defer sharesMu.Unlock()
	for _, cancel := range e.shareJobs {
		cancel()
	}
}

// discardShareCopy removes a share's copy, if it got as far as existing.
// Errors are ignored: a copy that can't be removed now is found again by
// the expiry pass, because the share stays listed.
func (e *Engine) discardShareCopy(s ShareInfo) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = e.removeShareCopy(ctx, s)
}

// revokeShareHalf turns off a share's entry in the expiry service, best
// effort and on its own short deadline (the caller's context may be the
// reason it is needed).
func (e *Engine) revokeShareHalf(s ShareInfo) {
	if !s.Escrow {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), keyAPITimeout)
	defer cancel()
	_ = revokeHalf(ctx, s)
}

// fpPath turns a Finder item ID into its path in the drive.
func (e *Engine) fpPath(id string) (string, error) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return "", err
	}
	return t.Path(id)
}

// Shares lists share links, newest first, including ones still being
// prepared and ones that failed. The stored URL holds the key, so it's
// returned only to the app over the token-protected API.
func (e *Engine) Shares() ([]ShareInfo, error) {
	sharesMu.Lock()
	defer sharesMu.Unlock()
	list, err := e.loadShares()
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created.After(list[j].Created) })
	for i := range list {
		list[i].RevokeToken = "" // stays on this Mac
	}
	if list == nil {
		list = []ShareInfo{}
	}
	return list, nil
}

// RevokeShare deletes a link's copy for good, so the link stops working.
// A copy still being prepared is stopped.
func (e *Engine) RevokeShare(ctx context.Context, id string) error {
	sharesMu.Lock()
	list, err := e.loadShares()
	if err != nil {
		sharesMu.Unlock()
		return err
	}
	var found *ShareInfo
	for i := range list {
		if list[i].ID == id {
			s := list[i]
			found = &s
		}
	}
	if found == nil {
		sharesMu.Unlock()
		return errors.New("that share link doesn't exist")
	}
	if cancel := e.shareJobs[id]; cancel != nil {
		cancel()
	}
	sharesMu.Unlock()

	// Switch the link off first: it is quick, and kills the link even if
	// removing the copy from Drive has to be retried.
	// The two don't depend on each other, so the copy's removal doesn't
	// wait behind a slow expiry service.
	revoked := make(chan struct{})
	go func() {
		defer close(revoked)
		_ = revokeHalf(ctx, *found)
	}()
	err = e.removeShareCopy(ctx, *found)
	<-revoked
	if err != nil {
		return err
	}
	_, err = e.dropShares(map[string]bool{id: true})
	return err
}

// dropShares removes shares from the file, and reports how many went.
func (e *Engine) dropShares(ids map[string]bool) (int, error) {
	sharesMu.Lock()
	defer sharesMu.Unlock()
	list, err := e.loadShares()
	if err != nil {
		return 0, err
	}
	keep := list[:0]
	for _, s := range list {
		if !ids[s.ID] {
			keep = append(keep, s)
		}
	}
	n := len(list) - len(keep)
	if n == 0 {
		return 0, nil
	}
	return n, e.saveShares(keep)
}

func (e *Engine) removeShareCopy(ctx context.Context, s ShareInfo) error {
	b, ops, _, err := e.session()
	if err != nil {
		return err
	}
	if s.DriveID != "" && !b.IsLocal() {
		return ops.Remove(ctx, s.DriveID)
	}
	top, err := b.Top(ctx)
	if err != nil {
		return err
	}
	if o, err := top.NewObject(ctx, shareFolder+"/"+s.ID+".sds"); err == nil {
		return o.Remove(ctx)
	}
	return nil
}

// expireShares removes copies whose time is up, and settles shares left
// "preparing" by a run of the engine that ended before they were ready.
// Runs while the drive is connected, so a link that expired while the Mac
// was off (or Sealdrive wasn't running) goes on next start.
func (e *Engine) expireShares(ctx context.Context) {
	sharesMu.Lock()
	list, err := e.loadShares()
	if err != nil || len(list) == 0 {
		sharesMu.Unlock()
		return
	}
	now := time.Now()
	var due []ShareInfo
	changed := false
	for i := range list {
		s := &list[i]
		if s.State == SharePreparing && e.shareJobs[s.ID] == nil {
			s.State, s.Error = ShareFailed, "Lockling quit before this link was ready."
			s.Expires = now.UTC().Add(failedKeep)
			changed = true
			due = append(due, *s) // its half-made copy, if any, goes too
			continue
		}
		if now.After(s.Expires) && e.shareJobs[s.ID] == nil {
			due = append(due, *s)
		}
	}
	if changed {
		_ = e.saveShares(list)
	}
	sharesMu.Unlock()

	// Drive work happens without the lock, so a new link isn't held up.
	gone := map[string]bool{}
	offline := false
	for _, s := range due {
		if s.Escrow && !offline {
			// The service ignores an expired entry anyway; this just
			// tidies it. If it can't be reached, skip the rest this pass.
			if err := revokeHalf(ctx, s); err != nil {
				offline = true
			}
		}
		if err := e.removeShareCopy(ctx, s); err == nil && now.After(s.Expires) {
			gone[s.ID] = true
		}
	}
	if len(gone) > 0 {
		_, _ = e.dropShares(gone)
	}
}

func (e *Engine) shareLoop(stop <-chan struct{}) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		e.expireShares(ctx)
		cancel()
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}
