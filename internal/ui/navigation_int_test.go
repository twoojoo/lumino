//go:build integration

package ui

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gioui.org/f32"
	"gioui.org/io/key"
	"gioui.org/io/pointer"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// navHarness is an app connected to a small SQLite file, with a console.
func navHarness(t *testing.T) *harness {
	t.Helper()
	path := sqliteFixture(t, 10)
	t.Cleanup(func() { os.Remove(path) })
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local", Driver: "sqlite", File: path}}, Options{Connection: "local"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	return h
}

func (h *harness) row(key string) (int, treeRow) {
	for i, r := range h.a.sidebar.rows {
		if r.key == key {
			return i, r
		}
	}
	return -1, treeRow{}
}

func (h *harness) scroll(x, y, dy float32) {
	h.events(pointer.Event{Kind: pointer.Scroll, Position: f32.Pt(x, y), Scroll: f32.Pt(0, dy), Source: pointer.Mouse})
}

func TestUINavFormsKeepText(t *testing.T) {
	h := navHarness(t)
	a := h.a
	outside := func() { h.click(5, 895, pointer.ButtonPrimary); h.frame() }
	esc := func() { h.press(key.NameEscape); h.frame() }

	// untouched forms close at once
	for _, leave := range []func(){outside, esc} {
		a.openConnDialog("lite")
		h.frame()
		leave()
		if a.overlay != nil {
			t.Fatalf("untouched form: %T still open", a.overlay)
		}
	}
	var typed string
	forms := map[string]func() overlay{
		"connection": func() overlay {
			a.openConnDialog("")
			d := a.overlay.(*ConnDialog)
			d.host.SetText("db.example.com")
			return d
		},
		"document": func() overlay {
			de := newDocEditor(a, db.GenericSQL, "Edit", "", "{}", false, nil, func(s string) error { return nil })
			de.ed.SetText("{a: 1}")
			a.overlay = de
			return de
		},
		"fields": func() overlay {
			f := newFormDialog(a, db.GenericSQL, "Form", "", func(v []string) error { typed = v[0]; return nil }, plainField("Name", "", "", false))
			f.fields[0].text.SetText("abc")
			a.overlay = f
			return f
		},
		"assistant": func() overlay {
			s := newAISettings(a, a.ai)
			s.model.SetText("other-model")
			a.overlay = s
			return s
		},
	}
	for name, open := range forms {
		for i, leave := range []func(){outside, esc} {
			form := open()
			h.frame()
			leave()
			c, ok := a.overlay.(*Confirm)
			if !ok {
				t.Fatalf("%s/%d: %T instead of a confirmation", name, i, a.overlay)
			}
			// Esc on the question goes back to the form
			esc()
			if a.overlay != form {
				t.Fatalf("%s/%d: %T instead of the form", name, i, a.overlay)
			}
			leave()
			c = a.overlay.(*Confirm)
			c.cancel.Click()
			h.frame()
			h.frame()
			if a.overlay != form {
				t.Fatalf("%s/%d: Keep editing: %T", name, i, a.overlay)
			}
			leave()
			a.overlay.(*Confirm).accept()
			h.frame()
			if a.overlay != nil {
				t.Fatalf("%s/%d: %T after discarding", name, i, a.overlay)
			}
		}
	}
	if typed != "" {
		t.Error("the form was submitted")
	}
}

func TestUINavFormError(t *testing.T) {
	h := navHarness(t)
	a := h.a
	a.openConnDialog("")
	d := a.overlay.(*ConnDialog)
	d.port.SetText("abc")
	h.frame()
	d.connectBtn.Click()
	h.frame()
	h.frame()
	if d.err == "" || d.done || d.d.err != d.err {
		t.Fatalf("error %q, in the footer %q, done %v", d.err, d.d.err, d.done)
	}
	if d.d.list.Position.Offset != 0 {
		t.Error("the form scrolled")
	}
	h.shot("nav-form-error")
}

