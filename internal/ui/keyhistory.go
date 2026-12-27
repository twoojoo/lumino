package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"strings"
	"time"

	"gioui.org/layout"

	"github.com/twoojoo/lumino/internal/db"
)

// keyHistory lists the revisions kept of a key (db.KeyHistorian).
type keyHistory struct {
	revs    []db.KeyRevision
	grid    *DataGrid
	value   *valuePanel
	loading bool
	err     error
}

// stored says where the sizes of the keys are measured.
func (t *KeysTab) stored() string {
	if t.traits.Stored != "" {
		return t.traits.Stored
	}
	return "in memory"
}

func (d *keyDetail) showHistory() {
	a, key := d.a, d.key
	kh, ok := db.As[db.KeyHistorian](a.connState(d.t.connID).conn)
	if !ok || !d.opened || d.create {
		return
	}
	h := &keyHistory{grid: newDataGrid(a), value: newValuePanel(a), loading: true}
	h.value.open = true
	h.grid.Empty = "No revisions"
	d.hist = h
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		revs, err := kh.KeyHistory(ctx, d.t.schema, key)
		a.post(func() {
			h.loading, h.err, h.revs = false, err, revs
			m := &sliceModel{cols: textCols("revision", "value", "operation", "time", "size")}
			for _, r := range revs {
				m.rows = append(m.rows, []any{r.Revision, r.Value, r.Op, fmtMsgTime(r.Time), db.HumanBytes(r.Size)})
			}
			h.grid.SetModel(m)
			if len(revs) > 0 {
				h.grid.SelectCell(0, 1)
			}
		})
	}()
}

// restore writes the selected revision again, as the last one.
func (d *keyDetail) restore() {
	h := d.hist
	if h == nil || !d.a.allowMutation(d.t.connID, "Restoring a revision") {
		return
	}
	s, ok := h.grid.Selection()
	if !ok || s.r0 != s.r1 || s.r0 >= len(h.revs) {
		d.a.flash("Select a revision", false)
		return
	}
	r := h.revs[s.r0]
	if r.Value == nil {
		d.a.flash("This revision is a deletion: it has no value", true)
		return
	}
	if r.Cut {
		d.a.flash("This revision is too big to be restored from here: read it in a console", true)
		return
	}
	e := db.KeyEdit{Key: d.key, Type: d.info.Type, Ops: []db.KeyOp{{New: db.Row{r.Value}}}}
	switch {
	case d.err == nil && d.data != nil && len(d.data.rs.rows) > 0:
		if d.cut {
			d.a.flash("The value is too big to be replaced from here", true)
			return
		}
		e.Ops[0].Old, e.Rev = d.data.rs.rows[0], d.info.Rev
	case errors.Is(d.err, db.ErrKeyNotFound): // deleted: made again
		ttl := time.Duration(db.NoTTL)
		e.Create, e.TTL = true, &ttl
	default:
		d.a.flash("The key couldn't be read: refresh it first", true)
		return
	}
	d.review(fmt.Sprintf("Restore the revision %s of %s", r.Revision, d.display()), e, func() { d.open(d.key) })
}

func (d *keyDetail) layoutHistoryBar(gtx C) D {
	th, h := d.a.th, d.hist
	s, c := fmt.Sprintf("%d revision(s) kept, the last one first", len(h.revs)), pal.TextDim
	switch {
	case h.loading:
		s = "Loading…"
	case h.err != nil:
		s, c = db.AsError(h.err).Error(), pal.Err
	}
	ro := d.a.connReadOnly(d.t.connID)
	return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, func(gtx C) D { return d.a.tipLbl(gtx, "keyhist", fontSans, 11.5, c, s) }),
			layout.Rigid(func(gtx C) D {
				if ro {
					return D{Size: image.Point{}}
				}
				return layout.Flex{}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						return pillButton(gtx, th, &d.restoreBtn, icUndo, "Restore selected…", pal.Text, pal.Hover)
					}),
					layout.Rigid(layout.Spacer{Width: 4}.Layout),
					layout.Rigid(func(gtx C) D {
						if _, ok := db.As[db.KeyPurger](d.a.connState(d.t.connID).conn); !ok {
							return D{}
						}
						return pillButton(gtx, th, &d.purgeBtn, icClear, "Purge…", pal.Err, colorNRGBA{})
					}),
				)
			}),
			layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &d.backBtn, icBack, "Value", pal.Text, colorNRGBA{}) }),
		)
	})
}

func (h *keyHistory) layout(gtx C, a *App) D {
	return h.value.layoutWith(gtx, h.grid, func(r, c int) (any, db.Column, bool) {
		m, ok := h.grid.model.(*sliceModel)
		if !ok || r < 0 || r >= m.Rows() || c < 0 || c >= len(m.cols) {
			return nil, db.Column{}, false
		}
		v, col := m.Value(r, c), m.cols[c]
		if s, isText := v.(string); isText && looksJSON(strings.TrimSpace(s)) {
			col.Kind = db.KindJSON
		}
		return v, col, true
	}, nil)
}
