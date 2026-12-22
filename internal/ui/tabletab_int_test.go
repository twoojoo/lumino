//go:build dev && integration

package ui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// slowSQLite is a filter that runs for a long time.
const slowSQLite = "id < (WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 2000000000) SELECT count(*) FROM g)"

// submit types a filter and applies it with Enter.
func (h *harness) submit(tt *TableTab, filter string) {
	tt.where.SetText(filter)
	h.frame()
	h.r.Source().Execute(key.FocusCmd{Tag: tt.where})
	h.frame()
	h.press(key.NameReturn)
}

func (h *harness) loaded(tt *TableTab) {
	h.t.Helper()
	h.waitFor("rows", func() bool { return tt.data != nil && !tt.running && !tt.wantRun })
	if tt.loadErr != nil {
		h.t.Fatalf("load: %v", tt.loadErr)
	}
}

// menu picks an entry of the grid menu.
func (h *harness) menu(tt *TableTab, label string) {
	h.t.Helper()
	tt.gridMenu(tt.a.pointer)
	m := tt.a.overlay.(*ContextMenu)
	tt.a.overlay = nil
	for _, it := range m.items {
		if it.label == label {
			it.action()
			return
		}
	}
	h.t.Fatalf("no menu entry %q", label)
}

// TestUITableFilterWhileLoading: the last filter wins, whatever was
// loading.
func TestUITableFilterWhileLoading(t *testing.T) {
	h, tt := safetyTable(t, "local")
	h.submit(tt, slowSQLite)
	h.settle(500 * time.Millisecond)
	if !tt.running {
		t.Fatal("the slow filter should be running")
	}
	h.shot("table-loading")
	// edits would be lost when the rows arrive
	if tt.editable(0, 1) {
		t.Error("cells editable while loading")
	}
	n := tt.data.Rows()
	tt.addRow()
	tt.deleteRows([]int{0})
	if tt.data.Rows() != n || tt.data.pending() != 0 {
		t.Error("rows added or deleted while loading")
	}
	start := time.Now()
	h.submit(tt, "id = 1")
	h.loaded(tt)
	if d := time.Since(start); d > 5*time.Second || len(tt.data.rs.rows) != 1 || !strings.Contains(tt.query, "id = 1") {
		t.Fatalf("after %v: %d rows, %s", d, len(tt.data.rs.rows), tt.query)
	}
	// several in a row: only the last one shows, late results don't
	for _, f := range []string{"id = 2", slowSQLite, "id > 1", "id = 3"} {
		h.submit(tt, f)
	}
	h.loaded(tt)
	h.settle(300 * time.Millisecond)
	if len(tt.data.rs.rows) != 1 || tt.data.Value(0, 0) != int64(3) {
		t.Fatalf("%d rows, first %v", len(tt.data.rs.rows), tt.data.Value(0, 0))
	}
}

func TestUITableStop(t *testing.T) {
	h, tt := safetyTable(t, "local")
	h.submit(tt, slowSQLite)
	h.settle(400 * time.Millisecond)
	h.press(key.NameEscape)
	if tt.running || tt.loadErr != errStopped {
		t.Fatalf("Escape: running %v, error %v", tt.running, tt.loadErr)
	}
	h.shot("table-stopped")
	h.settle(300 * time.Millisecond)
	if tt.running || tt.loadErr != errStopped {
		t.Fatal("a stopped load must not start again")
	}
	tt.where.SetText("")
	h.press(key.NameF5)
	h.loaded(tt)
	if len(tt.data.rs.rows) != 3 {
		t.Fatalf("%d rows after reloading", len(tt.data.rs.rows))
	}
	// a disconnection while loading must not leave the old rows under the
	// new filter
	h.submit(tt, slowSQLite)
	h.settle(100 * time.Millisecond)
	h.a.disconnect("lite")
	h.frame()
	if tt.running || tt.loadErr == nil {
		t.Fatal("disconnected while loading: no error")
	}
}

