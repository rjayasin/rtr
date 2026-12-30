package ui

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
	"github.com/rjayasin/rtr/internal/util"
)

// sortMode is the remote listing order. `t` cycles the time modes, `n` the
// name modes and `s` the size modes (each press flips direction). For time and
// name, directories and files are interspersed (sorted together by the key, not
// grouped by type); directories have no listed size, so the size modes put them
// after the files.
type sortMode int

const (
	sortTimeDesc sortMode = iota // most-recently-modified first (default)
	sortTimeAsc                  // oldest-modified first
	sortNameAsc                  // A → Z
	sortNameDesc                 // Z → A
	sortSizeDesc                 // largest first
	sortSizeAsc                  // smallest first
)

func (s sortMode) String() string {
	switch s {
	case sortTimeDesc:
		return "newest"
	case sortTimeAsc:
		return "oldest"
	case sortNameDesc:
		return "name ↓"
	case sortSizeDesc:
		return "largest"
	case sortSizeAsc:
		return "smallest"
	default:
		return "name ↑"
	}
}

// sortByMode orders entries in place by the chosen key, with directories and
// files interspersed for time and name, and directories (A→Z) after the files
// for size. Name is the tie-break for the time and size modes. name, mod, size
// and isDir extract the sort keys, letting the remote and local panes share one
// impl.
func sortByMode[T any](entries []T, mode sortMode, name func(T) string, mod func(T) time.Time, size func(T) int64, isDir func(T) bool) {
	// Lowercase each name once, not at every comparison.
	type keyed struct {
		name  string
		entry T
	}
	ks := make([]keyed, len(entries))
	for i, e := range entries {
		ks[i] = keyed{strings.ToLower(name(e)), e}
	}
	slices.SortStableFunc(ks, func(x, y keyed) int {
		a, b := x.entry, y.entry
		byName := strings.Compare(x.name, y.name)
		switch mode {
		case sortSizeDesc, sortSizeAsc:
			if isDir(a) != isDir(b) { // files first, in either direction
				if isDir(b) {
					return -1
				}
				return 1
			}
			if isDir(a) {
				return byName
			}
			c := cmp.Compare(size(a), size(b)) // smallest first
			if mode == sortSizeDesc {
				c = -c
			}
			return cmp.Or(c, byName)
		case sortTimeDesc:
			return cmp.Or(mod(b).Compare(mod(a)), byName) // newest first
		case sortTimeAsc:
			return cmp.Or(mod(a).Compare(mod(b)), byName) // oldest first
		case sortNameDesc:
			return -byName
		default: // sortNameAsc
			return byName
		}
	})
	for i, k := range ks {
		entries[i] = k.entry
	}
}

// sortEntries orders a remote listing in place by the chosen key.
func sortEntries(entries []sshx.Entry, mode sortMode) {
	sortByMode(entries, mode,
		func(e sshx.Entry) string { return e.Name },
		func(e sshx.Entry) time.Time { return e.ModTime },
		func(e sshx.Entry) int64 { return e.Size },
		func(e sshx.Entry) bool { return e.IsDir })
}

