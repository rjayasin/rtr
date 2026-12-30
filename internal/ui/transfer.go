package ui

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
	"github.com/rjayasin/rtr/internal/util"
)

// xfer is the live state of one background transfer, shown in the bottom panel.
// The rsync process is detached (it survives rtr quitting), so alongside the
// live handle it carries the identity persisted for re-attach on relaunch.
type xfer struct {
	id         int
	key        string          // persistent ID; stable across restarts, names the log file
	label      string          // file name, or "N items"
	dest       string          // local dir for a download, remote dir for an upload
	upload     bool            // direction: false = download (remote→local), true = upload
	bookmark   config.Bookmark // for persistence / auto-resume
	sources    []string        // source paths (remote for download, local for upload)
	pid        int             // detached rsync pid, once started (journaled for re-attach)
	logPath    string          // rsync output log, tailed for progress
	startedAt  time.Time
	finishedAt time.Time // set when the transfer ends; drives the completed-line stats
	pct        float64   // 0..100, interpolated between rsync's whole-percent samples
	rate       string
	eta        string
	bytes      int64  // total bytes transferred, from the latest progress sample
	last       string // last raw output line, used for error context
	problem    string // first error rsync itself reported
	problems   int    // how many it reported
	other      string // last output line that isn't rsync's closing summary, e.g. from ssh
	done       bool
	cancelled  bool // user-cancelled (shown distinctly from a real error)
	respawned  bool // one-shot guard: a re-attached process that died was respawned
	err        error
	handle     *transfer.Handle

	// Sub-percent interpolation state (see applyProgress): the last whole
	// percent rsync reported, the byte count it was first seen at, and the
	// running estimate of how many bytes one percent of this transfer is.
	wholePct    float64
	pctBytes    int64
	bytesPerPct float64

	// top-level destination entries this job newly created, deleted only when
	// the user cancels.
	cleanupRemove []string
}

// newXferKey mints a persistent transfer ID; it names the log file and links
// journal entries to processes across rtr restarts.
func newXferKey() string {
	return fmt.Sprintf("%d-%04x", time.Now().UnixNano(), rand.IntN(1<<16))
}

// stop ends the detached rsync process group, if one is known. It covers both
// a live handle and the pre-startedMsg window where only the pid (from a
// previous run's journal) is known.
func (x *xfer) stop() {
	if x.handle != nil {
		x.handle.Stop()
		return
	}
	if x.pid > 0 {
		(&transfer.Handle{PID: x.pid}).Stop()
	}
}

// job builds the rsync job for this transfer.
func (x *xfer) job(rc config.RsyncConfig) transfer.Job {
	if x.upload {
		return transfer.Job{Bookmark: x.bookmark, Sources: x.sources, RemoteDest: x.dest, Upload: true, Cfg: rc}
	}
	return transfer.Job{Bookmark: x.bookmark, Sources: x.sources, LocalDest: x.dest, Cfg: rc}
}

// activeTransfers counts transfers that are still running (not done/cancelled).
func (m model) activeTransfers() int {
	n := 0
	for _, x := range m.transfers {
		if !x.done && !x.cancelled {
			n++
		}
	}
	return n
}

// persistTransfers writes the still-running transfers to the resume file so
// rtr can re-attach to (or, if the process died, restart) them on the next
// launch. Transfers of other open rtr windows are left alone.
func (m model) persistTransfers() {
	var pend []config.PendingTransfer
	for _, x := range m.transfers {
		if x.done || x.cancelled {
			continue
		}
		pend = append(pend, config.PendingTransfer{
			ID:            x.key,
			Bookmark:      x.bookmark,
			Sources:       x.sources,
			Dest:          x.dest,
			Upload:        x.upload,
			PID:           x.pid,
			LogPath:       x.logPath,
			StartedAt:     x.startedAt,
			CleanupRemove: x.cleanupRemove,
		})
	}
	_ = m.window.Sync(m.transfersPath, pend)
}

