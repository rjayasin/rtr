package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestDefaultPath(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if p, err := DefaultPath(); err != nil || p != "/xdg/rtr/config.toml" {
		t.Errorf("DefaultPath() = %q, %v", p, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	if p, err := DefaultPath(); err != nil || p != "/home/me/.config/rtr/config.toml" {
		t.Errorf("DefaultPath() = %q, %v", p, err)
	}
	t.Setenv("HOME", "")
	if _, err := DefaultPath(); err == nil {
		t.Error("want an error without a home directory")
	}
	if _, err := Load(""); err == nil {
		t.Error("Load: want an error without a home directory")
	}
}

func TestLoadDefaultPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "rtr/config.toml"); cfg.Path() != want {
		t.Errorf("Path() = %q, want %q", cfg.Path(), want)
	}
}

func TestSSHArgs(t *testing.T) {
	t.Setenv("HOME", "/home/me")
	b := Bookmark{Host: "10.0.0.1", SSHAlias: "box", Port: 2222, Identity: "~/key", JumpHost: "gate"}
	want := []string{"-o", "HostName=10.0.0.1", "-p", "2222", "-i", "/home/me/key", "-J", "gate"}
	if got := b.SSHArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("SSHArgs() = %q, want %q", got, want)
	}
	if got := b.SSHHost(); got != "box" {
		t.Errorf("SSHHost() = %q, want the alias", got)
	}
}

// A config that came from no file is edited in memory only.
func TestInMemoryConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := Default()
	b := Bookmark{Host: "h"}
	if err := c.SetBookmark(Bookmark{}, b); err != nil || len(c.Bookmarks) != 1 {
		t.Errorf("SetBookmark: %v, %v", c.Bookmarks, err)
	}
	if p, _ := DefaultPath(); exists(p) {
		t.Error("the user's config was written")
	}
	if p := TransfersPath(c.Path()); p != "" {
		t.Errorf("TransfersPath = %q", p)
	}
	if err := SavePendingTransfers("", []PendingTransfer{{ID: "a"}}); err != nil {
		t.Error(err)
	}
	if ts, err := LoadPendingTransfers(""); ts != nil || err != nil {
		t.Errorf("LoadPendingTransfers = %v, %v", ts, err)
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// A config the user broke by hand is reported and left as it is.
func TestBrokenConfigNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.SetBookmark(Bookmark{}, Bookmark{Host: "h"}); err == nil {
		t.Error("SetBookmark: want an error")
	}
	if err := c.RemoveBookmark(Bookmark{}); err == nil {
		t.Error("RemoveBookmark: want an error")
	}
	if data, _ := os.ReadFile(path); string(data) != "not toml [" {
		t.Errorf("config is now %q", data)
	}
}

func TestFileErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked+".tmp", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	ts := []PendingTransfer{{ID: "a"}}
	if _, err := Load(dir); err == nil {
		t.Error("Load of a directory: want an error")
	}
	if _, err := LoadPendingTransfers(dir); err == nil {
		t.Error("LoadPendingTransfers of a directory: want an error")
	}
	if err := SavePendingTransfers(dir, nil); err == nil {
		t.Error("removing a directory with files in it: want an error")
	}
	if err := SavePendingTransfers(filepath.Join(file, "sub/x"), ts); err == nil {
		t.Error("parent is a file: want an error")
	}
	if err := SavePendingTransfers(blocked, ts); err == nil {
		t.Error("temporary file cannot be made: want an error")
	}

	// A failed write leaves the previous file alone.
	path := filepath.Join(dir, "transfers.json")
	if err := SavePendingTransfers(path, ts); err != nil {
		t.Fatal(err)
	}
	far := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) // JSON has no such year
	if err := SavePendingTransfers(path, []PendingTransfer{{ID: "b", StartedAt: far}}); err == nil {
		t.Error("want an encoding error")
	}
	if got, err := LoadPendingTransfers(path); err != nil || len(got) != 1 || got[0].ID != "a" {
		t.Errorf("after a failed write: %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPendingTransfers(path); err == nil {
		t.Error("broken JSON: want an error")
	}
}
