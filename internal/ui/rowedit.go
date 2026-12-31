package ui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// Edits of several cells or rows at once in the table view: they stay
// pending like the edits of one cell.

// maxPasteRows bounds the rows added by one paste: each one is a statement
// of the review.
const maxPasteRows = 5000

// column is the description of a result column (from the table when known).
func (t *TableTab) column(c int) db.TableColumn {
	col := t.data.rs.cols[c]
	if t.info != nil {
		if tc, ok := t.info.Column(col.Name); ok {
			if tc.Kind == db.KindOther {
				tc.Kind = col.Kind
			}
			return tc
		}
	}
	return db.TableColumn{Name: col.Name, Type: col.DBType, Kind: col.Kind, Nullable: true}
}

// cellBlocked tells why a cell can't be edited ("" = it can).
func (t *TableTab) cellBlocked(r, c int) string {
	switch {
	case t.data == nil || t.info == nil || !t.settled():
		return "the table is loading"
	case t.saving:
		return "a save is running"
	case r < 0 || r >= t.data.Rows() || c < 0 || c >= len(t.data.rs.cols):
		return "no such cell"
	case !t.ref.Type.Writable():
		return "views are read-only"
	case t.a.connReadOnly(t.connID):
		return "read-only connection"
	}
	caps, state := t.cs().caps(), t.data.RowState(r)
	switch {
	case state == rowInserted && !caps.Insert || state != rowInserted && !caps.Update:
		return "this database doesn't support it"
	case state == rowDeleted:
		return "the row is being deleted"
	case state != rowInserted && len(t.info.PrimaryKey) == 0:
		return "no primary key: rows can't be identified"
	case db.Computed(t.column(c)):
		return "the column is computed by the database"
	}
	return ""
}

// insertBlocked tells why rows can't be added ("" = they can).
func (t *TableTab) insertBlocked() string {
	switch {
	case t.data == nil || t.info == nil || !t.settled():
		return "the table is loading"
	case t.saving:
		return "a save is running"
	case !t.ref.Type.Writable():
		return "views are read-only"
	case t.a.connReadOnly(t.connID):
		return "read-only connection"
	case !t.cs().caps().Insert:
		return "this database doesn't support it"
	}
	return ""
}

var errNotLoaded = errors.New("load the value before editing it")

func (t *TableTab) typedZone() *time.Location { return db.TypedZone(t.cs().language()) }

// parse converts text typed in column c.
func (t *TableTab) parse(s string, c int) (any, error) {
	return db.ParseValueIn(s, t.column(c).Kind, t.typedZone())
}

// setCell writes text in a cell (parsed for its column), or NULL.
func (t *TableTab) setCell(r, c int, s string, null bool) error {
	if why := t.cellBlocked(r, c); why != "" {
		return errors.New(why)
	}
	if null {
		t.data.set(r, c, nil)
		return nil
	}
	if isDeferred(t.data.Value(r, c)) {
		return errNotLoaded
	}
	v, err := t.parse(s, c)
	if err != nil {
		return err
	}
	t.data.set(r, c, v)
	return nil
}

// setSpecial writes DEFAULT or NOW() in a cell.
func (t *TableTab) setSpecial(r, c int, k db.SpecialKind) error {
	if why := t.cellBlocked(r, c); why != "" {
		return errors.New(why)
	}
	v, err := db.SpecialValue(t.cs().language(), k, t.column(c), t.data.RowState(r) == rowInserted)
	if err == nil {
		t.data.set(r, c, v)
	}
	return err
}

// skipped counts what an operation on many cells left out.
type skipped struct {
	n     int
	first string // why the first one was
}

func (s *skipped) add(n int, why string) {
	if n > 0 && s.n == 0 {
		s.first = why
	}
	s.n += n
}

// report shows the outcome: what was done and what was left out.
func (t *TableTab) report(done string, s skipped) {
	if s.n > 0 {
		done += fmt.Sprintf(" · %d skipped: %s", s.n, shorten(s.first, 160))
	}
	t.a.flash(done, s.n > 0)
}