func TestUINavFocus(t *testing.T) {
	h := navHarness(t)
	a := h.a
	focused := func(what string) {
		t.Helper()
		h.frame()
		c := h.console()
		if c == nil || !h.r.Source().Focused(c.ed) {
			t.Fatalf("%s: the editor has no keyboard", what)
		}
	}
	h.press("T", key.ModShortcut)
	focused("new console")
	h.typeText("SELECT 1")
	if got := h.console().ed.Text(); got != "SELECT 1" {
		t.Fatalf("typed after Ctrl+T: %q", got)
	}
	h.press("K", key.ModShortcut)
	p, ok := a.overlay.(*Picker)
	if !ok || !h.r.Source().Focused(&p.editor) {
		t.Fatalf("palette: %T without the keyboard", a.overlay)
	}
	h.press(key.NameEscape)
	focused("palette closed")
	h.typeText("2")
	if got := h.console().ed.Text(); got != "SELECT 12" {
		t.Fatalf("typed after the palette: %q", got)
	}
	h.press(key.NameTab, key.ModCtrl)
	focused("next tab")

	// a picker opened by a click gets the keyboard and keeps it
	a.tabListBtn.Click()
	h.settle(60 * time.Millisecond)
	if p, ok = a.overlay.(*Picker); !ok || !h.r.Source().Focused(&p.editor) {
		t.Fatalf("tab list: %T without the keyboard", a.overlay)
	}
	p.editor.SetText("console 2") // the harness types at the start
	h.press(key.NameReturn)
	focused("tab list")
	if h.console().title != "console 2" {
		t.Errorf("picked %q", h.console().title)
	}

	// a table takes the keyboard, back to where it was after a dialog
	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable}, "data")
	tt := a.activeTab().(*TableTab)
	h.loaded(tt)
	h.clickCell(tt, 1, 1, 1)
	h.press("K", key.ModShortcut)
	h.press(key.NameEscape)
	h.frame()
	if !h.r.Source().Focused(&tt.grid.tag) {
		t.Error("the grid lost the keyboard")
	}
	h.r.Source().Execute(key.FocusCmd{Tag: tt.where})
	h.frame()
	h.press("K", key.ModShortcut)
	h.press(key.NameEscape)
	h.frame()
	if !h.r.Source().Focused(tt.where) {
		t.Error("the filter lost the keyboard")
	}
	// the tree keeps it while it opens tables
	h.r.Source().Execute(key.FocusCmd{Tag: &a.sidebar.focusTag})
	h.frame()
	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "orders", Type: db.ObjTable}, "data")
	h.loaded(a.activeTab().(*TableTab))
	if !h.r.Source().Focused(&a.sidebar.focusTag) {
		t.Error("the tree lost the keyboard")
	}
	a.openObject("lite", tt.ref, "data") // already loaded
	h.settle(60 * time.Millisecond)
	if a.activeTab() != Tab(tt) || !h.r.Source().Focused(&a.sidebar.focusTag) {
		t.Error("the tree lost the keyboard to a loaded table")
	}
}

func TestUINavManyTabs(t *testing.T) {
	h := navHarness(t)
	a := h.a
	if a.tabStrip.overflow {
		t.Fatal("one tab overflows")
	}
	for range 24 {
		a.newConsole("lite", "main", "")
	}
	h.settle(60 * time.Millisecond)
	if !a.tabStrip.overflow || a.tabStrip.off == 0 {
		t.Fatalf("25 tabs: overflow %v, offset %d", a.tabStrip.overflow, a.tabStrip.off)
	}
	h.shot("nav-many-tabs")
	// the + button is still on screen: at the right end of the strip
	n := len(a.tabs)
	h.click(1440-14, 38+17, pointer.ButtonPrimary)
	h.frame()
	if len(a.tabs) != n+1 {
		t.Fatalf("+ not reachable: %d tabs, want %d (overlay %T)", len(a.tabs), n+1, a.overlay)
	}
	h.settle(60 * time.Millisecond)
	// the wheel scrolls, the active tab doesn't pull the strip back
	h.scroll(700, 38+17, -1e5)
	h.settle(60 * time.Millisecond)
	if a.tabStrip.off != 0 {
		t.Fatalf("offset %d after scrolling to the start", a.tabStrip.off)
	}
	a.tabIdx = len(a.tabs) - 1
	a.cycleTab(-1)
	h.settle(60 * time.Millisecond)
	if a.tabStrip.off == 0 {
		t.Error("the active tab is off screen")
	}
	// tooltip with the whole title
	h.scroll(700, 38+17, -1e5)
	h.events(pointer.Event{Kind: pointer.Move, Position: f32.Pt(330, 38+17), Source: pointer.Mouse})
	h.settle(tipDelay + 200*time.Millisecond)
	if !strings.HasPrefix(a.tip.key, "tab/") || !strings.Contains(a.tip.text, "console") {
		t.Errorf("tooltip %+v", a.tip)
	}
}

func TestUINavManyResults(t *testing.T) {
	h := navHarness(t)
	c := h.console()
	c.ed.SetText(strings.Repeat("SELECT * FROM customers;\n", 30))
	h.focusEditor(c)
	h.press(key.NameReturn, key.ModShortcut|key.ModShift)
	h.waitFor("results", func() bool { return !c.running && len(c.results) == 30 })
	c.resIdx = 29
	h.settle(60 * time.Millisecond)
	if !c.resStrip.overflow || c.resStrip.off == 0 {
		t.Fatalf("30 results: overflow %v, offset %d", c.resStrip.overflow, c.resStrip.off)
	}
	h.shot("nav-many-results")
	// Value, the last button, can be clicked
	h.click(1440-30, float32(c.resultsY()), pointer.ButtonPrimary)
	h.frame()
	if !c.value.open {
		t.Error("the Value button is off screen")
	}
}

// resultsY is the middle of the results strip in window coordinates.
func (t *ConsoleTab) resultsY() int { return 40 + 34 + 37 + t.divTop + 17 }

