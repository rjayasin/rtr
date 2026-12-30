package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockDir takes the lock that serializes every rtr window's read-merge-write of
// the files in dir. It is best-effort: where locking is unsupported (some
// network homes) rtr works as if it were the only window. Call unlock when done.
func lockDir(dir string) (unlock func()) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	for flock(f, syscall.LOCK_EX) == syscall.EINTR {
	}
	return func() { f.Close() } // closing releases the lock
}

func flock(f *os.File, how int) error { return syscall.Flock(int(f.Fd()), how) }

// Window identifies one running rtr. It holds a lock on a file for as long as
// the process lives, which is how other windows know its transfers are taken. A
// pid would not do: after a reboot it may belong to something else.
type Window struct {
	id   string
	file *os.File // open, and so locked, until the process exits
}

func windowPath(dir, id string) string { return filepath.Join(dir, id+".window") }

// openWindow registers a new window in dir.
func openWindow(dir string) (*Window, error) {
	w := &Window{id: fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return w, err
	}
	f, err := os.OpenFile(windowPath(dir, w.id), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return w, err
	}
	w.file = f
	return w, flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
}

// windowOpen reports whether the window with the given id is still running, and
// removes its file if not.
func windowOpen(dir, id string) bool {
	if id == "" || filepath.Base(id) != id {
		return false
	}
	f, err := os.Open(windowPath(dir, id))
	if err != nil {
		return false
	}
	defer f.Close()
	if errors.Is(flock(f, syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return true
	}
	os.Remove(f.Name())
	return false
}
