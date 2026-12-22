//go:build dev && integration

package ui

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/unit"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// safetyTable opens the customers table of a fresh SQLite file.
func safetyTable(t *testing.T, connName string) (*harness, *TableTab) {
	t.Helper()
	path := sqliteFixture(t, 10)
	t.Cleanup(func() { os.Remove(path) })
	h := newHarness(t, []db.Config{{ID: "lite", Name: connName, Driver: "sqlite", File: path}}, Options{Connection: connName})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	h.a.openObject("lite", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable}, "data")
	tt := h.a.activeTab().(*TableTab)
	h.waitFor("data", func() bool { return tt.data != nil && tt.info != nil && !tt.running })
	return h, tt
}

// clickCell clicks a grid cell (n times: 2 = double click).
func (h *harness) clickCell(tt *TableTab, r, c, n int) {
	g := tt.grid
	x := h.a.sidebarWidth(layoutCtx(h)) + 1 + g.rowNumW
	for i := 0; i < c; i++ {
		x += g.colW[i]
	}
	g.lastClick = time.Time{}
	for range n {
		h.click(float32(x+12), float32(156+g.headerH+r*g.rowH+10), pointer.ButtonPrimary)
	}
}

// replaceCell opens the cell editor and types over its value.
func (h *harness) replaceCell(tt *TableTab, r, c int, text string) {
	h.t.Helper()
	h.clickCell(tt, r, c, 2)
	if !tt.grid.editing || tt.grid.editR != r || tt.grid.editC != c {
		h.t.Fatalf("cell %d,%d not being edited", r, c)
	}
	n := len([]rune(tt.grid.editor.Text()))
	h.events(key.SelectionEvent{Start: 0, End: n})
	h.events(key.EditEvent{Range: key.Range{Start: 0, End: n}, Text: text})
	if got := tt.grid.editor.Text(); got != text {
		h.t.Fatalf("cell editor holds %q, want %q", got, text)
	}
}

