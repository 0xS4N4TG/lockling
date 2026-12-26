// Package storage builds Sealdrive's rclone stack:
//
//	Finder -> File Provider extension -> /fp API -> rclone VFS (staging cache) -> crypt -> gate -> Google Drive
//
// In Drive, encrypted files live in "Sealdrive/data" in My Drive, and
// vault.json (the sealed master key) lives in the hidden app data folder.
package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/gate"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/integrity"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
	"github.com/rclone/rclone/backend/b2"
	"github.com/rclone/rclone/backend/crypt"
	"github.com/rclone/rclone/backend/drive"
	"github.com/rclone/rclone/backend/dropbox"
	"github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

// Names used inside rclone. They only matter for the cache layout.
const (
	baseName  = "sdbase"
	dataName  = "sddata"
	trashName = "sdtrash"
	cryptName = "sealdrive"
	// DataFolder is where encrypted files live, inside the top folder.
	DataFolder = "data"
)

// Backend says where the files are kept.
type Backend struct {
	R2        *r2.Bucket
	R2Account string
	R2Bucket  string

	// Backblaze B2: an application key and the bucket to use.
	B2KeyID  string
	B2Key    string
	B2Bucket string
	// B2Endpoint is only set by tests.
	B2Endpoint string

	// Dropbox: the public app key. The sign-in token is in TokenJSON and
	// refreshed tokens go to OnToken, as with Google.
	DropboxAppKey string

	// Google Drive (normal use).
	ClientID     string
	ClientSecret string
	TokenJSON    string // oauth2 token as JSON, from sign-in
	TopFolder    string // folder in My Drive, default "Sealdrive"
	// OnToken is called when rclone refreshes the token.
	OnToken func(tokenJSON string)
	// TrashFolder deletes a folder that Google refuses to delete in one go.
	TrashFolder func(ctx context.Context, id string) error

	// LocalDir, when set, keeps everything in a local folder instead of
	// Google Drive. For development and tests only.
	LocalDir string
}

func (b *Backend) top() string {
	if b.TopFolder == "" {
		return "Sealdrive"
	}
	return strings.Trim(b.TopFolder, "/")
}

// IsLocal reports whether this is the local test backend.
func (b *Backend) IsLocal() bool { return b.LocalDir != "" }

// withDefaults returns a config mapper for a backend type that reads the
// given values first and the backend's defaults after that. It never
// touches an rclone config file. Values rclone writes back (the refreshed
// Google token) go to onSet.
func withDefaults(backendType string, values configmap.Simple, onSet func(key, value string)) (configmap.Mapper, error) {
	ri, err := fs.Find(backendType)
	if err != nil {
		return nil, err
	}
	m := configmap.New()
	m.AddGetter(values, configmap.PriorityNormal)
	m.AddGetter(defaultsGetter{ri.Options}, configmap.PriorityDefault)
	m.AddSetter(setterFunc(func(key, value string) {
		values.Set(key, value)
		if onSet != nil {
			onSet(key, value)
		}
	}))
	return m, nil
}

type defaultsGetter struct{ opts fs.Options }

func (d defaultsGetter) Get(key string) (string, bool) {
	o := d.opts.Get(key)
	if o == nil {
		return "", false
	}
	return o.String(), true
}

type setterFunc func(key, value string)

func (f setterFunc) Set(key, value string) { f(key, value) }

func (b *Backend) newFs(ctx context.Context, name, root string) (fs.Fs, error) {
	return b.newFsIn(ctx, name, root, "")
}

