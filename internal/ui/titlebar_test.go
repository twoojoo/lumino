package ui

import "testing"

func TestSearchBoxSpan(t *testing.T) {
	for _, c := range []struct {
		name         string
		win, lo, hi  int
		wantX, wantW int
	}{
		{"centered", 1440, 280, 1100, 510, 420},
		{"moved left of the buttons", 1100, 280, 750, 330, 420},
		{"moved right of a wide sidebar", 1440, 600, 1100, 600, 420},
		{"narrowed", 950, 280, 600, 280, 320},
		{"icon", 860, 440, 520, 440, 36},
		{"no room", 860, 440, 470, 440, 0},
		{"overlapping sides", 860, 440, 400, 440, 0},
	} {
		x, w := searchBoxSpan(c.win, c.lo, c.hi, 420, 90, 36)
		if x != c.wantX || w != c.wantW {
			t.Errorf("%s: got %d+%d, want %d+%d", c.name, x, w, c.wantX, c.wantW)
		}
		if w > 0 && (x < c.lo || x+w > c.hi) {
			t.Errorf("%s: %d+%d is outside %d-%d", c.name, x, w, c.lo, c.hi)
		}
	}
}
