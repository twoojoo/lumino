//go:build dev && integration

package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// demoRecorder writes the frames of the README animation and an ffmpeg concat
// list with how long each one stays on screen.
type demoRecorder struct {
	h    *harness
	n    int
	list strings.Builder
}

func (d *demoRecorder) hold(t time.Duration) {
	name := fmt.Sprintf("demo-%04d", d.n)
	d.n++
	d.h.frame()
	d.h.shot(name)
	fmt.Fprintf(&d.list, "file '%s.png'\nduration %.3f\n", name, t.Seconds())
}

func (d *demoRecorder) typeText(s string) {
	for _, r := range s {
		d.h.typeText(string(r))
		d.hold(60 * time.Millisecond)
	}
}

// TestUISiteDemo records the animation of the README (docs/img/demo.gif):
// a query written with completion, a scroll through a million rows and an edit
// with its SQL review. It runs only with LUMINO_SITE_SHOTS=<dir>.
func TestUISiteDemo(t *testing.T) {
	out := os.Getenv("LUMINO_SITE_SHOTS")
	if out == "" {
		t.Skip("LUMINO_SITE_SHOTS not set (make site-shots)")
	}
	out, _ = filepath.Abs(out)
	old, _ := filepath.Glob(filepath.Join(out, "demo-*.png"))
	for _, f := range old {
		os.Remove(f)
	}
	_ = os.MkdirAll(devDir(), 0o755)
	t.Setenv("HOME", devDir())
	path := devDir("site-demo.sqlite")
	os.Remove(path)
	cfg := db.Config{Driver: "sqlite", File: path, Params: map[string]string{"create": "true"}}
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := dbtest.Load(context.Background(), conn, siteFixture()+`
CREATE TABLE events (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL, kind TEXT NOT NULL, amount REAL, created_at TIMESTAMP);
WITH RECURSIVE g(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM g WHERE n < 1000000)
INSERT INTO events SELECT n, n * 7 % 40 + 1,
  CASE n * 13 % 5 WHEN 0 THEN 'login' WHEN 1 THEN 'view' WHEN 2 THEN 'add_to_cart' WHEN 3 THEN 'checkout' ELSE 'search' END,
  round(n * 37 % 9973 / 10.0, 2), datetime('2025-01-01', '+' || n || ' seconds') FROM g;
`); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	h := newHarness(t, []db.Config{{ID: "shop", Name: "shop", Driver: "sqlite", File: path}}, Options{Connection: "shop"})
	h.dir = out
	h.setWindow(1120, 700, 1)
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("shop").status == stReady })
	main := metaKey{schema: "main"}
	a.sidebar.expand(schemaKey("shop", main), true)
	a.sidebar.expand(folderKey("shop", main, db.ObjTable), true)
	h.waitFor("tree", func() bool { return a.connState("shop").objects[main] != nil })
	c := h.console()
	h.focusEditor(c)
	// load the completion metadata before recording
	c.ed.SetText("SELECT * FROM ")
	c.ed.SetCaretOffset(len(c.ed.Text()))
	h.typeText("e")
	h.waitFor("completion metadata", func() bool { return c.cs().completion[main] != nil })
	h.press(key.NameEscape)
	c.ed.SetText("")
	h.settle(300 * time.Millisecond)

	d := &demoRecorder{h: h}
	d.hold(800 * time.Millisecond)

	// write a query with completion
	d.typeText("SELECT * FROM ev")
	h.waitFor("completion", func() bool { return c.ed.comp != nil && len(c.ed.comp.items) > 0 })
	d.hold(700 * time.Millisecond)
	h.press(key.NameReturn)
	if got := c.ed.Text(); !strings.HasPrefix(got, "SELECT * FROM events") {
		t.Fatalf("completion: %q", got)
	}
	d.hold(500 * time.Millisecond)

	// run it and scroll: rows are fetched as the grid needs them
	c.run(false)
	h.waitFor("results", func() bool { return !c.running && len(c.results) == 1 })
	rs := c.results[0]
	if rs.err != nil {
		t.Fatal(rs.err)
	}
	h.settle(200 * time.Millisecond)
	d.hold(900 * time.Millisecond)
	for i := 0; i < 24; i++ {
		c.grid.scrollY += 90 + i*60
		h.settle(60 * time.Millisecond)
		d.hold(60 * time.Millisecond)
	}
	d.hold(700 * time.Millisecond)

	// edit a cell, review the SQL and save
	a.openObject("shop", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable}, "data")
	tt := a.activeTab().(*TableTab)
	h.waitFor("table", func() bool { return tt.data != nil && tt.info != nil })
	h.settle(300 * time.Millisecond)
	d.hold(900 * time.Millisecond)
	h.clickCell(tt, 3, 3, 2)
	if !tt.grid.editing {
		t.Fatal("cell not being edited")
	}
	d.hold(400 * time.Millisecond)
	for i := range "Norway" { // cell editors ignore the caret of bare edit events
		h.replaceText(tt, "Norway"[:i+1])
		d.hold(80 * time.Millisecond)
	}
	h.press(key.NameReturn)
	d.hold(700 * time.Millisecond)
	tt.review()
	rev, ok := a.overlay.(*SQLReview)
	if !ok {
		t.Fatalf("no review dialog: %T", a.overlay)
	}
	h.settle(300 * time.Millisecond)
	d.hold(2200 * time.Millisecond)
	rev.done = true
	rev.apply()
	a.overlay = nil
	h.waitFor("saved", func() bool { return tt.data != nil && tt.data.pending() == 0 && !tt.running })
	h.settle(300 * time.Millisecond)
	d.hold(1500 * time.Millisecond)

	// the concat demuxer needs the last file twice to honor its duration
	fmt.Fprintf(&d.list, "file 'demo-%04d.png'\n", d.n-1)
	if err := os.WriteFile(filepath.Join(out, "demo.txt"), []byte(d.list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