func (b *Backend) newFsIn(ctx context.Context, name, root, rootFolderID string) (fs.Fs, error) {
	// rclone keeps this for renewing the sign-in, an hour from now. By then
	// the request it came with has ended.
	ctx = context.WithoutCancel(ctx)
	if b.IsLocal() {
		dir := filepath.Join(b.LocalDir, filepath.FromSlash(root))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		m, err := withDefaults("local", configmap.Simple{}, nil)
		if err != nil {
			return nil, err
		}
		f, err := local.NewFs(ctx, name, dir, m)
		if err != nil || name != dataName {
			return f, err
		}
		return newLocalPurge(f, dir), nil
	}
	if b.R2 != nil {
		return b.R2.Fs(name, root), nil
	}
	if b.B2Bucket != "" {
		return b.newB2Fs(ctx, name, root)
	}
	if b.DropboxAppKey != "" {
		return b.newDropboxFs(ctx, name, root)
	}
	if b.ClientID == "" || b.TokenJSON == "" {
		return nil, errors.New("not signed in to Google")
	}
	values := configmap.Simple{
		"client_id":     b.ClientID,
		"client_secret": b.ClientSecret,
		"scope":         "drive.file",
		"token":         b.TokenJSON,
		// Deleted files go to Drive's trash, which is what Recently
		// Deleted shows and restores from.
		"use_trash": "true",
		// rclone allows 10 requests a second by default, from a time when
		// Google did too. A person may now use 325,000 units a minute; a new
		// file costs 150. When Google objects, rclone still slows down.
		"pacer_min_sleep": "20ms",
		// Bigger pieces for big files: one request each.
		"chunk_size": "32M",
		// Keep the encrypted blobs away from Google Docs conversion.
		"skip_gdocs": "true",
	}
	if rootFolderID != "" {
		values["root_folder_id"] = rootFolderID
	}
	if rootFolderID == "appDataFolder" {
		// The hidden app folder has no bin: delete old manifest parts for good.
		values["use_trash"] = "false"
	}
	m, err := withDefaults("drive", values, func(key, value string) {
		if key == "token" && b.OnToken != nil {
			b.OnToken(value)
		}
	})
	if err != nil {
		return nil, err
	}
	return drive.NewFs(ctx, name, root, m)
}

func (b *Backend) b2Values() configmap.Simple {
	values := configmap.Simple{
		"account": b.B2KeyID,
		"key":     b.B2Key,
		// B2 normally keeps a hidden copy of every deleted file. Lockling
		// deletes the file for real. TidyB2 clears older versions of files
		// that were replaced.
		"hard_delete": "true",
		// Smaller parts than rclone's 96M default, so a few uploads at
		// once stay well under a gigabyte of memory.
		"chunk_size":    "32M",
		"upload_cutoff": "32M",
	}
	if b.B2Endpoint != "" {
		values["endpoint"] = b.B2Endpoint
	}
	return values
}

// B2BucketNames lists the buckets the key can see.
func (b *Backend) B2BucketNames(ctx context.Context) ([]string, error) {
	m, err := withDefaults("b2", b.b2Values(), nil)
	if err != nil {
		return nil, err
	}
	f, err := b2.NewFs(ctx, baseName, "", m)
	if err != nil {
		return nil, err
	}
	entries, err := f.List(ctx, "")
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok {
			names = append(names, d.Remote())
		}
	}
	return names, nil
}

// newB2Fs opens a folder in the B2 bucket with the empty folders Finder
// needs.
func (b *Backend) newB2Fs(ctx context.Context, name, root string) (fs.Fs, error) {
	f, err := b.newB2Raw(ctx, name, root)
	if err != nil {
		return nil, err
	}
	return newMarkerFs(ctx, f), nil
}

// newB2Raw opens a folder in the B2 bucket. rclone's b2 backend takes the
// bucket as the first part of the path.
func (b *Backend) newB2Raw(ctx context.Context, name, root string) (fs.Fs, error) {
	if b.B2KeyID == "" || b.B2Key == "" {
		return nil, errors.New("not signed in to Backblaze")
	}
	m, err := withDefaults("b2", b.b2Values(), nil)
	if err != nil {
		return nil, err
	}
	f, err := b2.NewFs(ctx, name, b.B2Bucket+"/"+strings.Trim(root, "/"), m)
	if err != nil {
		return nil, err
	}
	// A listing makes rclone remember that the bucket exists. Without it
	// the first upload tries to create the bucket, which a key without the
	// writeBuckets capability may not do, and which would quietly make a
	// new bucket if the name were wrong.
	if _, err := f.List(ctx, ".lockling-probe"); err != nil {
		if errors.Is(err, fs.ErrorDirNotFound) {
			return nil, fmt.Errorf("bucket %q not found: %w", b.B2Bucket, err)
		}
		return nil, err
	}
	return f, nil
}

// TidyB2 deletes the older versions B2 keeps of files that were replaced,
// and hidden and unfinished leftovers. Replacing a file in B2 keeps the old
// copy (and bills for it) until it is deleted by version. It does nothing
// for other providers.
func (b *Backend) TidyB2(ctx context.Context, f fs.Fs) error {
	if b.B2Bucket == "" {
		return nil
	}
	if do := f.Features().CleanUp; do != nil {
		return do(ctx)
	}
	return nil
}

