//go:build dev && integration

package ui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// TestUILargeValues: large values stay on the server until the value panel,
// a copy or an export needs them, and can't be overwritten unseen.
func TestUILargeValues(t *testing.T) {
	path := sqliteFixture(t, 10)
	t.Cleanup(func() { os.Remove(path) })
	conn, err := db.Open(context.Background(), &db.Config{Driver: "sqlite", File: path}, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := dbtest.Load(context.Background(), conn, `
CREATE TABLE heavy (id INTEGER PRIMARY KEY, doc JSON, bin BLOB, note TEXT);
INSERT INTO heavy VALUES (1, '{"k": "' || printf('%.*c', 100000, 'x') || '"}', zeroblob(50000), 'small'),
  (2, '{"k": 1}', x'0102', NULL), (3, NULL, zeroblob(30000000), 'other');`); err != nil {
		t.Fatal(err)
	}
	doc := `{"k": "` + strings.Repeat("x", 100000) + `"}`
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local", Driver: "sqlite", File: path}}, Options{Connection: "local"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	h.a.openObject("lite", db.ObjectRef{Schema: "main", Name: "heavy", Type: db.ObjTable}, "data")
	tt := h.a.activeTab().(*TableTab)
	h.loaded(tt)
	h.frame()
	h.shot("table-large-values")
	if tt.query != "SELECT * FROM main.heavy ORDER BY id ASC" {
		t.Errorf("query shown: %s", tt.query)
	}
	if !isDeferred(tt.data.Value(0, 1)) || !isDeferred(tt.data.Value(0, 2)) || tt.data.Value(1, 1) != `{"k": 1}` || tt.data.Value(2, 1) != nil {
		t.Fatalf("rows %.200v", tt.data.rs.rows)
	}

	for i, want := range []db.Kind{db.KindInt, db.KindJSON, db.KindBytes, db.KindText} {
		if c := tt.data.rs.cols[i]; c.Kind != want {
			t.Errorf("column %s: %v (%s), want %v", c.Name, c.Kind, c.DBType, want)
		}
	}

	// not editable before it is loaded, but it can be set to NULL
	if tt.setText(0, 1, "{}", false) || tt.data.pending() != 0 {
		t.Error("a value never read was overwritten")
	}
	tt.setText(0, 1, "", true)
	if tt.data.pending() != 1 {
		t.Error("a large value can't be set to NULL")
	}
	tt.revert()

	// copies and exports read the values, without keeping them
	tt.grid.sel, tt.grid.hasSel = cellRange{0, 0, 0, 1}, true
	copied := ""
	rows := tt.grid.cells(tt.grid.sel)
	tt.fillCells(rows, 0, 0, func() { copied = tsvText(tt.data.rs.cols[:2], rows, false) })
	h.waitFor("copy", func() bool { return copied != "" })
	if copied != "1\t"+tsvEscape(doc) {
		t.Errorf("copied %.80s", copied)
	}
	if err := writeRows(&strings.Builder{}, "csv", tt.data.rs.cols, tt.grid.cells(tt.grid.sel), nil, tt.ref, true); err == nil {
		t.Error("a placeholder was exported")
	}
	ref := tt.ref
	d := newExportDialog(h.a, "lite", tt.data.rs, &ref)
	out := filepath.Join(t.TempDir(), "out.csv")
	d.path.SetText(out)
	d.start()
	h.waitFor("export", func() bool { return !d.running })
	b, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(b), strings.Repeat("x", 100000)) || strings.Contains(string(b), "not loaded") || len(b) < 60_000_000 {
		t.Errorf("exported %d bytes, %v %s", len(b), err, d.result)
	}
	if !isDeferred(tt.data.Value(0, 1)) {
		t.Error("the export kept the value in memory")
	}

	// too large to load by just selecting it
	tt.value.open = true
	tt.grid.SelectCell(2, 2)
	h.frame()
	h.shot("value-large-ask")
	if tt.cell != nil {
		t.Error("28 MB loaded without asking")
	}
	// the panel loads the selected one, then edits it
	tt.grid.SelectCell(0, 1)
	h.waitFor("value", func() bool { return tt.data.Value(0, 1) == doc })
	h.frame()
	h.frame()
	h.shot("value-large-loaded")
	if !tt.value.wasEditable || tt.value.mode != 1 || !strings.Contains(tt.value.editorText(), "xxx") {
		t.Errorf("panel: editable %v mode %d", tt.value.wasEditable, tt.value.mode)
	}
	if !tt.setText(0, 1, `{"k": 2}`, false) {
		t.Error("loaded value not editable")
	}
	ch, err := tt.data.changes(tt.info)
	if err != nil || len(ch) != 1 || ch[0].Key[0].Value != int64(1) || ch[0].Values[0].Value != `{"k": 2}` {
		t.Errorf("changes %+v, %v", ch, err)
	}
}
