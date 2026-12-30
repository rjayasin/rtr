package config

import (
	"os"
	"path/filepath"
	"testing"
)

// Bookmark edits from two windows, each holding its own copy of the config, must
// all survive, as must edits made to the file by hand.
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
	one, two, edited := Bookmark{Host: "one"}, Bookmark{Host: "two"}, Bookmark{Host: "edited"}
	for _, err := range []error{
		a.SetBookmark(Bookmark{}, one),
		b.SetBookmark(Bookmark{}, two),
		b.RemoveBookmark(one),
		a.SetBookmark(one, edited), // deleted elsewhere: the edit is not lost
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if bs := open().Bookmarks; len(bs) != 2 || bs[0] != two || bs[1] != edited {
		t.Errorf("bookmarks = %+v", bs)
	}

	if err := os.WriteFile(path, []byte("not toml ["), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.SetBookmark(Bookmark{}, one); err == nil {
		t.Error("a config that does not parse must be reported, not overwritten")
	}
}

// Each window records only its own transfers.
func TestWindowsShareJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transfers.json")
	for _, id := range []string{"a", "b"} {
		if err := UpdatePendingTransfers(path, []string{id}, []PendingTransfer{{ID: id}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := UpdatePendingTransfers(path, []string{"a"}, nil); err != nil {
		t.Fatal(err)
	}
	if all, err := LoadPendingTransfers(path); err != nil || len(all) != 1 || all[0].ID != "b" {
		t.Errorf("journal = %+v, %v; want only b", all, err)
	}
}
