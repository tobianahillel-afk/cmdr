package platformsettings

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultFileLockTimeout  = 10 * time.Second
	defaultStaleFileLockTTL = 30 * time.Second
	maxFileLockBackoff      = 10 * time.Millisecond
)

var (
	fileLockTimeoutOverride  int64 // nanoseconds; 0 uses defaultFileLockTimeout
	staleFileLockTTLOverride int64 // nanoseconds; 0 uses defaultStaleFileLockTTL
)

func effectiveFileLockTimeout() time.Duration {
	if v := atomic.LoadInt64(&fileLockTimeoutOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultFileLockTimeout
}

func effectiveStaleFileLockTTL() time.Duration {
	if v := atomic.LoadInt64(&staleFileLockTTLOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultStaleFileLockTTL
}

// acquireFileLock acquires a cross-instance, cross-process atomic lockfile (<cleanPath>.lock)
// using O_CREATE|O_EXCL so two store instances inside the same process OR across separate OS
// processes serialize read-modify-write cycles without POSIX fcntl same-process release hazards.
func acquireFileLock(ctx context.Context, storePath string) (func(), error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cleanPath := filepath.Clean(storePath)
	if cleanPath == "" || cleanPath == "." {
		return nil, ErrInvalidIdentifier
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := cleanPath + ".lock"
	deadline := time.Now().Add(effectiveFileLockTimeout())
	staleTTL := effectiveStaleFileLockTTL()
	backoff := time.Millisecond

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// #nosec G304 -- lockfile path derived strictly from validated local durable store path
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
			return nil, fmt.Errorf("%w: timed out waiting for store lock", ErrLockTimeout)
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
		if backoff > maxFileLockBackoff {
			backoff = maxFileLockBackoff
		}
	}
}

func readBoundedSnapshotFile(path string, maxBytes int) ([]byte, bool, error) {
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, true, fmt.Errorf("%w: durable store path is not a regular file", ErrCorruptSnapshot)
	}
	f, err := os.Open(cleanPath) // #nosec G304 -- validated regular local durable store file path
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > maxBytes {
		return nil, true, fmt.Errorf("%w: size exceeds limit %d", ErrSnapshotTooLarge, maxBytes)
	}
	return data, true, nil
}

func unmarshalStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing tokens in JSON snapshot")
	}
	return nil
}

func syncDirectory(dir string) error {
	cleanDir := filepath.Clean(dir)
	d, err := os.Open(cleanDir) // #nosec G304 -- parent directory of validated local durable store path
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

func writeSnapshotFileAtomic(path string, payload []byte, maxBytes int) error {
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: encoded size %d exceeds limit %d", ErrSnapshotTooLarge, len(payload), maxBytes)
	}
	cleanPath := filepath.Clean(path)
	if info, err := os.Lstat(cleanPath); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: target path is not a regular file", ErrCorruptSnapshot)
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-store-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, cleanPath); err != nil {
		cleanup()
		return err
	}
	return syncDirectory(dir)
}

// generateRestartSafeID produces a globally unique identifier safe across process restarts
// and concurrent store instances using 96 bits of CSPRNG entropy plus an atomic counter (SET-03).
func generateRestartSafeID(prefix string, seq *uint64) string {
	var n uint64
	if seq != nil {
		n = atomic.AddUint64(seq, 1)
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%x-%d", prefix, time.Now().UTC().UnixNano(), n)
	}
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(raw[:]), n)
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
