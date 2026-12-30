package ui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
)

// Cancelling a download removes the partial files it created, but never deletes
// a destination entry that already existed when the transfer started.
func TestCancelCleanup(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(existing, []byte("orig"), 0o644); err != nil {
		t.Fatal(err)
	}

	// At job start, new.bin does not exist yet; keep.txt does.
	remove := cleanupTargets(dir, []string{"/remote/new.bin", "/remote/keep.txt"})
	if len(remove) != 1 || remove[0] != filepath.Join(dir, "new.bin") {
		t.Fatalf("remove = %v, want [<dir>/new.bin]", remove)
	}

	// Simulate interrupted files kept in rsync's partial directory, then cleanup.
	partial := filepath.Join(dir, "new.bin")
	tmp := filepath.Join(dir, transfer.PartialDir, "keep.txt")
	if err := os.Mkdir(filepath.Dir(tmp), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{partial, tmp} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cleanupPartial(&xfer{dest: dir, sources: []string{"/remote/new.bin", "/remote/keep.txt"}, cleanupRemove: remove})

	if _, err := os.Stat(partial); !errors.Is(err, os.ErrNotExist) {
		t.Error("partial file should be removed")
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Error("rsync partial file should be removed")
	}
	if _, err := os.Stat(existing); err != nil {
		t.Error("pre-existing file must be preserved")
	}
}

// Cancelling a transfer into a directory that already existed clears the
// partial directories rsync made inside it and nothing else, including files
// that merely look like rsync's temp files.
func TestCancelCleanupInsideExistingDir(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "album", "sub", ".a.backup")
	partial := filepath.Join(dir, "album", "sub", transfer.PartialDir, "a")
	for _, p := range []string{keep, partial} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sources := []string{"/remote/album"}
	cleanupPartial(&xfer{dest: dir, sources: sources, cleanupRemove: cleanupTargets(dir, sources)})
	if _, err := os.Stat(filepath.Dir(partial)); !errors.Is(err, os.ErrNotExist) {
		t.Error("nested partial directory should be removed")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error("unrelated file must be preserved")
	}
}

// Pressing c on a highlighted running transfer cancels it and marks it cancelled.
// Routed through Update, since transfer-focus handling is global. A cancelled
// transfer whose process death is later observed (ErrExitUnknown from an
// attached process) must not be respawned.
func TestTransferFocusCancel(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.focus = focusTransfers
	m.transfers = []*xfer{{id: 0, label: "f"}}

	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	m = updated.(model)
	if !m.transfers[0].cancelled {
		t.Error("transfer should be marked cancelled")
	}
	if cmd == nil {
		t.Error("cancel should arm the linger timer to remove the row")
	}

	// The kill is observed as an exit with unknown status; because the transfer
	// is cancelled, it finishes instead of respawning.
	updated, cmd = m.handleEvent(0, transfer.Event{Done: true, Err: transfer.ErrExitUnknown})
	m = updated.(model)
	x := m.transfers[0]
	if !x.done || x.respawned {
		t.Errorf("cancelled transfer should finish, not respawn (done=%v respawned=%v)", x.done, x.respawned)
	}
	if cmd != nil {
		t.Error("no respawn command expected for a cancelled transfer")
	}
}

// After a transfer is cancelled, the linger timer (delivered as a dropXferMsg)
// removes that row from the panel, leaving other transfers untouched and
// returning focus to the file list when the panel empties.
func TestCancelledTransferDropped(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.focus = focusTransfers
	m.transfers = []*xfer{
		{id: 0, label: "a", cancelled: true},
		{id: 1, label: "b"},
	}

	// Dropping the cancelled transfer leaves the still-running one.
	updated, _ := m.Update(dropXferMsg{id: 0})
	m = updated.(model)
	if len(m.transfers) != 1 || m.transfers[0].id != 1 {
		t.Fatalf("transfers = %+v, want only id 1", m.transfers)
	}
	if m.focus != focusTransfers {
		t.Error("focus should stay on the panel while a transfer remains")
	}

	// Dropping the last transfer empties the panel and returns focus to files.
	updated, _ = m.Update(dropXferMsg{id: 1})
	m = updated.(model)
	if len(m.transfers) != 0 {
		t.Fatalf("transfers = %+v, want empty", m.transfers)
	}
	if m.focus != focusFiles {
		t.Error("focus should return to files when the panel empties")
	}
}

// Quitting with a running download asks for confirmation rather than quitting;
// y confirms, n dismisses. Confirming leaves the (detached) transfer alone so
// it keeps running after rtr exits.
func TestQuitConfirmation(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.transfers = []*xfer{{id: 0, label: "f"}}

	press := func(r rune) tea.Cmd {
		updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(model)
		return cmd
	}

	// q with an active transfer -> confirmation prompt, no quit command.
	if cmd := press('q'); cmd != nil || !m.confirmQuit {
		t.Fatalf("q should prompt, not quit (confirmQuit=%v, cmd=%v)", m.confirmQuit, cmd)
	}
	// n dismisses.
	press('n')
	if m.confirmQuit {
		t.Error("n should dismiss the prompt")
	}
	// q again, then y -> quit command issued.
	press('q')
	if !m.confirmQuit {
		t.Fatal("q should re-arm the prompt")
	}
	if cmd := press('y'); cmd == nil {
		t.Error("y should issue a quit command")
	}
	// The transfer is left running (detached) for the next launch to re-attach.
	if len(m.transfers) != 1 || m.transfers[0].cancelled || m.transfers[0].done {
		t.Errorf("quitting must not stop transfers: %+v", m.transfers)
	}
}

// With no active transfers, q quits immediately (no confirmation).
func TestQuitNoTransfers(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Error("q should quit immediately when nothing is running")
	}
}

// New restores transfers from the resume file; Init restarts them (their pids
// are dead, so the attach path is skipped in favor of a fresh --partial spawn).
// A legacy entry without an ID gets a key and log path assigned.
func TestResumeRestoresTransfers(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfg, err := config.Load(cfgPath) // creates + sets path
	if err != nil {
		t.Fatal(err)
	}
	pend := []config.PendingTransfer{
		{Bookmark: config.Bookmark{Host: "h", User: "me"}, Sources: []string{"/r/a.txt"}, Dest: dir}, // legacy: no ID/PID/log
		{ID: "k1", Bookmark: config.Bookmark{Host: "h", User: "me"}, Sources: []string{"/r/b.txt"}, Dest: dir,
			PID: 999999, LogPath: filepath.Join(dir, "transfers", "k1.log")},
	}
	if err := config.SavePendingTransfers(config.TransfersPath(cfgPath), pend); err != nil {
		t.Fatal(err)
	}

	m := New(cfg, "test")
	if len(m.transfers) != 2 || m.transfers[0].label != "a.txt" {
		t.Fatalf("restored transfers = %+v", m.transfers)
	}
	if m.transfers[0].key == "" || m.transfers[0].logPath == "" {
		t.Errorf("legacy entry should get a key and log path: %+v", m.transfers[0])
	}
	x := m.transfers[1]
	if x.key != "k1" || x.pid != 999999 || x.logPath != filepath.Join(dir, "transfers", "k1.log") {
		t.Errorf("journal fields not restored: %+v", x)
	}
	if cmd := m.Init(); cmd == nil {
		t.Error("Init should return commands to restart resumed transfers")
	}
}

