package db

import (
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

var (
	coreMy = &sqlx.Options{Backticks: true, HashComments: true, BackslashEscape: true, DoubleQuoteStrings: true, AtParams: true, Delimiter: true, DashSpace: true}
	corePg = &sqlx.Options{DollarQuotes: true, NestedComments: true, EStrings: true}
	coreMs = &sqlx.Options{Brackets: true, AtParams: true, GoBatches: true, NestedComments: true}
)

// Functions with effects are found however their name is written.
func TestClassifySideEffectNames(t *testing.T) {
	for _, q := range []string{
		"SELECT pg_catalog.pg_terminate_backend(42)",
		`SELECT "pg_terminate_backend"(42)`,
		`SELECT pg_catalog."pg_terminate_backend" (42)`,
		"SELECT pg_catalog.setval('s', 1)",
		"SELECT pg_notify('c', 'x')",
		"SELECT pg_stat_reset()",
		"SELECT pg_try_advisory_xact_lock(1)",
	} {
		if k := Classify(q, corePg); k != StmtWrite {
			t.Errorf("%q: %v", q, k)
		}
	}
	for _, q := range []string{`SELECT "setval" FROM t`, "SELECT t.setval FROM t", "SELECT 'setval' (1)"} {
		if k := Classify(q, corePg); k != StmtRead {
			t.Errorf("%q: %v", q, k)
		}
	}
}

// Settings that lift the read-only mode of a session are not plain settings.
func TestClassifyLiftReadOnly(t *testing.T) {
	for q, o := range map[string]*sqlx.Options{
		"SET @@transaction_read_only = 0":           coreMy,
		"SET @@session.transaction_read_only = 0":   coreMy,
		"SET @@tx_read_only = 0":                    coreMy,
		"SET @@`transaction_read_only` = 0":         coreMy,
		"SET `transaction_read_only` = 0":           coreMy,
		`SET "default_transaction_read_only" = off`: corePg,
		"RESET ALL": corePg,
	} {
		if k := Classify(q, o); k != StmtWrite {
			t.Errorf("%q: %v", q, k)
		}
	}
	for q, o := range map[string]*sqlx.Options{"SET @@sort_buffer_size = 1": coreMy, "SET @x = 1": coreMy, "RESET search_path": corePg, `SET search_path TO "all"`: corePg} {
		if k := Classify(q, o); k != StmtSession {
			t.Errorf("%q: %v", q, k)
		}
	}
}

// RESET of MySQL acts on the server; DISCARD ALL of PostgreSQL resets the
// read-only mode.
func TestClassifyServerReset(t *testing.T) {
	for _, q := range []string{"RESET MASTER", "RESET BINARY LOGS AND GTIDS", "RESET REPLICA ALL", "RESET SLAVE"} {
		if k := Classify(q, coreMy); k != StmtDestructive {
			t.Errorf("%q: %v", q, k)
		}
	}
	for q, o := range map[string]*sqlx.Options{"RESET QUERY CACHE": coreMy, "RESET CLUSTER SETTING x": corePg, "DISCARD ALL": corePg} {
		if k := Classify(q, o); !k.Modifies() {
			t.Errorf("%q: %v", q, k)
		}
	}
}

// The statements following a SHOW or EXPLAIN count too.
func TestClassifyAfterReport(t *testing.T) {
	for q, want := range map[string]StmtKind{
		"EXPLAIN SELECT 1; DROP TABLE t":                    StmtDestructive,
		"SHOW search_path; DELETE FROM t":                   StmtDestructive,
		"EXPLAIN SELECT 1; UPDATE t SET a = 1 WHERE id = 1": StmtWrite,
		"EXPLAIN DELETE FROM t;":                            StmtRead,
		"SHOW a; SHOW b":                                    StmtRead,
	} {
		if k := Classify(q, corePg); k != want {
			t.Errorf("%q: %v, want %v", q, k, want)
		}
	}
}

func TestUnfilteredAfterSetOn(t *testing.T) {
	for q, want := range map[string]bool{
		"SET NOCOUNT ON\nDELETE FROM t":                                                     true,
		"SET NOCOUNT ON UPDATE t SET a = 1":                                                 true,
		"SET NOCOUNT ON DELETE FROM t WHERE a = 1":                                          false,
		"IF 1 = 1 CREATE TABLE t (a int REFERENCES u ON DELETE CASCADE ON UPDATE SET NULL)": false,
		"IF 1 = 1 CREATE TABLE t (a int REFERENCES u ON DELETE NO ACTION)":                  false,
	} {
		if got := Unfiltered(q, coreMs); got != want {
			t.Errorf("%q: %v", q, got)
		}
	}
}

// Local mean time offsets have seconds (year 1 in most zones): the text
// must still be the same instant.
func TestFormatTimeOffsetSeconds(t *testing.T) {
	lmt := time.FixedZone("LMT", 49*60+56)
	for _, want := range []time.Time{
		time.Date(1, 1, 1, 0, 49, 56, 0, lmt),
		time.Date(1850, 6, 1, 12, 0, 0, 5000, time.FixedZone("", -(3*3600+30*60+52))),
		time.Date(2024, 6, 1, 12, 0, 0, 0, time.FixedZone("", 2*3600)),
	} {
		s := FormatTime(want, KindTimestampTZ)
		got, err := ParseTime(s, KindTimestampTZ)
		if err != nil || !got.Equal(want) {
			t.Errorf("%v → %q → %v %v", want, s, got, err)
		}
	}
}

// The offset PostgreSQL prints for whole hours.
func TestParseTimeHourOffset(t *testing.T) {
	for _, s := range []string{"2024-06-01 12:00:00+02", "2024-06-01 12:00:00.000 +02", "2024-06-01T12:00:00+02"} {
		got, err := ParseTime(s, KindTimestampTZ)
		if err != nil || !got.Equal(time.Date(2024, 6, 1, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("%q: %v %v", s, got, err)
		}
	}
}

// A column without time zone gets the time as typed (and reviewed): drivers
// converting to their own zone must not see the offset.
func TestChangeDropsOffset(t *testing.T) {
	d := &BaseDialect{ID: "mysql", QuoteL: "`", QuoteR: "`"}
	for text, k := range map[string]Kind{"2024-01-01T00:30:00+02:00": KindTimestamp, "2024-01-01 00:30:00 +02:00": KindDate} {
		v, err := ParseValue(text, k)
		if err != nil {
			t.Fatal(err)
		}
		ch := Change{Op: OpUpdate, Key: []ColValue{{Column: "id", Kind: KindInt, Value: int64(1)}}, Values: []ColValue{{Column: "a", Kind: k, Value: v}}}
		_, args := BuildChange(d, ObjectRef{Name: "t"}, ch, false)
		if got := args[0].(time.Time).UTC(); !got.Equal(time.Date(2024, 1, 1, 0, 30, 0, 0, time.UTC)) {
			t.Errorf("%s: bound as %v, reviewed as %s", text, got, d.Literal(v, k))
		}
	}
	v, _ := ParseValue("2024-01-01T00:30:00+02:00", KindTimestampTZ)
	_, args := BuildChange(d, ObjectRef{Name: "t"}, Change{Values: []ColValue{{Column: "a", Kind: KindTimestampTZ, Value: v}}}, false)
	if got := args[0].(time.Time); !got.Equal(time.Date(2023, 12, 31, 22, 30, 0, 0, time.UTC)) {
		t.Errorf("timestamptz: %v", got)
	}
}

// Columns without a type (SQLite) keep the type of the values copied to them.
func TestEditValueUntyped(t *testing.T) {
	for k, v := range map[Kind]any{KindInt: int64(5), KindFloat: 1.5} {
		if got, err := EditValue(v, k, KindOther); err != nil || got != v {
			t.Errorf("%#v copied as %#v (%v)", v, got, err)
		}
	}
	for _, from := range []Kind{KindBytes, KindOther} {
		v, err := EditValue([]byte{0, 0xff}, from, KindOther)
		if b, ok := v.([]byte); err != nil || !ok || string(b) != "\x00\xff" {
			t.Errorf("from %v: %#v %v", from, v, err)
		}
	}
}

func TestParseVectorNull(t *testing.T) {
	for _, s := range []string{"[1, null]", "null"} {
		if v, err := ParseVector(s); err == nil {
			t.Errorf("%q: %s", s, v)
		}
	}
}

// A comment at the end of the filter or of a statement ends with it.
func TestTrailingComment(t *testing.T) {
	l := NewSQLLanguage(&BaseDialect{ID: "postgres", QuoteL: `"`, QuoteR: `"`, LexOpts: *corePg})
	q, _ := l.Browse(ObjectRef{Name: "t"}, BrowseQuery{Filter: "id > 1 -- old", Sort: []SortKey{{Field: "id"}}})
	var code strings.Builder
	for _, tk := range l.Tokens(q) {
		if tk.Kind != sqlx.TComment {
			code.WriteString(q[tk.Start:tk.End])
		}
	}
	if !strings.Contains(code.String(), "ORDER BY id") {
		t.Errorf("the comment hides the order: %q", q)
	}
	script := l.Terminate("SELECT 1 -- note") + "\n" + l.Terminate("DELETE FROM t WHERE id = 1")
	if st := l.Split(script); len(st) != 2 {
		t.Errorf("%q: %d statements", script, len(st))
	}
	for in, want := range map[string]string{"SELECT 1; -- note": "SELECT 1; -- note", "SELECT '-- x'": "SELECT '-- x';"} {
		if got := l.Terminate(in); got != want {
			t.Errorf("Terminate(%q) = %q", in, got)
		}
	}
}
