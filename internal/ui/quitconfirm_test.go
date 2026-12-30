package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The quit prompt's sentence must wrap only where the box runs out of room: a
// line break is legitimate only if the next word would not have fitted.
func TestQuitConfirmBoxWrapsToWidth(t *testing.T) {
	for _, width := range []int{40, 49, 54, 55, 80} {
		m := model{width: width, transfers: []*xfer{{}, {}, {}}}
		boxLines := strings.Split(ansi.Strip(m.quitConfirmBox()), "\n")
		room := ansi.StringWidth(boxLines[0]) - 4 // borders and padding

		var text []string
		for _, l := range boxLines[2:] { // skip the border and title
			l = strings.TrimSpace(strings.Trim(l, "│"))
			if l == "" {
				break
			}
			text = append(text, l)
		}
		want := "3 still running — they'll keep running in the background and reappear next launch."
		if got := strings.Join(text, " "); got != want {
			t.Errorf("width %d: text = %q, want %q", width, got, want)
		}
		for i := 1; i < len(text); i++ {
			next := strings.Fields(text[i])[0]
			if ansi.StringWidth(text[i-1]+" "+next) <= room {
				t.Errorf("width %d: line %q broke early; %q still fits in %d columns", width, text[i-1], next, room)
			}
		}
	}
}