// Cancelling a transfer restored from a previous run removes its partial
// files, exactly like cancelling one queued this session: the cleanup targets
// journaled at queue time survive the restart.
func TestResumedCancelCleansPartials(t *testing.T) {
	dl := t.TempDir()
	partial := filepath.Join(dl, "new.bin")
	tmp := filepath.Join(dl, transfer.PartialDir, "new.bin")
	if err := os.Mkdir(filepath.Dir(tmp), 0o700); err != nil {
		t.Fatal(err)
	}

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	pend := []config.PendingTransfer{{
		ID:            "k1",
		Bookmark:      config.Bookmark{Host: "h", User: "me"},
		Sources:       []string{"/r/new.bin"},
		Dest:          dl,
		CleanupRemove: []string{partial},
	}}
	if err := config.SavePendingTransfers(config.TransfersPath(cfgPath), pend); err != nil {
		t.Fatal(err)
	}

	// The partial download and rsync partial file left by the previous run.
	for _, p := range []string{partial, tmp} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := New(cfg, "test")
	if len(m.transfers) != 1 || len(m.transfers[0].cleanupRemove) != 1 {
		t.Fatalf("cleanup targets not restored: %+v", m.transfers[0])
	}

	// Cancel via the transfers panel, then the process death is observed.
	m.screen = screenBrowser
	m.focus = focusTransfers
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("c")})
	m = updated.(model)
	updated, _ = m.handleEvent(m.transfers[0].id, transfer.Event{Done: true, Err: transfer.ErrExitUnknown})
	m = updated.(model)

	if !m.transfers[0].cancelled || !m.transfers[0].done {
		t.Fatalf("transfer should be cancelled and done: %+v", m.transfers[0])
	}
	for _, p := range []string{partial, tmp} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s should be removed on cancel of a resumed transfer", filepath.Base(p))
		}
	}
}

// A re-attached transfer whose process ends with an unknown exit status is
// respawned exactly once; a second unknown exit finishes it with the error.
func TestRespawnOnceOnExitUnknown(t *testing.T) {
	m := testModel()
	log := filepath.Join(t.TempDir(), "x.log")
	m.transfers = []*xfer{{id: 3, label: "f", dest: t.TempDir(), logPath: log}}

	updated, cmd := m.handleEvent(3, transfer.Event{Done: true, Err: transfer.ErrExitUnknown})
	m = updated.(model)
	x := m.transfers[0]
	if x.done || !x.respawned {
		t.Fatalf("first unknown exit should respawn (done=%v respawned=%v)", x.done, x.respawned)
	}
	if cmd == nil {
		t.Fatal("expected a respawn command")
	}

	updated, cmd = m.handleEvent(3, transfer.Event{Done: true, Err: transfer.ErrExitUnknown})
	m = updated.(model)
	x = m.transfers[0]
	if !x.done || !errors.Is(x.err, transfer.ErrExitUnknown) {
		t.Errorf("second unknown exit should finish with the error: %+v", x)
	}
	if cmd != nil {
		t.Error("no second respawn expected")
	}
}

