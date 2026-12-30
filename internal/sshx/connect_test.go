package sshx

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/rjayasin/rtr/internal/sshtest"
)

var anyHost = &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()}

// A server that accepts the connection but never speaks SSH must not hang the
// client, and cancelling must not wait for the timeout.
func TestConnectSilentServer(t *testing.T) {
	addr := sshtest.Listen(t, func(net.Conn) {})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := connect(ctx, new(net.Dialer).DialContext, addr, anyHost); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("cancel: err = %v after %v", err, time.Since(start))
	}

	old := connectTimeout
	connectTimeout = 50 * time.Millisecond
	t.Cleanup(func() { connectTimeout = old })
	if _, err := connect(context.Background(), new(net.Dialer).DialContext, addr, anyHost); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("timeout: err = %v", err)
	}
}

// A server that stops answering is noticed by the keepalive.
func TestKeepAliveClosesDeadConnection(t *testing.T) {
	_, signer := sshtest.NewKey(t)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	addr := sshtest.Listen(t, func(c net.Conn) {
		_, _, _, _ = ssh.NewServerConn(c, cfg) // requests are never answered
	})
	client, err := connect(context.Background(), new(net.Dialer).DialContext, addr, anyHost)
	if err != nil {
		t.Fatal(err)
	}
	lost := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(lost)
	}()
	go keepAlive(client, lost, 10*time.Millisecond, 50*time.Millisecond)
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Error("dead connection was not closed")
	}
}

// An ssh-agent holding only other keys must not stop the identity file from
// being tried, nor the other way round.
func TestAgentAndIdentityFile(t *testing.T) {
	_, host := sshtest.NewKey(t)
	filePriv, fileKey := sshtest.NewKey(t)
	agentPriv, agentKey := sshtest.NewKey(t)
	t.Setenv("HOME", t.TempDir()) // no default keys

	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: agentPriv}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "rtr") // t.TempDir can exceed a socket path's limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _ = agent.ServeAgent(keyring, c) }()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)

	block, err := ssh.MarshalPrivateKey(filePriv, "")
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(dir, "id")
	if err := os.WriteFile(identity, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, accepted := range map[string]ssh.Signer{"identity file": fileKey, "agent": agentKey} {
		cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(k.Marshal(), accepted.PublicKey().Marshal()) {
				return nil, errors.New("unknown key")
			}
			return nil, nil
		}}
		cfg.AddHostKey(host)
		addr := sshtest.Listen(t, func(c net.Conn) { _, _, _, _ = ssh.NewServerConn(c, cfg) })
		methods, cleanup := authMethods([]string{filepath.Join(dir, "missing"), identity})
		client, err := connect(context.Background(), new(net.Dialer).DialContext, addr,
			&ssh.ClientConfig{Auth: methods, HostKeyCallback: ssh.InsecureIgnoreHostKey()})
		cleanup()
		if err != nil {
			t.Errorf("server accepting only the %s key: %v", name, err)
			continue
		}
		client.Close()
	}
}

// stubborn is a connection that ignores the first Close, as if it came too late.
type stubborn struct {
	net.Conn
	closed atomic.Bool
}

func (c *stubborn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.Conn.Close()
}

// Cancelling just as the handshake completes must not leave a connection open.
func TestCancelAsHandshakeCompletes(t *testing.T) {
	_, signer := sshtest.NewKey(t)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	gone := make(chan struct{})
	addr := sshtest.Listen(t, func(c net.Conn) {
		if conn, _, _, err := ssh.NewServerConn(c, cfg); err == nil {
			_ = conn.Wait()
			close(gone)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		return &stubborn{Conn: c}, err
	}
	closing := &ssh.ClientConfig{HostKeyCallback: func(string, net.Addr, ssh.PublicKey) error {
		cancel()
		time.Sleep(50 * time.Millisecond) // let the cancellation reach Close
		return nil
	}}
	if _, err := connect(ctx, dial, addr, closing); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want canceled", err)
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
}

func TestKnownHostsErrors(t *testing.T) {
	_, signer := sshtest.NewKey(t)
	dir := t.TempDir()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 22}
	if err := appendKnownHost(dir, "h:22", addr, signer.PublicKey()); err == nil {
		t.Error("a directory cannot be known_hosts")
	}
	if err := appendKnownHost(filepath.Join(dir, "known"), "two words:22", addr, signer.PublicKey()); err == nil {
		t.Error("a host with a space must not be written")
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("h ssh-ed25519 !!!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hostKeyConfig(bad, "h:22"); err == nil {
		t.Error("an unreadable known_hosts must be reported")
	}
}

func TestSessionZeroValueClose(t *testing.T) {
	if err := new(Session).Close(); err != nil {
		t.Error(err)
	}
}
