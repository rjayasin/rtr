package ui

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
)

// A transfer cancelled while its rsync is still being spawned has no process
// to kill yet; the process must be stopped when it does appear.
func TestCancelBeforeStartedKillsProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { _ = cmd.Process.Kill() }()

	m := testModel()
	m.screen = screenBrowser
	m.focus = focusTransfers
	m.transfers = []*xfer{{id: 0, label: "f"}}
	m = press(m, "c")

	ch := make(chan transfer.Event)
	close(ch)
	m.Update(startedMsg{id: 0, handle: &transfer.Handle{PID: cmd.Process.Pid, Events: ch}})

	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Errorf("process ended with %v, want SIGTERM", err)
	}
}

// Clearing the panel right after a cancel must not drop the row before its
// process exits, or the partial files are never cleaned up.
func TestClearKeepsCancelledUntilExit(t *testing.T) {
	m := testModel()
	m.transfers = []*xfer{{id: 0, cancelled: true}, {id: 1, cancelled: true, done: true}}
	m.clearFinished()
	if len(m.transfers) != 1 || m.transfers[0].id != 0 {
		t.Errorf("transfers = %+v, want only id 0", m.transfers)
	}
}

// Replies from a connection that has since been closed must not replace the
// current one's listing or show an error.
func TestStaleSessionRepliesIgnored(t *testing.T) {
	m := testModel()
	old := &sshx.Session{Bookmark: config.Bookmark{Name: "old"}}
	m.session = &sshx.Session{Bookmark: config.Bookmark{Name: "new"}}
	m.screen = screenBrowser
	m.cwd = "/new"

	next, _ := m.Update(listedMsg{session: old, dir: "/old"})
	next, _ = next.Update(errMsg{err: errors.New("closed"), session: old})
	if got := next.(model); got.cwd != "/new" || got.err != nil {
		t.Errorf("cwd = %q, err = %v; want /new and no error", got.cwd, got.err)
	}
}

// Entries checked in one directory stay checked (and counted) after moving to
// another, so a download from there must include them.
func TestSelectionSpansDirectories(t *testing.T) {
	m := testModel()
	m.cwd = "/a"
	m.entries = []sshx.Entry{{Name: "x", Path: "/a/x"}, {Name: "gone", Path: "/a/gone"}}
	m.selected = map[string]bool{"/a/x": true, "/a/gone": true}

	// A refresh shows "gone" was deleted: it is unchecked.
	next, _ := m.Update(listedMsg{dir: "/a", entries: []sshx.Entry{{Name: "x", Path: "/a/x"}}})
	next, _ = next.Update(listedMsg{dir: "/b", entries: []sshx.Entry{{Name: "y", Path: "/b/y"}}})
	if got := next.(model).selectionOrCurrent(); len(got) != 1 || got[0] != "/a/x" {
		t.Errorf("sources = %q, want [/a/x]", got)
	}
}

// A finished upload re-lists the current directory in the background. That must
// not close the search field, or the next letters typed act as shortcuts.
func TestRefreshKeepsSearchAndCursor(t *testing.T) {
	list := func(names ...string) (es []sshx.Entry) {
		for _, n := range names {
			es = append(es, sshx.Entry{Name: n, Path: "/a/" + n})
		}
		return es
	}
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/a"
	m.sortMode = sortNameAsc
	m.entries = list("m1", "m2", "other")

	m = press(press(m, "/"), "m")
	next, _ := m.Update(listedMsg{dir: "/a", refresh: true, entries: list("m0", "m1", "m2", "other")})
	m = press(next.(model), "2")
	if !m.searchActive || m.searchInput.Value() != "m2" {
		t.Fatalf("search active = %v, query = %q; want the field still open with m2", m.searchActive, m.searchInput.Value())
	}

	m = press(m, "esc")
	m.brCursor = 2 // m2
	next, _ = m.Update(listedMsg{dir: "/a", refresh: true, entries: list("m1", "m2")})
	m = next.(model)
	if e, _ := m.current(); e.Name != "m2" {
		t.Errorf("cursor on %q, want m2", e.Name)
	}

	// The user has moved on: a late refresh must not pull them back.
	m.cwd = "/b"
	next, _ = m.Update(listedMsg{dir: "/a", refresh: true, entries: list("m1")})
	if got := next.(model).cwd; got != "/b" {
		t.Errorf("cwd = %q, want /b", got)
	}
}

// Only the latest directory asked for may open, however slowly earlier ones
// reply.
func TestLateListingIgnored(t *testing.T) {
	m := testModel()
	m.cwd = "/a"
	m.navigate("/a/slow")
	first := m.navID
	m.navigate("/a/b")
	next, _ := m.Update(listedMsg{nav: m.navID, dir: "/a/b"})
	next, _ = next.Update(listedMsg{nav: first, dir: "/a/slow"})
	next, _ = next.Update(errMsg{nav: first, err: errors.New("late")})
	if got := next.(model); got.cwd != "/a/b" || got.err != nil {
		t.Errorf("cwd = %q, err = %v; want /a/b and no error", got.cwd, got.err)
	}
}

// esc abandons a connection attempt; its outcome, if it still arrives, must not
// open the browser or show an error.
func TestCancelConnecting(t *testing.T) {
	m := testModel()
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	if cmd == nil || !m.connecting {
		t.Fatal("enter should start connecting")
	}
	id := m.connID
	m = press(m, "esc")
	next, _ = m.Update(connectedMsg{conn: id, dir: "/"})
	next, _ = next.Update(errMsg{conn: id, err: errors.New("context canceled")})
	if m = next.(model); m.connecting || m.screen != screenBookmarks || m.err != nil {
		t.Errorf("connecting = %v, screen = %v, err = %v after cancel", m.connecting, m.screen, m.err)
	}
}

// When the connection drops, r reconnects and stays in the same directory.
func TestReconnect(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.session = &sshx.Session{Bookmark: config.Bookmark{Name: "nas"}}
	m.cwd = "/a"
	m.entries = []sshx.Entry{{Name: "x", Path: "/a/x"}, {Name: "y", Path: "/a/y"}}
	m.sortMode, m.brCursor = sortNameAsc, 1

	next, _ := m.Update(lostMsg{m.session})
	m = next.(model)
	if !strings.Contains(m.View(), "press r to reconnect") {
		t.Fatalf("no reconnect hint:\n%s", m.View())
	}
	m = press(m, "r")
	if !m.connecting {
		t.Fatal("r should reconnect")
	}
	fresh := &sshx.Session{Bookmark: m.session.Bookmark}
	next, _ = m.Update(connectedMsg{conn: m.connID, again: true, session: fresh, dir: "/a", entries: m.entries})
	m = next.(model)
	if e, _ := m.current(); m.lost || m.session != fresh || m.cwd != "/a" || e.Name != "y" {
		t.Errorf("lost = %v, cwd = %q, cursor on %q after reconnecting", m.lost, m.cwd, e.Name)
	}
}
