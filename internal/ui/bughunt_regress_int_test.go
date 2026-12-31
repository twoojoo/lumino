//go:build dev && integration

package ui

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// pgConsole opens a console on the disposable PostgreSQL after running script.
func pgConsole(t *testing.T, script, cleanup string) (*harness, *ConsoleTab) {
	t.Helper()
	if !dbtest.Reachable("127.0.0.1:55432") {
		t.Skip("postgres not running (make db-up)")
	}
	cfg := db.Config{ID: "pg", Name: "pg dev", Driver: "postgres", Host: "127.0.0.1", Port: 55432, Database: "lumino", User: "lumino",
		Password: "lumino", SavePassword: true}
	load := func(s string) {
		conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := dbtest.Load(context.Background(), conn, s); err != nil {
			t.Fatal(err)
		}
	}
	load(cleanup + script)
	t.Cleanup(func() { load(cleanup) })
	h := newHarness(t, []db.Config{cfg}, Options{Connection: "pg dev"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("pg").status == stReady })
	return h, h.console()
}

func (h *harness) runSQL(c *ConsoleTab, sql string) *resultSet {
	h.t.Helper()
	c.ed.SetText(sql)
	c.run(true)
	h.waitFor("run", func() bool { return !c.running && len(c.results) > 0 })
	return c.results[len(c.results)-1]
}

// TestUICommitKeepsPartialResult: COMMIT and ROLLBACK close the cursor of the
// rows on screen; they must not pass for the whole result.
func TestUICommitKeepsPartialResult(t *testing.T) {
	h, c := pgConsole(t, "SELECT 1;", "")
	c.setManual(true)
	for _, rollback := range []bool{false, true} {
		rs := h.runSQL(c, "SELECT * FROM generate_series(1, 5000)")
		if !rs.more {
			t.Fatal("one page")
		}
		n := len(rs.rows)
		c.commit(rollback)
		h.waitFor("end", func() bool { return !c.txActive })
		c.grid.scrollY = 1 << 30
		h.settle(200 * time.Millisecond)
		if len(rs.rows) < 5000 && rs.partial == "" {
			t.Errorf("rollback %v: %d of 5000 rows (%d before) shown as all of them: %s", rollback, len(rs.rows), n, rs.summary())
		}
	}
}

// TestUISchemaAfterRollback: PostgreSQL undoes the schema chosen in a
// transaction that is rolled back; the console must keep running where it
// says.
func TestUISchemaAfterRollback(t *testing.T) {
	const drop = "DROP SCHEMA IF EXISTS hunt_a CASCADE; DROP SCHEMA IF EXISTS hunt_b CASCADE;"
	h, c := pgConsole(t, "CREATE SCHEMA hunt_a; CREATE SCHEMA hunt_b;", drop)
	a := h.a
	pick := func(name string) {
		t.Helper()
		h.waitFor("schemas", func() bool {
			c.pickSchema()
			_, ok := a.overlay.(*Picker)
			return ok
		})
		p := a.overlay.(*Picker)
		a.overlay = nil
		p.onPick(name)
		h.settle(150 * time.Millisecond)
	}
	where := func() string {
		t.Helper()
		rs := h.runSQL(c, "SELECT current_schema()")
		if rs.err != nil {
			t.Fatal(rs.err)
		}
		return rs.rows[0][0].(string)
	}
	where()
	pick("hunt_a")
	c.setManual(true)
	where()
	pick("hunt_b")
	c.commit(true)
	h.waitFor("rollback", func() bool { return !c.txActive })
	if got := where(); got != c.schema {
		t.Errorf("after Rollback: running in %s, shown %s", got, c.schema)
	}
	pick("hunt_a")
	c.commit(true)
	h.waitFor("rollback", func() bool { return !c.txActive })
	where()
	pick("hunt_b")
	if rs := h.runSQL(c, "ROLLBACK; SELECT current_schema()"); rs.err != nil || rs.rows[0][0] != c.schema {
		t.Errorf("after a typed ROLLBACK: running in %v, shown %s", rs.rows, c.schema)
	}
	// refused (the transaction is aborted): the old one stays
	h.runSQL(c, "SELECT 1/0")
	pick("hunt_a")
	c.commit(true)
	h.waitFor("rollback", func() bool { return !c.txActive })
	if got := where(); got != c.schema {
		t.Errorf("after a refused change: running in %s, shown %s", got, c.schema)
	}
	c.commit(true)
	h.waitFor("rollback", func() bool { return !c.txActive })
	// chosen while the session opens
	c.closeSession()
	c.ed.SetText("SELECT 1")
	c.run(true)
	pick("hunt_a")
	a.overlay = nil
	h.waitFor("run", func() bool { return !c.running })
	if got := where(); got != c.schema {
		t.Errorf("chosen while opening: running in %s, shown %s", got, c.schema)
	}
}

