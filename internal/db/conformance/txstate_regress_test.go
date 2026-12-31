//go:build integration

package conformance

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

const coreDB = "lumino_corebug"

// coreMySQL opens a database of its own on the MySQL server.
func coreMySQL(t *testing.T) (db.Conn, func() db.Session) {
	t.Helper()
	needs(t, "127.0.0.1:55306")
	cfg := dbtest.Targets()["mysql"].Config
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	s := mysqlSession(t, conn)
	mysqlExec(t, s, "DROP DATABASE IF EXISTS "+coreDB)
	mysqlExec(t, s, "CREATE DATABASE "+coreDB)
	t.Cleanup(func() { mysqlExec(t, s, "DROP DATABASE IF EXISTS "+coreDB) })
	return conn, func() db.Session {
		s := mysqlSession(t, conn)
		mysqlExec(t, s, "USE "+coreDB)
		return s
	}
}

func coreCount(t *testing.T, s db.Session, table string) string {
	t.Helper()
	return db.FormatValue(mysqlScalar(t, s, "SELECT COUNT(*) FROM "+table), db.KindInt)
}

func coreSQLite(t *testing.T) (db.Conn, db.Session) {
	t.Helper()
	conn, err := sqliteOpen(t, filepath.Join(t.TempDir(), "tx.sqlite"), map[string]string{"create": "true"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := conn.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return conn, s
}

// SQLite keeps a raw transaction open when its COMMIT fails.
func TestTxStateSQLiteFailedCommit(t *testing.T) {
	ctx := context.Background()
	conn, s := coreSQLite(t)
	sqliteExec(t, s, "PRAGMA foreign_keys = 1")
	sqliteExec(t, s, "CREATE TABLE p (id INTEGER PRIMARY KEY)")
	sqliteExec(t, s, "CREATE TABLE c (id INTEGER PRIMARY KEY, p INTEGER REFERENCES p DEFERRABLE INITIALLY DEFERRED)")
	for _, how := range []string{"method", "text"} {
		sqliteExec(t, s, "BEGIN IMMEDIATE")
		sqliteExec(t, s, "INSERT INTO c VALUES (1, 7)")
		var err error
		if how == "text" {
			_, err = s.Execute(ctx, "COMMIT")
		} else {
			err = s.Commit(ctx)
		}
		if err == nil {
			t.Fatal("the COMMIT didn't fail")
		}
		if !s.TxActive() {
			t.Fatalf("%s: the open transaction is forgotten", how)
		}
		if err := s.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if s.TxActive() {
			t.Fatal("still active after a rollback")
		}
	}
	// the grid: nothing saved, nothing left open
	ch := []db.Change{{Op: db.OpInsert, Values: []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(2)}, {Column: "p", Kind: db.KindInt, Value: int64(7)}}}}
	if _, err := db.Apply(ctx, s, conn, db.ObjectRef{Name: "c"}, ch); err == nil {
		t.Fatal("saved")
	}
	if s.TxActive() {
		t.Fatal("a failed save left its transaction open")
	}
	sqliteExec(t, s, "INSERT INTO p VALUES (1)") // the user's next statement is permanent
	s2, _ := conn.Session(ctx)
	defer s2.Close()
	if n := coreCount(t, s2, "p"); n != "1" {
		t.Errorf("%s rows seen by another session", n)
	}
}

