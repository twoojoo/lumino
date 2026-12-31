//go:build integration

package conformance

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// The DDL of a table, a view and a procedure recreates them as they were.
func TestFirebirdRegressDDL(t *testing.T) {
	conn, s := fbRegressConn(t)
	ctx := context.Background()
	drop := func() {
		for _, q := range []string{`DROP VIEW "Lumino hv"`, `DROP PROCEDURE LUMINO_HP`, `DROP FUNCTION LUMINO_HF`, `DROP TABLE "Lumino ht"`, `DROP TABLE LUMINO_HG`} {
			if res, err := s.Execute(ctx, q); err == nil {
				res.Close()
			}
		}
	}
	drop()
	t.Cleanup(drop)
	for _, q := range []string{
		`CREATE TABLE "Lumino ht" ("First Name" VARCHAR(20) COLLATE UNICODE_CI, "ñ" INTEGER, W VARCHAR(5) CHARACTER SET WIN1252 DEFAULT 'x' NOT NULL COLLATE WIN_PTBR,
  N BLOB SUB_TYPE TEXT CHARACTER SET NONE, ARR INTEGER [1:3, 0:4], CONSTRAINT "ck 1" CHECK ("ñ" > 0))`,
		`CREATE INDEX "Lumino h1" ON "Lumino ht" ("First Name")`,
		`CREATE INDEX "Lumino h2" ON "Lumino ht" COMPUTED BY (UPPER("First Name"))`,
		`CREATE INDEX "Lumino h3" ON "Lumino ht" ("ñ") WHERE "ñ" > 5`,
		`CREATE UNIQUE DESCENDING INDEX "Lumino h4" ON "Lumino ht" ("ñ", W)`,
		`ALTER INDEX "Lumino h4" INACTIVE`,
		`COMMENT ON COLUMN "Lumino ht"."ñ" IS 'it''s'`,
		`CREATE GLOBAL TEMPORARY TABLE LUMINO_HG (A INTEGER) ON COMMIT PRESERVE ROWS`,
		`CREATE VIEW "Lumino hv" ("A b") AS SELECT "First Name" FROM "Lumino ht"`,
		`CREATE TRIGGER LUMINO_HT FOR "Lumino hv" BEFORE INSERT AS BEGIN INSERT INTO "Lumino ht" ("First Name") VALUES (NEW."A b"); END`,
		`CREATE PROCEDURE LUMINO_HP (A INTEGER DEFAULT 5, B VARCHAR(10) CHARACTER SET WIN1252 NOT NULL = 'x') RETURNS (C INTEGER) AS BEGIN C = A; SUSPEND; END`,
		`CREATE FUNCTION LUMINO_HF (A INTEGER DEFAULT 5) RETURNS INTEGER DETERMINISTIC AS BEGIN RETURN A; END`,
	} {
		fbExec(t, s, q)
	}
	refs := []db.ObjectRef{{Name: "Lumino ht", Type: db.ObjTable}, {Name: "LUMINO_HG", Type: db.ObjTable}, {Name: "Lumino hv", Type: db.ObjView},
		{Name: "LUMINO_HP", Type: db.ObjProcedure}, {Name: "LUMINO_HF", Type: db.ObjFunction}}
	ddls := func() (out []string) {
		for _, r := range refs {
			ddl, err := conn.Catalog().DDL(ctx, r)
			if err != nil {
				t.Fatalf("%v: %v", r, err)
			}
			out = append(out, ddl)
		}
		return out
	}
	before := ddls()
	for i, wants := range [][]string{
		{`"First Name" VARCHAR(20) COLLATE UNICODE_CI`, `W VARCHAR(5) CHARACTER SET WIN1252 DEFAULT 'x' NOT NULL COLLATE WIN_PTBR`, `CHARACTER SET NONE`,
			`ARR INTEGER [1:3, 0:4]`, `ON "Lumino ht" ("First Name");`, `("ñ") WHERE "ñ" > 5`, `ALTER INDEX "Lumino h4" INACTIVE`, `IS 'it''s'`},
		{"GLOBAL TEMPORARY", "PRESERVE ROWS"}, {"TRIGGER LUMINO_HT"}, {"A INTEGER DEFAULT 5", "CHARACTER SET WIN1252 NOT NULL = 'x'"}, {"A INTEGER DEFAULT 5", "DETERMINISTIC"},
	} {
		for _, w := range wants {
			if !strings.Contains(before[i], w) {
				t.Errorf("DDL lacks %s:\n%s", w, before[i])
			}
		}
	}
	drop()
	for _, ddl := range before {
		if err := dbtest.Load(ctx, conn, ddl); err != nil {
			t.Fatalf("%v\n%s", err, ddl)
		}
	}
	for i, ddl := range ddls() {
		if ddl != before[i] {
			t.Errorf("recreated as\n%s\nwas\n%s", ddl, before[i])
		}
	}
}

