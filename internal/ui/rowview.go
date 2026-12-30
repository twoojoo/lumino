package ui

import (
	"fmt"
	"image"
	"slices"
	"strings"

	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/db"
)

// maxRowPanelRows bounds the rows compared (every frame) and edited together.
const maxRowPanelRows = 500

// rowPanel shows the selected record with a field per line. With several
// rows selected an edit changes the field in all of them.
type rowPanel struct {
	app    *App
	search widget.Editor
	list   widget.List
	fields []rowField

	// the field being edited: rows of the grid, column (-1 = none)
	ed         widget.Editor
	rows       []int
	col        int
	orig       string
	null       bool // some value is NULL or the rows have different ones
	mixed      bool
	touched    bool
	init       bool
	model      uintptr
	shownModel uintptr

	// owner hooks: without set the panel is read-only
	blocked func(r, c int) string
	set     func(rows []int, c int, text string) bool
	menu    func(rows []int, c int)
	link    func(r, c int) bool
	onLink  func(r, c int)
	load    func(r, c int)
	loading func(r, c int) (bool, error)
}

type rowField struct{ cell, link, more, load widget.Clickable }

func newRowPanel(a *App) *rowPanel {
	p := &rowPanel{app: a, col: -1}
	p.list.Axis = layout.Vertical
	p.search.SingleLine = true
	p.ed.SingleLine, p.ed.Submit = true, true
	return p
}

func (p *rowPanel) focused(gtx C) bool { return gtx.Focused(&p.search) || gtx.Focused(&p.ed) }

// changed reports whether the field editor holds a new value. As in the
// grid, a NULL left empty stays NULL; different values left empty stay as
// they are.
func (p *rowPanel) changed() bool {
	if p.col < 0 || !p.touched {
		return false
	}
	if p.mixed && p.ed.Text() == "" {
		return false
	}
	return p.null || p.ed.Text() != p.orig
}

// flush makes the open edit a pending change; false when it was rejected
// (the editor stays open).
func (p *rowPanel) flush() bool {
	if p.changed() && p.set != nil && !p.set(p.rows, p.col, p.ed.Text()) {
		p.init = true // take the keyboard back
		return false
	}
	p.stop()
	return true
}

// stop closes the field editor.
func (p *rowPanel) stop() { p.col, p.rows, p.touched, p.init = -1, nil, false, false }

func (p *rowPanel) wantsEscape(gtx C) bool { return p.col >= 0 && gtx.Focused(&p.ed) }

type cellGetter func(r, c int) (any, db.Column, bool)

// common is the value of a field in rows; mixed when they differ.
func common(get cellGetter, rows []int, c int) (v any, mixed bool) {
	v, col, _ := get(rows[0], c)
	for _, r := range rows[1:] {
		x, _, _ := get(r, c)
		if isSpecial(v) || isSpecial(x) {
			if v != x {
				return nil, true
			}
			continue
		}
		if !sameCell(v, x, col.Kind) {
			return nil, true
		}
	}
	return v, false
}

// why tells why a field can't be edited here ("" = it can). long: only in
// the value tab.
func (p *rowPanel) why(get cellGetter, rows []int, c int) (why string, long bool) {
	if p.set == nil || p.blocked == nil {
		return "read-only", false
	}
	for i, r := range rows {
		if w := p.blocked(r, c); w == "" {
			break
		} else if i == len(rows)-1 {
			return w, false
		}
	}
	v, mixed := common(get, rows, c)
	if mixed {
		return "", false
	}
	if isDeferred(v) {
		return "load the value first", false
	}
	_, col, _ := get(rows[0], c)
	if v != nil {
		if s := db.FormatValue(v, col.Kind); strings.ContainsAny(s, "\n\r") || len(s) > 2000 {
			return "a long value is edited in the Value tab", true
		}
	}
	return "", false
}

func (p *rowPanel) begin(v *valuePanel, g *DataGrid, get cellGetter, rows []int, c int) {
	if !p.flush() {
		return
	}
	// the grid follows the field
	g.sel.c0, g.sel.c1 = c, c
	g.ensureVisible(g.sel.r1, c)
	why, long := p.why(get, rows, c)
	switch {
	case long && len(rows) == 1:
		v.selectTab(false)
		return
	case why == "read-only":
		return
	case why != "":
		p.app.flash("Not editable: "+why, false)
		return
	}
	val, mixed := common(get, rows, c)
	_, col, _ := get(rows[0], c)
	txt := ""
	if val != nil {
		txt = db.FormatValue(val, col.Kind)
	}
	p.rows, p.col, p.mixed, p.touched, p.init = slices.Clone(rows), c, mixed, false, true
	// typing and erasing in a NULL text means the empty string
	p.null = val == nil && !mixed && col.Kind == db.KindText
	p.model = modelID(g)
	p.ed.SetText(txt)
	p.ed.SetCaret(len(txt), 0)
	p.orig = p.ed.Text()
}