// Interrupting a write rolls back the whole transaction in SQLite: what runs
// next must not be taken for a part of it.
func TestTxStateSQLiteInterrupted(t *testing.T) {
	ctx := context.Background()
	_, s := coreSQLite(t)
	sqliteExec(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v)")
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	sqliteExec(t, s, "INSERT INTO t VALUES (1, 1)")
	// an error that keeps the transaction
	if _, err := s.Execute(ctx, "INSERT INTO t VALUES (1, 1)"); err == nil || !s.TxActive() {
		t.Fatalf("duplicate key: %v, active %v", err, s.TxActive())
	}
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	_, err := s.Execute(cctx, "INSERT INTO t WITH RECURSIVE n(i) AS (SELECT 10 UNION ALL SELECT i + 1 FROM n) SELECT i, i FROM n")
	if err == nil {
		t.Fatal("not interrupted")
	}
	if s.TxActive() {
		t.Fatal("the transaction is gone on the server, not in the session")
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Errorf("the user isn't told: %v", err)
	}
	if n := coreCount(t, s, "t"); n != "0" {
		t.Errorf("%s rows", n)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	sqliteExec(t, s, "INSERT OR ROLLBACK INTO t VALUES (1, 1)")
	if _, err := s.Execute(ctx, "INSERT OR ROLLBACK INTO t VALUES (1, 1)"); err == nil || s.TxActive() {
		t.Fatalf("OR ROLLBACK: %v, active %v", err, s.TxActive())
	}
}

// A deadlock rolls back the whole transaction in MySQL.
func TestTxStateMySQLDeadlock(t *testing.T) {
	ctx := context.Background()
	_, open := coreMySQL(t)
	a, b := open(), open()
	mysqlExec(t, a, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	mysqlExec(t, a, "INSERT INTO t VALUES (1, 0), (2, 0), (3, 0), (4, 0)")
	for _, s := range []db.Session{a, b} {
		if err := s.Begin(ctx); err != nil {
			t.Fatal(err)
		}
	}
	mysqlExec(t, a, "UPDATE t SET v = 1 WHERE id = 1")
	mysqlExec(t, b, "UPDATE t SET v = 1 WHERE id IN (2, 3, 4)") // the bigger one survives
	done := make(chan error, 1)
	go func() {
		_, err := b.Execute(ctx, "UPDATE t SET v = 2 WHERE id = 1")
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	_, err := a.Execute(ctx, "UPDATE t SET v = 2 WHERE id = 2")
	if err == nil || db.AsError(err).Code != "1213" {
		t.Fatalf("no deadlock here: %v / %v", err, <-done)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a.TxActive() {
		t.Fatal("the transaction is gone on the server, not in the session")
	}
	if !b.TxActive() || b.Rollback(ctx) != nil {
		t.Fatal("the other transaction")
	}
}

// DDL commits the transaction in MySQL: the statements after it are not in one.
func TestTxStateMySQLDDL(t *testing.T) {
	ctx := context.Background()
	_, open := coreMySQL(t)
	s := open()
	mysqlExec(t, s, "CREATE TABLE t (id INT PRIMARY KEY)")
	for _, begin := range []string{"BEGIN", "START TRANSACTION WITH CONSISTENT SNAPSHOT"} {
		mysqlExec(t, s, begin)
		mysqlExec(t, s, "CREATE TEMPORARY TABLE tt (id INT)") // doesn't commit
		if _, err := s.Execute(ctx, "CREATE TABL x"); err == nil || !s.TxActive() {
			t.Fatalf("%s: active %v after a temporary table and a syntax error (%v)", begin, s.TxActive(), err)
		}
		mysqlExec(t, s, "DROP TEMPORARY TABLE tt")
		mysqlExec(t, s, "ALTER TABLE t COMMENT 'x'")
		if s.TxActive() {
			t.Fatalf("%s: the DDL committed the transaction, the session has it open", begin)
		}
	}
}

// With autocommit off the server has a transaction the session knows
// nothing about: COMMIT must reach it.
func TestTxStateMySQLAutocommitOff(t *testing.T) {
	_, open := coreMySQL(t)
	s, other := open(), open()
	mysqlExec(t, s, "CREATE TABLE t (id INT PRIMARY KEY)")
	mysqlExec(t, s, "SET autocommit = 0")
	mysqlExec(t, s, "INSERT INTO t VALUES (1)")
	mysqlExec(t, s, "COMMIT")
	if n := coreCount(t, other, "t"); n != "1" {
		t.Fatalf("COMMIT reported as done, %s rows committed", n)
	}
	mysqlExec(t, s, "INSERT INTO t VALUES (2)")
	mysqlExec(t, s, "ROLLBACK")
	if n := coreCount(t, s, "t"); n != "1" {
		t.Fatalf("ROLLBACK reported as done, %s rows", n)
	}
}

// Transactions ended or continued with [NO] CHAIN.
func TestTxStateChain(t *testing.T) {
	ctx := context.Background()
	_, s := pgrOpen(t, "postgres", nil)
	mysqlExec(t, s, "BEGIN")
	mysqlExec(t, s, "COMMIT AND NO CHAIN")
	if s.TxActive() {
		t.Error("COMMIT AND NO CHAIN: still active")
	}
	_ = s.Rollback(ctx)
	mysqlExec(t, s, "BEGIN ISOLATION LEVEL SERIALIZABLE")
	mysqlExec(t, s, "COMMIT AND CHAIN")
	if !s.TxActive() {
		t.Error("COMMIT AND CHAIN: the new transaction is forgotten")
	}
	_, _ = s.Execute(ctx, "ROLLBACK")
}

// A cancelled context must not leave the transaction open behind the session.
func TestTxStateRollbackCancelled(t *testing.T) {
	_, open := coreMySQL(t)
	s, other := open(), open()
	mysqlExec(t, s, "CREATE TABLE t (id INT PRIMARY KEY)")
	mysqlExec(t, s, "START TRANSACTION WITH CONSISTENT SNAPSHOT")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Rollback(ctx)
	if s.TxActive() {
		t.Fatal("still active")
	}
	mysqlExec(t, s, "INSERT INTO t VALUES (1)")
	if n := coreCount(t, other, "t"); n != "1" {
		t.Fatal("the session says no transaction, the server is still in it")
	}
}

// A procedure failing after its first result set has failed.
func TestMySQLErrorAfterResultSet(t *testing.T) {
	_, open := coreMySQL(t)
	s := open()
	mysqlExec(t, s, "CREATE PROCEDURE p() BEGIN SELECT 1; SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'second step failed'; END")
	mysqlExec(t, s, "CREATE PROCEDURE ok() BEGIN SELECT 1; SELECT 2 UNION SELECT 3; END")
	if _, rows, err := dbtest.Query(context.Background(), s, "CALL p()"); err == nil || !strings.Contains(err.Error(), "second step failed") {
		t.Errorf("rows %v, error %v", rows, err)
	}
	r, err := s.Execute(context.Background(), "CALL ok()")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for i, want := range []int{1, 2} {
		rows, _, err := r.Fetch(context.Background(), 10)
		if err != nil || len(rows) != want {
			t.Fatalf("set %d: %v %v", i+1, rows, err)
		}
		if more, err := r.NextResultSet(context.Background()); err != nil || more != (i == 0) {
			t.Fatalf("after set %d: %v %v", i+1, more, err)
		}
	}
}

// Closing a cursor whose rows were all sent must not kill the next statement.
func TestMySQLCloseCursorThenRun(t *testing.T) {
	_, open := coreMySQL(t)
	s := open()
	for i := range 150 {
		r, err := s.Execute(context.Background(), "SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3")
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if _, _, err := r.Fetch(context.Background(), 1); err != nil {
			t.Fatal(err)
		}
		r.Close()
		if _, _, err := dbtest.Query(context.Background(), s, "SELECT COUNT(*), SLEEP(0.001) FROM information_schema.character_sets"); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
}

func TestMySQLDumpComments(t *testing.T) {
	conn, open := coreMySQL(t)
	s := open()
	script := "/*M!100616 SET NOTE_VERBOSITY=0 */;\n/*!99999 nonsense */;\n/*!40014 SET @OLD=@@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS=0 */;\n" +
		"CREATE TABLE c (id INT PRIMARY KEY, p INT, FOREIGN KEY (p) REFERENCES later (id));\nCREATE TABLE later (id INT PRIMARY KEY);\n" +
		"DELIMITER ;;\n/*!50003 CREATE*/ /*!50003 TRIGGER tr BEFORE INSERT ON later FOR EACH ROW BEGIN SET NEW.id = NEW.id + 1; END */;;\nDELIMITER ;\n" +
		"/*!50001 CREATE VIEW v AS SELECT * FROM later */;\nINSERT INTO later VALUES (1);\n/*!40014 SET FOREIGN_KEY_CHECKS=@OLD */;"
	for _, st := range conn.Language().Split(script) {
		mysqlExec(t, s, st.Text)
	}
	if v := db.FormatValue(mysqlScalar(t, s, "SELECT id FROM v"), db.KindInt); v != "2" {
		t.Errorf("id %s: the trigger is missing", v)
	}
}

// The offset of a time typed in a column without time zone is dropped, as reviewed.
func TestMySQLTypedOffset(t *testing.T) {
	conn, open := coreMySQL(t)
	s := open()
	mysqlExec(t, s, "CREATE TABLE d (id INT PRIMARY KEY, a DATE, b DATETIME)")
	vals := []db.ColValue{{Column: "id", Kind: db.KindInt, Value: int64(1)}}
	for c, k := range map[string]db.Kind{"a": db.KindDate, "b": db.KindTimestamp} {
		v, err := db.ParseValue("2024-01-01T00:30:00+02:00", k)
		if err != nil {
			t.Fatal(err)
		}
		vals = append(vals, db.ColValue{Column: c, Kind: k, Value: v})
	}
	if _, err := db.Apply(context.Background(), s, conn, db.ObjectRef{Schema: coreDB, Name: "d"}, []db.Change{{Op: db.OpInsert, Values: vals}}); err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(mysqlScalar(t, s, "SELECT CONCAT(a, ' / ', b) FROM d"), db.KindText); got != "2024-01-01 / 2024-01-01 00:30:00" {
		t.Errorf("stored %s", got)
	}
}

// COMMIT of a failed transaction rolls it back: it is not a success.
func TestTxStateCommitFailed(t *testing.T) {
	ctx := context.Background()
	_, s := pgrOpen(t, "postgres", nil)
	for _, begin := range []string{"BEGIN", "BEGIN ISOLATION LEVEL SERIALIZABLE"} {
		mysqlExec(t, s, begin)
		if _, err := s.Execute(ctx, "SELECT 1/0::int, pg_sleep(0) WHERE 1/(SELECT 0) = 1"); err == nil {
			_, _, err = dbtest.Query(ctx, s, "SELECT 1/0")
			if err == nil {
				t.Fatal("no error")
			}
		}
		if _, err := s.Execute(ctx, "COMMIT"); err == nil {
			t.Errorf("%s: COMMIT of a failed transaction reported as done", begin)
		}
		if s.TxActive() {
			t.Errorf("%s: still active", begin)
		}
	}
}

// Transactions of T-SQL batches, ended by the batch or by the server.
func TestTxStateSQLServer(t *testing.T) {
	ctx := context.Background()
	conn, s := msrOpen(t, "")
	mysqlExec(t, s, "DROP TABLE IF EXISTS dbo.corebug_t")
	mysqlExec(t, s, "CREATE TABLE dbo.corebug_t (id INT PRIMARY KEY)")
	other, err := conn.Session(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	defer func() {
		_ = s.Rollback(ctx)
		mysqlExec(t, s, "DROP TABLE dbo.corebug_t")
	}()
	count := func() string {
		return db.FormatValue(mysqlScalar(t, other, "SELECT COUNT(*) FROM dbo.corebug_t WITH (READPAST)"), db.KindInt)
	}
	mysqlExec(t, s, "BEGIN TRAN\nINSERT INTO dbo.corebug_t VALUES (1)\nCOMMIT")
	if s.TxActive() {
		t.Error("a batch that commits left the session in a transaction")
	}
	_ = s.Rollback(ctx)
	mysqlExec(t, s, "BEGIN TRAN\nINSERT INTO dbo.corebug_t VALUES (2)")
	if !s.TxActive() {
		t.Error("open transaction not tracked")
	}
	mysqlExec(t, s, "ROLLBACK")

	mysqlExec(t, s, "SET XACT_ABORT ON")
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execute(ctx, "INSERT INTO dbo.corebug_t VALUES (1)"); err == nil || s.TxActive() {
		t.Errorf("XACT_ABORT rolled back: %v, active %v", err, s.TxActive())
	}
	_ = s.Rollback(ctx)
	mysqlExec(t, s, "SET XACT_ABORT OFF")
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Execute(ctx, "INSERT INTO dbo.corebug_t VALUES (1)"); err == nil || !s.TxActive() {
		t.Errorf("a plain error keeps the transaction: %v, active %v", err, s.TxActive())
	}
	if err := s.Rollback(ctx); err != nil {
		t.Error(err)
	}

	mysqlExec(t, s, "COMMIT") // nothing open: no error, as before
	mysqlExec(t, s, "SET IMPLICIT_TRANSACTIONS ON")
	mysqlExec(t, s, "INSERT INTO dbo.corebug_t VALUES (3)")
	mysqlExec(t, s, "COMMIT")
	if n := count(); n != "2" {
		t.Errorf("COMMIT of an implicit transaction reported as done: %s rows", n)
	}
	mysqlExec(t, s, "SET IMPLICIT_TRANSACTIONS OFF")
}