// filterByName drops dot files (unless showHidden) and narrows to a
// case-insensitive substring query, shared by both panes.
func filterByName[T any](entries []T, name func(T) string, showHidden bool, query string) []T {
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]T, 0, len(entries))
	for _, e := range entries {
		n := name(e)
		if !showHidden && strings.HasPrefix(n, ".") {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(n), q) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// focusArea selects which pane the arrow keys scroll.
type focusArea int

const (
	focusFiles     focusArea = iota // remote file list
	focusLocal                      // local file pane
	focusTransfers                  // background transfers panel
)

func (m model) updateBrowser(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.destActive {
		return m.updateDestPopover(msg)
	}
	if m.searchActive {
		return m.updateSearch(msg)
	}
	if m.localSearchActive {
		return m.updateLocalSearch(msg)
	}
	if key, ok := msg.(tea.KeyMsg); ok {
		if m.focus == focusLocal {
			return m.updateLocalFocus(key)
		}
		return m.updateFileFocus(key)
	}
	return m, nil
}

// updateFileFocus handles keys while the file list has scroll focus. Quit and
// the transfers panel (tab toggle) are handled globally in handleGlobalKey.
func (m model) updateFileFocus(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc":
		// esc unwinds the browser one state at a time: a live filter first, then
		// the selection, and only then the disconnect prompt.
		if m.searchInput.Value() != "" {
			m.clearSearch()
			return m, nil
		}
		if len(m.selected) > 0 {
			m.selected = map[string]bool{}
			return m, nil
		}
		// Confirm before leaving the browser. Downloads keep running either way
		// (they show on the bookmarks screen and resume on the next launch).
		m.confirmDisconnect = true
		m.confirmChoice = 1 // default to No
		return m, nil
	case "/":
		// Open the search field, keeping any existing query so it can be edited.
		m.searchActive = true
		m.searchInput.Focus()
		m.searchInput.CursorEnd()
		return m, textinput.Blink
	case "up", "k":
		if m.brCursor > 0 {
			m.brCursor--
		}
	case "down", "j":
		if m.brCursor < len(m.displayedEntries())-1 {
			m.brCursor++
		}
	case "right":
		if e, ok := m.current(); ok && e.IsDir {
			cmd := m.navigate(e.Path)
			return m, cmd
		}
		// On a file, → toggles selection for convenience.
		if e, ok := m.current(); ok {
			toggle(m.selected, e.Path)
		}
	case "left", "backspace":
		parent := path.Dir(m.cwd)
		if parent != m.cwd {
			cmd := m.navigate(parent)
			return m, cmd
		}
	case "x", " ":
		if e, ok := m.current(); ok {
			toggle(m.selected, e.Path)
		}
	case "a":
		for _, e := range m.filteredEntries() {
			m.selected[e.Path] = true
		}
	case "c":
		m.selected = map[string]bool{}
	case "t":
		// Sort by modification time; pressing t again flips newest/oldest.
		if m.sortMode == sortTimeDesc {
			m.sortMode = sortTimeAsc
		} else {
			m.sortMode = sortTimeDesc
		}
		m.resort()
	case "n":
		// Sort by name; pressing n again flips A→Z / Z→A.
		if m.sortMode == sortNameAsc {
			m.sortMode = sortNameDesc
		} else {
			m.sortMode = sortNameAsc
		}
		m.resort()
	case "s":
		// Sort by size; pressing s again flips largest/smallest.
		if m.sortMode == sortSizeDesc {
			m.sortMode = sortSizeAsc
		} else {
			m.sortMode = sortSizeDesc
		}
		m.resort()
	case ".":
		// Toggle dot-file visibility (shared with the local pane); start from the
		// top since the visible set changes.
		m.showHidden = !m.showHidden
		m.brCursor, m.brOffset = 0, 0
	case "r":
		return m, refreshCmd(m.session, m.cwd)
	case "enter":
		// Enter always opens the download prompt for the selection (or, if
		// nothing is checked, the entry under the cursor — file or directory).
		// Use → to navigate into a directory instead.
		sources := m.selectionOrCurrent()
		if len(sources) == 0 {
			return m, nil
		}
		m.pendingSources = sources
		var sizeCalc tea.Cmd
		if m.session != nil {
			sizeCalc = m.measure(sources, m.session.PathSize)
		}
		m.destInput.SetValue(m.defaultDest())
		m.destInput.Focus()
		m.destInput.CursorEnd()
		m.destActive = true
		m.err = nil
		return m, sizeCalc
	}
	m.clampScroll()
	return m, nil
}

// updateTransferFocus handles keys while the transfers panel has scroll focus.
func (m model) updateTransferFocus(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc":
		m.focus = focusFiles
	case "up", "k":
		if m.xferCursor > 0 {
			m.xferCursor--
		}
	case "down", "j":
		if m.xferCursor < len(m.transfers)-1 {
			m.xferCursor++
		}
	case "c":
		// Cancel the highlighted transfer if it is still running, then arm a
		// timer to remove the cancelled row from the panel after a short linger.
		// Marking it cancelled before the process death is observed also stops
		// the re-attach path from respawning it.
		x := m.transfers[m.xferCursor]
		if !x.done && !x.cancelled {
			x.stop()
			x.cancelled = true
			m.persistTransfers()
			return m, dropXferCmd(x.id)
		}
	case "r":
		if m.canRetry() {
			cmd := m.retry(m.transfers[m.xferCursor])
			return m, cmd
		}
	case "x":
		m.clearFinished()
		m.clampXferCursor()
		if len(m.transfers) == 0 {
			m.focus = focusFiles
		}
	}
	return m, nil
}

