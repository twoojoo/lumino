package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"gioui.org/layout"

	"github.com/twoojoo/lumino/internal/db"
)

// Large values are left on the server by the browse query (db.Deferred) and
// read one by one when something needs them: the value panel, copies,
// exports.

// autoLoadCell is the size up to which the value panel loads the selected
// cell by itself.
const autoLoadCell = 16 << 20

// cellSource reads the values left on the server by a browse query, on
// sessions of its own (the tab's one holds the cursor of the rows).
type cellSource struct {
	conn     db.Conn
	lang     db.DeferredLanguage
	ref      db.ObjectRef
	info     *db.TableInfo
	cols     []db.Column
	readOnly bool
}

func (s *cellSource) session(ctx context.Context) (db.Session, error) {
	sess, err := s.conn.Session(ctx)
	if err == nil && s.readOnly {
		if e := sess.SetReadOnly(ctx, true); e != nil && !errors.Is(e, db.ErrNotSupported) {
			sess.Close()
			return nil, fmt.Errorf("read-only session: %w", e)
		}
	}
	return sess, err
}

// load reads column c of row.
func (s *cellSource) load(ctx context.Context, sess db.Session, row db.Row, c int) (any, error) {
	key, err := rowKey(s.info, s.cols, row)
	if err != nil {
		return nil, err
	}
	v, err := s.lang.LoadCell(ctx, sess, s.ref, key, s.cols[c].Name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.cols[c].Name, err)
	}
	return v, nil
}

// rowKey is the primary key of a fetched row.
func rowKey(info *db.TableInfo, cols []db.Column, row db.Row) ([]db.ColValue, error) {
	var out []db.ColValue
	for _, k := range info.PrimaryKey {
		i := slices.IndexFunc(cols, func(c db.Column) bool { return c.Name == k })
		if i < 0 {
			return nil, fmt.Errorf("primary key column %s is not in the result", k)
		}
		kind, typ := cols[i].Kind, ""
		if tc, ok := info.Column(k); ok {
			if typ = tc.Type; tc.Kind != db.KindOther {
				kind = tc.Kind
			}
		}
		out = append(out, db.ColValue{Column: k, Type: typ, Kind: kind, Value: row[i]})
	}
	return out, nil
}

func isDeferred(v any) bool {
	_, ok := v.(db.Deferred)
	return ok
}

// cellLoad is the value being read for the value panel.
type cellLoad struct {
	rs       *resultSet
	row, col int // in rs.rows
	running  bool
	err      error
	cancel   context.CancelFunc
}

func (l *cellLoad) stop() {
	if l != nil && l.cancel != nil {
		l.cancel()
	}
}

// loadCell reads the deferred value of a displayed cell, in place of the
// one being read if any.
func (t *TableTab) loadCell(r, c int) {
	i, isBase := t.data.base(r)
	rs := t.data.rs
	if !isBase || rs.cells == nil {
		return
	}
	t.cell.stop()
	ctx, cancel := context.WithCancel(context.Background())
	l := &cellLoad{rs: rs, row: i, col: c, running: true, cancel: cancel}
	t.cell = l
	src, row := rs.cells, rs.rows[i]
	go func() {
		defer cancel()
		var v any
		s, err := src.session(ctx)
		if err == nil {
			v, err = src.load(ctx, s, row, c)
			s.Close()
		}
		t.a.post(func() {
			l.running, l.err = false, err
			if err == nil {
				// a new row: a running export may be reading the old one
				row := slices.Clone(rs.rows[i])
				row[c] = v
				rs.rows[i] = row
			}
		})
	}()
}

// cellLoading reports whether a displayed cell is being read, and why the
// last try failed.
func (t *TableTab) cellLoading(r, c int) (bool, error) {
	i, isBase := t.data.base(r)
	if l := t.cell; isBase && l != nil && l.rs == t.data.rs && l.row == i && l.col == c {
		return l.running, l.err
	}
	return false, nil
}

// layoutDeferred is the value panel of a cell left on the server.
func (t *TableTab) layoutDeferred(gtx C, r, c int, d db.Deferred) D {
	i, _ := t.data.base(r)
	l := t.cell
	if l == nil || l.rs != t.data.rs || l.row != i || l.col != c {
		// another cell: what was being read is of no use any more
		l.stop()
		l, t.cell = nil, nil
		if d.Size <= autoLoadCell {
			t.loadCell(r, c)
			l = t.cell
		}
	}
	if t.loadCellBtn.Clicked(gtx) && (l == nil || !l.running) {
		t.loadCell(r, c)
		l = t.cell
	}
	th := t.a.th
	size := db.HumanBytes(d.Size)
	if l != nil && l.running {
		return inset(12).Layout(gtx, func(gtx C) D {
			return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading "+size+"…")
		})
	}
	return inset(12).Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				if l != nil && l.err != nil {
					return lbl(gtx, th, fontSans, 12.5, pal.Err, "Not loaded: "+l.err.Error())
				}
				return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Large value left on the server")
			}),
			layout.Rigid(layout.Spacer{Height: 8}.Layout),
			layout.Rigid(func(gtx C) D { return button(gtx, th, &t.loadCellBtn, "Load "+size, pal.Accent) }),
		)
	})
}

// fillCells replaces the deferred values of rows, a copy of the displayed
// cells from (r0, c0), then calls then. Nothing is called on failure: a
// placeholder must never be copied for a value.
func (t *TableTab) fillCells(rows [][]any, r0, c0 int, then func()) {
	t.fillValues("Not copied", rows, r0, c0, then)
}

// fillValues is fillCells for another use than a copy: failed starts the
// message of a failure.
func (t *TableTab) fillValues(failed string, rows [][]any, r0, c0 int, then func()) {
	type todo struct {
		row  db.Row
		c    int
		into *any
	}
	a := t.a
	var list []todo
	var size int64
	for i, row := range rows {
		for j, v := range row {
			if d, ok := v.(db.Deferred); ok {
				b, _ := t.data.base(r0 + i)
				list = append(list, todo{t.data.rs.rows[b], c0 + j, &row[j]})
				size += d.Size
			}
		}
	}
	if len(list) == 0 {
		then()
		return
	}
	if size > maxClipboardExport {
		if failed == "Not copied" {
			a.flash("The selection holds "+db.HumanBytes(size)+": too large for the clipboard, export to a file", true)
			return
		}
		a.flash(failed+": the large values take "+db.HumanBytes(size)+", more than "+db.HumanBytes(maxClipboardExport), true)
		return
	}
	a.flash(fmt.Sprintf("Loading %d large value(s), %s…", len(list), db.HumanBytes(size)), false)
	src := t.data.rs.cells
	go func() {
		ctx := context.Background()
		vals := make([]any, len(list))
		s, err := src.session(ctx)
		if err == nil {
			for i, x := range list {
				if vals[i], err = src.load(ctx, s, x.row, x.c); err != nil {
					break
				}
			}
			s.Close()
		}
		a.post(func() {
			if err != nil {
				a.flash(failed+": "+err.Error(), true)
				return
			}
			for i, x := range list {
				*x.into = vals[i]
			}
			then()
		})
	}()
}
