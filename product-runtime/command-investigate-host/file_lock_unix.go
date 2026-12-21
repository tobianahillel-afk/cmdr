//go:build unix

package commandinvestigatehost

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFileHandle acquires a non-blocking OS kernel exclusive lock (flock LOCK_EX|LOCK_NB).
// Kernel-enforced locking cannot evict a live holder on TTL expiry and releases automatically on process crash (Codex P1).
func tryLockFileHandle(f *os.File) (bool, error) {
	// #nosec G115 -- valid POSIX file descriptor returned by os.OpenFile fits in int
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
		return false, nil
	}
	return false, err
}

func unlockFileHandle(f *os.File) {
	// #nosec G115 -- valid POSIX file descriptor returned by os.OpenFile fits in int
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}
