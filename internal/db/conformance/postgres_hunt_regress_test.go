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

// COPY … FROM STDIN waited forever for data nobody sends, and couldn't be
// cancelled; the rows of TO STDOUT were thrown away.
func TestPostgresRegressCopyStdin(t *testing.T) {
	_, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_copy"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".stdin (id int)")
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), "/* load */ COPY "+sch+".stdin (id) FROM STDIN WITH (FORMAT csv)")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "STDIN") {
			t.Fatalf("COPY FROM STDIN: %v", err)
		}
	case <-time.After(5 * time.Second):
		// the session is lost: end its connection so that the test can finish
		_, k := pgrOpen(t, "postgres", nil)
		pgrExec(t, k, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE '/* load */ COPY "+sch+"%'")
		t.Fatal("COPY FROM STDIN hangs")
	}
	if _, err := s.Execute(context.Background(), "COPY (SELECT 1) TO STDOUT"); err == nil {
		t.Error("COPY TO STDOUT dropped its rows silently")
	}
	// a table named stdin is no client copy
	if _, err := s.Execute(context.Background(), "COPY "+sch+".stdin FROM '/nonexistent/x'"); err == nil || !strings.Contains(err.Error(), "could not open file") {
		t.Errorf("server-side COPY: %v", err)
	}
}

// A query repeated after an ALTER TABLE failed with "cached plan must not
// change result type", which also aborted the open transaction.
func TestPostgresRegressAlteredTable(t *testing.T) {
	_, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_plan"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".t (id int)")
	pgrExec(t, s, "INSERT INTO "+sch+".t VALUES (1)")
	pgrExec(t, s, "BEGIN")
	pgrExec(t, s, "SELECT * FROM "+sch+".t")
	pgrExec(t, s, "ALTER TABLE "+sch+".t ADD v text DEFAULT 'new'")
	_, rows, err := dbtest.Query(context.Background(), s, "SELECT * FROM "+sch+".t")
	if err != nil {
		t.Fatalf("same query after ALTER TABLE: %v", err)
	}
	if len(rows) != 1 || len(rows[0]) != 2 {
		t.Errorf("rows %v", rows)
	}
	pgrExec(t, s, "COMMIT")
}

// Values that changed on the way: real widened to double precision, years
// before Christ, offsets with seconds (local mean time). Their literals must
// give the same value back.
func TestPostgresRegressValues(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	saved := time.Local
	time.Local, _ = time.LoadLocation("Europe/Rome")
	defer func() { time.Local = saved }()
	d := db.DialectOf(conn)
	for _, c := range []struct{ expr, want string }{
		{"0.1::float4", "0.1"},
		{"'Infinity'::float4", "+Inf"},
		{"'0044-03-15 BC'::date", "0044-03-15 BC"},
		{"'0001-02-29 BC'::date", "0001-02-29 BC"},
		{"'0044-03-15 10:00:01.5 BC'::timestamp", "0044-03-15 10:00:01.5 BC"},
		{"'0044-03-15 10:00:00+00 BC'::timestamptz", "0044-03-15 10:49:00 +00:49 BC"},
		{"'1860-01-01 00:00:00+00'::timestamptz", "1860-01-01 00:49:00 +00:49"},
	} {
		cols, rows, err := dbtest.Query(context.Background(), s, "SELECT "+c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		v, k := rows[0][0], cols[0].Kind
		if got := db.FormatValue(v, k); got != c.want {
			t.Errorf("%s shown as %s, want %s", c.expr, got, c.want)
		}
		typ := c.expr[strings.LastIndex(c.expr, "::"):]
		lit := d.Literal(v, k)
		if _, rows, err = dbtest.Query(context.Background(), s, "SELECT "+lit+typ+" = "+c.expr); err != nil || rows[0][0] != true {
			t.Errorf("%s: literal %s is another value (%v)", c.expr, lit, err)
		}
	}
}

// "Filter by this value" finds the row of a real, whose literal is no double.
func TestPostgresRegressRealFilter(t *testing.T) { realFilter(t, "postgres") }

func realFilter(t *testing.T, target string) {
	conn, s := pgrOpen(t, target, nil)
	const sch = "pgh_real"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".t (r real, d double precision)")
	pgrExec(t, s, "INSERT INTO "+sch+".t VALUES (0.1, 0.1), (0.5, 0.5), (16777216, 1e300)")
	cols, rows, err := dbtest.Query(context.Background(), s, "SELECT r, d FROM "+sch+".t")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		for i, c := range cols {
			f := conn.Language().EqualsFilter(c.Name, r[i], c.Kind)
			if n := pgrScalar(t, s, "SELECT count(*) FROM "+sch+".t WHERE "+f); n != "1" {
				t.Errorf("%s: %s rows", f, n)
			}
		}
	}
}