// newDropboxFs opens a folder in the Lockling app folder of the person's
// Dropbox.
func (b *Backend) newDropboxFs(ctx context.Context, name, root string) (fs.Fs, error) {
	if b.TokenJSON == "" {
		return nil, errors.New("not signed in to Dropbox")
	}
	values := configmap.Simple{
		// Our own app key replaces rclone's. A public app has no secret.
		"client_id": b.DropboxAppKey,
		"token":     b.TokenJSON,
	}
	m, err := withDefaults("dropbox", values, func(key, value string) {
		if key == "token" && b.OnToken != nil {
			b.OnToken(value)
		}
	})
	if err != nil {
		return nil, err
	}
	return dropbox.NewFs(ctx, name, strings.Trim(root, "/"), m)
}

// localPurge gives the local test backend the one-call folder delete
// Google Drive has (rclone's local backend has none), so development and
// the tests delete folders the way the real drive does.
type localPurge struct {
	fs.Fs
	dir      string
	features *fs.Features
}

func newLocalPurge(f fs.Fs, dir string) *localPurge {
	l := &localPurge{Fs: f, dir: dir}
	feat := *f.Features()
	feat.Purge = l.Purge
	l.features = &feat
	return l
}

// Features returns the local backend's features plus Purge.
func (l *localPurge) Features() *fs.Features { return l.features }

// Purge deletes a folder and everything in it.
func (l *localPurge) Purge(ctx context.Context, dir string) error {
	p := filepath.Join(l.dir, filepath.FromSlash(dir))
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return fs.ErrorDirNotFound
	}
	return os.RemoveAll(p)
}

// AppTrash reports whether deleted files go to a Recently Deleted folder
// inside the person's own storage (see trash.go), because the provider has
// no bin of its own.
func (b *Backend) AppTrash() bool {
	return !b.IsLocal() && b.Provider() != Google && b.Provider().Capabilities().RecentlyDeleted
}

// newRawFs opens a folder of an R2, B2 or Dropbox store as the backend
// itself shows it, with nothing wrapped around it.
func (b *Backend) newRawFs(ctx context.Context, name, root string) (fs.Fs, error) {
	ctx = context.WithoutCancel(ctx) // see newFsIn
	switch {
	case b.R2 != nil:
		return b.R2.Fs(name, root), nil
	case b.B2Bucket != "":
		return b.newB2Raw(ctx, name, root)
	case b.DropboxAppKey != "":
		return b.newDropboxFs(ctx, name, root)
	}
	return nil, errors.New("this storage has no Recently Deleted folder")
}

// newDataFs opens the data folder. With Recently Deleted kept in the
// store itself, deletes in it move files to the trash folder instead of
// removing them.
func (b *Backend) newDataFs(ctx context.Context, dataRoot string) (fs.Fs, *trashStore, error) {
	if !b.AppTrash() {
		f, err := b.newFs(ctx, dataName, dataRoot)
		return f, nil, err
	}
	data, err := b.newRawFs(ctx, dataName, dataRoot)
	if err != nil {
		return nil, nil, err
	}
	top, err := b.newRawFs(ctx, trashName, b.top())
	if err != nil {
		return nil, nil, err
	}
	store := newTrashStore(data, top, b.Provider() != Dropbox)
	var f fs.Fs = newTrashFs(ctx, store)
	if b.Provider() == Backblaze {
		f = newMarkerFs(ctx, f)
	}
	return f, store, nil
}

// AppData opens Sealdrive's hidden app folder in Drive (Drive's
// "appDataFolder", which only this app can see and which does not show in
// the user's file list). It holds vault.json.
func (b *Backend) AppData(ctx context.Context) (fs.Fs, error) {
	if b.IsLocal() {
		return b.newFs(ctx, baseName, ".appdata")
	}
	if b.Provider() != Google {
		return b.newFs(ctx, baseName, b.top()+"/.appdata")
	}
	return b.newFsIn(ctx, baseName, "", "appDataFolder")
}

// ReadVault reads vault.json. It returns (nil, nil) when there is none yet.
func ReadVault(ctx context.Context, base fs.Fs) (*vault.File, error) {
	o, err := base.NewObject(ctx, vault.FileName)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return nil, err
	}
	return vault.Unmarshal(b)
}

// ErrVaultExists means vault.json is already in Drive and a new one would
// replace it.
var ErrVaultExists = errors.New("this storage location already has a Lockling key")

