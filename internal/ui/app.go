// Package ui implements rtr's Bubble Tea terminal interface: a bookmarks list, an
// SFTP-backed remote file browser, and a live rsync transfer view. The root model
// is a small screen state machine; blocking work (connect, list, rsync) runs in
// tea.Cmd goroutines that post messages back to Update.
package ui

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/sshx"
	"github.com/rjayasin/rtr/internal/transfer"
	"github.com/rjayasin/rtr/internal/update"
)

type screen int

const (
	screenBookmarks screen = iota
	screenForm
	screenBrowser
)

type model struct {
	cfg    *config.Config
	screen screen
	width  int
	height int

	// bookmarks
	bmCursor int

	// form (add/edit bookmark)
	form formState

	// browser
	session       *sshx.Session
	cwd           string
	entries       []sshx.Entry
	brCursor      int
	brOffset      int
	scrollMem     map[string]int // remembered scroll offset per directory, restored on the way back up
	selected      map[string]bool
	localSelected map[string]bool // checked in the local pane, by full path
	connecting    bool
	connID        int                // latest connection attempt; replies to others are dropped
	cancelConn    context.CancelFunc // abandons that attempt
	navID         int                // latest directory change; replies to others are dropped
	lost          bool               // the connection dropped; r reconnects
	spinner       spinner.Model
	spinning      bool // the spinner is ticking; it stops when nothing is loading
	sortMode      sortMode
	focus         focusArea // which pane the arrow keys scroll
	xferCursor    int       // highlighted transfer when focus is on the panel

	// destination popover (overlaid on the browser); shared by downloads (from the
	// remote pane) and uploads (from the local pane, when destUpload is set).
	destActive     bool
	destUpload     bool
	destInput      textinput.Model
	pendingSources []string
	pendingSize    int64              // total recursive size of the sources, once computed
	sizeLoading    bool               // true while the background size walk is running
	sizeReqID      int                // identifies the latest size request (stale results ignored)
	cancelSize     context.CancelFunc // ends the size walk under way
	startDir       string             // working dir at launch; default download destination

	// browser search (filters the listing by name, case-insensitive substring)
	searchActive bool
	searchInput  textinput.Model

	// showHidden toggles dot-file visibility in both panes (`.`); hidden by default.
	showHidden bool

	// showHelp shows the keys popover (`?`), overlaid on the current screen;
	// helpScroll is how far its body is scrolled when it is taller than the window.
	showHelp   bool
	helpScroll int

	// local file pane (toggled with `l`): a read-only view of the local
	// directory rtr was launched from, shown split with the remote list — to
	// its right, or to its left once `L` swaps them (localLeft). They can be
	// stacked instead, where localLeft puts the local pane on top. A narrow window
	// stacks them by itself until `h` picks a layout (stackChosen), which then
	// holds at any width; read the result from panesStacked.
	localActive       bool
	localLeft         bool
	stacked           bool
	stackChosen       bool
	localCwd          string
	localName         string // heads the local pane: this machine's short hostname
	localEntries      []localEntry
	localCursor       int
	localOffset       int
	localScrollMem    map[string]int // remembered scroll offset per local directory, like scrollMem
	localErr          error
	localSort         sortMode // defaults to sortTimeDesc (newest first), like the remote pane
	localSearchActive bool
	localSearchInput  textinput.Model
	compareMode       bool // ~ toggles dimming/grouping files present in both panes

	// background transfers, shown stacked at the bottom of every screen
	barWidth          int // width of an inline transfer bar, label included
	transfers         []*xfer
	nextXfer          int
	transfersPath     string // resume file (transfers.json beside the config)
	xferLogDir        string // per-transfer rsync log files (transfers/ beside the config)
	confirmQuit       bool   // showing the "quit with downloads running?" prompt
	confirmDisconnect bool   // showing the "disconnect from host?" prompt
	confirmDelete     bool   // showing the "delete bookmark?" prompt
	confirmChoice     int    // selected button in those prompts: 0=Yes, 1=No

	status string
	err    error

	version      string // running build version, for the update check
	updateLatest string // latest published version, set when a newer one exists
}

// displayVersion formats a build version for display: "dev" for source builds,
// otherwise the version with a single leading "v" (GoReleaser injects e.g.
// "0.5.0"; `git describe` already yields "v0.5.0-…").
func displayVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "dev" {
		return "dev"
	}
	if strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

