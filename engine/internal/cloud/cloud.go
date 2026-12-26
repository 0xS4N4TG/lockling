// Package cloud talks to the Google Drive API for the things rclone does
// not expose: the account, the trash (Recently Deleted) and file versions.
package cloud

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	drive "google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// Scopes Sealdrive asks for. drive.file only reaches files Sealdrive made;
// drive.appdata is the hidden folder that holds the sealed key.
var Scopes = []string{
	"https://www.googleapis.com/auth/drive.file",
	"https://www.googleapis.com/auth/drive.appdata",
}

// Account is the signed-in Google account.
type Account struct {
	UserID     string `json:"userId"` // Drive permission id, stable per account
	Email      string `json:"email"`
	Name       string `json:"name"`
	Bucket     string `json:"bucket,omitempty"`
	UsageBytes int64  `json:"usageBytes"`
	LimitBytes int64  `json:"limitBytes"` // 0 = unlimited
}

// TrashItem is a deleted file or folder.
type TrashItem struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"` // encrypted
	IsFolder  bool      `json:"isFolder"`
	Size      int64     `json:"size"` // encrypted size
	TrashedAt time.Time `json:"trashedAt"`
	ParentID  string    `json:"parentId"`
	// PartOf is the ID of the deleted folder this is a part of (see deep.go).
	PartOf string `json:"partOf,omitempty"`
}

// Revision is one stored version of a file.
type Revision struct {
	ID       string    `json:"id"`
	Modified time.Time `json:"modified"`
	Size     int64     `json:"size"` // encrypted size
	Keep     bool      `json:"keepForever"`
}

// Ops is what the engine needs from the cloud.
type Ops interface {
	Account(ctx context.Context) (*Account, error)
	ListTrash(ctx context.Context) ([]TrashItem, error)
	Restore(ctx context.Context, id string) error
	DeleteForever(ctx context.Context, id string) error
	Revisions(ctx context.Context, fileID string) ([]Revision, error)
	OpenRevision(ctx context.Context, fileID, revisionID string) (io.ReadCloser, error)
	// PruneRevisions deletes every stored version of a file but the
	// current one.
	PruneRevisions(ctx context.Context, fileID string) error
	// Publish lets anyone with the file's ID read it (share links).
	Publish(ctx context.Context, fileID string) error
	// Remove deletes a file for good, bin or not (expired share copies).
	Remove(ctx context.Context, fileID string) error
	// ReserveID returns a Drive file ID that Upload can later create a
	// file under (Drive's files.generateIds), so a share link can be
	// built before the copy exists.
	ReserveID(ctx context.Context) (string, error)
	// Upload creates a file with a reserved ID in the folder parentID
	// and fills it from r, whose length need not be known. Nothing is
	// visible under the ID until the last byte is in.
	Upload(ctx context.Context, id, name, parentID string, r io.Reader) error
	// Download reads a file's stored (encrypted) bytes by ID; it works for
	// files in the bin, which have no path in the drive.
	Download(ctx context.Context, fileID string) (io.ReadCloser, error)
}

// OAuthConfig returns the Google OAuth settings for a desktop client.
func OAuthConfig(clientID, clientSecret, redirect string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     google.Endpoint,
		RedirectURL:  redirect,
		Scopes:       Scopes,
	}
}

// Drive implements Ops with the Drive API.
type Drive struct {
	svc *drive.Service
}

// NewDrive makes a Drive client from a saved token.
func NewDrive(ctx context.Context, clientID, clientSecret, tokenJSON string) (*Drive, error) {
	var tok oauth2.Token
	if err := json.Unmarshal([]byte(tokenJSON), &tok); err != nil {
		return nil, fmt.Errorf("saved Google sign-in is damaged: %w", err)
	}
	ts := OAuthConfig(clientID, clientSecret, "").TokenSource(ctx, &tok)
	svc, err := drive.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, err
	}
	return &Drive{svc: svc}, nil
}

// Account returns who is signed in and their storage use.
func (d *Drive) Account(ctx context.Context) (*Account, error) {
	a, err := d.svc.About.Get().Fields("user(permissionId,emailAddress,displayName),storageQuota(limit,usage)").Context(ctx).Do()
	if err != nil {
		return nil, err
	}
	out := &Account{}
	if a.User != nil {
		out.UserID, out.Email, out.Name = a.User.PermissionId, a.User.EmailAddress, a.User.DisplayName
	}
	if a.StorageQuota != nil {
		out.UsageBytes, out.LimitBytes = a.StorageQuota.Usage, a.StorageQuota.Limit
	}
	if out.UserID == "" {
		return nil, errors.New("Google did not return an account id")
	}
	return out, nil
}

const folderMime = "application/vnd.google-apps.folder"

