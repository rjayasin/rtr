package ui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
)

// noPID is above any real pid_max, so killing it can never hit a process.
const noPID = 1 << 30

var fuzzKeys = []tea.KeyMsg{
	{Type: tea.KeyUp}, {Type: tea.KeyDown}, {Type: tea.KeyLeft}, {Type: tea.KeyRight},
	{Type: tea.KeyEnter}, {Type: tea.KeyEsc}, {Type: tea.KeyTab}, {Type: tea.KeyShiftTab},
	{Type: tea.KeyBackspace}, {Type: tea.KeyCtrlC}, {Type: tea.KeySpace, Runes: []rune(" ")},
}

const fuzzRunes = "/?~.xactnsrlLqyNdejh世"

var fuzzNames = []string{
	"a", "b.txt", ".hidden", "世界世界世界世界世界世界.txt", "e\u0301\u0301", "👩‍👩‍👧 family",
	"new\nline", "tab\tname", "\x1b[2J\x1b[31mred", "bell\a", "bad\xffutf8", "c1\u009b2J",
	strings.Repeat("long", 40), " ", "*", "[",
}

// checkFrame asserts what every frame must satisfy: no control characters
// beyond styling, and no row wider than the window.
func checkFrame(t *testing.T, m model) {
	t.Helper()
	v := m.View()
	for _, r := range ansi.Strip(v) {
		if r != '\n' && unicode.IsControl(r) {
			t.Fatalf("control character %U reached the terminal:\n%q", r, v)
		}
	}
	if m.screen != screenBrowser {
		return
	}
	lines := strings.Split(v, "\n")
	// Below these sizes the layout's minimums win and the terminal clips.
	if m.width >= 40 {
		for _, l := range lines {
			if w := ansi.StringWidth(l); w > m.width {
				t.Fatalf("row is %d wide in a %d window: %q", w, m.width, l)
			}
		}
	}
	if m.height >= 9+len(m.transfers) && len(lines) > m.height {
		t.Fatalf("%d rows in a %d window:\n%s", len(lines), m.height, ansi.Strip(v))
	}
}

// FuzzUI plays an arbitrary sequence of keys, resizes and background messages
// against the model. Commands are never run, so nothing is dialed or spawned.
func FuzzUI(f *testing.F) {
	f.Add([]byte{0x40, 3, 0x80, 0x81, 0x82, 0x83, 0x05})
	f.Add([]byte{0x40, 200, 4, 4, 6, 6, 0x24, 5, 5, 7, 4})
	f.Add([]byte("\x40\x09\x04\x04\x50\x00\x60\x03\x06\x06\x22\x70\x01"))
	f.Fuzz(playScript)
}