func (m model) findXfer(id int) *xfer {
	for _, x := range m.transfers {
		if x.id == id {
			return x
		}
	}
	return nil
}

// dropXfer removes the transfer with the given id from the panel, leaving the
// rest in place. Used by the cancelled-transfer linger timer.
func (m *model) dropXfer(id int) {
	kept := m.transfers[:0]
	for _, x := range m.transfers {
		if x.id != id {
			kept = append(kept, x)
		}
	}
	m.transfers = kept
}

// clearFinished drops completed transfers, leaving running ones. A cancelled
// transfer stays until its process is seen to exit, since that is when its
// partial files are cleaned up.
func (m *model) clearFinished() {
	kept := m.transfers[:0]
	for _, x := range m.transfers {
		if !x.done {
			kept = append(kept, x)
		}
	}
	m.transfers = kept
}

// handleEvent applies a transfer event to the matching background download and,
// unless it has finished, re-arms the wait command for that download.
func (m model) handleEvent(id int, ev transfer.Event) (tea.Model, tea.Cmd) {
	x := m.findXfer(id)
	if x == nil {
		return m, nil // transfer was cleared; drop the event
	}
	switch {
	case ev.Done:
		// A re-attached process (from a previous rtr run) that ends is not our
		// child, so its exit status is unknown. Unless the user cancelled it,
		// respawn once with --partial: a transfer that had already finished
		// verifies quickly and exits 0, an interrupted one resumes — and the
		// respawn is our child, so its exit status is real. respawned guards
		// against a loop.
		if errors.Is(ev.Err, transfer.ErrExitUnknown) && !x.cancelled && !x.respawned {
			x.respawned = true
			x.handle = nil
			x.pid = 0
			x.last = "resuming…"
			m.persistTransfers()
			return m, startCmd(x.id, x.job(m.cfg.Rsync), x.logPath)
		}
		x.done = true
		x.finishedAt = time.Now()
		if _, at, ok := transfer.ExitStatus(x.logPath); ok {
			x.finishedAt = at // may have ended while rtr was closed
		}
		x.err = ev.Err
		if ev.Err == nil {
			x.pct = 100
		}
		x.handle = nil
		if x.logPath != "" {
			// Neither file has any further use once the transfer ends.
			os.Remove(x.logPath)
			os.Remove(transfer.ExitPath(x.logPath))
		}
		// The process has now exited, so it is safe to remove the partial files it
		// left behind. A download's partials are local and cleaned immediately; an
		// upload's are remote and cleaned in the background over SFTP.
		var cleanup tea.Cmd
		if x.cancelled {
			if x.upload {
				cleanup = m.remoteCleanupCmd(x)
			} else {
				cleanupPartial(x)
			}
		}
		m.persistTransfers() // drop the finished transfer from the resume file
		// If the pane showing the directory this transfer wrote to is open,
		// refresh it so the newly-arrived files appear: the local pane for a
		// download, the remote listing for an upload.
		if x.upload {
			if x.err == nil && m.session != nil && path.Clean(x.dest) == path.Clean(m.cwd) {
				return m, refreshCmd(m.session, m.cwd)
			}
			return m, cleanup
		}
		if m.localActive && filepath.Clean(x.dest) == filepath.Clean(m.localCwd) {
			m.reloadLocal()
		}
		return m, cleanup
	case ev.Progress != nil:
		x.applyProgress(*ev.Progress)
		return m, rearmCmd(id, x)
	default:
		if ev.Line != "" {
			x.last = ev.Line
			x.noteProblem(ev.Line)
		}
		return m, rearmCmd(id, x)
	}
}

// rsyncProblem matches an error naming its cause, such as
// `rsync: [sender] link_stat "/a" failed: No such file or directory (2)`.
var rsyncProblem = regexp.MustCompile(`^rsync: (?:\[[^\]]*\] )?(.+)`)