// onCells runs set on every cell of rows × columns c0..c1.
func (t *TableTab) onCells(what string, rows []int, c0, c1 int, set func(r, c int) error) {
	if t.data == nil || len(rows) == 0 || !t.flushEdits() {
		return
	}
	var skip skipped
	n := 0
	for _, r := range rows {
		for c := c0; c <= c1 && c < len(t.data.rs.cols); c++ {
			if err := set(r, c); err != nil {
				skip.add(1, t.data.rs.cols[c].Name+": "+err.Error())
				continue
			}
			n++
		}
	}
	if n+skip.n > 1 || skip.n > 0 {
		t.report(fmt.Sprintf("%s set on %d cell(s)", what, n), skip)
	}
}

func (t *TableTab) nullCells(rows []int, c0, c1 int) {
	t.onCells("NULL", rows, c0, c1, func(r, c int) error { return t.setCell(r, c, "", true) })
}

func (t *TableTab) specialCells(rows []int, c0, c1 int, k db.SpecialKind) {
	t.onCells(k.String(), rows, c0, c1, func(r, c int) error { return t.setSpecial(r, c, k) })
}

// setColumn writes text in column c of several rows; false when the text is
// not valid (nothing is written).
func (t *TableTab) setColumn(rows []int, c int, text string) bool {
	if t.data == nil || c >= len(t.data.rs.cols) {
		return false
	}
	name := t.data.rs.cols[c].Name
	if _, err := t.parse(text, c); err != nil {
		t.a.flash(name+": "+err.Error()+" (Esc restores the value)", true)
		return false
	}
	var skip skipped
	n := 0
	for _, r := range rows {
		if err := t.setCell(r, c, text, false); err != nil {
			skip.add(1, err.Error())
			continue
		}
		n++
	}
	if len(rows) > 1 || skip.n > 0 {
		t.report(fmt.Sprintf("%s set on %d row(s)", name, n), skip)
	}
	return n > 0
}

// valueItems are the menu entries writing special values on cells.
func (t *TableTab) valueItems(rows []int, c0, c1 int) []*menuItem {
	if len(rows) == 0 || t.data == nil || c1 >= len(t.data.rs.cols) {
		return nil
	}
	r := rows[len(rows)-1]
	items := []*menuItem{{icon: icClear, label: "Set NULL", hint: shortcutLabel("Shift N"), action: func() { t.nullCells(rows, c0, c1) }}}
	for _, k := range []db.SpecialKind{db.SpecialDefault, db.SpecialNow} {
		for c := c0; c <= c1; c++ { // offered when a column takes it
			if _, err := db.SpecialValue(t.cs().language(), k, t.column(c), t.data.RowState(r) == rowInserted); err == nil {
				items = append(items, &menuItem{icon: icFunction, label: "Set " + k.String(), action: func() { t.specialCells(rows, c0, c1, k) }})
				break
			}
		}
	}
	return items
}

// clipValue is the value of a clipboard cell for column c; null tells an
// empty cell of a spreadsheet, where a new row takes the default.
func (t *TableTab) clipValue(x clipCell, c int) (v any, empty bool, err error) {
	kind := t.column(c).Kind
	switch {
	case x.typed:
		v, err = db.EditValueIn(x.value, x.kind, kind, t.typedZone())
		return v, false, err
	case x.text == "" && kind != db.KindText:
		return nil, true, nil
	}
	v, err = t.parse(x.text, c)
	return v, x.text == "", err
}

// paste writes the clipboard on the selected cells, or adds it as rows.
func (t *TableTab) paste(text string, asRows bool) {
	if t.data == nil || !t.flushEdits() {
		return
	}
	var tab clipTable
	if c := t.a.gridClip; c != nil && strings.TrimSuffix(normalizeNewlines(text), "\n") == strings.TrimSuffix(normalizeNewlines(c.text), "\n") {
		tab = c.table()
	} else {
		tab = parseClipboard(text)
	}
	if asRows {
		t.pasteRows(tab)
		return
	}
	t.pasteCells(tab)
}

