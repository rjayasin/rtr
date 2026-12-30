package sshx

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/rjayasin/rtr/internal/config"
)

// testServer is an SSH server on loopback that serves this machine's files over
// SFTP and forwards connections, as a jump host does. open counts its clients.
type testServer struct {
	port string
	open chan int // +1 for each client that connects, -1 when it leaves
}

func startServer(t *testing.T) *testServer {
	t.Helper()
	_, hostKey := newKey(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(hostKey)
	s := &testServer{open: make(chan int, 16)}
	addr := listen(t, func(c net.Conn) {
		conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		s.open <- 1
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			go serveChannel(nc)
		}
		_ = conn.Wait()
		s.open <- -1
	})
	_, s.port, _ = net.SplitHostPort(addr)
	return s
}

func serveChannel(nc ssh.NewChannel) {
	switch nc.ChannelType() {
	case "session":
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		for r := range reqs { // the first is the sftp subsystem
			_ = r.Reply(true, nil)
			go func() {
				if srv, err := sftp.NewServer(ch); err == nil {
					_ = srv.Serve()
				}
			}()
		}
	case "direct-tcpip":
		var to struct {
			Host   string
			Port   uint32
			Origin string
			From   uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &to); err != nil {
			return
		}
		out, err := net.Dial("tcp", net.JoinHostPort(to.Host, fmt.Sprint(to.Port)))
		if err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, err.Error())
			return
		}
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		go func() { _, _ = io.Copy(ch, out); ch.Close() }()
		go func() { _, _ = io.Copy(out, ch); out.Close() }()
	}
}

// useServers writes a home directory with a key, and an ssh config in which "box"
// is reached through "gate".
func useServers(t *testing.T, box, gate *testServer) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	priv, _ := newKey(t)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(home, "key")
	if err := os.WriteFile(key, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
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
`, box.port, gate.port, key))
	return home
}

func TestSessionThroughJumpHost(t *testing.T) {
	box, gate := startServer(t), startServer(t)
	useServers(t, box, gate)
	s, err := Open(context.Background(), config.Bookmark{Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if n := <-gate.open; n != 1 {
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
	case <-gate.open:
	case <-time.After(5 * time.Second):
		t.Error("the jump host connection stayed open")
	}
	<-s.Lost()
}

// The first connection records the host's key; a different one is refused.
func TestHostKeyPinned(t *testing.T) {
	box, gate := startServer(t), startServer(t)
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
	_, other := newKey(t)
	line := fmt.Sprintf("[127.0.0.1]:%s %s", gate.port, ssh.MarshalAuthorizedKey(other.PublicKey()))
	if err := os.WriteFile(known, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), b); err == nil || !strings.Contains(err.Error(), "HOST KEY CHANGED") {
		t.Errorf("err = %v", err)
	}
}