// New builds the initial model. version is the running build's version, used for
// the startup "update available" check.
func New(cfg *config.Config, version string) model {
	sp := spinner.New(spinner.WithSpinner(spinner.Dot))
	sp.Style = dimStyle

	di := textinput.New()
	di.Prompt = "› "
	di.CharLimit = 1024

	si := textinput.New()
	si.Prompt = "/"
	si.Placeholder = "filter"
	si.CharLimit = 256

	lsi := textinput.New()
	lsi.Prompt = "/"
	lsi.Placeholder = "filter"
	lsi.CharLimit = 256

	// Default download destination: the directory rtr was launched from.
	wd, err := os.Getwd()
	if err != nil {
		wd, _ = os.UserHomeDir()
	}

	m := model{
		cfg:              cfg,
		screen:           screenBookmarks,
		selected:         map[string]bool{},
		localSelected:    map[string]bool{},
		scrollMem:        map[string]int{},
		localScrollMem:   map[string]int{},
		localName:        localHostName(),
		spinner:          sp,
		destInput:        di,
		searchInput:      si,
		localSearchInput: lsi,
		barWidth:         defaultBarWidth,
		startDir:         wd,
		transfersPath:    config.TransfersPath(cfg.Path()),
		xferLogDir:       config.TransferLogDir(cfg.Path()),
		version:          version,
	}
	if m.xferLogDir == "" {
		// In-memory config (tests): logs still need a real path for rsync to
		// write to, but nothing beside the config file to put them in.
		m.xferLogDir = filepath.Join(os.TempDir(), "rtr-transfers")
	}

	// Restore any transfers that were still running when rtr last exited; Init
	// re-attaches to those whose detached rsync is still alive and restarts
	// (resuming via --partial) the rest.
	if pend, err := config.LoadPendingTransfers(m.transfersPath); err == nil {
		for _, p := range pend {
			key := p.ID
			if key == "" {
				key = newXferKey() // legacy journal entry from an older rtr
			}
			logPath := p.LogPath
			if logPath == "" {
				logPath = filepath.Join(m.xferLogDir, key+".log")
			}
			m.transfers = append(m.transfers, &xfer{
				id:            m.nextXfer,
				key:           key,
				label:         transferLabel(p.Sources),
				dest:          p.Dest,
				upload:        p.Upload,
				bookmark:      p.Bookmark,
				sources:       p.Sources,
				pid:           p.PID,
				logPath:       logPath,
				startedAt:     p.StartedAt,
				cleanupRemove: p.CleanupRemove,
			})
			m.nextXfer++
		}
	}
	m.sweepOrphanLogs()
	return m
}

// sweepOrphanLogs deletes log files in the transfer-log directory that no
// journaled transfer references — leftovers from a crash or a journal write
// that never happened.
func (m model) sweepOrphanLogs() {
	logs, _ := filepath.Glob(filepath.Join(m.xferLogDir, "*.log*")) // and exit files
	inUse := map[string]bool{}
	for _, x := range m.transfers {
		inUse[x.logPath] = true
		inUse[transfer.ExitPath(x.logPath)] = true
	}
	for _, l := range logs {
		if !inUse[l] {
			os.Remove(l)
		}
	}
}

// ── Messages ────────────────────────────────────────────────────────

type connectedMsg struct {
	conn    int  // matches model.connID
	again   bool // a reconnect: stay in the same place
	session *sshx.Session
	dir     string
	entries []sshx.Entry
}

type listedMsg struct {
	session *sshx.Session // listing's connection; a reply from an old one is ignored
	nav     int           // matches model.navID, unless refresh is set
	dir     string
	entries []sshx.Entry
	refresh bool // re-reads the current directory rather than navigating
}

type startedMsg struct {
	id     int
	handle *transfer.Handle
}

type evMsg struct {
	id int
	ev transfer.Event
}

// dropXferMsg removes a transfer from the panel; it fires on a timer after a
// transfer is cancelled so the cancelled row clears itself.
type dropXferMsg struct{ id int }

// sizeMsg carries the result of a background recursive-size walk for the
// download popover. id matches the request so stale results are discarded.
type sizeMsg struct {
	id   int
	size int64
}

