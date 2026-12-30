package transfer

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/rjayasin/rtr/internal/config"
)

func TestStartDetachedErrors(t *testing.T) {
	dir := t.TempDir()
	job := Job{Cfg: config.RsyncConfig{Binary: "/bin/sh"}}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(dir, "stuck.log")
	if err := os.MkdirAll(filepath.Join(ExitPath(stuck), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, logPath := range map[string]string{
		"log directory is a file":      filepath.Join(file, "sub/x.log"),
		"old status cannot be removed": stuck,
		"log is a directory":           dir,
	} {
		if _, err := StartDetached(job, logPath); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	t.Setenv("PATH", "")
	if _, err := StartDetached(job, filepath.Join(dir, "x.log")); err == nil {
		t.Error("no sh: want an error")
	}
	if _, err := StartDetached(Job{}, filepath.Join(dir, "x.log")); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("no rsync: err = %v", err)
	}
}

func TestAttachUnreadableLog(t *testing.T) {
	if _, err := Attach(0, t.TempDir()); err == nil {
		t.Error("want an error")
	}
}

func TestExitStatusMalformed(t *testing.T) {
	log := filepath.Join(t.TempDir(), "x.log")
	for _, s := range []string{"", "0", "zero\n"} { // empty and partly written files too
		if err := os.WriteFile(ExitPath(log), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := ExitStatus(log); ok {
			t.Errorf("ExitStatus accepted %q", s)
		}
	}
}

// Stopping a transfer that has ended does nothing, and one that ends when asked
// is not then killed.
func TestStopEnded(t *testing.T) {
	(&Handle{}).Stop()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &Handle{PID: cmd.Process.Pid}
	h.Stop()
	_ = cmd.Wait()
	time.Sleep(100 * time.Millisecond) // Stop checks again after 50ms
	h.Stop()
}

// A process group leader that is not rsync must not be taken for a transfer.
func TestAliveOtherProgram(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if Alive(cmd.Process.Pid, "") {
		t.Error("Alive() = true for sleep")
	}
	t.Setenv("PATH", "")
	if Alive(cmd.Process.Pid, "sleep") {
		t.Error("Alive() = true though ps could not tell")
	}
}

func TestTailReaderError(t *testing.T) {
	tr := &tailReader{r: iotest.ErrReader(io.ErrClosedPipe), done: func() bool { return false }}
	if _, err := tr.Read(make([]byte, 1)); err != io.ErrClosedPipe {
		t.Errorf("err = %v", err)
	}
}
