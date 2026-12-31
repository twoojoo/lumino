package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"slices"
	"sort"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
)

// keyPageSize is the number of elements read at a time.
const keyPageSize = 500

// keyDetail shows and edits one key: its elements in a grid, or its value
// in the value panel. New keys are written in the same place.
type keyDetail struct {
	t      *KeysTab
	a      *App
	key    string
	opened bool
	create bool
	info   db.KeyInfo
	at     time.Time
	typ    db.KeyType
	facts  [][2]string
	total  int64
	cut    bool // partial value
	cursor string
	seen   map[string]bool

	data    *tableData
	grid    *DataGrid
	value   *valuePanel
	panel   bool // the value panel is open beside the elements
	filter  widget.Editor
	loading bool
	reload  bool   // the rows shown are about to be replaced
	used    string // filter of the rows shown
	saving  bool
	gen     int
	err     error

	hist *keyHistory // shown instead of the content

	name, ttl widget.Editor // new key

	histBtn, purgeBtn, restoreBtn, backBtn widget.Clickable

	refBtn, ttlBtn, renBtn, delBtn, conBtn, logBtn, copyBtn       widget.Clickable
	addBtn, rowDelBtn, saveBtn, revertBtn, valueBtn, clearBtn, xb widget.Clickable
	typeBtns                                                      []widget.Clickable
}

func newKeyDetail(t *KeysTab) *keyDetail {
	d := &keyDetail{t: t, a: t.a, grid: newDataGrid(t.a), value: newValuePanel(t.a)}
	d.filter.SingleLine, d.filter.Submit = true, true
	d.name.SingleLine, d.ttl.SingleLine = true, true
	d.value.noNull = func(c db.Column) bool { return !c.Nullable }
	d.grid.Editable = d.editable
	d.grid.OnEdit = func(r, c int, s string) bool { return d.setText(r, c, s, false) }
	d.grid.OnSetNull = func(r, c int) { d.setText(r, c, "", true) }
	d.grid.OnDeleteRows = d.deleteRows
	d.grid.OnContextMenu = d.menu
	d.grid.OnActivate = func(int, int) { d.value.open = true }
	d.grid.OnNearEnd = func() {
		// inserted rows follow the read ones: more of these would move the
		// rows being written under the selection and the open editors
		if d.cursor != "" && !d.loading && d.err == nil && !d.writing() {
			d.read(true)
		}
	}
	return d
}

func (d *keyDetail) focused(gtx C) bool {
	if d.hist != nil && (d.hist.grid.Focused(gtx) || d.hist.value.focused(gtx)) {
		return true
	}
	return gtx.Focused(&d.filter) || gtx.Focused(&d.name) || gtx.Focused(&d.ttl) || d.grid.Focused(gtx) || d.value.focused(gtx)
}

func (d *keyDetail) pending() int {
	if d.data == nil {
		return 0
	}
	n := d.data.pending()
	if n == 0 && (d.grid.editChanged() || d.value.pendingEdit()) {
		n = 1
	}
	return n
}

func (d *keyDetail) dirty() string {
	switch {
	case d.create && (d.name.Text() != "" || d.pending() > 0):
		return "The new key isn't saved."
	case !d.create && d.pending() > 0:
		return fmt.Sprintf("%d unsaved change(s) to %s.", d.pending(), d.display())
	}
	return ""
}

func (d *keyDetail) display() string {
	if kb := d.t.kb(); kb != nil {
		return kb.DisplayKey(d.key)
	}
	return d.key
}

// leave runs then, asking first when unsaved changes would be lost.
func (d *keyDetail) leave(then func()) {
	why := d.dirty()
	if d.saving {
		d.a.flash("A save is running", true)
		return
	}
	if why == "" {
		then()
		return
	}
	c := newConfirm(d.a, "Discard changes?", why, true, func(bool) {
		d.revert()
		d.create = false
		then()
	})
	c.okLabel = "Discard"
	d.a.overlay = c
}

func (d *keyDetail) close() {
	d.gen++
	d.key, d.opened, d.create, d.data, d.err, d.loading, d.reload, d.hist = "", false, false, nil, nil, false, false, nil
}

