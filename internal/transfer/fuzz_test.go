package transfer

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/util"
)

func FuzzParseProgressLine(f *testing.F) {
	f.Add("  1,234,567  45%   11.22MB/s    0:00:12")
	f.Add("4.59M 100%  120.00MB/s    0:00:00 (xfr#1, to-chk=0/1)")
	f.Add("9999999999999999999P 99999999999999999999% x 0:00:00")
	f.Add("1.2.3K 5% x 0:00:00")
	f.Fuzz(func(t *testing.T, line string) {
		p, ok := ParseProgressLine(line)
		if !ok {
			return
		}
		if p.Bytes < 0 {
			t.Errorf("%q: negative bytes %d", line, p.Bytes)
		}
		if p.Percent < 0 || p.Percent > 100 {
			t.Errorf("%q: percent %v outside 0..100", line, p.Percent)
		}
	})
}

// Attaching to a finished log must land on the same last line and last
// progress sample as having streamed the log live.
func FuzzAttachMatchesPump(f *testing.F) {
	f.Add([]byte("a\n1K 5% 1K/s 0:00:01\r2K 9% 1K/s 0:00:00\rwarn  \npartial"))
	f.Add([]byte("\r\n\r\n   \n"))
	defer func(d time.Duration) { tailPoll = d }(tailPoll)
	tailPoll = 100 * time.Microsecond
	f.Fuzz(func(t *testing.T, data []byte) {
		last := func(evs <-chan Event) (line string, prog Progress) {
			for ev := range evs {
				if ev.Line != "" {
					line = ev.Line
				}
				if ev.Progress != nil {
					prog = *ev.Progress
				}
			}
			return
		}
		ch := make(chan Event)
		go func() { _ = pump(bytes.NewReader(data), ch); close(ch) }()
		wantL, wantP := last(ch)

		log := filepath.Join(t.TempDir(), "x.log")
		if err := os.WriteFile(log, data, 0o600); err != nil {
			t.Fatal(err)
		}
		h, err := Attach(1<<30, log) // above pid_max: never alive
		if err != nil {
			t.Fatal(err)
		}
		gotL, gotP := last(h.Events)
		if gotL != wantL || !reflect.DeepEqual(gotP, wantP) {
			t.Errorf("attach = %q %+v, pump = %q %+v", gotL, gotP, wantL, wantP)
		}
	})
}

// splitRsh mirrors how rsync (main.c, do_cmd) splits its -e value into argv:
// on spaces, with '…' and "…" quoting and a doubled quote for a literal one.
func splitRsh(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		if s[i] == ' ' {
			i++
			continue
		}
		var b strings.Builder
		var q byte
		for ; i < len(s) && (q != 0 || s[i] != ' '); i++ {
			if s[i] == '\'' || s[i] == '"' {
				if q == 0 {
					q = s[i]
					continue
				}
				if q == s[i] {
					if i+1 < len(s) && s[i+1] == q {
						i++
					} else {
						q = 0
						continue
					}
				}
			}
			b.WriteByte(s[i])
		}
		out = append(out, b.String())
	}
	return out
}

func FuzzSSHTransport(f *testing.F) {
	f.Add("/keys/id", "me@bastion:22", 2222)
	f.Add("/my keys/id", "", 22)
	f.Add(`/it's "here"/id`, "", 0)
	f.Fuzz(func(t *testing.T, identity, jump string, port int) {
		if strings.ContainsRune(identity+jump, 0) {
			t.Skip() // cannot appear in argv
		}
		argv := splitRsh(sshTransport(config.Bookmark{Host: "h", Port: port, Identity: identity, JumpHost: jump}))
		find := func(flag string) string {
			for i, a := range argv {
				if a == flag && i+1 < len(argv) {
					return argv[i+1]
				}
			}
			return ""
		}
		if got, want := find("-i"), util.ExpandHome(identity); got != want {
			t.Errorf("ssh sees identity %q, want %q (argv %q)", got, want, argv)
		}
	})
}

// hostSpec mirrors rsync's check_for_hostspec for host:path arguments.
func hostSpec(s string) (host, path string, ok bool) {
	rest, user := s, ""
	if at := strings.IndexByte(s, '@'); at >= 0 && !strings.ContainsAny(s[:at], ":/") {
		user, rest = s[:at+1], s[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		if i := strings.Index(rest, "]:"); i >= 0 {
			return user + rest[1:i], rest[i+2:], true
		}
	}
	i := strings.IndexAny(rest, ":/")
	if i < 0 || rest[i] == '/' {
		return "", s, false
	}
	return user + rest[:i], rest[i+1:], true
}

func FuzzBuildArgsRemoteSpec(f *testing.F) {
	f.Add("me", "nas", "", "/data/a b")
	f.Add("me", "::1", "", "/data/x")
	f.Add("", "", "box", "/data/x")
	f.Add("me", "10.0.0.5", "box", "/data/x")
	f.Fuzz(func(t *testing.T, user, host, alias, src string) {
		if strings.ContainsAny(user+host+alias, "@/[]") || strings.Contains(user+alias, ":") || (host == "" && alias == "") {
			t.Skip()
		}
		b := config.Bookmark{User: user, Host: host, SSHAlias: alias}
		args := BuildArgs(Job{Bookmark: b, Sources: []string{"/" + src}, LocalDest: "/d"})
		h, p, ok := hostSpec(args[len(args)-2])
		want := host
		if alias != "" {
			want = alias // so ssh applies its settings; host is passed separately
			if i := slices.Index(args, "-e"); host != "" && (i < 0 || !slices.Contains(splitRsh(args[i+1]), "HostName="+host)) {
				t.Errorf("host %q is not passed to ssh: %q", host, args)
			}
		}
		if user != "" {
			want = user + "@" + want
		}
		if !ok || h != want || p != "/"+src {
			t.Errorf("rsync sees host %q path %q, want %q %q", h, p, want, "/"+src)
		}
	})
}
