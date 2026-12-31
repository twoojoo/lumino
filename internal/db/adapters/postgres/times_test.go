package postgres

import (
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/sqlx"
)

func TestSpecialTimes(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("", 2*3600+56)
	defer func() { time.Local = saved }()
	for _, c := range []struct {
		s    string
		k    db.Kind
		want string // "" = not special
	}{
		{"infinity", db.KindDate, "infinity"},
		{"-Infinity", db.KindTimestampTZ, "-infinity"},
		{"0044-03-15 BC", db.KindDate, "0044-03-15 BC"},
		{"0044-03-15 bc", db.KindTimestamp, "0044-03-15 00:00:00 BC"},
		{"0001-02-29 BC", db.KindDate, "0001-02-29 BC"}, // leap
		{"0002-02-29 BC", db.KindDate, ""},
		{"0000-01-01 BC", db.KindDate, ""},
		{"0044-13-15 BC", db.KindDate, ""},
		{"0044-03-15 10:00:01.5 BC", db.KindTimestamp, "0044-03-15 10:00:01.5 BC"},
		{"0044-03-15 10:00:00 +05:00 BC", db.KindTimestampTZ, "0044-03-15 10:00:00 +05:00 BC"},
		{"0044-03-15 10:00:56 BC", db.KindTimestampTZ, "0044-03-15 10:00:00 +02:00 BC"}, // local
		{"2024-03-15", db.KindDate, ""},
	} {
		if got, ok := specialTime(c.s, c.k); got != c.want || ok != (c.want != "") {
			t.Errorf("%s (%v) = %q %v, want %q", c.s, c.k, got, ok, c.want)
		}
	}
}

func TestSplitRule(t *testing.T) {
	rule := "CREATE OR REPLACE RULE r AS ON UPDATE TO t DO ALSO (SELECT f(1); DELETE FROM u; )"
	for s, want := range map[string]int{rule + "; SELECT 1": 2, "SELECT (1; SELECT 2": 2, "CREATE RULE r AS ON DELETE TO t DO INSTEAD NOTHING; SELECT 1; SELECT 2": 3} {
		if got := sqlx.Split(s, &LexOptions); len(got) != want {
			t.Errorf("%s: %d statements %+v, want %d", s, len(got), got, want)
		}
	}
	if got := sqlx.Split(rule+"; SELECT 1", &LexOptions); got[0].Text != rule {
		t.Errorf("%q", got[0].Text)
	}
}
