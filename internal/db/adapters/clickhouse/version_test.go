package clickhouse

import "testing"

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
