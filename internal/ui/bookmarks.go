package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/rjayasin/rtr/internal/config"
	"github.com/rjayasin/rtr/internal/util"
)

// ── Bookmarks list ──────────────────────────────────────────────────

func (m model) updateBookmarks(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	ks := key.String()
	if m.connecting {
		if ks == "esc" {
			m.stopConnecting()
		}
		return m, nil // the browser is about to open; don't start something else
	}
	switch ks {
	case "up", "k":
		if m.bmCursor > 0 {
			m.bmCursor--
		}
	case "down", "j":
		if m.bmCursor < len(m.cfg.Bookmarks)-1 {
			m.bmCursor++
		}
	case "n":
		m.form = newForm(config.Bookmark{}, -1) // no port: an ssh_config alias may set one
		m.err = nil
		m.screen = screenForm
	case "e":
		if len(m.cfg.Bookmarks) > 0 {
			m.form = newForm(m.cfg.Bookmarks[m.bmCursor], m.bmCursor)
			m.err = nil
			m.screen = screenForm
		}
	case "d":
		if len(m.cfg.Bookmarks) > 0 {
			m.confirmDelete = true
			m.confirmChoice = 1 // default to No
		}
	case "enter":
		if len(m.cfg.Bookmarks) > 0 {
			b := m.cfg.Bookmarks[m.bmCursor]
			cmd := m.connect(b, "", "connecting to "+b.Label())
			return m, cmd
		}
	}
	return m, nil
}

// deleteBookmark removes the highlighted bookmark.
func (m *model) deleteBookmark() {
	m.err = m.cfg.RemoveBookmark(m.cfg.Bookmarks[m.bmCursor])
	m.bmCursor = clamp(m.bmCursor, 0, max(len(m.cfg.Bookmarks)-1, 0))
}

func (m model) viewBookmarks() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", titleStyle.Render("rtr "+displayVersion(m.version)+" — bookmarks"))
	if m.updateLatest != "" {
		fmt.Fprintf(&b, "%s\n", okStyle.Render(fmt.Sprintf("update available: %s — run `rtr update`", m.updateLatest)))
	}
	b.WriteString("\n")

	if len(m.cfg.Bookmarks) == 0 {
		fmt.Fprintf(&b, "%s\n", dimStyle.Render("No bookmarks yet. Press n to add one."))
	}
	for i, bm := range m.cfg.Bookmarks {
		cursor := "  "
		line := fmt.Sprintf("%-22s %s", util.Printable(bm.Label()), dimStyle.Render(util.Printable(bm.Target()+":"+orDefault(bm.RemotePath, "~"))))
		if i == m.bmCursor && m.focus == focusFiles {
			cursor = cursorStyle.Render("▸ ")
			line = cursorStyle.Render(fmt.Sprintf("%-22s ", util.Printable(bm.Label()))) + dimStyle.Render(util.Printable(bm.Target()+":"+orDefault(bm.RemotePath, "~")))
		}
		fmt.Fprintf(&b, "%s%s\n", cursor, line)
	}

	b.WriteString("\n")
	if m.connecting {
		fmt.Fprintf(&b, "%s %s %s\n", m.spinner.View(), util.Printable(m.status), dimStyle.Render("• esc cancel"))
	}
	if m.err != nil {
		fmt.Fprintf(&b, "%s%s\n", errStyle.Render("error: "), util.Printable(m.err.Error()))
	}
	if panel := m.transfersView(); panel != "" {
		fmt.Fprintf(&b, "%s\n%s\n", dividerLine(m.width), panel)
	}
	fmt.Fprintf(&b, "\n%s", helpStyle.Render(keysHint))
	return b.String()
}

// ── Add / edit form ─────────────────────────────────────────────────

var formLabels = []string{
	"Name", "User", "Host", "Port", "Remote path", "Identity file", "Jump host", "ssh_config alias",
}

