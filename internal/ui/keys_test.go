package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshtest"
	"github.com/rjayasin/rtr/internal/sshx"
)

func TestBookmarkForm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(t, New(cfg, "dev"))
	if v := a.View(); !strings.Contains(v, "No bookmarks yet") {
		t.Errorf("no hint on an empty list:\n%s", v)
	}

	a.keys("n", "enter")
	if a.err == nil || !strings.Contains(a.View(), "host or ssh_config alias is required") {
		t.Errorf("a bookmark without a host was accepted:\n%s", a.View())
	}
	a.send(cursor.Blink()) // not a key: ignored
	a.keys("first", "tab", "me", "down", "h1", "enter")
	a.keys("n", "second", "shift+tab", "alias", "up", "gate", "enter")
	want := []config.Bookmark{{Name: "first", User: "me", Host: "h1"}, {Name: "second", SSHAlias: "alias", JumpHost: "gate"}}
	if got := cfg.Bookmarks; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("bookmarks = %+v, want %+v", got, want)
	}

	a.keys("down", "k", "k", "j", "j", "up") // stops at either end
	if a.bmCursor != 0 {
		t.Errorf("cursor = %d", a.bmCursor)
	}
	a.keys("e", "!", "enter")
	if got := cfg.Bookmarks[0].Name; got != "first!" || len(cfg.Bookmarks) != 2 {
		t.Errorf("after editing: %+v", cfg.Bookmarks)
	}
	a.send(cursor.Blink()) // here too
	a.keys("e", "?", "esc")
	if a.screen != screenBookmarks || cfg.Bookmarks[0].Name != "first!" {
		t.Error("esc should discard the edit")
	}

	if err := os.WriteFile(path, []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	a.keys("e", "enter")
	if a.screen != screenForm || a.err == nil {
		t.Error("a failed save should keep the form open and say why")
	}
}

// The prompt fits a long name even when that makes it taller than the screen's
// own content.
func TestDeletePromptLongName(t *testing.T) {
	cfg := config.Default()
	cfg.Bookmarks = []config.Bookmark{{Name: strings.Repeat("long name ", 30) + "END", Host: "h"}}
	a := newApp(t, New(cfg, "dev"))
	a.send(tea.WindowSizeMsg{Width: 60, Height: 24})
	a.keys("d")
	if v := ansi.Strip(a.View()); !strings.Contains(v, "END?") || !strings.Contains(v, "[ No ]") {
		t.Errorf("prompt is cut off:\n%s", v)
	}
}

// browser is an app showing /r, with files a (10 bytes), b (20) and c (30),
// oldest first, in both panes; the local one is closed.
func browser(t *testing.T) *app {
	t.Helper()
	m := testModel()
	m.startDir = t.TempDir()
	m.screen = screenBrowser
	m.cwd = "/r"
	for i, n := range []string{"a", "b", "c"} {
		mod := time.Unix(int64(1000*i), 0)
		size := 10 * (i + 1)
		p := filepath.Join(m.startDir, n)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		m.entries = append(m.entries, sshx.Entry{Name: n, Path: "/r/" + n, Size: int64(size), ModTime: mod})
	}
	sortEntries(m.entries, m.sortMode)
	return newApp(t, m)
}

// Each sort key sorts one way, then the other, and the help says which.
func TestSortKeys(t *testing.T) {
	a := browser(t)
	names := func() (s string) {
		if a.focus == focusLocal {
			for _, e := range a.displayedLocalEntries() {
				s += e.name
			}
			return s
		}
		for _, e := range a.displayedEntries() {
			s += e.Name
		}
		return s
	}
	for _, pane := range []string{"remote", "local"} {
		for _, step := range []struct{ key, order, label string }{
			{"n", "abc", "name ↑"}, {"n", "cba", "name ↓"},
			{"s", "cba", "largest"}, {"s", "abc", "smallest"},
			{"t", "cba", "newest"}, {"t", "abc", "oldest"},
		} {
			a.keys(step.key)
			if got := names(); got != step.order {
				t.Errorf("%s: %s: order = %s, want %s", pane, step.label, got, step.order)
			}
			a.keys("?")
			if v := a.View(); !strings.Contains(v, "("+step.label+")") {
				t.Errorf("%s: help does not say %q", pane, step.label)
			}
			a.keys("esc")
		}
		a.keys("l")
	}
}