// A time keeps its zone when its row is copied.
func TestFirebirdRegressTimeZone(t *testing.T) {
	conn, s := fbRegressConn(t)
	ctx := context.Background()
	drop := func() {
		if res, err := s.Execute(ctx, "DROP TABLE LUMINO_HZ"); err == nil {
			res.Close()
		}
	}
	drop()
	t.Cleanup(drop)
	fbExec(t, s, "CREATE TABLE LUMINO_HZ (ID INTEGER NOT NULL PRIMARY KEY, T TIME WITH TIME ZONE)")
	fbExec(t, s, "INSERT INTO LUMINO_HZ VALUES (1, TIME '10:11:12.5 +02:00')")
	cols, rows, err := dbtest.Query(ctx, s, "SELECT * FROM LUMINO_HZ")
	if err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(rows[0][1], cols[1].Kind); got != "10:11:12.5 +02:00" {
		t.Errorf("shown as %s", got)
	}
	ref := db.ObjectRef{Name: "LUMINO_HZ", Type: db.ObjTable}
	rows[0][0] = int64(2)
	fbExec(t, s, strings.TrimSuffix(strings.TrimSpace(conn.Language().InsertText(ref, cols, rows[0])), ";"))
	v, err := db.EditValue(rows[0][1], cols[1].Kind, db.KindTime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Apply(ctx, s, conn, ref, []db.Change{{Op: db.OpInsert, Values: []db.ColValue{{Column: "ID", Kind: db.KindInt, Value: int64(3)}, {Column: "T", Kind: db.KindTime, Value: v}}}}); err != nil {
		t.Fatal(err)
	}
	_, rows, err = dbtest.Query(ctx, s, "SELECT DISTINCT CAST(T AS VARCHAR(50)) FROM LUMINO_HZ")
	if err != nil || len(rows) != 1 {
		t.Errorf("zone changed: %v %v", rows, err)
	}
}

// Old dates have offsets with seconds in regional zones: their literals and
// the rows copied keep the instant.
func TestFirebirdRegressOldOffset(t *testing.T) {
	conn, s := fbRegressConn(t)
	ctx := context.Background()
	cols, rows, err := dbtest.Query(ctx, s, "SELECT TIMESTAMP '1850-01-01 10:00:00 Europe/Rome' T FROM RDB$DATABASE")
	if err != nil {
		t.Fatal(err)
	}
	if _, off := rows[0][0].(time.Time).Zone(); off%60 == 0 {
		t.Skipf("offset %d has no seconds", off)
	}
	lit := db.DialectOf(conn).Literal(rows[0][0], cols[0].Kind)
	_, rows, err = dbtest.Query(ctx, s, "SELECT COUNT(*) FROM RDB$DATABASE WHERE "+lit+" = TIMESTAMP '1850-01-01 10:00:00 Europe/Rome'")
	if err != nil || db.FormatValue(rows[0][0], db.KindInt) != "1" {
		t.Errorf("%s is another instant (%v)", lit, err)
	}
}
