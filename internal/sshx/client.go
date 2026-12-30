// Package sshx wraps SSH dialing and SFTP directory browsing for rtr. It mirrors
// the auth conventions of the user's existing tooling: prefer ssh-agent, fall
// back to an explicit identity file, honor ~/.ssh/config aliases, and verify host
// keys against ~/.ssh/known_hosts with accept-on-first-use semantics.
package sshx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/util"
	"github.com/skeema/knownhosts"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// connectTimeout bounds reaching a host and completing its SSH handshake, long
// enough to confirm a key on a security token. A variable so tests can shorten it.
var connectTimeout = 30 * time.Second

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// target is where and how to connect, once ~/.ssh/config has been applied.
type target struct {
	host, port, user string
	identities       []string
	jump             string // ProxyJump hops, comma separated; the last is nearest the host
}

// sshOptions are extra options for the ssh command, for tests.
var sshOptions []string

// resolve asks ssh itself how it would connect to the bookmark, so that every
// ~/.ssh/config feature (HostName, ProxyJump, Match, Include, ...) means the same
// here as it does for the transfers, which run ssh.
func resolve(ctx context.Context, b config.Bookmark) (target, error) {
	args := append([]string{"-G", "-T"}, sshOptions...)
	args = append(args, b.SSHArgs()...)
	if b.User != "" {
		args = append(args, "-l", b.User)
	}
	cmd := exec.CommandContext(ctx, "ssh", append(args, "--", unbracket(b.SSHHost()))...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = errors.New(msg)
		}
		return target{}, fmt.Errorf("ssh config: %w", err)
	}
	var t target
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch k {
		case "hostname":
			t.host = unbracket(v)
		case "port":
			t.port = v
		case "user":
			t.user = v
		case "identityfile":
			t.identities = append(t.identities, v)
		case "proxyjump":
			if v != "none" {
				t.jump = v
			}
		}
	}
	tokens := strings.NewReplacer("%%", "%", "%d", homeDir(), "%h", t.host, "%r", t.user)
	for i, id := range t.identities {
		t.identities[i] = util.ExpandHome(tokens.Replace(id))
	}
	return t, nil
}

// authMethods assembles the SSH auth methods: configured identity files, then
// ssh-agent, then the default key files, so a missing identity never leaves us
// with no methods when a usable default key is present. They are offered as one
// method because x/crypto tries each kind of method only once. The returned
// cleanup closes the ssh-agent socket connection (a no-op when no agent is
// used); callers must invoke it once the handshake has completed, since the
// agent is only consulted during authentication.
func authMethods(identities []string) (methods []ssh.AuthMethod, cleanup func()) {
	cleanup = func() {}
	var defaults []string
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		defaults = append(defaults, filepath.Join(homeDir(), ".ssh", name))
	}
	readKeys := func(paths []string, skip []string) (signers []ssh.Signer) {
		for _, p := range paths {
			if slices.Contains(skip, p) {
				continue
			}
			if data, err := os.ReadFile(p); err == nil {
				// Encrypted keys without a passphrase prompt are left to the agent.
				if s, err := ssh.ParsePrivateKey(data); err == nil {
					signers = append(signers, s)
				}
			}
		}
		return signers
	}
	var fromAgent func() ([]ssh.Signer, error)
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			cleanup = func() { conn.Close() }
			fromAgent = agent.NewClient(conn).Signers
		}
	}
	return []ssh.AuthMethod{ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		signers := readKeys(identities, defaults)
		if fromAgent != nil {
			if s, err := fromAgent(); err == nil {
				signers = append(signers, s...)
			}
		}
		return append(signers, readKeys(defaults, nil)...), nil
	})}, cleanup
}

// hostKeyConfig builds the host-key verification callback and the list of host
// key algorithms already pinned for addr. An unknown host is trusted on first
// use (its key is appended), matching OpenSSH's StrictHostKeyChecking=accept-new;
// a *changed* key is rejected. Returning the pinned algorithms lets the client
// prefer the same key type already in known_hosts — without this, x/crypto picks
// from its own global order (RSA before ed25519) and falsely reports a changed
// key when only a different type was pinned (e.g. by OpenSSH).
func hostKeyConfig(path, addr string) (ssh.HostKeyCallback, []string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		f.Close()
	}
	db, err := knownhosts.NewDB(path)
	if err != nil {
		return nil, nil, err
	}
	verify := db.HostKeyCallback()
	cb := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		switch err := verify(hostname, remote, key); {
		case err == nil:
			return nil
		case knownhosts.IsHostKeyChanged(err):
			return fmt.Errorf("REMOTE HOST KEY CHANGED for %s — possible attack; "+
				"fix ~/.ssh/known_hosts manually if expected", hostname)
		case knownhosts.IsHostUnknown(err):
			return appendKnownHost(path, hostname, remote, key)
		default:
			return err
		}
	}
	// Empty for an unknown host, in which case x/crypto falls back to its default
	// algorithm order (fine for trust-on-first-use).
	return cb, db.HostKeyAlgorithms(addr), nil
}

