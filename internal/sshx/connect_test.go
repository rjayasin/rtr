package sshx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// listen accepts connections on loopback and passes each to serve.
func listen(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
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
			go serve(c)
		}
	}()
	return l.Addr().String()
}

func newKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return priv, signer
}

var anyHost = &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()}

// A server that accepts the connection but never speaks SSH must not hang the
// client, and cancelling must not wait for the timeout.
func TestConnectSilentServer(t *testing.T) {
	addr := listen(t, func(net.Conn) {})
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
	_, signer := newKey(t)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	addr := listen(t, func(c net.Conn) {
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
	_, host := newKey(t)
	filePriv, fileKey := newKey(t)
	agentPriv, agentKey := newKey(t)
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
		addr := listen(t, func(c net.Conn) { _, _, _, _ = ssh.NewServerConn(c, cfg) })
		methods, cleanup := authMethods([]string{identity})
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
