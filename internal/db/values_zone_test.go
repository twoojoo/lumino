package db_test

import (
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// Timestamps with time zone typed without an offset are in the zone they are
// shown in, daylight saving time included.
func TestParseValueIn(t *testing.T) {
	rome, err := time.LoadLocation("Europe/Rome")
	if err != nil {
		t.Skip(err)
	}
	for _, c := range []struct {
		text string
		kind db.Kind
		want string
	}{
		{"2024-01-10 10:00:00", db.KindTimestampTZ, "2024-01-10T10:00:00+01:00"},
		{"2024-07-10 10:00", db.KindTimestampTZ, "2024-07-10T10:00:00+02:00"},
		{"2024-07-10", db.KindTimestampTZ, "2024-07-10T00:00:00+02:00"},
		{"2024-07-10 10:00:00 +05:00", db.KindTimestampTZ, "2024-07-10T10:00:00+05:00"},
		{"2024-07-10T10:00:00Z", db.KindTimestampTZ, "2024-07-10T10:00:00Z"},
		{"2024-07-10 10:00:00", db.KindTimestamp, "2024-07-10T10:00:00Z"},
		{"2024-07-10", db.KindDate, "2024-07-10T00:00:00Z"},
	} {
		v, err := db.ParseValueIn(c.text, c.kind, rome)
		if err != nil {
			t.Errorf("%s: %v", c.text, err)
			continue
		}
		if got := v.(time.Time).Format(time.RFC3339); got != c.want {
			t.Errorf("%s (%v) = %s, want %s", c.text, c.kind, got, c.want)
		}
	}
	// the text of a value read in that zone is the same instant
	at := time.Date(2024, 7, 10, 8, 0, 0, 0, time.UTC)
	v, err := db.EditValueIn("2024-07-10 10:00:00", db.KindText, db.KindTimestampTZ, rome)
	if err != nil || !v.(time.Time).Equal(at) {
		t.Errorf("text cell: %v %v", v, err)
	}
}