// ListTrash lists Sealdrive's trashed items. With the drive.file scope
// Google only shows files this app made.
func (d *Drive) ListTrash(ctx context.Context) ([]TrashItem, error) {
	var out []TrashItem
	call := d.svc.Files.List().Q("trashed = true").Spaces("drive").PageSize(1000).
		Fields("nextPageToken, files(id,name,mimeType,size,trashedTime,parents,appProperties)")
	err := call.Pages(ctx, func(l *drive.FileList) error {
		for _, f := range l.Files {
			it := TrashItem{ID: f.Id, Name: f.Name, IsFolder: f.MimeType == folderMime, Size: f.Size, PartOf: f.AppProperties[markOf]}
			if t, err := time.Parse(time.RFC3339, f.TrashedTime); err == nil {
				it.TrashedAt = t
			}
			if len(f.Parents) > 0 {
				it.ParentID = f.Parents[0]
			}
			out = append(out, it)
		}
		return nil
	})
	return out, err
}

// Restore takes an item out of the trash, and any trashed folders above it
// so it shows up again where it was. It stops at the first folder that
// isn't in the trash: in Drive a trashed folder puts everything under it in
// the trash too, so nothing above that can be trashed. It also stops at a
// folder the app can't see, such as My Drive itself, which the app-only
// (drive.file) access never reaches.
func (d *Drive) Restore(ctx context.Context, id string) error {
	if err := d.untrash(ctx, id); err != nil {
		return err
	}
	return d.whole(ctx, id)
}

func (d *Drive) untrash(ctx context.Context, id string) error {
	for i := 0; id != "" && i < 64; i++ {
		f, err := d.svc.Files.Get(id).Fields("id,trashed,parents").Context(ctx).Do()
		if err != nil {
			if i > 0 && isNotFound(err) {
				return nil
			}
			return err
		}
		if !f.Trashed {
			return nil
		}
		if _, err := d.svc.Files.Update(id, &drive.File{Trashed: false, ForceSendFields: []string{"Trashed"}}).Context(ctx).Do(); err != nil {
			return err
		}
		id = ""
		if len(f.Parents) > 0 {
			id = f.Parents[0]
		}
	}
	return nil
}

// SeparateTwin renames an item if its folder has another one of the same
// name. newName makes the name from the one it has. It returns the path the
// item has then, from the top folder on, or "" if it kept its name.
func (d *Drive) SeparateTwin(ctx context.Context, id string, newName func(string) (string, error)) (string, error) {
	f, err := d.svc.Files.Get(id).Fields("id,name,parents").Context(ctx).Do()
	if err != nil || len(f.Parents) == 0 {
		return "", err
	}
	esc := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	q := fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false", f.Parents[0], esc.Replace(f.Name))
	same, err := d.svc.Files.List().Q(q).Fields("files(id,name)").PageSize(10).Context(ctx).Do()
	if err != nil {
		return "", err
	}
	for _, other := range same.Files {
		if other.Id == id || other.Name != f.Name {
			continue
		}
		name, err := newName(f.Name)
		if err != nil {
			return "", err
		}
		if _, err = d.svc.Files.Update(id, &drive.File{Name: name}).Context(ctx).Do(); err != nil {
			return "", err
		}
		at := name
		for up, i := f.Parents, 0; len(up) > 0 && i < 64; i++ {
			dir, err := d.svc.Files.Get(up[0]).Fields("name,parents").Context(ctx).Do()
			if isNotFound(err) {
				break // My Drive itself, which this app can't see
			}
			if err != nil {
				return "", err
			}
			at, up = dir.Name+"/"+at, dir.Parents
		}
		return at, nil
	}
	return "", nil
}

func isNotFound(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && (ge.Code == http.StatusNotFound || ge.Code == http.StatusForbidden)
}

// MissingScopes returns the scopes in Scopes that Google's granted list
// (the token's space-separated "scope" field) leaves out. Google's consent
// screen lets people untick boxes, and Sealdrive needs both.
func MissingScopes(granted string) []string {
	have := map[string]bool{}
	for _, s := range strings.Fields(granted) {
		have[s] = true
	}
	var out []string
	for _, s := range Scopes {
		if !have[s] {
			out = append(out, s)
		}
	}
	return out
}

// DeleteForever removes a trashed item for good. It refuses an item that
// isn't in the trash.
func (d *Drive) DeleteForever(ctx context.Context, id string) error {
	f, err := d.svc.Files.Get(id).Fields("id,trashed").Context(ctx).Do()
	if err != nil {
		return err
	}
	if !f.Trashed {
		return errors.New("that item isn't in Recently Deleted")
	}
	parts, err := d.parts(ctx, id)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if err := d.svc.Files.Delete(p.Id).Context(ctx).Do(); err != nil && !isNotFound(err) {
			return err
		}
	}
	return d.svc.Files.Delete(id).Context(ctx).Do()
}