// When a transfer finishes (success, failure, or cancel), its log file is
// removed.
func TestDoneRemovesLog(t *testing.T) {
	m := testModel()
	log := filepath.Join(t.TempDir(), "x.log")
	if err := os.WriteFile(log, []byte("progress"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.transfers = []*xfer{{id: 4, label: "f", dest: t.TempDir(), logPath: log}}

	updated, _ := m.handleEvent(4, transfer.Event{Done: true})
	m = updated.(model)
	if !m.transfers[0].done {
		t.Fatal("transfer should be done")
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Error("log file should be removed once the transfer ends")
	}
}

// The popover overlay must keep the base row's text to the left and right of the
// box, so file names beside the popover remain visible.
func TestOverlayLinePreservesSides(t *testing.T) {
	got := ansi.Strip(overlayLine("ABCDEFGH", "XXX", 2, 3))
	if got != "ABXXXFGH" {
		t.Errorf("overlayLine = %q, want %q", got, "ABXXXFGH")
	}

	// A short base row is padded out to the box, then the box is placed.
	got = ansi.Strip(overlayLine("AB", "XXX", 5, 3))
	if got != "AB   XXX" {
		t.Errorf("short row overlay = %q, want %q", got, "AB   XXX")
	}
}

func testModel() model {
	cfg := config.Default()
	cfg.Bookmarks = []config.Bookmark{
		{Name: "nas", User: "me", Host: "nas.local", Port: 2222, RemotePath: "/volume1"},
		{Name: "box", Host: "box"},
	}
	m := New(cfg, "test")
	m2, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return m2.(model)
}

// Every screen must render without panicking and produce visible output.
func TestViewsRender(t *testing.T) {
	m := testModel()

	m.entries = []sshx.Entry{
		{Name: "dir1", Path: "/volume1/dir1", IsDir: true},
		{Name: "file.txt", Path: "/volume1/file.txt", Size: 4096},
	}
	m.cwd = "/volume1"
	m.form = newForm(m.cfg.Bookmarks[0], 0)

	for _, sc := range []screen{screenBookmarks, screenForm, screenBrowser} {
		m.screen = sc
		if strings.TrimSpace(m.View()) == "" {
			t.Errorf("screen %d rendered empty", sc)
		}
	}

	// Browser with the destination popover open and a background transfer in
	// the bottom panel must still render and mention the file.
	m.screen = screenBrowser
	m.destActive = true
	m.pendingSources = []string{"/volume1/file.txt"}
	m.destInput.SetValue("/tmp")
	m.transfers = []*xfer{{id: 0, label: "file.txt", dest: "/tmp", pct: 42, rate: "1MB/s"}}
	if !strings.Contains(m.View(), "file.txt") {
		t.Error("browser with popover/transfer should mention the file")
	}
}

// 'n' on the bookmarks list opens the new-bookmark form.
func TestBookmarksToForm(t *testing.T) {
	m := testModel()
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	got := updated.(model)
	if got.screen != screenForm {
		t.Fatalf("screen = %d, want form", got.screen)
	}
	if got.form.editIndex != -1 {
		t.Errorf("editIndex = %d, want -1 (new)", got.form.editIndex)
	}
}

// Directories and files are interspersed; the chosen key orders the listing.
func TestSortEntries(t *testing.T) {
	t0 := time.Unix(1000, 0)
	mk := func(name string, dir bool, size int64, modOffset time.Duration) sshx.Entry {
		return sshx.Entry{Name: name, IsDir: dir, Size: size, ModTime: t0.Add(modOffset)}
	}
	base := []sshx.Entry{
		mk("b.txt", false, 30, 2*time.Hour),
		mk("zdir", true, 0, 5*time.Hour),
		mk("a.txt", false, 10, 3*time.Hour),
		mk("adir", true, 0, 1*time.Hour),
		mk("c.txt", false, 20, 0),
	}
	names := func(es []sshx.Entry) string {
		var n []string
		for _, e := range es {
			n = append(n, e.Name)
		}
		return strings.Join(n, ",")
	}
	clone := func() []sshx.Entry { return append([]sshx.Entry(nil), base...) }

	cases := []struct {
		name string
		mode sortMode
		want string
	}{
		// name ascending: all entries alphabetical, dirs and files interspersed
		// ("a.txt" < "adir" since '.' < 'd').
		{"name asc", sortNameAsc, "a.txt,adir,b.txt,c.txt,zdir"},
		// name descending: reverse alphabetical.
		{"name desc", sortNameDesc, "zdir,c.txt,b.txt,adir,a.txt"},
		// time descending: newest→oldest (zdir t+5, a t+3, b t+2, adir t+1, c t+0).
		{"time desc", sortTimeDesc, "zdir,a.txt,b.txt,adir,c.txt"},
		// time ascending: oldest→newest.
		{"time asc", sortTimeAsc, "c.txt,adir,b.txt,a.txt,zdir"},
		// size descending: largest file first, then directories A→Z.
		{"size desc", sortSizeDesc, "b.txt,c.txt,a.txt,adir,zdir"},
		// size ascending: smallest file first, directories still last.
		{"size asc", sortSizeAsc, "a.txt,c.txt,b.txt,adir,zdir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			es := clone()
			sortEntries(es, tc.mode)
			if got := names(es); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// 't' selects time sorting and flips newest/oldest on repeat; 'n' selects name
// sorting and flips A→Z / Z→A on repeat. Switching key resets to that key's
// primary direction.
func TestSortShortcuts(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	if m.sortMode != sortTimeDesc {
		t.Fatalf("initial mode = %v, want time desc (newest first)", m.sortMode)
	}
	press := func(r string) {
		updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(r)})
		m = updated.(model)
	}

	press("t") // already newest-first → flip to oldest-first
	if m.sortMode != sortTimeAsc {
		t.Errorf("after t, mode = %v, want time asc", m.sortMode)
	}
	press("t") // flip back to newest-first
	if m.sortMode != sortTimeDesc {
		t.Errorf("after second t, mode = %v, want time desc", m.sortMode)
	}
	press("n") // switch to name → A→Z
	if m.sortMode != sortNameAsc {
		t.Errorf("after n, mode = %v, want name asc", m.sortMode)
	}
	press("n") // flip to Z→A
	if m.sortMode != sortNameDesc {
		t.Errorf("after second n, mode = %v, want name desc", m.sortMode)
	}
	press("s") // switch to size → largest first
	if m.sortMode != sortSizeDesc {
		t.Errorf("after s, mode = %v, want size desc", m.sortMode)
	}
	press("s") // flip to smallest first
	if m.sortMode != sortSizeAsc {
		t.Errorf("after second s, mode = %v, want size asc", m.sortMode)
	}
	press("t") // switch back to time → newest-first
	if m.sortMode != sortTimeDesc {
		t.Errorf("after t from size, mode = %v, want time desc", m.sortMode)
	}
}

// Selecting items then pressing d opens the destination popover over the browser
// (without leaving the browser screen) with the right sources.
func TestBrowserDownloadFlow(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{
		{Name: "a.txt", Path: "/volume1/a.txt", Size: 1},
		{Name: "b.txt", Path: "/volume1/b.txt", Size: 2},
	}
	m.brCursor = 1
	// x selects b.txt
	updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	m = updated.(model)
	if !m.selected["/volume1/b.txt"] {
		t.Fatal("x did not select current entry")
	}
	// enter opens the destination popover (still on the browser screen)
	updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if !m.destActive {
		t.Fatal("expected destination popover to be active")
	}
	if m.screen != screenBrowser {
		t.Fatalf("screen = %d, want browser", m.screen)
	}
	if m.destInput.Value() != m.startDir {
		t.Errorf("destination default = %q, want launch dir %q", m.destInput.Value(), m.startDir)
	}
	if len(m.pendingSources) != 1 || m.pendingSources[0] != "/volume1/b.txt" {
		t.Errorf("pendingSources = %v", m.pendingSources)
	}
}

// Enter on a directory with nothing selected opens the download popover for that
// directory rather than navigating into it (→ is used to navigate).
func TestBrowserEnterOnDirDownloads(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{
		{Name: "sub", Path: "/volume1/sub", IsDir: true},
	}
	m.brCursor = 0

	updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)

	if !m.destActive {
		t.Fatal("expected destination popover to be active for directory")
	}
	if m.cwd != "/volume1" {
		t.Errorf("cwd = %q, want unchanged /volume1 (enter should not navigate)", m.cwd)
	}
	if len(m.pendingSources) != 1 || m.pendingSources[0] != "/volume1/sub" {
		t.Errorf("pendingSources = %v, want [/volume1/sub]", m.pendingSources)
	}
}

// helper: build a browser model with a fixed listing for search tests.
func browserWithEntries() model {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{
		{Name: "report.pdf", Path: "/volume1/report.pdf", Size: 10},
		{Name: "Photos", Path: "/volume1/Photos", IsDir: true},
		{Name: "photo-backup.zip", Path: "/volume1/photo-backup.zip", Size: 20},
		{Name: "notes.txt", Path: "/volume1/notes.txt", Size: 30},
	}
	return m
}

// typing into the search field narrows the listing case-insensitively, matching
// the query anywhere in the name.
func TestSearchFiltersEntries(t *testing.T) {
	m := browserWithEntries()

	// '/' opens the search field.
	updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m = updated.(model)
	if !m.searchActive {
		t.Fatal("expected search to be active after /")
	}

	// Typing "photo" matches "Photos" (case-insensitive) and "photo-backup.zip".
	for _, r := range "photo" {
		updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(model)
	}
	got := m.filteredEntries()
	if len(got) != 2 {
		t.Fatalf("filtered = %d entries, want 2: %+v", len(got), got)
	}
	names := got[0].Name + "," + got[1].Name
	if names != "Photos,photo-backup.zip" {
		t.Errorf("filtered names = %q, want Photos,photo-backup.zip", names)
	}
}

// enter accepts the filter: search field loses focus but the filter stays
// applied so the list keeps showing matches.
func TestSearchEnterReturnsToList(t *testing.T) {
	m := browserWithEntries()
	updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m = updated.(model)
	for _, r := range "note" {
		updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(model)
	}

	updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if m.searchActive {
		t.Error("enter should hand focus back to the list (search inactive)")
	}
	if m.searchInput.Value() != "note" {
		t.Errorf("filter should persist after enter, got %q", m.searchInput.Value())
	}
	if len(m.filteredEntries()) != 1 {
		t.Errorf("filter should still apply: %+v", m.filteredEntries())
	}
}

// esc while searching clears the query and restores the full listing.
func TestSearchEscClears(t *testing.T) {
	m := browserWithEntries()
	updated, _ := m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m = updated.(model)
	for _, r := range "note" {
		updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(model)
	}

	updated, _ = m.updateBrowser(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	if m.searchActive {
		t.Error("esc should close the search field")
	}
	if m.searchInput.Value() != "" {
		t.Errorf("esc should clear the query, got %q", m.searchInput.Value())
	}
	if len(m.filteredEntries()) != len(m.entries) {
		t.Errorf("full listing should be restored: %d of %d", len(m.filteredEntries()), len(m.entries))
	}
}

// The status line omits the selection count entirely when nothing is selected.
func TestNoSelectionHidesCount(t *testing.T) {
	m := browserWithEntries()
	if strings.Contains(ansi.Strip(m.View()), "0 selected") {
		t.Error("view should not show '0 selected' when nothing is selected")
	}
	m.selected["/volume1/notes.txt"] = true
	if !strings.Contains(ansi.Strip(m.View()), "1 selected") {
		t.Error("view should show '1 selected' once an entry is selected")
	}
}

// The selection column is dropped while nothing is selected, so names sit flush
// against the cursor marker; the first selection brings the boxes back.
func TestCheckboxesOnlyWhenSelected(t *testing.T) {
	m := browserWithEntries()
	rows := m.listLines(4, 60, nil)
	if strings.Contains(ansi.Strip(rows[0]), "[ ]") {
		t.Errorf("row %q should have no checkbox while nothing is selected", ansi.Strip(rows[0]))
	}
	if got, want := ansi.Strip(rows[0]), "➤ report.pdf"; !strings.HasPrefix(got, want) {
		t.Errorf("row = %q, want it to start with %q", got, want)
	}

	m.selected["/volume1/notes.txt"] = true
	rows = m.listLines(4, 60, nil)
	if got, want := ansi.Strip(rows[0]), "➤ [ ] report.pdf"; !strings.HasPrefix(got, want) {
		t.Errorf("row = %q, want it to start with %q", got, want)
	}
	if !strings.Contains(ansi.Strip(rows[3]), "[x] notes.txt") {
		t.Errorf("selected row = %q, want a ticked box", ansi.Strip(rows[3]))
	}
}

// Names run left-aligned from the marker and the size is flushed to the pane's
// right edge; an over-long name loses its tail rather than the size column.
func TestListRowNameThenSize(t *testing.T) {
	m := browserWithEntries()
	m.entries = append(m.entries, sshx.Entry{
		Name: strings.Repeat("long-name-", 8) + ".bin",
		Path: "/volume1/long.bin",
		Size: 4096,
	})

	const width = 40
	rows := m.listLines(5, width, nil)
	for _, row := range rows {
		if got := ansi.StringWidth(row); got != width {
			t.Errorf("row %q width = %d, want %d", ansi.Strip(row), got, width)
		}
	}

	first := ansi.Strip(rows[0])
	name, size := strings.Index(first, "report.pdf"), strings.Index(first, "10B")
	if name < 0 || size < 0 {
		t.Fatalf("row = %q, want both the name and its size", first)
	}
	if size < name {
		t.Errorf("row = %q, want the size after the name", first)
	}
	if got := strings.TrimRight(first, " "); !strings.HasSuffix(got, "10B") {
		t.Errorf("row = %q, want the size flushed to the pane's right edge", first)
	}

	long := ansi.Strip(rows[4])
	if !strings.HasSuffix(strings.TrimRight(long, " "), "4.0K") {
		t.Errorf("truncated row = %q, want the size kept at the right edge", long)
	}
	if !strings.Contains(long, "…") {
		t.Errorf("row = %q, want the name truncated with an ellipsis", long)
	}
}

// esc unwinds one state at a time: it clears a live filter first, then the
// selection, and only prompts to disconnect once there is nothing left to undo.
func TestEscClearsSelectionBeforeDisconnect(t *testing.T) {
	m := browserWithEntries()
	m.selected["/volume1/notes.txt"] = true
	m.searchInput.SetValue("note")

	esc := tea.KeyMsg{Type: tea.KeyEsc}
	updated, _ := m.Update(esc)
	m = updated.(model)
	if m.searchInput.Value() != "" {
		t.Fatal("the first esc should clear the filter")
	}
	if len(m.selected) != 1 {
		t.Fatal("clearing the filter should leave the selection alone")
	}

	updated, _ = m.Update(esc)
	m = updated.(model)
	if len(m.selected) != 0 {
		t.Errorf("esc should clear the selection, %d entries still selected", len(m.selected))
	}
	if m.confirmDisconnect {
		t.Error("esc should not reach the disconnect prompt while entries are selected")
	}

	updated, _ = m.Update(esc)
	m = updated.(model)
	if !m.confirmDisconnect {
		t.Error("esc with nothing selected should prompt to disconnect")
	}
}

// esc in the browser opens a disconnect confirmation; esc/n dismiss it (staying
// connected) and y disconnects to the bookmarks screen.
func TestDisconnectConfirm(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"

	// esc opens the prompt without leaving the browser.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	if !m.confirmDisconnect {
		t.Fatal("esc should open the disconnect prompt")
	}
	if m.screen != screenBrowser {
		t.Fatalf("should stay on the browser while confirming, got screen %d", m.screen)
	}
	if m.confirmChoice != 1 {
		t.Errorf("prompt should default to No, got choice %d", m.confirmChoice)
	}
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Disconnect") || !strings.Contains(view, "Yes") || !strings.Contains(view, "No") {
		t.Errorf("disconnect prompt with Yes/No buttons should be visible\n%s", view)
	}

	// esc on the prompt dismisses it, staying connected.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	if m.confirmDisconnect {
		t.Error("esc on the prompt should dismiss it")
	}
	if m.screen != screenBrowser {
		t.Error("dismissing should keep the browser open")
	}

	// n also dismisses.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = updated.(model)
	if m.confirmDisconnect || m.screen != screenBrowser {
		t.Error("n should dismiss the prompt and keep the browser open")
	}

	// y disconnects to the bookmarks screen.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	m = updated.(model)
	if m.confirmDisconnect {
		t.Error("y should close the prompt")
	}
	if m.screen != screenBookmarks {
		t.Errorf("y should disconnect to bookmarks, got screen %d", m.screen)
	}
}

