//go:build dev && integration

package ui

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/transfer"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

const rowEditFixture = `
PRAGMA foreign_keys = ON;
CREATE TABLE staff (id INTEGER PRIMARY KEY, name TEXT, boss INTEGER REFERENCES staff(id));
INSERT INTO staff VALUES (1, 'Ann', NULL), (2, 'Bob', 1);
CREATE TABLE lots (site TEXT, lot INTEGER, label TEXT, PRIMARY KEY (site, lot));
INSERT INTO lots VALUES ('a', 1, 'one'), ('a', 2, 'two'), ('b', 2, 'three');
CREATE TABLE moves (id INTEGER PRIMARY KEY, site TEXT, lot INTEGER, qty INTEGER DEFAULT 5, at TIMESTAMP,
  twice INTEGER GENERATED ALWAYS AS (qty * 2), note TEXT, FOREIGN KEY (site, lot) REFERENCES lots (site, lot));
INSERT INTO moves (id, site, lot, qty, note) VALUES (1, 'a', 2, 10, 'x'), (2, 'b', NULL, 20, NULL), (3, 'b', 2, 30, '');
CREATE TABLE codes (code TEXT PRIMARY KEY, name TEXT, doc TEXT);
INSERT INTO codes VALUES ('IT', 'Italia', printf('%.*c', 60000, 'x')), ('FR', 'France', 'short');`

func rowEditTable(t *testing.T, table string) (*harness, *TableTab) {
	t.Helper()
	path := sqliteFixture(t, 10)
	t.Cleanup(func() { os.Remove(path) })
	conn, err := db.Open(context.Background(), &db.Config{Driver: "sqlite", File: path}, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	err = dbtest.Load(context.Background(), conn, rowEditFixture)
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local", Driver: "sqlite", File: path}}, Options{Connection: "local"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	return h, h.openTable(table)
}

func (h *harness) openTable(name string) *TableTab {
	h.t.Helper()
	h.a.openObject("lite", db.ObjectRef{Schema: "main", Name: name, Type: db.ObjTable}, "data")
	tt := h.a.activeTab().(*TableTab)
	h.loaded(tt)
	h.settle(50 * time.Millisecond)
	return tt
}

func (h *harness) selectCells(tt *TableTab, s cellRange) {
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.grid.tag})
	tt.grid.sel, tt.grid.hasSel = s, true
	h.frame()
}

// pasteText answers the clipboard request of a paste shortcut.
func (h *harness) pasteText(tt *TableTab, text string, mods ...key.Modifiers) {
	h.t.Helper()
	h.press("V", append(mods, key.ModShortcut)...)
	h.events(transfer.DataEvent{Type: "application/text", Open: func() io.ReadCloser { return io.NopCloser(strings.NewReader(text)) }})
}

// save applies the pending changes through the review; it returns the SQL.
func (h *harness) save(tt *TableTab) string {
	h.t.Helper()
	tt.review()
	rev, ok := h.a.overlay.(*SQLReview)
	if !ok {
		h.t.Fatalf("no review: %T, %s", h.a.overlay, h.a.status)
	}
	sql := rev.ed.Text()
	h.frame()
	rev.ok.Click()
	h.waitFor("save", func() bool { return !tt.saving && h.a.overlay != h.a.shownOverlay || !tt.saving && h.a.overlay == nil })
	if d, ok := h.a.overlay.(*Confirm); ok {
		h.t.Fatalf("not saved: %s\n%s", d.msg, sql)
	}
	h.loaded(tt)
	if tt.data.pending() != 0 {
		h.t.Fatalf("not saved: %s\n%s", h.a.status, sql)
	}
	return sql
}

func rowText(tt *TableTab, r int) string {
	var out []string
	for c, col := range tt.data.rs.cols {
		out = append(out, db.FormatValue(tt.data.Value(r, c), col.Kind))
	}
	return strings.Join(out, "|")
}

