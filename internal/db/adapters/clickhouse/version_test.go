package clickhouse

import (
	"testing"
	"time"
)

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		ver  string
		want bool
	}{{"25.8.1.1", true}, {"25.6.2", true}, {"25.5.9", false}, {"26.1", true}, {"24.12.1", false}, {"", false}, {"x.y", false}} {
		if got := versionAtLeast(c.ver, 25, 6); got != c.want {
			t.Errorf("versionAtLeast(%q) = %v", c.ver, got)
		}
	}
}

func TestFormatTime(t *testing.T) {
	for d, want := range map[time.Duration]string{
		13*time.Hour + 14*time.Minute + 15*time.Second:          "13:14:15",
		-(100*time.Hour + time.Second):                          "-100:00:01",
		time.Hour + 500*time.Millisecond:                        "01:00:00.5",
		2*time.Minute + 3*time.Second + 123456*time.Microsecond: "00:02:03.123456",
	} {
		if got := formatTime(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}
