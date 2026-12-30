// Package sshtest provides an SSH server for tests.
package sshtest

import (
	"crypto/ed25519"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Server is an SSH server on loopback that serves this machine's files over
// SFTP and forwards connections, as a jump host does. Open counts its clients.
type Server struct {
	Port string
	Open chan int // +1 for each client that connects, -1 when it leaves
}

// Start starts a Server, which accepts any key.
func Start(t *testing.T) *Server {
	t.Helper()
	return StartServing(t, func(ch ssh.Channel) {
		if srv, err := sftp.NewServer(ch); err == nil {
			_ = srv.Serve()
		}
	})
}

// StartServing starts a Server whose SFTP subsystem is serve.
func StartServing(t *testing.T, serve func(ssh.Channel)) *Server {
	t.Helper()
	_, hostKey := NewKey(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(hostKey)
	s := &Server{Open: make(chan int, 16)}
	addr := Listen(t, func(c net.Conn) {
		conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		s.Open <- 1
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			go serveChannel(nc, serve)
		}
		_ = conn.Wait()
		s.Open <- -1
	})
	_, s.Port, _ = net.SplitHostPort(addr)
	return s
}

func serveChannel(nc ssh.NewChannel, serve func(ssh.Channel)) {
	switch nc.ChannelType() {
	case "session":
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		for r := range reqs { // the first is the sftp subsystem
			_ = r.Reply(true, nil)
			go serve(ch)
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

// Listen accepts connections on loopback and passes each to serve.
func Listen(t *testing.T, serve func(net.Conn)) string {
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

// NewKey makes a key pair.
func NewKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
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

// WriteKey writes a new private key to path.
func WriteKey(t *testing.T, path string) {
	t.Helper()
	priv, _ := NewKey(t)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}
