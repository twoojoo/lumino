package db

import (
	"testing"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

func TestClassify(t *testing.T) {
	o := &sqlx.Options{}
	cases := map[string]StmtKind{
		"select * from t":            StmtRead,
		"-- c\nSELECT 1":             StmtRead,
		"select a into new_t from t": StmtWrite,
		"WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x": StmtDestructive,
		"with x as (select 1) select * from x":                  StmtRead,
		"explain select 1":                                      StmtRead,
		"explain analyze delete from t":                         StmtDestructive,
		"delete from t":                                         StmtDestructive,
		"delete from t where id = 1":                            StmtWrite,
		"update t set a = 1":                                    StmtDestructive,
		"drop table t":                                          StmtDestructive,
		"truncate t":                                            StmtDestructive,
		"alter table t add column c int":                        StmtDDL,
		"alter table t drop column c":                           StmtDestructive,
		"create table x (a int)":                                StmtDDL,
		"begin":                                                 StmtTx,
		"commit":                                                StmtTx,
		"begin null; end;":                                      StmtWrite,
		"set search_path to x":                                  StmtSession,
		"insert into t values (1)":                              StmtWrite,
		"call proc()":                                           StmtWrite,
		"pragma table_info(t)":                                  StmtRead,
		"pragma foreign_keys = on":                              StmtWrite,
		// bypasses found in review
		"SELECT 1 DELETE FROM t":                                 StmtDestructive,
		"SELECT 1\nDROP TABLE t":                                 StmtDestructive,
		"WITH a AS (SELECT 1) SELECT * INTO t2 FROM a":           StmtWrite,
		"SELECT * FROM t INTO OUTFILE '/tmp/x'":                  StmtWrite,
		"EXPLAIN ANALYSE DELETE FROM t WHERE id = 1":             StmtWrite,
		"DESCRIBE ANALYZE DELETE FROM t WHERE id = 1":            StmtWrite,
		"EXPLAIN ANALYZE EXECUTE p":                              StmtWrite,
		"PRAGMA journal_mode(WAL)":                               StmtWrite,
		"PRAGMA main.table_info(t)":                              StmtRead,
		"PRAGMA wal_checkpoint":                                  StmtWrite,
		"SET GLOBAL read_only = 0":                               StmtWrite,
		"SET @@global.read_only = 0":                             StmtWrite,
		"SET PERSIST max_connections = 10":                       StmtWrite,
		"SET PASSWORD FOR root = 'x'":                            StmtWrite,
		"SET default_transaction_read_only = off":                StmtWrite,
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE":  StmtWrite,
		"SET TRANSACTION READ ONLY":                              StmtTx,
		"START REPLICA":                                          StmtWrite,
		"START TRANSACTION":                                      StmtTx,
		"START TRANSACTION READ WRITE":                           StmtWrite,
		"BEGIN IMMEDIATE":                                        StmtTx,
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity": StmtWrite,
		"UPDATE t SET a = (SELECT b FROM u WHERE u.id = 1)":      StmtDestructive,
		"UPDATE t SET a = 1 WHERE id IN (SELECT id FROM u)":      StmtWrite,
		"SELECT * FROM t FOR UPDATE":                             StmtWrite,
		"SELECT count(*) FROM orders WHERE status = 'deleted'":   StmtRead,
		"create procedure p as begin delete from t end":          StmtDDL,
	}
	for s, want := range cases {
		if got := Classify(s, o); got != want {
			t.Errorf("%q: got %v want %v", s, got, want)
		}
	}
}

func TestClassifyDialects(t *testing.T) {
	my := &sqlx.Options{Backticks: true, HashComments: true, BackslashEscape: true, DashSpace: true}
	for q, want := range map[string]StmtKind{
		"/*!50000 DROP TABLE users */":            StmtDestructive,
		"/*!SET SESSION TRANSACTION READ WRITE*/": StmtWrite,
		"SHOW CREATE TABLE t":                     StmtRead,
	} {
		if got := Classify(q, my); got != want {
			t.Errorf("mysql %q: got %v want %v", q, got, want)
		}
	}
	pg := &sqlx.Options{DollarQuotes: true}
	for q, want := range map[string]StmtKind{
		"SELECT 1 /*! DELETE FROM t */":                   StmtRead, // a plain comment outside MySQL
		"SHOW CREATE TABLE t":                             StmtRead,
		"EXPLAIN UPDATE t SET a = 1 WHERE id = 2":         StmtRead,
		"EXPLAIN ANALYZE UPDATE t SET a = 1 WHERE id = 2": StmtWrite,
		"SELECT lock, load, copy, handler FROM t":         StmtRead,
		"SELECT * FROM t WHERE handler = 'x'":             StmtRead,
		"SELECT t.update, t.delete FROM t":                StmtRead,
		"SELECT c AS execute, rename FROM my.load":        StmtRead,
		"SELECT merge FROM t ORDER BY copy":               StmtRead,
		"SELECT 1 DELETE FROM t":                          StmtDestructive,
		"SELECT 1 LOCK TABLE t":                           StmtWrite,
		"SELECT setval FROM t":                            StmtRead,
		"SELECT setval('s', 1)":                           StmtWrite,
		"SELECT 1; COPY t TO '/tmp/x'":                    StmtWrite,
	} {
		if got := Classify(q, pg); got != want {
			t.Errorf("pg %q: got %v want %v", q, got, want)
		}
	}
}

// Statements hidden from the words of the text are not reads.
func TestClassifyHidden(t *testing.T) {
	pg := &sqlx.Options{DollarQuotes: true, NestedComments: true, EStrings: true}
	my := &sqlx.Options{Backticks: true, HashComments: true, BackslashEscape: true, DashSpace: true}
	ms := &sqlx.Options{Brackets: true, AtParams: true, GoBatches: true, NestedComments: true}
	for _, c := range []struct {
		o    *sqlx.Options
		q    string
		read bool
	}{
		{pg, "DO'begin delete from t; end'", false},
		{pg, "(SELECT 1) UNION (SELECT 2)", true},
		{pg, "-- c", true},
		{pg, "/* c */ ;", true},
		{pg, "'x'", false},
		{my, "--\v '\nDELETE FROM t -- '", false},
		{my, "\x01 SELECT 1", false},
		{ms, "SELECT 1 COMMIT EXEC('DELETE FROM t')", false},
		{ms, "SELECT 1 EXECUTE @p", false},
		{ms, "[xp_cmdshell] 'dir'", false},
		{ms, "SELECT 1 /*/**/'*/ DELETE FROM t /*/**/'*/", false},
		{ms, ";WITH x AS (SELECT 1 a) SELECT a FROM x", true},
		{ms, "SELECT [exec], N'x' FROM t WHERE a = @p", true},
	} {
		if got := Classify(c.q, c.o); (got == StmtRead) != c.read {
			t.Errorf("%q: %v", c.q, got)
		}
	}
}

func TestUnfiltered(t *testing.T) {
	pg := &sqlx.Options{DollarQuotes: true}
	ms := &sqlx.Options{Brackets: true, AtParams: true, GoBatches: true}
	for _, c := range []struct {
		o    *sqlx.Options
		q    string
		want bool
	}{
		{pg, "DELETE FROM t", true},
		{pg, "DELETE FROM t;", true},
		{pg, "update t set a = (select 1 from x where 1 = 1)", true},
		{pg, "WITH x AS (SELECT 1 WHERE true) DELETE FROM t", true},
		{pg, "WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d WHERE id = 1", true},
		{pg, "EXPLAIN ANALYZE DELETE FROM t", true},
		{pg, "BEGIN DELETE FROM t; SELECT 1 FROM t WHERE a = 1; END", true},
		{pg, "UPDATE t SET a = 1 LIMIT 1", true},
		{ms, "SELECT * FROM a WHERE x = 1 DELETE FROM t", true},
		{ms, "DELETE FROM a WHERE x = 1 DELETE FROM b", true},
		{ms, "UPDATE a SET x = 1 SELECT * FROM a WHERE x = 1", true},
		{ms, "DELETE [t]", true},

		{pg, "DELETE FROM t WHERE id = 1", false},
		{pg, "DELETE FROM t WHERE CURRENT OF c", false},
		{pg, "UPDATE t SET a = 1 FROM b WHERE t.id = b.id", false},
		{pg, "UPDATE t SET a = (SELECT max(b) FROM u) WHERE id = 1", false},
		{pg, "WITH d AS (DELETE FROM t WHERE id = 1 RETURNING *) SELECT * FROM d", false},
		{pg, "WITH x AS (SELECT 1) UPDATE t SET a = 1 WHERE id = 1", false},
		{pg, "INSERT INTO t VALUES (1) ON CONFLICT (id) DO UPDATE SET a = 1", false},
		{pg, "INSERT INTO t VALUES (1) ON DUPLICATE KEY UPDATE a = 1", false},
		{pg, "SELECT * FROM t FOR UPDATE", false},
		{pg, "SELECT * FROM t FOR UPDATE OF t", false},
		{pg, "SELECT * FROM t FOR NO KEY UPDATE SKIP LOCKED", false},
		{pg, "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = 1 WHEN NOT MATCHED THEN DELETE", false},
		{pg, "EXPLAIN DELETE FROM t", false},
		{pg, "DROP TABLE t", false},
		{pg, "TRUNCATE t", false},
		{pg, "CREATE TABLE t (a int REFERENCES u ON DELETE CASCADE ON UPDATE CASCADE)", false},
		{pg, "CREATE TRIGGER x AFTER DELETE ON t EXECUTE FUNCTION f()", false},
		{pg, "ALTER TABLE t ADD FOREIGN KEY (a) REFERENCES u ON DELETE SET NULL", false},
		{pg, "GRANT DELETE ON t TO u", false},
		{pg, "SELECT 'DELETE FROM t'", false},
		{ms, "UPDATE STATISTICS t", false},
		{ms, "DELETE FROM a WHERE x = 1 SELECT 1", false},
	} {
		if got := Unfiltered(c.q, c.o); got != c.want {
			t.Errorf("%q: %v", c.q, got)
		}
		if c.want && Classify(c.q, c.o) != StmtDestructive {
			t.Errorf("%q: %s", c.q, Classify(c.q, c.o))
		}
	}
}
