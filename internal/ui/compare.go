package ui

import (
	"fmt"

	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/util"
)

// commonNames returns the set of entry names present in BOTH the remote and the
// local listing of the currently-open directories. Comparison mode uses it to
// dim and sink files that exist in both places. Matching is by name only (a name
// in both panes is "common", regardless of type). Empty unless the local pane is open.
func (m model) commonNames() map[string]bool {
	if !m.localActive {
		return nil
	}
	remote := make(map[string]bool, len(m.entries))
	for _, e := range m.entries {
		remote[e.Name] = true
	}
	common := make(map[string]bool)
	for _, e := range m.localEntries {
		if remote[e.name] {
			common[e.name] = true
		}
	}
	return common
}

// partitionCommon stably reorders entries so unique items keep their (sorted)
// position at the top and common items sink to the bottom — preserving the sort
// order within each group.
func partitionCommon[T any](entries []T, name func(T) string, common map[string]bool) []T {
	if len(common) == 0 {
		return entries
	}
	uniq := make([]T, 0, len(entries))
	var both []T
	for _, e := range entries {
		if common[name(e)] {
			both = append(both, e)
		} else {
			uniq = append(uniq, e)
		}
	}
	return append(uniq, both...)
}

// comparing reports whether comparison ordering/dimming is in effect.
func (m model) comparing() bool { return m.compareMode && m.localActive }

// frameCommon returns the set of names present in both panes when comparison
// ordering is active, or nil otherwise. A render computes it once and threads it
// through the helpers below, so the maps aren't rebuilt several times per frame.
func (m model) frameCommon() map[string]bool {
	if !m.comparing() {
		return nil
	}
	return m.commonNames()
}

// displayedEntries is the remote listing as shown: filtered by search, and in
// comparison mode reordered so files present in both panes sink to the bottom.
func (m model) displayedEntries() []sshx.Entry {
	return m.displayedEntriesWith(m.frameCommon())
}

// displayedEntriesWith is displayedEntries given a precomputed common-name set.
func (m model) displayedEntriesWith(common map[string]bool) []sshx.Entry {
	es := m.filteredEntries()
	if m.comparing() {
		es = partitionCommon(es, func(e sshx.Entry) string { return e.Name }, common)
	}
	return es
}

// displayedLocalEntries is the local listing as shown (filter + comparison order).
func (m model) displayedLocalEntries() []localEntry {
	return m.displayedLocalEntriesWith(m.frameCommon())
}

// displayedLocalEntriesWith is displayedLocalEntries given a precomputed set.
func (m model) displayedLocalEntriesWith(common map[string]bool) []localEntry {
	es := m.filteredLocalEntries()
	if m.comparing() {
		es = partitionCommon(es, func(e localEntry) string { return e.name }, common)
	}
	return es
}

// nameCell renders a listing entry's name: a trailing slash for directories,
// colored for directories and muted (darker) when common to both panes in
// comparison mode. The cursor row overrides all of that with the bright style.
func nameCell(name string, isDir, common, cursor bool) string {
	name = util.Printable(name)
	if isDir {
		name += "/"
	}
	switch {
	case cursor:
		return cursorCellStyle(isDir).Render(name)
	case common:
		return mutedStyle.Render(name)
	case isDir:
		return dirStyle.Render(name)
	default:
		return name
	}
}

// sizeCell renders the right-aligned size column: blank for directories, muted
// for common files in comparison mode, dim otherwise. The cursor row is bright.
func sizeCell(isDir, common bool, size int64, cursor bool) string {
	if isDir {
		return fmt.Sprintf("%8s", "")
	}
	s := fmt.Sprintf("%8s", util.HumanBytes(size))
	switch {
	case cursor:
		return cursorFileStyle.Render(s) // size only shows for files
	case common:
		return mutedStyle.Render(s)
	default:
		return dimStyle.Render(s)
	}
}