// updateAvailableMsg reports that a newer rtr release exists.
type updateAvailableMsg struct{ latest string }

// errMsg reports a failed connect or listing. session is set for a listing, so
// a late failure from a closed connection can be ignored.
type errMsg struct {
	err     error
	session *sshx.Session
	nav     int // for a directory change, matches model.navID
	conn    int // for a connection attempt, matches model.connID
}

// lostMsg reports that a session's connection has ended.
type lostMsg struct{ session *sshx.Session }

// cancelledLinger is how long a cancelled transfer stays visible in the panel
// before it is removed automatically. A variable so tests can shorten it.
var cancelledLinger = 10 * time.Second

// ── Commands ────────────────────────────────────────────────────────

// connect starts connecting to b, showing status meanwhile. With dir set it is a
// reconnect that returns there; otherwise it opens the bookmark's start directory.
func (m *model) connect(b config.Bookmark, dir, status string) tea.Cmd {
	m.stopConnecting()
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelConn = cancel
	m.connecting = true
	m.err = nil
	m.status = status
	return connectCmd(ctx, m.connID, b, dir)
}

// stopConnecting abandons any connection attempt in progress.
func (m *model) stopConnecting() {
	if m.cancelConn != nil {
		m.cancelConn()
		m.cancelConn = nil
	}
	m.connID++
	m.connecting = false
}

func connectCmd(ctx context.Context, id int, b config.Bookmark, dir string) tea.Cmd {
	return func() tea.Msg {
		s, err := sshx.Open(ctx, b)
		if err != nil {
			return errMsg{err: err, conn: id}
		}
		stop := context.AfterFunc(ctx, func() { s.Close() })
		defer stop()
		again := dir != ""
		if !again {
			dir = s.Home()
		}
		entries, err := s.List(dir)
		if err != nil {
			s.Close()
			return errMsg{err: err, conn: id}
		}
		return connectedMsg{conn: id, again: again, session: s, dir: dir, entries: entries}
	}
}

// waitLostCmd reports when s's connection ends.
func waitLostCmd(s *sshx.Session) tea.Cmd {
	if s == nil {
		return nil
	}
	return func() tea.Msg {
		<-s.Lost()
		return lostMsg{s}
	}
}

// navigate opens another remote directory. Only the latest request counts, so a
// slow reply cannot replace a listing opened after it was asked for.
func (m *model) navigate(dir string) tea.Cmd {
	m.navID++
	return listCmd(m.session, dir, m.navID)
}

func listCmd(s *sshx.Session, dir string, nav int) tea.Cmd {
	return func() tea.Msg {
		entries, err := s.List(dir)
		if err != nil {
			return errMsg{err: err, session: s, nav: nav}
		}
		return listedMsg{session: s, nav: nav, dir: dir, entries: entries}
	}
}

// refreshCmd re-lists the directory already open. Its reply updates the listing
// in place, and is dropped if the user has moved elsewhere by then.
func refreshCmd(s *sshx.Session, dir string) tea.Cmd {
	list := listCmd(s, dir, 0)
	return func() tea.Msg {
		msg := list()
		if l, ok := msg.(listedMsg); ok {
			l.refresh = true
			return l
		}
		return msg
	}
}

// startCmd spawns a fresh detached rsync for the transfer, writing progress to
// logPath. The process survives rtr exiting; --partial (in the default flags)
// makes a restart resume where a previous attempt stopped.
func startCmd(id int, job transfer.Job, logPath string) tea.Cmd {
	return func() tea.Msg {
		h, err := transfer.StartDetached(job, logPath)
		if err != nil {
			return evMsg{id: id, ev: transfer.Event{Done: true, Err: err}}
		}
		return startedMsg{id: id, handle: h}
	}
}

// attachCmd re-attaches to a detached rsync left running by a previous rtr
// run. If the attach fails (e.g. the log file is gone) it falls back to a
// fresh spawn, which resumes via --partial.
func attachCmd(id int, job transfer.Job, pid int, logPath string) tea.Cmd {
	return func() tea.Msg {
		if h, err := transfer.Attach(pid, logPath); err == nil {
			return startedMsg{id: id, handle: h}
		}
		h, err := transfer.StartDetached(job, logPath)
		if err != nil {
			return evMsg{id: id, ev: transfer.Event{Done: true, Err: err}}
		}
		return startedMsg{id: id, handle: h}
	}
}