// TestUIManualModeKept: a statement started in manual mode without the
// confirmation of auto-commit doesn't become permanent because the mode is
// changed while its session opens.
func TestUIManualModeKept(t *testing.T) {
	h, _ := safetyTable(t, "local")
	yes := true
	cfg, _ := h.a.prefs.Conn("lite")
	cfg.Protected = &yes
	c := h.a.newConsole("lite", "main", "DELETE FROM customers WHERE id = 1")
	h.frame()
	if !c.manual || c.sess != nil {
		t.Fatal("not a new manual console")
	}
	c.run(true)
	if h.a.overlay != nil {
		t.Fatal("asked in manual mode")
	}
	c.setManual(false)
	h.waitFor("run", func() bool { return !c.running && len(c.results) > 0 })
	if rs := c.results[0]; rs.err != nil || !c.txActive {
		t.Errorf("committed on a protected connection without asking (err %v)", rs.err)
	}
}

// TestUIFailedSavePartial: a failed save closes the cursor of the table.
func TestUIFailedSavePartial(t *testing.T) {
	h, _ := pgConsole(t, "CREATE TABLE hunt_save (id int PRIMARY KEY, n int CHECK (n < 1000000)); INSERT INTO hunt_save SELECT g, g FROM generate_series(1, 5000) g;",
		"DROP TABLE IF EXISTS hunt_save;")
	h.a.openObject("pg", db.ObjectRef{Schema: "public", Name: "hunt_save", Type: db.ObjTable}, "data")
	tt := h.a.activeTab().(*TableTab)
	h.loaded(tt)
	h.frame()
	tt.setText(0, 1, "2000000", false)
	tt.review()
	h.a.overlay.(*SQLReview).ok.Click()
	h.frame()
	h.waitFor("failure", func() bool { _, ok := h.a.overlay.(*ErrorDialog); return ok })
	h.a.overlay = nil
	tt.grid.scrollY = 1 << 30
	h.settle(200 * time.Millisecond)
	if rs := tt.data.rs; len(rs.rows) < 5000 && rs.partial == "" {
		t.Errorf("%d of 5000 rows shown as all of them: %s", len(rs.rows), rs.summary())
	}
	if tt.data.pending() != 1 {
		t.Error("the change was lost")
	}
}

// TestUIFilterByMultilineValue: the filter has one line, a value with line
// breaks can't be written in it.
func TestUIFilterByMultilineValue(t *testing.T) {
	h, tt := rowEditTable(t, "codes")
	for _, v := range []string{"a\n  b", "a\rb"} {
		tt.setText(0, 1, v, false)
		tt.gridMenuAt(0, 1)
		for _, it := range h.a.overlay.(*ContextMenu).items {
			if strings.HasPrefix(it.label, "Filter by") {
				t.Errorf("%q: offered %s", v, it.label)
			}
		}
		h.a.overlay = nil
	}
}

func (t *TableTab) gridMenuAt(r, c int) {
	t.grid.SelectCell(r, c)
	t.gridMenu(t.a.pointer)
}