// Arrow keys move the selection between Yes/No; enter activates the highlighted
// button. The prompt defaults to No, so an immediate enter stays connected.
func TestDisconnectArrowSelection(t *testing.T) {
	base := testModel()
	base.screen = screenBrowser

	// Default (No) + enter dismisses, staying on the browser.
	updated, _ := base.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m := updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if m.confirmDisconnect || m.screen != screenBrowser {
		t.Error("enter on the default No should dismiss and stay connected")
	}

	// esc, then ← to select Yes, then enter disconnects.
	updated, _ = base.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(model)
	if m.confirmChoice != 0 {
		t.Fatalf("← should select Yes, got choice %d", m.confirmChoice)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if m.screen != screenBookmarks {
		t.Errorf("enter on Yes should disconnect, got screen %d", m.screen)
	}
}

// An updateAvailableMsg surfaces a notice on the bookmarks screen.
func TestDisplayVersion(t *testing.T) {
	cases := map[string]string{
		"":                    "dev",
		"dev":                 "dev",
		"0.5.0":               "v0.5.0",
		"v0.5.0":              "v0.5.0",
		"v0.5.0-3-gabc-dirty": "v0.5.0-3-gabc-dirty",
	}
	for in, want := range cases {
		if got := displayVersion(in); got != want {
			t.Errorf("displayVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// The bookmarks screen shows the running version in its title.
func TestBookmarksShowsVersion(t *testing.T) {
	m := testModel()
	m.screen = screenBookmarks
	m.version = "0.9.9"
	if v := ansi.Strip(m.View()); !strings.Contains(v, "rtr v0.9.9 — bookmarks") {
		t.Errorf("bookmarks title should show the version\n%s", v)
	}
}

func TestUpdateAvailableNotice(t *testing.T) {
	m := testModel()
	m.screen = screenBookmarks
	if strings.Contains(ansi.Strip(m.View()), "update available") {
		t.Error("no notice should show before an update is detected")
	}
	updated, _ := m.Update(updateAvailableMsg{latest: "v9.9.9"})
	m = updated.(model)
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "update available") || !strings.Contains(view, "v9.9.9") {
		t.Errorf("bookmarks view should show the update notice\n%s", view)
	}
}

// `l` opens a local file pane showing the launch directory; tab cycles focus
// between remote and local; → descends into a local subdirectory; `l` closes it.
// Connecting opens the local pane by default, with focus on the remote list.
func TestLocalPaneOpenOnConnect(t *testing.T) {
	dir := t.TempDir()
	m := testModel()
	m.startDir = dir

	updated, _ := m.Update(connectedMsg{dir: "/"})
	m = updated.(model)
	if !m.localActive || m.focus != focusFiles {
		t.Fatalf("connecting should open the local pane with remote focus (active=%v focus=%v)", m.localActive, m.focus)
	}
	if m.localCwd != dir {
		t.Errorf("local pane cwd = %q, want launch dir %q", m.localCwd, dir)
	}
}

// On a narrow window (a phone) connecting leaves the local pane closed, since a
// side-by-side split would leave each listing too thin to read; `l` still opens it.
func TestLocalPaneClosedOnNarrowConnect(t *testing.T) {
	m := testModel()
	m.startDir = t.TempDir()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 49, Height: 45})
	m = updated.(model)

	updated, _ = m.Update(connectedMsg{dir: "/"})
	m = updated.(model)
	if m.localActive || m.focus != focusFiles {
		t.Fatalf("narrow connect should leave the local pane closed (active=%v focus=%v)", m.localActive, m.focus)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	if !updated.(model).localActive {
		t.Error("l should still open the local pane on a narrow window")
	}
}

func TestLocalPane(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := testModel()
	m.screen = screenBrowser
	m.startDir = dir

	// l opens the pane, loads the launch dir, and focuses it.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)
	if !m.localActive || m.focus != focusLocal {
		t.Fatalf("l should open and focus the local pane (active=%v focus=%v)", m.localActive, m.focus)
	}
	if m.localCwd != dir || len(m.localEntries) != 2 {
		t.Fatalf("local pane should list %q: cwd=%q entries=%d", dir, m.localCwd, len(m.localEntries))
	}
	// The local pane is headed by this machine's hostname rather than "local".
	if v := ansi.Strip(m.View()); !strings.Contains(v, localHostName()) || !strings.Contains(v, "remote") {
		t.Errorf("split view should show both panes, local headed by %q\n%s", localHostName(), v)
	}

	// tab → remote, tab → back to local.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(model)
	if m.focus != focusFiles {
		t.Errorf("tab should move focus to remote, got %v", m.focus)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(model)
	if m.focus != focusLocal {
		t.Errorf("tab should move focus back to local, got %v", m.focus)
	}

	// Move the cursor onto "sub" and → descends into it.
	for i, e := range m.localEntries {
		if e.name == "sub" {
			m.localCursor = i
		}
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = updated.(model)
	if m.localCwd != filepath.Join(dir, "sub") {
		t.Errorf("→ should descend into sub, got %q", m.localCwd)
	}

	// ← steps back up and lands the cursor on "sub", the directory we came from.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(model)
	if m.localCwd != dir {
		t.Fatalf("← should return to %q, got %q", dir, m.localCwd)
	}
	if e, ok := m.currentLocal(); !ok || e.name != "sub" {
		t.Errorf("← should land the cursor on sub, got %+v", e)
	}

	// l closes the pane and returns focus to remote.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)
	if m.localActive || m.focus != focusFiles {
		t.Errorf("l should close the pane and focus remote (active=%v focus=%v)", m.localActive, m.focus)
	}
}

// The local pane supports the same t/n/s sorting as the remote pane: t toggles
// time newest/oldest, n toggles name A→Z / Z→A, s toggles largest/smallest,
// defaulting to newest-first.
func TestLocalPaneSorting(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string, age time.Duration, size int) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Repeat("x", size)), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	mk("a.txt", 1*time.Hour, 3) // middle age, largest
	mk("b.txt", 0, 1)           // newest, smallest
	mk("c.txt", 2*time.Hour, 2) // oldest

	names := func(m model) string {
		var n []string
		for _, e := range m.localEntries {
			n = append(n, e.name)
		}
		return strings.Join(n, ",")
	}

	m := testModel()
	m.screen = screenBrowser
	m.startDir = dir
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)

	// Default: newest first.
	if got := names(m); got != "b.txt,a.txt,c.txt" {
		t.Errorf("default order = %q, want b.txt,a.txt,c.txt", got)
	}
	// t flips to oldest first.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("t")})
	m = updated.(model)
	if got := names(m); got != "c.txt,a.txt,b.txt" {
		t.Errorf("after t order = %q, want c.txt,a.txt,b.txt", got)
	}
	// n switches to name A→Z.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = updated.(model)
	if got := names(m); got != "a.txt,b.txt,c.txt" {
		t.Errorf("after n order = %q, want a.txt,b.txt,c.txt", got)
	}
	// n again flips to Z→A.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")})
	m = updated.(model)
	if got := names(m); got != "c.txt,b.txt,a.txt" {
		t.Errorf("after second n order = %q, want c.txt,b.txt,a.txt", got)
	}
	// s switches to size, largest first.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	m = updated.(model)
	if got := names(m); got != "a.txt,c.txt,b.txt" {
		t.Errorf("after s order = %q, want a.txt,c.txt,b.txt", got)
	}
	// s again flips to smallest first.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	m = updated.(model)
	if got := names(m); got != "b.txt,c.txt,a.txt" {
		t.Errorf("after second s order = %q, want b.txt,c.txt,a.txt", got)
	}
}

// When a transfer finishes writing into the directory shown in the local pane,
// the local listing refreshes so the new files appear; a transfer to a different
// directory leaves it untouched.
func TestLocalRefreshOnTransferDone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "before.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := testModel()
	m.screen = screenBrowser
	m.startDir = dir
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)
	if len(m.localEntries) != 1 {
		t.Fatalf("local pane should list 1 entry, got %d", len(m.localEntries))
	}

	// A transfer into this directory completes after a new file lands.
	m.transfers = []*xfer{{id: 1, dest: dir, label: "f"}}
	if err := os.WriteFile(filepath.Join(dir, "after.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.handleEvent(1, transfer.Event{Done: true})
	m = updated.(model)
	if len(m.localEntries) != 2 {
		t.Errorf("local listing should refresh to 2 entries, got %d", len(m.localEntries))
	}

	// A transfer to an unrelated directory does not refresh the pane.
	m.transfers = []*xfer{{id: 2, dest: t.TempDir(), label: "g"}}
	if err := os.WriteFile(filepath.Join(dir, "third.txt"), []byte("z"), 0o644); err != nil {
		t.Fatal(err)
	}
	updated, _ = m.handleEvent(2, transfer.Event{Done: true})
	m = updated.(model)
	if len(m.localEntries) != 2 {
		t.Errorf("unrelated transfer should not refresh the pane, got %d", len(m.localEntries))
	}
}

// Comparison mode (~) sinks files present in both panes to the bottom of each
// pane while unique files stay on top, preserving each pane's sort order within
// the two groups. It is only available while the local pane is open.
func TestCompareMode(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"shared.iso", "common.txt", "local-only.log"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "Media"), 0o755); err != nil {
		t.Fatal(err)
	}

	remoteNames := func(es []sshx.Entry) string {
		var n []string
		for _, e := range es {
			n = append(n, e.Name)
		}
		return strings.Join(n, ",")
	}
	localNames := func(es []localEntry) string {
		var n []string
		for _, e := range es {
			n = append(n, e.name)
		}
		return strings.Join(n, ",")
	}

	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/r"
	m.startDir = dir
	m.entries = []sshx.Entry{
		{Name: "common.txt", Path: "/r/common.txt"},
		{Name: "remote-only.mkv", Path: "/r/remote-only.mkv"},
		{Name: "shared.iso", Path: "/r/shared.iso"},
		{Name: "Media", Path: "/r/Media", IsDir: true},
	}
	m.sortMode = sortNameAsc
	sortEntries(m.entries, m.sortMode)
	m.localSort = sortNameAsc

	// ~ does nothing until the local pane is open.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("~")})
	m = updated.(model)
	if m.compareMode {
		t.Fatal("~ should be ignored while the local pane is closed")
	}

	// Open the pane, then enable comparison.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("~")})
	m = updated.(model)
	if !m.compareMode {
		t.Fatal("~ should enable comparison once the pane is open")
	}

	// Unique on top, common (common.txt, Media, shared.iso) sunk to the bottom,
	// each group still in name order.
	if got := remoteNames(m.displayedEntries()); got != "remote-only.mkv,common.txt,Media,shared.iso" {
		t.Errorf("remote compare order = %q", got)
	}
	if got := localNames(m.displayedLocalEntries()); got != "local-only.log,common.txt,Media,shared.iso" {
		t.Errorf("local compare order = %q", got)
	}

	// Toggling off restores the plain sorted order.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("~")})
	m = updated.(model)
	if got := remoteNames(m.displayedEntries()); got != "common.txt,Media,remote-only.mkv,shared.iso" {
		t.Errorf("remote order with compare off = %q", got)
	}
}