// measure sums the sizes of sources in the background, so the popover can render
// immediately. walk sizes one source, remote or local.
func (m *model) measure(sources []string, walk func(context.Context, string) int64) tea.Cmd {
	m.stopMeasuring()
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelSize = cancel
	m.sizeLoading = true
	m.pendingSize = 0
	id := m.sizeReqID
	srcs := append([]string(nil), sources...) // snapshot; caller may mutate
	return func() tea.Msg {
		var total int64
		for _, src := range srcs {
			total += walk(ctx, src)
		}
		return sizeMsg{id: id, size: total}
	}
}

// stopMeasuring ends the size walk once its result is no longer needed: on a big
// remote tree it can keep the server busy for a long time.
func (m *model) stopMeasuring() {
	if m.cancelSize != nil {
		m.cancelSize()
		m.cancelSize = nil
	}
	m.sizeReqID++
	m.sizeLoading = false
}

// localPathSize returns the total size in bytes of a local path: the file size
// for a regular file, or the summed size of every file beneath a directory.
// Unreadable entries are skipped rather than failing the whole walk.
func localPathSize(ctx context.Context, root string) int64 {
	var total int64
	filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// latestVersion is a variable so tests can stay offline.
var latestVersion = update.Latest

// checkUpdateCmd looks up the latest release in the background and, only if a
// newer version exists, reports it. Failures (offline, etc.) are swallowed so
// the check never disrupts startup; it is skipped when RTR_NO_UPDATE_CHECK is
// set or for non-release builds.
func checkUpdateCmd(version string) tea.Cmd {
	return func() tea.Msg {
		if os.Getenv("RTR_NO_UPDATE_CHECK") != "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		latest, newer, err := latestVersion(ctx, version)
		if err != nil || !newer {
			return nil
		}
		return updateAvailableMsg{latest: latest}
	}
}

// dropXferCmd schedules removal of a transfer from the panel after the linger
// window, so cancelled transfers clear themselves without manual intervention.
func dropXferCmd(id int) tea.Cmd {
	return tea.Tick(cancelledLinger, func(time.Time) tea.Msg {
		return dropXferMsg{id: id}
	})
}

func waitEvCmd(id int, ch <-chan transfer.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return evMsg{id: id, ev: transfer.Event{Done: true}}
		}
		return evMsg{id: id, ev: ev}
	}
}

// ── tea.Model ───────────────────────────────────────────────────────

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{checkUpdateCmd(m.version)}
	for _, x := range m.transfers { // resume transfers restored in New
		if transfer.Alive(x.pid, m.cfg.Rsync.Binary) {
			cmds = append(cmds, attachCmd(x.id, x.job(m.cfg.Rsync), x.pid, x.logPath))
			continue
		}
		x.pid = 0 // dead, and possibly reused: cancelling must not signal it
		if code, _, ok := transfer.ExitStatus(x.logPath); ok && code == 0 {
			// It finished while rtr was closed: show it as done, don't rerun it.
			cmds = append(cmds, attachCmd(x.id, x.job(m.cfg.Rsync), 0, x.logPath))
		} else {
			cmds = append(cmds, startCmd(x.id, x.job(m.cfg.Rsync), x.logPath))
		}
	}
	return tea.Batch(cmds...)
}

// Update handles msg, and starts the spinner when something begins loading.
// Ticking all the time would redraw an idle screen ten times a second.
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	m = next.(model)
	if m.loading() && !m.spinning {
		m.spinning = true
		cmd = tea.Batch(cmd, m.spinner.Tick)
	}
	return m, cmd
}

// loading reports whether a spinner is on screen.
func (m model) loading() bool { return m.connecting || m.sizeLoading }

