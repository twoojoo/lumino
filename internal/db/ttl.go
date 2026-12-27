package db

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FormatTTL writes a time to live: "45s", "12m 30s", "3h 5m", "7d 2h".
func FormatTTL(d time.Duration) string {
	switch {
	case d < 0:
		return "no expiration"
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	s := int64(d / time.Second)
	two := func(a int64, ua string, b int64, ub string) string {
		if b == 0 {
			return fmt.Sprintf("%d%s", a, ua)
		}
		return fmt.Sprintf("%d%s %d%s", a, ua, b, ub)
	}
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return two(s/60, "m", s%60, "s")
	case s < 86400:
		return two(s/3600, "h", s%3600/60, "m")
	}
	return two(s/86400, "d", s%86400/3600, "h")
}

// ParseTTL reads a time to live: seconds, or numbers with the units ms, s,
// m, h, d, w ("1d 12h"). "" is NoTTL.
func ParseTTL(s string) (time.Duration, error) {
	t := strings.ToLower(strings.Join(strings.Fields(s), ""))
	if t == "" || t == "never" || t == "-1" || t == "noexpiration" {
		return NoTTL, nil
	}
	bad := fmt.Errorf("%q is not a duration (seconds, or 90s, 15m, 36h, 7d…)", s)
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		t = strconv.FormatInt(n, 10) + "s"
	}
	units := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour,
		"d": 24 * time.Hour, "w": 7 * 24 * time.Hour}
	var total float64
	for t != "" {
		i := strings.IndexFunc(t, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
		if i <= 0 {
			return 0, bad
		}
		n, err := strconv.ParseFloat(t[:i], 64)
		if err != nil {
			return 0, bad
		}
		t = t[i:]
		j := strings.IndexFunc(t, func(r rune) bool { return r >= '0' && r <= '9' })
		if j < 0 {
			j = len(t)
		}
		u, ok := units[t[:j]]
		if !ok {
			return 0, bad
		}
		total += n * float64(u)
		t = t[j:]
	}
	if total < float64(time.Millisecond) || total > float64(200*365*24*time.Hour) {
		return 0, bad
	}
	return time.Duration(total), nil
}