// TestUIPasteCRLF: values copied in Lumino come back as they were, line
// breaks and NULLs included, although the clipboard text is normalized.
func TestUIPasteCRLF(t *testing.T) {
	h, tt := rowEditTable(t, "codes")
	rows := tt.data.rs.rows
	rows[0][1], rows[0][2], rows[1][1], rows[1][2] = "a\r\nb", nil, "z", "q"
	h.selectCells(tt, cellRange{0, 1, 0, 2})
	h.press("C", key.ModShortcut)
	h.selectCells(tt, cellRange{1, 1, 1, 1})
	h.pasteText(tt, h.a.gridClip.text)
	if tt.data.Value(1, 1) != "a\r\nb" || tt.data.Value(1, 2) != nil {
		t.Errorf("pasted %q %#v", tt.data.Value(1, 1), tt.data.Value(1, 2))
	}
}

// TestUILoadCellKeepsOldRow: rows handed to a running export are not written
// by a large value that arrives meanwhile.
func TestUILoadCellKeepsOldRow(t *testing.T) {
	h, tt := rowEditTable(t, "codes")
	r := slices.IndexFunc(tt.data.rs.rows, func(r db.Row) bool { return r[0] == "IT" })
	exported := tt.data.rs.rows[r]
	tt.loadCell(r, 2)
	h.waitFor("value", func() bool { return !isDeferred(tt.data.Value(r, 2)) })
	if !isDeferred(exported[2]) {
		t.Error("the row of the export was written under it")
	}
}

// TestUIMenuDuringFetch: rows arriving under an open menu move the new rows:
// its entries would act on other ones.
func TestUIMenuDuringFetch(t *testing.T) {
	path := sqliteFixture(t, 3000)
	t.Cleanup(func() { os.Remove(path) })
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local", Driver: "sqlite", File: path}}, Options{Connection: "local"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	tt := h.openTable("big")
	n := len(tt.data.rs.rows)
	tt.fetchMore()
	tt.addRow()
	tt.gridMenu(h.a.pointer)
	m := h.a.overlay.(*ContextMenu)
	h.waitFor("rows", func() bool { return len(tt.data.rs.rows) > n })
	if h.a.overlay == m {
		for _, it := range m.items {
			if it.label == "Delete selected rows" {
				it.action()
			}
		}
		t.Errorf("menu still open: Delete marked %d saved row(s), %d new left", len(tt.data.deleted), len(tt.data.inserted))
	}
}

// TestUINewRowsWithoutKey: rows added to a table without a primary key can be
// removed again.
func TestUINewRowsWithoutKey(t *testing.T) {
	h, _ := rowEditTable(t, "codes")
	conn := h.a.connState("lite").conn
	if err := dbtest.Load(context.Background(), conn, "CREATE TABLE nokey (a TEXT, b TEXT); INSERT INTO nokey VALUES ('x', 'y');"); err != nil {
		t.Fatal(err)
	}
	tt := h.openTable("nokey")
	h.selectCells(tt, cellRange{0, 0, 0, 0})
	h.pasteText(tt, "1\t2\n3\t4", key.ModShift)
	if len(tt.data.inserted) != 2 {
		t.Skipf("no rows added: %s", h.a.status)
	}
	tt.deleteRows([]int{1})
	if len(tt.data.inserted) != 1 || rowText(tt, 1) != "3|4" {
		t.Errorf("%d new rows: %s", len(tt.data.inserted), h.a.status)
	}
	tt.deleteRows([]int{0, 1})
	if len(tt.data.deleted) != 0 || len(tt.data.inserted) != 1 {
		t.Error("a saved row without a key was marked")
	}
}

// TestUIDuplicateDuringReview: a copy that ends (large values were being
// read) while the review of other changes is open isn't lost by their save.
func TestUIDuplicateDuringReview(t *testing.T) {
	h, tt := rowEditTable(t, "codes")
	r := slices.IndexFunc(tt.data.rs.rows, func(r db.Row) bool { return r[0] == "IT" })
	tt.setText(1-r, 1, "Francia", false)
	tt.duplicateRows([]int{r})
	tt.review()
	rev := h.a.overlay.(*SQLReview)
	time.Sleep(300 * time.Millisecond)
	h.settle(100 * time.Millisecond)
	added := len(tt.data.inserted)
	rev.ok.Click()
	h.waitFor("save", func() bool { return !tt.saving && h.a.overlay == nil && !tt.running })
	if added > 0 && len(tt.data.inserted) == 0 {
		t.Errorf("the copied row vanished: %s", h.a.status)
	}
}

