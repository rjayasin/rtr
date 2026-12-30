package sshx

import (
	"context"
	"crypto/ed25519"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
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
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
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
