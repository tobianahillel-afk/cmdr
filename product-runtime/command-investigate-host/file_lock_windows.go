//go:build windows

package commandinvestigatehost

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errLockViolation        = syscall.Errno(33)
	errIOPending            = syscall.Errno(997)
)

var (
	lockKernel32     = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = lockKernel32.NewProc("LockFileEx")
	procUnlockFileEx = lockKernel32.NewProc("UnlockFileEx")
)

// tryLockFileHandle acquires a non-blocking OS kernel exclusive lock via LockFileEx.
// Kernel-enforced locking cannot evict a live holder on TTL expiry and releases automatically on process crash (Codex P1).
func tryLockFileHandle(f *os.File) (bool, error) {
	var ol syscall.Overlapped
	// #nosec G103 -- kernel32 LockFileEx requires *syscall.Overlapped pointer
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 != 0 {
		return true, nil
	}
	if err == errLockViolation || err == errIOPending {
		return false, nil
	}
	return false, err
}

func unlockFileHandle(f *os.File) {
	var ol syscall.Overlapped
	// #nosec G103 -- kernel32 UnlockFileEx requires *syscall.Overlapped pointer
	_, _, _ = procUnlockFileEx.Call(
		f.Fd(),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	_ = f.Close()
}
