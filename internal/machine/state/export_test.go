//go:build unix

package state

import (
	"os"
	"syscall"
)

// FailWrites makes every write of an entry fail with err, as a full disk would.
func (a *Account) FailWrites(err error) {
	a.write = func(*os.File, []byte) error { return err }
}

// BeforeLock runs f between the opening of the guard and the taking of its lock.
func (a *Account) BeforeLock(f func()) { a.beforeLock = f }

// LocksNeedWriting makes locks behave as on Linux over NFS, where an exclusive one is refused to a descriptor that is
// open only for reading. The returned func ends it.
func LocksNeedWriting() func() {
	real := flock
	flock = func(f *os.File, how int) error {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
		if errno != 0 {
			return errno
		}
		if how&syscall.LOCK_EX != 0 && flags&syscall.O_ACCMODE == syscall.O_RDONLY {
			return syscall.EBADF
		}
		return real(f, how)
	}
	return func() { flock = real }
}