func playScript(t *testing.T, script []byte) {
	if len(script) > 200 {
		t.Skip()
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir) // deleting a bookmark saves the config
	dst := filepath.Join(dir, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	m := testModel()
	m.startDir = dst
	m.localName = "host"
	listing := func(b byte) []sshx.Entry {
		var es []sshx.Entry
		for i := range int(b) % len(fuzzNames) {
			n := fuzzNames[(i+int(b))%len(fuzzNames)]
			es = append(es, sshx.Entry{Name: n, Path: "/d/" + n, IsDir: (i+int(b))%3 == 0,
				Size: max(int64(i)<<(b%63), 0), ModTime: time.Unix(int64(b)*int64(i%4), 0)})
		}
		return es
	}
	for i := 0; i < len(script); i++ {
		b := script[i]
		arg := byte(0)
		if i+1 < len(script) {
			arg = script[i+1]
		}
		var msg tea.Msg
		switch {
		case b < 0x40:
			if int(b) < len(fuzzKeys) {
				k := fuzzKeys[b]
				if m.destActive && k.Type == tea.KeyEnter {
					if m.destUpload {
						k = tea.KeyMsg{Type: tea.KeyEsc} // uploads need a live server
					} else {
						m.destInput.SetValue(dst) // never create typed paths
					}
				}
				msg = k
			} else {
				rs := []rune(fuzzRunes)
				msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{rs[int(b)%len(rs)]}}
			}
		case b < 0x50:
			i++
			msg = connectedMsg{conn: m.connID, session: &sshx.Session{Bookmark: config.Bookmark{Name: "nas"}}, dir: "/d", entries: listing(arg)}
		case b < 0x58:
			i++
			if m.session != nil {
				msg = listedMsg{session: m.session, nav: m.navID, dir: []string{"/", "/d", "/d/a", "/d/tab\tname"}[arg%4], entries: listing(arg)}
			}
		case b < 0x60:
			i++
			msg = startedMsg{id: int(arg) % 4, handle: &transfer.Handle{PID: noPID}}
		case b < 0x70:
			i++
			evs := []transfer.Event{
				{Progress: &transfer.Progress{Percent: float64(arg) / 2, Bytes: int64(arg) << 40, Rate: "1.00MB/s", ETA: "0:00:42"}},
				{Line: fuzzNames[int(arg)%len(fuzzNames)]},
				{Done: true}, {Done: true, Err: errors.New("exit status 23\nmore")},
				{Done: true, Err: transfer.ErrExitUnknown},
			}
			msg = evMsg{id: int(arg) % 4, ev: evs[int(b)%len(evs)]}
		case b < 0x78:
			i++
			msg = dropXferMsg{id: int(arg) % 4}
		case b < 0x80:
			i++
			msg = errMsg{err: errors.New("sftp: " + fuzzNames[int(arg)%len(fuzzNames)])}
			if arg >= 0x80 && m.session != nil {
				msg = lostMsg{m.session}
			}
		case b < 0xc0:
			i++
			msg = tea.WindowSizeMsg{Width: int(b-0x80) * 3, Height: int(arg) % 60}
		default:
			i++
			m.localEntries = nil
			for _, e := range listing(arg) {
				m.localEntries = append(m.localEntries, localEntry{name: e.Name, isDir: e.IsDir, size: e.Size, modTime: e.ModTime})
			}
			m.localCursor, m.localOffset = 0, 0
		}
		if msg == nil {
			continue
		}
		wasOpen := m.destActive
		nm, _ := m.Update(msg)
		m = nm.(model)
		checkFrame(t, m)
		if m.focus == focusTransfers && len(m.transfers) > 0 && (m.xferCursor < 0 || m.xferCursor >= len(m.transfers)) {
			t.Fatalf("transfer cursor %d of %d", m.xferCursor, len(m.transfers))
		}
		if !wasOpen && m.destActive && !m.destUpload && len(m.selected) > 0 && len(m.pendingSources) != len(m.selected) {
			t.Fatalf("%d selected but %d queued: %q", len(m.selected), len(m.pendingSources), m.pendingSources)
		}
	}
}

// Cancelling must delete only what the job could have created, whatever
// characters the transferred name contains.
func FuzzCancelCleanup(f *testing.F) {
	f.Add("plain", ".other.AbC123")
	f.Add("*", ".zshrc.backup")
	f.Add("[a-z]", ".b.backup")
	f.Add("[", ".[.AbC123")
	f.Add(`back\slash`, ".x")
	f.Fuzz(func(t *testing.T, name, bystander string) {
		bad := func(s string) bool {
			return s == "" || s == "." || s == ".." || len(s) > 200 || strings.ContainsAny(s, "/\x00")
		}
		if bad(name) || bad(bystander) || name == bystander {
			t.Skip()
		}
		dir := t.TempDir()
		write := func(n string) {
			if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
				t.Skip()
			}
		}
		write(bystander)
		sources := []string{"/r/" + name}
		remove := cleanupTargets(dir, sources)
		write(name)
		if err := os.Mkdir(filepath.Join(dir, transfer.PartialDir), 0o700); err != nil {
			t.Skip()
		}
		write(filepath.Join(transfer.PartialDir, name))
		cleanupPartial(&xfer{dest: dir, sources: sources, cleanupRemove: remove})
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Errorf("partial %q left behind", name)
		}
		if _, err := os.Lstat(filepath.Join(dir, transfer.PartialDir)); err == nil {
			t.Errorf("partial directory left behind for %q", name)
		}
		if _, err := os.Lstat(filepath.Join(dir, bystander)); err != nil {
			t.Errorf("cancelling %q deleted unrelated %q", name, bystander)
		}
	})
}