// noteProblem keeps the output lines that say why a transfer failed. rsync's
// last line only sums up the kind of failure.
func (x *xfer) noteProblem(line string) {
	switch {
	case strings.HasPrefix(line, "rsync error:"), strings.HasPrefix(line, "rsync warning:"),
		strings.Contains(line, "connection unexpectedly closed"),
		strings.HasSuffix(line, "write error: Broken pipe (32)"): // follows from the real one
	case rsyncProblem.MatchString(line):
		if x.problems++; x.problems == 1 {
			x.problem = rsyncProblem.FindStringSubmatch(line)[1]
		}
	default:
		x.other = line
	}
}

// failure says why the transfer failed, in at most w columns.
func (x *xfer) failure(w int) string {
	more := ""
	if x.problems > 1 {
		more = fmt.Sprintf(" (+%d more)", x.problems-1)
	}
	text := cmp.Or(x.problem, x.other, x.last, x.err.Error())
	// The cause is usually at the end, after a path.
	return truncateMiddle(util.Printable(text), max(w-len(more), 1)) + more
}

// canRetry reports whether the highlighted transfer has failed.
func (m model) canRetry() bool {
	if m.focus != focusTransfers || m.xferCursor >= len(m.transfers) {
		return false
	}
	x := m.transfers[m.xferCursor]
	return x.done && x.err != nil && !x.cancelled
}

// retry starts a failed transfer again. rsync skips what already arrived and
// resumes from its partial file.
func (m *model) retry(x *xfer) tea.Cmd {
	x.done, x.err, x.handle, x.pid = false, nil, nil, 0
	x.last, x.problem, x.other, x.problems = "", "", "", 0
	x.startedAt, x.finishedAt = time.Time{}, time.Time{}
	x.pct, x.bytes, x.rate, x.eta = 0, 0, "", ""
	x.wholePct, x.pctBytes = 0, 0
	m.persistTransfers()
	return startCmd(x.id, x.job(m.cfg.Rsync), x.logPath)
}

// sizeScale converts the destination popover's measured source size into a
// bytes-per-percent seed for a transfer about to start. It is zero when the
// size is unknown (the walk is still running, or nothing was measured), in
// which case interpolation simply waits for rsync's own numbers.
func (m model) sizeScale() float64 {
	if m.sizeLoading || m.pendingSize <= 0 {
		return 0
	}
	return float64(m.pendingSize) / 100
}

// applyProgress folds one rsync sample into the transfer's live state.
//
// rsync's --info=progress2 reports whole percents only, so the bar would step in
// 1% jumps (and, on a bar narrower than 100 cells, in even coarser visual
// jumps). The byte counter printed alongside is much finer, so the displayed
// percentage is interpolated inside the current whole-percent bracket: bytes
// divided by percent is an estimate of the transfer's size per percent, and the
// bytes accumulated since this percent began say how far into it we are. The
// interpolation is clamped below the next whole percent, so it can only ever
// refine what rsync reported, never contradict it or run backwards within a
// bracket.
func (x *xfer) applyProgress(p transfer.Progress) {
	x.rate = p.Rate
	x.eta = p.ETA
	x.bytes = p.Bytes

	// A new bracket — or a restart, where a resumed transfer's byte count drops
	// back — re-anchors the interpolation and re-estimates the scale.
	if p.Percent != x.wholePct || p.Bytes < x.pctBytes {
		x.wholePct, x.pctBytes = p.Percent, p.Bytes
		if p.Percent > 0 && p.Bytes > 0 {
			x.bytesPerPct = float64(p.Bytes) / p.Percent
		}
	}
	x.pct = p.Percent
	if x.bytesPerPct > 0 && p.Bytes > x.pctBytes {
		x.pct += math.Min(float64(p.Bytes-x.pctBytes)/x.bytesPerPct, 0.99)
	}
}

// rearmCmd re-arms the event wait for a still-running transfer. A nil handle
// (a transfer between processes, or a synthetic test event) has no channel to
// wait on.
func rearmCmd(id int, x *xfer) tea.Cmd {
	if x.handle == nil {
		return nil
	}
	return waitEvCmd(id, x.handle.Events)
}