func TestUISafetyCellEditing(t *testing.T) {
	h, tt := safetyTable(t, "local")
	a := h.a
	const name, email, balance = 1, 2, 3

	// a NULL opened and left alone stays NULL: click elsewhere, Enter, Tab
	for _, leave := range []func(){
		func() { h.clickCell(tt, 0, name, 1) },
		func() { h.press(key.NameReturn) },
		func() { h.press(key.NameTab) },
	} {
		h.clickCell(tt, 1, email, 2)
		if !tt.grid.editing {
			t.Fatal("NULL cell not being edited")
		}
		leave()
		if tt.grid.editing || tt.data.pending() != 0 || tt.data.Value(1, email) != nil {
			t.Fatalf("untouched NULL: editing %v, %d pending, value %#v", tt.grid.editing, tt.data.pending(), tt.data.Value(1, email))
		}
	}
	// typed and erased: the empty string
	h.replaceCell(tt, 1, email, "x")
	h.replaceText(tt, "")
	h.press(key.NameReturn)
	if v := tt.data.Value(1, email); v != "" || tt.data.pending() != 1 {
		t.Fatalf("erased text: %#v, %d pending", v, tt.data.pending())
	}
	tt.revert()

	// a rejected value keeps the editor open with the text, wherever the
	// user tries to go
	h.replaceCell(tt, 0, balance, "12x")
	for i, leave := range []func(){
		func() { h.press(key.NameReturn) },
		func() { h.press(key.NameTab) },
		func() { h.clickCell(tt, 2, name, 1) },
		func() { h.press("S", key.ModShortcut) },
		func() { h.press(key.NameF5) },
	} {
		leave()
		if !tt.grid.editing || tt.grid.editor.Text() != "12x" || a.overlay != nil || !a.statusErr {
			t.Fatalf("step %d: editing %v text %q overlay %T status %q", i, tt.grid.editing, tt.grid.editor.Text(), a.overlay, a.status)
		}
		if !h.r.Source().Focused(&tt.grid.editor) {
			t.Fatalf("step %d: the cell editor lost the keyboard", i)
		}
	}
	h.press(key.NameEscape)
	if tt.grid.editing || tt.data.pending() != 0 {
		t.Fatal("Escape should cancel the edit")
	}

	// Ctrl+S with the editor open saves the value being typed
	h.replaceCell(tt, 0, name, "Ada L.")
	if tt.Dirty() == "" {
		t.Fatal("an open edit makes the tab dirty")
	}
	h.press("S", key.ModShortcut)
	rev, ok := a.overlay.(*SQLReview)
	if !ok || !strings.Contains(rev.ed.Text(), "Ada L.") {
		t.Fatalf("Ctrl+S: %T", a.overlay)
	}
	rev.done = true
	rev.apply()
	h.waitFor("saved", func() bool {
		return tt.data.pending() == 0 && !tt.saving && !tt.running && tt.data.Value(0, name) == "Ada L."
	})
	if tt.Dirty() != "" {
		t.Fatalf("dirty after saving: %s", tt.Dirty())
	}

	// the same from the value panel
	h.clickCell(tt, 2, name, 1)
	tt.value.open = true
	h.settle(50 * time.Millisecond)
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.value.ed})
	h.typeText("Q")
	if tt.Dirty() == "" {
		t.Fatal("an edit in the value panel makes the tab dirty")
	}
	h.press("S", key.ModShortcut)
	if rev, ok = a.overlay.(*SQLReview); !ok || !strings.Contains(rev.ed.Text(), "Q") {
		t.Fatalf("Ctrl+S from the panel: %T", a.overlay)
	}
	a.overlay = nil
	tt.revert()
	h.settle(50 * time.Millisecond)
	if tt.Dirty() != "" || tt.value.editorText() != "Grace Hopper" {
		t.Fatalf("revert left %q (%s)", tt.value.editorText(), tt.Dirty())
	}
	// an invalid value stays in the panel
	h.clickCell(tt, 2, balance, 1)
	h.r.Source().Execute(key.FocusCmd{Tag: &tt.value.ed})
	h.typeText("z")
	h.press("S", key.ModShortcut)
	if a.overlay != nil || !tt.value.edited || !strings.Contains(tt.value.editorText(), "z") {
		t.Fatalf("invalid panel value: overlay %T edited %v %q", a.overlay, tt.value.edited, tt.value.editorText())
	}
	tt.revert()
	tt.value.open = false
	h.frame()

	// closing the tab or quitting with an open editor asks
	h.replaceCell(tt, 0, name, "lost?")
	a.closeTab(a.tabIdx)
	if _, ok := a.overlay.(*Confirm); !ok || a.activeTab() != Tab(tt) {
		t.Fatalf("closing with an open edit: %T", a.overlay)
	}
	a.overlay = nil
	closed := false
	a.requestClose(func() { closed = true })
	if closed || a.overlay == nil {
		t.Fatal("quitting with an open edit should ask")
	}
	a.overlay = nil
}

// replaceText types over the whole text of the open cell editor.
func (h *harness) replaceText(tt *TableTab, text string) {
	n := len([]rune(tt.grid.editor.Text()))
	h.events(key.EditEvent{Range: key.Range{Start: 0, End: n}, Text: text})
}