// TestUIDuplicateTypes: a copy of a row holds the same values.
func TestUIDuplicateTypes(t *testing.T) {
	type tcase struct{ driver, create, insert, same, drop string }
	list := map[string]tcase{
		"sqlite": {create: "CREATE TABLE hunt_dup (id INTEGER PRIMARY KEY, a TEXT, b, c BLOB, d NUMERIC, e REAL, f DATE, g JSON, h BOOLEAN, i TIMESTAMP)",
			insert: "INSERT INTO hunt_dup VALUES (1, '0x00', x'0102', 'text in blob', 'abc', 1e300, 'not a date', '{\"a\": 1}', 2, 1700000000)",
			same: `SELECT x.a IS y.a, x.b IS y.b, x.c IS y.c, x.d IS y.d, x.e IS y.e, x.f IS y.f, x.g IS y.g, x.h IS y.h, x.i IS y.i
				FROM hunt_dup x, hunt_dup y WHERE x.id < y.id`},
		"postgres": {create: `CREATE TABLE hunt_dup (id serial PRIMARY KEY, a text[], b jsonb, c json, d interval, e bytea, f numeric, g timestamptz, h timestamp, i date,
				j time, k timetz, l uuid, m inet, n bit(5), o int4range, p money, q float4, r float8, s point, t char(5), u xml, v tsvector, w "char", x oid, y bigint, z int[][])`,
			insert: `INSERT INTO hunt_dup VALUES (DEFAULT, '{"a b",NULL,"c\"d",""}', '{"a": 1.0}', '{"a":  [1, 2]}', '1 year 2 mons -3 days 04:05:06.789', '\x00ff', 1.10,
				'2024-01-02 03:04:05.123456+05', 'infinity', '0044-03-15 BC', '24:00', '03:04:05+05:30', gen_random_uuid(), '10.0.0.1/8', '10101', '[1,5)', 12.34,
				0.1, 'NaN', '(1.5,2)', 'ab', '<a/>', 'a:1 b:2', 'x', 4000000000, -9223372036854775808, '{{1,2},{3,4}}')`},
		"mysql": {create: `CREATE TABLE hunt_dup (id INT AUTO_INCREMENT PRIMARY KEY, a BIT(10), b YEAR, c TIME(3), d SET('x','y'), e ENUM('p','q'), f BINARY(4), g VARBINARY(10), h JSON,
				i DATETIME(6), j TIMESTAMP(6) NULL, k DECIMAL(30,10), l FLOAT, m DOUBLE, n BIGINT UNSIGNED, o TINYINT(1), p TEXT, q BLOB, r GEOMETRY, s DATE, t VARCHAR(20) CHARACTER SET latin1)`,
			insert: `INSERT INTO hunt_dup VALUES (DEFAULT, b'1010101010', 1999, '-838:59:58.123', 'x,y', 'q', x'0100', x'00ff', '{"a": 1.0, "b": [true]}',
				'2024-01-02 03:04:05.123456', '2024-01-02 03:04:05.123456', 12345678901234567890.0123456789, 0.1, 1e300, 18446744073709551615, 5, 'è\r\n\\', x'80', ST_GeomFromText('POINT(1 2)'), '1000-01-01', 'è')`},
	}
	for name, tc := range list {
		t.Run(name, func(t *testing.T) {
			tg := dbtest.Targets()[name]
			var cfg db.Config
			ref := db.ObjectRef{Schema: "public", Name: "hunt_dup", Type: db.ObjTable}
			if name == "sqlite" {
				cfg = db.Config{Driver: "sqlite", File: sqliteFixture(t, 1)}
				ref.Schema = "main"
				t.Cleanup(func() { os.Remove(cfg.File) })
			} else {
				if !dbtest.Reachable(fmt.Sprintf("127.0.0.1:%d", tg.Config.Port)) {
					t.Skip("not running")
				}
				cfg = tg.Config
				if name == "mysql" {
					cfg.Database, ref.Schema = "hunt_dup", "hunt_dup"
					admin := cfg
					admin.Database = ""
					load := func(q string) {
						conn, err := db.Open(context.Background(), &admin, db.OpenOptions{})
						if err != nil {
							t.Fatal(err)
						}
						defer conn.Close()
						if err := dbtest.Load(context.Background(), conn, q); err != nil {
							t.Fatal(err)
						}
					}
					load("DROP DATABASE IF EXISTS hunt_dup; CREATE DATABASE hunt_dup;")
					t.Cleanup(func() { load("DROP DATABASE IF EXISTS hunt_dup;") })
				}
			}
			conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			s, err := conn.Session(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			exec := func(q string) {
				t.Helper()
				res, err := s.Execute(context.Background(), q)
				if err != nil {
					t.Fatal(err)
				}
				res.Close()
			}
			exec("DROP TABLE IF EXISTS hunt_dup")
			exec(tc.create)
			exec(tc.insert)
			defer exec("DROP TABLE IF EXISTS hunt_dup")
			cfg.ID, cfg.Name, cfg.SavePassword = "x", "x", true
			h := newHarness(t, []db.Config{cfg}, Options{Connection: "x"})
			h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("x").status == stReady })
			h.a.openObject("x", ref, "data")
			tt := h.a.activeTab().(*TableTab)
			h.loaded(tt)
			h.settle(100 * time.Millisecond)
			tt.duplicateRows([]int{0})
			if len(tt.data.inserted) != 1 {
				t.Fatalf("not duplicated: %s", h.a.status)
			}
			tt.review()
			h.a.overlay.(*SQLReview).ok.Click()
			h.frame()
			h.waitFor("save", func() bool { return !tt.saving && !tt.running })
			if e, ok := h.a.overlay.(*ErrorDialog); ok {
				t.Fatalf("not saved: %s", e.text)
			}
			q := tc.same
			var cols []string
			for _, c := range tt.info.Columns[1:] {
				cols = append(cols, c.Name)
			}
			if q == "" {
				var eq []string
				for _, c := range cols {
					switch {
					case name == "mysql":
						eq = append(eq, fmt.Sprintf("HEX(x.%s) <=> HEX(y.%s)", c, c))
					default:
						eq = append(eq, fmt.Sprintf("x.%q::text IS NOT DISTINCT FROM y.%q::text", c, c))
					}
				}
				q = "SELECT " + strings.Join(eq, ", ") + " FROM hunt_dup x, hunt_dup y WHERE x.id < y.id"
			}
			_, rows, err := dbtest.Query(context.Background(), s, q)
			if err != nil || len(rows) != 1 {
				t.Fatalf("%v %v", rows, err)
			}
			for i, v := range rows[0] {
				if got := db.FormatValue(v, db.KindInt); got != "1" && got != "true" {
					t.Errorf("%s: %q copied as %q", cols[i], db.FormatValue(tt.data.Value(0, i+1), tt.data.rs.cols[i+1].Kind),
						db.FormatValue(tt.data.Value(1, i+1), tt.data.rs.cols[i+1].Kind))
				}
			}
		})
	}
}

