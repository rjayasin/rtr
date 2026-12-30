package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
)

// Files checked in the local pane, across directories, are all uploaded.
func TestSelectSeveralToUpload(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"a", "b", "sub/c"} {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := testModel()
	m.screen = screenBrowser
	m.session = &sshx.Session{}
	m.startDir = root
	m = m.toggleLocal()
	m.localSort = sortNameAsc
	m.resortLocal()

	m = press(m, "x") // a
	if v := m.View(); !strings.Contains(v, "[x] a") || !strings.Contains(v, "1 selected to upload") {
		t.Errorf("checkbox or count missing:\n%s", v)
	}
	m.enterLocalDir(filepath.Join(root, "sub"))
	m = press(m, "x") // c
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = next.(model)
	want := []string{filepath.Join(root, "sub/c"), filepath.Join(root, "a")}
	if !m.destActive || !m.destUpload || !slices.Equal(m.pendingSources, want) {
		t.Errorf("pending = %q, want %q", m.pendingSources, want)
	}
	m = press(m, "esc")
	if m = press(m, "esc"); len(m.localSelected) != 0 || !m.localActive {
		t.Error("esc should clear the selection and leave the pane open")
	}
}

// A symlink to a folder opens like one; a broken link is still listed.
func TestLocalSymlinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, dst := range map[string]string{"link": "real", "broken": "gone"} {
		if err := os.Symlink(dst, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := readLocalDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.name] = e.isDir
	}
	if len(got) != 3 || !got["link"] || !got["real"] || got["broken"] {
		t.Errorf("isDir by name = %v", got)
	}
}

func TestFormRejectsBadPort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for port, ok := range map[string]bool{"22x": false, "0": false, "70000": false, "2222": true, "": true} {
		m := testModel()
		m.screen = screenForm
		m.form = newForm(config.Bookmark{Host: "h"}, -1)
		m.form.inputs[3].SetValue(port)
		next, _ := m.saveForm()
		if got := next.(model); (got.err == nil) != ok || (got.screen == screenBookmarks) != ok {
			t.Errorf("port %q: err = %v, screen = %v", port, got.err, got.screen)
		}
	}
}

func TestDeleteBookmarkAsksFirst(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := testModel()
	if err := m.cfg.Save(); err != nil {
		t.Fatal(err)
	}
	m = press(m, "d")
	if !strings.Contains(m.View(), "Delete nas?") {
		t.Fatalf("no prompt:\n%s", m.View())
	}
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter}) // default is No
	if m = next.(model); len(m.cfg.Bookmarks) != 2 {
		t.Fatal("enter on the default deleted the bookmark")
	}
	m = press(press(m, "d"), "y")
	if len(m.cfg.Bookmarks) != 1 || m.cfg.Bookmarks[0].Name != "box" || m.err != nil {
		t.Errorf("bookmarks = %v, err = %v", m.cfg.Bookmarks, m.err)
	}
}

// A failed transfer shows rsync's reason, not its closing summary, and r runs it
// again.
func TestFailureReasonAndRetry(t *testing.T) {
	for want, lines := range map[string][]string{
		`link_stat "/x" failed: No such file or directory (2)`: {
			`rsync: [sender] link_stat "/x" failed: No such file or directory (2)`,
			`rsync: [sender] link_stat "/y" failed: No such file or directory (2)`,
			"rsync error: some files/attrs were not transferred (see previous errors) (code 23) at main.c(1865) [Receiver=3.2.8]",
			"rsync: [Receiver] write error: Broken pipe (32)",
		},
		"me@h: Permission denied (publickey).": {
			"me@h: Permission denied (publickey).",
			"rsync: connection unexpectedly closed (0 bytes received so far) [Receiver]",
			"rsync error: unexplained error (code 255) at io.c(231) [Receiver=3.2.8]",
		},
	} {
		m := testModel()
		m.transfers = []*xfer{{id: 1, label: "x", dest: t.TempDir()}}
		var next tea.Model = m
		for _, l := range lines {
			next, _ = next.Update(evMsg{id: 1, ev: transfer.Event{Line: l}})
		}
		next, _ = next.Update(evMsg{id: 1, ev: transfer.Event{Done: true, Err: errors.New("exit status 23")}})
		m = next.(model)
		m.focus = focusTransfers
		if v := m.View(); !strings.Contains(v, want) || !strings.Contains(v, "r retry") {
			t.Errorf("want %q in:\n%s", want, v)
		}
		next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
		if x := next.(model).transfers[0]; cmd == nil || x.done || x.err != nil || x.problem != "" {
			t.Errorf("retry left %+v", x)
		}
	}
}

// The spinner ticks only while something is loading, so an idle screen is not
// redrawn.
func TestSpinnerStopsWhenIdle(t *testing.T) {
	m := testModel()
	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter}) // starts connecting
	if m = next.(model); !m.spinning {
		t.Fatal("the spinner should run while connecting")
	}
	m = press(m, "esc")
	next, cmd := m.Update(m.spinner.Tick())
	if m = next.(model); m.spinning || cmd != nil {
		t.Error("the spinner should stop once nothing is loading")
	}
}

// Closing the popover ends the size calculation.
func TestMeasuringStops(t *testing.T) {
	m := testModel()
	stopped := false
	cmd := m.measure([]string{"/big"}, func(ctx context.Context, _ string) int64 {
		stopped = ctx.Err() != nil
		return 0
	})
	m.destActive = true
	m.screen = screenBrowser
	m = press(m, "esc")
	cmd()
	if !stopped || m.sizeLoading {
		t.Errorf("walk cancelled = %v, loading = %v", stopped, m.sizeLoading)
	}
}
