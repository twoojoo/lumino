package db

import (
	"testing"
	"time"
)

func TestTTL(t *testing.T) {
	for in, want := range map[string]time.Duration{"": NoTTL, "never": NoTTL, "90": 90 * time.Second, "1h": time.Hour, "1d 12h": 36 * time.Hour,
		"1.5h": 90 * time.Minute, "250ms": 250 * time.Millisecond, "2w": 14 * 24 * time.Hour} {
		if got, err := ParseTTL(in); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"0", "-5", "x", "5y", "h", "1h x", "99999999999999d", "."} {
		if d, err := ParseTTL(bad); err == nil {
			t.Errorf("%q accepted: %v", bad, d)
		}
	}
	for want, d := range map[string]time.Duration{"no expiration": NoTTL, "300ms": 300 * time.Millisecond, "45s": 45 * time.Second,
		"12m 30s": 750 * time.Second, "3h": 3 * time.Hour, "7d 2h": 170 * time.Hour} {
		if got := FormatTTL(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
		if back, err := ParseTTL(want); d >= 0 && (err != nil || back != d) {
			t.Errorf("%q parses back to %v %v", want, back, err)
		}
	}
}