// WriteVault writes vault.json. With create set it refuses to replace one
// that is already there, so setting up never overwrites an existing key.
func WriteVault(ctx context.Context, base fs.Fs, v *vault.File, create bool) error {
	b, err := v.Marshal()
	if err != nil {
		return err
	}
	src := object.NewStaticObjectInfo(vault.FileName, time.Now(), int64(len(b)), true, nil, base)
	o, err := base.NewObject(ctx, vault.FileName)
	switch {
	case err == nil && create:
		return ErrVaultExists
	case err == nil:
		return o.Update(ctx, bytes.NewReader(b), src)
	case !errors.Is(err, fs.ErrorObjectNotFound) && !errors.Is(err, fs.ErrorDirNotFound):
		return err
	}
	_, err = base.Put(ctx, bytes.NewReader(b), src)
	return err
}

// VaultObjectID returns the Drive file ID of vault.json, or "" when it has
// none (the local test backend).
func VaultObjectID(ctx context.Context, base fs.Fs) string {
	o, err := base.NewObject(ctx, vault.FileName)
	if err != nil {
		return ""
	}
	if id, ok := o.(fs.IDer); ok {
		return id.ID()
	}
	return ""
}

// MarkerName is a small plain file next to the data folder. It holds no
// secret, only which vault the data belongs to, so a missing or replaced
// vault.json can be noticed instead of quietly starting a new drive.
const MarkerName = "sealdrive.json"

// Marker is the content of MarkerName.
type Marker struct {
	Format    string    `json:"format"`
	VaultID   string    `json:"vaultId"`
	CreatedAt time.Time `json:"createdAt"`
}

// Top opens Sealdrive's top folder in My Drive (it holds the data folder
// and the marker).
func (b *Backend) Top(ctx context.Context) (fs.Fs, error) {
	return b.newFs(ctx, "sdtop", b.top())
}

// HasData reports whether the encrypted data folder holds anything.
func HasData(ctx context.Context, top fs.Fs) (bool, error) {
	entries, err := top.List(ctx, DataFolder)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

// ReadMarker reads the marker. It returns (nil, nil) when there is none.
func ReadMarker(ctx context.Context, top fs.Fs) (*Marker, error) {
	o, err := top.NewObject(ctx, MarkerName)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 64<<10))
	if err != nil {
		return nil, err
	}
	var m Marker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", MarkerName, err)
	}
	return &m, nil
}

// WriteMarker writes the marker for a new vault.
func WriteMarker(ctx context.Context, top fs.Fs, vaultID string) error {
	b, err := json.MarshalIndent(Marker{Format: "sealdrive-marker-v1", VaultID: vaultID, CreatedAt: time.Now().UTC()}, "", "  ")
	if err != nil {
		return err
	}
	src := object.NewStaticObjectInfo(MarkerName, time.Now(), int64(len(b)), true, nil, top)
	if o, err := top.NewObject(ctx, MarkerName); err == nil {
		return o.Update(ctx, bytes.NewReader(b), src)
	}
	_, err = top.Put(ctx, bytes.NewReader(b), src)
	return err
}

// Options tune the file layer.
type Options struct {
	CacheDir     string        // where decrypted cached data is kept
	CacheMaxSize fs.SizeSuffix // 0 = no limit
	CacheMaxAge  time.Duration // how long unused cached files stay
	WriteBack    time.Duration // wait after a file closes before uploading
	ReadOnly     bool
	Plain        bool // PlainFolder isn't encrypted
	// Tracker, when set, is told about every change and checks every
	// download (see package integrity).
	Tracker gate.Tracker
}

// Stack is an opened, decrypted view of the drive.
type Stack struct {
	// Trash is Recently Deleted for stores with no bin of their own
	// (R2, B2, Dropbox); nil for Google Drive, which has one.
	Trash     *Trash
	Crypt     fs.Fs // everything in the drive, also what isn't encrypted
	Cipher    *crypt.Cipher
	Gate      *gate.Fs
	VFS       *vfs.VFS
	cacheRoot string
	cacheDir  string
	maxName   int
	maxPath   int
	names     *names
	plainMu   sync.Mutex
	plainID   string
	readBack  sync.Map // files without a checksum that were compared in full
}