func (t *TableTab) pasteCells(tab clipTable) {
	s, ok := t.grid.Selection()
	h, w := len(tab.rows), tab.width()
	if !ok || h == 0 || w == 0 {
		t.a.flash("Select the cell to paste on", false)
		return
	}
	// a selection made of whole copies of the table is filled with them (one
	// value fills it all)
	hs, ws := s.r1-s.r0+1, s.c1-s.c0+1
	if hs%h != 0 || ws%w != 0 {
		hs, ws = h, w
	}
	rows, cols := t.data.Rows(), len(t.data.rs.cols)
	var skip skipped
	n := 0
	for i := 0; i < hs && s.r0+i < rows; i++ {
		src := tab.rows[i%h]
		for j := 0; j < ws && s.c0+j < cols; j++ {
			if j%w >= len(src) {
				continue // a shorter line
			}
			r, c := s.r0+i, s.c0+j
			err := errors.New(t.cellBlocked(r, c))
			if err.Error() == "" {
				err = nil
				if isDeferred(t.data.Value(r, c)) {
					err = errNotLoaded
				}
			}
			var v any
			if err == nil {
				v, _, err = t.clipValue(src[j%w], c)
			}
			if err != nil {
				skip.add(1, t.data.rs.cols[c].Name+": "+err.Error())
				continue
			}
			t.data.set(r, c, v)
			n++
		}
	}
	if over := s.c0 + ws - cols; over > 0 {
		skip.add(over*min(hs, rows-s.r0), "columns past the last one")
	}
	if over := s.r0 + hs - rows; over > 0 {
		skip.add(over*ws, "rows past the last one ("+shortcutLabel("Shift V")+" adds them as new rows)")
	}
	t.grid.sel = cellRange{s.r0, s.c0, min(rows, s.r0+hs) - 1, min(cols, s.c0+ws) - 1}
	t.report(fmt.Sprintf("Pasted %d cell(s)", n), skip)
}

func (t *TableTab) pasteRows(tab clipTable) {
	if why := t.insertBlocked(); why != "" {
		t.a.flash("Rows can't be added: "+why, true)
		return
	}
	cols := t.data.rs.cols
	tab.takeHeader(cols)
	if len(tab.rows) > maxPasteRows {
		t.a.flash(fmt.Sprintf("Not pasted: %d rows are too many (up to %d)", len(tab.rows), maxPasteRows), true)
		return
	}
	// the columns: by name, else from the first one
	var skip skipped
	into := make([]int, tab.width())
	for j := range into {
		into[j] = j
		if tab.header != nil {
			into[j] = -1
			if j < len(tab.header) {
				into[j] = colNamed(cols, tab.header[j])
			}
		}
		switch c := into[j]; {
		case c < 0 && j < len(tab.header):
			skip.add(len(tab.rows), "no column "+tab.header[j])
		case c < 0 || c >= len(cols):
			skip.add(len(tab.rows), "columns past the last one")
			into[j] = -1
		case db.ServerAssigned(t.column(c)):
			skip.add(len(tab.rows), cols[c].Name+" is assigned by the database")
			into[j] = -1
		}
	}
	first := t.data.Rows()
	for _, src := range tab.rows {
		row, set := make(db.Row, len(cols)), map[int]bool{}
		for j, x := range src {
			c := into[j]
			if c < 0 {
				continue
			}
			v, empty, err := t.clipValue(x, c)
			if err != nil {
				skip.add(1, cols[c].Name+": "+err.Error())
				continue
			}
			if !empty { // empty: the default of the column
				row[c], set[c] = v, true
			}
		}
		t.data.inserted = append(t.data.inserted, row)
		t.data.insSet = append(t.data.insSet, set)
	}
	t.selectRows(first, 0)
	t.report(fmt.Sprintf("Added %d row(s)", len(tab.rows)), skip)
}

