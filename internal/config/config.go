// Package config defines rtr's persisted configuration: bookmarked remote SSH
// locations and the rsync settings used to pull files from them. The file lives
// at $XDG_CONFIG_HOME/rtr/config.toml (falling back to ~/.config/rtr/config.toml)
// and is created with sensible defaults on first run.
package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/rjayasin/rtr/internal/util"
)

// Bookmark is a saved remote SSH location to browse and download from.
type Bookmark struct {
	Name       string `toml:"name"`
	Host       string `toml:"host"`
	User       string `toml:"user"`
	Port       int    `toml:"port"`
	RemotePath string `toml:"remote_path"` // starting directory when browsing
	Identity   string `toml:"identity"`    // private key path (optional; ~ expanded)
	JumpHost   string `toml:"jump_host"`   // optional ProxyJump, e.g. user@bastion:22
	SSHAlias   string `toml:"ssh_alias"`   // optional ~/.ssh/config Host to inherit from
}

// SSHHost is the name to hand to ssh, which looks it up in ~/.ssh/config: the
// alias when there is one, otherwise Host.
func (b Bookmark) SSHHost() string {
	if b.SSHAlias != "" {
		return b.SSHAlias
	}
	return b.Host
}

// SSHArgs are the ssh options carrying the bookmark's own settings, which
// override ~/.ssh/config. Browsing and rsync both use them, so both reach the
// same place. The user is separate because rsync passes it as user@host.
func (b Bookmark) SSHArgs() []string {
	var args []string
	if b.SSHAlias != "" && b.Host != "" {
		args = append(args, "-o", "HostName="+b.Host)
	}
	if b.Port != 0 {
		args = append(args, "-p", strconv.Itoa(b.Port))
	}
	if b.Identity != "" {
		args = append(args, "-i", util.ExpandHome(b.Identity))
	}
	if b.JumpHost != "" {
		args = append(args, "-J", b.JumpHost)
	}
	return args
}

// Target returns the user@host form of the bookmark.
func (b Bookmark) Target() string {
	if b.User == "" {
		return b.SSHHost()
	}
	return b.User + "@" + b.SSHHost()
}

// Label is the display name for a bookmark, falling back to its target.
func (b Bookmark) Label() string {
	if strings.TrimSpace(b.Name) != "" {
		return b.Name
	}
	return b.Target()
}

// RsyncConfig controls how the rsync command line is assembled. Sources and the
// SSH transport (-e ssh ...) are derived from the selected bookmark; these are
// the user-tunable pieces.
type RsyncConfig struct {
	Binary    string   `toml:"binary"`     // rsync executable (default "rsync")
	Flags     []string `toml:"flags"`      // base flags, e.g. -a -z --partial
	ExtraArgs []string `toml:"extra_args"` // appended verbatim before src/dst
}

// Config is the whole persisted file. The default download destination is the
// directory rtr was launched from, so it is not stored here.
type Config struct {
	Rsync     RsyncConfig `toml:"rsync"`
	Bookmarks []Bookmark  `toml:"bookmarks"`

	path string // where this was loaded from; not serialized
}

// Path returns the file this config was loaded from / will be saved to.
func (c *Config) Path() string { return c.path }

// DefaultPath resolves the standard config file location.
func DefaultPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "rtr", "config.toml"), nil
}

// Default returns a Config populated with first-run defaults.
func Default() *Config {
	return &Config{
		Rsync: RsyncConfig{
			Binary: "rsync",
			Flags:  []string{"-a", "-z", "--partial", "--human-readable"},
		},
	}
}

// Load reads the config at path (or DefaultPath if empty). A missing file is not
// an error: defaults are returned and written to disk so the user has something
// to edit.
func Load(path string) (*Config, error) {
	if path == "" {
		p, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		path = p
	}
	cfg := Default()
	cfg.path = path

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, cfg.Save()
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.applyDefaults()
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.Rsync.Binary == "" {
		c.Rsync.Binary = "rsync"
	}
	if len(c.Rsync.Flags) == 0 {
		c.Rsync.Flags = []string{"-a", "-z", "--partial", "--human-readable"}
	}
}

// Save writes the config back to its path, creating parent directories. A config
// that was not loaded from a file exists only in memory, and stays there.
func (c *Config) Save() error {
	if c.path == "" {
		return nil
	}
	return writeFile(c.path, func(w io.Writer) error { return toml.NewEncoder(w).Encode(c) })
}

// writeFile atomically replaces path with what encode writes, creating parent
// directories.
func writeFile(path string, encode func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(encode(f), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// SetBookmark replaces old with b, or adds b if old is not there, and saves.
func (c *Config) SetBookmark(old, b Bookmark) error {
	if err := c.reload(); err != nil {
		return err
	}
	if i := slices.Index(c.Bookmarks, old); i >= 0 {
		c.Bookmarks[i] = b
	} else {
		c.Bookmarks = append(c.Bookmarks, b)
	}
	return c.Save()
}

// RemoveBookmark deletes b and saves.
func (c *Config) RemoveBookmark(b Bookmark) error {
	if err := c.reload(); err != nil {
		return err
	}
	c.Bookmarks = slices.DeleteFunc(c.Bookmarks, func(x Bookmark) bool { return x == b })
	return c.Save()
}

// reload picks up changes made to the file since it was read, by another rtr
// window or a text editor, so that saving does not undo them.
func (c *Config) reload() error {
	if c.path == "" {
		return nil // in memory only
	}
	cur, err := Load(c.path)
	if err != nil {
		return err
	}
	*c = *cur
	return nil
}
