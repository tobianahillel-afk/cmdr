package inspectionhost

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
	defaultInspFileLockTimeout = 10 * time.Second
	maxInspFileLockBackoff     = 10 * time.Millisecond
)

var (
	ErrInspectionStoreLockTimeout = errors.New("inspection-host: store lock timeout")

	inspFileLockTimeoutOverride  int64
	inspStaleFileLockTTLOverride int64 // retained for API compatibility; kernel locks never evict live holders
)

func effectiveInspLockTimeout() time.Duration {
	if v := atomic.LoadInt64(&inspFileLockTimeoutOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultInspFileLockTimeout
}

func acquireInspectionFileLock(ctx context.Context, storePath string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cleanPath := filepath.Clean(storePath)
	if cleanPath == "" || cleanPath == "." {
		return nil, fmt.Errorf("%w: invalid lock path", ErrInspectionStoreCorrupt)
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create lock dir: %v", ErrInspectionStoreCorrupt, err)
	}
	lockPath := cleanPath + ".lock"
	deadline := time.Now().Add(effectiveInspLockTimeout())
	backoff := time.Millisecond

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if info, statErr := os.Lstat(lockPath); statErr == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: lock path is not a regular file", ErrInspectionStoreCorrupt)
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
			return nil, fmt.Errorf("%w: %s", ErrInspectionStoreLockTimeout, filepath.Base(cleanPath))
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
		if backoff > maxInspFileLockBackoff {
			backoff = maxInspFileLockBackoff
		}
	}
}

func syncInspectionStoreDir(dir string) error {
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
