package ui

import (
	"slices"
	"strings"

	"github.com/twoojoo/lumino/internal/db"
)

// Foreign keys followed from the cells of the table view.

// fkFilter is the condition matching the row referenced by row r through fk;
// ok is false when it references none (a part is NULL) or it can't be told.
func (t *TableTab) fkFilter(r int, fk db.ForeignKey) (_ string, ok bool) {
	if t.data == nil || fk.RefTable.Name == "" || len(fk.Columns) == 0 || len(fk.Columns) != len(fk.RefColumns) {
		return "", false
	}
	lang, cond := t.cs().language(), ""
	for i, name := range fk.Columns {
		c := colNamed(t.data.rs.cols, name)
		if c < 0 || fk.RefColumns[i] == "" {
			return "", false
		}
		v := t.data.Value(r, c)
		switch v.(type) {
		case nil, db.Deferred, db.Special:
			return "", false
		}
		cond = lang.AndFilter(cond, lang.EqualsFilter(fk.RefColumns[i], v, t.column(c).Kind))
	}
	// the filter is one line: the value would change
	return cond, !strings.ContainsAny(cond, "\r\n")
}

// fksAt are the foreign keys of column c that row r references a row with.
func (t *TableTab) fksAt(r, c int) []db.ForeignKey {
	if t.info == nil || t.data == nil || len(t.info.ForeignKeys) == 0 || c >= len(t.data.rs.cols) {
		return nil
	}
	name := t.data.rs.cols[c].Name
	var out []db.ForeignKey
	for _, fk := range t.info.ForeignKeys {
		if !slices.ContainsFunc(fk.Columns, func(x string) bool { return colNamed(t.data.rs.cols, x) == c || x == name }) {
			continue
		}
		if _, ok := t.fkFilter(r, fk); ok {
			out = append(out, fk)
		}
	}
	return out
}

func (t *TableTab) hasLink(r, c int) bool { return len(t.fksAt(r, c)) > 0 }

// followLink opens the row referenced by a cell (asking which one when the
// column is in several foreign keys).
func (t *TableTab) followLink(r, c int) {
	switch fks := t.fksAt(r, c); len(fks) {
	case 0:
		t.a.flash("This cell doesn't reference another row", false)
	case 1:
		t.followFK(r, fks[0])
	default:
		t.a.overlay = &ContextMenu{app: t.a, at: t.a.pointer, items: t.linkItems(r, c), sel: 0}
	}
}

func (t *TableTab) followFK(r int, fk db.ForeignKey) {
	if cond, ok := t.fkFilter(r, fk); ok {
		t.a.openFiltered(t.connID, fk.RefTable, oneLine(cond))
	}
}

func (t *TableTab) linkItems(r, c int) []*menuItem {
	var items []*menuItem
	for _, fk := range t.fksAt(r, c) {
		items = append(items, &menuItem{icon: icFollow, label: "Open row in " + fk.RefTable.Name, action: func() { t.followFK(r, fk) }})
	}
	if len(items) == 1 {
		items[0].hint = "F4"
	}
	return items
}
