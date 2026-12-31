//go:build integration

package conformance

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// What a row holds is what its INSERT writes: binary data in text columns,
// numbers as text in columns without a type, infinities, UTC offsets.
func TestSQLiteRegressStoredValues(t *testing.T) {
	conn := scrConn(t,
		"CREATE TABLE a (id INTEGER PRIMARY KEY, t TEXT, j JSON, x, r REAL, d TIMESTAMP, b BLOB)",
		"CREATE TABLE b (id INTEGER PRIMARY KEY, t TEXT, j JSON, x, r REAL, d TIMESTAMP, b BLOB)",
		"INSERT INTO a VALUES (1, 'a', '{}', 1, 1.5, '2024-01-01 10:00:00', 'text')",
		"INSERT INTO a VALUES (2, x'ff00', jsonb('{\"a\":1}'), '2', 9e999, '2024-01-01 10:00:00+02:00', x'ff')",
		"INSERT INTO a VALUES (3, x'616263', NULL, '1e3', -9e999, '2024-01-01 10:00:00.5-05:00', x'')",
	)
	ctx := context.Background()
	s, err := conn.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ref := db.ObjectRef{Schema: "main", Name: "b", Type: db.ObjTable}
	ti := scrTable(t, conn, "a")
	const diff = "SELECT count(*) FROM a JOIN b USING (id) WHERE a.t IS NOT b.t OR a.j IS NOT b.j OR a.x IS NOT b.x OR a.r IS NOT b.r OR a.d IS NOT b.d OR a.b IS NOT b.b"
	copyRows := func(name string, cols []db.Column, rows []db.Row) {
		t.Helper()
		if len(rows) != 3 {
			t.Fatalf("%s: %d rows", name, len(rows))
		}
		sqliteExec(t, s, "DELETE FROM b")
		for _, r := range rows {
			sqliteExec(t, s, strings.TrimSuffix(conn.Language().InsertText(ref, cols, r), ";"))
		}
		if _, got, err := dbtest.Query(ctx, s, diff); err != nil || got[0][0] != int64(0) {
			_, got, _ := dbtest.Query(ctx, s, "SELECT id, quote(t), quote(j), quote(x), quote(r), quote(d), quote(b) FROM b")
			t.Errorf("%s: rows changed (%v): %v", name, err, got)
		}
	}
	cols, rows, err := dbtest.Query(ctx, s, "SELECT * FROM a ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	copyRows("plain", cols, rows)
	if got := db.FormatValue(rows[1][5], cols[5].Kind); got != "2024-01-01 10:00:00+02:00" {
		t.Errorf("offset lost: %s", got)
	}
	if rows[1][4] != math.Inf(1) {
		t.Errorf("infinity read as %v", rows[1][4])
	}
	b, ok := conn.Language().(db.DeferredLanguage).BrowseDeferred(ti.Ref, db.BrowseQuery{Columns: ti.Columns, Sort: []db.SortKey{{Field: "id"}}}, ti.PrimaryKey)
	if !ok {
		t.Fatal("not deferred")
	}
	res, err := s.Execute(ctx, b.SQL)
	if err != nil {
		t.Fatal(err)
	}
	w, err := b.Wrap(res)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err = w.Fetch(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	cols = w.Columns()
	w.Close()
	copyRows("table view", cols, rows)
}

// A row whose key is a time with an offset is still found.
func TestSQLiteRegressOffsetKey(t *testing.T) {
	conn := scrConn(t,
		"CREATE TABLE k (at TIMESTAMP PRIMARY KEY, v TEXT)",
		"INSERT INTO k VALUES ('2024-01-01T10:00:00+02:00', 'a'), ('2024-01-01 10:00:00', 'b')",
	)
	ctx := context.Background()
	s, _ := conn.Session(ctx)
	defer s.Close()
	cols, rows, err := dbtest.Query(ctx, s, "SELECT at FROM k WHERE v = 'a'")
	if err != nil {
		t.Fatal(err)
	}
	ch := db.Change{Op: db.OpUpdate, Key: []db.ColValue{{Column: "at", Kind: cols[0].Kind, Value: rows[0][0]}},
		Values: []db.ColValue{{Column: "v", Kind: db.KindText, Value: "c"}}}
	if _, err := db.Apply(ctx, s, conn, db.ObjectRef{Schema: "main", Name: "k", Type: db.ObjTable}, []db.Change{ch}); err != nil {
		t.Fatal(err)
	}
	if _, rows, _ = dbtest.Query(ctx, s, "SELECT v FROM k ORDER BY v"); rows[0][0] != "b" || rows[1][0] != "c" {
		t.Errorf("rows %v", rows)
	}
}

// A trigger can have the name of a table: the table's DDL was the trigger's.
func TestSQLiteCatalogRegressTriggerName(t *testing.T) {
	conn := scrConn(t, "CREATE TABLE g (id INT)",
		"CREATE TRIGGER late AFTER INSERT ON g BEGIN SELECT 1; END",
		"CREATE TABLE late (id INTEGER PRIMARY KEY)")
	d, err := conn.Catalog().DDL(context.Background(), db.ObjectRef{Schema: "main", Name: "late", Type: db.ObjTable})
	if err != nil || !strings.HasPrefix(d, "CREATE TABLE late") {
		t.Errorf("%v\n%s", err, d)
	}
}
