//go:build integration

package conformance

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

func mysqlHuntConn(t *testing.T, name string, params map[string]string) (db.Conn, db.Session) {
	t.Helper()
	cfg := dbtest.Targets()[name].Config
	cfg.Params = params
	conn := ping(t, cfg, db.OpenOptions{})
	s := mysqlSession(t, conn)
	return conn, s
}

func mysqlHuntSchema(t *testing.T, s db.Session, name string) {
	t.Helper()
	mysqlExec(t, s, "DROP DATABASE IF EXISTS `"+name+"`")
	mysqlExec(t, s, "CREATE DATABASE `"+name+"`")
	t.Cleanup(func() { mysqlExec(t, s, "DROP DATABASE IF EXISTS `"+name+"`") })
}

// Partial dates ('2020-00-15') were shown as another day (2019-12-15).
func TestMySQLRegressPartialDates(t *testing.T) {
	needs(t, "127.0.0.1:55306")
	_, s := mysqlHuntConn(t, "mysql", nil)
	mysqlHuntSchema(t, s, "myh_dates")
	mysqlExec(t, s, "SET SESSION sql_mode = ''")
	mysqlExec(t, s, "CREATE TABLE myh_dates.t (id INT PRIMARY KEY, a DATE, b DATE, c DATETIME(3), d TIMESTAMP(3) NULL)")
	mysqlExec(t, s, "INSERT INTO myh_dates.t VALUES (1, '2020-00-15', '2020-05-00', '2020-05-00 10:00:00.120', '2024-02-29 13:14:15.120')")
	want := []string{"2020-00-15", "2020-05-00", "2020-05-00 10:00:00.120", "2024-02-29 13:14:15.12"}
	for _, args := range [][]any{nil, {int64(1)}} { // text and binary protocol
		q := "SELECT a, b, c, d FROM myh_dates.t WHERE id = 1"
		if args != nil {
			q = "SELECT a, b, c, d FROM myh_dates.t WHERE id = ?"
		}
		res, err := s.Execute(context.Background(), q, args...)
		if err != nil {
			t.Fatal(err)
		}
		rows, _, err := res.Fetch(context.Background(), 1)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%v (%d rows)", err, len(rows))
		}
		for i, w := range want {
			if got := db.FormatValue(rows[0][i], res.Columns()[i].Kind); got != w {
				t.Errorf("args %v, column %s: %s, want %s", args, res.Columns()[i].Name, got, w)
			}
		}
		res.Close()
	}
}

// With a "loc" parameter an edited time was saved some hours off.
func TestMySQLRegressLocParam(t *testing.T) {
	needs(t, "127.0.0.1:55306")
	conn, s := mysqlHuntConn(t, "mysql", map[string]string{"loc": "Asia/Tokyo"})
	mysqlHuntSchema(t, s, "myh_loc")
	mysqlExec(t, s, "CREATE TABLE myh_loc.t (id INT PRIMARY KEY, d DATETIME)")
	v, err := db.ParseValue("2024-01-01 10:00:00", db.KindTimestamp)
	if err != nil {
		t.Fatal(err)
	}
	ref := db.ObjectRef{Schema: "myh_loc", Name: "t", Type: db.ObjTable}
	if _, err := db.Apply(context.Background(), s, conn, ref, []db.Change{{Op: db.OpInsert, Values: []db.ColValue{
		{Column: "id", Kind: db.KindInt, Value: int64(1)}, {Column: "d", Kind: db.KindTimestamp, Value: v}}}}); err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(mysqlScalar(t, s, "SELECT CAST(d AS CHAR) FROM myh_loc.t"), db.KindText); got != "2024-01-01 10:00:00" {
		t.Errorf("saved %s", got)
	}
}

