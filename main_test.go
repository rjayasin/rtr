package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestEditorCommand(t *testing.T) {
	t.Run("default vi", func(t *testing.T) {
		t.Setenv("EDITOR", "")
		t.Setenv("VISUAL", "")
		if got := editorCommand(); !reflect.DeepEqual(got, []string{"vi"}) {
			t.Errorf("got %v, want [vi]", got)
		}
	})

	t.Run("EDITOR wins and splits", func(t *testing.T) {
		t.Setenv("EDITOR", "code -w")
		t.Setenv("VISUAL", "vim")
		if got := editorCommand(); !reflect.DeepEqual(got, []string{"code", "-w"}) {
			t.Errorf("got %v, want [code -w]", got)
		}
	})

	t.Run("VISUAL fallback when EDITOR blank", func(t *testing.T) {
		t.Setenv("EDITOR", "   ")
		t.Setenv("VISUAL", "emacs")
		if got := editorCommand(); !reflect.DeepEqual(got, []string{"emacs"}) {
			t.Errorf("got %v, want [emacs]", got)
		}
	})
}

// rtr runs the command line and returns its status and output.
func rtr(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut, tea.WithInput(strings.NewReader("q")), tea.WithOutput(io.Discard))
	return code, out.String(), errOut.String()
}

func TestRun(t *testing.T) {
	t.Setenv("RTR_NO_UPDATE_CHECK", "1")
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	path := filepath.Join(dir, "rtr/config.toml")
	t.Setenv("EDITOR", "true")
	for _, tc := range []struct {
		args        []string
		code        int
		out, errOut string // text each stream must contain
	}{
		{[]string{"version"}, 0, "rtr dev\n", ""},
		{[]string{"--version"}, 0, "rtr dev\n", ""},
		{[]string{"-v"}, 0, "rtr dev\n", ""},
		{[]string{"--config-path"}, 0, path + "\n", ""},
		{[]string{"--help"}, 0, "", "Usage:"},
		{[]string{"--nonsense"}, 2, "", "not defined"},
		{[]string{"config"}, 0, "", ""},
		{nil, 0, "", ""}, // the TUI, quit with q
	} {
		code, out, errOut := rtr(t, tc.args...)
		if code != tc.code || !strings.Contains(out, tc.out) || !strings.Contains(errOut, tc.errOut) {
			t.Errorf("rtr %q = %d, %q, %q", tc.args, code, out, errOut)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("rtr config did not create the file: %v", err)
	}

	if err := os.WriteFile(path, []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"config"}} {
		if code, _, errOut := rtr(t, args...); code != 1 || !strings.HasPrefix(errOut, "rtr: ") {
			t.Errorf("rtr %q with a broken config = %d, %q", args, code, errOut)
		}
	}
}

func TestRunUpdate(t *testing.T) {
	old := applyUpdate
	t.Cleanup(func() { applyUpdate = old })
	for _, tc := range []struct {
		updated     bool
		err         error
		code        int
		out, errOut string
	}{
		{true, nil, 0, "✓ Updated dev → 1.2.3", ""},
		{false, nil, 0, "Already up to date (1.2.3)", ""},
		{false, errors.New("offline"), 1, "", "rtr: offline"},
	} {
		applyUpdate = func(_ context.Context, _ string, status func(string)) (string, bool, error) {
			status("contacting")
			return "1.2.3", tc.updated, tc.err
		}
		code, out, errOut := rtr(t, "update")
		if code != tc.code || !strings.Contains(out, "• contacting") || !strings.Contains(out, tc.out) || !strings.Contains(errOut, tc.errOut) {
			t.Errorf("rtr update = %d, %q, %q; want %+v", code, out, errOut, tc)
		}
	}
}
