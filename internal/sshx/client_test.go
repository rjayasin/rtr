package sshx

import (
	"context"
	"crypto/ed25519"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/skeema/knownhosts"
	"golang.org/x/crypto/ssh"
)

// useSSHConfig points ssh at a config file holding text.
func useSSHConfig(t *testing.T, text string) {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh not installed")
	}
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	old := sshOptions
	sshOptions = []string{"-F", path}
	t.Cleanup(func() { sshOptions = old })
}

// ~/.ssh/config applies whether a host is named by Host or by ssh_alias, and the
// bookmark's own settings win over it.
func TestResolve(t *testing.T) {
	useSSHConfig(t, `
Host box
	HostName 10.0.0.5
	User admin
	Port 2222
	IdentityFile /keys/box
	ProxyJump gate
Match host 10.0.0.6
	User matched
`)
	mine := filepath.Join(t.TempDir(), "id") // ssh skips one that doesn't exist
	if err := os.WriteFile(mine, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		b    config.Bookmark
		want target
		id   string
	}{
		{"host", config.Bookmark{Host: "box"}, target{host: "10.0.0.5", port: "2222", user: "admin", jump: "gate"}, "/keys/box"},
		{"alias", config.Bookmark{SSHAlias: "box"}, target{host: "10.0.0.5", port: "2222", user: "admin", jump: "gate"}, "/keys/box"},
		{"overrides", config.Bookmark{SSHAlias: "box", Host: "other", User: "me", Port: 22, Identity: mine, JumpHost: "a,me@b:23"},
			target{host: "other", port: "22", user: "me", jump: "a,me@b:23"}, mine},
		{"match", config.Bookmark{Host: "10.0.0.6", Port: 5}, target{host: "10.0.0.6", port: "5", user: "matched"}, ""},
		{"ipv6", config.Bookmark{Host: "[::1]", User: "me"}, target{host: "::1", port: "22", user: "me"}, ""},
	} {
		got, err := resolve(context.Background(), tc.b)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if tc.id != "" && (len(got.identities) == 0 || got.identities[0] != tc.id) {
			t.Errorf("%s: identities = %q, want %q first", tc.name, got.identities, tc.id)
		}
		got.identities = nil
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: resolve() = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A ProxyJump that leads back to itself must fail rather than recurse forever.
func TestJumpLoop(t *testing.T) {
	useSSHConfig(t, "Host a\n\tProxyJump b\nHost b\n\tProxyJump a\n")
	if _, err := Dial(context.Background(), config.Bookmark{Host: "a"}); err == nil || !strings.Contains(err.Error(), "too many jump hosts") {
		t.Errorf("err = %v", err)
	}
}

// parseJump splits a ProxyJump spec into user, host, and port, leaving the port
// unset (so EffectivePort defaults to 22) when none is given.
func TestParseJump(t *testing.T) {
	cases := []struct {
		spec    string
		user    string
		host    string
		port    int // 0 means unspecified
		effPort int
	}{
		{"user@bastion:2222", "user", "bastion", 2222, 2222},
		{"bastion", "", "bastion", 0, 22},
		{"bastion:22", "", "bastion", 22, 22},
		{"me@host", "me", "host", 0, 22},
		{"me@[::1]:2222", "me", "::1", 2222, 2222}, // IPv6 literal
	}
	for _, tc := range cases {
		b := parseJump(tc.spec)
		if b.User != tc.user || b.Host != tc.host || b.Port != tc.port {
			t.Errorf("parseJump(%q) = {User:%q Host:%q Port:%d}, want {User:%q Host:%q Port:%d}",
				tc.spec, b.User, b.Host, b.Port, tc.user, tc.host, tc.port)
		}
		if got := b.EffectivePort(); got != tc.effPort {
			t.Errorf("parseJump(%q).EffectivePort() = %d, want %d", tc.spec, got, tc.effPort)
		}
	}
}

// A known_hosts file without a final newline must stay readable after a new
// host is trusted.
func TestAppendKnownHostNoFinalNewline(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(knownhosts.Line([]string{"old.example"}, key)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendKnownHost(path, "new.example:22", &net.TCPAddr{}, key); err != nil {
		t.Fatal(err)
	}
	db, err := knownhosts.NewDB(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"old.example:22", "new.example:22"} {
		if len(db.HostKeys(h)) != 1 {
			t.Errorf("%s: no key found", h)
		}
	}
}