// Foreign keys to tables whose name has a backtick kept no schema, a "$" in
// the schema name was expanded away and comments were rewritten.
func TestMySQLCatalogRegressReferences(t *testing.T) {
	needs(t, "127.0.0.1:55306")
	conn, s := mysqlHuntConn(t, "mysql", nil)
	const sch = "myh$prod_a"
	mysqlHuntSchema(t, s, sch)
	const comment = "COMMENT='see REFERENCES `par` (id)'"
	for _, q := range []string{
		"CREATE TABLE `" + sch + "`.`p``x` (id INT PRIMARY KEY)",
		"CREATE TABLE `" + sch + "`.par (id INT PRIMARY KEY)",
		"CREATE TABLE `" + sch + "`.kid (id INT PRIMARY KEY, a INT, b INT, FOREIGN KEY (a) REFERENCES `p``x` (id), FOREIGN KEY (b) REFERENCES par (id)) " + comment,
	} {
		mysqlExec(t, s, q)
	}
	ref := db.ObjectRef{Schema: sch, Name: "kid", Type: db.ObjTable}
	d, err := conn.Catalog().DDL(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"REFERENCES `" + sch + "`.`p``x` (`id`)", "REFERENCES `" + sch + "`.`par` (`id`)", comment} {
		if !strings.Contains(d, w) {
			t.Errorf("DDL lacks %q:\n%s", w, d)
		}
	}
	mysqlExec(t, s, "DROP TABLE `"+sch+"`.kid")
	if err := dbtest.Load(context.Background(), conn, d); err != nil {
		t.Errorf("recreate: %v\n%s", err, d)
	}
}

// Every geometry type is binary, as it is in results: a duplicated row
// carries the value over.
func TestMySQLRegressGeometryKinds(t *testing.T) {
	needs(t, "127.0.0.1:55306")
	conn, s := mysqlHuntConn(t, "mysql", nil)
	mysqlHuntSchema(t, s, "myh_geo")
	mysqlExec(t, s, "CREATE TABLE myh_geo.t (id INT PRIMARY KEY, a MULTIPOINT, b MULTILINESTRING, c MULTIPOLYGON, d GEOMETRYCOLLECTION)")
	mysqlExec(t, s, "INSERT INTO myh_geo.t VALUES (1, ST_GeomFromText('MULTIPOINT(1 2)'), ST_GeomFromText('MULTILINESTRING((0 0,1 1))'), "+
		"ST_GeomFromText('MULTIPOLYGON(((0 0,1 0,1 1,0 0)))'), ST_GeomFromText('GEOMETRYCOLLECTION(POINT(1 2))'))")
	ref := db.ObjectRef{Schema: "myh_geo", Name: "t", Type: db.ObjTable}
	ti, err := conn.Catalog().Table(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	cols, rows, err := dbtest.Query(context.Background(), s, "SELECT * FROM myh_geo.t")
	if err != nil {
		t.Fatal(err)
	}
	vals := []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(2)}}
	for i := 1; i < len(cols); i++ {
		v, err := db.EditValue(rows[0][i], cols[i].Kind, ti.Columns[i].Kind)
		if err != nil {
			t.Fatal(err)
		}
		vals = append(vals, db.ColValue{Column: cols[i].Name, Kind: ti.Columns[i].Kind, Value: v})
	}
	if _, err := db.Apply(context.Background(), s, conn, ref, []db.Change{{Op: db.OpInsert, Values: vals}}); err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if n := db.FormatValue(mysqlScalar(t, s, "SELECT COUNT(*) FROM myh_geo.t x JOIN myh_geo.t y ON x.id = 1 AND y.id = 2 AND ST_AsText(x.d) = ST_AsText(y.d) AND ST_AsText(x.a) = ST_AsText(y.a)"), db.KindInt); n != "1" {
		t.Error("the copy differs")
	}
}

// MariaDB opened as "MySQL": its vectors were written with MySQL's function.
func TestMariaDBRegressAsMySQL(t *testing.T) {
	cfg := dbtest.Targets()["mariadb"].Config
	needs(t, net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	cfg.Driver = "mysql"
	conn := ping(t, cfg, db.OpenOptions{})
	s := mysqlSession(t, conn)
	mysqlHuntSchema(t, s, "myh_vec")
	mysqlExec(t, s, "CREATE TABLE myh_vec.t (id INT PRIMARY KEY, v VECTOR(2))")
	if _, err := db.Apply(context.Background(), s, conn, db.ObjectRef{Schema: "myh_vec", Name: "t", Type: db.ObjTable}, []db.Change{{Op: db.OpInsert,
		Values: []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(1)}, {Column: "v", Kind: db.KindVector, Value: "[1,2.5]"}}}}); err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(mysqlScalar(t, s, "SELECT VEC_ToText(v) FROM myh_vec.t"), db.KindText); got != "[1,2.5]" {
		t.Errorf("saved %s", got)
	}
}