// TestUITableStopServer: stopping cancels the statement on the server.
func TestUITableStopServer(t *testing.T) {
	for _, tc := range []struct{ target, slow, active string }{
		{"postgres", "pg_sleep(20) IS NOT NULL",
			"SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%pg_sleep(20)%' AND pid <> pg_backend_pid()"},
		{"mysql", "SLEEP(20) = 0",
			"SELECT count(*) FROM performance_schema.processlist WHERE info LIKE '%SLEEP(20)%' AND id <> connection_id()"},
		{"mongo", `{$where: "sleep(20000) || true"}`,
			`db.getSiblingDB("admin").aggregate([{$currentOp: {}}, {$match: {active: true, "command.find": "customers"}}, {$count: "n"}])`},
	} {
		t.Run(tc.target, func(t *testing.T) {
			tg := dbtest.Targets()[tc.target]
			conn := dbtest.Prepare(t, tg)
			active := func() string {
				s, err := conn.Session(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				_, rows, err := dbtest.Query(context.Background(), s, tc.active)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) == 0 {
					return "0"
				}
				return db.FormatValue(rows[0][0], db.KindInt)
			}
			cfg := tg.Config
			cfg.ID, cfg.Name, cfg.SavePassword = "db", "stop "+tc.target, true
			h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
			h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("db").status == stReady })
			typ := db.ObjTable
			if tc.target == "mongo" {
				typ = db.ObjCollection
			}
			h.a.openObject("db", db.ObjectRef{Schema: tg.Schema, Name: "customers", Type: typ}, "data")
			tt := h.a.activeTab().(*TableTab)
			h.loaded(tt)
			all := len(tt.data.rs.rows)
			for _, how := range []string{"stop", "replace"} {
				h.submit(tt, tc.slow)
				h.waitFor("running on the server", func() bool { return tt.loadErr != nil || active() != "0" })
				if tt.loadErr != nil {
					t.Fatal(tt.loadErr)
				}
				if how == "stop" {
					h.press(key.NameEscape)
				} else {
					h.submit(tt, "")
				}
				h.waitFor(how+": cancelled on the server", func() bool { return active() == "0" })
				h.submit(tt, "")
				h.loaded(tt)
				if len(tt.data.rs.rows) != all {
					t.Fatalf("%s: %d rows, want %d", how, len(tt.data.rs.rows), all)
				}
			}
		})
	}
}

// TestUITableStructureReload: F5 and Reload read the structure again.
func TestUITableStructureReload(t *testing.T) {
	h, tt := safetyTable(t, "local")
	alter := func(q string) {
		t.Helper()
		if err := dbtest.Load(context.Background(), h.a.connState("lite").conn, q); err != nil {
			t.Fatal(err)
		}
	}
	cols := func() int {
		h.waitFor("structure", func() bool { return tt.info != nil && tt.structGrids[0].model != nil })
		return tt.structGrids[0].model.Rows()
	}
	tt.show("ddl")
	h.waitFor("ddl", func() bool { return tt.ddlState == 2 })
	tt.show("structure")
	h.frame()
	h.shot("table-structure")
	if cols() != 5 {
		t.Fatalf("%d columns", cols())
	}
	alter("ALTER TABLE customers ADD COLUMN vat TEXT")
	h.press(key.NameF5)
	h.loaded(tt)
	if cols() != 6 || len(tt.data.rs.cols) != 6 {
		t.Fatalf("after F5: %d columns in the structure, %d in the data", cols(), len(tt.data.rs.cols))
	}
	tt.show("ddl")
	h.waitFor("new ddl", func() bool { return tt.ddlState == 2 && strings.Contains(tt.ddl.Text(), "vat") })
	tt.show("data")
	h.frame()
	// sorted by a column that goes away: the default order is back
	i := slices.IndexFunc(tt.data.rs.cols, func(c db.Column) bool { return c.Name == "vat" })
	tt.sortBy(i)
	h.loaded(tt)
	if tt.sortCol != i || !strings.Contains(tt.query, "vat") {
		t.Fatalf("sort by vat: column %d, %s", tt.sortCol, tt.query)
	}
	alter("ALTER TABLE customers DROP COLUMN vat")
	tt.refreshAll()
	h.loaded(tt)
	if cols() != 5 || tt.sortField != "" || strings.Contains(tt.query, "vat") {
		t.Fatalf("after the drop: %d columns, sort %q, %s", cols(), tt.sortField, tt.query)
	}
	// a filter alone doesn't describe the table again
	info := tt.info
	h.submit(tt, "id = 2")
	h.loaded(tt)
	if tt.info != info {
		t.Error("filtering read the structure again")
	}
}

// TestUITableSaveError: the whole error shows, the edits stay.
func TestUITableSaveError(t *testing.T) {
	h, tt := safetyTable(t, "local")
	a := h.a
	if err := dbtest.Load(context.Background(), a.connState("lite").conn, `CREATE TRIGGER no_edit BEFORE UPDATE ON customers BEGIN SELECT RAISE(ABORT, 'this message is rather long because it explains to the user why customers are never updated from here, and it ends with THE-END'); END`); err != nil {
		t.Fatal(err)
	}
	tt.setText(0, 1, "Ada L.", false)
	tt.review()
	rev := a.overlay.(*SQLReview)
	rev.done = true
	rev.apply()
	h.waitFor("save error", func() bool { _, ok := a.overlay.(*ErrorDialog); return ok })
	d := a.overlay.(*ErrorDialog)
	h.frame()
	h.shot("table-save-error")
	if !strings.Contains(d.text, "THE-END") || tt.data.pending() != 1 || tt.saving {
		t.Fatalf("error %q, %d pending, saving %v", d.text, tt.data.pending(), tt.saving)
	}
	h.press(key.NameEscape)
	if a.overlay != nil {
		t.Fatal("Escape should close the error")
	}
	if tt.data.pending() != 1 {
		t.Fatal("closing the error dropped the edits")
	}
	// errors of the status bar open in full with a click
	a.flash("some other failure", true)
	h.frame()
	for x := float32(300); x < 1100 && a.overlay == nil; x += 40 {
		h.click(x, 888, 1)
	}
	if d, ok := a.overlay.(*ErrorDialog); !ok || d.text != "some other failure" {
		t.Fatalf("status bar click: %T", a.overlay)
	}
	a.overlay = nil
	tt.revert()
}