func (m model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.barWidth = clamp(msg.Width/3, 20, 40) // compact inline bars
		m.destInput.Width = clamp(msg.Width/2, 10, 60)
		// Long queries scroll within the row: 2 = prompt and trailing cursor.
		for _, in := range []*textinput.Model{&m.searchInput, &m.localSearchInput} {
			pos := in.Position()
			in.Width = max(msg.Width-2, 1)
			// textinput only re-scrolls when the cursor leaves its old window, so
			// jump to the end and back to fit the text to the new width.
			in.CursorEnd()
			in.SetCursor(pos)
		}
		m.refitPanes() // the panes may have changed height, or between layouts
		return m, nil

	case spinner.TickMsg:
		if !m.loading() {
			m.spinning = false
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case sizeMsg:
		if msg.id == m.sizeReqID {
			m.pendingSize = msg.size
			m.sizeLoading = false
		}
		return m, nil

	case updateAvailableMsg:
		m.updateLatest = msg.latest
		return m, nil

	case errMsg:
		switch {
		case msg.conn != 0:
			if msg.conn != m.connID {
				return m, nil
			}
			m.stopConnecting()
		case msg.session != nil && (msg.session != m.session || m.lost):
			return m, nil // lost connections are reported once, by lostMsg
		case msg.nav != 0 && msg.nav != m.navID:
			return m, nil
		}
		m.err = msg.err
		return m, nil

	case lostMsg:
		if msg.session == m.session && m.session != nil {
			m.lost = true
			m.err = nil
		}
		return m, nil

	case connectedMsg:
		if msg.conn != m.connID {
			if msg.session != nil {
				msg.session.Close() // cancelled just as it succeeded
			}
			return m, nil
		}
		m.connecting = false
		if msg.again {
			m.session.Close()
			m.session = msg.session
			m.lost = false
			m.refreshEntries(msg.entries)
			return m, waitLostCmd(m.session)
		}
		m.closeSession() // normally none; never leak a live connection
		m.session = msg.session
		m.cwd = msg.dir
		m.entries = msg.entries
		m.sortMode = sortTimeDesc // default each connection to newest-first
		sortEntries(m.entries, m.sortMode)
		m.clearSearch()
		m.brCursor, m.brOffset = 0, 0
		m.err = nil
		m.screen = screenBrowser
		// Open the local pane alongside the remote listing, leaving focus on
		// the remote files — unless the window is too narrow for a useful split
		// (e.g. a phone), where `l` still opens it on demand.
		if !m.localActive && !m.narrow() {
			m = m.toggleLocal()
			m.focus = focusFiles
		}
		return m, waitLostCmd(m.session)

	case listedMsg:
		if msg.session != m.session {
			return m, nil
		}
		if msg.refresh {
			if msg.dir == m.cwd {
				m.refreshEntries(msg.entries)
			}
			return m, nil
		}
		if msg.nav != m.navID {
			return m, nil
		}
		prev := m.cwd
		if prev != msg.dir {
			m.scrollMem[prev] = m.brOffset // remember where we were, to restore on return
		}
		m.cwd = msg.dir
		m.entries = msg.entries
		sortEntries(m.entries, m.sortMode)
		m.pruneSelection()
		m.clearSearch()
		m.brCursor, m.brOffset = 0, 0
		// When stepping up a level, land the cursor on the directory we came
		// from and restore the scroll position we had in this directory before.
		if path.Dir(prev) == msg.dir && prev != msg.dir {
			child := path.Base(prev)
			for i, e := range m.displayedEntries() {
				if e.Name == child {
					m.brCursor = i
					break
				}
			}
			m.brOffset = m.scrollMem[msg.dir]
			m.clampScroll()
		}
		m.err = nil
		return m, nil

	case startedMsg:
		if x := m.findXfer(msg.id); x != nil {
			x.handle = msg.handle
			x.pid = msg.handle.PID
			if x.startedAt.IsZero() {
				x.startedAt = time.Now()
			}
			// Journal the pid right away so a quit (or crash) from this moment on
			// can re-attach to the process on the next launch.
			m.persistTransfers()
			if x.cancelled {
				// Cancelled while rsync was still being spawned, so there was no
				// process to kill yet.
				msg.handle.Stop()
			}
			return m, waitEvCmd(msg.id, msg.handle.Events)
		}
		msg.handle.Stop() // transfer was cleared before it started; stop the process
		return m, nil

	case evMsg:
		return m.handleEvent(msg.id, msg.ev)

	case dropXferMsg:
		m.dropXfer(msg.id)
		m.clampXferCursor()
		if m.focus == focusTransfers && len(m.transfers) == 0 {
			m.focus = focusFiles
		}
		return m, nil
	}

	// Global key handling (quit/confirm and the transfers panel) runs before the
	// screen handlers so it works on any screen.
	if key, ok := msg.(tea.KeyMsg); ok {
		if nm, cmd, handled := m.handleGlobalKey(key); handled {
			return nm, cmd
		}
	}

	// Screen-specific key handling.
	switch m.screen {
	case screenBookmarks:
		return m.updateBookmarks(msg)
	case screenForm:
		return m.updateForm(msg)
	default:
		return m.updateBrowser(msg)
	}
}