// The DDL of a partition repeated the triggers cloned from its parent (so it
// failed) and left out its own constraints and defaults, also in the DDL of
// the parent.
func TestPgCatalogRegressPartitionDDL(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_part"
	pgrSchema(t, s, sch)
	for _, q := range []string{
		`CREATE FUNCTION ` + sch + `.f() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$`,
		`CREATE TABLE ` + sch + `.p (id int, v text DEFAULT 'x', w text DEFAULT 'w', PRIMARY KEY (id), CHECK (id >= 0)) PARTITION BY RANGE (id)`,
		`CREATE TRIGGER trg BEFORE INSERT ON ` + sch + `.p FOR EACH ROW EXECUTE FUNCTION ` + sch + `.f()`,
		`CREATE TABLE ` + sch + `.p1 PARTITION OF ` + sch + `.p (CONSTRAINT own CHECK (id < 7), v DEFAULT 'y' NOT NULL) FOR VALUES FROM (0) TO (10) WITH (fillfactor=50)`,
		`ALTER TABLE ` + sch + `.p1 ALTER w DROP DEFAULT`,
		`CREATE INDEX p1_own ON ` + sch + `.p1 (v)`,
		`CREATE TRIGGER own_trg BEFORE DELETE ON ` + sch + `.p1 FOR EACH ROW EXECUTE FUNCTION ` + sch + `.f()`,
		// attached: its constraints are its own
		`CREATE TABLE ` + sch + `.p2 (id int PRIMARY KEY, v text, w text, CONSTRAINT p_id_check CHECK (id >= 0))`,
		`ALTER TABLE ` + sch + `.p ATTACH PARTITION ` + sch + `.p2 FOR VALUES FROM (10) TO (20)`,
	} {
		pgrExec(t, s, q)
	}
	own := []string{"CONSTRAINT own CHECK (id < 7)", "v DEFAULT 'y'::text NOT NULL", "w DEFAULT NULL", "INDEX p1_own", "TRIGGER own_trg", "WITH (fillfactor=50)"}
	pgcContains(t, pgcDDL(t, conn, sch, "p1", db.ObjTable), own...)
	pgcContains(t, pgcDDL(t, conn, sch, "p", db.ObjTable), own...)
	pgcRoundTrip(t, conn, s, sch, "p1", db.ObjTable, "DROP TABLE "+sch+".p1")
	pgcRoundTrip(t, conn, s, sch, "p2", db.ObjTable, "DROP TABLE "+sch+".p2")
	pgcRoundTrip(t, conn, s, sch, "p", db.ObjTable, "DROP TABLE "+sch+".p")
}

