package studiocatalog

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
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultStudioFileLockTimeout  = 10 * time.Second
	defaultStudioStaleFileLockTTL = 30 * time.Second
	maxStudioFileLockBackoff      = 10 * time.Millisecond
)

var (
	// ErrStudioLockTimeout indicates a cross-instance file lock could not be acquired within the bounded wait.
	ErrStudioLockTimeout = errors.New("studio-store-lock-timeout")
	// ErrToolOwnershipViolation indicates an attempt to directly mutate ToolDefinition-owned data via CatalogStore bypassing ToolStore (STD-03).
	ErrToolOwnershipViolation = errors.New("tool-ownership-violation")
	// ErrStudioDuplicateID indicates a duplicate binding or audit identifier collision (SET-03).
	ErrStudioDuplicateID = errors.New("studio-duplicate-identifier")

	studioFileLockTimeoutOverride  int64
	studioStaleFileLockTTLOverride int64
)

func effectiveStudioLockTimeout() time.Duration {
	if v := atomic.LoadInt64(&studioFileLockTimeoutOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultStudioFileLockTimeout
}

func effectiveStudioStaleLockTTL() time.Duration {
	if v := atomic.LoadInt64(&studioStaleFileLockTTLOverride); v > 0 {
		return time.Duration(v)
	}
	return defaultStudioStaleFileLockTTL
}

// acquireStudioFileLock acquires an atomic O_CREATE|O_EXCL cross-instance lockfile (<cleanPath>.lock)
// that serializes concurrent instances in the same process and across separate OS processes (STD-02 / R-07).
func acquireStudioFileLock(ctx context.Context, storePath string) (func(), error) {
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
	deadline := time.Now().Add(effectiveStudioLockTimeout())
	staleTTL := effectiveStudioStaleLockTTL()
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
			return nil, fmt.Errorf("%w: timed out waiting for studio store lock", ErrStudioLockTimeout)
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
		if backoff > maxStudioFileLockBackoff {
			backoff = maxStudioFileLockBackoff
		}
	}
}

// acquireStudioFileLocks acquires multiple file locks in deterministic lexicographical order to prevent deadlocks (STD-03).
func acquireStudioFileLocks(ctx context.Context, paths ...string) (func(), error) {
	cleaned := make([]string, 0, len(paths))
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		cp := filepath.Clean(p)
		if cp == "" || cp == "." || seen[cp] {
			continue
		}
		seen[cp] = true
		cleaned = append(cleaned, cp)
	}
	sort.Strings(cleaned)
	unlocks := make([]func(), 0, len(cleaned))
	for _, p := range cleaned {
		u, err := acquireStudioFileLock(ctx, p)
		if err != nil {
			for i := len(unlocks) - 1; i >= 0; i-- {
				unlocks[i]()
			}
			return nil, err
		}
		unlocks = append(unlocks, u)
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}, nil
}

func readBoundedStudioSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, true, fmt.Errorf("%w: durable store path is not a regular file", ErrStudioCorruptSnapshot)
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
		return nil, true, fmt.Errorf("%w: size exceeds limit %d", ErrStudioSnapshotTooLarge, maxBytes)
	}
	return data, true, nil
}

func unmarshalStrictStudioJSON(data []byte, dst any) error {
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

func syncStudioDirectory(dir string) error {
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

func writeStudioSnapshotAtomic(path string, payload []byte, maxBytes int) error {
	_, err := writeStudioSnapshotAtomicWithPhase(path, payload, maxBytes)
	return err
}

func writeStudioSnapshotAtomicWithPhase(path string, payload []byte, maxBytes int) (bool, error) {
	if len(payload) > maxBytes {
		return false, fmt.Errorf("%w: encoded size %d exceeds limit %d", ErrStudioSnapshotTooLarge, len(payload), maxBytes)
	}
	cleanPath := filepath.Clean(path)
	if info, err := os.Lstat(cleanPath); err == nil && !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: target path is not a regular file", ErrStudioCorruptSnapshot)
	}
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".studio-store-*.tmp")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return false, err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return false, err
	}
	if err := os.Rename(tmpPath, cleanPath); err != nil {
		cleanup()
		return false, err
	}
	return true, syncStudioDirectory(dir)
}

// generateStudioUniqueID creates a restart-safe, cross-instance unique identifier using
// 96 bits of CSPRNG entropy plus an atomic counter (SET-03).
func generateStudioUniqueID(prefix string, seq *uint64) string {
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