func (m *model) clampXferCursor() {
	if m.xferCursor >= len(m.transfers) {
		m.xferCursor = len(m.transfers) - 1
	}
	if m.xferCursor < 0 {
		m.xferCursor = 0
	}
}

// updateDestPopover drives the local-destination popover. Enter queues a
// background transfer and returns to browsing; esc dismisses the popover.
func (m model) updateDestPopover(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		var cmd tea.Cmd
		m.destInput, cmd = m.destInput.Update(msg)
		return m, cmd
	}
	switch key.String() {
	case "esc":
		m.stopMeasuring()
		m.destActive = false
		m.destUpload = false
		m.destInput.Blur()
		m.err = nil
		return m, nil
	case "enter":
		if m.destUpload {
			return m.startUpload()
		}
		dest := util.ExpandHome(strings.TrimSpace(m.destInput.Value()))
		if dest == "" {
			m.err = fmt.Errorf("destination is required")
			return m, nil
		}
		// Absolute, so rsync can't read "a:b" as a host or "-x" as an option, and
		// a resume from another directory still lands in the same place.
		dest, err := filepath.Abs(dest)
		if err != nil {
			m.err = err
			return m, nil
		}
		if err := os.MkdirAll(dest, 0o755); err != nil {
			m.err = fmt.Errorf("create dest: %w", err)
			return m, nil
		}
		id := m.nextXfer
		m.nextXfer++
		job := transfer.Job{
			Bookmark:  m.session.Bookmark,
			Sources:   m.pendingSources,
			LocalDest: dest,
			Cfg:       m.cfg.Rsync,
		}
		remove := cleanupTargets(dest, m.pendingSources)
		key := newXferKey()
		logPath := filepath.Join(m.xferLogDir, key+".log")
		m.transfers = append(m.transfers, &xfer{
			id:            id,
			key:           key,
			label:         transferLabel(m.pendingSources),
			dest:          dest,
			bookmark:      m.session.Bookmark,
			sources:       m.pendingSources,
			logPath:       logPath,
			cleanupRemove: remove,
			// Seed the sub-percent interpolation with the size the popover
			// already walked, so the bar moves before rsync's first whole
			// percent lands.
			bytesPerPct: m.sizeScale(),
		})
		m.stopMeasuring()
		m.destActive = false
		m.destInput.Blur()
		m.selected = map[string]bool{} // ready for the next selection
		m.err = nil
		m.persistTransfers()
		return m, startCmd(id, job, logPath)
	}
	var cmd tea.Cmd
	m.destInput, cmd = m.destInput.Update(msg)
	return m, cmd
}

// startUpload queues a background upload from the destination popover: it
// ensures the remote destination directory exists, then mirrors startCmd the way
// the download path does. The remote dest is resolved on the host (~ is the remote
// home), never against the local machine.
func (m model) startUpload() (tea.Model, tea.Cmd) {
	dest := strings.TrimSpace(m.destInput.Value())
	if dest == "" {
		m.err = fmt.Errorf("destination is required")
		return m, nil
	}
	dest = m.session.Resolve(dest)
	if err := m.session.MkdirAll(dest); err != nil {
		m.err = fmt.Errorf("create remote dest: %w", err)
		return m, nil
	}
	id := m.nextXfer
	m.nextXfer++
	job := transfer.Job{
		Bookmark:   m.session.Bookmark,
		Sources:    m.pendingSources,
		RemoteDest: dest,
		Upload:     true,
		Cfg:        m.cfg.Rsync,
	}
	// Record which remote paths to delete if the upload is cancelled — only those
	// that do not already exist, checked now while the session is known-good.
	remove := remoteCleanupTargets(m.session, dest, m.pendingSources)
	key := newXferKey()
	logPath := filepath.Join(m.xferLogDir, key+".log")
	m.transfers = append(m.transfers, &xfer{
		id:            id,
		key:           key,
		label:         transferLabel(m.pendingSources),
		dest:          dest,
		upload:        true,
		bookmark:      m.session.Bookmark,
		sources:       m.pendingSources,
		logPath:       logPath,
		cleanupRemove: remove,
		// Seed the sub-percent interpolation with the size the popover already
		// walked, so the bar moves before rsync's first whole percent lands.
		bytesPerPct: m.sizeScale(),
	})
	m.stopMeasuring()
	m.destActive = false
	m.destUpload = false
	m.destInput.Blur()
	m.localSelected = map[string]bool{} // ready for the next selection
	m.err = nil
	m.persistTransfers()
	return m, startCmd(id, job, logPath)
}

