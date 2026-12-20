package eventsearch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultESFileLockTimeout  = 10 * time.Second
	defaultESStaleFileLockTTL = 30 * time.Second
	maxESFileLockBackoff      = 10 * time.Millisecond
)

var (
	// ErrStoreLockTimeout indicates a cross-instance file lock could not be acquired within bounded wait.
	ErrStoreLockTimeout = errors.New("event-search: store lock timeout")

	esFileLockTimeoutOverride  int64
	esStaleFileLockTTLOverride int64
)

func effectiveESLockTimeout() time.Duration {
	if v := atomic.LoadInt64(&esFileLockTimeoutOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultESFileLockTimeout
}

func effectiveESStaleLockTTL() time.Duration {
	if v := atomic.LoadInt64(&esStaleFileLockTTLOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultESStaleFileLockTTL
}

// acquireEventSearchFileLock serializes concurrent Event Search file store instances across
// goroutines in the same process and across separate OS processes via atomic O_CREATE|O_EXCL lockfiles.
func acquireEventSearchFileLock(ctx context.Context, storePath string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cleanPath := filepath.Clean(storePath)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: invalid lock path", ErrInvalidStore)
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create lock dir: %v", ErrInvalidStore, err)
	}
	lockPath := cleanPath + ".lock"
	deadline := time.Now().Add(effectiveESLockTimeout())
	staleTTL := effectiveESStaleLockTTL()
	backoff := time.Millisecond

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// #nosec G304 -- lockfile path derived strictly from validated absolute local store path
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			var tokBuf [16]byte
			_, _ = rand.Read(tokBuf[:])
			token := hex.EncodeToString(tokBuf[:])
			_, _ = fmt.Fprintf(f, "{\"pid\":%d,\"token\":%q,\"created_at\":%q}\n", os.Getpid(), token, time.Now().UTC().Format(time.RFC3339Nano))
			_ = f.Sync()
			ownedInfo, _ := f.Stat()
			_ = f.Close()
			released := uint32(0)
			return func() {
				if atomic.CompareAndSwapUint32(&released, 0, 1) {
					releaseOwnedLockfile(lockPath, token, ownedInfo)
				}
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if tryReclaimStaleLockfile(lockPath, staleTTL) {
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s", ErrStoreLockTimeout, filepath.Base(cleanPath))
		}
		timer := time.NewTimer(backoff)
		if ctx != nil {
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		} else {
			<-timer.C
		}
		backoff *= 2
		if backoff > maxESFileLockBackoff {
			backoff = maxESFileLockBackoff
		}
	}
}

func syncEventSearchDir(dir string) error {
	cleanDir := filepath.Clean(dir)
	d, err := os.Open(cleanDir) // #nosec G304 -- parent directory of validated local store path
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if runtime.GOOS == "windows" {
		return closeErr
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func releaseOwnedLockfile(lockPath, token string, ownedInfo os.FileInfo) {
	curInfo, err := os.Lstat(lockPath)
	if err != nil || !curInfo.Mode().IsRegular() {
		return
	}
	if ownedInfo != nil && !os.SameFile(ownedInfo, curInfo) {
		return
	}
	// #nosec G304 -- lockfile path derived strictly from validated local durable store path
	raw, err := os.ReadFile(lockPath)
	if err != nil || !strings.Contains(string(raw), fmt.Sprintf("\"token\":%q", token)) {
		return
	}
	_ = os.Remove(lockPath)
}

func tryReclaimStaleLockfile(lockPath string, staleTTL time.Duration) bool {
	info, err := os.Lstat(lockPath)
	if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) <= staleTTL {
		return false
	}
	reclaimPath := lockPath + ".reclaim"
	// #nosec G304 -- reclaim guard path derived strictly from validated local durable store lockfile path
	rf, err := os.OpenFile(reclaimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if rInfo, sErr := os.Lstat(reclaimPath); sErr == nil && rInfo.Mode().IsRegular() && time.Since(rInfo.ModTime()) > staleTTL {
			_ = os.Remove(reclaimPath)
		}
		return false
	}
	_ = rf.Close()
	defer func() { _ = os.Remove(reclaimPath) }()
	recheck, err := os.Lstat(lockPath)
	if err != nil || !recheck.Mode().IsRegular() || time.Since(recheck.ModTime()) <= staleTTL {
		return false
	}
	return os.Remove(lockPath) == nil
}