func (d *keyDetail) disconnected() {
	d.gen++
	d.loading, d.reload = false, false
}

func (d *keyDetail) open(key string) {
	if d.key != key {
		d.filter.SetText("")
		d.data = nil // the elements of another key
		d.facts = nil
		d.typ, d.info = db.KeyType{}, db.KeyInfo{TTL: db.NoTTL, Size: -1}
		if e := d.t.keys[key]; e != nil { // what the list knows, until it is read
			d.info, d.at = e.KeyInfo, e.at
			d.typ, _ = d.t.typeOf(e.Type)
		}
	}
	d.key, d.opened, d.create, d.hist = key, true, false, nil
	d.read(false)
}

// read loads the first page of the key, or the next one.
func (d *keyDetail) read(more bool) {
	a, kb := d.a, d.t.kb()
	d.gen++
	gen := d.gen
	d.loading, d.reload, d.err = true, !more, nil
	if kb == nil {
		if more {
			d.loading = false
			return
		}
		a.connectOr(d.t.connID, func(*connState) {
			if gen != d.gen {
				return
			}
			if d.t.kb() == nil {
				d.loading, d.reload, d.err = false, false, db.ErrNotSupported
				return
			}
			d.read(false)
		}, func(err error) {
			if gen == d.gen {
				d.loading, d.reload, d.err = false, false, err
			}
		})
		return
	}
	cursor := ""
	if more {
		cursor = d.cursor
	} else {
		d.used = d.filter.Text()
	}
	schema, key, filter := d.t.schema, d.key, d.used
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		kc, err := kb.ReadKey(ctx, schema, key, filter, cursor, keyPageSize)
		// a filtered scan can go through many elements before a match
		for start := time.Now(); err == nil && len(kc.Rows) == 0 && kc.Cursor != "" && time.Since(start) < 20*time.Second; {
			kc, err = kb.ReadKey(ctx, schema, key, filter, kc.Cursor, keyPageSize)
		}
		a.post(func() {
			if gen != d.gen {
				return
			}
			d.loading, d.reload = false, false
			if more && d.writing() {
				return // read again later: the cursor didn't move
			}
			if err != nil && more { // the rows shown and their changes stay
				d.cursor = ""
				a.flash("The next elements can't be read: "+db.AsError(err).Error()+" (refresh to try again)", true)
				return
			}
			if errors.Is(err, db.ErrKeyNotFound) {
				d.t.removed(key)
				d.data, d.err = nil, &db.Error{Msg: "this key no longer exists (deleted or expired)", Err: db.ErrKeyNotFound}
				return
			}
			if err != nil {
				d.err = err
				return
			}
			d.show(kc, more)
		})
	}()
}

func (d *keyDetail) show(kc *db.KeyContent, more bool) {
	d.info, d.at, d.facts, d.total, d.cursor, d.cut = kc.Info, time.Now(), kc.Details, kc.Total, kc.Cursor, kc.Partial
	d.t.updated(kc.Info)
	d.typ, _ = d.t.typeOf(kc.Info.Type)
	if !more || d.data == nil {
		d.seen = map[string]bool{}
		rs := &resultSet{cols: kc.Columns, sortCol: -1, affected: -1, isQuery: true}
		d.data = newTableData(rs)
	}
	rs := d.data.rs
	for _, r := range kc.Rows {
		if d.typ.Filter && len(r) > 0 { // scans can repeat elements
			id := string(db.FormatValue(r[0], db.KindText))
			if d.seen[id] {
				continue
			}
			d.seen[id] = true
		}
		rs.rows = append(rs.rows, r)
	}
	rs.more = kc.Cursor != ""
	if !more {
		d.value.discard()
		d.value.manualCol = -1
		d.grid.SetModel(d.data)
		d.single()
	}
}

// single prepares the view of a single value: the panel alone.
func (d *keyDetail) single() {
	if !d.value.embedded {
		d.panel = d.value.open
	}
	d.value.embedded, d.value.open = d.typ.Single, d.panel
	if d.typ.Single {
		d.value.open = true
		d.grid.SelectCell(0, 0)
	}
}

