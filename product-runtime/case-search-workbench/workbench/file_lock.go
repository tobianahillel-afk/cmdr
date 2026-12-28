package workbench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"
)

const (
	defaultWBFileLockTimeout = 10 * time.Second
	maxWBFileLockBackoff     = 10 * time.Millisecond
)

var (
	ErrWorkbenchStoreLockTimeout = errors.New("workbench: store lock timeout")
	ErrWorkbenchStoreCorrupt     = errors.New("workbench: store invalid")

	wbFileLockTimeoutOverride  int64
	wbStaleFileLockTTLOverride int64 // retained for API compatibility; kernel locks never evict live holders
)

func effectiveWBLockTimeout() time.Duration {
	if v := atomic.LoadInt64(&wbFileLockTimeoutOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultWBFileLockTimeout
}

func acquireWorkbenchFileLock(ctx context.Context, storePath string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cleanPath := filepath.Clean(storePath)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: invalid lock path", ErrWorkbenchStoreCorrupt)
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create lock dir: %v", ErrWorkbenchStoreCorrupt, err)
	}
	lockPath := cleanPath + ".lock"
	deadline := time.Now().Add(effectiveWBLockTimeout())
	backoff := time.Millisecond

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if info, statErr := os.Lstat(lockPath); statErr == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: lock path is not a regular file", ErrWorkbenchStoreCorrupt)
		}
		// #nosec G304 -- lockfile path derived strictly from validated local durable store path
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		locked, lockErr := tryLockFileHandle(f)
		if lockErr != nil {
			_ = f.Close()
			return nil, lockErr
		}
		if locked {
			curInfo, sErr := os.Lstat(lockPath)
			fdInfo, fErr := f.Stat()
			if sErr == nil && fErr == nil && curInfo.Mode().IsRegular() && os.SameFile(curInfo, fdInfo) {
				released := uint32(0)
				return func() {
					if atomic.CompareAndSwapUint32(&released, 0, 1) {
						unlockFileHandle(f)
					}
				}, nil
			}
			unlockFileHandle(f)
			continue
		}
		_ = f.Close()
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s", ErrWorkbenchStoreLockTimeout, filepath.Base(cleanPath))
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
		if backoff > maxWBFileLockBackoff {
			backoff = maxWBFileLockBackoff
		}
	}
}

func syncWorkbenchDir(dir string) error {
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
