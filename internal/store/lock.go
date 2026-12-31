package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openPrivate opens path for writing, creating it if absent, and sets its
// mode to 0600. O_NOFOLLOW and the chmod through the open handle keep a
// symlink planted at path from redirecting the create or the chmod: it is
// refused.
func openPrivate(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close() // the error being returned is the one that matters
		return nil, err
	}
	return f, nil
}

// lockFile takes an exclusive, non-blocking flock on path, creating it
// (mode 0600) if absent and refusing a symlink. The lock lives on its own
// file, never on the SQLite files: on NFS flock is emulated with fcntl
// byte-range locks, which would collide with SQLite's own. It is held until
// the returned file is closed; the kernel also drops it when the process
// exits, however it exits. The file is never deleted: removing it would let a
// second process lock a new file while the first still holds the old one.
// what names the caller ("store", "spool") in the refusal.
func lockFile(path, what string) (*os.File, error) {
	f, err := openPrivate(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // the error being returned is the one that matters
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %s is locked: another vx-muro process is using this %s; run one vx-muro per data directory and spool (it exits and releases the lock when stopped; do not delete the lock file)", what, path, what)
		}
		return nil, fmt.Errorf("%s: lock %s: %w", what, path, err)
	}
	return f, nil
}