// newKey starts writing a key.
func (d *keyDetail) newKey(prefix string) {
	kb := d.t.kb()
	if kb == nil {
		return
	}
	d.close()
	d.opened, d.create = true, true
	d.name.SetText(prefix)
	d.name.SetCaret(len(prefix), len(prefix))
	d.ttl.SetText("")
	d.t.sel, d.t.cur = map[string]bool{}, ""
	for _, ty := range kb.KeyTypes() {
		if ty.Creates {
			d.setType(ty)
			break
		}
	}
}

// writing reports whether rows can't move: some are being written.
func (d *keyDetail) writing() bool {
	return len(d.data.inserted) > 0 || d.grid.editing || d.value.pendingEdit()
}

// written reports whether the new key has some content already.
func (d *keyDetail) written() bool {
	return d.data != nil && (len(d.data.inserted) > 1 || slices.ContainsFunc(d.data.insSet, func(m map[int]bool) bool { return len(m) > 0 }) ||
		d.grid.editChanged() || d.value.pendingEdit())
}

// setType changes the type of the new key.
func (d *keyDetail) setType(ty db.KeyType) {
	d.typ, d.info = ty, db.KeyInfo{Type: ty.Name, TTL: db.NoTTL, Size: -1}
	d.cursor, d.cut, d.total = "", false, -1
	d.data = newTableData(&resultSet{cols: ty.Columns, sortCol: -1, affected: -1, isQuery: true})
	d.data.inserted = []db.Row{make(db.Row, len(ty.Columns))}
	d.data.insSet = []map[int]bool{{}}
	if ty.Single {
		d.data.inserted[0][0] = "" // an empty value is a value
	}
	d.value.discard()
	d.grid.SetModel(d.data)
	d.grid.SelectCell(0, 0)
	d.single()
}

func (d *keyDetail) editable(r, c int) bool {
	if d.data == nil || d.saving || d.reload || d.cut || d.a.connReadOnly(d.t.connID) || r < 0 || r >= d.data.Rows() || c < 0 || c >= len(d.data.rs.cols) {
		return false
	}
	switch d.data.RowState(r) {
	case rowInserted:
		return true
	case rowDeleted:
		return false
	}
	return slices.Contains(d.typ.EditCols, c)
}

func (d *keyDetail) setText(r, c int, s string, null bool) bool {
	if !d.editable(r, c) {
		d.a.flash("This can't be edited", true)
		return false
	}
	col := d.data.rs.cols[c]
	if null {
		if !col.Nullable {
			d.a.flash(col.Name+" can't be empty (NULL)", true)
			return false
		}
		d.data.set(r, c, nil)
		return true
	}
	kind := col.Kind
	if _, bin := d.data.Value(r, c).([]byte); bin {
		kind = db.KindBytes // shown as 0x…
	}
	v, err := db.ParseValue(s, kind)
	if err == nil && col.DBType == "TTL" {
		var ttl time.Duration
		if ttl, err = db.ParseTTL(s); err == nil {
			if v = nil; ttl != db.NoTTL {
				v = db.FormatTTL(ttl)
			}
		}
	}
	if err != nil {
		d.a.flash(col.Name+": "+err.Error()+" (Esc restores the value)", true)
		return false
	}
	d.data.set(r, c, v)
	return true
}

func (d *keyDetail) flush() bool { return d.grid.applyEdit() && d.value.flush() }

func (d *keyDetail) revert() {
	d.grid.editing = false
	d.value.discard()
	if d.data != nil {
		d.data.revert()
	}
}

func (d *keyDetail) addRow() {
	if d.data == nil || d.saving || d.reload || !d.typ.Insert || !d.a.allowMutation(d.t.connID, "Adding elements") || !d.flush() {
		return
	}
	d.data.inserted = append(d.data.inserted, make(db.Row, len(d.data.rs.cols)))
	d.data.insSet = append(d.data.insSet, map[int]bool{})
	c := 0
	for c < len(d.data.rs.cols)-1 && d.data.rs.cols[c].Nullable {
		c++ // the first column to fill
	}
	d.grid.SelectCell(d.data.Rows()-1, c)
}