// computeCleanup lists what to delete if a transfer is cancelled: the top-level
// destination entries that did not already exist, so a pre-existing file is
// never destroyed. base extracts a source's final element, join builds a
// destination path, and absent reports whether a target is confirmed not to
// exist yet; these differ between the local (download) and remote-over-SFTP
// (upload) cases.
func computeCleanup(dest string, sources []string, base func(string) string, join func(...string) string, absent func(string) bool) (remove []string) {
	for _, s := range sources {
		if target := join(dest, base(s)); absent(target) {
			remove = append(remove, target)
		}
	}
	return remove
}

// cleanupTargets computes what to delete if a download is cancelled. Sources are
// remote paths landing in the local dest, so existence is checked on the local
// filesystem.
func cleanupTargets(dest string, sources []string) []string {
	return computeCleanup(dest, sources, path.Base, filepath.Join, func(p string) bool {
		_, err := os.Lstat(p)
		return errors.Is(err, os.ErrNotExist)
	})
}

// cleanupPartial removes what a cancelled download left behind: the entries it
// created, and the interrupted files rsync kept in transfer.PartialDir. rsync
// removes its own temp files when it is stopped.
func cleanupPartial(x *xfer) {
	for _, p := range x.cleanupRemove {
		os.RemoveAll(p)
	}
	dir := filepath.Join(x.dest, transfer.PartialDir)
	for _, s := range x.sources {
		b := path.Base(s)
		os.Remove(filepath.Join(dir, b))
		// Inside a directory that already existed, each subdirectory has its own.
		filepath.WalkDir(filepath.Join(x.dest, b), func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() && d.Name() == transfer.PartialDir {
				os.RemoveAll(p)
				return filepath.SkipDir
			}
			return nil
		})
	}
	os.Remove(dir) // only succeeds once empty
}

// remoteCleanupTargets is cleanupTargets for an upload. Existence is checked up
// front, while the session is known-good; a target whose Lstat fails for any
// reason other than "not found" is left alone, never queued for deletion.
func remoteCleanupTargets(s *sshx.Session, dest string, sources []string) []string {
	return computeCleanup(dest, sources, filepath.Base, path.Join, func(p string) bool {
		_, err := s.Lstat(p)
		return errors.Is(err, os.ErrNotExist)
	})
}

// remoteExitWait gives the remote rsync time to notice the lost connection and
// put its partial file away, so cleanup doesn't run before there is anything to
// clean.
const remoteExitWait = time.Second

// remoteCleanupCmd removes, in the background over SFTP, the partial files a
// cancelled upload left on the remote. It runs only when the current session is
// still connected to the very same host the upload used, so it can never touch
// the wrong machine; if the session is gone or now points elsewhere, the
// partials are left in place rather than risk deleting something unrelated.
func (m model) remoteCleanupCmd(x *xfer) tea.Cmd {
	s := m.session
	if s == nil || s.Bookmark != x.bookmark {
		return nil
	}
	dest := x.dest
	remove := append([]string(nil), x.cleanupRemove...)
	sources := append([]string(nil), x.sources...)
	return func() tea.Msg {
		time.Sleep(remoteExitWait)
		for _, p := range remove {
			s.RemoveAll(p)
		}
		dir := path.Join(dest, transfer.PartialDir)
		for _, src := range sources {
			b := filepath.Base(src)
			s.Remove(path.Join(dir, b))
			s.RemoveDirsNamed(path.Join(dest, b), transfer.PartialDir)
		}
		s.Remove(dir) // only succeeds once empty
		return nil
	}
}

// minXferNameW is the narrowest the transfers panel's name column gets.
const minXferNameW = 12

// minXferBarW is the narrowest the inline transfer bar gets on a cramped
// window: the percentage label plus a few cells of bar.
const minXferBarW = barLabelW + 4