// updateSearch drives the browser search field. Typing filters the listing
// live; enter accepts the filter and returns to list navigation; esc cancels
// the search and clears the filter.
func (m model) updateSearch(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(msg)
		return m, cmd
	}
	switch key.String() {
	case "esc":
		m.clearSearch()
		return m, nil
	case "enter":
		// Keep the filter applied but hand keys back to the list.
		m.searchActive = false
		m.searchInput.Blur()
		m.brCursor, m.brOffset = 0, 0
		return m, nil
	}
	var cmd tea.Cmd
	m.searchInput, cmd = m.searchInput.Update(msg)
	// The match set may have changed; restart from the top of the results.
	m.brCursor, m.brOffset = 0, 0
	return m, cmd
}

// clearSearch dismisses the search field and removes any active filter.
func (m *model) clearSearch() {
	m.searchActive = false
	m.searchInput.Blur()
	m.searchInput.SetValue("")
	m.brCursor, m.brOffset = 0, 0
}

// filteredEntries returns the entries to display: dot files are dropped unless
// showHidden is on, and the remainder is narrowed to the current search query
// (case-insensitive substring on the name).
func (m model) filteredEntries() []sshx.Entry {
	return filterByName(m.entries, func(e sshx.Entry) string { return e.Name }, m.showHidden, m.searchInput.Value())
}

// transferLabel names a queued download for the panel.
func transferLabel(sources []string) string {
	if len(sources) == 1 {
		return path.Base(sources[0])
	}
	return fmt.Sprintf("%d items", len(sources))
}

// toggle flips whether p is checked.
func toggle(selected map[string]bool, p string) {
	if selected[p] {
		delete(selected, p)
	} else {
		selected[p] = true
	}
}

// resort re-orders the current listing for the active sort mode and returns the
// cursor to the top.
func (m *model) resort() {
	sortEntries(m.entries, m.sortMode)
	m.brCursor, m.brOffset = 0, 0
}

func (m model) current() (e entryRef, ok bool) {
	es := m.displayedEntries()
	if m.brCursor < 0 || m.brCursor >= len(es) {
		return entryRef{}, false
	}
	en := es[m.brCursor]
	return entryRef{Name: en.Name, Path: en.Path, IsDir: en.IsDir, Size: en.Size}, true
}

// entryRef is a lightweight view of an sshx.Entry used by browser helpers.
type entryRef struct {
	Name  string
	Path  string
	IsDir bool
	Size  int64
}

// selectionOrCurrent returns checked paths, or the cursor's path if none checked.
func (m model) selectionOrCurrent() []string {
	paths := make([]string, len(m.entries))
	for i, e := range m.entries {
		paths[i] = e.Path
	}
	out := checkedPaths(paths, m.selected)
	if len(out) == 0 {
		if e, ok := m.current(); ok {
			out = append(out, e.Path)
		}
	}
	return out
}

// checkedPaths returns every selected path: first those in the open listing, in
// its order, then what was checked in other directories.
func checkedPaths(listing []string, selected map[string]bool) []string {
	var out []string
	listed := map[string]bool{}
	for _, p := range listing {
		listed[p] = true
		if selected[p] {
			out = append(out, p)
		}
	}
	var elsewhere []string
	for p := range selected {
		if !listed[p] {
			elsewhere = append(elsewhere, p)
		}
	}
	sort.Strings(elsewhere)
	return append(out, elsewhere...)
}