func TestUIForeignKeyLinks(t *testing.T) {
	h, tt := rowEditTable(t, "moves")
	a := h.a
	h.shot("fk-arrows")
	for r, want := range []bool{true, false, true} { // a NULL part references nothing
		if tt.hasLink(r, 1) != want || tt.hasLink(r, 2) != want || tt.hasLink(r, 0) {
			t.Errorf("row %d: links %v %v %v", r, tt.hasLink(r, 0), tt.hasLink(r, 1), tt.hasLink(r, 2))
		}
	}
	// a click on the arrow
	g := tt.grid
	x := a.sidebarWidth(layoutCtx(h)) + 1 + g.rowNumW + g.colW[0] + g.colW[1] - 8
	h.click(float32(x), float32(156+g.headerH+10), pointer.ButtonPrimary)
	lots, ok := a.activeTab().(*TableTab)
	if !ok || lots.ref.Name != "lots" {
		t.Fatalf("active tab %v", a.activeTab().Title())
	}
	h.loaded(lots)
	if lots.data.Rows() != 1 || rowText(lots, 0) != "a|2|two" {
		t.Fatalf("%s: %d rows", lots.where.Text(), lots.data.Rows())
	}
	h.shot("fk-followed")
	// the same row again: the same tab; another one: a new tab
	n := len(a.tabs)
	for i, r := range []int{0, 2} {
		a.tabIdx = a.findTab(func(x Tab) bool { return x == Tab(tt) })
		h.frame()
		h.selectCells(tt, cellRange{r, 2, r, 2})
		h.press(key.NameF4)
		if len(a.tabs) != n+i || a.activeTab() == Tab(tt) {
			t.Errorf("row %d: %d tabs, were %d", r, len(a.tabs), n)
		}
	}
	// the navigator opens the whole table
	if all := h.openTable("lots"); all != lots && all.where.Text() != "" {
		t.Error("the navigator should prefer the tab without filter")
	}
	staff := h.openTable("staff")
	h.selectCells(staff, cellRange{1, 2, 1, 2})
	h.menu(staff, "Open row in staff")
	boss := a.activeTab().(*TableTab)
	h.loaded(boss)
	if boss == staff || boss.data.Rows() != 1 || rowText(boss, 0) != "1|Ann|NULL" {
		t.Errorf("self reference: %d rows", boss.data.Rows())
	}
}

func TestUIRowPanel(t *testing.T) {
	h, tt := rowEditTable(t, "moves")
	p := tt.value.row
	h.selectCells(tt, cellRange{0, 0, 0, 0})
	h.press(key.NameSpace)
	h.settle(50 * time.Millisecond)
	if !tt.value.open || !tt.value.rowTab {
		t.Fatal("Space should open the row")
	}
	h.shot("row-panel")
	note := colNamed(tt.data.rs.cols, "note")
	edit := func(c int, text string) {
		t.Helper()
		p.fields[c].cell.Click()
		h.settle(40 * time.Millisecond)
		if p.col != c {
			t.Fatalf("column %d not being edited: %s", c, h.a.status)
		}
		h.events(key.EditEvent{Range: key.Range{Start: 0, End: len([]rune(p.ed.Text()))}, Text: text})
	}
	edit(note, "hello")
	h.press(key.NameReturn)
	if tt.data.Value(0, note) != "hello" || tt.data.pending() != 1 {
		t.Fatalf("note %v, %d pending", tt.data.Value(0, note), tt.data.pending())
	}
	// an invalid value stays open, Escape drops it; selecting another row
	// goes back to it
	qty := colNamed(tt.data.rs.cols, "qty")
	edit(qty, "many")
	h.selectCells(tt, cellRange{1, 0, 1, 0})
	if s, _ := tt.grid.Selection(); s.r0 != 0 || p.col != qty {
		t.Errorf("selection %v, editing %d", s, p.col)
	}
	h.press(key.NameEscape)
	if p.col >= 0 || tt.data.CellChanged(0, qty) {
		t.Error("Escape should drop the value")
	}
	tt.revert()
	// several rows
	h.selectCells(tt, cellRange{0, 0, 2, 6})
	h.settle(50 * time.Millisecond)
	h.shot("row-panel-many")
	edit(qty, "")
	h.press(key.NameReturn) // different values left alone
	if tt.data.pending() != 0 {
		t.Error("nothing was typed")
	}
	h.selectCells(tt, cellRange{0, 0, 2, 6})
	edit(qty, "7")
	if tt.Dirty() == "" || !tt.openEdit() {
		t.Error("an open edit makes the tab dirty")
	}
	if !tt.flushEdits() || tt.data.pending() != 3 {
		t.Errorf("%d pending", tt.data.pending())
	}
	// computed columns
	p.fields[5].cell.Click()
	h.settle(40 * time.Millisecond)
	if p.col >= 0 {
		t.Error("a computed column can't be edited")
	}
	h.save(tt)
	for r := range 3 {
		if got := tt.data.Value(r, qty); got != int64(7) {
			t.Errorf("row %d: %v", r, got)
		}
	}
	p.search.SetText("sit")
	h.settle(50 * time.Millisecond)
	h.shot("row-panel-search")
}