// Moving past the window scrolls it, in both panes.
func TestCursorScrolls(t *testing.T) {
	a := browser(t)
	a.send(tea.WindowSizeMsg{Width: 100, Height: 1}) // the minimum: three rows
	for _, n := range []string{"d", "e"} {
		a.entries = append(a.entries, sshx.Entry{Name: n, Path: "/r/" + n})
		writeFile(t, filepath.Join(a.startDir, n))
	}
	down, up := strings.Split("jjjjj", ""), strings.Split("kkkkk", "")
	a.keys(down...)
	if a.brCursor != 4 || a.brOffset != 2 {
		t.Errorf("down: cursor %d, offset %d", a.brCursor, a.brOffset)
	}
	a.keys(up...)
	if a.brCursor != 0 || a.brOffset != 0 {
		t.Errorf("up: cursor %d, offset %d", a.brCursor, a.brOffset)
	}
	a.keys("l")
	a.keys(down...)
	if a.localCursor != 4 || a.localOffset != 2 {
		t.Errorf("local down: cursor %d, offset %d", a.localCursor, a.localOffset)
	}
	a.keys(up...)
	if a.localCursor != 0 || a.localOffset != 0 {
		t.Errorf("local up: cursor %d, offset %d", a.localCursor, a.localOffset)
	}
	a.keys("esc")
	if !a.localActive || a.focus != focusLocal || a.confirmDisconnect {
		t.Error("esc with nothing to clear should leave the local pane alone")
	}
}

// A listing refreshed while files disappear keeps the cursor on a file, and an
// unreadable directory says so.
func TestLocalDirShrinks(t *testing.T) {
	a := browser(t)
	a.keys("l", "a", "down", "down")
	for _, n := range []string{"a", "b"} {
		if err := os.Remove(filepath.Join(a.startDir, n)); err != nil {
			t.Fatal(err)
		}
	}
	a.reloadLocal()
	if e, ok := a.currentLocal(); !ok || e.name != "c" {
		t.Errorf("cursor on %+v, %v", e, ok)
	}
	if len(a.localSelected) != 1 {
		t.Errorf("deleted files are still checked: %v", a.localSelected)
	}
	if err := os.RemoveAll(a.startDir); err != nil {
		t.Fatal(err)
	}
	a.reloadLocal()
	if v := a.View(); a.localCursor != 0 || !strings.Contains(v, "error: ") {
		t.Errorf("cursor %d:\n%s", a.localCursor, v)
	}
}