func (d *keyDetail) deleteRows(rows []int) {
	if d.data == nil || d.saving || d.reload || !d.typ.Delete && !d.create || !d.a.allowMutation(d.t.connID, "Deleting elements") || !d.flush() {
		return
	}
	sort.Sort(sort.Reverse(sort.IntSlice(rows)))
	for _, r := range slices.Compact(rows) {
		if r < 0 || r >= d.data.Rows() {
			continue
		}
		i, isBase := d.data.base(r)
		switch {
		case !isBase:
			d.data.inserted = slices.Delete(d.data.inserted, i, i+1)
			d.data.insSet = slices.Delete(d.data.insSet, i, i+1)
		case d.data.deleted[i]:
			delete(d.data.deleted, i)
		default:
			d.data.deleted[i] = true
		}
	}
}

// ops turns the pending changes into operations.
func (d *keyDetail) ops() []db.KeyOp {
	var out []db.KeyOp
	for i, row := range d.data.rs.rows {
		if d.data.deleted[i] {
			out = append(out, db.KeyOp{Old: row})
			continue
		}
		if len(d.data.edits[i]) > 0 {
			n := slices.Clone(row)
			for c, e := range d.data.edits[i] {
				n[c] = e.value
			}
			out = append(out, db.KeyOp{Old: row, New: n})
		}
	}
	for j, row := range d.data.inserted {
		if len(d.data.insSet[j]) > 0 || d.create && d.typ.Single {
			out = append(out, db.KeyOp{New: row})
		}
	}
	return out
}

// check finds what is missing in the changes.
func (d *keyDetail) check(ops []db.KeyOp) error {
	for _, op := range ops {
		if op.New == nil {
			continue
		}
		for c, col := range d.typ.Columns {
			if op.New[c] == nil && !col.Nullable {
				return fmt.Errorf("%s: type a value", col.Name)
			}
		}
	}
	return nil
}

// save reviews and applies the pending changes.
func (d *keyDetail) save() {
	if d.data == nil || d.saving || d.reload || !d.flush() {
		return
	}
	if !d.create && d.data.pending() == 0 {
		return
	}
	e := db.KeyEdit{Key: d.key, Type: d.typ.Name, Create: d.create, Ops: d.ops()}
	if !d.create {
		e.Rev = d.info.Rev
	}
	if err := d.check(e.Ops); err != nil {
		d.a.flash(err.Error(), true)
		return
	}
	title := "Save changes to " + d.display()
	if d.create {
		e.Key = d.name.Text()
		title = "Create " + e.Key
		ttl, err := db.ParseTTL(d.ttl.Text())
		if err != nil {
			d.a.flash("Expires in: "+err.Error(), true)
			return
		}
		e.TTL = &ttl
	}
	d.review(title, e, func() {
		d.revert()
		d.create = false
		d.t.keys[e.Key] = &keyEntry{db.KeyInfo{Key: e.Key, Type: e.Type, TTL: db.NoTTL, Size: -1}, time.Now()}
		d.t.reveal(e.Key)
		d.open(e.Key)
	})
}

// review shows the commands of an edit, then applies it.
func (d *keyDetail) review(title string, e db.KeyEdit, done func()) {
	a, kb := d.a, d.t.kb()
	if kb == nil {
		a.flash("Not connected: refresh to connect again (the changes stay)", true)
		return
	}
	if !a.allowMutation(d.t.connID, title) {
		return
	}
	e.DB = d.t.schema
	st, err := kb.KeyStatements(e)
	if err != nil {
		a.flash(err.Error(), true)
		return
	}
	a.overlay = newSQLReview(a, d.t.connID, title, strings.Join(st, "\n")+"\n", "", len(st), func() {
		d.saving = true
		a.flash(title+"…", false)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			err := kb.ApplyKeyEdit(ctx, e)
			a.post(func() {
				d.saving = false
				if errors.Is(err, db.ErrKeyPartial) {
					// saving again would repeat what was applied
					a.flash(title+": "+err.Error(), true)
					a.pushOverlay(newErrorDialog(a, "Partly saved", err.Error()+"\n\nThe key was read again: check it before going on."))
					done()
					return
				}
				if err != nil {
					a.flash(title+" failed: "+err.Error(), true)
					a.pushOverlay(newErrorDialog(a, "Not saved", err.Error()))
					return
				}
				a.flash(title+" — done", false)
				if e.Create || e.Delete {
					a.connState(d.t.connID).refreshCatalog("") // the counts of the tree
				}
				done()
			})
		}()
	})
}