// handleGlobalKey processes keys that apply regardless of the current screen:
// quit/quit-confirmation and the background-transfers panel (focus toggle and
// its actions). It returns handled=false to let the focused screen handle the
// key. It is skipped for text-entry contexts except for Ctrl+C, which always
// requests quit.
func (m model) handleGlobalKey(key tea.KeyMsg) (model, tea.Cmd, bool) {
	ks := key.String()
	textMode := m.screen == screenForm || m.destActive || m.searchActive || m.localSearchActive

	if m.confirmQuit {
		switch ks {
		case "y", "Y":
			// Transfers are detached: they keep running after rtr exits and the
			// journal (already holding their pids) re-attaches them next launch.
			return m, tea.Quit, true
		case "n", "N", "esc", "q", "ctrl+c":
			m.confirmQuit = false
			return m, nil, true
		default:
			return m, nil, true // ignore other keys while confirming
		}
	}

	if m.confirmDisconnect || m.confirmDelete {
		accept := false
		switch ks {
		case "left", "right", "tab", "shift+tab":
			m.confirmChoice ^= 1 // toggle between Yes (0) and No (1)
			return m, nil, true
		case "enter":
			accept = m.confirmChoice == 0
		case "y", "Y":
			accept = true
		case "n", "N", "esc":
		default:
			return m, nil, true // modal: ignore other keys while confirming
		}
		del := m.confirmDelete
		m.confirmDisconnect, m.confirmDelete = false, false
		switch {
		case accept && del:
			m.deleteBookmark()
		case accept:
			m = m.doDisconnect()
		}
		return m, nil, true
	}

	// The keys popover is modal: ↑/↓ scroll it, esc closes it,
	// ctrl+c still quits, and every other key is swallowed so nothing changes
	// behind it.
	if m.showHelp && ks != "ctrl+c" {
		switch ks {
		case "up", "k":
			m.scrollHelp(-1)
		case "down", "j":
			m.scrollHelp(1)
		case "esc":
			m.showHelp = false
		}
		return m, nil, true
	}

	if ks == "ctrl+c" || (ks == "q" && !textMode) {
		m.showHelp = false
		if m.activeTransfers() > 0 {
			m.confirmQuit = true
			return m, nil, true
		}
		return m, tea.Quit, true
	}

	if textMode {
		return m, nil, false
	}

	if ks == "?" {
		m.showHelp = true
		m.helpScroll = 0
		return m, nil, true
	}

	if ks == "r" && m.screen == screenBrowser && m.lost && !m.canRetry() {
		if m.connecting {
			return m, nil, true
		}
		cmd := m.connect(m.session.Bookmark, m.cwd, "reconnecting to "+m.session.Bookmark.Label())
		return m, cmd, true
	}

	if ks == "l" && m.screen == screenBrowser {
		return m.toggleLocal(), nil, true
	}

	if (ks == "L" || ks == "h") && m.screen == screenBrowser {
		// L swaps the two panes' places; h switches between side by side and
		// stacked. If the local pane is closed, open it so the change shows, but
		// leave focus where it is.
		if ks == "L" {
			m.localLeft = !m.localLeft
		} else {
			// The first h stacks a closed pane as it opens, even where a narrow
			// window would have stacked it anyway.
			m.stacked = !m.panesStacked() || !m.localActive && !m.stackChosen
			m.stackChosen = true
		}
		if !m.localActive {
			focus := m.focus
			m = m.toggleLocal()
			m.focus = focus
		}
		m.refitPanes()
		return m, nil, true
	}

	if ks == "~" && m.screen == screenBrowser && m.localActive {
		m.compareMode = !m.compareMode
		// Order changes, so restart both cursors at the top.
		m.brCursor, m.brOffset = 0, 0
		m.localCursor, m.localOffset = 0, 0
		return m, nil, true
	}

	if ks == "tab" || ks == "shift+tab" {
		if cycle := m.focusCycle(); len(cycle) > 1 {
			delta := 1
			if ks == "shift+tab" {
				delta = -1
			}
			m.focus = stepInCycle(cycle, m.focus, delta)
			if m.focus == focusTransfers {
				m.clampXferCursor()
			}
			return m, nil, true
		}
	}
	if m.focus == focusTransfers {
		nm, cmd := m.updateTransferFocus(key)
		return nm.(model), cmd, true
	}
	return m, nil, false
}

