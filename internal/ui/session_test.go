package ui

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshtest"
	"github.com/rjayasin/rtr/internal/transfer"
)

// app runs a model's commands as Bubble Tea does, but one message at a time, so
// tests can drive the real thing: connections, listings and processes included.
type app struct {
	t *testing.T
	model
	msgs chan tea.Msg
}

func newApp(t *testing.T, m model) *app {
	return &app{t: t, model: m, msgs: make(chan tea.Msg, 100)}
}

// start runs cmd in the background, delivering what it returns to msgs.
func (a *app) start(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				a.start(c)
			}
			return
		}
		if msg != nil {
			a.msgs <- msg
		}
	}()
}

func (a *app) send(msg tea.Msg) {
	next, cmd := a.Update(msg)
	a.model = next.(model)
	a.start(cmd)
}

var keyTypes = map[string]tea.KeyType{
	"enter": tea.KeyEnter, "esc": tea.KeyEsc, "tab": tea.KeyTab, "shift+tab": tea.KeyShiftTab,
	"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight,
	"ctrl+u": tea.KeyCtrlU,
}

// keys presses each key in turn. Anything not in keyTypes is typed as text.
func (a *app) keys(keys ...string) {
	for _, k := range keys {
		if kt, ok := keyTypes[k]; ok {
			a.send(tea.KeyMsg{Type: kt})
		} else {
			a.send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
		}
	}
}

// until handles messages until ok.
func (a *app) until(what string, ok func() bool) {
	a.t.Helper()
	timeout := time.After(10 * time.Second)
	for !ok() {
		select {
		case msg := <-a.msgs:
			a.send(msg)
		case <-timeout:
			a.t.Fatalf("timed out waiting for: %s (err %v)\n%s", what, a.err, a.View())
		}
	}
}