func (d *keyDetail) editTTL() {
	if why := d.t.traits.NoTTL; why != "" {
		d.a.overlay = newMessage(d.a, "No expiration for single keys", why, false)
		return
	}
	if !d.isRead() {
		return
	}
	cur := ""
	if left := d.ttlLeft(); left >= 0 {
		cur = db.FormatTTL(left)
	}
	f := newFormDialog(d.a, nil, "Expiration of "+d.display(), strings.TrimSpace("The key is deleted when the time is over. "+d.t.traits.TTLNote), func(v []string) error {
		ttl, err := db.ParseTTL(v[0])
		if err != nil {
			return err
		}
		d.review("Change the expiration of "+d.display(), db.KeyEdit{Key: d.key, Type: d.info.Type, TTL: &ttl, Rev: d.info.Rev}, func() { d.open(d.key) })
		return nil
	}, plainField("Expires in (empty = never)", "90s, 15m, 36h, 7d…", cur, false))
	d.a.overlay = f
}

// isRead tells (and says) whether the key shown was read: the edits compare
// its version.
func (d *keyDetail) isRead() bool {
	if d.data == nil {
		d.a.flash("The key wasn't read yet: wait or refresh it", true)
	}
	return d.data != nil
}

// copyKey writes the value under a new name, where renaming isn't safe.
func (d *keyDetail) copyKey(why string) {
	if d.data == nil || !d.typ.Single || d.cut || len(d.data.rs.rows) == 0 {
		d.a.flash("The value wasn't read whole: it can't be copied from here", true)
		return
	}
	val := slices.Clone(d.data.rs.rows[0])
	f := newFormDialog(d.a, nil, "Copy "+d.display()+" to a new key", why, func(v []string) error {
		if v[0] == "" || v[0] == d.key {
			return errors.New("type another name")
		}
		ttl := time.Duration(db.NoTTL)
		if left := d.ttlLeft(); left > 0 && d.t.traits.NoTTL == "" {
			ttl = left
		}
		d.review("Copy to "+v[0], db.KeyEdit{Key: v[0], Type: d.info.Type, Create: true, Ops: []db.KeyOp{{New: val}}, TTL: &ttl}, func() { d.t.showKey(v[0]) })
		return nil
	}, plainField("New name", "", d.key, false))
	d.a.overlay = f
}

func (d *keyDetail) rename() {
	if why := d.t.traits.NoRename; why != "" {
		d.copyKey(why)
		return
	}
	if !d.isRead() {
		return
	}
	old := d.key
	f := newFormDialog(d.a, nil, "Rename "+d.display(), "", func(v []string) error {
		if v[0] == "" || v[0] == old {
			return errors.New("type another name")
		}
		d.review("Rename "+d.display(), db.KeyEdit{Key: old, Type: d.info.Type, Rename: v[0], Rev: d.info.Rev}, func() {
			d.t.removed(old)
			d.t.showKey(v[0])
		})
		return nil
	}, plainField("New name", "", old, false))
	d.a.overlay = f
}

func (d *keyDetail) ttlLeft() time.Duration {
	if d.info.TTL < 0 {
		return db.NoTTL
	}
	return max(0, d.info.TTL-time.Since(d.at))
}

func (d *keyDetail) menu(at image.Point) {
	sel, ok := d.grid.Selection()
	if !ok || d.data == nil {
		return
	}
	a := d.a
	items := copyMenuItems(a, d.grid, d.data.rs.cols, d.data.Value, a.connState(d.t.connID).language(), db.ObjectRef{Name: d.key})
	items = append(items, &menuItem{sep: true}, &menuItem{icon: icDescribe, label: "Show value", action: func() { d.value.open = true }})
	if !a.connReadOnly(d.t.connID) {
		if d.typ.Insert {
			items = append(items, &menuItem{icon: icRowAdd, label: "Add element", action: d.addRow})
		}
		if d.typ.Delete {
			items = append(items, &menuItem{icon: icRowDel, label: "Delete selected elements", hint: "Del", danger: true, action: func() {
				d.deleteRows(rowsOf(sel))
			}})
		}
	}
	a.overlay = &ContextMenu{app: a, at: at, items: items, sel: -1}
}