// TestUISafetyMissingTable: a table that can't be described is asked for
// once, and again only on request or after reconnecting.
func TestUISafetyMissingTable(t *testing.T) {
	h, tt := safetyTable(t, "local")
	a, cs := h.a, h.a.connState("lite")
	exec := func(q string) {
		t.Helper()
		if err := dbtest.Load(context.Background(), cs.conn, q); err != nil {
			t.Fatal(err)
		}
	}
	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "gone", Type: db.ObjTable}, "data")
	gone := a.activeTab().(*TableTab)
	h.waitFor("failure", func() bool { return gone.infoErr != nil && gone.loadErr != nil })
	for _, view := range []string{"data", "structure"} {
		gone.show(view)
		n := cs.seq
		h.settle(300 * time.Millisecond)
		if cs.seq != n {
			t.Fatalf("%s: %d more describe calls while idle", view, cs.seq-n)
		}
	}
	exec("CREATE TABLE gone (id INTEGER PRIMARY KEY)")
	h.press(key.NameF5)
	h.waitFor("table found", func() bool { return gone.info != nil && gone.infoErr == nil })
	gone.show("data")
	h.waitFor("rows", func() bool { return gone.data != nil && gone.loadErr == nil })

	// a failed connection: one attempt, then the tab recovers by itself
	a.removeTab(gone)
	a.removeTab(tt)
	a.disconnect("lite")
	cfg, _ := a.prefs.Conn("lite")
	file := cfg.File
	cfg.File = file + ".missing"
	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "orders", Type: db.ObjTable}, "data")
	tt = a.activeTab().(*TableTab)
	h.waitFor("connection failure", func() bool { return tt.infoErr != nil })
	gen := cs.gen
	h.settle(300 * time.Millisecond)
	if cs.gen != gen || tt.loadErr == nil {
		t.Fatalf("%d more connection attempts, error %v", cs.gen-gen, tt.loadErr)
	}
	cfg.File = file
	cs.status = stIdle
	a.connect("lite", nil)
	h.waitFor("recovered", func() bool { return tt.info != nil && tt.data != nil && tt.loadErr == nil })
}

func TestUISafetyProtected(t *testing.T) {
	h, _ := safetyTable(t, "shop production")
	a := h.a
	// every new console is manual, with text or not
	for _, c := range []*ConsoleTab{a.newConsole("lite", "main", ""), a.newConsole("lite", "main", "DELETE FROM orders")} {
		if !c.manual {
			t.Errorf("console %q on a protected connection starts in auto-commit", c.ed.Text())
		}
	}
	c := h.console()
	c.manual = false
	if r := newConsoleTab(a, c.State()); r.manual {
		t.Error("a restored console keeps its mode")
	}
	// a duplicated console keeps text, schema and mode, protected or not
	stored, _ := a.prefs.Conn("lite")
	for _, prot := range []bool{false, true} {
		stored.Protected = &prot
		for _, manual := range []bool{false, true} {
			src := a.newConsole("lite", "main", "SELECT 42")
			src.manual = manual
			a.tabMenu(a.tabIdx)
			for _, it := range a.overlay.(*ContextMenu).items {
				if it.label == "Duplicate console" {
					it.action()
				}
			}
			a.overlay = nil
			dup := h.console()
			if dup == src || dup.ed.Text() != "SELECT 42" || dup.schema != "main" || dup.catalog != src.catalog || dup.manual != (manual || prot) {
				t.Errorf("duplicate (protected %v, manual %v): text %q schema %q manual %v", prot, manual, dup.ed.Text(), dup.schema, dup.manual)
			}
			a.removeTab(dup)
			a.removeTab(src)
		}
	}
	a.tabIdx = a.findTab(func(x Tab) bool { return x == Tab(c) })
	// SQLite rolls DDL back: manual mode doesn't ask, auto-commit does
	c.ed.SetText("DROP TABLE orders")
	c.run(false)
	cf, ok := a.overlay.(*Confirm)
	if !ok || cf.typeName == "" || cf.prodCtx == "" {
		t.Fatalf("auto-commit DROP: %T", a.overlay)
	}
	a.overlay = nil
	c.manual = true
	c.run(false)
	h.waitFor("drop", func() bool { return !c.running && len(c.results) == 1 })
	if a.overlay != nil || c.results[0].err != nil || !c.txActive {
		t.Fatalf("manual DROP: overlay %T err %v tx %v", a.overlay, c.results[0].err, c.txActive)
	}
	c.commit(true)
	h.waitFor("rollback", func() bool { return !c.txActive })
	// drop from the tree: the banner belongs to protected connections only
	ref := db.ObjectRef{Schema: "main", Name: "orders", Type: db.ObjTable}
	for _, prot := range []bool{true, false} {
		stored, _ := a.prefs.Conn("lite")
		stored.Protected = &prot
		a.dropObject("lite", ref, false)
		cf := a.overlay.(*Confirm)
		if cf.typeName != "orders" || (cf.prodCtx != "") != prot {
			t.Errorf("protected %v: typed %q banner %q", prot, cf.typeName, cf.prodCtx)
		}
		h.settle(50 * time.Millisecond)
		h.shot(map[bool]string{true: "safety-drop-protected", false: "safety-drop"}[prot])
		a.overlay = nil
	}
}

