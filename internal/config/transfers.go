package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// PendingTransfer is an in-progress transfer persisted across runs. The rsync
// process is detached from rtr, so on the next launch rtr re-attaches to it if
// PID is still alive, or re-spawns it (resuming via --partial) if not. It is
// stored as transfers.json beside the config file. Dest is the local
// destination for a download, or the remote destination when Upload is set.
type PendingTransfer struct {
	ID        string    `json:"id,omitempty"` // stable across restarts; names the log file
	Bookmark  Bookmark  `json:"bookmark"`
	Sources   []string  `json:"sources"`
	Dest      string    `json:"dest"`
	Upload    bool      `json:"upload,omitempty"`
	PID       int       `json:"pid,omitempty"` // 0 = never spawned / unknown
	LogPath   string    `json:"log,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
	Window    string    `json:"window,omitempty"` // the rtr window showing it; see Window

	// Partial-file cleanup applied if the transfer is cancelled: destination
	// entries the job newly created. Computed when
	// the transfer was first queued (a partial already on disk at resume time
	// would otherwise look pre-existing) and carried across restarts so
	// cancelling a resumed transfer cleans up like cancelling a fresh one.
	CleanupRemove []string `json:"cleanup_remove,omitempty"`
}

// journalEntry is the on-disk form of a PendingTransfer. JSON strings cannot
// hold invalid UTF-8, but Unix file names can, so when any path needs it the
// exact bytes are stored alongside (base64-encoded by encoding/json).
type journalEntry struct {
	PendingTransfer
	Raw *rawPaths `json:"raw_paths,omitempty"`
}

type rawPaths struct {
	Sources       [][]byte `json:"sources,omitempty"`
	Dest          []byte   `json:"dest,omitempty"`
	CleanupRemove [][]byte `json:"cleanup_remove,omitempty"`
}

func toJournal(p PendingTransfer) journalEntry {
	e := journalEntry{PendingTransfer: p}
	valid := utf8.ValidString(p.Dest)
	for _, list := range [][]string{p.Sources, p.CleanupRemove} {
		for _, s := range list {
			valid = valid && utf8.ValidString(s)
		}
	}
	if !valid {
		e.Raw = &rawPaths{toBytes(p.Sources), []byte(p.Dest), toBytes(p.CleanupRemove)}
	}
	return e
}

func (e journalEntry) transfer() PendingTransfer {
	p := e.PendingTransfer
	if e.Raw != nil {
		p.Sources, p.Dest = toStrings(e.Raw.Sources), string(e.Raw.Dest)
		p.CleanupRemove = toStrings(e.Raw.CleanupRemove)
	}
	return p
}

func toBytes(ss []string) (out [][]byte) {
	for _, s := range ss {
		out = append(out, []byte(s))
	}
	return out
}

func toStrings(bs [][]byte) (out []string) {
	for _, b := range bs {
		out = append(out, string(b))
	}
	return out
}

// TransfersPath returns the resume file located beside the given config file.
// An empty configPath (e.g. an in-memory default config) yields "", which the
// load/save helpers treat as a no-op so tests never touch the filesystem.
func TransfersPath(configPath string) string {
	if configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), "transfers.json")
}

// TransferLogDir returns the directory holding per-transfer rsync log files,
// located beside the given config file. An empty configPath yields "",
// mirroring TransfersPath.
func TransferLogDir(configPath string) string {
	if configPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(configPath), "transfers")
}

// LoadPendingTransfers reads the resume file; a missing file is not an error.
func LoadPendingTransfers(path string) ([]PendingTransfer, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []journalEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	var ts []PendingTransfer
	for _, e := range entries {
		ts = append(ts, e.transfer())
	}
	return ts, nil
}

// SavePendingTransfers writes the resume file atomically, removing it when there
// is nothing left to resume.
func SavePendingTransfers(path string, ts []PendingTransfer) error {
	if path == "" {
		return nil
	}
	if len(ts) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	entries := make([]journalEntry, len(ts))
	for i, t := range ts {
		entries[i] = toJournal(t)
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ClaimPendingTransfers registers this window and hands it the transfers that no
// other open window is showing. Entries without an ID get one from newID. dir
// holds the transfer logs; sweep is called with every journaled transfer, other
// windows' included, while none of them can start another.
func ClaimPendingTransfers(path, dir string, newID func() string, sweep func([]PendingTransfer)) (*Window, []PendingTransfer) {
	if path == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil
	}
	defer lockDir(filepath.Dir(path))()

	stale, _ := filepath.Glob(windowPath(dir, "*"))
	for _, p := range stale {
		windowOpen(dir, strings.TrimSuffix(filepath.Base(p), ".window")) // removes it if closed
	}
	w, _ := openWindow(dir) // on error others may show these transfers too

	all, err := LoadPendingTransfers(path)
	if err != nil {
		return w, nil
	}
	var mine []PendingTransfer
	for i := range all {
		if windowOpen(dir, all[i].Window) {
			continue
		}
		if all[i].ID == "" {
			all[i].ID = newID() // from an older rtr
		}
		all[i].Window = w.id
		mine = append(mine, all[i])
	}
	if len(mine) > 0 {
		_ = SavePendingTransfers(path, all)
	}
	sweep(all)
	return w, mine
}

// Sync records mine as this window's running transfers, leaving those of other
// windows in place.
func (w *Window) Sync(path string, mine []PendingTransfer) error {
	if path == "" || w == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	defer lockDir(filepath.Dir(path))()

	all, _ := LoadPendingTransfers(path) // unreadable: nothing to keep
	all = slices.DeleteFunc(all, func(p PendingTransfer) bool { return p.Window == w.id })
	for _, p := range mine {
		p.Window = w.id
		all = append(all, p)
	}
	return SavePendingTransfers(path, all)
}
