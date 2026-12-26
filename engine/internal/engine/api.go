package engine

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/backblaze"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/cloud"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/fp"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/r2"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/storage"
	"github.com/0xS4N4TG/ActuallyOpenMount/engine/internal/vault"
	rfs "github.com/rclone/rclone/fs"
)

// Handler returns the control API. Every request must carry
// "Authorization: Bearer <APIToken>".
func (e *Engine) Handler(shutdown func()) http.Handler {
	mux := http.NewServeMux()
	type m = map[string]any

	post := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc("POST "+pattern, func(w http.ResponseWriter, r *http.Request) { v, err := fn(r); reply(w, v, err) })
	}
	get := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) { v, err := fn(r); reply(w, v, err) })
	}

	get("/status", func(r *http.Request) (any, error) { return e.Status(), nil })

	post("/auth/start", func(r *http.Request) (any, error) {
		u, err := e.StartSignIn()
		return m{"url": u}, err
	})
	post("/auth/wait", func(r *http.Request) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		tok, acct, err := e.WaitSignIn(ctx)
		return m{"token": tok, "account": acct}, err
	})
	post("/auth/cancel", func(r *http.Request) (any, error) { e.CancelSignIn(); return m{}, nil })
	post("/auth/cloudflare/start", func(r *http.Request) (any, error) {
		u, err := e.startR2SignIn()
		return m{"url": u}, err
	})
	post("/auth/cloudflare/accounts", func(r *http.Request) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		accounts, err := e.r2Accounts(ctx)
		if accounts == nil {
			accounts = []r2.Account{}
		}
		return accounts, err
	})
	post("/auth/cloudflare/buckets", func(r *http.Request) (any, error) {
		var in struct{ Account string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		buckets, err := e.r2Buckets(r.Context(), in.Account)
		if buckets == nil {
			buckets = []string{}
		}
		return buckets, err
	})
	post("/auth/cloudflare/select", func(r *http.Request) (any, error) {
		var in struct {
			Account r2.Account
			Bucket  string
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		token, acct, err := e.selectR2Bucket(r.Context(), in.Account, in.Bucket)
		return m{"token": token, "account": acct}, err
	})
	// Backblaze B2 has no sign-in page: the person pastes an application
	// key. check validates the key and lists its buckets; connect opens
	// the session and returns the token to keep in the Keychain.
	post("/auth/backblaze/check", func(r *http.Request) (any, error) {
		var in backblaze.Credentials
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return e.checkB2Key(r.Context(), in)
	})
	post("/auth/backblaze/connect", func(r *http.Request) (any, error) {
		var in backblaze.Credentials
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		token, acct, err := e.connectB2(r.Context(), in)
		return m{"token": token, "account": acct}, err
	})
	post("/auth/dropbox/start", func(r *http.Request) (any, error) {
		u, err := e.startDropboxSignIn()
		return m{"url": u}, err
	})
	post("/auth/dropbox/wait", func(r *http.Request) (any, error) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		tok, acct, err := e.waitDropboxSignIn(ctx)
		return m{"token": tok, "account": acct}, err
	})
	post("/session", func(r *http.Request) (any, error) {
		var in struct {
			Token    string
			Provider string
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		var acct *cloud.Account
		var err error
		switch storage.Provider(in.Provider) {
		case storage.Cloudflare:
			acct, err = e.openR2Session(r.Context(), in.Token)
		case storage.Backblaze:
			acct, err = e.openB2Session(r.Context(), in.Token)
		case storage.Dropbox:
			acct, err = e.openDropboxSession(r.Context(), in.Token)
		default:
			acct, err = e.OpenSession(r.Context(), in.Token)
		}
		return m{"account": acct}, err
	})
	get("/session/token", func(r *http.Request) (any, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		provider := storage.Google
		if e.backend != nil {
			provider = e.backend.Provider()
		}
		return m{"token": e.token, "tokenGen": e.tokenGen, "provider": string(provider)}, nil
	})
	post("/signout", func(r *http.Request) (any, error) { return m{}, e.SignOut() })

	get("/vault", func(r *http.Request) (any, error) { return e.Vault(r.Context()) })
	post("/vault/create", func(r *http.Request) (any, error) {
		var in struct{ Password string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return e.CreateVault(r.Context(), in.Password)
	})
	post("/vault/unlock", func(r *http.Request) (any, error) {
		var in struct{ Password string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return e.Unlock(r.Context(), in.Password)
	})
	post("/vault/recover", func(r *http.Request) (any, error) {
		var in struct{ RecoveryKey, NewPassword string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return e.Recover(r.Context(), in.RecoveryKey, in.NewPassword)
	})
	post("/vault/check", func(r *http.Request) (any, error) {
		var in struct{ MasterKey string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return m{}, e.CheckKey(r.Context(), in.MasterKey)
	})
	post("/vault/password", func(r *http.Request) (any, error) {
		var in struct{ MasterKey, NewPassword string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return m{}, e.ChangePassword(r.Context(), in.MasterKey, in.NewPassword)
	})
	// A new key changes nothing yet: it is shown and saved first, and only
	// then put to use.
	post("/vault/recovery-key/new", func(r *http.Request) (any, error) {
		return m{"recoveryKey": vault.NewRecoveryKey().String()}, nil
	})
	post("/vault/recovery-key", func(r *http.Request) (any, error) {
		var in struct{ MasterKey, RecoveryKey string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		warning, err := e.UseRecoveryKey(r.Context(), in.MasterKey, in.RecoveryKey)
		return m{"warning": warning}, err
	})

	post("/drive/connect", func(r *http.Request) (any, error) {
		var in ConnectOptions
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		err := e.Connect(r.Context(), in)
		if err != nil {
			e.mu.Lock()
			e.lastErr = err.Error()
			e.mu.Unlock()
		}
		return e.Status(), err
	})
	post("/drive/eject", func(r *http.Request) (any, error) { err := e.Eject(); return e.Status(), err })
	post("/uploads/pause", func(r *http.Request) (any, error) { e.SetPaused(true); return e.Status(), nil })
	post("/uploads/resume", func(r *http.Request) (any, error) { e.SetPaused(false); return e.Status(), nil })

	post("/unencrypted", func(r *http.Request) (any, error) {
		var in struct{ On bool }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		err := e.SetPlainAllowed(r.Context(), in.On)
		return e.Status(), err
	})

	// Folders of this Mac that are copied into the drive (see backup.go).
	get("/backups", func(r *http.Request) (any, error) { return e.Backups() })
	post("/backups/add", func(r *http.Request) (any, error) {
		var in struct{ Path string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if err := e.AddBackup(in.Path); err != nil {
			return nil, err
		}
		return e.Backups()
	})
	post("/backups/remove", func(r *http.Request) (any, error) {
		var in struct{ ID string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if err := e.RemoveBackup(in.ID); err != nil {
			return nil, err
		}
		return e.Backups()
	})
	post("/backups/run", func(r *http.Request) (any, error) { return m{}, e.RunBackups() })

	get("/files", func(r *http.Request) (any, error) { return e.List(r.URL.Query().Get("path")) })
	post("/share", func(r *http.Request) (any, error) {
		var in struct {
			Path  string
			ID    string // a Finder item ID (the extension's Copy Link)
			Hours float64
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Hours == 0 {
			in.Hours = 7 * 24
		}
		if in.ID != "" {
			p, err := e.fpPath(in.ID)
			if err != nil {
				return nil, err
			}
			in.Path = p
		}
		return e.Share(r.Context(), in.Path, time.Duration(in.Hours*float64(time.Hour)))
	})
	get("/shares", func(r *http.Request) (any, error) { return e.Shares() })
	post("/share/revoke", func(r *http.Request) (any, error) {
		var in struct{ ID string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return m{}, e.RevokeShare(r.Context(), in.ID)
	})
	// One path ({path}) answers with an error if it fails. Many
	// ({paths}) answer 200 with the ones that failed, so the app can
	// say which.
	post("/files/delete", func(r *http.Request) (any, error) {
		var in struct {
			Path  string
			Paths []string
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Paths == nil {
			return m{}, e.Delete(in.Path)
		}
		failed, err := e.DeleteMany(r.Context(), in.Paths)
		return m{"failed": failed}, err
	})
	get("/search", func(r *http.Request) (any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 30
		}
		return e.Search(r.Context(), r.URL.Query().Get("q"), limit)
	})

	get("/trash", func(r *http.Request) (any, error) { return e.Trash(r.Context()) })
	post("/trash/restore", func(r *http.Request) (any, error) {
		var in struct{ ID string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return m{}, e.RestoreDeleted(r.Context(), in.ID)
	})
	// One ID ({id}) answers with an error if it fails. Many ({ids})
	// answer 200 with the ones that failed.
	post("/trash/delete", func(r *http.Request) (any, error) {
		var in struct {
			ID  string
			IDs []string
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.IDs != nil {
			failed, err := e.DeleteForeverMany(r.Context(), in.IDs)
			return m{"failed": failed}, err
		}
		return m{}, e.DeleteForever(r.Context(), in.ID)
	})

	get("/versions", func(r *http.Request) (any, error) { return e.Versions(r.Context(), r.URL.Query().Get("path")) })
	post("/versions/restore", func(r *http.Request) (any, error) {
		var in struct {
			Path, RevisionID string
			AsCopy           bool
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		p, err := e.RestoreVersion(r.Context(), in.Path, in.RevisionID, in.AsCopy)
		return m{"path": p}, err
	})

	post("/password/strength", func(r *http.Request) (any, error) {
		var in struct{ Password string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return e.PasswordStrength(in.Password), nil
	})

	post("/integrity/trust", func(r *http.Request) (any, error) {
		var in struct{ MasterKey string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return m{}, e.TrustCurrentFiles(r.Context(), in.MasterKey)
	})

	get("/offline", func(r *http.Request) (any, error) { return e.Offline(), nil })
	post("/offline", func(r *http.Request) (any, error) {
		var in struct {
			Path  string
			Paths []string
			Keep  bool
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		if in.Paths == nil {
			return m{}, e.SetOffline(in.Path, in.Keep)
		}
		items, failed, err := e.SetOfflineMany(r.Context(), in.Paths, in.Keep)
		return m{"items": items, "failed": failed}, err
	})
	get("/stats", func(r *http.Request) (any, error) { return e.Stats() })

	post("/shutdown", func(r *http.Request) (any, error) {
		go func() {
			_ = e.Eject()
			shutdown()
		}()
		return m{}, nil
	})

	mux.Handle("/fp/", fp.Handler(e.fpTreeOrErr, classifyFP))

	token := []byte("Bearer " + e.cfg.APIToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(e.cfg.APIToken) < 16 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), token) != 1 {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		// Only the app on this Mac talks to us; refuse browsers.
		if r.Header.Get("Origin") != "" {
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return badRequest{err}
	}
	return nil
}

type badRequest struct{ error }

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusInternalServerError
		kind := "error"
		var br badRequest
		switch {
		case errors.As(err, &br):
			code, kind = http.StatusBadRequest, "badRequest"
		case errors.Is(err, ErrNotSignedIn):
			code, kind = http.StatusUnauthorized, "notSignedIn"
		case errors.Is(err, ErrNoVault):
			code, kind = http.StatusNotFound, "noVault"
		case errors.Is(err, ErrNotConnected):
			code, kind = http.StatusConflict, "notConnected"
		case errors.Is(err, ErrOrphanData):
			code, kind = http.StatusConflict, "orphanData"
		case errors.Is(err, ErrVaultMismatch):
			code, kind = http.StatusConflict, "vaultMismatch"
		case errors.Is(err, ErrTampered):
			code, kind = http.StatusConflict, "tampered"
		case errors.Is(err, ErrLinkService):
			code, kind = http.StatusServiceUnavailable, "linkService"
		case errors.Is(err, ErrUploadsPending):
			code, kind = http.StatusConflict, "uploadsPending"
		case errors.Is(err, vault.ErrWrongPassword), errors.Is(err, vault.ErrWrongRecoveryKey),
			errors.Is(err, vault.ErrBadRecoveryKey), errors.Is(err, vault.ErrWrongMasterKey), errors.Is(err, vault.ErrWeakPassword), errors.Is(err, vault.ErrCommonPassword):
			code, kind = http.StatusForbidden, "badKey"
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, os.ErrNotExist), errors.Is(err, rfs.ErrorObjectNotFound), errors.Is(err, rfs.ErrorDirNotFound):
			code, kind = http.StatusNotFound, "notFound"
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "kind": kind})
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}