// refreshEntries replaces the listing of the current directory in place. The
// search field, filter and scroll position are kept, and the cursor stays on
// the same entry, since this can happen in the background while the user types.
func (m *model) refreshEntries(entries []sshx.Entry) {
	cur, ok := m.current()
	m.entries = entries
	sortEntries(m.entries, m.sortMode)
	m.pruneSelection()
	shown := m.displayedEntries()
	if ok {
		for i, e := range shown {
			if e.Path == cur.Path {
				m.brCursor = i
				break
			}
		}
	}
	m.brCursor = clamp(m.brCursor, 0, max(len(shown)-1, 0))
	m.clampScroll()
	m.err = nil
}

// pruneSelection unchecks entries of the current directory that a new listing
// shows are gone.
func (m *model) pruneSelection() {
	listed := make(map[string]bool, len(m.entries))
	for _, e := range m.entries {
		listed[e.Path] = true
	}
	for p := range m.selected {
		if path.Dir(p) == m.cwd && !listed[p] {
			delete(m.selected, p)
		}
	}
}

func (m *model) closeSession() {
	if m.session != nil {
		m.session.Close()
		m.session = nil
	}
	m.lost = false
	m.selected = map[string]bool{}
}

// clampScroll keeps the cursor within the visible window.
func (m *model) clampScroll() {
	rows, _ := m.paneRows()
	if m.brCursor < m.brOffset {
		m.brOffset = m.brCursor
	}
	if m.brCursor >= m.brOffset+rows {
		m.brOffset = m.brCursor - rows + 1
	}
}

// refitPanes adjusts both scroll offsets after the panes change height: the
// cursors stay in view, and a pane that grew shows more entries, not blank rows.
func (m *model) refitPanes() {
	remote, local := m.paneRows()
	m.brOffset = min(m.brOffset, max(len(m.displayedEntries())-remote, 0))
	m.localOffset = min(m.localOffset, max(len(m.displayedLocalEntries())-local, 0))
	m.clampScroll()
	m.clampLocalScroll()
}

// paneRows is how many listing rows the remote and local panes each show. Side
// by side both get visibleRows; stacked they share the same body height, less
// the second header and the divider, with any odd row going to the top pane.
func (m model) paneRows() (remote, local int) {
	rows := m.visibleRows()
	if !m.localActive || !m.stacked {
		return rows, rows
	}
	rows-- // the body is rows+2 lines; two headers and a divider take three
	top, bottom := rows-rows/2, rows/2
	if m.localLeft {
		return bottom, top
	}
	return top, bottom
}

// visibleRows is how many listing rows fit in a pane of the body's full height.
func (m model) visibleRows() int {
	// chrome: breadcrumb + blank = 2 lines, plus the status row when it has
	// something to say. When there are transfers, add the divider plus the panel.
	chrome := 2
	if m.statusText() != "" {
		chrome++
	}
	if len(m.transfers) > 0 {
		chrome += 1 + m.transfersHeight() // divider + panel
	}
	if m.searchActive || m.localSearchActive {
		chrome++ // the active search field sits at the bottom
	}
	r := m.height - chrome
	if r < 3 {
		r = 3
	}
	return r
}

// listLines renders exactly rows lines of the directory listing (padded with
// blanks), so the status/panel/footer stay pinned to the bottom of the window.
// width is the pane the listing occupies, which the size column is flushed to.
func (m model) listLines(rows, width int, common map[string]bool) []string {
	entries := m.displayedEntriesWith(common)
	out := make([]string, 0, rows)
	if len(entries) == 0 {
		if m.searchInput.Value() != "" {
			out = append(out, dimStyle.Render("(no matches)"))
		} else {
			out = append(out, dimStyle.Render("(empty directory)"))
		}
	}
	end := m.brOffset + rows
	if end > len(entries) {
		end = len(entries)
	}
	// The selection column only earns its four columns once something is
	// selected; until then the names start where the checkboxes would.
	checks := len(m.selected) > 0
	for i := m.brOffset; i < end; i++ {
		e := entries[i]
		cursorRow := i == m.brCursor && m.focus == focusFiles
		prefix := "  "
		if cursorRow {
			prefix = cursorStyle.Render("➤ ")
		}
		if checks {
			prefix += checkCell(m.selected[e.Path], e.IsDir, cursorRow)
		}
		out = append(out, listRow(width, prefix,
			nameCell(e.Name, e.IsDir, common[e.Name], cursorRow),
			sizeCell(e.IsDir, common[e.Name], e.Size, cursorRow)))
	}
	for len(out) < rows {
		out = append(out, "")
	}
	return out[:rows]
}

