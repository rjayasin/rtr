package ui

import (
	"math/rand/v2"
	"testing"
)

// TestRandomScripts plays random scripts weighted towards key presses on a
// connected browser, which reach deeper UI states than FuzzUI's mutations do in
// a short run. A failure logs its script, ready to add as a FuzzUI seed.
func TestRandomScripts(t *testing.T) {
	for range 10 {
		// A usable window size, then a connection with some listing.
		b := []byte{0x80 + byte(14+rand.IntN(40)), byte(10 + rand.IntN(50)), 0x40, byte(rand.IntN(256))}
		for len(b) < 198 {
			switch r := rand.IntN(100); {
			case r < 75: // key press
				b = append(b, byte(rand.IntN(0x40)))
			case r < 78: // resize
				b = append(b, 0x80+byte(rand.IntN(0x40)), byte(rand.IntN(60)))
			default: // background message
				b = append(b, 0x40+byte(rand.IntN(0x40)), byte(rand.IntN(256)))
			}
		}
		if !t.Run("script", func(t *testing.T) {
			t.Logf("script: %#v", b)
			playScript(t, b)
		}) {
			return
		}
	}
}