func rowsOf(s cellRange) []int {
	var out []int
	for r := s.r0; r <= s.r1; r++ {
		out = append(out, r)
	}
	return out
}

func (d *keyDetail) clicks(gtx C) {
	a := d.a
	kb := d.t.kb()
	if d.refBtn.Clicked(gtx) {
		d.leave(func() { d.open(d.key) })
	}
	if d.ttlBtn.Clicked(gtx) && a.allowMutation(d.t.connID, "Changing the expiration") {
		d.leave(d.editTTL)
	}
	if d.renBtn.Clicked(gtx) && a.allowMutation(d.t.connID, "Renaming a key") {
		d.leave(d.rename)
	}
	if d.histBtn.Clicked(gtx) {
		if d.hist != nil {
			d.hist = nil
		} else {
			d.leave(d.showHistory)
		}
	}
	if d.backBtn.Clicked(gtx) {
		d.open(d.key)
	}
	if d.restoreBtn.Clicked(gtx) {
		d.restore()
	}
	if d.purgeBtn.Clicked(gtx) {
		d.t.dropKeys([]string{d.key}, "this key", true)
	}
	if d.delBtn.Clicked(gtx) {
		d.t.deleteKeys([]string{d.key}, "this key")
	}
	if d.conBtn.Clicked(gtx) && kb != nil {
		a.newConsole(d.t.connID, d.t.schema, kb.ReadStatement(d.t.schema, d.key, d.info.Type))
	}
	if d.logBtn.Clicked(gtx) {
		a.openLog(d.t.connID, d.t.schema, d.key)
	}
	if d.copyBtn.Clicked(gtx) {
		a.copyLater(d.key)
	}
	if d.addBtn.Clicked(gtx) {
		d.addRow()
	}
	if d.rowDelBtn.Clicked(gtx) {
		if s, ok := d.grid.Selection(); ok {
			d.deleteRows(rowsOf(s))
		}
	}
	if d.saveBtn.Clicked(gtx) {
		d.save()
	}
	if d.revertBtn.Clicked(gtx) {
		d.revert()
	}
	if d.xb.Clicked(gtx) {
		d.leave(d.close)
	}
	if d.valueBtn.Clicked(gtx) {
		d.value.toggle()
	}
	if d.clearBtn.Clicked(gtx) {
		d.leave(func() { d.filter.SetText(""); d.read(false) })
	}
	for {
		ev, ok := d.filter.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			d.leave(func() { d.read(false) })
		}
	}
}

func (d *keyDetail) Layout(gtx C) D {
	a, th := d.a, d.a.th
	gtx.Constraints.Min = gtx.Constraints.Max
	a.escUsers = append(a.escUsers, d.grid.wantsEscape)
	d.clicks(gtx)
	if !d.opened {
		return layout.Center.Layout(gtx, func(gtx C) D {
			gtx.Constraints.Min = image.Point{}
			return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Select a key to see its value")
		})
	}
	gtx.Constraints.Min.Y = 0
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 10, Right: 8, Top: 7, Bottom: 6}.Layout(gtx, func(gtx C) D {
				if d.create {
					return d.layoutNew(gtx)
				}
				return d.layoutHead(gtx)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			if d.hist != nil {
				return d.layoutHistoryBar(gtx)
			}
			return d.layoutBar(gtx)
		}),
		layout.Flexed(1, func(gtx C) D {
			gtx.Constraints.Min = gtx.Constraints.Max
			switch {
			case d.hist != nil:
				return d.hist.layout(gtx, a)
			case d.err != nil:
				return inset(12).Layout(gtx, func(gtx C) D {
					gtx.Constraints.Min = image.Point{}
					return a.selText(gtx, "keyerr", fontMono, 12, pal.Err, db.AsError(d.err).Error(), 0)
				})
			case d.data == nil:
				return layout.Center.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading…") })
			case len(d.data.rs.cols) == 0:
				return layout.Center.Layout(gtx, func(gtx C) D {
					return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "The content of this type can't be shown: read it in a console")
				})
			case d.typ.Single:
				d.value.open = true
				if s, ok := d.grid.Selection(); !ok || s.r1 != 0 || s.c1 != 0 {
					d.grid.SelectCell(0, 0)
				}
				return d.value.layoutPanel(gtx, d.grid, d.cell, d.setText)
			}
			return d.value.layoutWith(gtx, d.grid, d.cell, d.setText)
		}),
	)
}