// TestUITableFilterByValue: the menu narrows the filter, or replaces it.
func TestUITableFilterByValue(t *testing.T) {
	h, tt := safetyTable(t, "local")
	h.submit(tt, "id = 1 OR id = 2")
	h.loaded(tt)
	tt.grid.SelectCell(1, 2) // NULL email
	h.menu(tt, "Filter by this value")
	h.loaded(tt)
	if got := tt.where.Text(); got != "(id = 1 OR id = 2) AND email IS NULL" || len(tt.data.rs.rows) != 1 {
		t.Fatalf("filter %q, %d rows", got, len(tt.data.rs.rows))
	}
	tt.grid.SelectCell(0, 1)
	h.menu(tt, "Filter by this value only")
	h.loaded(tt)
	if got := tt.where.Text(); got != "name = 'Linus'" || len(tt.data.rs.rows) != 1 {
		t.Fatalf("filter %q, %d rows", got, len(tt.data.rs.rows))
	}
}

// TestUITableRestore: a restored tab shows the same rows.
func TestUITableRestore(t *testing.T) {
	h, tt := safetyTable(t, "local")
	a := h.a
	h.submit(tt, "id > 1")
	h.loaded(tt)
	tt.sortBy(1)
	h.loaded(tt)
	tt.sortBy(1) // descending
	h.loaded(tt)
	want := tt.query
	a.saveWorkspace()
	a.tabs, a.tabIdx = nil, 0
	a.restoreTabs()
	i := a.findTab(func(x Tab) bool { _, ok := x.(*TableTab); return ok })
	a.tabIdx = i
	r := a.tabs[i].(*TableTab)
	h.loaded(r)
	if r == tt || r.query != want || r.grid.SortCol != 1 || !r.grid.SortDesc || len(r.data.rs.rows) != 2 {
		t.Fatalf("restored %q (want %q), sort %d %v", r.query, want, r.grid.SortCol, r.grid.SortDesc)
	}
	for _, v := range []string{"structure", "ddl", "data"} {
		r.show(v)
		if n := newTableTab(a, r.State()); n.view != v {
			t.Errorf("view %q restored as %q", v, n.view)
		}
	}
	st := r.State()
	st.Projection, st.SortText, st.Limit = "{a: 1}", "{b: -1}", "7"
	if got := newTableTab(a, st).State(); got != st {
		t.Errorf("state %+v, want %+v", got, st)
	}
	tt.Dispose()
}

// TestUIValuePanelInvalid: an invalid value stays in the panel wherever
// the user goes; Escape drops it.
func TestUIValuePanelInvalid(t *testing.T) {
	h, tt := safetyTable(t, "local")
	const name, balance = 1, 3
	h.clickCell(tt, 0, balance, 1)
	tt.value.toggle()
	h.settle(50 * time.Millisecond)
	orig := tt.value.editorText()
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.value.ed})
	h.typeText("z")
	bad := tt.value.editorText()
	if bad == orig {
		t.Fatal("nothing typed")
	}
	for i, leave := range []func(){
		func() { h.clickCell(tt, 2, name, 1) },
		func() { tt.value.toggle(); h.frame() },
		func() { tt.value.modeBtn[2].Click(); h.frame() },
	} {
		leave()
		s, _ := tt.grid.Selection()
		if !tt.value.open || tt.value.editorText() != bad || s.r1 != 0 || s.c1 != balance || tt.data.pending() != 0 {
			t.Fatalf("step %d: open %v text %q cell %d,%d pending %d", i, tt.value.open, tt.value.editorText(), s.r1, s.c1, tt.data.pending())
		}
	}
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.value.ed})
	h.press(key.NameEscape)
	if tt.value.editorText() != orig || tt.Dirty() != "" {
		t.Fatalf("Escape left %q", tt.value.editorText())
	}
	// a valid edit is kept when the panel closes
	h.clickCell(tt, 0, name, 1)
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.value.ed})
	h.typeText("Q")
	tt.value.toggle()
	h.frame()
	if tt.value.open || tt.data.pending() != 1 || !strings.Contains(tt.data.Value(0, name).(string), "Q") {
		t.Fatalf("closing: open %v, %d pending", tt.value.open, tt.data.pending())
	}
	tt.revert()
}
