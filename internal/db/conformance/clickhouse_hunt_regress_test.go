//go:build integration

package conformance

import (
	"context"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// Names with a backslash or a question mark can be browsed and edited, and
// what a cell shows is what filters look for and what copies of the row write.
func TestClickHouseRegressNamesAndValues(t *testing.T) {
	conn, s := chRegressConn(t)
	ctx := context.Background()
	const table = "`lumino_reg\\\\b?`.t"
	chExec(t, s, "DROP DATABASE IF EXISTS `lumino_reg\\\\b?`")
	t.Cleanup(func() { chExec(t, s, "DROP DATABASE IF EXISTS `lumino_reg\\\\b?`") })
	chExec(t, s, "CREATE DATABASE `lumino_reg\\\\b?`")
	chExec(t, s, "CREATE TABLE "+table+` (id UInt64, big Int256, de Decimal(38, 10), f4 Float32, f8 Float64, d Date, d32 Date32,
  a Array(String), n Array(Nullable(Int32)), m Map(String, Int32), js JSON, `+"`q?` String, `b\\\\s` String) ENGINE = MergeTree ORDER BY id")
	chExec(t, s, "INSERT INTO "+table+` VALUES (1, '-115792089237316195423570985008687907853269984665640564039457', '1234567890123456789012345678.0123456789',
  0.1, 0.1, '2024-02-29', '1925-01-01', ['a\'b', 'c"\\d'], [1, NULL], {'k': 1}, '{"a": {"b": 1}}', 'q?', 'bs')`)

	ref := db.ObjectRef{Schema: "lumino_reg\\b?", Name: "t", Type: db.ObjTable}
	ti, err := conn.Catalog().Table(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	cols, rows, err := dbtest.Query(ctx, s, "SELECT * FROM "+table)
	if err != nil {
		t.Fatal(err)
	}
	row := rows[0]
	if got := db.FormatValue(row[10], cols[10].Kind); got != `{"a":{"b":1}}` {
		t.Errorf("JSON shown as %s", got)
	}
	d := db.DialectOf(conn)
	count := func(where string) any {
		_, got, err := dbtest.Query(ctx, s, "SELECT toInt64(count()) FROM "+table+" WHERE "+where)
		if err != nil {
			return err
		}
		return got[0][0]
	}
	insert := db.Change{Op: db.OpInsert}
	for i, c := range ti.Columns {
		if c.Name != "js" {
			if n := count(d.Quote(c.Name) + " = " + d.Literal(row[i], c.Kind)); n != int64(1) {
				t.Errorf("filter on %s: %v", c.Name, n)
			}
		}
		insert.Values = append(insert.Values, db.ColValue{Column: c.Name, Kind: c.Kind, Value: row[i]})
	}

	// copies: as text, then as a new row of the grid
	chExec(t, s, conn.Language().InsertText(ref, cols, row))
	if _, err := db.Apply(ctx, s, conn, ref, []db.Change{insert}); err != nil {
		t.Errorf("insert: %v", err)
	}
	if _, got, err := dbtest.Query(ctx, s, "SELECT DISTINCT toString(tuple(*)) FROM "+table); err != nil || len(got) != 1 {
		t.Errorf("copies differ (%v): %v", err, got)
	}
	if n := count("1"); n != int64(3) {
		t.Errorf("%v rows", n)
	}

	update := db.Change{Op: db.OpUpdate, Key: []db.ColValue{{Column: "id", Kind: db.KindInt, Value: row[0]}},
		Values: []db.ColValue{{Column: "q?", Kind: db.KindText, Value: "new?"}, {Column: "b\\s", Kind: db.KindText, Value: "x"}}}
	if _, err := db.Apply(ctx, s, conn, ref, []db.Change{update}); err != nil {
		t.Errorf("update: %v", err)
	}
	if n := count("`q?` = 'new?' AND `b\\\\s` = 'x'"); n != int64(3) {
		t.Errorf("%v rows updated", n)
	}
}