// checkCell renders a listing row's checkbox.
func checkCell(checked, isDir, cursorRow bool) string {
	check := "[ ]"
	if checked {
		check = "[x]"
	}
	switch {
	case cursorRow:
		check = cursorCellStyle(isDir).Render(check)
	case checked:
		check = selectedStyle.Render(check)
	}
	return check + " "
}

func (m model) viewBrowser() string {
	var lines []string

	// The status row comes and goes (see statusText), which changes how many
	// listing rows fit; re-clamp this frame's copy so the cursor stays in view.
	m.clampScroll()
	m.clampLocalScroll()

	// Compute the comparison common-name set once per frame and thread it through
	// the listing helpers, rather than rebuilding it in each of them.
	common := m.frameCommon()

	var body []string
	if m.localActive {
		body = m.browserPanes(common)
	} else {
		breadcrumb := m.sectionLabel(focusFiles, m.remoteName()) + dimStyle.Render(" "+util.Printable(m.cwd)) + searchSuffix(m.searchActive, m.searchInput.Value())
		body = append([]string{breadcrumb, ""}, m.listLines(m.visibleRows(), max(m.width, 1), common)...)
	}
	if m.destActive {
		body = overlayCenter(body, m.destPopover(), max(m.width, 1))
	}
	lines = append(lines, body...)

	if status := m.statusText(); status != "" {
		lines = append(lines, ansi.Truncate(dimStyle.Render(status), max(m.width, 1), "…"))
	}

	if panel := m.transfersView(); panel != "" {
		lines = append(lines, dividerLine(m.width)) // separate files from transfers
		lines = append(lines, strings.Split(panel, "\n")...)
	}
	// The active search field (remote or local — only one can be typing at a
	// time) sits at the bottom. Accepted-but-inactive filters are shown as a
	// suffix on each pane's breadcrumb instead.
	if m.searchActive {
		lines = append(lines, m.searchInput.View())
	} else if m.localSearchActive {
		lines = append(lines, m.localSearchInput.View())
	}
	return strings.Join(lines, "\n")
}

// remoteName heads the remote pane: the connected bookmark's label (its name,
// or user@host), falling back to "remote" before a session exists.
func (m model) remoteName() string {
	if m.session != nil {
		return util.Printable(m.session.Bookmark.Label())
	}
	return "remote"
}

// statusText is the browser's status row: the selection count, or an error or
// the state of the connection (which take precedence). Empty means the row is omitted and the listing
// gets it back.
func (m model) statusText() string {
	if m.connecting {
		return m.spinner.View() + " " + util.Printable(m.status)
	}
	if m.lost && !m.destActive {
		s := errStyle.Render("connection lost") + " press r to reconnect"
		if m.err != nil {
			s += " (" + util.Printable(m.err.Error()) + ")"
		}
		return s
	}
	if m.err != nil && !m.destActive {
		return errStyle.Render("error: ") + util.Printable(m.err.Error())
	}
	var parts []string
	if n := len(m.selected); n > 0 {
		parts = append(parts, fmt.Sprintf("%d selected", n))
	}
	if n := len(m.localSelected); n > 0 {
		parts = append(parts, fmt.Sprintf("%d selected to upload", n))
	}
	return strings.Join(parts, " • ")
}

// searchSuffix renders an accepted (non-active) filter as a breadcrumb suffix,
// e.g. "  /report". While the field is actively being typed, it shows above the
// footer instead, so nothing is appended here.
func searchSuffix(active bool, query string) string {
	if !active && query != "" {
		return dimStyle.Render("  /" + query)
	}
	return ""
}

func dividerLine(w int) string {
	if w < 1 {
		w = 1
	}
	return dimStyle.Render(strings.Repeat("─", w))
}