// cell is the value shown in the panel; texts holding JSON are shown as
// JSON.
func (d *keyDetail) cell(r, c int) (any, db.Column, bool) {
	if d.data == nil || r < 0 || r >= d.data.Rows() || c < 0 || c >= len(d.data.rs.cols) {
		return nil, db.Column{}, false
	}
	v, col := d.data.Value(r, c), d.data.rs.cols[c]
	if col.Kind == db.KindText && looksJSON(v) {
		col.Kind = db.KindJSON
	}
	return v, col, true
}

// looksJSON reports whether a text is a JSON object or array.
func looksJSON(v any) bool {
	s, ok := v.(string)
	if !ok || len(s) < 2 || len(s) > maxPanelText {
		return false
	}
	t := strings.TrimSpace(s)
	return len(t) > 1 && (t[0] == '{' && t[len(t)-1] == '}' || t[0] == '[' && t[len(t)-1] == ']') && json.Valid([]byte(t))
}

func (d *keyDetail) layoutHead(gtx C) D {
	a, th := d.a, d.a.th
	ro := a.connReadOnly(d.t.connID)
	left := d.ttlLeft()
	ttl := "No expiration"
	if left >= 0 {
		ttl = "Expires in " + db.FormatTTL(left)
	}
	facts := []string{}
	if d.data != nil {
		if d.typ.Label != "" {
			facts = append(facts, d.typ.Label)
		}
		if d.total >= 0 {
			what := "element(s)"
			if d.typ.Single {
				what = "byte(s)"
			}
			if d.typ.Name != "ReJSON-RL" {
				facts = append(facts, fmt.Sprintf("%d %s", d.total, what))
			}
		}
		if d.info.Size >= 0 {
			facts = append(facts, db.HumanBytes(d.info.Size)+" "+d.t.stored())
		}
		for _, f := range d.facts {
			facts = append(facts, strings.ToLower(f[0])+" "+f[1])
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					if d.t.oneType() {
						return mdi(gtx, icKey, pal.Accent, 14)
					}
					return d.t.typeBadge(gtx, d.info.Type, 0)
				}),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "keyname", fontMono, 13.5, pal.TextBright, d.display()) }),
				layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.copyBtn, icCopyText, 15) }),
				layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.refBtn, icRefresh, 15) }),
				layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.conBtn, icConsole, 15) }),
				layout.Rigid(func(gtx C) D {
					if _, ok := db.As[db.KeyHistorian](a.connState(d.t.connID).conn); !ok {
						return D{}
					}
					c := colorNRGBA{}
					if d.hist != nil {
						c = pal.Selected
					}
					return pillButton(gtx, th, &d.histBtn, icHistory, "History", pal.Text, c)
				}),
				layout.Rigid(func(gtx C) D {
					if ro {
						return D{}
					}
					return layout.Flex{}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.renBtn, icEdit, 15) }),
						layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.delBtn, icDelete, 15) }),
					)
				}),
			)
		}),
		layout.Rigid(layout.Spacer{Height: 4}.Layout),
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx C) D {
					return a.tipLbl(gtx, "keyfacts", fontSans, 11.5, pal.TextDim, strings.Join(facts, "  ·  "))
				}),
				layout.Rigid(func(gtx C) D {
					if !d.typ.Log {
						return D{}
					}
					return pillButton(gtx, th, &d.logBtn, icLogs, "Messages", pal.Text, pal.Hover)
				}),
				layout.Rigid(layout.Spacer{Width: 6}.Layout),
				layout.Rigid(func(gtx C) D {
					c := pal.Text
					if left >= 0 && left < time.Minute {
						c = pal.Warn
					}
					return pillButton(gtx, th, &d.ttlBtn, icBell, ttl, c, pal.Hover)
				}),
			)
		}),
	)
}

