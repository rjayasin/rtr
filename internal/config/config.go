// Package config defines rtr's persisted configuration: bookmarked remote SSH
// locations and the rsync settings used to pull files from them. The file lives
// at $XDG_CONFIG_HOME/rtr/config.toml (falling back to ~/.config/rtr/config.toml)
// and is created with sensible defaults on first run.
package config

import (
	"fmt"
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

// EffectivePort returns the SSH port, defaulting to 22.
func (b Bookmark) EffectivePort() int {
	if b.Port == 0 {
		return 22
	}
	return b.Port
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
	cfg, err := read(path)
	if os.IsNotExist(err) {
		cfg = Default()
		cfg.path = path
		return cfg, cfg.Save()
	}
	return cfg, err
}

// read parses the config at path. A missing file satisfies os.IsNotExist.
func read(path string) (*Config, error) {
	cfg := Default()
	cfg.path = path
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, err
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

// resolvePath fills in the default location for a config without one.
func (c *Config) resolvePath() error {
	if c.path != "" {
		return nil
	}
	p, err := DefaultPath()
	if err != nil {
		return err
	}
	c.path = p
	return nil
}

// Save writes the config back to its path, creating parent directories.
func (c *Config) Save() error {
	if err := c.resolvePath(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	enc := toml.NewEncoder(f)
	if err := enc.Encode(c); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, c.path) // atomic replace
}

// AddBookmark appends b and saves.
func (c *Config) AddBookmark(b Bookmark) error {
	return c.updateBookmarks(func(bs []Bookmark) []Bookmark { return append(bs, b) })
}

// ReplaceBookmark swaps old for b and saves. If another rtr window has since
// changed or deleted old, b is added instead, so the edit is not lost.
func (c *Config) ReplaceBookmark(old, b Bookmark) error {
	return c.updateBookmarks(func(bs []Bookmark) []Bookmark {
		if i := slices.Index(bs, old); i >= 0 {
			bs[i] = b
			return bs
		}
		return append(bs, b)
	})
}

// RemoveBookmark deletes b and saves.
func (c *Config) RemoveBookmark(b Bookmark) error {
	return c.updateBookmarks(func(bs []Bookmark) []Bookmark {
		if i := slices.Index(bs, b); i >= 0 {
			return slices.Delete(bs, i, i+1)
		}
		return bs
	})
}

// updateBookmarks applies change to the bookmarks as they are on disk now, not
// as they were at launch, so edits made meanwhile by another rtr window or a
// text editor are kept. c is left untouched on error.
func (c *Config) updateBookmarks(change func([]Bookmark) []Bookmark) error {
	if err := c.resolvePath(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	defer lockDir(filepath.Dir(c.path))()

	next, err := read(c.path)
	if os.IsNotExist(err) {
		next = &Config{Rsync: c.Rsync, Bookmarks: slices.Clone(c.Bookmarks), path: c.path}
	} else if err != nil {
		return err
	}
	next.Bookmarks = change(next.Bookmarks)
	if err := next.Save(); err != nil {
		return err
	}
	*c = *next
	return nil
}