// xferLayout sizes the transfers panel's name column and inline progress bar.
// The rate/ETA stats always get their full width; the bar and the name share
// what is left. The bar gives up cells (down to minXferBarW, or a quarter of the
// shared space when that is larger) before the name is truncated, so on a narrow
// window the name and stats stay readable and only the bar shrinks. With room to
// spare the bar keeps its full m.barWidth and the name grows to the longest label.
func (m model) xferLayout() (nameW, barW int) {
	longest, statsW := 0, 0
	for _, x := range m.transfers {
		longest = max(longest, ansi.StringWidth(util.Printable(x.label)))
		if !x.done && !x.cancelled {
			statsW = max(statsW, ansi.StringWidth(m.xferStats(x)))
		}
	}
	// marker(2) + direction(2) + space before the bar + space before the stats.
	room := m.width - 6 - statsW
	floor := min(max(minXferBarW, room/4), m.barWidth)
	barW = clamp(room-longest, floor, m.barWidth)
	nameW = max(min(longest, room-barW), minXferNameW)
	return nameW, barW
}

// xferStats is a running transfer's rate/ETA text, shown after its bar. On a
// narrow window the "ETA" label and the zero hours are dropped ("0:42" rather
// than "ETA 0:00:42") to leave more room for the name.
func (m model) xferStats(x *xfer) string {
	var parts []string
	if x.rate != "" {
		parts = append(parts, x.rate)
	}
	if x.eta != "" {
		if m.narrow() {
			parts = append(parts, compactETA(x.eta))
		} else {
			parts = append(parts, "ETA "+x.eta)
		}
	}
	return strings.Join(parts, " ")
}

// compactETA drops rsync's zero hours from an H:MM:SS ETA, and the leading zero
// of the minutes that leaves: "0:00:42" → "0:42", "0:12:05" → "12:05". ETAs of
// an hour or more are returned unchanged.
func compactETA(eta string) string {
	rest, ok := strings.CutPrefix(eta, "0:")
	if !ok || strings.Count(rest, ":") != 1 {
		return eta
	}
	if len(rest) > 1 && rest[0] == '0' && rest[1] != ':' {
		rest = rest[1:]
	}
	return rest
}

// transfersHeight is the number of terminal rows the bottom panel occupies.
func (m model) transfersHeight() int {
	if len(m.transfers) == 0 {
		return 0
	}
	return len(m.transfers) + 1 // header + one row per transfer
}

