//go:build unix

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Lock keeps a second engine from running for the same Mac user. When the
// app is force-quit and opened again, the old engine is still closing the
// drive while the new one starts. Both would then upload from the same cache
// and write the same signed file list, each without knowing what the other
// did, and files the old one uploaded would look like strangers to the new.
//
// It waits up to wait for the other engine to finish. The system lets go of
// the lock when the process ends, however it ends.
func Lock(supportDir string, wait time.Duration) (release func(), err error) {
	if err := os.MkdirAll(supportDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(supportDir, "engine.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			break
		}
		if time.Now().After(deadline) {
			err = errors.New("another Lockling engine is still running")
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = f.Close()
	return nil, fmt.Errorf("lock the engine: %w", err)
}
