//go:build integration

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

// TestUIMongoRowEditing: the current time in a date field, duplicating a
// document, and scripts that write whole collections of a connection that
// isn't protected.
func TestUIMongoRowEditing(t *testing.T) {
	tg := dbtest.Targets()["mongo"]
	conn := dbtest.Prepare(t, tg)
	if err := dbtest.Load(context.Background(), conn, `db.row_ui.drop();
db.row_ui.insertMany([{_id: 1, name: "a", at: ISODate("2001-02-03T04:05:06Z")}, {_id: 2, name: "b", at: ISODate("2001-02-03T04:05:06Z")}]);`); err != nil {
		t.Fatal(err)
	}
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "db-mongo-rows", "mongo rows", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState(cfg.ID).status == stReady })
	c := h.console()
	a.openObject(cfg.ID, db.ObjectRef{Schema: tg.Schema, Name: "row_ui", Type: db.ObjCollection}, "data")
	tt := a.activeTab().(*TableTab)
	h.loaded(tt)
	h.settle(50 * time.Millisecond)

	name, at := colNamed(tt.data.rs.cols, "name"), colNamed(tt.data.rs.cols, "at")
	if name < 0 || at < 0 {
		t.Fatalf("columns %v", tt.data.rs.cols)
	}
	if tt.setSpecial(0, name, db.SpecialNow) == nil || tt.setSpecial(0, at, db.SpecialDefault) == nil {
		t.Error("NOW() accepted in a string field, or DEFAULT in a document")
	}
	if err := tt.setSpecial(0, at, db.SpecialNow); err != nil {
		t.Fatal(err)
	}
	if sql := h.save(tt); !strings.Contains(sql, "$set: {at: ISODate(") {
		t.Errorf("review: %s", sql)
	}
	if v, ok := tt.data.Value(0, at).(time.Time); !ok || time.Since(v).Abs() > time.Hour {
		t.Errorf("saved date: %#v", tt.data.Value(0, at))
	}

	h.selectCells(tt, cellRange{1, name, 1, name})
	h.press("D", key.ModShortcut)
	de, ok := a.overlay.(*DocEditor)
	if !ok {
		t.Fatalf("Ctrl+D: %T %q", a.overlay, a.status)
	}
	if s := de.ed.Text(); !strings.Contains(s, `"b"`) || strings.Contains(s, "_id") {
		t.Errorf("copy: %s", s)
	}
	a.overlay = nil

	// scripts: the operation is known only while it runs
	a.tabIdx = slices.Index(a.tabs, Tab(c))
	start := func(src string) {
		t.Helper()
		c.ed.SetText(src)
		c.stmts, c.results = nil, nil
		c.run(true)
	}
	asked := func() *Confirm {
		t.Helper()
		var d *Confirm
		h.waitFor("confirmation", func() bool { d, _ = a.overlay.(*Confirm); return d != nil })
		return d
	}
	const wipe = "for (const all of [{}]) db.row_ui.deleteMany(all)"
	start(wipe)
	d := asked()
	if d.typeName != "" || !strings.Contains(d.msg, "deleteMany({})") {
		t.Errorf("confirmation: %q typed %q", d.msg, d.typeName)
	}
	h.frame()
	h.shot("mongo-unfiltered-script")
	d.done = true
	d.cancelled()
	a.overlay = nil
	h.waitFor("stopped", func() bool { return !c.running })
	if rs := c.lastErr(); rs == nil || !strings.Contains(rs.err.Error(), "not confirmed") {
		t.Error("the script went on after the refusal")
	}
	quiet := func(src string) {
		t.Helper()
		start(src)
		h.waitFor("script", func() bool { return !c.running || a.overlay != nil })
		if a.overlay != nil {
			t.Fatalf("%s: asked", src)
		}
		if rs := c.lastErr(); rs != nil {
			t.Fatal(rs.err)
		}
	}
	quiet("for (const id of [1]) db.row_ui.deleteMany({_id: id})")
	a.prefs.SetWarnUnfiltered(false)
	quiet(wipe)
}
