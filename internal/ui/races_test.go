package ui

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"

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
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Errorf("process ended with %v, want SIGKILL", err)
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