// Publish makes a file readable by anyone who has its ID. Used only for
// share copies, which are encrypted with a key only the link holds.
func (d *Drive) Publish(ctx context.Context, fileID string) error {
	_, err := d.svc.Permissions.Create(fileID, &drive.Permission{Type: "anyone", Role: "reader"}).Context(ctx).Do()
	return err
}

// ReserveID asks Drive for one unused file ID.
func (d *Drive) ReserveID(ctx context.Context) (string, error) {
	r, err := d.svc.Files.GenerateIds().Count(1).Space("drive").Context(ctx).Do()
	if err != nil {
		return "", err
	}
	if len(r.Ids) != 1 || r.Ids[0] == "" {
		return "", errors.New("Google Drive didn't return a file ID")
	}
	return r.Ids[0], nil
}

// Upload creates the file id in folder parentID from r. Drive accepts
// the upload as a resumable one in 8 MiB steps, so r can be a pipe of
// unknown length. The file shows up only when the last step lands.
func (d *Drive) Upload(ctx context.Context, id, name, parentID string, r io.Reader) error {
	f := &drive.File{Id: id, Name: name}
	if parentID != "" {
		f.Parents = []string{parentID}
	}
	_, err := d.svc.Files.Create(f).
		Media(r, googleapi.ContentType("application/octet-stream"), googleapi.ChunkSize(8<<20)).
		Fields("id").Context(ctx).Do()
	return err
}

// Download reads a file's bytes by ID, trashed or not.
func (d *Drive) Download(ctx context.Context, fileID string) (io.ReadCloser, error) {
	resp, err := d.svc.Files.Get(fileID).Context(ctx).Download()
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// Remove deletes a file permanently.
func (d *Drive) Remove(ctx context.Context, fileID string) error {
	err := d.svc.Files.Delete(fileID).Context(ctx).Do()
	if isNotFound(err) {
		return nil
	}
	return err
}

// PruneRevisions deletes all but the newest stored version of a file.
func (d *Drive) PruneRevisions(ctx context.Context, fileID string) error {
	revs, err := d.Revisions(ctx, fileID)
	if err != nil {
		return err
	}
	if len(revs) < 2 {
		return nil
	}
	newest := revs[len(revs)-1] // Drive lists versions oldest first
	var errs []error
	for _, r := range revs {
		if r.ID == newest.ID {
			continue
		}
		if err := d.svc.Revisions.Delete(fileID, r.ID).Context(ctx).Do(); err != nil && !isNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Revisions lists the stored versions of a file, oldest first.
func (d *Drive) Revisions(ctx context.Context, fileID string) ([]Revision, error) {
	var out []Revision
	err := d.svc.Revisions.List(fileID).Fields("nextPageToken, revisions(id,modifiedTime,size,keepForever)").
		Pages(ctx, func(l *drive.RevisionList) error {
			for _, r := range l.Revisions {
				rv := Revision{ID: r.Id, Size: r.Size, Keep: r.KeepForever}
				if t, err := time.Parse(time.RFC3339, r.ModifiedTime); err == nil {
					rv.Modified = t
				}
				out = append(out, rv)
			}
			return nil
		})
	return out, err
}

// OpenRevision downloads one version's (encrypted) bytes.
func (d *Drive) OpenRevision(ctx context.Context, fileID, revisionID string) (io.ReadCloser, error) {
	resp, err := d.svc.Revisions.Get(fileID, revisionID).Context(ctx).Download()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download version: %s", resp.Status)
	}
	return resp.Body, nil
}

// Local is a stand-in for development without Google. It has no trash
// and no versions.
type Local struct{ UserID string }

// Account returns a fixed local account.
func (l Local) Account(context.Context) (*Account, error) {
	id := l.UserID
	if id == "" {
		id = "local-user"
	}
	return &Account{UserID: id, Email: "local@example.invalid", Name: "Local test"}, nil
}

// ListTrash returns nothing.
func (Local) ListTrash(context.Context) ([]TrashItem, error) { return nil, nil }

// Restore is not supported locally.
func (Local) Restore(context.Context, string) error {
	return errors.New("not available without Google Drive")
}

// DeleteForever is not supported locally.
func (Local) DeleteForever(context.Context, string) error {
	return errors.New("not available without Google Drive")
}

// Revisions returns nothing.
func (Local) Revisions(context.Context, string) ([]Revision, error) { return nil, nil }

// PruneRevisions does nothing locally; there are no versions.
func (Local) PruneRevisions(context.Context, string) error { return nil }

func (Local) Publish(context.Context, string) error { return nil }

func (Local) Remove(context.Context, string) error { return nil }

// ReserveID returns a random ID. The engine stores local share copies
// by their own ID and never calls Upload on a local backend.
func (Local) ReserveID(context.Context) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (Local) Upload(context.Context, string, string, string, io.Reader) error {
	return errors.New("not available without Google Drive")
}

func (Local) Download(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("reading items in the bin needs Google Drive")
}

// OpenRevision is not supported locally.
func (Local) OpenRevision(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("not available without Google Drive")
}
