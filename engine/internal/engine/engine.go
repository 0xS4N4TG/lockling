// Package engine is the long-running process behind the Mac app. The
// Swift app starts it, talks to it over HTTP on 127.0.0.1 with a random
// bearer token, and keeps the secrets (Google token, master key) in the
// Keychain. The engine holds them only in memory.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/auth"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/cloud"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/integrity"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/queue"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/walk"
)

// Config is sent by the app on stdin when it starts the engine.
type Config struct {
	CloudflareClientID string `json:"cloudflareClientId"`
	CloudflareScopes   string `json:"cloudflareScopes"`
	DropboxAppKey      string `json:"dropboxAppKey"`

	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	SupportDir   string `json:"supportDir"` // ~/Library/Application Support/Sealdrive
	// CacheDir is where files wait, decrypted, on their way to and from
	// Drive. A file that hasn't uploaded may exist nowhere else, so this is
	// not in ~/Library/Caches, which macOS and cleaner apps may empty.
	CacheDir string `json:"cacheDir"` // ~/Library/Application Support/Sealdrive Staging
	// OldCacheDir is where versions up to 0.1.7 kept it. What is in it moves
	// to CacheDir on connect.
	OldCacheDir string `json:"oldCacheDir"` // ~/Library/Caches/Sealdrive
	// QueueDir holds the files that wait to upload (see package queue). ""
	// puts it next to CacheDir.
	QueueDir string `json:"queueDir"`
	// HandoffDir is where the Finder extension leaves files to save, as
	// clones, which cost no disk space. "" for none.
	HandoffDir string `json:"handoffDir"`
	APIToken   string `json:"apiToken"`  // bearer token for the control API
	TopFolder  string `json:"topFolder"` // folder in My Drive, default "Sealdrive"

	// Development only: keep "the cloud" in a local folder. Never set by
	// the app.
	LocalDir string `json:"localDir,omitempty"`

	// Tests point these at fake servers. The app never sets them.
	b2Endpoint     string
	dropboxAPIBase string
}

// Engine holds the session state.
type Engine struct {
	cfg Config
	ctl *gate.Controller

	mu sync.Mutex
	// driveMu lets one Connect or eject run at a time. Without it two
	// Connects arriving together (a double click on Unlock, or the app
	// reconnecting while the person unlocks) both see "not connected",
	// both open the drive, and the second times out on the item store's
	// file lock.
	driveMu sync.Mutex
	up      *uploader // the connected drive's uploads (under mu)
	// peeked is what waits in the queue of a drive that isn't connected
	// (under mu); nil until it was counted.
	peeked *peek
	// hurry is closed when the drive must close without waiting for uploads.
	hurry     chan struct{}
	hurryOnce sync.Once
	token     string
	tokenGen  int
	backend   *storage.Backend
	ops       cloud.Ops
	account   *cloud.Account
	vf        *vault.File
	flow      *auth.Flow
	r2SignIn  *r2SignIn
	// flowProvider is who the running browser sign-in (flow) is for.
	flowProvider storage.Provider
	b2Tidied     bool
	stack        *storage.Stack
	lastErr      string
	// trashIDs are the IDs the last Recently Deleted listing showed;
	// restore and delete-forever only accept those.
	trashIDs map[string]bool
	// plainTrash are those that aren't encrypted.
	plainTrash map[string]bool
	trashDirs  map[string]bool   // folders among them
	trashFrom  map[string]string // where they were, if the bin knows
	// What moved to the folder that isn't encrypted: how many times, and the last.
	exposedN    int
	exposedName string
	backups     *backups
	// restoredTo is where Recently Deleted items went when restored, by
	// ID (stores that keep their own bin), for Finder's Put Back.
	restoredTo map[string]string
	// trashNow is the clock Recently Deleted uses; tests replace it.
	trashNow func() time.Time

	idxMu     sync.Mutex
	idx       []SearchHit
	idxTime   time.Time
	idxAnchor string // item-store anchor idx was built at; "" when it came from a Drive listing

	// man is the integrity manifest of the connected drive.
	man        *integrity.Manifest
	checkState string // "", "checking", "done"
	checkErr   string

	// File Provider item store and tree of the connected drive.
	fpStore  *fp.Store
	fpTree   *fp.Tree
	fpCancel context.CancelFunc

	// Share links being prepared in the background (guarded by
	// sharesMu), the Drive ID of the shares folder once looked up, and
	// a hook tests use to hold a share before it starts.
	shareJobs  map[string]context.CancelFunc
	shareDirMu sync.Mutex
	shareDirID string
	shareHold  func(id string)

	// trackerWrap lets tests put something (a slow network, a counter)
	// between the drive and the integrity list.
	trackerWrap func(gate.Tracker) gate.Tracker

	binSync, allSync coalesce
}

// coalesce runs a background refresh at most once at a time. Asking again
// while it runs makes it run once more when it finishes, however many
// times it was asked: emptying a bin of 500 items is then two listings of
// the bin, not 500 at once.
type coalesce struct {
	mu             sync.Mutex
	running, again bool
}

func (c *coalesce) run(fn func()) {
	c.mu.Lock()
	if c.running {
		c.again = true
		c.mu.Unlock()
		return
	}
	c.running = true
	c.mu.Unlock()
	go func() {
		for {
			fn()
			c.mu.Lock()
			if !c.again {
				c.running = false
				c.mu.Unlock()
				return
			}
			c.again = false
			c.mu.Unlock()
		}
	}()
}

// New makes an engine.
func New(cfg Config) *Engine {
	return &Engine{cfg: cfg, ctl: gate.NewController(), hurry: make(chan struct{})}
}

// Hurry makes the drive close without waiting for uploads, now and from here
// on. It is for when the app is gone: nobody sees the uploads any more, and
// when the app opens again its new engine has to wait for this one. The files
// that are left upload then.
func (e *Engine) Hurry() { e.hurryOnce.Do(func() { close(e.hurry) }) }

// cacheDirs are the folders that may hold cached files of a vault: the one
// in use, and the one from before it moved.
func (e *Engine) cacheDirs(vaultID string) []string {
	if vaultID == "" || strings.ContainsAny(vaultID, "/\\") || vaultID == "." || vaultID == ".." {
		return nil
	}
	var out []string
	for _, d := range []string{e.cfg.CacheDir, e.cfg.OldCacheDir} {
		if d != "" {
			out = append(out, filepath.Join(d, vaultID))
		}
	}
	return out
}

// Errors the API maps to status codes.
var (
	ErrNotSignedIn  = errors.New("not signed in to cloud storage")
	ErrNoVault      = errors.New("this account has no Lockling yet")
	ErrNotConnected = errors.New("the drive isn't connected")
	// ErrOrphanData means Drive already holds encrypted files but this build
	// can't see the key for them, so a new key must not be made.
	ErrOrphanData = errors.New("this Google account already has encrypted Lockling files, but this build can't see their key. " +
		"Build Lockling with the same Google client as your other Mac (see docs/google-setup.md), then unlock with your password or recovery key")
	// ErrVaultMismatch means vault.json doesn't belong to the files in Drive.
	ErrVaultMismatch = errors.New("the key in cloud storage doesn't belong to the files in your Sealdrive folder. " +
		"Nothing was changed. If you have the key on another Mac or a recovery key, keep it safe")
	// ErrUploadsPending means signing out now would lose files not yet
	// uploaded.
	ErrUploadsPending = errors.New("some files aren't confirmed in your cloud storage yet; let the uploads finish, then sign out")
)

func (e *Engine) newBackend(token string) *storage.Backend {
	b := &storage.Backend{
		ClientID: e.cfg.ClientID, ClientSecret: e.cfg.ClientSecret,
		TokenJSON: token, TopFolder: e.cfg.TopFolder, LocalDir: e.cfg.LocalDir,
	}
	b.TrashFolder = func(ctx context.Context, id string) error {
		e.mu.Lock()
		ops := e.ops
		e.mu.Unlock()
		if d, ok := ops.(*cloud.Drive); ok {
			return d.TrashFolder(ctx, id)
		}
		return errors.New("not signed in to Google")
	}
	b.OnToken = func(t string) {
		e.mu.Lock()
		if e.backend != b {
			e.mu.Unlock()
			return
		}
		e.token = t
		e.tokenGen++
		e.mu.Unlock()
	}
	return b
}

// ---- sign-in ----------------------------------------------------------

