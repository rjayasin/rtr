package config

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Bookmark edits from several windows, each holding its own copy of the config,
// must all survive, as must edits made to the file by hand.
func TestBookmarkEditsMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	open := func() *Config {
		c, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := open(), open()
	var wg sync.WaitGroup
	for host, c := range map[string]*Config{"a": a, "b": b} {
		wg.Go(func() {
			for i := range 20 {
				if err := c.AddBookmark(Bookmark{Host: host, Port: i + 1}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := len(open().Bookmarks); n != 40 {
		t.Fatalf("bookmarks = %d, want 40", n)
	}

	old := a.Bookmarks[0]
	if err := b.RemoveBookmark(old); err != nil {
		t.Fatal(err)
	}
	if err := a.ReplaceBookmark(old, Bookmark{Host: "edited"}); err != nil {
		t.Fatal(err)
	}
	if bs := open().Bookmarks; len(bs) != 40 || bs[39].Host != "edited" {
		t.Errorf("an edit of a bookmark deleted elsewhere was lost: %+v", bs[len(bs)-1])
	}

	if err := os.WriteFile(path, []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.AddBookmark(Bookmark{Host: "x"}); err == nil {
		t.Error("a config that does not parse must be reported, not overwritten")
	}
}

// Each window records only its own transfers, and a new window takes over just
// those whose window has closed.
func TestWindowsShareJournal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transfers.json")
	claim := func() (*Window, []PendingTransfer) {
		return ClaimPendingTransfers(path, filepath.Join(dir, "transfers"), func() string { return "new" }, func([]PendingTransfer) {})
	}
	a, _ := claim()
	b, _ := claim()
	if err := a.Sync(path, []PendingTransfer{{ID: "a"}}); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync(path, []PendingTransfer{{ID: "b"}}); err != nil {
		t.Fatal(err)
	}
	if all, _ := LoadPendingTransfers(path); len(all) != 2 {
		t.Fatalf("journal = %+v, want both windows' transfers", all)
	}
	if _, got := claim(); len(got) != 0 {
		t.Errorf("claimed %+v from open windows", got)
	}
	a.file.Close() // window a exits
	if _, got := claim(); len(got) != 1 || got[0].ID != "a" {
		t.Errorf("claimed %+v, want a", got)
	}
	if err := b.Sync(path, nil); err != nil {
		t.Fatal(err)
	}
	if all, _ := LoadPendingTransfers(path); len(all) != 1 || all[0].ID != "a" {
		t.Errorf("journal = %+v, want only a", all)
	}
}