func appendKnownHost(path, hostname string, remote net.Addr, key ssh.PublicKey) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	var line bytes.Buffer
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		// Without a final newline the new entry would run into the last one,
		// making the whole file unreadable.
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			line.WriteByte('\n')
		}
	}
	if err := knownhosts.WriteKnownHost(&line, hostname, remote, key); err != nil {
		return err
	}
	_, err = f.Write(line.Bytes())
	return err
}

// clientConfig builds the SSH client config. The returned cleanup releases the
// ssh-agent connection backing the auth methods and must be called once the
// handshake using this config has finished.
func clientConfig(t target) (*ssh.ClientConfig, func(), error) {
	addr := net.JoinHostPort(t.host, t.port)
	cb, hostKeyAlgos, err := hostKeyConfig(filepath.Join(homeDir(), ".ssh", "known_hosts"), addr)
	if err != nil {
		return nil, func() {}, err
	}
	methods, cleanup := authMethods(t.identities)
	return &ssh.ClientConfig{
		User:              t.user,
		Auth:              methods,
		HostKeyCallback:   cb,
		HostKeyAlgorithms: hostKeyAlgos,
	}, cleanup, nil
}

// maxJumps bounds a chain of jump hosts, which ~/.ssh/config can make circular.
const maxJumps = 8

// Dial opens an SSH connection for the bookmark, transparently routing through
// jump hosts when any are configured. Cancelling ctx abandons the attempt.
func Dial(ctx context.Context, b config.Bookmark) (*ssh.Client, error) {
	if b.SSHHost() == "" {
		return nil, errors.New("bookmark has no host")
	}
	return dial(ctx, b, 0)
}

func dial(ctx context.Context, b config.Bookmark, jumps int) (*ssh.Client, error) {
	t, err := resolve(ctx, b)
	if err != nil {
		return nil, err
	}
	addr := net.JoinHostPort(t.host, t.port)
	if t.jump == "" {
		return handshake(ctx, new(net.Dialer).DialContext, addr, t)
	}
	if jumps == maxJumps {
		return nil, errors.New("too many jump hosts; does ProxyJump in ~/.ssh/config loop?")
	}
	// As ssh does: reach the last hop first, through the ones before it.
	rest, last := "", t.jump
	if i := strings.LastIndexByte(t.jump, ','); i >= 0 {
		rest, last = t.jump[:i], t.jump[i+1:]
	}
	jb := parseJump(last)
	jb.JumpHost = rest
	jclient, err := dial(ctx, jb, jumps+1)
	if err != nil {
		return nil, fmt.Errorf("jump host %s: %w", last, err)
	}
	client, err := handshake(ctx, jclient.DialContext, addr, t)
	if err != nil {
		jclient.Close()
		return nil, fmt.Errorf("via jump host %s: %w", last, err)
	}
	go func() {
		_ = client.Wait()
		jclient.Close()
	}()
	return client, nil
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// handshake connects to t at addr. The agent is only needed until it returns.
func handshake(ctx context.Context, dial dialFunc, addr string, t target) (*ssh.Client, error) {
	cfg, cleanup, err := clientConfig(t)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return connect(ctx, dial, addr, cfg)
}

// connect dials addr and performs the SSH handshake. ssh.ClientConfig.Timeout
// covers only the dial, so a server that accepts and then says nothing would
// otherwise hang it for good; here connectTimeout and ctx cover both.
func connect(ctx context.Context, dial dialFunc, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, connectTimeout, errors.New("timed out"))
	defer cancel()
	fail := func(err error) error {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return fmt.Errorf("connect to %s: %w", addr, err)
	}
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, fail(err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if !stop() && err == nil {
		err = context.Cause(ctx) // ended just as the handshake finished
	}
	if err != nil {
		conn.Close()
		return nil, fail(err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// parseJump parses a ProxyJump spec like "user@bastion:2222".
func parseJump(spec string) config.Bookmark {
	var b config.Bookmark
	if at := strings.LastIndex(spec, "@"); at >= 0 {
		b.User = spec[:at]
		spec = spec[at+1:]
	}
	if h, p, err := net.SplitHostPort(spec); err == nil {
		b.Host = h
		if n, err := strconv.Atoi(p); err == nil {
			b.Port = n
		}
	} else {
		b.Host = unbracket(spec)
	}
	return b
}

// unbracket strips the brackets from an IPv6 literal written as "[::1]";
// net.JoinHostPort adds its own.
func unbracket(host string) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	return host
}