// Open builds the stack for a master key.
func Open(ctx context.Context, b *Backend, master vault.MasterKey, ctl *gate.Controller, opt Options) (*Stack, error) {
	if opt.CacheDir != "" {
		if err := os.MkdirAll(opt.CacheDir, 0o700); err != nil {
			return nil, err
		}
		if err := config.SetCacheDir(opt.CacheDir); err != nil {
			return nil, err
		}
	}
	dataRoot := b.top() + "/" + DataFolder
	data, trashed, err := b.newDataFs(ctx, dataRoot)
	if err != nil {
		return nil, fmt.Errorf("open drive: %w", err)
	}
	g := gate.Wrap(ctx, data, ctl)
	if opt.Tracker != nil {
		tracker := encryptedOnly{opt.Tracker}
		g.SetTracker(tracker)
		if trashed != nil {
			trashed.setTracker(tracker)
		}
	}
	remote := dataName + ":" + dataRoot
	if b.IsLocal() {
		remote = dataName + ":" + filepath.ToSlash(filepath.Join(b.LocalDir, filepath.FromSlash(dataRoot)))
	} else {
		// Use the name rclone itself gives the backend. For B2 it starts
		// with the bucket, and a name that differs from the one the
		// backend registers under leaves a stale entry behind: after
		// signing out of B2 and into Dropbox, crypt would find B2's
		// files layer.
		remote = fs.ConfigString(g)
	}
	// Register the gated backend so crypt finds it by name instead of
	// looking for an rclone config file.
	cache.Put(remote, g)
	cache.Pin(g)

	pass, salt := master.CryptSecrets()
	cvals := configmap.Simple{
		"remote":                    remote,
		"password":                  obscure.MustObscure(pass),
		"password2":                 obscure.MustObscure(salt),
		"filename_encryption":       "standard",
		"directory_name_encryption": "true",
		"filename_encoding":         "base32",
	}
	cm, err := withDefaults("crypt", cvals, nil)
	if err != nil {
		return nil, err
	}
	cf, err := crypt.NewFs(ctx, cryptName, "", cm)
	if err != nil {
		return nil, fmt.Errorf("open encryption layer: %w", err)
	}
	cipher, err := crypt.NewCipher(cm)
	if err != nil {
		return nil, err
	}

	n := &names{c: cipher}
	n.on.Store(opt.Plain)
	all := newMixedFs(cf.(*crypt.Fs), g, n)
	if b.Provider() == Google && !b.IsLocal() {
		all.trashFolder = b.TrashFolder
	}

	vopt := vfscommon.Opt // global defaults
	vopt.CacheMode = vfscommon.CacheModeFull
	vopt.CacheMaxSize = opt.CacheMaxSize
	if opt.CacheMaxSize == 0 {
		vopt.CacheMaxSize = -1
	}
	vopt.CacheMaxAge = fs.Duration(opt.CacheMaxAge)
	if opt.CacheMaxAge == 0 {
		vopt.CacheMaxAge = fs.Duration(30 * 24 * time.Hour)
	}
	vopt.WriteBack = fs.Duration(opt.WriteBack)
	if opt.WriteBack == 0 {
		vopt.WriteBack = fs.Duration(5 * time.Second)
	}
	vopt.ReadOnly = opt.ReadOnly
	vopt.DirCacheTime = fs.Duration(time.Minute)
	vopt.PollInterval = fs.Duration(30 * time.Second)
	vopt.CachePollInterval = fs.Duration(30 * time.Second)
	vopt.ReadAhead = 8 * fs.Mebi
	vopt.UID = uint32(os.Getuid())
	vopt.GID = uint32(os.Getgid())
	vopt.Umask = 0o077
	vopt.DirPerms = 0o777
	vopt.FilePerms = 0o666
	vopt.Init(ctx)
	v := vfs.New(ctx, all, &vopt)

	root := filepath.Join(config.GetCacheDir(), "vfs", filepath.FromSlash(encoder.OS.FromStandardPath(cryptName)))
	st := &Stack{Crypt: all, names: n, Cipher: cipher, Gate: g, VFS: v, cacheRoot: root, cacheDir: config.GetCacheDir()}
	st.maxName, st.maxPath = b.limits()
	if trashed != nil {
		st.Trash = &Trash{s: trashed, names: n}
	}
	return st, nil
}

// CachedBytes reports how many bytes of a file (path inside the drive)
// are stored on this Mac right now. It reads the sparse cache file's
// allocated blocks, so a file that is only in the cloud reports 0.
func (s *Stack) CachedBytes(name string) uint64 {
	p := filepath.Join(s.cacheRoot, filepath.FromSlash(encoder.OS.FromStandardPath(strings.TrimPrefix(name, "/"))))
	return allocated(p)
}