// StartSignIn begins Google sign-in and returns the URL to open.
func (e *Engine) StartSignIn() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend != nil || e.cfg.LocalDir != "" {
		return "", badRequest{errors.New("sign out before connecting a different storage provider")}
	}
	if e.flow != nil {
		e.flow.Cancel()
	}
	e.r2SignIn = nil
	f, err := auth.Start(e.cfg.ClientID, e.cfg.ClientSecret, 10*time.Minute)
	if err != nil {
		return "", err
	}
	e.flow, e.flowProvider = f, storage.Google
	return f.URL, nil
}

// WaitSignIn waits for the browser step and opens the session.
func (e *Engine) WaitSignIn(ctx context.Context) (string, *cloud.Account, error) {
	e.mu.Lock()
	f := e.flow
	if e.r2SignIn != nil || e.flowProvider != storage.Google {
		f = nil
	}
	e.mu.Unlock()
	if f == nil {
		return "", nil, errors.New("sign-in wasn't started")
	}
	r := f.Wait(ctx)
	if r.Err != nil {
		return "", nil, r.Err
	}
	acct, err := e.OpenSession(ctx, r.TokenJSON)
	return r.TokenJSON, acct, err
}

// CancelSignIn stops a running sign-in.
func (e *Engine) CancelSignIn() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.r2SignIn = nil
	e.flowProvider = ""
	if e.flow != nil {
		e.flow.Cancel()
		e.flow = nil
	}
}

// OpenSession starts a session from a saved Google token.
func (e *Engine) OpenSession(ctx context.Context, token string) (*cloud.Account, error) {
	var ops cloud.Ops
	if e.cfg.LocalDir != "" {
		ops = cloud.Local{}
	} else {
		d, err := cloud.NewDrive(context.Background(), e.cfg.ClientID, e.cfg.ClientSecret, token)
		if err != nil {
			return nil, err
		}
		ops = d
	}
	acct, err := ops.Account(ctx)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach Google Drive: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend != nil && e.backend.Provider() != storage.Google {
		return nil, badRequest{errors.New("sign out before changing storage providers")}
	}
	e.token, e.ops, e.account, e.vf = token, ops, acct, nil
	e.backend = e.newBackend(token)
	return acct, nil
}

// Token returns the current Google token (rclone may have refreshed it)
// and a counter that goes up on each refresh.
func (e *Engine) Token() (string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.token, e.tokenGen
}

// SignOut disconnects, forgets the session and removes the decrypted
// copies kept on this Mac (the cache and the list of offline files). It
// refuses while files are still waiting to upload, since those only exist
// in the cache.
func (e *Engine) SignOut() error {
	e.mu.Lock()
	st, vf := e.stack, e.vf
	e.mu.Unlock()
	if vf != nil {
		if n, err := e.inQueue(vf.VaultID); err != nil {
			return err
		} else if n > 0 {
			return ErrUploadsPending
		}
		// An older version may have left files to upload.
		for _, dir := range e.cacheDirs(vf.VaultID) {
			if st != nil && dir == filepath.Join(e.cfg.CacheDir, vf.VaultID) {
				continue // in use, and only for reading
			}
			if n, err := storage.WaitingInCache(dir); err != nil {
				return err
			} else if n > 0 {
				return ErrUploadsPending
			}
		}
	}
	left, err := e.eject(2 * time.Minute)
	if left > 0 {
		return ErrUploadsPending
	}
	if vf != nil {
		if rmErr := e.removeLocalCopies(vf.VaultID); rmErr != nil && err == nil {
			err = rmErr
		}
	}
	e.mu.Lock()
	b := e.backend
	e.token, e.ops, e.account, e.backend, e.vf = "", nil, nil, nil, nil
	e.b2Tidied = false
	e.mu.Unlock()
	if b != nil && b.R2 != nil {
		b.R2.Close()
	}
	return err
}

// ErrStillConnected means a step needs the drive ejected first.
var ErrStillConnected = errors.New("disconnect Lockling first")

// inQueue counts the files the cloud isn't proven to have, giving finished
// folders a moment for their last check.
func (e *Engine) inQueue(vaultID string) (int, error) {
	e.mu.Lock()
	u := e.up
	e.mu.Unlock()
	if u != nil {
		if len(u.q.Waiting()) == 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			u.flush(ctx)
		}
		n := u.q.Count()
		if t := u.getTree(); t != nil {
			// Files only Finder has left: signing out would delete them.
			only, err := t.Unsent()
			if err != nil {
				return 0, err
			}
			n += len(only)
		}
		return n, nil
	}
	if _, err := os.Stat(e.queueDir(vaultID)); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	q, err := queue.Open(e.queueDir(vaultID))
	if err != nil {
		return 0, err
	}
	return q.Count(), nil
}