// The local pane supports the same `/` search as the remote pane: typing filters
// live, enter accepts (keeping the filter), and esc clears it.
func TestLocalPaneSearch(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Photos"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"report.pdf", "photo-backup.zip", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	m := testModel()
	m.screen = screenBrowser
	m.startDir = dir
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)

	// / opens the local search field.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m = updated.(model)
	if !m.localSearchActive {
		t.Fatal("/ should open the local search field")
	}

	// Typing "photo" matches "Photos" and "photo-backup.zip" (case-insensitive).
	for _, r := range "photo" {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(model)
	}
	if got := m.filteredLocalEntries(); len(got) != 2 {
		t.Fatalf("filtered local = %d, want 2: %+v", len(got), got)
	}

	// enter accepts: field inactive, filter persists.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if m.localSearchActive {
		t.Error("enter should deactivate the local search field")
	}
	if m.localSearchInput.Value() != "photo" || len(m.filteredLocalEntries()) != 2 {
		t.Errorf("filter should persist after enter: %q (%d)", m.localSearchInput.Value(), len(m.filteredLocalEntries()))
	}

	// esc clears the filter, restoring the full listing.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	if m.localSearchInput.Value() != "" || len(m.filteredLocalEntries()) != len(m.localEntries) {
		t.Errorf("esc should clear the local filter: %q", m.localSearchInput.Value())
	}
}

// With the local pane open and navigated into a subdirectory, a new download
// defaults its destination to that local directory rather than the launch dir.
func TestDownloadDestFollowsLocalPane(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "downloads"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := testModel()
	m.screen = screenBrowser
	m.startDir = dir
	m.cwd = "/remote"
	m.entries = []sshx.Entry{{Name: "f.txt", Path: "/remote/f.txt", Size: 1}}
	m.brCursor = 0

	// Open the local pane and descend into downloads/.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRight})
	m = updated.(model)
	want := filepath.Join(dir, "downloads")
	if m.localCwd != want {
		t.Fatalf("local cwd = %q, want %q", m.localCwd, want)
	}

	// Back to the remote pane, start a download.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = updated.(model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if !m.destActive {
		t.Fatal("enter should open the download popover")
	}
	if got := m.destInput.Value(); got != want {
		t.Errorf("download dest = %q, want local pane dir %q", got, want)
	}
}