// TestUISafetyGuardQueued: the question of a running script waits behind
// an open dialog, and goes away with the script.
func TestUISafetyGuardQueued(t *testing.T) {
	h, _ := safetyTable(t, "shop production")
	a := h.a
	c := a.newConsole("lite", "main", "")
	ask := func(ctx context.Context) chan error {
		g, out := c.runtimeGuard(false), make(chan error, 1)
		go func() { out <- g(ctx, db.StmtWrite, "x.insertOne()") }()
		h.waitFor("question", func() bool { return len(a.overlayQueue) == 1 })
		return out
	}
	a.openConnDialog("")
	form := a.overlay
	ctx, cancel := context.WithCancel(context.Background())
	out := ask(ctx)
	if a.overlay != form {
		t.Fatalf("the form was replaced by %T", a.overlay)
	}
	cancel()
	if err := <-out; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.waitFor("question dropped", func() bool { return len(a.overlayQueue) == 0 })
	if a.overlay != form {
		t.Fatal("cancelling closed the form")
	}
	out = ask(context.Background())
	h.press(key.NameEscape) // closes the form, the question follows
	cf, ok := a.overlay.(*Confirm)
	if !ok {
		t.Fatalf("no question after the form: %T", a.overlay)
	}
	cf.accept()
	h.frame()
	if err := <-out; err != nil {
		t.Fatal(err)
	}
}

// TestUISafetyPermanentChanges: where a rollback can't undo a change, a
// protected connection asks in manual mode too.
func TestUISafetyPermanentChanges(t *testing.T) {
	for _, tc := range []struct {
		target, drop, write string
		tx                  bool // plain writes wait for the commit
	}{
		{"mysql", "DROP TABLE lumino_test.orders", "UPDATE lumino_test.customers SET name = name WHERE id = 1", true},
		{"clickhouse", "DROP TABLE lumino_test.orders", "INSERT INTO lumino_test.customers (id) VALUES (77)", false},
		{"cassandra", "DROP TABLE lumino_test.orders", "UPDATE lumino_test.customers SET name = 'x' WHERE id = 77", false},
		{"trino", "DROP TABLE memory.lumino_test.orders", "INSERT INTO memory.lumino_test.customers (id) VALUES (77)", false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			tg := dbtest.Targets()[tc.target]
			dbtest.Prepare(t, tg)
			cfg := tg.Config
			prot := true
			cfg.ID, cfg.Name, cfg.SavePassword, cfg.Protected = "db", "live "+tc.target, true, &prot
			h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
			a := h.a
			h.waitFor("console", func() bool { return h.console() != nil && a.connState("db").status == stReady })
			c := h.console()
			if !c.manual || c.hasTx() != tc.tx {
				t.Fatalf("manual %v, transactions %v", c.manual, c.hasTx())
			}
			h.shot("safety-" + tc.target)
			c.ed.SetText(tc.drop)
			c.run(false)
			cf, ok := a.overlay.(*Confirm)
			if !ok || cf.typeName == "" || c.running {
				t.Fatalf("DROP ran without confirmation: %T, running %v", a.overlay, c.running)
			}
			h.frame()
			h.shot("safety-" + tc.target + "-confirm")
			a.overlay = nil
			c.ed.SetText(tc.write)
			c.run(false)
			if _, asked := a.overlay.(*Confirm); asked == tc.tx {
				t.Fatalf("write: asked %v, transactions %v", asked, tc.tx)
			}
			if cf, ok := a.overlay.(*Confirm); ok { // confirmed: it runs, in auto-commit
				cf.accept()
			}
			h.waitFor("write", func() bool { return !c.running && len(c.results) == 1 })
			if err := c.results[0].err; err != nil || c.txActive != tc.tx {
				t.Fatalf("write: %v, open transaction %v", err, c.txActive)
			}
			if c.txActive {
				c.commit(true)
				h.waitFor("rollback", func() bool { return !c.txActive })
			}
		})
	}
}

