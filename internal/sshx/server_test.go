package sshx

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshtest"
)

// useServers writes a home directory with a key, and an ssh config in which "box"
// is reached through "gate".
func useServers(t *testing.T, box, gate *sshtest.Server) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	key := filepath.Join(home, "key")
	sshtest.WriteKey(t, key)
	useSSHConfig(t, fmt.Sprintf(`
Host box
	HostName 127.0.0.1
	Port %s
	ProxyJump gate
Host gate
	HostName 127.0.0.1
	Port %s
Host *
	User me
	IdentityFile %s
`, box.Port, gate.Port, key))
	return home
}

func TestSessionThroughJumpHost(t *testing.T) {
	box, gate := sshtest.Start(t), sshtest.Start(t)
	useServers(t, box, gate)
	s, err := Open(context.Background(), config.Bookmark{Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if n := <-gate.Open; n != 1 {
		t.Fatal("the jump host was not used")
	}

	dir := t.TempDir()
	if err := s.MkdirAll(filepath.Join(dir, "sub/.part")); err != nil {
		t.Fatal(err)
	}
	for name, size := range map[string]int{"a": 10, "sub/b": 5, "sub/.part/c": 1} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("sub", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	entries, err := s.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, fmt.Sprint(e.Name, " ", e.IsDir))
	}
	slices.Sort(got)
	if want := []string{"a false", "link true", "sub true"}; !slices.Equal(got, want) {
		t.Errorf("List() = %q, want %q", got, want)
	}
	if n := s.PathSize(context.Background(), dir); n < 16 {
		t.Errorf("PathSize() = %d, want at least 16", n)
	}
	s.RemoveDirsNamed(dir, ".part")
	if _, err := s.Lstat(filepath.Join(dir, "sub/.part")); !os.IsNotExist(err) {
		t.Errorf(".part should be gone, got %v", err)
	}
	if err := s.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Error(err)
	}

	s.Close()
	select {
	case <-gate.Open:
	case <-time.After(5 * time.Second):
		t.Error("the jump host connection stayed open")
	}
	<-s.Lost()
}

// The first connection records the host's key; a different one is refused.
func TestHostKeyPinned(t *testing.T) {
	box, gate := sshtest.Start(t), sshtest.Start(t)
	home := useServers(t, box, gate)
	b := config.Bookmark{Host: "gate"}
	for range 2 {
		s, err := Open(context.Background(), b)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	known := filepath.Join(home, ".ssh/known_hosts")
	data, err := os.ReadFile(known)
	if err != nil || strings.Count(string(data), "\n") != 1 {
		t.Fatalf("known_hosts = %q, %v; want one line", data, err)
	}
	_, other := sshtest.NewKey(t)
	line := fmt.Sprintf("[127.0.0.1]:%s %s", gate.Port, ssh.MarshalAuthorizedKey(other.PublicKey()))
	if err := os.WriteFile(known, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), b); err == nil || !strings.Contains(err.Error(), "HOST KEY CHANGED") {
		t.Errorf("err = %v", err)
	}
}

func TestOpenErrors(t *testing.T) {
	gate := sshtest.Start(t)
	down := sshtest.Listen(t, func(c net.Conn) { c.Close() })
	_, port, _ := net.SplitHostPort(down)
	home := useServers(t, &sshtest.Server{Port: port}, gate)

	for name, tc := range map[string]struct {
		b    config.Bookmark
		want string
	}{
		"no host":              {config.Bookmark{}, "bookmark has no host"},
		"bad option":           {config.Bookmark{Host: "gate", Port: 99999}, "ssh config: "},
		"host down":            {config.Bookmark{Host: "box"}, "via jump host gate: "},
		"jump host down":       {config.Bookmark{Host: "gate", JumpHost: "box"}, "jump host box: "},
		"first jump host down": {config.Bookmark{Host: "gate", JumpHost: "nowhere.invalid,gate"}, "jump host gate: jump host nowhere.invalid: "},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Open(context.Background(), tc.b); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q first", err, tc.want)
			}
		})
	}

	t.Run("no sftp", func(t *testing.T) {
		s := sshtest.StartServing(t, func(ch ssh.Channel) { ch.Close() })
		if _, err := Open(context.Background(), config.Bookmark{Host: "gate", Port: atoi(t, s.Port)}); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("known_hosts unusable", func(t *testing.T) {
		if err := os.RemoveAll(filepath.Join(home, ".ssh")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".ssh"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(context.Background(), config.Bookmark{Host: "gate"}); err == nil {
			t.Error("want an error")
		}
	})
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A key marked @revoked in known_hosts is refused, not trusted again.
func TestRevokedHostKey(t *testing.T) {
	gate := sshtest.Start(t)
	home := useServers(t, gate, gate)
	b := config.Bookmark{Host: "gate"}
	s, err := Open(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	known := filepath.Join(home, ".ssh/known_hosts")
	line, err := os.ReadFile(known)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(known, append([]byte("@revoked "), line...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), b); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("err = %v", err)
	}
}

func TestResolvePath(t *testing.T) {
	gate := sshtest.Start(t)
	useServers(t, gate, gate)
	s, err := Open(context.Background(), config.Bookmark{Host: "gate", RemotePath: "~/sub/"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	home, err := os.Getwd() // where the server runs
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Home(), filepath.Join(home, "sub"); got != want {
		t.Errorf("Home() = %q, want %q", got, want)
	}
	for p, want := range map[string]string{"~": home, "": home, "x": home + "/x", "/a/../b": "/b"} {
		if got := s.Resolve(p); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", p, got, want)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := s.List(missing); err == nil {
		t.Error("List of a missing directory should fail")
	}
	if n := s.PathSize(context.Background(), missing); n != 0 {
		t.Errorf("PathSize of a missing path = %d", n)
	}
	if err := s.Remove(missing); err == nil {
		t.Error("Remove of a missing file should fail")
	}
}

type badNames struct{ sftp.FileLister }

func (badNames) Filelist(*sftp.Request) (sftp.ListerAt, error) { return badNames{}, nil }

func (badNames) ListAt(out []os.FileInfo, offset int64) (int, error) {
	names := []string{"x/..", "", "/", "ok"} // the client keeps only the last element
	if offset > 0 {
		return 0, io.EOF
	}
	for i, n := range names {
		out[i] = fakeInfo{name: n}
	}
	return len(names), io.EOF
}

// A hostile server must not be able to list the directory itself or its parent.
func TestListDropsPathsOutsideDir(t *testing.T) {
	srv := sshtest.StartServing(t, func(ch ssh.Channel) {
		h := sftp.InMemHandler()
		h.FileList = badNames{}
		_ = sftp.NewRequestServer(ch, h).Serve()
	})
	useServers(t, srv, srv)
	s, err := Open(context.Background(), config.Bookmark{Host: "gate"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entries, err := s.List("/dir")
	if err != nil || len(entries) != 1 || entries[0].Path != "/dir/ok" {
		t.Errorf("List() = %+v, %v; want only /dir/ok", entries, err)
	}
}

// Cancelling must also work after the login, while SFTP is still starting.
func TestCancelWhileSFTPStarts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv := sshtest.StartServing(t, func(ssh.Channel) { cancel() }) // never answers
	useServers(t, srv, srv)
	if _, err := Open(ctx, config.Bookmark{Host: "gate"}); err == nil {
		t.Error("want an error")
	}
}