// CacheRoot is where decrypted cached data lives.
func (s *Stack) CacheRoot() string { return s.cacheRoot }

// DecryptPath turns a backend (encrypted) path into the name people see.
func (s *Stack) DecryptPath(remote string) string {
	if p, err := s.names.decFile(remote); err == nil {
		return p
	}
	return remote
}

// Close shuts the drive down and deletes the decrypted copies made for
// reading. Uploads don't go through the VFS (see package queue), but should
// a file be waiting in its cache all the same, it stays and is counted.
func (s *Stack) Close(timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	for pendingUploads(s.VFS) > 0 && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	s.VFS.Shutdown()
	waiting, err := ClearUploaded(s.cacheDir)
	if err != nil {
		fs.Errorf(nil, "clear the cache: %v", err)
	}
	return waiting
}

func pendingUploads(v *vfs.VFS) int {
	st := v.Stats()
	dc, ok := st["diskCache"].(map[string]any)
	if !ok {
		if p, ok2 := st["diskCache"].(interface{ GetInt64(string) (int64, error) }); ok2 {
			a, _ := p.GetInt64("uploadsInProgress")
			b, _ := p.GetInt64("uploadsQueued")
			return int(a + b)
		}
		return 0
	}
	var n int
	for _, k := range []string{"uploadsInProgress", "uploadsQueued"} {
		switch x := dc[k].(type) {
		case int:
			n += x
		case int64:
			n += int(x)
		}
	}
	return n
}

// PendingUploads is the number of files waiting to upload or uploading.
func (s *Stack) PendingUploads() int { return pendingUploads(s.VFS) }

// ensure operations is linked (used by callers through this package).
var _ = operations.Copy

// ManifestStore keeps the integrity manifest in the app data folder.
type ManifestStore struct{ F fs.Fs }

// Get reads a file.
func (s ManifestStore) Get(ctx context.Context, name string) ([]byte, error) {
	o, err := s.F.NewObject(ctx, name)
	if errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound) {
		return nil, integrity.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, 256<<20))
}

// Put writes a file, replacing one with the same name.
func (s ManifestStore) Put(ctx context.Context, name string, b []byte) error {
	src := object.NewStaticObjectInfo(name, time.Now(), int64(len(b)), true, nil, s.F)
	if o, err := s.F.NewObject(ctx, name); err == nil {
		return o.Update(ctx, bytes.NewReader(b), src)
	}
	put := s.F.Put
	if fresh := s.F.Features().PutUnchecked; fresh != nil {
		put = fresh // Put would look for the file once more
	}
	_, err := put(ctx, bytes.NewReader(b), src)
	return err
}

// Delete removes a file.
func (s ManifestStore) Delete(ctx context.Context, name string) error {
	o, err := s.F.NewObject(ctx, name)
	if err != nil {
		return nil
	}
	return o.Remove(ctx)
}

// List lists the files.
func (s ManifestStore) List(ctx context.Context) ([]integrity.Item, error) {
	entries, err := s.F.List(ctx, "")
	if errors.Is(err, fs.ErrorDirNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []integrity.Item
	for _, e := range entries {
		if o, ok := e.(fs.Object); ok {
			out = append(out, integrity.Item{Name: o.Remote(), ModTime: o.ModTime(ctx)})
		}
	}
	return out, nil
}

// ListData lists every encrypted file under the data folder with its
// encrypted size, for integrity checks. It goes around the gate. Files that
// aren't encrypted are left out.
func (s *Stack) ListData(ctx context.Context, fn func(remote string, size int64) error) error {
	return operations.ListFn(ctx, s.Gate.UnWrap(), func(o fs.Object) {
		if plainRaw(o.Remote()) {
			return
		}
		if err := fn(o.Remote(), o.Size()); err != nil {
			fs.Errorf(nil, "integrity list: %v", err)
		}
	})
}

// ReadHeader reads the first bytes of an encrypted file without the
// gate's check (used to fill in the manifest).
func (s *Stack) ReadHeader(ctx context.Context, remote string) ([]byte, error) {
	o, err := s.Gate.UnWrap().NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	rc, err := o.Open(ctx, &fs.RangeOption{Start: 0, End: integrity.HeaderSize - 1})
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	b := make([]byte, integrity.HeaderSize)
	n, err := io.ReadFull(rc, b)
	if err != nil && n < integrity.HeaderSize {
		return b[:n], nil
	}
	return b, nil
}