// Row-level security, disabled triggers and storage options were missing
// from the DDL of tables, triggers from the one of views.
func TestPgCatalogRegressTableState(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_state"
	pgrSchema(t, s, sch)
	for _, q := range []string{
		`CREATE FUNCTION ` + sch + `.f() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$`,
		`CREATE TABLE ` + sch + `.r (id int PRIMARY KEY, who text) WITH (fillfactor=70)`,
		`ALTER TABLE ` + sch + `.r ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + sch + `.r FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY "Own rows" ON ` + sch + `.r FOR SELECT USING (who = current_user)`,
		`CREATE POLICY w ON ` + sch + `.r AS RESTRICTIVE FOR INSERT TO pg_monitor, pg_read_all_data WITH CHECK (id > 0)`,
		`CREATE TRIGGER "Dis" BEFORE INSERT ON ` + sch + `.r FOR EACH ROW EXECUTE FUNCTION ` + sch + `.f()`,
		`ALTER TABLE ` + sch + `.r DISABLE TRIGGER "Dis"`,
		`CREATE VIEW ` + sch + `.v AS SELECT id FROM ` + sch + `.r`,
		`CREATE TRIGGER iot INSTEAD OF INSERT ON ` + sch + `.v FOR EACH ROW EXECUTE FUNCTION ` + sch + `.f()`,
	} {
		pgrExec(t, s, q)
	}
	pgcContains(t, pgcDDL(t, conn, sch, "v", db.ObjView), "CREATE TRIGGER iot INSTEAD OF INSERT")
	pgcRoundTrip(t, conn, s, sch, "v", db.ObjView, "DROP VIEW "+sch+".v")
	pgrExec(t, s, "DROP VIEW "+sch+".v")
	pgcContains(t, pgcDDL(t, conn, sch, "r", db.ObjTable), "ENABLE ROW LEVEL SECURITY", "FORCE ROW LEVEL SECURITY",
		`CREATE POLICY "Own rows" ON `+sch+".r FOR SELECT USING", "AS RESTRICTIVE FOR INSERT TO pg_monitor, pg_read_all_data WITH CHECK",
		`DISABLE TRIGGER "Dis"`, "WITH (fillfactor=70)")
	pgcRoundTrip(t, conn, s, sch, "r", db.ObjTable, "DROP TABLE "+sch+".r")
}

// Exported INSERTs of json, jsonb and xml columns failed (binary literals
// cast to jsonb), and a json column lost its duplicate keys and their order.
func TestPostgresRegressInsertText(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_ins"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".a (id int, j json, b jsonb, x xml)")
	pgrExec(t, s, "CREATE TABLE "+sch+".b (LIKE "+sch+".a)")
	pgrExec(t, s, `INSERT INTO `+sch+`.a VALUES (1, '{"b":1,  "a":1,"a":2}', '{"k":"it''s"}', '<a>x</a>')`)
	cols, rows, err := dbtest.Query(context.Background(), s, "SELECT * FROM "+sch+".a")
	if err != nil {
		t.Fatal(err)
	}
	ref := db.ObjectRef{Schema: sch, Name: "b", Type: db.ObjTable}
	pgrExec(t, s, conn.Language().InsertText(ref, cols, rows[0]))
	if pgrScalar(t, s, "SELECT r1::text = r2::text FROM "+sch+".a r1, "+sch+".b r2") != "true" {
		t.Errorf("the copy differs: %s", pgrScalar(t, s, "SELECT r2::text FROM "+sch+".b r2"))
	}
}

// The text of a money value is accepted back (duplicated rows, paste).
func TestPostgresRegressMoney(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_money"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".t (id int PRIMARY KEY, m money)")
	pgrExec(t, s, "INSERT INTO "+sch+".t VALUES (1, -1234.5)")
	cols, rows, err := dbtest.Query(context.Background(), s, "SELECT m FROM "+sch+".t")
	if err != nil {
		t.Fatal(err)
	}
	kind := pgcTable(t, conn, sch, "t").Columns[1].Kind
	v, err := db.EditValue(rows[0][0], cols[0].Kind, kind)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Apply(context.Background(), s, conn, db.ObjectRef{Schema: sch, Name: "t", Type: db.ObjTable}, []db.Change{{Op: db.OpInsert,
		Values: []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(2)}, {Column: "m", Kind: kind, Value: v}}}}); err != nil {
		t.Fatal(err)
	}
	if n := pgrScalar(t, s, "SELECT count(DISTINCT m) FROM "+sch+".t"); n != "1" {
		t.Error("another amount was saved")
	}
}

// infinity and dates before Christ can be typed.
func TestPostgresRegressTypedTimes(t *testing.T) { typedTimes(t, "postgres") }

func typedTimes(t *testing.T, target string) {
	conn, s := pgrOpen(t, target, nil)
	const sch = "pgh_times"
	pgrSchema(t, s, sch)
	pgrExec(t, s, "CREATE TABLE "+sch+".t (id int PRIMARY KEY, d date, ts timestamp, tz timestamptz)")
	pgrExec(t, s, "INSERT INTO "+sch+".t VALUES (1)")
	ref := db.ObjectRef{Schema: sch, Name: "t", Type: db.ObjTable}
	texts := []string{"0044-03-15 BC"}
	if target == "postgres" { // CockroachDB refuses the leap day and can't read infinity back
		texts = append(texts, "0001-02-29 BC", "infinity", "-infinity")
	}
	for _, text := range texts {
		var vals []db.ColValue
		for _, c := range []struct {
			name string
			kind db.Kind
		}{{"d", db.KindDate}, {"ts", db.KindTimestamp}, {"tz", db.KindTimestampTZ}} {
			v, err := db.ParseTyped(conn.Language(), text, c.kind)
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			vals = append(vals, db.ColValue{Column: c.name, Kind: c.kind, Value: v})
		}
		ch := db.Change{Op: db.OpUpdate, Key: []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(1)}}, Values: vals}
		if _, err := db.Apply(context.Background(), s, conn, ref, []db.Change{ch}); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		bound := pgrScalar(t, s, "SELECT d::text || ts::text || tz::text FROM "+sch+".t")
		pgrExec(t, s, "UPDATE "+sch+".t SET d = NULL, ts = NULL, tz = NULL")
		q, _ := db.BuildChange(db.DialectOf(conn), ref, ch, true)
		pgrExec(t, s, q)
		if got := pgrScalar(t, s, "SELECT d::text || ts::text || tz::text FROM "+sch+".t"); got != bound {
			t.Errorf("%s: %s as reviewed, %s as run", text, got, bound)
		}
		cols, rows, err := dbtest.Query(context.Background(), s, "SELECT d, ts FROM "+sch+".t")
		if err != nil || !strings.HasPrefix(db.FormatValue(rows[0][1], cols[1].Kind), strings.TrimSuffix(text, " BC")) || db.FormatValue(rows[0][0], cols[0].Kind) != text {
			t.Errorf("%s read as %v (%v)", text, rows, err)
		}
	}
}

func TestCockroachRegressTypedTimes(t *testing.T) { typedTimes(t, "cockroach") }

func TestCockroachRegressRealFilter(t *testing.T) { realFilter(t, "cockroach") }

// Rules, storage, statistics and grants.
func TestPgCatalogRegressTableExtras(t *testing.T) {
	conn, s := pgrOpen(t, "postgres", nil)
	const sch = "pgh_extras"
	pgrSchema(t, s, sch)
	for _, q := range []string{
		`CREATE TABLE ` + sch + `.x (id serial PRIMARY KEY, "Doc" text, b bytea, a int, c int)`,
		`ALTER TABLE ` + sch + `.x ALTER "Doc" SET STORAGE EXTERNAL, ALTER b SET COMPRESSION pglz, ALTER a SET STATISTICS 500, ALTER c SET (n_distinct = -0.5)`,
		`CREATE STATISTICS ` + sch + `.st (dependencies, ndistinct) ON a, c FROM ` + sch + `.x`,
		`ALTER STATISTICS ` + sch + `.st SET STATISTICS 200`,
		`CREATE RULE keep AS ON DELETE TO ` + sch + `.x WHERE old.a > 5 DO INSTEAD NOTHING`,
		`CREATE RULE "Off" AS ON UPDATE TO ` + sch + `.x DO ALSO (SELECT 1; SELECT 2)`,
		`ALTER TABLE ` + sch + `.x DISABLE RULE "Off"`,
		`GRANT SELECT, INSERT ON ` + sch + `.x TO pg_monitor`,
		`GRANT UPDATE ON ` + sch + `.x TO pg_monitor WITH GRANT OPTION`,
		`GRANT SELECT ("Doc", a) ON ` + sch + `.x TO PUBLIC`,
		`GRANT USAGE ON SEQUENCE ` + sch + `.x_id_seq TO pg_monitor`,
		`CREATE VIEW ` + sch + `.v AS SELECT id, a FROM ` + sch + `.x`,
		`CREATE RULE ins AS ON INSERT TO ` + sch + `.v DO INSTEAD INSERT INTO ` + sch + `.x (a) VALUES (new.a)`,
		`GRANT SELECT ON ` + sch + `.v TO PUBLIC`,
		`CREATE MATERIALIZED VIEW ` + sch + `.m AS SELECT "Doc" FROM ` + sch + `.x`,
		`ALTER MATERIALIZED VIEW ` + sch + `.m ALTER "Doc" SET STATISTICS 50`,
		`CREATE TABLE ` + sch + `.p (id int, t text) PARTITION BY RANGE (id)`,
		`CREATE TABLE ` + sch + `.p1 PARTITION OF ` + sch + `.p FOR VALUES FROM (0) TO (10)`,
		`ALTER TABLE ONLY ` + sch + `.p1 ALTER t SET STORAGE MAIN`,
		`GRANT SELECT ON ` + sch + `.p1 TO pg_monitor`,
	} {
		pgrExec(t, s, q)
	}
	pgcContains(t, pgcDDL(t, conn, sch, "v", db.ObjView), "CREATE RULE ins AS", "GRANT SELECT ON "+sch+".v TO PUBLIC;")
	pgcRoundTrip(t, conn, s, sch, "v", db.ObjView, "DROP VIEW "+sch+".v")
	pgcContains(t, pgcDDL(t, conn, sch, "m", db.ObjMatView), `ALTER MATERIALIZED VIEW `+sch+`.m ALTER COLUMN "Doc" SET STATISTICS 50;`)
	pgcRoundTrip(t, conn, s, sch, "m", db.ObjMatView, "DROP MATERIALIZED VIEW "+sch+".m")
	pgcContains(t, pgcDDL(t, conn, sch, "p", db.ObjTable), "ALTER TABLE ONLY "+sch+".p1 ALTER COLUMN t SET STORAGE MAIN;", "GRANT SELECT ON "+sch+".p1 TO pg_monitor;")
	pgcRoundTrip(t, conn, s, sch, "p", db.ObjTable, "DROP TABLE "+sch+".p")
	pgrExec(t, s, "DROP VIEW "+sch+".v")
	pgrExec(t, s, "DROP MATERIALIZED VIEW "+sch+".m")
	pgcContains(t, pgcDDL(t, conn, sch, "x", db.ObjTable), `ALTER COLUMN "Doc" SET STORAGE EXTERNAL;`, "ALTER COLUMN b SET COMPRESSION pglz;",
		"ALTER COLUMN a SET STATISTICS 500;", "ALTER COLUMN c SET (n_distinct=-0.5);", "CREATE STATISTICS "+sch+".st (ndistinct, dependencies) ON a, c FROM "+sch+".x;",
		"ALTER STATISTICS "+sch+".st SET STATISTICS 200;", "CREATE RULE keep AS", `DISABLE RULE "Off";`, "GRANT INSERT, SELECT ON "+sch+".x TO pg_monitor;",
		"GRANT UPDATE ON "+sch+".x TO pg_monitor WITH GRANT OPTION;", `GRANT SELECT ("Doc") ON `+sch+".x TO PUBLIC;", "GRANT USAGE ON SEQUENCE "+sch+".x_id_seq TO pg_monitor;")
	pgcRoundTrip(t, conn, s, sch, "x", db.ObjTable, "DROP TABLE "+sch+".x")
}