// noTxSession fails to open transactions.
type noTxSession struct {
	db.Session
	ran int
}

func (s *noTxSession) Begin(context.Context) error { return errors.New("server says no") }
func (s *noTxSession) Execute(ctx context.Context, q string, args ...any) (db.Result, error) {
	s.ran++
	return s.Session.Execute(ctx, q, args...)
}

// TestUISafetyBeginFails: without its transaction a manual console must
// not run anything.
func TestUISafetyBeginFails(t *testing.T) {
	h, _ := safetyTable(t, "local")
	c := h.a.newConsole("lite", "main", "DELETE FROM customers;\nDELETE FROM orders;")
	c.manual = true
	opened := false
	c.withSession(func(db.Session) { opened = true }, func(err error) { t.Error(err) })
	h.waitFor("session", func() bool { return opened })
	s := &noTxSession{Session: c.sess}
	c.sess = s
	c.run(true)
	h.waitFor("refused", func() bool { return !c.running && len(c.results) == 1 })
	if err := c.results[0].err; s.ran != 0 || err == nil || !strings.Contains(err.Error(), "server says no") {
		t.Fatalf("%d statements ran, error %v", s.ran, err)
	}
}

// TestUISafetyMongoExport: the export dialog draws the document formats.
func TestUISafetyMongoExport(t *testing.T) {
	tg := dbtest.Targets()["mongo"]
	dbtest.Prepare(t, tg)
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "db", "mongo export", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("db").status == stReady })
	a.openObject("db", db.ObjectRef{Schema: tg.Schema, Name: "customers", Type: db.ObjCollection}, "data")
	tt := a.activeTab().(*TableTab)
	h.waitFor("data", func() bool { return tt.data != nil && !tt.running })
	d := newExportDialog(a, "db", tt.data.rs, &tt.ref)
	a.overlay = d
	h.frame()
	if len(d.formats) != 8 || len(d.fmtBtns) != len(d.formats) {
		t.Fatalf("%d formats, %d buttons", len(d.formats), len(d.fmtBtns))
	}
	// every format can be reached with the mouse
	seen := map[int]bool{}
	for y := float32(170); y <= 220; y += 12 {
		for x := float32(465); x < 970; x += 20 {
			h.click(x, y, pointer.ButtonPrimary)
			seen[d.format] = true
		}
	}
	if len(seen) != len(d.formats) {
		t.Errorf("formats clickable: %v", seen)
	}
	h.shot("safety-mongo-export")
	a.overlay = nil
}

// layoutCtx is a context with the window's size and scale.
func layoutCtx(h *harness) C {
	return C{Metric: unit.Metric{PxPerDp: 1, PxPerSp: 1}, Constraints: layout.Exact(h.size)}
}

// TestUISafetyEscape: Escape belongs to the popup or the find bar of the
// focused editor before the global shortcuts.
func TestUISafetyEscape(t *testing.T) {
	h, _ := safetyTable(t, "local")
	c := h.a.newConsole("lite", "main", "")
	h.focusEditor(c)
	h.typeText("sel")
	h.press(key.NameSpace, key.ModCtrl)
	h.waitFor("completion", func() bool { return c.ed.comp != nil })
	h.press(key.NameEscape)
	if c.ed.comp != nil {
		t.Error("Escape left the completion popup open")
	}
	h.press("F", key.ModShortcut)
	if !c.ed.find.open {
		t.Fatal("find bar not open")
	}
	h.press(key.NameEscape)
	if c.ed.find.open {
		t.Error("Escape left the find bar open")
	}
	// a dialog over an open find bar is what Escape closes
	h.focusEditor(c)
	h.press("F", key.ModShortcut)
	h.a.openConnDialog("")
	h.settle(50 * time.Millisecond)
	h.press(key.NameEscape)
	if h.a.overlay != nil || !c.ed.find.open {
		t.Errorf("Escape over a dialog: overlay %T, find open %v", h.a.overlay, c.ed.find.open)
	}
}
