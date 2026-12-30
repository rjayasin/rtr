package sshx

import (
	"context"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"github.com/rjayasin/rtr/internal/config"
	"golang.org/x/crypto/ssh"
)

// Entry is a single item in a remote directory listing.
type Entry struct {
	Name    string
	Path    string // absolute remote path
	IsDir   bool
	Size    int64
	Mode    fs.FileMode
	ModTime time.Time
}

// Session is a live SSH+SFTP connection used to browse a remote host.
type Session struct {
	Bookmark config.Bookmark
	client   *ssh.Client
	sftp     *sftp.Client
	lost     chan struct{} // closed when the connection ends
}

// Open dials the bookmark and starts an SFTP subsystem. Cancelling ctx abandons
// the attempt.
func Open(ctx context.Context, b config.Bookmark) (*Session, error) {
	client, err := Dial(ctx, b)
	if err != nil {
		return nil, err
	}
	lost := make(chan struct{})
	go func() {
		client.Wait()
		close(lost)
	}()
	go keepAlive(client, lost, keepAliveInterval, keepAliveTimeout)

	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()
	sc, err := sftp.NewClient(client)
	if err != nil {
		client.Close()
		return nil, err
	}
	return &Session{Bookmark: b, client: client, sftp: sc, lost: lost}, nil
}

const (
	keepAliveInterval = 15 * time.Second
	keepAliveTimeout  = 20 * time.Second
)

// keepAlive closes client once the server stops answering, which a dropped
// network does not otherwise reveal: requests would just wait forever.
func keepAlive(client *ssh.Client, lost <-chan struct{}, interval, timeout time.Duration) {
	for {
		select {
		case <-lost:
			return
		case <-time.After(interval):
		}
		giveUp := time.AfterFunc(timeout, func() { client.Close() }) // fails the request
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		giveUp.Stop()
		if err != nil {
			client.Close()
			return
		}
	}
}

// Lost is closed when the connection ends, whether dropped or closed.
func (s *Session) Lost() <-chan struct{} { return s.lost }

// Home returns a sensible starting directory: the bookmark's RemotePath if set,
// otherwise the remote working directory (the login home).
func (s *Session) Home() string {
	return s.Resolve(s.Bookmark.RemotePath)
}

// Resolve turns a remote path as a user types it into a clean absolute one.
// SFTP servers don't expand "~", so it and relative paths are resolved here
// against the remote working directory (the login home).
func (s *Session) Resolve(p string) string {
	if path.IsAbs(p) {
		return path.Clean(p)
	}
	home := "/"
	if wd, err := s.sftp.Getwd(); err == nil && path.IsAbs(wd) {
		home = wd
	}
	if p == "~" {
		p = ""
	}
	return path.Join(home, strings.TrimPrefix(p, "~/"))
}

// List returns the contents of dir. The order is left unsorted: every caller
// re-sorts by the user's chosen mode (see ui.sortEntries), so sorting here would
// be wasted work.
func (s *Session) List(dir string) ([]Entry, error) {
	infos, err := s.sftp.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(infos))
	for _, fi := range infos {
		// The name comes from the server; only accept a direct child of dir.
		if n := fi.Name(); n == "" || n == "." || n == ".." || strings.Contains(n, "/") {
			continue
		}
		isDir := fi.IsDir()
		// Resolve symlinks so the user can descend into linked directories.
		if fi.Mode()&fs.ModeSymlink != 0 {
			if st, err := s.sftp.Stat(path.Join(dir, fi.Name())); err == nil {
				isDir = st.IsDir()
			}
		}
		entries = append(entries, Entry{
			Name:    fi.Name(),
			Path:    path.Join(dir, fi.Name()),
			IsDir:   isDir,
			Size:    fi.Size(),
			Mode:    fi.Mode(),
			ModTime: fi.ModTime(),
		})
	}
	return entries, nil
}

// PathSize returns the total size in bytes of a remote path: the file size for
// a regular file, or the summed size of every file beneath it for a directory.
// Unreadable entries are skipped rather than failing the whole walk, which ends
// early if ctx is cancelled.
func (s *Session) PathSize(ctx context.Context, root string) int64 {
	var total int64
	w := s.sftp.Walk(root)
	for ctx.Err() == nil && w.Step() {
		if w.Err() != nil {
			continue
		}
		if fi := w.Stat(); !fi.IsDir() {
			total += fi.Size()
		}
	}
	return total
}

// MkdirAll creates a remote directory and any missing parents (a no-op if it
// already exists), so an upload destination is present before rsync runs.
func (s *Session) MkdirAll(dir string) error {
	return s.sftp.MkdirAll(dir)
}

// Lstat returns file info for a remote path, without following a symlink. A
// missing file yields an error satisfying errors.Is(err, fs.ErrNotExist), letting
// callers tell "absent" apart from other failures — so upload cleanup only ever
// deletes a path it has confirmed did not already exist.
func (s *Session) Lstat(p string) (fs.FileInfo, error) {
	return s.sftp.Lstat(p)
}

// RemoveAll deletes a remote file or directory tree. It is best-effort cleanup
// for the partial files a cancelled upload leaves behind.
func (s *Session) RemoveAll(p string) error {
	return s.sftp.RemoveAll(p)
}

// Remove deletes a remote file or an empty directory.
func (s *Session) Remove(p string) error {
	return s.sftp.Remove(p)
}

// RemoveDirsNamed deletes every directory called name beneath root, without
// following symlinks. Like RemoveAll it is best-effort.
func (s *Session) RemoveDirsNamed(root, name string) {
	w := s.sftp.Walk(root)
	for w.Step() {
		if w.Err() == nil && w.Stat().IsDir() && path.Base(w.Path()) == name {
			s.sftp.RemoveAll(w.Path())
			w.SkipDir()
		}
	}
}

// Close ends the connection. The SFTP client is not closed separately because
// that waits for the server, which may have stopped answering.
func (s *Session) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}