// TestUICatalogConsole: a console on another catalog lists its schemas, and
// the export of all rows runs there too.
func TestUICatalogConsole(t *testing.T) {
	tg := dbtest.Targets()["trino"]
	if !dbtest.Reachable("127.0.0.1:55080") {
		t.Skip("trino not running")
	}
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "tr", "tr", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: "tr"})
	a := h.a
	h.waitFor("connection", func() bool { cs := a.connState("tr"); return cs.status == stReady || cs.err != nil })
	if err := a.connState("tr").err; err != nil {
		t.Fatal(err)
	}
	c := a.newConsoleIn("tr", "tpch", "tiny", "")
	rs := h.runSQL(c, "SELECT * FROM nation")
	if rs.err != nil || len(rs.rows) != 25 {
		t.Fatalf("%v %d", rs.err, len(rs.rows))
	}
	c.grid.SelectCell(0, 0)
	c.gridMenu(a.pointer)
	for _, it := range a.overlay.(*ContextMenu).items {
		if it.label == "Export…" {
			it.action()
		}
	}
	d := a.overlay.(*ExportDialog)
	d.all = true
	d.path.SetText(t.TempDir() + "/out.csv")
	d.start()
	h.waitFor("export", func() bool { return !d.running })
	if b, err := os.ReadFile(d.path.Text()); err != nil || strings.Count(string(b), "\n") != 26 {
		t.Errorf("export: %d lines, %v, %s", strings.Count(string(b), "\n"), err, d.result)
	}
	a.overlay = nil
	h.waitFor("schemas", func() bool { c.pickSchema(); _, ok := a.overlay.(*Picker); return ok })
	if p := a.overlay.(*Picker); !slices.Contains(p.items, "sf1") {
		t.Errorf("schemas of the console on tpch: %v", p.items)
	}
}

