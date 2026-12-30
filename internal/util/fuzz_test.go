package util

import (
	"regexp"
	"testing"
)

var humanRe = regexp.MustCompile(`^(-?\d+B|\d{1,4}\.\d[KMGTPE])$`)

func FuzzHumanBytes(f *testing.F) {
	for _, n := range []int64{0, -1, 1023, 1024, 1<<20 - 1, 1<<63 - 1, -1 << 63} {
		f.Add(n)
	}
	f.Fuzz(func(t *testing.T, n int64) {
		if s := HumanBytes(n); !humanRe.MatchString(s) {
			t.Errorf("HumanBytes(%d) = %q", n, s)
		}
	})
}