func TestLocalPathSize(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"))
	writeFile(t, filepath.Join(dir, "sub/b"))
	if n := localPathSize(t.Context(), dir); n != 8 {
		t.Errorf("size = %d, want 8", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n := localPathSize(ctx, dir); n != 0 {
		t.Errorf("size = %d after cancelling, want 0", n)
	}
}

// → checks a file, as x does; without a connection nothing can be uploaded.
// → only opens directories, backspace does nothing, and uploading needs a
// connection.
func TestRightAndEnterOnFiles(t *testing.T) {
	a := browser(t)
	cwd := a.cwd
	a.keys("right")
	a.send(tea.KeyMsg{Type: tea.KeyBackspace})
	a.keys("l", "right")
	a.send(tea.KeyMsg{Type: tea.KeyBackspace})
	if len(a.selected)+len(a.localSelected) != 0 {
		t.Errorf("→ selected a file: remote %v, local %v", a.selected, a.localSelected)
	}
	if a.cwd != cwd || a.localCwd != a.startDir {
		t.Errorf("backspace moved to %q, %q", a.cwd, a.localCwd)
	}
	a.keys("enter")
	if a.destActive {
		t.Error("upload offered without a connection")
	}
	writeFile(t, filepath.Join(a.startDir, "d"))
	a.keys("r")
	if len(a.localEntries) != 4 {
		t.Errorf("r listed %d files, want 4", len(a.localEntries))
	}
}

func TestEnterWithNothingListed(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	a := newApp(t, m)
	if a.keys("enter"); a.destActive {
		t.Error("there is nothing to download")
	}
}

// Text fields get the messages that are not keys, such as the cursor's blink.
func TestFieldsGetOtherMessages(t *testing.T) {
	a := browser(t)
	blink := func(what string) {
		t.Helper()
		a.send(cursor.BlinkMsg{})
		if !strings.Contains(a.View(), what) {
			t.Errorf("%q is not on screen", what)
		}
	}
	a.keys("/", "b")
	blink("/b")
	a.keys("esc", "enter")
	blink("Download 1 item")
	a.keys("esc", "l", "/", "c")
	blink("/c")
	a.keys("esc", "esc")
	a.send(cursor.BlinkMsg{}) // no field open: ignored
}

func TestTransferPanelKeys(t *testing.T) {
	m := testModel()
	m.transfers = []*xfer{{id: 0, label: "x", done: true}, {id: 1, label: "y", done: true}}
	a := newApp(t, m)
	a.keys("tab", "down", "j", "j")
	if a.xferCursor != 1 {
		t.Errorf("cursor = %d, want 1", a.xferCursor)
	}
	a.keys("up", "k")
	if a.xferCursor != 0 {
		t.Errorf("cursor = %d, want 0", a.xferCursor)
	}
	a.keys("esc")
	if a.focus != focusFiles {
		t.Error("esc should leave the panel")
	}
	a.keys("tab", "x")
	if len(a.transfers) != 0 || a.focus != focusFiles {
		t.Error("x should clear finished transfers and leave the empty panel")
	}
}

// With compare on, files in both panes are dimmed as well as moved down.
func TestCompareDimsCommon(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	a := browser(t)
	a.keys("l", "~")
	v := a.View()
	for _, want := range []string{mutedStyle.Render("b"), mutedStyle.Render(fmt.Sprintf("%8s", "20B"))} {
		if !strings.Contains(v, want) {
			t.Errorf("%q is not dimmed", want)
		}
	}
}

// More files than fit must not push the popover off a short screen.
func TestPopoverTallerThanWindow(t *testing.T) {
	a := browser(t)
	a.send(tea.WindowSizeMsg{Width: 60, Height: 10})
	for i := range 30 {
		p := fmt.Sprintf("/r/file%d", i)
		a.entries = append(a.entries, sshx.Entry{Name: filepath.Base(p), Path: p})
	}
	a.keys("a", "enter")
	if got := strings.Count(a.View(), "\n") + 1; got > 10 {
		t.Errorf("view is %d lines, window is 10", got)
	}
}

// A box edge in the middle of a wide character keeps the columns lined up.
func TestOverlaySplitsWideCharacter(t *testing.T) {
	got := ansi.Strip(overlayLine("日本語日本語", "##", 3, 2))
	if want := "日 ## 日本語"; got != want {
		t.Errorf("overlayLine = %q, want %q", got, want)
	}
}

func TestDoneStatsUnderASecond(t *testing.T) {
	now := time.Now()
	x := &xfer{bytes: 2048, startedAt: now, finishedAt: now.Add(500 * time.Millisecond)}
	if got := x.doneStats(); !strings.Contains(got, "2.0K in <1s • 4.0K/s avg") {
		t.Errorf("doneStats = %q", got)
	}
}

func TestMustColorsRejectsTypos(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("want a panic")
		}
	}()
	mustColors("#12345z")
}

// Cancelled rows disappear by themselves.
func TestCancelledRowIsDropped(t *testing.T) {
	old := cancelledLinger
	cancelledLinger = time.Millisecond
	t.Cleanup(func() { cancelledLinger = old })
	if msg := dropXferCmd(7)(); msg != (dropXferMsg{7}) {
		t.Errorf("got %v", msg)
	}
}

type stuckLister struct{ listing chan struct{} }

func (s stuckLister) Filelist(*sftp.Request) (sftp.ListerAt, error) {
	close(s.listing)
	select {} // never answers
}

// esc also works once logged in, while the first listing is awaited.
func TestCancelStuckListing(t *testing.T) {
	a, _, _ := serverApp(t, "true")
	stuck := stuckLister{make(chan struct{})}
	srv := sshtest.StartServing(t, func(ch ssh.Channel) {
		h := sftp.InMemHandler()
		h.FileList = stuck
		_ = sftp.NewRequestServer(ch, h).Serve()
	})
	fmt.Sscan(srv.Port, &a.cfg.Bookmarks[0].Port)
	b := a.cfg.Bookmarks[0]
	done := make(chan tea.Msg)
	cmd := a.connect(b, "", "connecting")
	go func() { done <- cmd() }()
	<-stuck.listing
	a.keys("esc")
	select {
	case msg := <-done:
		if _, ok := msg.(errMsg); !ok {
			t.Errorf("got %T, want an error", msg)
		}
	case <-time.After(5 * time.Second):
		t.Error("still connecting after esc")
	}
}