func TestUIRowPanelLargeValue(t *testing.T) {
	h, tt := rowEditTable(t, "codes")
	r := 0
	if !isDeferred(tt.data.Value(0, 2)) {
		r = 1
	}
	p := tt.value.row
	h.selectCells(tt, cellRange{r, 0, r, 0})
	h.press(key.NameSpace)
	h.settle(300 * time.Millisecond)
	if !isDeferred(tt.data.Value(r, 2)) {
		t.Fatal("the row panel must not load large values by itself")
	}
	p.fields[2].cell.Click()
	h.settle(40 * time.Millisecond)
	if p.col >= 0 || tt.setColumn([]int{r}, 2, "x") || tt.data.pending() != 0 {
		t.Error("a value never read was edited")
	}
	h.shot("row-panel-large")
	p.fields[2].load.Click()
	h.waitFor("value", func() bool { return !isDeferred(tt.data.Value(r, 2)) })
}

func TestUIPasteCells(t *testing.T) {
	h, tt := rowEditTable(t, "moves")
	cols := tt.data.rs.cols
	qty, at, twice, note := colNamed(cols, "qty"), colNamed(cols, "at"), colNamed(cols, "twice"), colNamed(cols, "note")
	// one value on every selected cell
	h.selectCells(tt, cellRange{0, note, 2, note})
	h.pasteText(tt, "same, really")
	for r := range 3 {
		if tt.data.Value(r, note) != "same, really" {
			t.Errorf("row %d: %v", r, tt.data.Value(r, note))
		}
	}
	tt.revert()
	// a block: invalid values, computed columns and what is outside skipped
	h.selectCells(tt, cellRange{1, qty, 1, qty})
	h.pasteText(tt, "1\t2024-01-02 03:04:05\t9\tn1\tout\r\nx\t\t9\t\tout\r\n3\t\t9\tn3\tout\r\n")
	if tt.data.Value(1, qty) != int64(1) || tt.data.Value(2, qty) != int64(30) || tt.data.Value(1, note) != "n1" || tt.data.Value(2, note) != "" ||
		tt.data.Value(2, at) != nil || tt.data.CellChanged(1, twice) {
		t.Errorf("pasted %s / %s", rowText(tt, 1), rowText(tt, 2))
	}
	if !strings.Contains(h.a.status, "Pasted 5 cell(s)") || !strings.Contains(h.a.status, "skipped") {
		t.Errorf("status %q", h.a.status)
	}
	h.shot("paste-cells")
	tt.revert()
	// NULL and the empty string survive a copy between grids
	h.selectCells(tt, cellRange{1, note, 2, note})
	h.press("C", key.ModShortcut)
	clip := h.a.gridClip.text
	h.selectCells(tt, cellRange{0, note, 0, note})
	h.pasteText(tt, clip)
	if tt.data.Value(0, note) != nil || tt.data.Value(1, note) != "" {
		t.Errorf("%#v %#v", tt.data.Value(0, note), tt.data.Value(1, note))
	}
	tt.revert()
	if n := tt.data.pending(); n != 0 {
		t.Fatal(n)
	}
	// special values
	h.selectCells(tt, cellRange{0, qty, 1, qty})
	h.menu(tt, "Set DEFAULT")
	h.selectCells(tt, cellRange{0, at, 0, at})
	h.menu(tt, "Set NOW()")
	h.settle(50 * time.Millisecond)
	h.shot("special-values")
	if sql := h.save(tt); !strings.Contains(sql, "qty = (5)") || !strings.Contains(sql, "at = CURRENT_TIMESTAMP") {
		t.Error(sql)
	}
	if tt.data.Value(0, qty) != int64(5) || tt.data.Value(0, at) == nil {
		t.Errorf("saved %s", rowText(tt, 0))
	}
}