// TestUIPipelineSession: a tab closed while its first preview runs doesn't
// keep the session, and a reconnected one doesn't use the old one.
func TestUIPipelineSession(t *testing.T) {
	tg := dbtest.Targets()["mongo"]
	if !dbtest.Reachable(fmt.Sprintf("127.0.0.1:%d", tg.Config.Port)) {
		t.Skip("mongo not running")
	}
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "mg", "mg", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: "mg"})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("mg").status == stReady })
	a.openPipeline("mg", db.ObjectRef{Schema: "hunt", Name: "nothing", Type: db.ObjCollection}, "")
	p := a.activeTab().(*PipelineTab)
	p.preview()
	a.disconnect("mg")
	time.Sleep(500 * time.Millisecond)
	a.drain()
	if p.sess != nil {
		t.Error("the tab holds a session of the closed connection")
	}
	a.connect("mg", nil)
	h.waitFor("connected", func() bool { return a.connState("mg").status == stReady })
	p.preview()
	h.waitFor("preview", func() bool { return !p.running })
	if p.err != nil {
		t.Error(p.err)
	}
	a.disconnect("mg")
	a.connect("mg", nil)
	h.waitFor("connected", func() bool { return a.connState("mg").status == stReady })
	p.preview()
	a.removeTab(p)
	time.Sleep(500 * time.Millisecond)
	a.drain()
	if p.sess != nil {
		t.Error("the closed tab kept its session")
	}
}

// TestUIManualScriptReopens: in manual mode the statements of a script after
// one that ended the transaction (COMMIT, a DDL of MySQL) are not permanent.
func TestUIManualScriptReopens(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"sqlite", "UPDATE customers SET name = 'a' WHERE id = 1; COMMIT; UPDATE customers SET name = 'b' WHERE id = 2;"},
		{"mysql", "CREATE TABLE hunt_reopen.t (id int); INSERT INTO hunt_reopen.t VALUES (1);"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *harness
			var c *ConsoleTab
			if tc.name == "sqlite" {
				h, _ = safetyTable(t, "local")
				c = h.a.newConsole("lite", "main", "")
			} else {
				cfg := dbtest.Targets()["mysql"].Config
				if !dbtest.Reachable("127.0.0.1:55306") {
					t.Skip("mysql not running (make db-up)")
				}
				cfg.ID, cfg.Name, cfg.SavePassword = "my", "my dev", true
				h = newHarness(t, []db.Config{cfg}, Options{})
				c = h.a.newConsole("my", "", "")
				h.frame()
				if rs := h.runSQL(c, "CREATE DATABASE IF NOT EXISTS hunt_reopen"); rs.err != nil {
					t.Fatal(rs.err)
				}
				defer func() {
					c.setManual(false)
					h.a.overlay = nil
					conn := h.a.connState("my").conn
					if err := dbtest.Load(context.Background(), conn, "DROP DATABASE hunt_reopen"); err != nil {
						t.Error(err)
					}
				}()
			}
			h.frame()
			c.setManual(true)
			if rs := h.runSQL(c, tc.script); rs.err != nil {
				t.Fatal(rs.err)
			}
			if !c.txActive {
				t.Error("the last statement was committed in manual mode")
			}
			c.commit(true)
			h.waitFor("rollback", func() bool { return !c.txActive })
		})
	}
}