// layout draws the panel under the tabs of v.
func (p *rowPanel) layout(gtx C, v *valuePanel, g *DataGrid, get cellGetter) {
	th := p.app.th
	p.app.escUsers = append(p.app.escUsers, p.wantsEscape)
	note := func(s string) {
		inset(12).Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.TextDim, s) })
	}
	if p.col >= 0 && modelID(g) != p.model {
		p.stop() // other data
	}
	sel, ok := g.Selection()
	if !ok {
		p.stop()
		note("No row selected")
		return
	}
	rows := rowsOf(cellRange{r0: sel.r0, r1: min(sel.r1, sel.r0+maxRowPanelRows)})
	if p.col >= 0 && !slices.Equal(rows, p.rows) && !p.flush() {
		// back to the rows with the invalid value
		g.sel = cellRange{p.rows[0], p.col, p.rows[len(p.rows)-1], p.col}
		rows = p.rows
	}
	if len(rows) > maxRowPanelRows {
		note(fmt.Sprintf("Select up to %d rows to see and edit them together", maxRowPanelRows))
		return
	}
	cols := g.cols()
	if len(p.fields) < len(cols) {
		p.fields = append(p.fields, make([]rowField, len(cols)-len(p.fields))...)
	}
	for {
		if _, ok := p.search.Update(gtx); !ok {
			break
		}
	}
	find := strings.ToLower(strings.TrimSpace(p.search.Text()))
	var shown []int
	for c, col := range cols {
		if find == "" || c == p.col || strings.Contains(strings.ToLower(col.Name), find) {
			shown = append(shown, c)
		}
	}
	p.keys(gtx, v, g, get, rows, shown)
	for _, c := range shown {
		f := &p.fields[c]
		switch {
		case f.link.Clicked(gtx) && p.onLink != nil:
			if p.flush() {
				p.onLink(rows[0], c)
			}
		case f.more.Clicked(gtx) && p.menu != nil:
			if p.flush() {
				p.menu(rows, c)
			}
		case f.load.Clicked(gtx) && p.load != nil:
			p.load(rows[0], c)
		case f.cell.Clicked(gtx) && c != p.col:
			p.begin(v, g, get, rows, c)
		}
	}
	layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 8, Right: 8, Top: 4, Bottom: 6}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return textField(gtx, th, &p.search, "Find a field", false) }),
					layout.Rigid(func(gtx C) D {
						if len(rows) == 1 {
							return D{}
						}
						txt := fmt.Sprintf("%d rows selected", len(rows))
						if p.set != nil {
							txt += ": an edit changes all of them"
						}
						return layout.Inset{Top: 6}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 11.5, pal.Info, txt) })
					}),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			if len(shown) == 0 {
				return inset(12).Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.TextDim, "No field with this name") })
			}
			return material.List(th, &p.list).Layout(gtx, len(shown), func(gtx C, i int) D {
				return p.field(gtx, g, get, rows, shown[i])
			})
		}),
	)
}

// keys handles the field editor: Enter and Tab move to the next field.
func (p *rowPanel) keys(gtx C, v *valuePanel, g *DataGrid, get cellGetter, rows, shown []int) {
	if p.col < 0 {
		return
	}
	if p.init {
		p.init = false
		gtx.Execute(key.FocusCmd{Tag: &p.ed})
	}
	step := 0
	for {
		ev, ok := p.ed.Update(gtx)
		if !ok {
			break
		}
		switch ev.(type) {
		case widget.ChangeEvent:
			p.touched = true
		case widget.SubmitEvent:
			step = 1
		}
	}
	for {
		ev, ok := gtx.Event(key.Filter{Focus: &p.ed, Name: key.NameEscape}, key.Filter{Focus: &p.ed, Name: key.NameTab, Optional: key.ModShift})
		if !ok {
			break
		}
		e, ok := ev.(key.Event)
		switch {
		case !ok || e.State != key.Press:
		case e.Name == key.NameEscape:
			p.stop()
			gtx.Execute(key.FocusCmd{Tag: &g.tag})
			return
		case e.Modifiers.Contain(key.ModShift):
			step = -1
		default:
			step = 1
		}
	}
	if step == 0 {
		return
	}
	from := slices.Index(shown, p.col)
	if !p.flush() {
		return
	}
	for i := from + step; i >= 0 && i < len(shown); i += step {
		if why, _ := p.why(get, rows, shown[i]); why != "" {
			continue
		}
		p.begin(v, g, get, rows, shown[i])
		if pos := p.list.Position; i <= pos.First || i >= pos.First+pos.Count-1 {
			p.list.ScrollTo(max(0, i-2))
		}
		return
	}
	gtx.Execute(key.FocusCmd{Tag: &g.tag}) // the last field
}