func TestUIPasteAndDuplicateRows(t *testing.T) {
	h, tt := rowEditTable(t, "moves")
	h.selectCells(tt, cellRange{0, 0, 0, 0})
	h.pasteText(tt, "id\tNOTE\tsite\tlot\tqty\n77\tp1\ta\t1\t\n78\tp2\tb\t2\t4\n", key.ModShift)
	if len(tt.data.inserted) != 2 || !strings.Contains(h.a.status, "Added 2 row(s)") {
		t.Fatalf("%d rows, %q", len(tt.data.inserted), h.a.status)
	}
	h.shot("paste-rows")
	h.save(tt)
	if got := rowText(tt, 3); !strings.HasPrefix(got, "4|a|1|5|") || !strings.HasSuffix(got, "|10|p1") {
		t.Errorf("row 4: %s", got)
	}
	// duplicates: the id and the computed column belong to the database
	h.selectCells(tt, cellRange{0, 0, 1, 0})
	h.press("D", key.ModShortcut)
	if sql := h.save(tt); strings.Contains(sql, "twice") || strings.Contains(sql, "(id") {
		t.Error(sql)
	}
	if got := rowText(tt, 5); got != "6|a|2|10|NULL|20|x" {
		t.Errorf("copy: %s", got)
	}
	// composite key: copied, one part to change
	lots := h.openTable("lots")
	h.selectCells(lots, cellRange{1, 0, 1, 0})
	h.press("D", key.ModShortcut)
	if rowText(lots, 3) != "a|2|two" || !strings.Contains(h.a.status, "key") {
		t.Errorf("%s, %q", rowText(lots, 3), h.a.status)
	}
	lots.revert()
	// key typed by the user: empty, and the large value read first
	codes := h.openTable("codes")
	r := slices.IndexFunc(codes.data.rs.rows, func(r db.Row) bool { return r[0] == "IT" })
	h.selectCells(codes, cellRange{r, 0, r, 0})
	h.press("D", key.ModShortcut)
	h.waitFor("copy", func() bool { return len(codes.data.inserted) == 1 })
	if s, _ := codes.grid.Selection(); s.r0 != 2 || s.c0 != 0 || codes.data.Value(2, 0) != nil {
		t.Errorf("selection %v, key %v", s, codes.data.Value(2, 0))
	}
	h.shot("duplicate-key")
	if !codes.setText(2, 0, "IX", false) {
		t.Fatal(h.a.status)
	}
	h.save(codes)
	conn := h.a.connState("lite").conn
	s, err := conn.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, rows, err := dbtest.Query(context.Background(), s, "SELECT name, length(doc) FROM codes WHERE code = 'IX'")
	if err != nil || len(rows) != 1 || rows[0][0] != "Italia" || rows[0][1] != int64(60000) {
		t.Errorf("copy %v %v", rows, err)
	}
}