func (d *keyDetail) layoutNew(gtx C) D {
	th := d.a.th
	var types []db.KeyType
	if kb := d.t.kb(); kb != nil {
		for _, ty := range kb.KeyTypes() {
			if ty.Creates {
				types = append(types, ty)
			}
		}
	}
	if len(d.typeBtns) < len(types) {
		d.typeBtns = make([]widget.Clickable, len(types))
	}
	labels, sel := make([]string, len(types)), 0
	for i, ty := range types {
		labels[i] = ty.Label
		if ty.Name == d.typ.Name {
			sel = i
		}
		if d.typeBtns[i].Clicked(gtx) && ty.Name != d.typ.Name {
			if d.written() {
				c := newConfirm(d.a, "Change the type?", "What you wrote in the new key is discarded.", true, func(bool) { d.setType(ty) })
				c.okLabel = "Change"
				d.a.overlay = c
				continue
			}
			d.setType(ty)
			sel = i
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &d.name, "name of the new key", true) }),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Rigid(func(gtx C) D {
					if d.t.traits.NoTTL != "" {
						return D{}
					}
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(150), gtx.Dp(150)
					return textField(gtx, th, &d.ttl, "expires in: never", false)
				}),
				layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.xb, icClose, 15) }),
			)
		}),
		layout.Rigid(layout.Spacer{Height: 6}.Layout),
		layout.Rigid(func(gtx C) D {
			if len(types) == 1 {
				return D{}
			}
			return segmented(gtx, th, d.typeBtns[:len(types)], labels, sel)
		}),
	)
}

// layoutBar has the filter of the elements and the changes to save.
func (d *keyDetail) layoutBar(gtx C) D {
	a, th := d.a, d.a.th
	if d.data == nil {
		return D{}
	}
	ro := a.connReadOnly(d.t.connID)
	n := d.pending()
	if d.create {
		n = max(n, 1)
	}
	if d.typ.Single && n == 0 && !d.cut {
		return D{}
	}
	return layout.Inset{Left: 8, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, func(gtx C) D {
				switch {
				case d.cut:
					return lbl(gtx, th, fontSans, 11.5, pal.Warn, "Big value: only its start is shown, and it can't be edited here")
				case d.typ.Filter && !d.create:
					return textField(gtx, th, &d.filter, "filter the elements", true)
				case d.typ.Hint != "" && !ro:
					return a.tipLbl(gtx, "keyhint", fontSans, 11.5, pal.TextDim, d.typ.Hint)
				}
				return D{Size: image.Pt(gtx.Constraints.Min.X, 1)}
			}),
			layout.Rigid(func(gtx C) D {
				if d.filter.Text() == "" || !d.typ.Filter || d.create {
					return D{}
				}
				return iconOnly(gtx, &d.clearBtn, icClear, 15)
			}),
			layout.Rigid(layout.Spacer{Width: 6}.Layout),
			layout.Rigid(func(gtx C) D {
				if ro || !d.typ.Insert {
					return D{}
				}
				return pillButton(gtx, th, &d.addBtn, icRowAdd, "Add", pal.Text, colorNRGBA{})
			}),
			layout.Rigid(func(gtx C) D {
				if ro || !d.typ.Delete {
					return D{}
				}
				return pillButton(gtx, th, &d.rowDelBtn, icRowDel, "Delete", pal.Text, colorNRGBA{})
			}),
			layout.Rigid(func(gtx C) D {
				if n == 0 || ro {
					return D{}
				}
				label := fmt.Sprintf("Save %d change(s)…", n)
				if d.create {
					label = "Create…"
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						if d.create {
							return D{}
						}
						return pillButton(gtx, th, &d.revertBtn, icUndo, "Revert", pal.Text, pal.Hover)
					}),
					layout.Rigid(layout.Spacer{Width: 4}.Layout),
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &d.saveBtn, icSave, label, pal.OnAccent, pal.Accent) }),
				)
			}),
			layout.Rigid(func(gtx C) D {
				if d.typ.Single {
					return D{}
				}
				b := colorNRGBA{}
				if d.value.open {
					b = pal.Selected
				}
				return pillButton(gtx, th, &d.valueBtn, icDescribe, "", pal.TextDim, b)
			}),
		)
	})
}