// handleEvent updates the matching background transfer; progress keeps the wait
// loop alive, Done stops it and marks completion.
func TestHandleEvent(t *testing.T) {
	m := testModel()
	m.transfers = []*xfer{{id: 7, label: "f", handle: &transfer.Handle{Events: make(chan transfer.Event)}}}

	p := transfer.Progress{Percent: 42, Rate: "1.2MB/s", ETA: "0:00:05"}
	updated, cmd := m.handleEvent(7, transfer.Event{Progress: &p})
	m = updated.(model)
	if x := m.findXfer(7); x == nil || x.pct != 42 {
		t.Fatalf("progress not applied: %+v", x)
	}
	if cmd == nil {
		t.Error("expected a follow-up command while transferring")
	}

	updated, cmd = m.handleEvent(7, transfer.Event{Done: true})
	m = updated.(model)
	if x := m.findXfer(7); x == nil || !x.done || x.pct != 100 {
		t.Fatalf("done not applied: %+v", x)
	}
	if cmd != nil {
		t.Error("no follow-up command expected after Done")
	}
}

// The destination popover lists every selected file by its base name (not the
// full remote path), so a multi-file download shows each file.
func TestDestPopoverListsFilenames(t *testing.T) {
	m := testModel()
	m.pendingSources = []string{"/remote/deep/path/alpha.txt", "/remote/other/beta.log"}
	view := ansi.Strip(m.destPopover())

	for _, want := range []string{"alpha.txt", "beta.log"} {
		if !strings.Contains(view, want) {
			t.Errorf("popover missing %q\n%s", want, view)
		}
	}
	if strings.Contains(view, "/remote/") {
		t.Errorf("popover should show file names, not full paths\n%s", view)
	}
}

// The download popover shows the size inline with the title once it is known,
// and a "calculating…" indicator while the background walk runs.
func TestDestPopoverShowsTotalSize(t *testing.T) {
	m := browserWithEntries()
	m.pendingSources = []string{"/volume1/report.pdf"}

	m.sizeLoading = true
	if loading := ansi.Strip(m.destPopover()); !strings.Contains(loading, "calculating") {
		t.Errorf("popover should show a calculating indicator while loading\n%s", loading)
	}

	m.sizeLoading = false
	m.pendingSize = 1536 // 1.5K
	view := ansi.Strip(m.destPopover())
	if !strings.Contains(view, "Download 1 item • 1.5K") {
		t.Errorf("popover should show size inline with title\n%s", view)
	}
}

// A size result is applied only when its request id is current; stale walks
// (from a popover that was closed/reopened) are ignored.
func TestSizeMsgIgnoresStaleResults(t *testing.T) {
	m := testModel()
	m.sizeReqID = 2
	m.sizeLoading = true

	// Stale result from an earlier request is dropped.
	updated, _ := m.Update(sizeMsg{id: 1, size: 999})
	m = updated.(model)
	if m.pendingSize == 999 || !m.sizeLoading {
		t.Error("stale sizeMsg should be ignored")
	}

	// Current result is applied and clears the loading flag.
	updated, _ = m.Update(sizeMsg{id: 2, size: 4096})
	m = updated.(model)
	if m.pendingSize != 4096 || m.sizeLoading {
		t.Errorf("current sizeMsg not applied: size=%d loading=%v", m.pendingSize, m.sizeLoading)
	}
}

// Confirming the popover queues a background transfer and returns to browsing.
func TestPopoverEnterQueuesTransfer(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.session = &sshx.Session{Bookmark: config.Bookmark{Host: "h", User: "me"}}
	m.destActive = true
	m.pendingSources = []string{"/remote/a.txt"}
	m.destInput.SetValue(t.TempDir())

	updated, cmd := m.updateBrowser(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(model)
	if m.destActive {
		t.Error("popover should close after enter")
	}
	if len(m.transfers) != 1 || m.transfers[0].label != "a.txt" {
		t.Fatalf("transfers = %+v", m.transfers)
	}
	if cmd == nil {
		t.Error("expected a start command")
	}
}

// A completed transfer's row shows, after the destination path, the total
// size, elapsed time, and average speed.
func TestDoneRowShowsStats(t *testing.T) {
	m := testModel()
	start := time.Now().Add(-10 * time.Second)
	m.transfers = []*xfer{{
		id: 0, label: "big.iso", dest: "/tmp/dl",
		done: true, pct: 100,
		bytes: 10 << 20, startedAt: start, finishedAt: start.Add(10 * time.Second),
	}}

	view := ansi.Strip(m.transfersView())
	for _, want := range []string{"→ /tmp/dl", "10.0M", "in 10s", "1.0M/s avg"} {
		if !strings.Contains(view, want) {
			t.Errorf("done row missing %q:\n%s", want, view)
		}
	}

	// With no progress sample ever seen, the stats are omitted entirely.
	m.transfers[0].bytes = 0
	view = ansi.Strip(m.transfersView())
	if strings.Contains(view, "avg") || strings.Contains(view, " in ") {
		t.Errorf("stats should be omitted without a byte count:\n%s", view)
	}
}

// Progress events record the numeric byte count and Done stamps the finish
// time, so the completed row can report size/time/speed.
func TestHandleEventRecordsStats(t *testing.T) {
	m := testModel()
	m.transfers = []*xfer{{id: 3, label: "f", startedAt: time.Now().Add(-time.Minute)}}

	p := transfer.Progress{Percent: 100, Bytes: 2048}
	updated, _ := m.handleEvent(3, transfer.Event{Progress: &p})
	m = updated.(model)
	if x := m.findXfer(3); x.bytes != 2048 {
		t.Fatalf("bytes = %d, want 2048", x.bytes)
	}

	updated, _ = m.handleEvent(3, transfer.Event{Done: true})
	m = updated.(model)
	x := m.findXfer(3)
	if x.finishedAt.IsZero() {
		t.Error("finishedAt should be stamped on Done")
	}
	if x.doneStats() == "" {
		t.Error("doneStats should be non-empty after a measured transfer")
	}
}

// `?` opens the keys popover over the current screen, without taking rows from
// the listing; it is modal, and ? or esc closes it.
func TestHelpPopover(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{{Name: "a.txt", Path: "/volume1/a.txt"}}

	if m.showHelp {
		t.Fatal("help should start hidden")
	}
	rows := m.visibleRows()
	if strings.Contains(ansi.Strip(m.View()), "swap remote and local panes") {
		t.Error("keys should not render until ? is pressed")
	}
	// The bookmarks screen keeps a "? keys" hint; the browser stays uncluttered.
	if strings.Contains(ansi.Strip(m.viewBrowser()), keysHint) {
		t.Error("browser should not hint at ? (bookmarks screen only)")
	}
	if !strings.Contains(ansi.Strip(m.viewBookmarks()), keysHint) {
		t.Error("bookmarks should hint at ?")
	}

	m = press(m, "?")
	if !m.showHelp {
		t.Fatal("? should open the keys popover")
	}
	v := ansi.Strip(m.View())
	for _, want := range []string{"Keys", "swap remote and local panes", "download (remote) / upload (local)", "cancel highlighted", "esc to close"} {
		if !strings.Contains(v, want) {
			t.Errorf("browser keys popover missing %q", want)
		}
	}
	if got := m.visibleRows(); got != rows {
		t.Errorf("visibleRows = %d, want %d (the popover overlays, it takes no rows)", got, rows)
	}
	if lines := strings.Count(m.View(), "\n") + 1; lines > m.height {
		t.Errorf("view is %d lines with the popover, taller than the %d-line window", lines, m.height)
	}

	// Modal: other keys are swallowed rather than acting behind the popover.
	m = press(m, "j")
	m = press(m, ".")
	if !m.showHelp || m.showHidden {
		t.Errorf("keys should be swallowed while the popover is open (help=%v hidden=%v)", m.showHelp, m.showHidden)
	}

	for _, msg := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("?")}, {Type: tea.KeyRunes, Runes: []rune("q")}, {Type: tea.KeyEnter},
	} {
		u, cmd := m.Update(msg)
		m = u.(model)
		if !m.showHelp || cmd != nil {
			t.Errorf("%s should do nothing while the popover is open", msg)
		}
	}
	m = press(m, "esc")
	if m.showHelp {
		t.Error("esc should close the popover")
	}
	if m.confirmDisconnect {
		t.Error("esc that closes the popover should not also prompt to disconnect")
	}

	// The bookmarks screen lists its own keys, padded out so the box isn't
	// clipped to the few lines that screen renders.
	m.screen = screenBookmarks
	m = press(m, "?")
	v = ansi.Strip(m.View())
	for _, want := range []string{"connect", "delete", "esc to close"} {
		if !strings.Contains(v, want) {
			t.Errorf("bookmarks keys popover missing %q", want)
		}
	}
	if strings.Contains(v, "swap remote and local panes") {
		t.Error("bookmarks popover should not list browser keys")
	}
}