// writeScript writes an executable shell script.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-rsync")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// serverApp is an app whose only bookmark is a server showing remote, launched
// from local, with rsync replaced by a script.
func serverApp(t *testing.T, rsync string) (a *app, remote, local string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("RTR_NO_UPDATE_CHECK", "1")
	key := filepath.Join(home, "key")
	sshtest.WriteKey(t, key)
	port, err := strconv.Atoi(sshtest.Start(t).Port)
	if err != nil {
		t.Fatal(err)
	}
	remote, local = t.TempDir(), t.TempDir()
	cfg, err := config.Load(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Rsync.Binary = rsync
	cfg.Bookmarks = []config.Bookmark{{Name: "srv", User: "me", Host: "127.0.0.1", Port: port, Identity: key, RemotePath: remote}}
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	t.Chdir(local)
	a = newApp(t, New(cfg, "1.0.0"))
	a.start(a.Init())
	a.send(tea.WindowSizeMsg{Width: 120, Height: 40})
	return a, remote, local
}

func (a *app) connectTo() {
	a.t.Helper()
	a.keys("enter")
	if !strings.Contains(a.View(), "connecting to srv") {
		a.t.Errorf("no progress shown:\n%s", a.View())
	}
	a.until("the browser", func() bool { return a.screen == screenBrowser })
	a.t.Cleanup(func() { a.closeSession() })
}

func TestBrowseAndReconnect(t *testing.T) {
	a, remote, _ := serverApp(t, "true")
	writeFile(t, filepath.Join(remote, "dir/inner.txt"))
	writeFile(t, filepath.Join(remote, "newer.txt")) // listed above dir
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(remote, "newer.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	a.connectTo()

	a.keys("down", "right")
	a.until("the subdirectory", func() bool { return a.cwd == filepath.Join(remote, "dir") })
	a.keys("left")
	a.until("the parent", func() bool { return a.cwd == remote })
	if e, _ := a.current(); e.Name != "dir" {
		t.Errorf("going up put the cursor on %q, want the directory left", e.Name)
	}
	a.keys("right")
	a.until("the subdirectory", func() bool { return a.cwd == filepath.Join(remote, "dir") })
	writeFile(t, filepath.Join(remote, "dir/new.txt"))
	a.keys("r")
	a.until("the new file", func() bool { return len(a.entries) == 2 })

	// A directory that is gone reports an error and stays put.
	if err := os.RemoveAll(filepath.Join(remote, "dir")); err != nil {
		t.Fatal(err)
	}
	a.keys("r")
	a.until("an error", func() bool { return a.err != nil })

	old := a.session
	old.Close()
	a.until("the loss to be noticed", func() bool { return a.lost })
	a.keys("left") // fails quietly: the connection is known to be lost
	a.cwd = remote
	a.keys("r", "r")
	if v := a.View(); !strings.Contains(v, "reconnecting to srv") {
		t.Errorf("no progress shown:\n%s", v)
	}
	a.until("a new connection", func() bool { return !a.lost })
	if a.session == old || a.cwd != remote {
		t.Errorf("reconnected to %q", a.cwd)
	}

	a.keys("esc", "y")
	if a.screen != screenBookmarks || a.session != nil {
		t.Error("esc, y should disconnect")
	}
}

func TestConnectFails(t *testing.T) {
	a, remote, _ := serverApp(t, "true")
	a.cfg.Bookmarks[0].RemotePath = filepath.Join(remote, "missing")
	a.keys("enter")
	a.until("an error", func() bool { return a.err != nil })
	if a.connecting || !strings.Contains(a.View(), "error:") {
		t.Errorf("the error is not shown:\n%s", a.View())
	}

	down := sshtest.Listen(t, func(c net.Conn) { c.Close() })
	_, port, _ := net.SplitHostPort(down)
	a.cfg.Bookmarks[0].Port, _ = strconv.Atoi(port)
	a.keys("enter")
	a.until("an error", func() bool { return a.err != nil })
}

// Cancelling as the connection succeeds closes the unwanted session.
func TestCancelledConnectionIsClosed(t *testing.T) {
	a, _, _ := serverApp(t, "true")
	a.keys("enter")
	var msg connectedMsg
	for msg.session == nil {
		msg, _ = (<-a.msgs).(connectedMsg)
	}
	a.keys("esc")
	a.send(msg)
	select {
	case <-msg.session.Lost():
	case <-time.After(5 * time.Second):
		t.Error("the session stayed open")
	}
	if a.screen != screenBookmarks {
		t.Error("the browser opened after esc")
	}
}

const fakeProgress = `echo "  512  50%  1.00MB/s  0:00:01"; echo "  1,024 100%  1.00MB/s  0:00:00"`

func TestUpload(t *testing.T) {
	a, remote, local := serverApp(t, writeScript(t, fakeProgress))
	writeFile(t, filepath.Join(local, "up.txt"))
	a.connectTo()
	a.keys("tab", "right") // check it, as in the remote pane
	if len(a.localSelected) != 1 {
		t.Fatalf("selected = %v", a.localSelected)
	}
	a.keys("enter")
	a.until("the size", func() bool { return !a.sizeLoading })
	if v := a.View(); !strings.Contains(v, "Upload 1 item") || !strings.Contains(v, "Upload to:") || !strings.Contains(v, "4B") {
		t.Errorf("popover:\n%s", v)
	}

	a.keys("ctrl+u", "enter")
	if a.err == nil {
		t.Error("an empty destination should be refused")
	}
	writeFile(t, filepath.Join(remote, "file"))
	a.keys(filepath.Join(remote, "file/sub"), "enter")
	if a.err == nil || !a.destActive {
		t.Error("a destination that cannot be created should be refused")
	}
	a.keys("ctrl+u", remote, "enter")
	if a.err != nil || len(a.transfers) != 1 {
		t.Fatalf("not started: %v", a.err)
	}
	x := a.transfers[0]
	if !x.upload || x.dest != remote || len(x.cleanupRemove) != 1 {
		t.Errorf("transfer = %+v", x)
	}
	if v := a.View(); !strings.Contains(v, "↑ ") {
		t.Errorf("no upload arrow:\n%s", v)
	}
	// Its arrival refreshes the remote pane.
	writeFile(t, filepath.Join(remote, "arrived"))
	a.until("the refreshed listing", func() bool { return x.done && len(a.entries) == 2 })
	if x.err != nil || x.bytes != 1024 {
		t.Errorf("err = %v, bytes = %d", x.err, x.bytes)
	}
}

// Cancelling an upload deletes what it left on the server, and only that.
func TestCancelUploadCleansServer(t *testing.T) {
	a, remote, local := serverApp(t, writeScript(t, "echo started; sleep 60"))
	for _, n := range []string{"new.txt", "old.txt"} {
		writeFile(t, filepath.Join(local, n))
	}
	old := filepath.Join(remote, "old.txt")
	writeFile(t, old)
	a.connectTo()
	a.keys("tab", "a", "enter", "enter")
	x := a.transfers[0]
	a.until("output", func() bool { return x.last == "started" })
	partial := filepath.Join(remote, transfer.PartialDir)
	writeFile(t, filepath.Join(remote, "new.txt"))
	writeFile(t, filepath.Join(partial, "old.txt"))

	a.keys("tab", "c")
	if v := a.View(); !strings.Contains(v, "cancelled") {
		t.Errorf("not shown as cancelled:\n%s", v)
	}
	a.until("the process to end", func() bool { return x.done })
	for deadline := time.Now().Add(10 * time.Second); exists(partial); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("partial files were not removed")
		}
	}
	if exists(filepath.Join(remote, "new.txt")) || !exists(old) {
		t.Error("only the new file should be removed")
	}

	// Without the same connection there is nothing it may safely delete.
	x.bookmark.Host = "elsewhere"
	if a.remoteCleanupCmd(x) != nil {
		t.Error("cleanup would run on another host")
	}
}

