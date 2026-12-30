package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unicode/utf8"
)

// Whatever parses must survive a save and reload unchanged.
func FuzzLoadConfig(f *testing.F) {
	f.Add([]byte(""))
	f.Add([]byte("[rsync]\nbinary = \"\"\nflags = []\nextra_args = [\"--exclude\", \"a b\"]\n"))
	f.Add([]byte("[[bookmarks]]\nname = \"n\\u0000\"\nhost = \"h\"\nport = 2222\n[[bookmarks]]\nssh_alias = \"box\"\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		a, err := Load(p)
		if err != nil {
			return
		}
		if err := a.Save(); err != nil {
			t.Fatalf("save: %v", err)
		}
		b, err := Load(p)
		if err != nil {
			t.Fatalf("reload: %v", err)
		}
		if len(a.Rsync.ExtraArgs) == 0 && len(b.Rsync.ExtraArgs) == 0 {
			a.Rsync.ExtraArgs, b.Rsync.ExtraArgs = nil, nil
		}
		if len(a.Bookmarks) == 0 && len(b.Bookmarks) == 0 {
			a.Bookmarks, b.Bookmarks = nil, nil
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("round trip changed config:\n%+v\n%+v", a, b)
		}
	})
}

// Unix file names are arbitrary bytes, so journaled paths must round-trip
// even when they are not valid UTF-8.
func FuzzPendingTransfersRoundTrip(f *testing.F) {
	f.Add("/data/plain", "/dst", "/dst/plain")
	f.Add("/data/caf\xe9.txt", "/dst", "/dst/caf\xe9.txt")
	f.Add("/data/<&>\u2028\x00", "/d\xff", "")
	f.Fuzz(func(t *testing.T, src, dest, remove string) {
		in := []PendingTransfer{{ID: "k", Sources: []string{src, "/ok"}, Dest: dest,
			CleanupRemove: []string{remove}, CleanupGlobs: []string{remove + ".??????"}}}
		p := filepath.Join(t.TempDir(), "transfers.json")
		if err := SavePendingTransfers(p, in); err != nil {
			t.Fatal(err)
		}
		out, err := LoadPendingTransfers(p)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Fatalf("round trip (valid utf8 %v):\n in %#v\nout %#v", utf8.ValidString(src), in, out)
		}
	})
}

func FuzzLoadPendingTransfers(f *testing.F) {
	f.Add([]byte(`null`))
	f.Add([]byte(`[{"id":"a","sources":["/x"],"dest":"/d","pid":-1}]`))
	f.Add([]byte(`[null,{"sources":null}]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := filepath.Join(t.TempDir(), "transfers.json")
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		ts, err := LoadPendingTransfers(p)
		if err != nil {
			return
		}
		if err := SavePendingTransfers(p, ts); err != nil {
			t.Fatalf("save: %v", err)
		}
	})
}
