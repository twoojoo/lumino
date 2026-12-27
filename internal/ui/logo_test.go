package ui

import "testing"

// Every theme and size finds its embedded drawing, with the proportions of
// the wordmark (a missing file would be a 1×1 placeholder, so a square).
func TestWordmark(t *testing.T) {
	for _, light := range []bool{false, true} {
		for _, px := range []int{24, wordmarkSmallMax, wordmarkSmallMax + 1, 160} {
			op := wordmarkAt(wordmarkKey{light: light, px: px})
			s := op.Size()
			if s.Y != px || s.X < 3*px || s.X > 5*px {
				t.Errorf("light %v, %d px: size %v", light, px, s)
			}
		}
	}
}