// When the keys popover is taller than the window, ↑/↓ scroll its body within
// bounds and the box stays inside the window; toggles read "toggle …".
func TestHelpPopoverScrolls(t *testing.T) {
	m := testModel()
	u, _ := m.Update(tea.WindowSizeMsg{Width: 60, Height: 20}) // one column, too tall to fit
	m = u.(model)
	m.screen = screenBrowser
	m.cwd = "/volume1"

	m = press(m, "?")
	maxScroll := m.helpMaxScroll()
	if maxScroll == 0 {
		t.Fatal("the keys list should overflow a 20-line window")
	}
	v := ansi.Strip(m.View())
	if !strings.Contains(v, "↓ more") || strings.Contains(v, "quit") {
		t.Errorf("top of the list should show, with a hint that more is below:\n%s", v)
	}
	if lines := strings.Count(m.View(), "\n") + 1; lines > m.height {
		t.Errorf("view is %d lines, taller than the %d-line window", lines, m.height)
	}

	m = press(m, "k")
	if m.helpScroll != 0 {
		t.Errorf("↑ at the top should stay put, scroll = %d", m.helpScroll)
	}
	for i := 0; i < maxScroll+5; i++ {
		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyDown})
		m = updated.(model)
	}
	if m.helpScroll != maxScroll {
		t.Errorf("↓ should stop at the end, scroll = %d, want %d", m.helpScroll, maxScroll)
	}
	v = ansi.Strip(m.View())
	if !strings.Contains(v, "quit") || !strings.Contains(v, "↑ more") {
		t.Errorf("bottom of the list should show, with a hint that more is above:\n%s", v)
	}
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if got := updated.(model).helpScroll; got != maxScroll-1 {
		t.Errorf("↑ should scroll back one line, scroll = %d, want %d", got, maxScroll-1)
	}

	// Reopening starts from the top again.
	m = press(m, "esc")
	m = press(m, "?")
	if m.helpScroll != 0 {
		t.Errorf("reopened popover should start at the top, scroll = %d", m.helpScroll)
	}

	// Toggles say what the key does, not their current state.
	u, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	v = ansi.Strip(u.(model).View())
	for _, want := range []string{"toggle hidden files", "toggle local pane", "toggle compare"} {
		if !strings.Contains(v, want) {
			t.Errorf("keys popover missing %q", want)
		}
	}
	if strings.Contains(v, " on ") || strings.Contains(v, " off ") {
		t.Error("toggles should not show on/off state")
	}
}

// press sends one key to the model: "esc", or a single printable rune.
func press(m model, key string) model {
	msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	if key == "esc" {
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	}
	updated, _ := m.Update(msg)
	return updated.(model)
}

// L swaps the panes so local sits on the left, and tab follows the new order;
// pressing it with the local pane closed opens it without moving focus.
func TestSwapPanes(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{{Name: "remote-only.txt", Path: "/volume1/remote-only.txt"}}
	m.startDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(m.startDir, "local-only.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	m = press(m, "L")
	if !m.localActive || !m.localLeft {
		t.Fatalf("L should open the local pane on the left (active=%v left=%v)", m.localActive, m.localLeft)
	}
	if m.focus != focusFiles {
		t.Errorf("L should leave focus on the remote list, got %v", m.focus)
	}
	order := func() (local, remote int) {
		v := ansi.Strip(m.viewBrowser())
		line := strings.Split(v, "\n")[2] // first listing row, below both headers
		return strings.Index(line, "local-only.txt"), strings.Index(line, "remote-only.txt")
	}
	if l, r := order(); l < 0 || r < 0 || l > r {
		t.Errorf("local should render left of remote (local at %d, remote at %d)", l, r)
	}
	if got := m.focusCycle(); len(got) < 2 || got[0] != focusLocal || got[1] != focusFiles {
		t.Errorf("tab order should follow the screen, local then remote; got %v", got)
	}

	m = press(m, "L")
	if m.localLeft {
		t.Error("second L should swap back")
	}
	if l, r := order(); l < 0 || r < 0 || r > l {
		t.Errorf("remote should render left of local again (local at %d, remote at %d)", l, r)
	}
	if got := m.focusCycle(); got[0] != focusFiles {
		t.Errorf("tab order should start at remote again; got %v", got)
	}
}

// shift+tab cycles pane focus in the reverse order of tab.
func TestShiftTabCyclesBackwards(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.localActive = true
	m.transfers = []*xfer{{id: 0, label: "f"}}
	m.focus = focusFiles

	back := func() {
		updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
		m = updated.(model)
	}

	// Backwards from files wraps to the transfers panel, then local, then files.
	back()
	if m.focus != focusTransfers {
		t.Fatalf("focus = %v, want transfers", m.focus)
	}
	back()
	if m.focus != focusLocal {
		t.Fatalf("focus = %v, want local", m.focus)
	}
	back()
	if m.focus != focusFiles {
		t.Fatalf("focus = %v, want files", m.focus)
	}
}

// The remote pane is headed by the connected bookmark's label rather than a
// generic "remote", and the status row only appears when it has something to
// say (a selection count or an error).
func TestRemotePaneNamedForConnection(t *testing.T) {
	m := testModel()
	m.screen = screenBrowser
	m.session = &sshx.Session{Bookmark: config.Bookmark{Host: "h", User: "me"}}
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{{Name: "file.txt", Path: "/volume1/file.txt", Size: 4096}}

	lines := strings.Split(ansi.Strip(m.viewBrowser()), "\n")
	if !strings.HasPrefix(strings.TrimSpace(lines[0]), "me@h") {
		t.Errorf("remote heading %q should name the connection", lines[0])
	}
	view := ansi.Strip(m.viewBrowser())
	if strings.Contains(view, "remote") || strings.Contains(view, "rtr — ") {
		t.Errorf("connection should only appear as the pane heading\n%s", view)
	}
	if len(lines) != m.height {
		t.Errorf("view is %d lines, want %d", len(lines), m.height)
	}
	rowsIdle := m.visibleRows()

	m.selected = map[string]bool{"/volume1/file.txt": true}
	if got := m.visibleRows(); got != rowsIdle-1 {
		t.Errorf("visibleRows = %d, want %d (status row takes a row)", got, rowsIdle-1)
	}
	lines = strings.Split(ansi.Strip(m.viewBrowser()), "\n")
	if len(lines) != m.height {
		t.Errorf("view is %d lines, want %d with a status row", len(lines), m.height)
	}
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "1 selected" {
		t.Errorf("bottom line = %q, want the status row", last)
	}

	// The split view heads its remote column the same way.
	m.localActive = true
	if v := ansi.Strip(m.viewBrowser()); !strings.Contains(strings.Split(v, "\n")[0], "me@h") {
		t.Errorf("split view remote heading should name the connection\n%s", v)
	}
}

// Long names are shortened in the middle, Finder-style, so the extension and
// any trailing version or index stay visible.
func TestTruncateMiddle(t *testing.T) {
	cases := []struct {
		in   string
		w    int
		want string
	}{
		{"short.txt", 20, "short.txt"},
		{"holiday-photos-2024-final.tar.gz", 15, "holiday….tar.gz"},
		{"abcdefghij", 5, "ab…ij"},
		{"abcdefghij", 1, "a"},
	}
	for _, c := range cases {
		if got := truncateMiddle(c.in, c.w); got != c.want {
			t.Errorf("truncateMiddle(%q, %d) = %q, want %q", c.in, c.w, got, c.want)
		}
	}
	styled := dirStyle.Render("a-very-long-directory-name/")
	got := truncateMiddle(styled, 11)
	if plain := ansi.Strip(got); plain != "a-ver…name/" {
		t.Errorf("styled truncation = %q, want %q", plain, "a-ver…name/")
	}
	if w := ansi.StringWidth(got); w != 11 {
		t.Errorf("styled truncation width = %d, want 11", w)
	}
}

// On a narrow window the transfers panel shrinks the progress bar so each row
// fits, keeping the rate and a compact ETA visible and giving the name more room
// than the minimum.
func TestTransfersPanelNarrow(t *testing.T) {
	m := testModel()
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 49, Height: 45})
	m = updated.(model)
	m.screen = screenBrowser
	m.transfers = []*xfer{
		{label: "archlinux-2026.09.01-x86_64.iso", pct: 62.4, rate: "18.20MB/s", eta: "0:00:42"},
		{label: "podcast-ep111.flac", done: true, dest: "/a/rather/long/destination/directory", bytes: 598_000_000,
			startedAt: time.Now().Add(-time.Minute), finishedAt: time.Now()},
	}
	rows := strings.Split(m.transfersView(), "\n")[1:]
	for _, r := range rows {
		if w := ansi.StringWidth(r); w > 49 {
			t.Errorf("row %q is %d wide, want <= 49", ansi.Strip(r), w)
		}
	}
	running := ansi.Strip(rows[0])
	for _, want := range []string{"62.4%", "18.20MB/s 0:42"} {
		if !strings.Contains(running, want) {
			t.Errorf("running row %q should contain %q", running, want)
		}
	}
	if nw, bw := m.xferLayout(); nw <= minXferNameW || bw != minXferBarW {
		t.Errorf("narrow layout name=%d bar=%d, want name > %d and bar %d", nw, bw, minXferNameW, minXferBarW)
	}

	// A wide window keeps the full bar and the labelled ETA.
	updated, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 45})
	m = updated.(model)
	if _, bw := m.xferLayout(); bw != m.barWidth {
		t.Errorf("wide bar = %d, want full %d", bw, m.barWidth)
	}
	if got := m.xferStats(m.transfers[0]); got != "18.20MB/s ETA 0:00:42" {
		t.Errorf("wide stats = %q", got)
	}
}