// focusCycle is the ordered set of panes tab (and shift+tab, in reverse)
// rotates through, given what is currently visible: the remote list and the
// local pane (when open) in their order on screen (left to right, or top to
// bottom when stacked), then the transfers panel (when any transfers exist).
func (m model) focusCycle() []focusArea {
	cycle := []focusArea{focusFiles}
	if m.screen == screenBrowser && m.localActive {
		if m.localLeft {
			cycle = []focusArea{focusLocal, focusFiles}
		} else {
			cycle = append(cycle, focusLocal)
		}
	}
	if len(m.transfers) > 0 {
		cycle = append(cycle, focusTransfers)
	}
	return cycle
}

// stepInCycle returns the pane delta steps (+1 forward, -1 backward) from cur.
func stepInCycle(cycle []focusArea, cur focusArea, delta int) focusArea {
	n := len(cycle)
	return cycle[(slices.Index(cycle, cur)+delta+n)%n]
}

// doDisconnect closes the session and returns to the bookmarks screen. Downloads
// keep running; they show on the bookmarks screen and resume on the next launch.
func (m model) doDisconnect() model {
	m.confirmDisconnect = false
	m.stopConnecting() // a reconnect may be under way
	m.closeSession()
	m.focus = focusFiles
	m.screen = screenBookmarks
	return m
}

func (m model) View() string {
	var v string
	switch m.screen {
	case screenBookmarks:
		v = m.viewBookmarks()
	case screenForm:
		v = m.viewForm()
	case screenBrowser:
		v = m.viewBrowser()
	}
	if m.showHelp {
		// Short screens (bookmarks) are padded out to the window so the popover
		// isn't clipped to the few lines they render.
		lines := strings.Split(v, "\n")
		for len(lines) < m.height {
			lines = append(lines, "")
		}
		v = strings.Join(overlayCenter(lines, m.helpPopover(), max(m.width, 1)), "\n")
	}
	if m.confirmQuit {
		lines := overlayCenter(strings.Split(v, "\n"), m.quitConfirmBox(), max(m.width, 1))
		v = strings.Join(lines, "\n")
	}
	if m.confirmDisconnect || m.confirmDelete {
		box := m.disconnectConfirmBox()
		if m.confirmDelete {
			box = m.deleteConfirmBox()
		}
		lines := strings.Split(v, "\n")
		for len(lines) < lipgloss.Height(box) {
			lines = append(lines, "")
		}
		v = strings.Join(overlayCenter(lines, box, max(m.width, 1)), "\n")
	}
	return v
}

// Run launches the rtr TUI against the given config and blocks until exit. opts
// can replace the terminal.
func Run(cfg *config.Config, version string, opts ...tea.ProgramOption) error {
	p := tea.NewProgram(New(cfg, version), append(opts, tea.WithAltScreen())...)
	_, err := p.Run()
	return err
}

// narrowWidth is the window width below which rtr lays out for a small screen
// (a phone, say): the local pane starts closed and opens stacked with the remote
// one, and the transfers panel trades progress-bar length for file names and stats.
const narrowWidth = 80

// narrow reports whether the window is narrower than narrowWidth. An unknown
// width (no size message yet) is treated as wide.
func (m model) narrow() bool {
	return m.width > 0 && m.width < narrowWidth
}

// panesStacked reports whether the two panes go one above the other: as `h` last
// chose, or until then whenever the window is too narrow for a useful split.
func (m model) panesStacked() bool {
	if m.stackChosen {
		return m.stacked
	}
	return m.narrow()
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
