//go:build integration

package conformance

import (
	"context"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// real values were widened and rows with a time in the key couldn't be edited.
func TestMSSQLRegressRealAndTimeKey(t *testing.T) {
	conn, s := msrOpen(t, "")
	msrSchema(t, s, "rt")
	pgrExec(t, s, "CREATE TABLE lumino_regress.rt (tm time(7) PRIMARY KEY, r real)")
	pgrExec(t, s, "INSERT INTO lumino_regress.rt VALUES ('10:11:12.1234567', 0.1), ('10:11:12', 0.2)")
	cols, rows, err := dbtest.Query(context.Background(), s, "SELECT tm, r FROM lumino_regress.rt ORDER BY r")
	if err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(rows[0][1], cols[1].Kind); got != "0.1" {
		t.Errorf("real shown as %s", got)
	}
	ref := db.ObjectRef{Schema: "lumino_regress", Name: "rt", Type: db.ObjTable}
	for _, r := range rows {
		if _, err := db.Apply(context.Background(), s, conn, ref, []db.Change{{Op: db.OpUpdate, Key: []db.ColValue{{Column: "tm", Kind: cols[0].Kind, Value: r[0]}},
			Values: []db.ColValue{{Column: "r", Kind: db.KindFloat, Value: 5.0}}}}); err != nil {
			t.Errorf("update: %v", err)
		}
	}
}

// The DDL named alias types without schema and quotes, and left out
// collations, sparse columns, disabled constraints and triggers, and the
// triggers of views.
func TestMSSQLDDLRegressTableState(t *testing.T) {
	conn, s := msrOpen(t, "")
	drop := func() {
		_, _, _ = dbtest.Query(context.Background(), s, "DROP VIEW IF EXISTS lumino_regress.vw; DROP TABLE IF EXISTS lumino_regress.st; DROP TYPE IF EXISTS lumino_regress.[Al ias]")
	}
	drop()
	msrSchema(t, s, "st")
	t.Cleanup(drop)
	for _, q := range []string{
		"CREATE TYPE lumino_regress.[Al ias] FROM int NOT NULL",
		`CREATE TABLE lumino_regress.st (id int CONSTRAINT st_pk PRIMARY KEY, al lumino_regress.[Al ias], c varchar(20) COLLATE Latin1_General_BIN2 NOT NULL,
		 sp int SPARSE, up int CONSTRAINT st_fk REFERENCES lumino_regress.st (id), CONSTRAINT st_ck CHECK (id > 0))`,
		"ALTER TABLE lumino_regress.st NOCHECK CONSTRAINT st_fk",
		"ALTER TABLE lumino_regress.st NOCHECK CONSTRAINT st_ck",
		"CREATE TRIGGER lumino_regress.st_trg ON lumino_regress.st AFTER INSERT AS SELECT 1 AS x",
		"DISABLE TRIGGER lumino_regress.st_trg ON lumino_regress.st",
		"CREATE VIEW lumino_regress.vw AS SELECT 1 AS id",
		"CREATE TRIGGER lumino_regress.vtrg ON lumino_regress.vw INSTEAD OF INSERT AS SELECT 1 AS x",
	} {
		pgrExec(t, s, q)
	}
	ti, err := conn.Catalog().Table(context.Background(), db.ObjectRef{Schema: "lumino_regress", Name: "st", Type: db.ObjTable})
	if err != nil {
		t.Fatal(err)
	}
	if ti.Columns[1].Kind != db.KindInt {
		t.Errorf("alias type of kind %v", ti.Columns[1].Kind)
	}
	v, err := conn.Catalog().DDL(context.Background(), db.ObjectRef{Schema: "lumino_regress", Name: "vw", Type: db.ObjView})
	if err != nil || !strings.Contains(v, "CREATE TRIGGER lumino_regress.vtrg") {
		t.Errorf("view: %v\n%s", err, v)
	}
	mdrRoundTrip(t, conn, s, "st", []string{"al lumino_regress.[Al ias] NOT NULL", "COLLATE Latin1_General_BIN2 NOT NULL", "sp int SPARSE NULL",
		"NOCHECK CONSTRAINT st_fk", "NOCHECK CONSTRAINT st_ck", "DISABLE TRIGGER lumino_regress.st_trg"}, nil)
}