type formState struct {
	inputs    []textinput.Model
	focus     int
	editIndex int // -1 = creating a new bookmark
}

func newForm(b config.Bookmark, editIndex int) formState {
	vals := []string{
		b.Name, b.User, b.Host, portStr(b.Port), b.RemotePath, b.Identity, b.JumpHost, b.SSHAlias,
	}
	placeholders := []string{
		"my server", "user", "host.example.com", "22", "~ or /path", "~/.ssh/id_ed25519", "user@bastion", "config Host",
	}
	fs := formState{editIndex: editIndex}
	for i := range formLabels {
		ti := textinput.New()
		ti.Prompt = ""
		ti.CharLimit = 256
		ti.Width = 40
		ti.SetValue(vals[i])
		ti.Placeholder = placeholders[i]
		if i == 0 {
			ti.Focus()
		}
		fs.inputs = append(fs.inputs, ti)
	}
	return fs
}

func (m model) updateForm(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "esc":
		m.screen = screenBookmarks
		return m, nil
	case "enter":
		return m.saveForm()
	case "tab", "down":
		m.form.focusNext(1)
		return m, nil
	case "shift+tab", "up":
		m.form.focusNext(-1)
		return m, nil
	}

	var cmd tea.Cmd
	m.form.inputs[m.form.focus], cmd = m.form.inputs[m.form.focus].Update(msg)
	return m, cmd
}

func (fs *formState) focusNext(dir int) {
	fs.inputs[fs.focus].Blur()
	fs.focus = (fs.focus + dir + len(fs.inputs)) % len(fs.inputs)
	fs.inputs[fs.focus].Focus()
}

func (m model) saveForm() (tea.Model, tea.Cmd) {
	get := func(i int) string { return strings.TrimSpace(m.form.inputs[i].Value()) }
	port := 0 // blank: 22, or what ~/.ssh/config says
	if s := get(3); s != "" {
		var err error
		if port, err = strconv.Atoi(s); err != nil || port < 1 || port > 65535 {
			m.err = fmt.Errorf("port must be a number from 1 to 65535")
			return m, nil
		}
	}
	b := config.Bookmark{
		Name:       get(0),
		User:       get(1),
		Host:       get(2),
		Port:       port,
		RemotePath: get(4),
		Identity:   get(5),
		JumpHost:   get(6),
		SSHAlias:   get(7),
	}
	if b.Host == "" && b.SSHAlias == "" {
		m.err = fmt.Errorf("host or ssh_config alias is required")
		return m, nil
	}
	var err error
	if m.form.editIndex < 0 {
		err = m.cfg.AddBookmark(b)
	} else {
		err = m.cfg.ReplaceBookmark(m.cfg.Bookmarks[m.form.editIndex], b)
	}
	if err != nil {
		m.err = err
		return m, nil
	}
	m.bmCursor = max(slices.Index(m.cfg.Bookmarks, b), 0) // other windows may have moved it
	m.err = nil
	m.screen = screenBookmarks
	return m, nil
}

func (m model) viewForm() string {
	var b strings.Builder
	title := "new bookmark"
	if m.form.editIndex >= 0 {
		title = "edit bookmark"
	}
	fmt.Fprintf(&b, "%s\n\n", titleStyle.Render("rtr — "+title))
	for i, label := range formLabels {
		marker := "  "
		if i == m.form.focus {
			marker = cursorStyle.Render("▸ ")
		}
		fmt.Fprintf(&b, "%s%-16s %s\n", marker, label+":", m.form.inputs[i].View())
	}
	b.WriteString("\n")
	if m.err != nil {
		fmt.Fprintf(&b, "%s%s\n\n", errStyle.Render("error: "), util.Printable(m.err.Error()))
	}
	b.WriteString(helpStyle.Render(helpForm))
	return b.String()
}

func portStr(p int) string {
	if p == 0 {
		return ""
	}
	return strconv.Itoa(p)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