func TestCompactETA(t *testing.T) {
	for in, want := range map[string]string{
		"0:00:42": "0:42",
		"0:12:05": "12:05",
		"0:00:00": "0:00",
		"1:02:03": "1:02:03",
		"":        "",
	} {
		if got := compactETA(in); got != want {
			t.Errorf("compactETA(%q) = %q, want %q", in, got, want)
		}
	}
}

// h stacks the panes, L swaps them in that layout too, and neither changes the
// height of the view.
func TestStackPanes(t *testing.T) {
	m := testModel()
	u, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = u.(model)
	m.screen = screenBrowser
	m.cwd = "/volume1"
	m.entries = []sshx.Entry{{Name: "remote-only.txt", Path: "/volume1/remote-only.txt"}}
	m.startDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(m.startDir, "local-only.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// check asserts which line each listing starts on.
	check := func(step string, local, remote int) {
		t.Helper()
		lines := strings.Split(ansi.Strip(m.viewBrowser()), "\n")
		if len(lines) != m.height {
			t.Errorf("%s: view is %d lines, want %d", step, len(lines), m.height)
		}
		has := func(name string) int {
			return slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, name) })
		}
		if l, r := has("local-only.txt"), has("remote-only.txt"); l != local || r != remote {
			t.Errorf("%s: local on line %d, remote on line %d; want %d, %d", step, l, r, local, remote)
		}
	}

	m = press(m, "h")
	if !m.localActive || m.focus != focusFiles {
		t.Fatalf("h should open the local pane and leave focus alone (active=%v focus=%v)", m.localActive, m.focus)
	}
	if m.cwd != "/volume1" {
		t.Errorf("h should not navigate, cwd = %q", m.cwd)
	}
	check("stacked", 14, 1) // header, 11 rows, divider, header
	m = press(m, "L")
	check("stacked and swapped", 1, 14)
	if got := m.focusCycle(); got[0] != focusLocal {
		t.Errorf("tab order should start at the top pane, local; got %v", got)
	}
	m = press(m, "h")
	check("side by side, still swapped", 2, 2)
	line := strings.Split(ansi.Strip(m.viewBrowser()), "\n")[2]
	if strings.Index(line, "local-only.txt") > strings.Index(line, "remote-only.txt") {
		t.Errorf("the swap should survive unstacking: %q", line)
	}
	m = press(m, "h")
	m = press(m, "L")
	check("stacked, swapped back", 14, 1)

	m.focus = focusLocal
	dir := m.localCwd
	m = press(m, "h")
	if m.stacked || m.localCwd != dir {
		t.Errorf("h from the local pane should only unstack (stacked=%v, cwd %q)", m.stacked, m.localCwd)
	}
}

// Stacking halves each listing: the cursors stay in view, and going back to the
// taller layout refills it.
func TestStackPanesScroll(t *testing.T) {
	m := testModel()
	u, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24}) // 22 rows, 11+10 stacked
	m = u.(model)
	m.screen = screenBrowser
	m.cwd = "/d"
	m.startDir = t.TempDir()
	for i := range 20 {
		n := fmt.Sprintf("r%02d", i)
		m.entries = append(m.entries, sshx.Entry{Name: n, Path: "/d/" + n})
		if err := os.WriteFile(filepath.Join(m.startDir, fmt.Sprintf("l%02d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m = press(m, "l")
	m.localSort = sortNameAsc
	m.resortLocal()
	m.brCursor, m.localCursor = 19, 19

	for _, k := range []string{"h", "L"} {
		m = press(m, k)
		v := ansi.Strip(m.viewBrowser())
		if !strings.Contains(v, "r19") || !strings.Contains(v, "l19") {
			t.Errorf("both cursors should be in view after %s:\n%s", k, v)
		}
		if strings.Contains(v, "r00") || strings.Contains(v, "l00") {
			t.Errorf("both lists should have scrolled after %s:\n%s", k, v)
		}
	}
	for _, k := range []string{"h", "l"} { // unstack; or close the local pane
		n := press(m, k)
		if v := ansi.Strip(n.viewBrowser()); !strings.Contains(v, "r00") || !strings.Contains(v, "r19") {
			t.Errorf("the whole list fits again after %s, so all of it should show:\n%s", k, v)
		}
	}
}

// TestStackPanesNarrow covers the layout a narrow window picks by itself, and h
// overriding it.
func TestStackPanesNarrow(t *testing.T) {
	resize := func(m model, w int) model {
		u, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 24})
		return u.(model)
	}
	m := resize(testModel(), 45)
	m.screen = screenBrowser
	m.cwd = "/d"
	m.startDir = t.TempDir()
	for i := range 20 {
		n := fmt.Sprintf("r%02d", i)
		m.entries = append(m.entries, sshx.Entry{Name: n, Path: "/d/" + n})
	}
	check := func(step string, m model, stacked bool) {
		t.Helper()
		v := ansi.Strip(m.viewBrowser())
		if !m.localActive || strings.Contains(v, " │ ") == stacked {
			t.Errorf("%s: want stacked=%v, local pane open:\n%s", step, stacked, v)
		}
		if n := strings.Count(v, "\n") + 1; n != m.height {
			t.Errorf("%s: view is %d lines, want %d", step, n, m.height)
		}
	}

	check("h on a closed pane", press(m, "h"), true)

	m = press(m, "l")
	check("narrow", m, true)
	check("79 columns", resize(m, narrowWidth-1), true)
	check("80 columns", resize(m, narrowWidth), false)
	check("back to narrow", resize(resize(m, 100), 45), true)

	// Widening unstacks the panes, which makes them taller: no blank rows.
	m.brCursor = 19
	m.clampScroll()
	if v := ansi.Strip(resize(m, 100).viewBrowser()); !strings.Contains(v, "r00") || !strings.Contains(v, "r19") {
		t.Errorf("the whole list fits once unstacked, so all of it should show:\n%s", v)
	}

	// An explicit choice holds at every width.
	side := press(m, "h")
	check("h unstacks", side, false)
	check("unstacked, wide", resize(side, 100), false)
	check("unstacked, narrow again", resize(resize(side, 100), 45), false)
	stacked := press(resize(m, 100), "h")
	check("h stacks when wide", stacked, true)
	check("stacked, narrow", resize(stacked, 45), true)
	check("stacked, wide again", resize(resize(stacked, 45), 100), true)
}