func (p *rowPanel) field(gtx C, g *DataGrid, get cellGetter, rows []int, c int) D {
	th := p.app.th
	f := &p.fields[c]
	val, mixed := common(get, rows, c)
	_, col, _ := get(rows[0], c)
	w, h := gtx.Constraints.Max.X, gtx.Dp(30)
	gtx.Constraints = layout.Exact(image.Pt(w, h))
	nameW := w * 2 / 5
	changed := slices.ContainsFunc(rows, func(r int) bool { return g.model.CellChanged(r, c) })
	if changed {
		fillRect(gtx, pal.Modified, image.Rect(nameW, 0, w, h))
	}
	if s, ok := g.Selection(); ok && s.c0 == c && s.c1 == c {
		fillRect(gtx, withAlpha(pal.Accent, 0x22), image.Rect(0, 0, nameW, h))
	}
	p.app.hintRect(gtx, "row/"+col.Name, image.Rect(0, 0, nameW, h), col.Name+"\n"+strings.ToLower(col.DBType)+nullability(col))
	icon := func(show bool, b *widget.Clickable, ic *widget.Icon) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			gtx.Constraints.Min = image.Point{}
			if !show {
				return D{}
			}
			return iconOnly(gtx, b, ic, 14)
		})
	}
	why, long := p.why(get, rows, c)
	big := isDeferred(val)
	layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			gtx.Constraints = layout.Exact(image.Pt(nameW, h))
			return f.cell.Layout(gtx, func(gtx C) D {
				return layout.Inset{Left: 10, Right: 6}.Layout(gtx, func(gtx C) D {
					return layout.W.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontBold, 12, pal.TextBright, col.Name) })
				})
			})
		}),
		layout.Flexed(1, func(gtx C) D {
			gtx.Constraints.Min = gtx.Constraints.Max
			if c == p.col {
				return layout.Inset{Top: 2, Bottom: 2}.Layout(gtx, func(gtx C) D {
					return rborder(gtx, pal.Accent, pal.Panel, 2, func(gtx C) D {
						return insetHV(7, 4).Layout(gtx, func(gtx C) D {
							hint := ""
							if p.mixed {
								hint = "different values"
							}
							e := material.Editor(th, &p.ed, hint)
							e.TextSize, e.Color, e.HintColor = 12.5, pal.TextBright, pal.TextDim
							e.SelectionColor = withAlpha(pal.Accent, 0x50)
							return e.Layout(gtx)
						})
					})
				})
			}
			txt, tc, ft := "different values", pal.TextDim, fontItalic
			if !mixed {
				txt = db.CellText(val, col.Kind)
				tc, ft = cellStyle(val, col.Kind)
			}
			if big && p.loading != nil {
				if running, err := p.loading(rows[0], c); running {
					txt = "loading…"
				} else if err != nil {
					txt, tc = "not loaded: "+err.Error(), pal.Err
				}
			}
			cell := func(gtx C) D {
				return layout.Inset{Left: 8, Right: 4}.Layout(gtx, func(gtx C) D {
					return layout.W.Layout(gtx, func(gtx C) D { return lbl(gtx, th, ft, 12.5, tc, txt) })
				})
			}
			return f.cell.Layout(gtx, cell)
		}),
		layout.Rigid(func(gtx C) D {
			gtx.Constraints.Min = image.Point{}
			if !big || p.load == nil || len(rows) > 1 {
				return D{}
			}
			return pillButton(gtx, th, &f.load, nil, "Load", pal.Text, pal.Hover)
		}),
		icon(len(rows) == 1 && p.link != nil && p.link(rows[0], c), &f.link, icFollow),
		icon(p.menu != nil && (why == "" || long || big), &f.more, icMore),
		layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout), // the scroll bar
	)
	fillRect(gtx, withAlpha(pal.Border, 0x70), image.Rect(0, h-gtx.Dp(1), w, h))
	return D{Size: image.Pt(w, h)}
}