// selectRows selects the rows from first to the last one, showing column c.
func (t *TableTab) selectRows(first, c int) {
	t.grid.SelectCell(first, c)
	t.grid.sel = cellRange{first, 0, t.data.Rows() - 1, max(0, len(t.data.rs.cols)-1)}
}

// duplicateRows adds copies of rows (contiguous). The database assigns what
// it can; the large values left on the server are read first.
func (t *TableTab) duplicateRows(rows []int) {
	a := t.a
	if _, doc := t.docLang(); doc {
		if len(rows) > 1 {
			a.flash("Documents are duplicated one at a time", false)
			return
		}
		t.insertDocument()
		return
	}
	if why := t.insertBlocked(); why != "" {
		a.flash("Rows can't be duplicated: "+why, true)
		return
	}
	if len(rows) == 0 || !t.flushEdits() {
		return
	}
	if len(rows) > maxPasteRows {
		a.flash(fmt.Sprintf("Not duplicated: %d rows are too many (up to %d)", len(rows), maxPasteRows), true)
		return
	}
	cols, data := t.data.rs.cols, t.data
	pk := t.info.PrimaryKey
	omit := make([]bool, len(cols))
	askKey, sameKey := -1, len(pk) > 0
	for c := range cols {
		tc := t.column(c)
		isKey := slices.ContainsFunc(pk, func(k string) bool { return colNamed(cols, k) == c })
		omit[c] = db.ServerAssigned(tc)
		if isKey && len(pk) == 1 && !omit[c] {
			omit[c] = true
			if !tc.HasDefault {
				askKey = c // typed by the user: the copy can't keep it
			}
		}
		if isKey && omit[c] {
			sameKey = false
		}
	}
	vals := t.grid.cells(cellRange{rows[0], 0, rows[len(rows)-1], len(cols) - 1})
	set := make([]map[int]bool, len(vals))
	for i, row := range vals {
		set[i] = map[int]bool{}
		for c := range row {
			if omit[c] || data.RowState(rows[i]) == rowInserted && !data.CellChanged(rows[i], c) {
				row[c] = nil
				continue
			}
			set[i][c] = true
		}
	}
	t.fillValues("Not duplicated", vals, rows[0], 0, func() {
		if _, reviewing := a.overlay.(*SQLReview); reviewing {
			// the save reloads the table: these rows would be lost
			a.flash("Not duplicated: other changes were being saved", true)
			return
		}
		if t.data != data || t.insertBlocked() != "" || !t.flushEdits() {
			a.flash("Not duplicated: the table was reloaded meanwhile", true)
			return
		}
		for i, row := range vals {
			for c, v := range row {
				if _, special := v.(db.Special); special || !set[i][c] {
					continue
				}
				x, err := db.EditValueIn(v, cols[c].Kind, t.column(c).Kind, t.typedZone())
				if s, ok := v.(string); ok && err != nil {
					// the text the server gave for this column ("$12.34"): it reads it back
					x, err = s, nil
				}
				if err != nil {
					a.flash("Not duplicated: "+cols[c].Name+": "+err.Error(), true)
					return
				}
				row[c] = x
			}
		}
		first := t.data.Rows()
		for i, row := range vals {
			t.data.inserted = append(t.data.inserted, row)
			t.data.insSet = append(t.data.insSet, set[i])
		}
		msg := fmt.Sprintf("Duplicated %d row(s)", len(vals))
		switch {
		case askKey >= 0:
			t.grid.SelectCell(first, askKey)
			msg += ": type the key " + cols[askKey].Name
		case sameKey:
			t.selectRows(first, colNamed(cols, pk[len(pk)-1]))
			msg += ": change a part of the key (" + strings.Join(pk, ", ") + ") before saving"
		default:
			t.selectRows(first, 0)
		}
		a.flash(msg, false)
	})
}