// removeLocalCopies deletes the decrypted cache and pin list for a vault.
// The upload queue isn't touched: by now it holds only files deleted before
// they uploaded, which it keeps for a week.
func (e *Engine) removeLocalCopies(vaultID string) error {
	if vaultID == "" || strings.ContainsAny(vaultID, "/\\") || vaultID == "." || vaultID == ".." {
		return nil
	}
	var errs []error
	for _, dir := range e.cacheDirs(vaultID) {
		errs = append(errs, os.RemoveAll(dir))
	}
	for _, f := range []string{e.legacyPinsFile(vaultID), e.itemsFile(vaultID), e.pausedFile(), e.plainFile(vaultID), e.backupFile(vaultID)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) session() (*storage.Backend, cloud.Ops, *cloud.Account, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.backend == nil {
		return nil, nil, nil, ErrNotSignedIn
	}
	return e.backend, e.ops, e.account, nil
}

// ---- vault --------------------------------------------------------------

// VaultInfo says whether the account already has a Sealdrive.
type VaultInfo struct {
	Exists    bool      `json:"exists"`
	VaultID   string    `json:"vaultId,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

func (e *Engine) loadVault(ctx context.Context) (*vault.File, error) {
	b, _, _, err := e.session()
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	vf := e.vf
	e.mu.Unlock()
	if vf != nil {
		return vf, nil
	}
	base, err := b.AppData(ctx)
	if err != nil {
		return nil, err
	}
	vf, err = storage.ReadVault(ctx, base)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.vf = vf
	e.mu.Unlock()
	return vf, nil
}

// saveVault writes vault.json. create refuses to replace an existing one.
// After a change (new password or recovery key) it deletes the earlier
// versions Drive keeps of the file, so the old password and recovery key
// can't open an old copy.
func (e *Engine) saveVault(ctx context.Context, vf *vault.File, create bool) error {
	b, ops, _, err := e.session()
	if err != nil {
		return err
	}
	base, err := b.AppData(ctx)
	if err != nil {
		return err
	}
	if err := storage.WriteVault(ctx, base, vf, create); err != nil {
		return err
	}
	e.mu.Lock()
	e.vf = vf
	e.mu.Unlock()
	if !create {
		if id := storage.VaultObjectID(ctx, base); id != "" {
			if err := ops.PruneRevisions(ctx, id); err != nil {
				return fmt.Errorf("the new key was saved, but older copies in Google Drive couldn't be removed: %w", err)
			}
		}
	}
	return nil
}

// checkMarker compares the plain marker next to the data with vault.json.
// With no marker it writes one when write is set.
func (e *Engine) checkMarker(ctx context.Context, vf *vault.File, write bool) error {
	b, _, _, err := e.session()
	if err != nil {
		return err
	}
	top, err := b.Top(ctx)
	if err != nil {
		return err
	}
	m, err := storage.ReadMarker(ctx, top)
	if err != nil {
		return err
	}
	if m == nil {
		if write {
			return storage.WriteMarker(ctx, top, vf.VaultID)
		}
		return nil
	}
	if m.VaultID != vf.VaultID {
		return ErrVaultMismatch
	}
	return nil
}

// Vault reports the account's vault.
func (e *Engine) Vault(ctx context.Context) (VaultInfo, error) {
	vf, err := e.loadVault(ctx)
	if err != nil || vf == nil {
		return VaultInfo{}, err
	}
	return VaultInfo{Exists: true, VaultID: vf.VaultID, CreatedAt: vf.CreatedAt}, nil
}

// Keys is what the app stores after setup or unlock.
type Keys struct {
	MasterKey   string `json:"masterKey"`
	RecoveryKey string `json:"recoveryKey,omitempty"` // shown once
	VaultID     string `json:"vaultId"`
}

func orphanDataError(b *storage.Backend) error {
	switch b.Provider() {
	case storage.Cloudflare:
		return errors.New("this R2 bucket has Lockling files but its key could not be found")
	case storage.Backblaze:
		return errors.New("this B2 bucket has Lockling files but its key could not be found")
	case storage.Dropbox:
		return errors.New("this Dropbox has Lockling files but its key could not be found")
	}
	return ErrOrphanData
}

// CreateVault sets up a new Sealdrive for this account.
func (e *Engine) CreateVault(ctx context.Context, password string) (*Keys, error) {
	_, _, acct, err := e.session()
	if err != nil {
		return nil, err
	}
	if vf, err := e.loadVault(ctx); err != nil {
		return nil, err
	} else if vf != nil {
		return nil, errors.New("this account already has a Lockling; unlock it instead")
	}
	// No vault.json. Make sure that really means a new user: if the data
	// folder or the marker is there, the key exists somewhere this build
	// can't see (usually a different Google client), and a new key would
	// leave those files unreadable.
	b, _, _, err := e.session()
	if err != nil {
		return nil, err
	}
	top, err := b.Top(ctx)
	if err != nil {
		return nil, err
	}
	if has, err := storage.HasData(ctx, top); err != nil {
		return nil, fmt.Errorf("couldn't check cloud storage for existing files: %w", err)
	} else if has {
		return nil, orphanDataError(b)
	}
	if m, err := storage.ReadMarker(ctx, top); err != nil {
		return nil, err
	} else if m != nil {
		return nil, orphanDataError(b)
	}
	if err := e.checkPassword(password); err != nil {
		return nil, err
	}
	master, rec := vault.NewMasterKey(), vault.NewRecoveryKey()
	vf, err := vault.New(master, rec, acct.UserID, password)
	if err != nil {
		return nil, err
	}
	if err := e.saveVault(ctx, vf, true); err != nil {
		if errors.Is(err, storage.ErrVaultExists) {
			return nil, errors.New("this account already has a Lockling; unlock it instead")
		}
		return nil, fmt.Errorf("couldn't save the key to cloud storage: %w", err)
	}
	if err := storage.WriteMarker(ctx, top, vf.VaultID); err != nil {
		e.setErr(fmt.Errorf("couldn't save %s: %w", storage.MarkerName, err))
	}
	return &Keys{MasterKey: master.String(), RecoveryKey: rec.String(), VaultID: vf.VaultID}, nil
}

func (e *Engine) mustVault(ctx context.Context) (*vault.File, error) {
	vf, err := e.loadVault(ctx)
	if err != nil {
		return nil, err
	}
	if vf == nil {
		return nil, ErrNoVault
	}
	return vf, nil
}

// Unlock opens the key with the password (a new Mac).
func (e *Engine) Unlock(ctx context.Context, password string) (*Keys, error) {
	vf, err := e.mustVault(ctx)
	if err != nil {
		return nil, err
	}
	m, err := vf.Unlock(password)
	if err != nil {
		return nil, err
	}
	return &Keys{MasterKey: m.String(), VaultID: vf.VaultID}, nil
}

// Recover opens the key with the recovery key and sets a new password.
func (e *Engine) Recover(ctx context.Context, recovery, newPassword string) (*Keys, error) {
	vf, err := e.mustVault(ctx)
	if err != nil {
		return nil, err
	}
	rec, err := vault.ParseRecoveryKey(recovery)
	if err != nil {
		return nil, err
	}
	m, err := vf.Recover(rec)
	if err != nil {
		return nil, err
	}
	if newPassword != "" {
		if err := e.checkPassword(newPassword); err != nil {
			return nil, err
		}
		nv := *vf
		if err := nv.ChangePassword(m, newPassword); err != nil {
			return nil, err
		}
		if err := e.saveVault(ctx, &nv, false); err != nil {
			return nil, err
		}
	}
	return &Keys{MasterKey: m.String(), VaultID: vf.VaultID}, nil
}

// passwordInputs are words about the person a guesser would try first.
func (e *Engine) passwordInputs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.account == nil {
		return nil
	}
	return []string{e.account.Email, e.account.Name}
}

// PasswordStrength scores a password for the setup screen's meter.
func (e *Engine) PasswordStrength(password string) vault.Strength {
	return vault.PasswordStrength(password, e.passwordInputs()...)
}

func (e *Engine) checkPassword(password string) error {
	return vault.CheckPassword(password, e.passwordInputs()...)
}

// CheckKey reports whether a stored master key still matches the vault.
func (e *Engine) CheckKey(ctx context.Context, masterKey string) error {
	vf, err := e.mustVault(ctx)
	if err != nil {
		return err
	}
	m, err := vault.ParseMasterKey(masterKey)
	if err != nil {
		return err
	}
	return vf.Check(m)
}

// ChangePassword sets a new password.
func (e *Engine) ChangePassword(ctx context.Context, masterKey, newPassword string) error {
	vf, err := e.mustVault(ctx)
	if err != nil {
		return err
	}
	m, err := vault.ParseMasterKey(masterKey)
	if err != nil {
		return err
	}
	if err := e.checkPassword(newPassword); err != nil {
		return err
	}
	nv := *vf
	if err := nv.ChangePassword(m, newPassword); err != nil {
		return err
	}
	return e.saveVault(ctx, &nv, false)
}

// UseRecoveryKey makes a new recovery key the one that counts. Until this
// returns without an error the old one still works, so the person must have
// seen and saved the new one before. warning is for a key that is in use all
// the same.
func (e *Engine) UseRecoveryKey(ctx context.Context, masterKey, recovery string) (warning string, err error) {
	vf, err := e.mustVault(ctx)
	if err != nil {
		return "", err
	}
	m, err := vault.ParseMasterKey(masterKey)
	if err != nil {
		return "", err
	}
	rec, err := vault.ParseRecoveryKey(recovery)
	if err != nil {
		return "", err
	}
	nv := *vf
	if err := nv.Reseal(m, rec); err != nil {
		return "", err
	}
	serr := e.saveVault(ctx, &nv, false)
	if serr == nil {
		return "", nil
	}
	// It may be saved all the same: the answer got lost, or only the older
	// copies couldn't be removed. Look, rather than leave it open which key
	// works.
	b, _, _, err := e.session()
	if err != nil {
		return "", serr
	}
	base, err := b.AppData(ctx)
	if err != nil {
		return "", serr
	}
	now, err := storage.ReadVault(ctx, base)
	if err != nil || now == nil {
		return "", fmt.Errorf("couldn't check which recovery key is in use, so keep both and try again: %w", serr)
	}
	if _, err := now.Recover(rec); err != nil {
		return "", serr
	}
	e.mu.Lock()
	e.vf = now
	e.mu.Unlock()
	log.Printf("the new recovery key is in use, but: %v", serr)
	return "The new key works. An older copy of the key file couldn't be removed, so the old recovery key may still open it for a while.", nil
}

// ---- connect / eject ----------------------------------------------------

// ConnectOptions are the app's drive settings.
type ConnectOptions struct {
	MasterKey    string `json:"masterKey"`
	CacheMaxSize string `json:"cacheMaxSize"` // staging space, e.g. "2G"; "" = 2G
}

// Connect decrypts the drive and shows it in Finder.
func (e *Engine) Connect(ctx context.Context, o ConnectOptions) error {
	b, _, _, err := e.session()
	if err != nil {
		return err
	}
	vf, err := e.mustVault(ctx)
	if err != nil {
		return err
	}
	m, err := vault.ParseMasterKey(o.MasterKey)
	if err != nil {
		return err
	}
	if err := vf.Check(m); err != nil {
		return err
	}
	e.driveMu.Lock()
	defer e.driveMu.Unlock()
	e.mu.Lock()
	already := e.stack != nil
	e.mu.Unlock()
	if already {
		return nil
	}
	start := time.Now()
	step := func(name string, t0 time.Time) {
		log.Printf("connect: %s took %v", name, time.Since(t0).Round(time.Millisecond))
	}
	// The marker check is independent of opening the file list and the
	// drive, which are each a few Google Drive round trips, so it runs
	// alongside them. Nothing is served until all three succeed.
	markerErr := make(chan error, 1)
	go func() {
		t0 := time.Now()
		err := e.checkMarker(ctx, vf, true)
		step("marker check", t0)
		markerErr <- err
	}()
	fail := func(err error) error {
		<-markerErr
		return err
	}
	// The cache only stages files on their way to and from Finder, which
	// keeps its own copies (PRD 6.7): 2 GB, and cleared after an hour unused.
	size := fs.SizeSuffix(2 * fs.Gibi)
	if o.CacheMaxSize != "" {
		if err := size.Set(o.CacheMaxSize); err != nil {
			return fmt.Errorf("cache size: %w", err)
		}
	}
	t0 := time.Now()
	man, err := e.openManifest(ctx, b, m, vf, false)
	step("signed file list", t0)
	if err != nil {
		return fail(err)
	}
	cacheDir := filepath.Join(e.cfg.CacheDir, vf.VaultID)
	// Stop if the queue can't be opened, or files an older version left
	// can't be taken into it.
	q, err := queue.Open(e.queueDir(vf.VaultID))
	for _, dir := range e.cacheDirs(vf.VaultID) {
		if err == nil {
			err = storage.Adopt(dir, q)
		}
		if err == nil {
			// What is left was only for reading.
			if _, cerr := storage.ClearUploaded(dir); cerr != nil {
				log.Printf("clear the old cache: %v", cerr)
			}
			_ = os.Remove(dir) // if empty
		}
	}
	if err != nil {
		man.Close(0)
		return fail(fmt.Errorf("couldn't open the files waiting to upload; nothing was deleted: %w", err))
	}
	go e.sweepQueues(vf.VaultID)
	t0 = time.Now()
	var tracker gate.Tracker = man
	if e.trackerWrap != nil {
		tracker = e.trackerWrap(man)
	}
	st, err := storage.Open(context.Background(), b, m, e.ctl, storage.Options{CacheDir: cacheDir, CacheMaxSize: size, CacheMaxAge: stagingMaxAge, Tracker: tracker, Plain: e.plainAllowed(vf.VaultID)})
	step("open drive", t0)
	if err != nil {
		return fail(err)
	}
	if err := <-markerErr; err != nil {
		st.Close(0)
		man.Close(0)
		return err
	}
	defer step("connect total", start)
	// Finder reaches the drive through the File Provider extension and
	// the /fp API (PRD 5); there is no mount.
	e.mu.Lock()
	e.stack, e.lastErr = st, ""
	if _, err := os.Stat(e.pausedFile()); err == nil {
		e.ctl.SetPaused(true)
	}
	up := newUploader(q, st, e.ctl.Paused, man.Flush)
	e.up, e.peeked = up, nil
	e.man, e.checkState, e.checkErr = man, "checking", ""
	e.mu.Unlock()
	if st.Trash != nil {
		st.Trash.SetBusy(func(p string) (bool, bool) {
			n, err := e.drive(st).Stat(p)
			return err == nil, err == nil && n.Dir
		})
	}
	man.Run()
	go e.checkIntegrity(man, st)
	if err := e.startFP(vf, st); err != nil {
		e.setErr(errors.New("couldn't open the Finder item list: " + err.Error()))
	}
	up.run()
	e.startBackups(vf.VaultID)
	return nil
}

// ---- integrity ----------------------------------------------------------

// ErrTampered means the signed list of files in Drive failed its check.
var ErrTampered = integrity.ErrTampered

func (e *Engine) writerID() string {
	p := filepath.Join(e.cfg.SupportDir, "mac-id")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) == 16 {
		return strings.TrimSpace(string(b))
	}
	id := integrity.NewWriterID()
	_ = os.MkdirAll(e.cfg.SupportDir, 0o700)
	_ = os.WriteFile(p, []byte(id+"\n"), 0o600)
	return id
}

// recheckAfter is longer than another Mac's signed list may lag behind its
// uploads.
var recheckAfter = 90 * time.Second

func (e *Engine) manifestOptions(ctx context.Context, b *storage.Backend, m vault.MasterKey, vf *vault.File) (integrity.Options, error) {
	// Opening the app folder and looking for data are separate Drive
	// round trips; do them side by side.
	type dataCheck struct {
		fresh bool
		err   error
	}
	checked := make(chan dataCheck, 1)
	go func() {
		var c dataCheck
		if top, err := b.Top(ctx); err == nil {
			has, err := storage.HasData(ctx, top)
			c.fresh, c.err = !has && err == nil, err
		}
		checked <- c
	}()
	base, err := b.AppData(ctx)
	c := <-checked
	if err != nil {
		return integrity.Options{}, err
	}
	if c.err != nil {
		return integrity.Options{}, c.err
	}
	return integrity.Options{
		Store:    storage.ManifestStore{F: base},
		Key:      m.ManifestKey(),
		VaultID:  vf.VaultID,
		StateDir: e.cfg.SupportDir,
		Writer:   e.writerID(),
		Fresh:    c.fresh,
		Recheck:  recheckAfter,
	}, nil
}

func (e *Engine) openManifest(ctx context.Context, b *storage.Backend, m vault.MasterKey, vf *vault.File, reset bool) (*integrity.Manifest, error) {
	opt, err := e.manifestOptions(ctx, b, m, vf)
	if err != nil {
		return nil, err
	}
	if reset {
		return integrity.Reset(ctx, opt)
	}
	return integrity.Open(ctx, opt)
}

// checkIntegrity fills in files the manifest doesn't know yet (a drive
// from before it existed), then compares Drive's file list with it.
func (e *Engine) checkIntegrity(man *integrity.Manifest, st *storage.Stack) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	err := man.Adopt(ctx, st.ListData, st.ReadHeader)
	if err == nil {
		err = man.Verify(ctx, st.ListData)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.man != man {
		return
	}
	e.checkState = "done"
	if err != nil {
		e.checkErr = err.Error()
	}
}

// IntegrityProblem is a file that failed a check, by its real name.
type IntegrityProblem struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // changed, unknown or missing
}

// IntegrityView is the integrity part of Status.
type IntegrityView struct {
	Checking bool               `json:"checking"`
	Problems []IntegrityProblem `json:"problems"`
	Error    string             `json:"error,omitempty"`
}

// TrustCurrentFiles starts a new manifest from what is in Drive now, after
// the person chose to keep the files Sealdrive warned about. The drive
// must be ejected.
func (e *Engine) TrustCurrentFiles(ctx context.Context, masterKey string) error {
	if _, err := e.stackOrErr(); err == nil {
		return badRequest{ErrStillConnected}
	}
	b, _, _, err := e.session()
	if err != nil {
		return err
	}
	vf, err := e.mustVault(ctx)
	if err != nil {
		return err
	}
	m, err := vault.ParseMasterKey(masterKey)
	if err != nil {
		return err
	}
	if err := vf.Check(m); err != nil {
		return err
	}
	_, err = e.openManifest(ctx, b, m, vf, true)
	return err
}

// Eject disconnects the drive, giving uploads two minutes to finish. The
// rest stay on this Mac and upload after the next connect.
func (e *Engine) Eject() error {
	_, err := e.eject(2 * time.Minute)
	return err
}

// eject returns how many uploads were still waiting when it stopped.
func (e *Engine) eject(wait time.Duration) (int, error) {
	e.driveMu.Lock()
	defer e.driveMu.Unlock()
	e.cancelShareJobs() // they read through the drive that is going away
	e.forgetShareFolder()
	e.stopBackups()
	e.mu.Lock()
	up := e.up
	e.mu.Unlock()
	if up != nil {
		// Finder can keep saving meanwhile; that goes in the queue too.
		ctx, done := e.closing(wait)
		up.flush(ctx)
		done()
		up.stop()
	}
	e.ctl.SetPaused(false)
	e.stopFP()
	e.mu.Lock()
	st := e.stack
	e.stack, e.up = nil, nil
	e.mu.Unlock()
	var err error
	left := 0
	if st != nil {
		st.Close(0) // only reads go through it
	}
	if up != nil {
		left = up.q.Count()
	}
	e.mu.Lock()
	man := e.man
	e.man, e.checkState, e.checkErr = nil, "", ""
	e.mu.Unlock()
	if man != nil {
		if merr := man.Close(time.Minute); merr != nil && err == nil {
			err = fmt.Errorf("couldn't save the file list to cloud storage: %w", merr)
		}
	}
	return left, err
}

// trashedAt is when the item store recorded a Drive item going to the bin,
// or now if it has no record (seen for the first time just now).
func (e *Engine) trashedAt(driveID string) time.Time {
	e.mu.Lock()
	s := e.fpStore
	e.mu.Unlock()
	if s != nil {
		if r, err := s.ByDriveID(driveID); err == nil && !r.Trashed.IsZero() {
			return r.Trashed
		}
	}
	return time.Now().UTC()
}

func (e *Engine) stackOrErr() (*storage.Stack, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stack == nil {
		return nil, ErrNotConnected
	}
	return e.stack, nil
}

// ---- status -------------------------------------------------------------

// UploadView is one upload shown in the menu bar.
type UploadView struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Done  int64  `json:"done"`
	Since string `json:"since"`
}

// Status is everything the menu bar and Drive tab show.
type Status struct {
	SignedIn       bool           `json:"signedIn"`
	Account        *cloud.Account `json:"account,omitempty"`
	HasVault       bool           `json:"hasVault"`
	VaultID        string         `json:"vaultId,omitempty"`
	Connected      bool           `json:"connected"`
	Paused         bool           `json:"paused"`
	Uploads        []UploadView   `json:"uploads"`
	PendingUploads int            `json:"pendingUploads"`
	UploadBytes    int64          `json:"uploadBytes"`
	UploadDone     int64          `json:"uploadDone"`
	// UploadSent is on its way: sent, but not confirmed by the cloud.
	UploadSent int64 `json:"uploadSent"`
	// WaitingBytes is the size of the files that haven't uploaded.
	WaitingBytes int64 `json:"waitingBytes"`
	// InQueue also counts files that uploaded and wait for the rest of
	// their folder.
	InQueue int `json:"inQueue"`
	// Files deleted or saved over before they uploaded, kept for a week.
	KeptDeleted      int            `json:"keptDeleted"`
	KeptDeletedBytes int64          `json:"keptDeletedBytes"`
	OnMacBytes       int64          `json:"onMacBytes"`
	TokenGen         int            `json:"tokenGen"`
	LastError        string         `json:"lastError,omitempty"`
	Integrity        *IntegrityView `json:"integrity,omitempty"`
	// FPAnchor changes whenever Finder has something new to show; the app
	// then signals the File Provider enumerator.
	FPAnchor string `json:"fpAnchor,omitempty"`
	// Unencrypted: the folder for files that aren't encrypted is on.
	// Exposed counts what moved there from the private part, and
	// ExposedName is the last of it.
	Unencrypted bool   `json:"unencrypted"`
	Exposed     int    `json:"exposed"`
	ExposedName string `json:"exposedName,omitempty"`
}

// Status returns the current state.
func (e *Engine) Status() Status {
	e.mu.Lock()
	s := Status{SignedIn: e.backend != nil, Account: e.account, TokenGen: e.tokenGen, LastError: e.lastErr, Uploads: []UploadView{}}
	if e.vf != nil {
		s.HasVault, s.VaultID = true, e.vf.VaultID
	}
	s.Exposed, s.ExposedName = e.exposedN, e.exposedName
	st, man, up := e.stack, e.man, e.up
	if up == nil && e.vf != nil {
		if e.peeked == nil {
			e.peeked = &peek{}
			go e.peekQueue(e.vf.VaultID, e.peeked)
		}
		s.PendingUploads, s.WaitingBytes = e.peeked.files, e.peeked.bytes
	}
	checking, checkErr := e.checkState == "checking", e.checkErr
	if e.fpStore != nil {
		s.FPAnchor = e.fpStore.Anchor()
	}
	e.mu.Unlock()
	if st != nil && man != nil {
		iv := &IntegrityView{Checking: checking, Problems: []IntegrityProblem{}, Error: checkErr}
		for _, p := range man.Problems() {
			iv.Problems = append(iv.Problems, IntegrityProblem{Name: st.DecryptPath(p.Remote), Kind: p.Kind})
		}
		if werr := man.LastError(); werr != nil && iv.Error == "" {
			iv.Error = werr.Error()
		}
		s.Integrity = iv
	}
	snap := e.ctl.Snapshot()
	s.Paused = snap.Paused
	if st != nil {
		s.Connected = true
		s.Unencrypted = st.Plain(storage.PlainFolder)
		s.OnMacBytes = dirAllocated(st.CacheRoot())
		for _, u := range snap.Uploads {
			size := st.FileSize(u.Remote, u.Size)
			s.Uploads = append(s.Uploads, UploadView{Name: st.DecryptPath(u.Remote), Size: size, Done: min(u.Done, size), Since: u.Started.Format(time.RFC3339)})
			s.UploadBytes += size
			s.UploadDone += min(u.Done, size)
		}
		if up != nil {
			s.countQueue(up)
		}
	}
	return s
}

// peek is the size of a queue that isn't open.
type peek struct {
	files int
	bytes int64
}

func (e *Engine) peekQueue(vaultID string, into *peek) {
	files, bytes := queue.Peek(e.queueDir(vaultID))
	e.mu.Lock()
	into.files, into.bytes = files, bytes
	e.mu.Unlock()
}

// countQueue makes the numbers say what has reached the cloud. A file counts
// once the cloud confirmed it, not when it was added in Finder, and the
// progress covers everything waiting, not just the few files uploading at
// the moment.
func (s *Status) countQueue(up *uploader) {
	s.KeptDeleted, s.KeptDeletedBytes = up.q.Deleted()
	s.InQueue = up.q.Count()
	if s.LastError == "" {
		s.LastError = up.problem()
	}
	s.PendingUploads, s.WaitingBytes = up.q.Totals()
	s.UploadSent = min(s.UploadDone, s.WaitingBytes)
	s.UploadBytes, s.UploadDone = 0, 0
	if s.PendingUploads == 0 {
		return
	}
	s.UploadBytes = max(up.q.Batch(), s.WaitingBytes)
	s.UploadDone = s.UploadBytes - s.WaitingBytes
}

// drive is the connected drive with the files waiting to upload.
func (e *Engine) drive(st *storage.Stack) *fp.Tree {
	if t, err := e.fpTreeOrErr(); err == nil {
		return t
	}
	t := fp.NewTree(nil, st.VFS) // the item store didn't open
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.up != nil {
		t.SetOptions(fp.Options{Queue: e.up.q, Hold: e.up.hold})
	}
	return t
}

// closing is how long a closing drive may wait for uploads: until wait has
// passed or the app is gone. Paused uploads aren't waited for.
func (e *Engine) closing(wait time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	if e.ctl.Paused() {
		cancel()
		return ctx, cancel
	}
	go func() {
		select {
		case <-e.hurry:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// SetPaused pauses or resumes uploads, also after a restart.
func (e *Engine) SetPaused(p bool) {
	e.ctl.SetPaused(p)
	var err error
	if p {
		if err = os.MkdirAll(e.cfg.SupportDir, 0o700); err == nil {
			err = os.WriteFile(e.pausedFile(), nil, 0o600)
		}
	} else if err = os.Remove(e.pausedFile()); errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		log.Printf("remember that uploads are paused: %v", err)
	}
}

func (e *Engine) pausedFile() string { return filepath.Join(e.cfg.SupportDir, "uploads-paused") }

func dirAllocated(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n += int64(allocatedOf(p))
		}
		return nil
	})
	return n
}

// ---- files --------------------------------------------------------------

// FileInfo is a row in the Files tab.
type FileInfo struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	IsDir    bool      `json:"isDir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	OnMac    int64     `json:"onMac"`
	Offline  bool      `json:"offline"` // kept on this Mac
}

// clean normalises a drive path. Spaces are kept: " .png" and "a " are
// real names, and trimming them made such files impossible to delete,
// rename or open ("object not found").
func clean(p string) string {
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

// List lists one folder.
func (e *Engine) List(p string) ([]FileInfo, error) {
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	p = clean(p)
	infos, err := e.drive(st).ReadDir(context.Background(), p)
	if err != nil {
		return nil, err
	}
	t, _ := e.fpTreeOrErr()
	out := make([]FileInfo, 0, len(infos))
	for _, fi := range infos {
		full := path.Join(p, fi.Name)
		if t != nil && t.Buried(full) {
			continue // deleted a moment ago; Drive is still catching up
		}
		f := FileInfo{Name: fi.Name, Path: full, IsDir: fi.Dir, Size: fi.Size, Modified: fi.ModTime, Offline: e.isPinned(full)}
		if fi.Queued {
			f.OnMac = fi.Size
		} else if !fi.Dir {
			f.OnMac = int64(st.CachedBytes(full))
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// Delete moves a file or folder to Recently Deleted.
func (e *Engine) Delete(p string) error {
	failed, err := e.DeleteMany(context.Background(), []string{p})
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		return failed[0].err
	}
	return nil
}

// DeleteFailure is one path DeleteMany couldn't delete.
type DeleteFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
	err   error
}

// DeleteMany moves files and folders to Recently Deleted.
//
// The items leave the item store first, in one step, so Finder and the
// Files tab stop showing them at once. The Drive calls then run a few at
// a time: a folder is one call (see fp.RemovePath), so deleting 26
// folders is 26 calls spread over 8 workers, not one call per file inside
// them one after another. The listings, the search index and the bin are
// refreshed once at the end. It returns the paths that failed; the error
// is for a request that couldn't start at all.
func (e *Engine) DeleteMany(ctx context.Context, paths []string) ([]DeleteFailure, error) {
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	// Clean, drop repeats, and drop anything inside a folder that is
	// going too.
	seen := map[string]bool{}
	var want []string
	for _, p := range paths {
		p = clean(p)
		if p == "" {
			return nil, badRequest{errors.New("can't delete the whole drive")}
		}
		if !seen[p] {
			seen[p] = true
			want = append(want, p)
		}
	}
	sort.Strings(want)
	var list []string
	for _, p := range want {
		covered := false
		for q := path.Dir(p); q != "." && q != "/" && q != ""; q = path.Dir(q) {
			if seen[q] {
				covered = true
				break
			}
		}
		if !covered {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return []DeleteFailure{}, nil
	}

	failed := []DeleteFailure{}
	fail := func(p string, err error) {
		failed = append(failed, DeleteFailure{Path: p, Error: err.Error(), err: err})
	}
	if t, terr := e.fpTreeOrErr(); terr == nil {
		ids := make([]string, 0, len(list))
		byID := map[string]string{}
		for _, p := range list {
			r, err := t.Lookup(ctx, p)
			if err != nil {
				if errors.Is(err, fp.ErrNoSuchItem) {
					err = fs.ErrorObjectNotFound
				}
				fail(p, err)
				continue
			}
			ids = append(ids, r.ID)
			byID[r.ID] = p
		}
		for id, err := range t.TrashMany(ctx, ids) {
			fail(byID[id], err)
		}
	} else {
		// No item store (it failed to open): remove through the VFS.
		sem := make(chan struct{}, 8)
		var opt fp.Options
		e.mu.Lock()
		if e.up != nil {
			opt.Queue, opt.Hold = e.up.q, e.up.hold
		}
		e.mu.Unlock()
		var (
			wg sync.WaitGroup
			mu sync.Mutex
		)
		for _, p := range list {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()
				if err := fp.RemoveQueued(ctx, st.VFS, p, sem, opt); err != nil {
					mu.Lock()
					fail(p, err)
					mu.Unlock()
				}
			}(p)
		}
		wg.Wait()
	}
	sort.Slice(failed, func(i, j int) bool { return failed[i].Path < failed[j].Path })
	e.invalidateIndex()
	e.fpResync(list...)
	e.fpSyncBin()
	return failed, nil
}

// ---- search (Quick search) ---------------------------------------------

// SearchHit is a search result.
type SearchHit struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
}

func (e *Engine) invalidateIndex() {
	e.idxMu.Lock()
	e.idxTime = time.Time{}
	e.idx = nil
	e.idxMu.Unlock()
}

func (e *Engine) index(ctx context.Context) ([]SearchHit, error) {
	e.idxMu.Lock()
	defer e.idxMu.Unlock()
	// Once the whole drive has been listed, the item store on this Mac
	// knows every name and is kept current, so search reads it instead
	// of listing Google Drive again. It is rebuilt only when the store's
	// change anchor moves.
	if t, err := e.fpTreeOrErr(); err == nil && t.FullSynced() {
		anchor := t.S.Anchor()
		if e.idx != nil && e.idxAnchor == anchor {
			return e.idx, nil
		}
		hits := []SearchHit{}
		err := t.S.Each(func(r *fp.Record) bool {
			if !fp.Junk(r.Name) {
				hits = append(hits, SearchHit{Name: r.Name, Path: r.Path, IsDir: r.Dir, Size: r.Size})
			}
			return true
		})
		if err == nil {
			e.idx, e.idxAnchor, e.idxTime = hits, anchor, time.Now()
			return hits, nil
		}
	}
	if time.Since(e.idxTime) < 2*time.Minute && e.idx != nil && e.idxAnchor == "" {
		return e.idx, nil
	}
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	var hits []SearchHit
	err = walk.ListR(ctx, st.Crypt, "", false, -1, walk.ListAll, func(entries fs.DirEntries) error {
		for _, en := range entries {
			h := SearchHit{Name: path.Base(en.Remote()), Path: en.Remote()}
			if fp.Junk(h.Name) {
				continue
			}
			switch x := en.(type) {
			case fs.Directory:
				h.IsDir = true
			case fs.Object:
				h.Size = x.Size()
			}
			hits = append(hits, h)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.idx, e.idxAnchor, e.idxTime = hits, "", time.Now()
	return hits, nil
}

// DriveStats is what the Overview's chart is drawn from.
type DriveStats struct {
	Files   int              `json:"files"`
	Folders int              `json:"folders"`
	Bytes   int64            `json:"bytes"`
	ByExt   map[string]int64 `json:"byExt"` // bytes per lower-case extension ("" for none)
	// Complete is false until the whole drive has been listed since the
	// engine started; the numbers are then from the last run.
	Complete bool `json:"complete"`
}

// Stats adds up the drive from the item store on this Mac. The app used
// to walk the drive folder by folder over the network for this.
func (e *Engine) Stats() (DriveStats, error) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return DriveStats{}, err
	}
	out := DriveStats{ByExt: map[string]int64{}, Complete: t.FullSynced()}
	err = t.S.Each(func(r *fp.Record) bool {
		switch {
		case fp.Junk(r.Name):
		case r.Dir:
			out.Folders++
		default:
			out.Files++
			out.Bytes += r.Size
			out.ByExt[strings.ToLower(strings.TrimPrefix(path.Ext(r.Name), "."))] += r.Size
		}
		return true
	})
	return out, err
}

// Search finds files and folders whose name contains q.
func (e *Engine) Search(ctx context.Context, q string, limit int) ([]SearchHit, error) {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return []SearchHit{}, nil
	}
	all, err := e.index(ctx)
	if err != nil {
		return nil, err
	}
	type scored struct {
		h SearchHit
		s int
	}
	var res []scored
	for _, h := range all {
		n := strings.ToLower(h.Name)
		i := strings.Index(n, q)
		if i < 0 {
			continue
		}
		s := 2
		if i == 0 {
			s = 0
		} else if c := n[i-1]; c == ' ' || c == '-' || c == '_' || c == '.' {
			s = 1
		}
		res = append(res, scored{h, s})
	}
	sort.SliceStable(res, func(i, j int) bool {
		if res[i].s != res[j].s {
			return res[i].s < res[j].s
		}
		return len(res[i].h.Path) < len(res[j].h.Path)
	})
	out := make([]SearchHit, 0, min(limit, len(res)))
	for i := 0; i < len(res) && i < limit; i++ {
		out = append(out, res[i].h)
	}
	return out, nil
}

// ---- Recently Deleted ---------------------------------------------------

// DeletedItem is a row in Recently Deleted.
type DeletedItem struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	IsDir     bool      `json:"isDir"`
	Size      int64     `json:"size"`
	DeletedAt time.Time `json:"deletedAt"`
	ExpiresAt time.Time `json:"expiresAt"` // the bin is emptied 30 days after a delete
	// origin is the path the item had in the drive (not sent to the app).
	origin string
}

// queuedBin: see fp.QueuedBin.
const queuedBin = fp.QueuedBin

func (e *Engine) queue() *queue.Queue {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.up == nil {
		return nil
	}
	return e.up.q
}

// Trash lists Recently Deleted, newest first: the cloud's bin, and the files
// that were deleted before they uploaded.
func (e *Engine) Trash(ctx context.Context) ([]DeletedItem, error) {
	out, err := e.cloudTrash(ctx)
	if err != nil {
		return nil, err
	}
	if q := e.queue(); q != nil {
		e.mu.Lock()
		for _, f := range q.Bin() {
			it := DeletedItem{ID: queuedBin + f.ID, Name: path.Base(f.Path), Size: f.Size, DeletedAt: f.Deleted,
				ExpiresAt: f.Deleted.Add(queue.DeletedFor), origin: f.Path}
			out = append(out, it)
			e.trashIDs[it.ID] = true
		}
		e.mu.Unlock()
		sort.SliceStable(out, func(i, j int) bool { return out[i].DeletedAt.After(out[j].DeletedAt) })
	}
	return out, nil
}

// restoreQueued puts a file that never uploaded back where it was, or next
// to what is there now.
func (e *Engine) restoreQueued(id string) error {
	q := e.queue()
	t, err := e.fpTreeOrErr()
	if q == nil || err != nil {
		return ErrNotConnected
	}
	entry := strings.TrimPrefix(id, queuedBin)
	for _, f := range q.Bin() {
		if f.ID != entry {
			continue
		}
		p := t.FreePath(f.Path)
		if err := q.Restore(entry, p); err != nil {
			return err
		}
		e.mu.Lock()
		if e.restoredTo == nil {
			e.restoredTo = map[string]string{}
		}
		e.restoredTo[id] = p
		delete(e.trashIDs, id)
		e.mu.Unlock()
		t.Unbury(p)
		e.invalidateIndex()
		return nil
	}
	return badRequest{errors.New("that file isn't kept any more")}
}

func (e *Engine) cloudTrash(ctx context.Context) ([]DeletedItem, error) {
	_, ops, _, err := e.session()
	if err != nil {
		return nil, err
	}
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	if st.Trash != nil {
		return e.appTrash(ctx, st)
	}
	items, err := ops.ListTrash(ctx)
	if err != nil {
		return nil, err
	}
	// Drive lists a deleted folder and, separately, everything that was
	// in it. Show the folder only: restoring it brings the rest back.
	inBin := make(map[string]bool, len(items))
	for _, it := range items {
		inBin[it.ID] = true
	}
	out := []DeletedItem{}
	rejoined := false
	plainIDs, dirs, from := map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, it := range items {
		if it.ParentID != "" && inBin[it.ParentID] || it.PartOf != "" && inBin[it.PartOf] {
			continue
		}
		if d, ok := ops.(*cloud.Drive); ok && it.PartOf != "" {
			if back, err := d.Rejoin(ctx, it.ID, it.PartOf); err != nil {
				log.Printf("put a part of a folder back in: %v", err)
			} else if back {
				rejoined = true
				continue
			}
		}
		var name string
		var derr error
		if it.IsFolder {
			name, derr = st.Cipher.DecryptDirName(it.Name)
		} else {
			name, derr = st.Cipher.DecryptFileName(it.Name)
		}
		plain := derr != nil && e.wasPlain(ctx, st, it.ID, it.ParentID)
		if plain {
			name, plainIDs[it.ID] = it.Name, true
		} else if derr != nil {
			continue // not one of ours, or a different key
		}
		size := it.Size
		if !it.IsFolder && !plain {
			if d, err := st.Cipher.DecryptedSize(it.Size); err == nil {
				size = d
			}
		}
		// Google fills trashedTime only for shared drives, never for My
		// Drive. Use when this Mac deleted the item, or when it first saw
		// it in the bin (the item store keeps both).
		when := it.TrashedAt
		if when.IsZero() {
			when = e.trashedAt(it.ID)
		}
		dirs[it.ID] = it.IsFolder
		if p := e.pathInParent(it.ParentID, name); p != "" {
			from[it.ID] = p
		} else if it.IsFolder && !plain && name == storage.PlainFolder {
			from[it.ID] = name // most likely
		}
		out = append(out, DeletedItem{ID: it.ID, Name: name, IsDir: it.IsFolder, Size: size, DeletedAt: when, ExpiresAt: when.Add(30 * 24 * time.Hour)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeletedAt.After(out[j].DeletedAt) })
	ids := make(map[string]bool, len(out))
	for _, it := range out {
		ids[it.ID] = true
	}
	e.mu.Lock()
	e.trashIDs, e.plainTrash, e.trashDirs, e.trashFrom = ids, plainIDs, dirs, from
	e.mu.Unlock()
	if rejoined {
		e.relist("")
	}
	return out, nil
}

// appTrash lists Recently Deleted for storage that keeps it in the
// person's own folder (R2, B2, Dropbox), newest first.
func (e *Engine) appTrash(ctx context.Context, st *storage.Stack) ([]DeletedItem, error) {
	items, err := st.Trash.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []DeletedItem{}
	for _, it := range items {
		plain, err := st.Trash.PlainPath(it)
		if err != nil {
			continue // not one of ours, or a different key
		}
		size := it.Size
		if !it.Dir {
			size = st.FileSize(it.Path, it.Size)
		}
		out = append(out, DeletedItem{ID: it.ID, Name: path.Base(plain), IsDir: it.Dir, Size: size,
			DeletedAt: it.DeletedAt, ExpiresAt: it.DeletedAt.Add(storage.TrashRetention), origin: plain})
	}
	ids := make(map[string]bool, len(out))
	for _, it := range out {
		ids[it.ID] = true
	}
	from, plainIDs := map[string]string{}, map[string]bool{}
	for _, it := range items {
		if p, err := st.Trash.PlainPath(it); err == nil {
			from[it.ID], plainIDs[it.ID] = p, st.RawPlain(it.Path)
		}
	}
	e.mu.Lock()
	e.trashIDs, e.plainTrash, e.trashFrom = ids, plainIDs, from
	e.mu.Unlock()
	return out, nil
}

// pathInParent is where an item is or was, if its folder is still there.
func (e *Engine) pathInParent(parentID, name string) string {
	e.mu.Lock()
	s := e.fpStore
	e.mu.Unlock()
	if s == nil || parentID == "" {
		return ""
	}
	if r, err := s.ByDriveID(parentID); err == nil && r.Dir && r.Path != "" {
		return r.Path + "/" + name
	}
	return ""
}

// deletedFrom is the path a deleted item had, "" if nobody knows.
func (e *Engine) deletedFrom(id string) string {
	e.mu.Lock()
	p, s := e.trashFrom[id], e.fpStore
	e.mu.Unlock()
	if p == "" && s != nil {
		if r, err := s.ByDriveID(id); err == nil {
			p = r.Origin
		}
	}
	return p
}

func (e *Engine) listedInTrash(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.trashIDs[id] {
		return badRequest{errors.New("that item isn't in Recently Deleted; refresh the list and try again")}
	}
	return nil
}

func (e *Engine) setErr(err error) {
	e.mu.Lock()
	e.lastErr = err.Error()
	e.mu.Unlock()
}

// RestoreDeleted puts an item back where it was.
func (e *Engine) RestoreDeleted(ctx context.Context, id string) error {
	if err := e.restoreDeleted(ctx, id); err != nil {
		return err
	}
	e.fpSyncBin()
	e.fpResyncAll()
	return nil
}

// restoreDeleted does the restore and leaves the item store alone. Finder's
// Put Back brings the item store up to date itself, in its own order.
func (e *Engine) restoreDeleted(ctx context.Context, id string) error {
	_, ops, _, err := e.session()
	if err != nil {
		return err
	}
	if err := e.listedInTrash(id); err != nil {
		return err
	}
	if strings.HasPrefix(id, queuedBin) {
		return e.restoreQueued(id)
	}
	st, err := e.stackOrErr()
	if err != nil {
		return err
	}
	if err := e.otherKind(st, id, e.deletedFrom(id)); err != nil {
		return err
	}
	if st.Trash != nil {
		p, err := st.Trash.Restore(ctx, id)
		if err != nil {
			return err
		}
		e.mu.Lock()
		if e.restoredTo == nil {
			e.restoredTo = map[string]string{}
		}
		e.restoredTo[id] = p
		delete(e.trashIDs, id)
		e.mu.Unlock()
		if t, err := e.fpTreeOrErr(); err == nil {
			t.Unbury(p) // a delete a moment ago still hides the path
		}
	} else {
		from := e.deletedFrom(id)
		if err := ops.Restore(ctx, id); err != nil {
			return err
		}
		// Deleted a moment ago, it would stay hidden for a while.
		if t, err := e.fpTreeOrErr(); err == nil {
			t.Unbury(from)
		}
		if e.isTrashDir(id) {
			e.relist(from)
		}
		// Google lets two items have one name, and only one would show.
		if d, ok := ops.(interface {
			SeparateTwin(context.Context, string, func(string) (string, error)) (string, error)
		}); ok {
			at, err := d.SeparateTwin(ctx, id, e.restoredName(st, id))
			if err == nil && at != "" {
				_, raw, _ := strings.Cut(at, "/"+storage.DataFolder+"/")
				err = st.AcceptUnder(ctx, raw)
			}
			if err != nil {
				return fmt.Errorf("it was put back, but has the same name as another item: %w", err)
			}
		}
	}
	st.VFS.FlushDirCache()
	e.invalidateIndex()
	return nil
}

// DeleteForever removes an item from Recently Deleted for good.
func (e *Engine) DeleteForever(ctx context.Context, id string) error {
	_, ops, _, err := e.session()
	if err != nil {
		return err
	}
	if err := e.listedInTrash(id); err != nil {
		return err
	}
	if strings.HasPrefix(id, queuedBin) {
		q := e.queue()
		if q == nil {
			return ErrNotConnected
		}
		if err := q.Forever(strings.TrimPrefix(id, queuedBin)); err != nil {
			return err
		}
	} else if st, err := e.stackOrErr(); err == nil && st.Trash != nil {
		if err := st.Trash.DeleteForever(ctx, id); err != nil {
			return err
		}
	} else if err := ops.DeleteForever(ctx, id); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.trashIDs, id)
	e.mu.Unlock()
	e.fpSyncBin()
	return nil
}

// DeleteForeverMany removes several items from Recently Deleted for good,
// four at a time. It returns the ones that failed (Path holds the ID).
func (e *Engine) DeleteForeverMany(ctx context.Context, ids []string) ([]DeleteFailure, error) {
	if _, _, _, err := e.session(); err != nil {
		return nil, err
	}
	failed := []DeleteFailure{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := e.DeleteForever(ctx, id); err != nil {
				mu.Lock()
				failed = append(failed, DeleteFailure{Path: id, Error: err.Error(), err: err})
				mu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	return failed, nil
}

// ---- versions -----------------------------------------------------------

// Version is one saved version of a file.
type Version struct {
	ID       string    `json:"id"`
	Modified time.Time `json:"modified"`
	Size     int64     `json:"size"`
	Current  bool      `json:"current"`
}

func (e *Engine) fileID(p string) (string, error) {
	st, err := e.stackOrErr()
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	up := e.up
	e.mu.Unlock()
	if up != nil {
		if q, ok := up.q.At(clean(p)); ok {
			if q.Cloud == nil {
				return "", errors.New("this file hasn't finished uploading yet")
			}
			if q.Cloud.DriveID != "" {
				return q.Cloud.DriveID, nil
			}
		}
	}
	n, err := st.VFS.Stat(clean(p))
	if err != nil {
		return "", err
	}
	if n.IsDir() {
		return "", errors.New("folders don't have versions")
	}
	o, ok := n.DirEntry().(fs.Object)
	if !ok || o == nil {
		return "", errors.New("this file hasn't finished uploading yet")
	}
	id, ok := o.(fs.IDer)
	if !ok || id.ID() == "" {
		return "", errors.New("versions are only kept in Google Drive")
	}
	return id.ID(), nil
}

// Versions lists a file's versions, newest first.
func (e *Engine) Versions(ctx context.Context, p string) ([]Version, error) {
	_, ops, _, err := e.session()
	if err != nil {
		return nil, err
	}
	st, err := e.stackOrErr()
	if err != nil {
		return nil, err
	}
	id, err := e.fileID(p)
	if err != nil {
		return nil, err
	}
	revs, err := ops.Revisions(ctx, id)
	if err != nil {
		return nil, err
	}
	out := []Version{}
	for i, r := range revs {
		size := r.Size
		if d, err := st.Cipher.DecryptedSize(r.Size); err == nil && !st.Plain(clean(p)) {
			size = d
		}
		out = append(out, Version{ID: r.ID, Modified: r.Modified, Size: size, Current: i == len(revs)-1})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out, nil
}

// RestoreVersion brings back an old version, either in place (the current
// one stays in the history) or as a copy next to the file.
func (e *Engine) RestoreVersion(ctx context.Context, p, revisionID string, asCopy bool) (string, error) {
	_, ops, _, err := e.session()
	if err != nil {
		return "", err
	}
	st, err := e.stackOrErr()
	if err != nil {
		return "", err
	}
	p = clean(p)
	id, err := e.fileID(p)
	if err != nil {
		return "", err
	}
	revs, err := ops.Revisions(ctx, id)
	if err != nil {
		return "", err
	}
	var when time.Time
	for _, r := range revs {
		if r.ID == revisionID {
			when = r.Modified
		}
	}
	if when.IsZero() {
		return "", errors.New("that version is gone")
	}
	rc, err := ops.OpenRevision(ctx, id, revisionID)
	if err != nil {
		return "", err
	}
	plain := rc
	if !st.Plain(p) {
		if plain, err = st.Cipher.DecryptData(rc); err != nil {
			rc.Close()
			return "", err
		}
	}
	defer plain.Close()
	dst := p
	if asCopy {
		ext := path.Ext(p)
		dst = strings.TrimSuffix(p, ext) + " (" + when.Local().Format("2006-01-02 15.04") + ")" + ext
	}
	t, err := e.fpTreeOrErr()
	if err != nil {
		return "", err
	}
	rec, err := t.Lookup(ctx, p)
	if err != nil {
		return "", err
	}
	// Like a save in Finder: whole on this Mac first, then uploaded.
	if asCopy {
		if rec, err = t.CreateFile(ctx, rec.Parent, path.Base(dst), plain, -1, when); err == nil {
			dst = rec.Path
		}
	} else {
		_, _, err = t.WriteContent(ctx, rec.ID, "", plain, -1, time.Now())
	}
	if err != nil {
		return "", err
	}
	e.invalidateIndex()
	e.fpResync(dst)
	return dst, nil
}

// stagingMaxAge is how long a decrypted file stays in the staging cache
// once nothing uses it. Uploads stay until Drive has them, whatever this is.
const stagingMaxAge = time.Hour

// ---- Offline ("Kept on this Mac") --------------------------------------
//
// Keep on This Mac is the File Provider pin (PRD 6.6): the item store marks
// the item pinned, the extension reports it as Keep Downloaded, and macOS
// downloads it and never evicts it. The engine keeps no copies of its own.

// legacyPinsFile is the pin list older builds kept; it is read once to
// carry the pins over, then removed.
func (e *Engine) legacyPinsFile(vaultID string) string {
	return filepath.Join(e.cfg.SupportDir, "offline-"+vaultID+".json")
}

// migratePins moves an older build's pin list into the item store.
func (e *Engine) migratePins(ctx context.Context, t *fp.Tree, vaultID string) {
	f := e.legacyPinsFile(vaultID)
	b, err := os.ReadFile(f)
	if err != nil {
		return
	}
	var list []string
	if json.Unmarshal(b, &list) == nil {
		for _, p := range list {
			if r, err := t.Lookup(ctx, clean(p)); err == nil {
				_, _ = t.SetPinned(r.ID, true)
			}
		}
	}
	if ctx.Err() == nil {
		_ = os.Remove(f)
	}
}

// isPinned reports whether p or a folder above it is kept on this Mac.
func (e *Engine) isPinned(p string) bool {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return false
	}
	for q := clean(p); ; q = path.Dir(q) {
		if q == "." || q == "/" {
			q = ""
		}
		if r, err := t.S.ByPath(q); err == nil && r.Pinned {
			return true
		}
		if q == "" {
			return false
		}
	}
}

// Offline lists folders and files kept on this Mac.
func (e *Engine) Offline() []string {
	out := []string{}
	t, err := e.fpTreeOrErr()
	if err != nil {
		return out
	}
	recs, err := t.S.Pinned()
	if err != nil {
		return out
	}
	for _, r := range recs {
		if r.Trashed.IsZero() {
			out = append(out, r.Path)
		}
	}
	sort.Strings(out)
	return out
}

// SetOffline keeps (or stops keeping) a file or folder on this Mac. The
// app then asks macOS to download it; Finder shows the same state as
// Keep Downloaded.
func (e *Engine) SetOffline(p string, keep bool) error {
	_, failed, err := e.SetOfflineMany(context.Background(), []string{p}, keep)
	if err == nil && len(failed) > 0 {
		err = failed[0].err
	}
	return err
}

// OfflineItem is a path SetOfflineMany changed and its Finder item ID.
type OfflineItem struct {
	Path string `json:"path"`
	ID   string `json:"id"`
}

// SetOfflineMany does SetOffline for many paths in one request and hands
// back each item's Finder ID, so the app doesn't look them up one by one.
func (e *Engine) SetOfflineMany(ctx context.Context, paths []string, keep bool) ([]OfflineItem, []DeleteFailure, error) {
	t, err := e.fpTreeOrErr()
	if err != nil {
		return nil, nil, err
	}
	done, failed := []OfflineItem{}, []DeleteFailure{}
	for _, p := range paths {
		r, err := t.Lookup(ctx, clean(p))
		if err == nil {
			_, err = t.SetPinned(r.ID, keep)
		}
		if err != nil {
			failed = append(failed, DeleteFailure{Path: p, Error: err.Error(), err: err})
			continue
		}
		done = append(done, OfflineItem{Path: p, ID: r.ID})
	}
	return done, failed, nil
}
