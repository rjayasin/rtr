package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	su "github.com/creativeprojects/go-selfupdate"
)

// fakeSource is a release source holding at most one release.
type fakeSource struct {
	version string // "" for none
	assets  map[string][]byte
	err     error
}

type fakeRelease struct{ s *fakeSource }

func (r fakeRelease) GetID() int64              { return 1 }
func (r fakeRelease) GetTagName() string        { return "v" + r.s.version }
func (r fakeRelease) GetDraft() bool            { return false }
func (r fakeRelease) GetPrerelease() bool       { return false }
func (r fakeRelease) GetPublishedAt() time.Time { return time.Time{} }
func (r fakeRelease) GetReleaseNotes() string   { return "" }
func (r fakeRelease) GetName() string           { return r.GetTagName() }
func (r fakeRelease) GetURL() string            { return "" }
func (r fakeRelease) GetAssets() []su.SourceAsset {
	return []su.SourceAsset{fakeAsset{r.s, 0}, fakeAsset{r.s, 1}}
}

type fakeAsset struct {
	s  *fakeSource
	id int64
}

func (a fakeAsset) GetID() int64 { return a.id }
func (a fakeAsset) GetName() string {
	if a.id == 1 {
		return "checksums.txt"
	}
	return fmt.Sprintf("rtr_%s_%s_%s.tar.gz", a.s.version, runtime.GOOS, runtime.GOARCH)
}
func (a fakeAsset) GetSize() int                  { return len(a.s.assets[a.GetName()]) }
func (a fakeAsset) GetBrowserDownloadURL() string { return "https://example.invalid/" + a.GetName() }

func (s *fakeSource) ListReleases(context.Context, su.Repository) ([]su.SourceRelease, error) {
	if s.version == "" {
		return nil, s.err
	}
	return []su.SourceRelease{fakeRelease{s}}, s.err
}

func (s *fakeSource) DownloadReleaseAsset(_ context.Context, _ *su.Release, id int64) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.assets[fakeAsset{s, id}.GetName()])), nil
}

// release returns a source publishing version, whose binary contains body.
func release(t *testing.T, version, body string) *fakeSource {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	name := "rtr"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	_, werr := io.WriteString(tw, body)
	if err := errors.Join(werr, tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	s := &fakeSource{version: version}
	archive := fakeAsset{s, 0}.GetName()
	s.assets = map[string][]byte{
		archive:         buf.Bytes(),
		"checksums.txt": fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(buf.Bytes()), archive),
	}
	return s
}

// use makes s the release source, and a file saying "old" the running binary.
func use(t *testing.T, s *fakeSource) (exe string) {
	t.Helper()
	exe = filepath.Join(t.TempDir(), "rtr")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExe := executable
	t.Cleanup(func() { source, executable = nil, oldExe })
	source = s
	executable = func() (string, error) { return exe, nil }
	return exe
}

func TestLatest(t *testing.T) {
	for _, tc := range []struct {
		published, current, want string
		newer                    bool
	}{
		{"1.2.3", "1.2.2", "1.2.3", true},
		{"1.2.3", "v1.2.3", "1.2.3", false},
		{"1.2.3", "dev", "1.2.3", false},
		{"", "1.2.3", "", false},
	} {
		use(t, release(t, tc.published, ""))
		got, newer, err := Latest(t.Context(), tc.current)
		if err != nil || got != tc.want || newer != tc.newer {
			t.Errorf("Latest(%q) with %q published = %q, %v, %v", tc.current, tc.published, got, newer, err)
		}
	}
	use(t, &fakeSource{err: errors.New("offline")})
	if _, _, err := Latest(t.Context(), "1.2.3"); err == nil {
		t.Error("want the source's error")
	}
}

func TestApply(t *testing.T) {
	ignore := func(string) {}
	for _, tc := range []struct {
		current, want string
		updated       bool
	}{
		{"1.2.2", "new", true},
		{"dev", "new", true},
		{"1.2.3", "old", false},
	} {
		exe := use(t, release(t, "1.2.3", "new"))
		steps := 0
		v, updated, err := Apply(t.Context(), tc.current, func(string) { steps++ })
		if err != nil || v != "1.2.3" || updated != tc.updated || steps == 0 {
			t.Errorf("Apply(%q) = %q, %v, %v after %d steps", tc.current, v, updated, err, steps)
		}
		if data, err := os.ReadFile(exe); err != nil || string(data) != tc.want {
			t.Errorf("Apply(%q) left %q, %v; want %q", tc.current, data, err, tc.want)
		}
	}

	// A download that does not match its checksum is not installed.
	s := release(t, "1.2.3", "new")
	s.assets["checksums.txt"] = release(t, "1.2.3", "other").assets["checksums.txt"]
	exe := use(t, s)
	if _, _, err := Apply(t.Context(), "1.2.2", ignore); err == nil {
		t.Error("want a checksum error")
	}
	if data, _ := os.ReadFile(exe); string(data) != "old" {
		t.Errorf("binary is %q after a failed update", data)
	}

	executable = func() (string, error) { return "", errors.New("unknown") }
	if _, _, err := Apply(t.Context(), "1.2.2", ignore); err == nil {
		t.Error("want the executable error")
	}
	use(t, &fakeSource{})
	if _, _, err := Apply(t.Context(), "1.2.2", ignore); err == nil {
		t.Error("want an error with nothing published")
	}
	use(t, &fakeSource{err: errors.New("offline")})
	if _, _, err := Apply(t.Context(), "1.2.2", ignore); err == nil {
		t.Error("want the source's error")
	}
}