func TestDownloadPopoverErrors(t *testing.T) {
	a, remote, local := serverApp(t, writeScript(t, fakeProgress))
	writeFile(t, filepath.Join(remote, "f"))
	writeFile(t, filepath.Join(local, "file"))
	a.connectTo()
	a.keys("enter", "ctrl+u", "enter")
	if a.err == nil {
		t.Error("an empty destination should be refused")
	}
	a.keys(filepath.Join(local, "file/sub"), "enter")
	if a.err == nil || !a.destActive {
		t.Error("a destination that cannot be created should be refused")
	}

	// A relative destination needs the working directory.
	gone := t.TempDir()
	t.Chdir(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", "")
	a.keys("ctrl+u", "rel", "enter")
	if a.err == nil {
		t.Error("a relative destination without a working directory should be refused")
	}
	if m := New(config.Default(), "dev"); m.startDir != os.Getenv("HOME") {
		t.Errorf("startDir = %q, want home", m.startDir)
	}
}

// A transfer whose program cannot start fails, on a first run and on a relaunch.
func TestTransferCannotStart(t *testing.T) {
	job := transfer.Job{Cfg: config.RsyncConfig{Binary: "/nonexistent/rsync"}}
	log := filepath.Join(t.TempDir(), "x.log")
	for name, cmd := range map[string]tea.Cmd{"start": startCmd(1, job, log), "attach": attachCmd(1, job, 0, log)} {
		if ev, ok := cmd().(evMsg); !ok || !ev.ev.Done || ev.ev.Err == nil {
			t.Errorf("%s: %+v", name, ev)
		}
	}
	job.Cfg.Binary = "true"
	if msg, ok := attachCmd(1, job, 0, log)().(startedMsg); !ok {
		t.Errorf("without a log it should start afresh, got %T", msg)
	} else {
		for range msg.handle.Events { // until it ends
		}
	}
	ch := make(chan transfer.Event)
	close(ch)
	if ev := waitEvCmd(1, ch)().(evMsg); !ev.ev.Done {
		t.Error("a closed channel means the transfer is over")
	}
}

// On relaunch: a running transfer is picked up, a finished one shown as done, a
// dead one restarted, and logs nobody owns are deleted.
func TestRelaunch(t *testing.T) {
	t.Setenv("RTR_NO_UPDATE_CHECK", "1")
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Rsync.Binary = writeScript(t, `echo "  1,024  50%  1.00MB/s  0:00:01"; while [ ! -e "`+dir+`/go" ]; do sleep 0.05; done`)
	log := func(id string) string { return filepath.Join(dir, "transfers", id+".log") }
	h, err := transfer.StartDetached(transfer.Job{Cfg: cfg.Rsync}, log("running"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{log("done"), log("orphan")} {
		writeFile(t, f)
	}
	if err := os.WriteFile(transfer.ExitPath(log("done")), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pend := []config.PendingTransfer{
		{ID: "running", Sources: []string{"/a"}, Dest: dir, PID: h.PID},
		{ID: "done", Sources: []string{"/b"}, Dest: dir},
		{ID: "dead", Sources: []string{"/c"}, Dest: dir, Upload: true},
	}
	if err := config.SavePendingTransfers(config.TransfersPath(cfg.Path()), pend); err != nil {
		t.Fatal(err)
	}

	a := newApp(t, New(cfg, "dev"))
	a.start(a.Init())
	if exists(log("orphan")) {
		t.Error("the orphan log was kept")
	}
	running, done, dead := a.transfers[0], a.transfers[1], a.transfers[2]
	a.until("all to be picked up", func() bool { return running.pct == 50 && dead.pct == 50 && done.done })
	if running.pid != h.PID || dead.pid == h.PID {
		t.Errorf("pids: running %d, dead %d, original %d", running.pid, dead.pid, h.PID)
	}
	if v := a.View(); strings.Count(v, "↓ ") != 2 || strings.Count(v, "↑ ") != 1 {
		t.Errorf("before the window size is known:\n%s", v)
	}
	writeFile(t, filepath.Join(dir, "go"))
	a.until("all to finish", func() bool { return running.done && dead.done })
	for _, x := range a.transfers {
		if x.err != nil {
			t.Errorf("%s: %v", x.key, x.err)
		}
	}
}

// A transfer from an earlier run can be stopped before it has been picked up.
func TestStopByPID(t *testing.T) {
	h, err := transfer.StartDetached(transfer.Job{Cfg: config.RsyncConfig{Binary: writeScript(t, "sleep 60")}}, filepath.Join(t.TempDir(), "x.log"))
	if err != nil {
		t.Fatal(err)
	}
	(&xfer{pid: h.PID}).stop()
	for ev := range h.Events {
		if ev.Done && ev.Err == nil {
			t.Error("want an error from a stopped transfer")
		}
	}
}

func TestUpdateCheck(t *testing.T) {
	old := latestVersion
	t.Cleanup(func() { latestVersion = old })
	latest := func(newer bool, err error) {
		latestVersion = func(context.Context, string) (string, bool, error) { return "9.9.9", newer, err }
	}
	t.Setenv("RTR_NO_UPDATE_CHECK", "")
	latest(true, nil)
	if msg := checkUpdateCmd("1.0.0")(); msg != (updateAvailableMsg{"9.9.9"}) {
		t.Errorf("newer version: got %v", msg)
	}
	latest(false, nil)
	if msg := checkUpdateCmd("1.0.0")(); msg != nil {
		t.Errorf("same version: got %v", msg)
	}
	latest(true, errors.New("offline"))
	if msg := checkUpdateCmd("1.0.0")(); msg != nil {
		t.Errorf("offline: got %v", msg)
	}
	latest(true, nil)
	t.Setenv("RTR_NO_UPDATE_CHECK", "1")
	if msg := checkUpdateCmd("1.0.0")(); msg != nil {
		t.Errorf("switched off: got %v", msg)
	}
}