// transfersView renders the stacked progress panel pinned to the bottom.
func (m model) transfersView() string {
	if len(m.transfers) == 0 {
		return ""
	}
	active := 0
	for _, x := range m.transfers {
		if !x.done && !x.cancelled {
			active++
		}
	}
	header := m.sectionLabel(focusTransfers, "transfers") + dimStyle.Render(fmt.Sprintf(" (%d active)", active))
	rows := []string{header}
	nw, bw := m.xferLayout()
	for i, x := range m.transfers {
		marker := "  "
		if m.focus == focusTransfers && i == m.xferCursor {
			marker = cursorStyle.Render("➤ ")
		}
		// Direction arrow distinguishes uploads (↑) from downloads (↓).
		dir := dimStyle.Render("↓ ")
		if x.upload {
			dir = dimStyle.Render("↑ ")
		}
		name := padRight(truncateMiddle(util.Printable(x.label), nw), nw)
		var right string
		switch {
		case x.cancelled:
			right = errStyle.Render("✗") + " " + dimStyle.Render("cancelled")
		case x.done && x.err != nil:
			hint := ""
			if marker != "  " {
				hint = " • r retry"
			}
			// marker(2) + direction(2) + space + "✗ "
			right = errStyle.Render("✗") + " " + dimStyle.Render(x.failure(m.width-7-nw-len("r retry")-3)+hint)
		case x.done:
			right = okStyle.Render("✓") + " " + dimStyle.Render("→ "+util.Printable(x.dest)+x.doneStats())
		default:
			// The bar renders its own percentage; only append rate/ETA.
			right = renderBar(bw, x.pct)
			if stats := m.xferStats(x); stats != "" {
				right += " " + dimStyle.Render(stats)
			}
		}
		row := marker + dir + name + " " + right
		if m.width > 0 {
			// Finished rows carry a destination and stats that can outrun a
			// narrow window; end them with an ellipsis rather than a hard cut.
			row = ansi.Truncate(row, m.width, "…")
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, "\n")
}

// quitConfirmBox renders the "downloads in progress — quit anyway?" prompt.
func (m model) quitConfirmBox() string {
	inner := strings.Join([]string{
		errStyle.Render("Transfers in progress"),
		fmt.Sprintf("%d still running — they'll keep running in the background and reappear next launch.", m.activeTransfers()),
		"",
		"Quit?  " + helpStyle.Render("y / n"),
	}, "\n")
	return boxStyle.Width(clamp(m.width-8, 30, 56)).Render(inner)
}

// disconnectConfirmBox renders the "disconnect from host?" prompt shown when
// esc is pressed in the browser, with selectable Yes/No buttons.
func (m model) disconnectConfirmBox() string {
	host := "this host"
	if m.session != nil {
		host = util.Printable(m.session.Bookmark.Label())
	}
	return m.yesNoBox("Disconnect", "Disconnect from "+host+"?")
}

// deleteConfirmBox renders the "delete bookmark?" prompt.
func (m model) deleteConfirmBox() string {
	return m.yesNoBox("Delete bookmark", "Delete "+util.Printable(m.cfg.Bookmarks[m.bmCursor].Label())+"?")
}

func (m model) yesNoBox(title, question string) string {
	buttons := choiceButton("Yes", m.confirmChoice == 0) +
		"     " + choiceButton("No", m.confirmChoice == 1)
	inner := strings.Join([]string{
		okStyle.Render(title),
		question,
		"",
		buttons,
	}, "\n")
	return boxStyle.Width(clamp(m.width-8, 30, 56)).Align(lipgloss.Center).Render(inner)
}

// choiceButton renders a Yes/No button for the disconnect prompt. The
// accelerator (first letter) is always bold + underlined to hint the y/n
// shortcut; the selected button is highlighted and bracketed. Each character
// run is styled independently so the highlight survives the bold accelerator.
func choiceButton(text string, selected bool) string {
	fg := colDim
	if selected {
		fg = colAccent
	}
	base := lipgloss.NewStyle().Foreground(fg)
	accel := base.Bold(true).Underline(true)

	r := []rune(text)
	label := accel.Render(string(r[0]))
	if len(r) > 1 {
		label += base.Render(string(r[1:]))
	}
	if selected {
		bracket := base.Bold(true)
		return bracket.Render("[ ") + label + bracket.Render(" ]")
	}
	return "  " + label + "  "
}

// destPopover renders the local-destination prompt as a bordered box that is
// overlaid on top of the file list.
func (m model) destPopover() string {
	// Size is shown inline with the title: "Download N items • <size>" (or
	// "Upload …" for an upload), with a spinner standing in for the size while the
	// background walk is running.
	verb := "Download"
	if m.destUpload {
		verb = "Upload"
	}
	title := okStyle.Render(verb+" "+countLabel(len(m.pendingSources))) + dimStyle.Render(" • ")
	if m.sizeLoading {
		title += m.spinner.View() + dimStyle.Render(" calculating…")
	} else {
		title += dimStyle.Render(util.HumanBytes(m.pendingSize))
	}

	// List every selected file by name (not its full path), one per line, so the
	// user sees exactly what will be transferred.
	names := make([]string, len(m.pendingSources))
	for i, s := range m.pendingSources {
		names[i] = util.Printable(path.Base(s))
	}

	second := dimStyle.Render("Save to:")
	if m.destUpload {
		second = dimStyle.Render("Upload to:")
	}
	if m.err != nil {
		second = errStyle.Render(util.Printable(m.err.Error()))
	}
	input := m.destInput.View()
	help := helpStyle.Render("enter start • esc cancel")

	// The box widens to fit the longest line (file names included) and is capped
	// to the terminal width, leaving room for the border; names are truncated
	// only when that cap is reached. boxStyle's width covers padding, so the text
	// area is two columns narrower than the width we set.
	textW := 0
	for _, l := range append([]string{title, second, input, help}, names...) {
		if w := ansi.StringWidth(l); w > textW {
			textW = w
		}
	}
	contentW := clamp(textW, 26, max(m.width-4, 26))
	for i, n := range names {
		names[i] = dimStyle.Render(truncateMiddle(n, contentW))
	}

	rows := append([]string{title}, names...)
	rows = append(rows, "", second, input, "", help)
	return boxStyle.Width(contentW + 2).Render(strings.Join(rows, "\n"))
}

// overlayCenter composites the box over the middle rows of base, centered
// horizontally. The base content to the left and right of the box is preserved
// (so file names beside the popover stay visible).
func overlayCenter(base []string, box string, width int) []string {
	boxLines := strings.Split(box, "\n")
	boxW := lipgloss.Width(box)
	left := (width - boxW) / 2
	if left < 0 {
		left = 0
	}
	start := 0
	if len(boxLines) < len(base) {
		start = (len(base) - len(boxLines)) / 2
	}
	out := make([]string, len(base))
	copy(out, base)
	for i, bl := range boxLines {
		row := start + i
		if row < 0 || row >= len(out) {
			continue
		}
		out[row] = overlayLine(out[row], bl, left, boxW)
	}
	return out
}

const ansiReset = "\x1b[0m"

// overlayLine places fg (a popover row of display width fgW) onto bg starting at
// column x, keeping bg's content to the left and right of that span. Slicing is
// display-column aware so styled cells aren't split mid-escape.
func overlayLine(bg, fg string, x, fgW int) string {
	leftPart := ansi.Truncate(bg, x, "")
	if w := ansi.StringWidth(leftPart); w < x {
		leftPart += strings.Repeat(" ", x-w) // pad short rows out to the box
	}
	rightPart := ansi.TruncateLeft(bg, x+fgW, "")
	if room := max(ansi.StringWidth(bg)-x-fgW, 0); ansi.StringWidth(rightPart) > room {
		// The box ends halfway through a wide character: blank its other half.
		rightPart = " " + ansi.TruncateLeft(bg, x+fgW+1, "")
	}
	return leftPart + ansiReset + fg + ansiReset + rightPart
}

// doneStats summarizes a completed transfer for its panel row: total size,
// elapsed wall time, and average rate, e.g. " • 4.2M in 1m5s • 66.0K/s avg".
// Empty when nothing was measured (no progress sample was ever seen).
func (x *xfer) doneStats() string {
	if x.bytes <= 0 || x.startedAt.IsZero() || x.finishedAt.Before(x.startedAt) {
		return ""
	}
	elapsed := x.finishedAt.Sub(x.startedAt)
	stats := fmt.Sprintf(" • %s in %s", util.HumanBytes(x.bytes), humanDuration(elapsed))
	if secs := elapsed.Seconds(); secs > 0 {
		stats += fmt.Sprintf(" • %s/s avg", util.HumanBytes(int64(float64(x.bytes)/secs)))
	}
	return stats
}

// humanDuration renders an elapsed time compactly at whole-second granularity.
func humanDuration(d time.Duration) string {
	if d < time.Second {
		return "<1s"
	}
	return d.Round(time.Second).String()
}

// ── small helpers ───────────────────────────────────────────────────

func countLabel(n int) string {
	if n == 1 {
		return "1 item"
	}
	return fmt.Sprintf("%d items", n)
}

func padRight(s string, w int) string {
	if n := w - ansi.StringWidth(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}
