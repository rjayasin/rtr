package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// keyHelp is one row of the keys popover: the key(s) and what they do.
type keyHelp struct{ keys, desc string }

// keyGroup is a titled block of rows in the keys popover.
type keyGroup struct {
	title string
	rows  []keyHelp
}

// helpGroups lists the shortcuts for the current screen, grouped, with the
// current sort order shown beside the sort keys.
func (m model) helpGroups() []keyGroup {
	transfers := keyGroup{"Transfers panel", []keyHelp{
		{"↑/↓", "select"},
		{"c", "cancel highlighted"},
		{"r", "retry failed"},
		{"x", "clear finished"},
		{"tab/esc", "back"},
	}}
	general := keyGroup{"General", []keyHelp{
		{"?", "toggle keys"},
		{"q", "quit"},
	}}

	if m.screen != screenBrowser {
		return []keyGroup{
			{"Bookmarks", []keyHelp{
				{"↑/↓", "move"},
				{"enter", "connect"},
				{"esc", "cancel connecting"},
				{"n", "new"},
				{"e", "edit"},
				{"d", "delete"},
				{"tab", "focus transfers"},
			}},
			transfers,
			general,
		}
	}

	sort := m.sortMode
	if m.focus == focusLocal {
		sort = m.localSort
	}
	return []keyGroup{
		{"Navigate", []keyHelp{
			{"↑/↓", "move"},
			{"→", "open directory"},
			{"←", "up a directory"},
			{"/", "search"},
			{"r", "refresh, or reconnect"},
			{"tab", "next pane"},
			{"shift+tab", "previous pane"},
			{"esc", "clear filter, selection, or disconnect"},
		}},
		{"Select & transfer", []keyHelp{
			{"x/space", "select"},
			{"a", "select all"},
			{"c", "clear selection"},
			{"enter", "download (remote) / upload (local)"},
		}},
		{"View", []keyHelp{
			{"t/n/s", "sort by time/name/size " + dimStyle.Render("("+sort.String()+")")},
			{".", "toggle hidden files"},
			{"l", "toggle local pane"},
			{"L", "swap remote and local panes"},
			{"~", "toggle compare"},
		}},
		transfers,
		general,
	}
}

// renderKeyGroups lays groups out one above another, with every key column
// padded to the same width so the descriptions line up.
func renderKeyGroups(groups []keyGroup) []string {
	keyW := 0
	for _, g := range groups {
		for _, r := range g.rows {
			keyW = max(keyW, ansi.StringWidth(r.keys))
		}
	}
	var lines []string
	for i, g := range groups {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, okStyle.Render(g.title))
		for _, r := range g.rows {
			lines = append(lines, cursorFileStyle.Render(padRight(r.keys, keyW))+"  "+dimStyle.Render(r.desc))
		}
	}
	return lines
}

// helpBody is the popover's full list of key groups, before scrolling: split
// across two columns when the window is wide enough, so the box stays short.
func (m model) helpBody() []string {
	groups := m.helpGroups()
	single := renderKeyGroups(groups)
	if len(groups) <= 2 {
		return single
	}
	// Split before the group that best balances the two columns' heights.
	split, best := 1, len(single)
	for i := 1; i < len(groups); i++ {
		l, r := len(renderKeyGroups(groups[:i])), len(renderKeyGroups(groups[i:]))
		if h := max(l, r); h < best {
			split, best = i, h
		}
	}
	left, right := renderKeyGroups(groups[:split]), renderKeyGroups(groups[split:])
	leftW := lipgloss.Width(strings.Join(left, "\n"))
	const gutter = 4
	if leftW+gutter+lipgloss.Width(strings.Join(right, "\n"))+4 > m.width {
		return single
	}
	for len(left) < len(right) {
		left = append(left, "")
	}
	for len(right) < len(left) {
		right = append(right, "")
	}
	body := make([]string, len(left))
	for i := range left {
		body[i] = fitLine(left[i], leftW+gutter) + right[i]
	}
	return body
}

// helpChrome is the popover's rows around the scrolling body: the border (2),
// the title and the blank under it (2), and the blank and footer at the end (2).
const helpChrome = 6

// helpBodyRows is how many body lines fit in the window at once.
func (m model) helpBodyRows() int {
	return max(m.height-helpChrome, 3)
}

// helpMaxScroll is the furthest the body can scroll: zero when it all fits.
func (m model) helpMaxScroll() int {
	return max(len(m.helpBody())-m.helpBodyRows(), 0)
}

// scrollHelp moves the popover's body by delta lines, kept within its bounds.
func (m *model) scrollHelp(delta int) {
	m.helpScroll = clamp(m.helpScroll+delta, 0, m.helpMaxScroll())
}

// helpPopover renders every shortcut for the current screen as a bordered box,
// overlaid on the screen like the transfer popover. When the list is taller
// than the window, the body scrolls with ↑/↓ and the footer says so.
func (m model) helpPopover() string {
	body := m.helpBody()
	footer := "? or esc to close"
	if maxScroll := m.helpMaxScroll(); maxScroll > 0 {
		top := clamp(m.helpScroll, 0, maxScroll)
		body = body[top : top+m.helpBodyRows()]
		more := ""
		switch {
		case top == 0:
			more = "↓ more"
		case top == maxScroll:
			more = "↑ more"
		default:
			more = "↑↓ more"
		}
		footer = more + " • ↑/↓ scroll • " + footer
	}

	rows := append([]string{titleStyle.Render("Keys"), ""}, body...)
	rows = append(rows, "", helpStyle.Render(footer))

	textW := 0
	for _, l := range rows {
		textW = max(textW, ansi.StringWidth(l))
	}
	contentW := clamp(textW, 26, max(m.width-4, 26))
	for i, l := range rows {
		rows[i] = ansi.Truncate(l, contentW, "…")
	}
	return boxStyle.Width(contentW + 2).Render(strings.Join(rows, "\n"))
}
