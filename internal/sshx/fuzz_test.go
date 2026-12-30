package sshx

import (
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/rjayasin/rtr/internal/config"
)

// Any host/port accepted by a jump spec must yield a dialable address.
func FuzzParseJump(f *testing.F) {
	for _, s := range []string{"user@bastion:2222", "::1", "[::1]", "me@[::1]:22", "", "a@b@c:1", "h:99999"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, spec string) {
		b := parseJump(spec)
		if strings.ContainsAny(b.Host, "[]") {
			t.Skip() // stray brackets: not a host in any syntax
		}
		addr := net.JoinHostPort(b.Host, strconv.Itoa(b.EffectivePort()))
		if h, _, err := net.SplitHostPort(addr); err != nil || h != b.Host {
			t.Errorf("parseJump(%q) host %q gives undialable address %q (%v)", spec, b.Host, addr, err)
		}
	})
}

type fakeInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

type fakeLister []os.FileInfo

func (l fakeLister) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[off:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}

type fakeFS struct{ entries fakeLister }

func (f fakeFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	if r.Method == "List" {
		return f.entries, nil
	}
	return fakeLister{fakeInfo{name: path.Base(r.Filepath), mode: fs.ModeDir | 0o755}}, nil
}

// fakeSession is a Session talking to an in-memory SFTP server over a pipe.
func fakeSession(t testing.TB, b config.Bookmark, home string, entries fakeLister) *Session {
	t.Helper()
	c, s := net.Pipe()
	h := sftp.InMemHandler()
	h.FileList = fakeFS{entries}
	srv := sftp.NewRequestServer(s, h, sftp.WithStartDirectory(home))
	go func() { _ = srv.Serve() }()
	sc, err := sftp.NewClientPipe(c, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(); s.Close(); sc.Close() })
	return &Session{Bookmark: b, sftp: sc}
}

// A server controls the names it returns; none may name anything but a direct
// child of the listed directory.
func FuzzListHostileNames(f *testing.F) {
	for _, s := range []string{"ok.txt", "../../etc/passwd", "x/..", "/", "a/.", "new\nline", "\x1b[2J"} {
		f.Add(s, int64(5), uint32(0o644))
	}
	f.Fuzz(func(t *testing.T, name string, size int64, mode uint32) {
		s := fakeSession(t, config.Bookmark{}, "/home/me", fakeLister{fakeInfo{name, size, fs.FileMode(mode)}})
		es, err := s.List("/data")
		if err != nil {
			return
		}
		for _, e := range es {
			if path.Dir(e.Path) != "/data" || e.Path != "/data/"+e.Name {
				t.Errorf("server name %q produced entry %q at %q", name, e.Name, e.Path)
			}
			if e.Size < 0 {
				t.Errorf("negative size %d", e.Size)
			}
		}
	})
}

// The starting directory must be absolute and clean, or "up" and the child
// paths built from it go wrong. SFTP servers do not expand "~".
func FuzzHome(f *testing.F) {
	for _, s := range []string{"", "~", "~/media", "/volume1/media/", "media", "/a/../b", "~bob"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rp string) {
		s := fakeSession(t, config.Bookmark{RemotePath: rp}, "/home/me", nil)
		got := s.Home()
		if rest, ok := strings.CutPrefix(rp+"/", "~/"); ok && got != path.Join("/home/me", rest) {
			t.Errorf("Home() with remote_path %q = %q, ~ not expanded", rp, got)
		}
		if !path.IsAbs(got) || got != path.Clean(got) {
			t.Errorf("Home() with remote_path %q = %q", rp, got)
		}
	})
}