func TestUINavConsoleNames(t *testing.T) {
	h := navHarness(t)
	a := h.a
	title := func(i int) string { return a.tabs[i].(*ConsoleTab).title }
	a.newConsole("lite", "main", "")
	a.newConsole("lite", "main", "")
	a.removeTab(a.tabs[1])
	a.newConsole("lite", "main", "")
	if title(1) != "console 3" || title(2) != "console 2" {
		t.Fatalf("names %q, %q", title(1), title(2))
	}
	// workspaces saved with duplicates
	st := a.tabs[1].State()
	if c := newConsoleTab(a, st); c.title != "console 4" {
		t.Errorf("restored duplicate named %q", c.title)
	}
	a.tabIdx = 1
	a.tabMenu(1)
	for _, it := range a.overlay.(*ContextMenu).items {
		if it.label == "Rename…" {
			it.action()
		}
	}
	f, ok := a.overlay.(*FormDialog)
	if !ok {
		t.Fatalf("rename: %T", a.overlay)
	}
	f.fields[0].text.SetText("  ")
	f.run()
	if f.done || f.err == "" {
		t.Error("empty name accepted")
	}
	f.fields[0].text.SetText("monthly report")
	f.run()
	h.frame()
	x := a.tabs[1].(*ConsoleTab)
	if x.title != "monthly report" || x.queryName() != "monthly report" || x.State().Title != "monthly report" {
		t.Errorf("renamed to %q (query %q)", x.title, x.queryName())
	}
}

func TestUINavTree(t *testing.T) {
	h := navHarness(t)
	a, s := h.a, h.a.sidebar
	h.frame()
	ck := connKey("lite")
	was := s.expanded[ck]
	i, _ := h.row(ck)
	if i != 0 {
		t.Fatalf("connection at row %d", i)
	}
	// find the row: the first y that selects it
	y := float32(0)
	for try := float32(90); try < 220 && y == 0; try += 6 {
		s.sel = ""
		h.click(120, try, pointer.ButtonPrimary)
		if s.sel == ck {
			y = try + 8
		}
		h.settle(20 * time.Millisecond)
	}
	if y == 0 {
		t.Fatal("connection row not found")
	}
	if s.expanded[ck] != was {
		t.Fatal("a click on the name toggled the connection")
	}
	time.Sleep(400 * time.Millisecond) // not a double click
	for range 2 {
		was = s.expanded[ck]
		h.click(15, y, pointer.ButtonPrimary)
		h.frame()
		if s.expanded[ck] == was {
			t.Fatalf("a click on the arrow did nothing (expanded %v)", was)
		}
	}
	h.shot("nav-tree")

	// the filter searches a schema never opened
	k := metaKey{schema: "main"}
	a.connState("lite").refreshSchema(k)
	s.expand(schemaKey("lite", k), false)
	s.expand(ck, false)
	s.filter.SetText("custom")
	o := objKey("lite", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable})
	h.waitFor("filter result", func() bool { i, _ := h.row(o); return i >= 0 })
	s.filter.SetText("nosuchthing")
	h.waitFor("no match", func() bool { i, _ := h.row(catKey("lite", "") + "|nomatch"); return i >= 0 })
	s.filter.SetText("")
	h.frame()
	if len(s.rows) != 1 {
		t.Errorf("%d rows with the filter cleared, want the collapsed connection", len(s.rows))
	}
}

// TestUINavStartup: at startup only the connection of the active tab is
// opened, whatever was expanded in the tree.
func TestUINavStartup(t *testing.T) {
	path := sqliteFixture(t, 10)
	t.Cleanup(func() { os.Remove(path) })
	var conns []db.Config
	for i := range 3 {
		conns = append(conns, db.Config{ID: fmt.Sprintf("c%d", i), Name: fmt.Sprintf("prod %d", i), Driver: "sqlite", File: path})
	}
	h := newHarness(t, conns, Options{})
	p := h.a.prefs
	inner := schemaKey("c2", metaKey{schema: "main"})
	p.Expanded = []string{connKey("c0"), connKey("c1"), connKey("c2"), inner}
	p.Tabs = []prefs.TabState{{Kind: "console", ConnID: "c1", Text: "SELECT 1"}}
	p.ActiveTab = 0
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	a := newApp(Options{}, nil)
	a.winFocused = true
	h.a.shutdown()
	h.a = a
	a.start()
	h.settle(500 * time.Millisecond)
	for id, want := range map[string]bool{"c0": false, "c1": true, "c2": false} {
		if got := a.connState(id).status != stIdle; got != want {
			t.Errorf("%s: connected %v, want %v", id, got, want)
		}
	}
	// filtering doesn't connect either, and says what it leaves out
	a.sidebar.filter.SetText("customers")
	h.settle(200 * time.Millisecond)
	if a.connState("c0").status != stIdle {
		t.Error("the filter connected c0")
	}
	if _, r := h.row(connKey("c0")); !strings.Contains(r.extra, "not searched") {
		t.Errorf("no hint on c0: %q", r.extra)
	}
	a.sidebar.filter.SetText("")
	// what was open below the connection is kept
	a.sidebar.expand(connKey("c2"), true)
	h.waitFor("c2 objects", func() bool {
		i, _ := h.row(folderKey("c2", metaKey{schema: "main"}, db.ObjTable))
		return i >= 0
	})
}