func TestUIReadOnlyRowEdits(t *testing.T) {
	h, tt := rowEditTable(t, "moves")
	c, _ := h.a.prefs.Conn("lite")
	c.ReadOnly = true
	h.selectCells(tt, cellRange{0, 0, 0, 6})
	h.press("D", key.ModShortcut)
	h.pasteText(tt, "1", key.ModShift)
	h.pasteText(tt, "1")
	h.press("N", key.ModShortcut, key.ModShift)
	tt.setColumn([]int{0}, 6, "x")
	if tt.data.pending() != 0 {
		t.Errorf("%d changes on a read-only connection", tt.data.pending())
	}
}

func TestUIUnfilteredWarning(t *testing.T) {
	h, _ := safetyTable(t, "local")
	a := h.a
	c := a.newConsole("lite", "main", "UPDATE customers SET email = 'x'")
	h.waitFor("connected", func() bool { return c.lang != nil || a.connState("lite").status == stReady })
	h.frame()
	run := func(text string) *Confirm {
		t.Helper()
		a.overlay = nil
		c.ed.SetText(text)
		c.stmts, c.results = nil, nil
		h.frame()
		c.run(true)
		d, _ := a.overlay.(*Confirm)
		if d == nil {
			h.waitFor("run", func() bool { return !c.running && len(c.results) > 0 })
			if rs := c.lastErr(); rs != nil {
				t.Fatal(rs.err)
			}
		}
		return d
	}
	d := run("UPDATE customers SET email = 'x'")
	if d == nil || d.typeName != "" || c.running {
		t.Fatalf("no plain confirmation: %+v", d)
	}
	h.settle(50 * time.Millisecond)
	h.shot("unfiltered-warning")
	d.accept()
	h.waitFor("run", func() bool { return !c.running && len(c.results) > 0 })
	if c.results[0].affected != 3 {
		t.Errorf("%d rows", c.results[0].affected)
	}
	for _, q := range []string{"UPDATE customers SET email = 'y' WHERE id = 1", "CREATE TABLE tmp_x (a)", "DROP TABLE tmp_x"} {
		if run(q) != nil {
			t.Errorf("%s: asked", q)
		}
	}
	if run("SELECT 1; DELETE FROM orders") == nil {
		t.Error("a script with an unfiltered DELETE should ask")
	}
	a.prefs.SetWarnUnfiltered(false)
	if run("DELETE FROM orders") != nil {
		t.Error("asked with the preference off")
	}
	// the preference doesn't weaken protected and read-only connections
	yes := true
	cfg, _ := a.prefs.Conn("lite")
	cfg.Protected = &yes
	if d := run("DELETE FROM orders"); d == nil || d.typeName == "" {
		t.Error("a protected connection should ask to type its name")
	}
	a.overlay, cfg.Protected, cfg.ReadOnly = nil, nil, true
	a.prefs.SetWarnUnfiltered(true)
	c.ed.SetText("DELETE FROM orders")
	c.stmts, c.results = nil, nil
	c.run(true)
	if a.overlay != nil || c.running || !strings.Contains(a.status, "read-only") {
		t.Errorf("read-only: %T %q", a.overlay, a.status)
	}
}

func TestUIGithubButton(t *testing.T) {
	var opened []string
	old := openURL
	openURL = func(u string) error { opened = append(opened, u); return nil }
	defer func() { openURL = old }()
	h := newHarness(t, nil, Options{})
	h.settle(50 * time.Millisecond)
	h.shot("github-dark")
	side := h.a.sidebarWidth(layoutCtx(h))
	h.click(float32(side-8-11), float32(titleBarHeight)/2, pointer.ButtonPrimary)
	if len(opened) != 1 || opened[0] != "https://github.com/twoojoo/lumino" {
		t.Errorf("opened %q", opened)
	}
	h.a.setThemeName("ayu-light")
	h.a.sidebar.width = 1 // the narrowest
	h.settle(50 * time.Millisecond)
	h.shot("github-light-narrow")
}
