package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// cellEdit is an edited value (Value nil = NULL).
type cellEdit struct{ value any }

// tableData overlays pending edits on the fetched rows.
type tableData struct {
	rs       *resultSet
	edits    map[int]map[int]cellEdit // base row → column → value
	deleted  map[int]bool
	inserted []db.Row
	insSet   []map[int]bool // columns given a value in inserted rows
}

func newTableData(rs *resultSet) *tableData {
	return &tableData{rs: rs, edits: map[int]map[int]cellEdit{}, deleted: map[int]bool{}}
}

func (t *tableData) Columns() []db.Column { return t.rs.cols }
func (t *tableData) Rows() int            { return len(t.rs.rows) + len(t.inserted) }

func (t *tableData) base(r int) (int, bool) {
	if r < len(t.rs.rows) {
		return t.rs.row(r), true
	}
	return r - len(t.rs.rows), false
}

func (t *tableData) Value(r, c int) any {
	i, isBase := t.base(r)
	if !isBase {
		if i < len(t.inserted) && c < len(t.inserted[i]) {
			return t.inserted[i][c]
		}
		return nil
	}
	if e, ok := t.edits[i][c]; ok {
		return e.value
	}
	if c < len(t.rs.rows[i]) {
		return t.rs.rows[i][c]
	}
	return nil
}

func (t *tableData) RowState(r int) rowState {
	i, isBase := t.base(r)
	switch {
	case !isBase:
		return rowInserted
	case t.deleted[i]:
		return rowDeleted
	case len(t.edits[i]) > 0:
		return rowModified
	}
	return rowNormal
}

func (t *tableData) CellChanged(r, c int) bool {
	i, isBase := t.base(r)
	if !isBase {
		return t.insSet[i][c]
	}
	_, ok := t.edits[i][c]
	return ok
}

func (t *tableData) pending() int {
	n := len(t.inserted) + len(t.deleted)
	for i, e := range t.edits {
		if len(e) > 0 && !t.deleted[i] {
			n++
		}
	}
	return n
}

func (t *tableData) set(r, c int, v any) {
	i, isBase := t.base(r)
	if !isBase {
		for len(t.inserted[i]) <= c { // columns appended after the insert
			t.inserted[i] = append(t.inserted[i], nil)
		}
		t.inserted[i][c] = v
		t.insSet[i][c] = true
		return
	}
	var orig any
	if c < len(t.rs.rows[i]) {
		orig = t.rs.rows[i][c]
	}
	if t.edits[i] == nil {
		t.edits[i] = map[int]cellEdit{}
	}
	if sameCell(orig, v, t.rs.cols[c].Kind) {
		delete(t.edits[i], c) // back to the original value
		return
	}
	t.edits[i][c] = cellEdit{v}
}

func isSpecial(v any) bool {
	_, ok := v.(db.Special)
	return ok
}

func sameCell(a, b any, k db.Kind) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if isDeferred(a) || isDeferred(b) || isSpecial(a) || isSpecial(b) {
		return false
	}
	return db.FormatValue(a, k) == db.FormatValue(b, k)
}

func (t *tableData) revert() {
	t.edits, t.deleted, t.inserted, t.insSet = map[int]map[int]cellEdit{}, map[int]bool{}, nil, nil
}

// vectorKinds marks the vector columns of a table that the driver reports as
// binary (MariaDB): their values are then shown as [a,b,…].
func vectorKinds(cols []db.Column, info *db.TableInfo) {
	if info == nil {
		return
	}
	for i, c := range cols {
		if tc, ok := info.Column(c.Name); ok && tc.Kind == db.KindVector && (c.Kind == db.KindBytes || c.Kind == db.KindText) {
			cols[i].Kind = db.KindVector
		}
	}
}

// changes builds the DML batch: deletes, updates, inserts.
func (t *tableData) changes(info *db.TableInfo) ([]db.Change, error) {
	cols := append([]db.Column(nil), t.rs.cols...)
	for i, c := range cols {
		// the table's own kind when the driver reports less (edited values
		// were parsed with it: see setCell)
		if tc, ok := info.Column(c.Name); ok && tc.Kind != db.KindOther {
			cols[i].Kind = tc.Kind
		}
	}
	var out []db.Change
	rows := make([]int, 0, len(t.deleted))
	for i := range t.deleted {
		rows = append(rows, i)
	}
	sort.Ints(rows)
	for _, i := range rows {
		k, err := rowKey(info, t.rs.cols, t.rs.rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, db.Change{Op: db.OpDelete, Key: k})
	}
	rows = rows[:0]
	for i, e := range t.edits {
		if len(e) > 0 && !t.deleted[i] {
			rows = append(rows, i)
		}
	}
	sort.Ints(rows)
	for _, i := range rows {
		k, err := rowKey(info, t.rs.cols, t.rs.rows[i])
		if err != nil {
			return nil, err
		}
		var vals []db.ColValue
		cs := make([]int, 0, len(t.edits[i]))
		for c := range t.edits[i] {
			cs = append(cs, c)
		}
		sort.Ints(cs)
		for _, c := range cs {
			vals = append(vals, db.ColValue{Column: cols[c].Name, Kind: cols[c].Kind, Value: t.edits[i][c].value})
		}
		out = append(out, db.Change{Op: db.OpUpdate, Key: k, Values: vals})
	}
	for j, row := range t.inserted {
		var vals []db.ColValue
		for c := range cols {
			if t.insSet[j][c] {
				vals = append(vals, db.ColValue{Column: cols[c].Name, Kind: cols[c].Kind, Value: row[c]})
			}
		}
		out = append(out, db.Change{Op: db.OpInsert, Values: vals})
	}
	return out, nil
}

// dropApplied removes the first n changes (in the order of changes())
// from the pending ones.
func (t *tableData) dropApplied(n int) {
	// both lists first: changes() skips the edits of deleted rows
	dels := make([]int, 0, len(t.deleted))
	for i := range t.deleted {
		dels = append(dels, i)
	}
	sort.Ints(dels)
	var upd []int
	for i, e := range t.edits {
		if len(e) > 0 && !t.deleted[i] {
			upd = append(upd, i)
		}
	}
	sort.Ints(upd)
	for _, i := range dels {
		if n == 0 {
			return
		}
		delete(t.deleted, i)
		delete(t.edits, i)
		n--
	}
	for _, i := range upd {
		if n == 0 {
			return
		}
		delete(t.edits, i)
		n--
	}
	k := min(n, len(t.inserted))
	t.inserted, t.insSet = t.inserted[k:], t.insSet[k:]
}

// sliceModel is a static grid model.
type sliceModel struct {
	cols []db.Column
	rows [][]any
}

func (m *sliceModel) Columns() []db.Column      { return m.cols }
func (m *sliceModel) Rows() int                 { return len(m.rows) }
func (m *sliceModel) Value(r, c int) any        { return m.rows[r][c] }
func (m *sliceModel) RowState(int) rowState     { return rowNormal }
func (m *sliceModel) CellChanged(int, int) bool { return false }

func textCols(names ...string) []db.Column {
	out := make([]db.Column, len(names))
	for i, n := range names {
		out[i] = db.Column{Name: n, DBType: "TEXT", Kind: db.KindText}
	}
	return out
}

// TableTab browses and edits a relation, or shows an object's DDL.
type TableTab struct {
	a      *App
	connID string
	ref    db.ObjectRef
	view   string // data | structure | ddl

	info    *db.TableInfo
	infoErr error
	infoGen int  // connection generation infoErr belongs to
	infoSeq int  // describe in flight: results of older ones are dropped
	wantRun bool // the browse query waits for the description
	connErr bool // loadErr comes from a failed connection attempt
	loading bool

	sess                  db.Session
	sessGen               int
	saving                bool // a save runs: edits are blocked until it ends
	opening               bool
	sessWait              []sessWaiter
	disposed              bool
	data                  *tableData
	grid                  *DataGrid
	value                 *valuePanel
	where                 *CodeEditor // filter (SQL condition, filter document…)
	proj                  *CodeEditor // projection document (document languages)
	sortEd                *CodeEditor // sort document (document languages)
	limit                 widget.Editor
	langSet               db.Language // language the query editors follow
	mode                  int         // viewTable | viewTree | viewJSON (document results)
	modeBtns              [3]widget.Clickable
	docs                  *docView
	insDocBtn, editDocBtn widget.Clickable
	order                 []db.SortKey // sort of the browse query
	sortField             string       // column header the rows are sorted by ("" = default order)
	sortCol               int          // its column in data (-1 = none)
	sortDsc               bool
	runStart              time.Time
	cancelRun             context.CancelFunc // browse query of the session (kept while its cursor is open)
	stopBtn, structReload widget.Clickable
	query                 string
	running               bool
	loadErr               error
	count                 string
	gen                   int
	cell                  *cellLoad // large value read for the value panel
	loadCellBtn           widget.Clickable

	ddl      *CodeEditor
	ddlState int // 0 none, 1 loading, 2 loaded
	ddlGen   int
	ddlErr   error

	structGrids [6]*DataGrid
	structTab   int

	viewBtns                                                                                  [5]widget.Clickable
	tools                                                                                     tableTools // document databases
	statsV                                                                                    statsView
	refreshBtn, addBtn, delBtn, saveBtn, revertBtn, countBtn, exportBtn, valueBtn, clearWhere widget.Clickable
	consoleBtn, copyDDLBtn, refreshDDL                                                        widget.Clickable
	structBtns                                                                                [6]widget.Clickable
}

func newTableTab(a *App, st prefs.TabState) *TableTab {
	t := &TableTab{a: a, connID: st.ConnID, ref: st.Ref, view: "data", sortCol: -1}
	fields := t.fieldNames
	for _, ed := range []**CodeEditor{&t.where, &t.proj, &t.sortEd} {
		e := newCodeEditor(a, "")
		e.SingleLine = true
		e.OnSubmit = func() { t.refresh(nil) }
		e.Completer = func(e *CodeEditor) *compRequest { return queryItems(e.lang, fields) }
		*ed = e
	}
	t.proj.Hint, t.sortEd.Hint = "{name: 1, _id: 0}", "{created: -1}"
	t.limit.SingleLine, t.limit.Submit = true, true
	t.where.SetText(st.Filter)
	t.proj.SetText(st.Projection)
	t.sortEd.SetText(st.SortText)
	t.limit.SetText(st.Limit)
	t.sortField, t.sortDsc = st.SortField, st.SortDesc
	switch st.View {
	case "structure", "ddl":
		t.view = st.View
	}
	if !t.ref.Type.Relation() {
		t.view = "ddl"
	}
	t.docs = newDocView(a)
	t.docs.Menu = t.docMenu
	t.docs.OnActivate = t.editDocument
	t.grid = newDataGrid(a)
	t.value = newValuePanel(a)
	t.grid.OnSort = t.sortBy
	t.grid.OnNearEnd = func() {
		// new rows follow the loaded ones: more of these would move the
		// new ones under the selection and the open editors
		if t.data != nil && t.data.rs.more && !t.data.rs.fetching && len(t.data.inserted) == 0 {
			t.fetchMore()
		}
	}
	t.grid.Editable = t.editable
	t.grid.OnEdit = func(r, c int, s string) bool { return t.setText(r, c, s, false) }
	t.grid.OnSetNull = func(int, int) {
		if s, ok := t.grid.Selection(); ok {
			t.nullCells(rowsOf(s), s.c0, s.c1)
		}
	}
	t.grid.OnPaste, t.grid.OnDuplicate = t.paste, t.duplicateRows
	t.grid.Link, t.grid.OnLink = t.hasLink, t.followLink
	t.grid.OnRowPanel = func() { t.value.toggleRow() }
	t.grid.OnDeleteRows = t.deleteRows
	t.grid.OnContextMenu = t.gridMenu
	t.grid.OnActivate = func(r, c int) { t.value.show() }
	t.grid.Fill = t.fillCells
	t.value.Deferred = t.layoutDeferred
	t.value.row = newRowPanel(a)
	t.value.row.blocked, t.value.row.set = t.cellBlocked, t.setColumn
	t.value.row.link, t.value.row.onLink = t.hasLink, t.followLink
	t.value.row.load, t.value.row.loading = t.loadCell, t.cellLoading
	t.value.row.menu = func(rows []int, c int) {
		a.overlay = &ContextMenu{app: a, at: a.pointer, items: t.valueItems(rows, c, c), sel: -1}
	}
	t.ddl = newCodeEditor(a, "")
	t.ddl.ReadOnly = true
	for i := range t.structGrids {
		t.structGrids[i] = newDataGrid(a)
	}
	return t
}

func (t *TableTab) cs() *connState { return t.a.connState(t.connID) }

func (t *TableTab) Title() string      { return t.ref.Name }
func (t *TableTab) Icon() *widget.Icon { return objIcon(t.ref.Type) }
func (t *TableTab) ConnID() string     { return t.connID }
func (t *TableTab) Focused(gtx C) bool {
	return t.where.Focused(gtx) || t.proj.Focused(gtx) || t.sortEd.Focused(gtx) || gtx.Focused(&t.limit) ||
		t.grid.Focused(gtx) || t.value.focused(gtx) || t.ddl.Focused(gtx)
}

func (t *TableTab) Dirty() string {
	if t.data != nil && t.data.pending() > 0 {
		return fmt.Sprintf("%d unsaved change(s) to %s.", t.data.pending(), t.ref.Name)
	}
	if t.openEdit() {
		return "An edited value of " + t.ref.Name + " isn't saved."
	}
	return ""
}

func (t *TableTab) StatusInfo() string {
	s := t.ref.String()
	if t.data != nil {
		s += fmt.Sprintf(" · %d row(s) loaded", len(t.data.rs.rows))
		if t.data.rs.more {
			s += "+"
		}
	}
	if t.count != "" {
		s += " · " + t.count + " total"
	}
	return s
}

func (t *TableTab) State() prefs.TabState {
	st := prefs.TabState{Kind: "table", ConnID: t.connID, Ref: t.ref, Filter: t.where.Text(), Projection: t.proj.Text(),
		SortText: t.sortEd.Text(), Limit: t.limit.Text(), SortField: t.sortField, SortDesc: t.sortDsc}
	// the other views read the data to analyze it: only on request
	if t.view == "structure" || t.view == "ddl" {
		st.View = t.view
	}
	return st
}

// dropSession closes the session, stopping what runs on it, and drops the
// results in flight.
func (t *TableTab) dropSession() {
	t.gen++
	s, cancel := t.sess, t.cancelRun
	t.sess, t.cancelRun = nil, nil
	if s != nil {
		go func() {
			s.Cancel() // on the server too
			if cancel != nil {
				cancel() // when it had not started yet
			}
			s.Close()
		}()
	} else if cancel != nil {
		cancel()
	}
	if t.data != nil {
		t.data.rs.detach()
	}
}

// errStopped replaces the rows of a load stopped by the user: the ones
// shown before don't match the filter and the sort any more.
var errStopped = errors.New("press F5 to load the rows")

// stop cancels the load in progress.
func (t *TableTab) stop() {
	if !t.running && !t.wantRun {
		return
	}
	t.dropSession()
	t.running, t.wantRun, t.loadErr = false, false, errStopped
	t.a.flash("Loading stopped", false)
}

func (t *TableTab) Disconnected() {
	t.dropSession()
	if t.running || t.wantRun {
		// don't reconnect by itself from Layout: Reload does. Rows loaded
		// before may not match the filter
		t.loadErr = errors.New("disconnected")
	}
	t.running, t.wantRun, t.count = false, false, ""
}

func (t *TableTab) Dispose() {
	t.disposed = true
	t.cell.stop()
	t.Disconnected()
}

func (t *TableTab) show(view string) {
	if view == "data" && !t.ref.Type.Relation() {
		view = "ddl"
	}
	t.view = view
}

// ensureInfo loads the table structure once.
func (t *TableTab) ensureInfo() {
	cs := t.cs()
	if t.infoErr != nil && cs.status == stReady && cs.gen != t.infoGen {
		// connected again since the failure: worth another try
		t.infoErr = nil
		if t.connErr {
			t.connErr, t.loadErr = false, nil
		}
	}
	// a failure is not retried by itself (this runs every frame): reload does
	if t.info != nil || t.infoErr != nil || t.loading || !t.ref.Type.Relation() {
		return
	}
	t.loading = true
	t.infoSeq++
	seq := t.infoSeq
	t.a.connectOr(t.connID, func(cs *connState) {
		if seq != t.infoSeq {
			return
		}
		cs.loadTable(t.ref, func(info *db.TableInfo, err error) {
			if seq != t.infoSeq {
				return // forgotten meanwhile
			}
			t.loading = false
			t.info, t.infoErr, t.infoGen = info, err, cs.gen
			if info != nil {
				t.fillStructure()
			}
			if t.wantRun {
				t.reload()
			}
		})
	}, func(err error) {
		if seq != t.infoSeq {
			return
		}
		t.loading, t.infoErr, t.infoGen = false, err, t.cs().gen
		if (t.data == nil || t.wantRun) && !t.running && t.loadErr == nil {
			t.loadErr, t.connErr = err, true // don't connect again for the rows
		}
		t.wantRun = false
	})
}

// forgetInfo drops the description and what is derived from it; the views
// load them again.
func (t *TableTab) forgetInfo() {
	ref := t.ref
	ref.Signature = "" // the key of the cache
	delete(t.cs().tables, ref)
	t.infoSeq++
	t.loading = false
	t.info, t.infoErr, t.connErr = nil, nil, false
	t.ddlState = 0
	t.ddlGen++
	t.statsV.loaded = false
}

// refreshAll is refresh reading the structure again too.
func (t *TableTab) refreshAll() {
	t.refresh(func() {
		t.forgetInfo()
		t.wantRun = t.ref.Type.Relation() // columns first: the query depends on them
	})
}

// filterBy narrows the filter with cond, or replaces it.
func (t *TableTab) filterBy(cond string, only bool) {
	f := cond
	if !only {
		f = t.cs().language().AndFilter(t.where.Text(), cond)
	}
	t.refresh(func() { t.where.SetText(oneLine(f)) })
}

// settled reports whether the rows on screen are the current ones: edits
// made while others load would be lost.
func (t *TableTab) settled() bool { return !t.running && !t.wantRun && t.loadErr == nil }

func (t *TableTab) editable(r, c int) bool { return t.cellBlocked(r, c) == "" }

// fetchMore loads the next rows. New rows added meanwhile come after them:
// the selection and the open editor follow theirs.
func (t *TableTab) fetchMore() {
	data, had := t.data, len(t.data.rs.rows)
	data.rs.fetchMore(t.a, t.a.prefs.Fetch(), false, func() {
		n := len(data.rs.rows) - had
		if t.data != data || len(data.inserted) == 0 || n == 0 {
			return
		}
		for _, r := range []*int{&t.grid.sel.r0, &t.grid.sel.r1, &t.grid.editR, &t.value.r} {
			if *r >= had {
				*r += n
			}
		}
		for i := range t.value.row.rows {
			if t.value.row.rows[i] >= had {
				t.value.row.rows[i] += n
			}
		}
		if _, ok := t.a.overlay.(*ContextMenu); ok && t.a.activeTab() == Tab(t) {
			t.a.overlay = nil // its entries hold the rows as they were
		}
	})
}

// readOnlyReason explains why the data can't be edited ("" = editable).
func (t *TableTab) readOnlyReason() string {
	caps := t.cs().caps()
	switch {
	case !t.ref.Type.Writable():
		return "views are read-only"
	case t.a.connReadOnly(t.connID):
		return "read-only connection"
	case !caps.Update && !caps.Insert:
		return "this database doesn't support editing"
	case t.info != nil && len(t.info.PrimaryKey) == 0:
		return "no primary key: rows can't be identified"
	}
	return ""
}

// withSession runs then with the tab's session (opened once, shared by
// concurrent callers); failed runs instead when that is impossible.
func (t *TableTab) withSession(then func(db.Session), failed func(error)) {
	a := t.a
	a.connectOr(t.connID, func(cs *connState) {
		if t.disposed {
			failed(errTabClosed)
			return
		}
		if t.sess != nil && t.sessGen == cs.gen {
			then(t.sess)
			return
		}
		t.sessWait = append(t.sessWait, sessWaiter{then, failed})
		if t.opening {
			return
		}
		t.opening = true
		conn, gen := cs.conn, cs.gen
		ro := a.connReadOnly(t.connID)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), db.ConnectTimeout)
			defer cancel()
			s, err := conn.Session(ctx)
			if err == nil && ro {
				if e := s.SetReadOnly(ctx, true); e != nil && !errors.Is(e, db.ErrNotSupported) {
					s.Close()
					s, err = nil, fmt.Errorf("read-only session: %w", e)
				}
			}
			a.post(func() {
				t.opening = false
				w := t.sessWait
				t.sessWait = nil
				if err == nil && (cs.gen != gen || t.disposed) {
					go s.Close()
					err = errTabClosed
				}
				if err != nil {
					for _, f := range w {
						f.fail(err)
					}
					return
				}
				t.sess, t.sessGen = s, gen
				for _, f := range w {
					f.ok(s)
				}
			})
		}()
	}, failed)
}

// refresh reloads the data after change (filter edits…), asking first
// when unsaved edits would be discarded.
func (t *TableTab) refresh(change func()) {
	if t.saving {
		t.a.flash("A save is running: reload when it ends", true)
		return
	}
	if !t.flushEdits() {
		return
	}
	do := func() {
		t.revert()
		t.loadErr, t.infoErr, t.connErr = nil, nil, false
		if change != nil {
			change()
		}
		t.reload()
	}
	if t.data == nil || t.data.pending() == 0 {
		do()
		return
	}
	c := newConfirm(t.a, "Discard changes?", fmt.Sprintf("Reloading discards %d unsaved change(s).", t.data.pending()), true, func(bool) { do() })
	c.okLabel = "Discard and reload"
	t.a.overlay = c
}

// reload runs the browse query, in place of the one running if any.
func (t *TableTab) reload() {
	if t.running {
		t.dropSession()
		t.running = false
	}
	a := t.a
	if _, doc := t.cs().docLanguage(); t.sortField != "" && t.info != nil && !doc {
		if _, ok := t.info.Column(t.sortField); !ok {
			t.sortField = "" // dropped or renamed
		}
	}
	// default order: the primary key (needs the table description), where
	// the language can sort browse results (not CQL)
	pkOrder := t.sortField == "" && t.ref.Type.Writable() && a.prefs.OrderByPrimaryKey() && t.cs().language().SortUnsupported() == ""
	// so does leaving the large values on the server
	dfl, canDefer := t.cs().language().(db.DeferredLanguage)
	canDefer = canDefer && t.ref.Type.Writable()
	if (pkOrder || canDefer || t.wantRun) && t.info == nil && t.infoErr == nil {
		t.runStart, t.wantRun = time.Now(), true
		t.ensureInfo() // calls reload again once it is loaded
		return
	}
	t.wantRun = false
	t.order = nil
	bq := db.BrowseQuery{Filter: t.where.Text()}
	dl, isDoc := t.cs().language().(db.DocumentLanguage)
	var typedSort []db.SortKey
	if isDoc {
		bq.Projection = t.proj.Text()
		if n := strings.TrimSpace(t.limit.Text()); n != "" {
			v, err := strconv.ParseInt(n, 10, 64)
			if err != nil || v < 0 {
				t.loadErr = fmt.Errorf("limit: %q is not a number", n)
				return
			}
			bq.Limit = v
		}
		ks, err := dl.ParseSort(t.sortEd.Text())
		if err != nil {
			t.loadErr = err
			return
		}
		typedSort = ks
	}
	if t.sortField != "" {
		t.order = []db.SortKey{{Field: t.sortField, Desc: t.sortDsc}}
	} else if len(typedSort) > 0 {
		t.order = typedSort
	} else if pkOrder && t.info != nil {
		for _, k := range t.info.PrimaryKey {
			t.order = append(t.order, db.SortKey{Field: k})
		}
	}
	t.running, t.loadErr, t.count = true, nil, ""
	t.runStart = time.Now()
	t.gen++
	gen := t.gen
	if err := t.checkWhere(strings.TrimSpace(t.where.Text())); err != nil {
		t.running, t.loadErr = false, err
		return
	}
	t.withSession(func(s db.Session) {
		if gen != t.gen {
			return // stopped or replaced while connecting
		}
		bq.Sort = t.order
		if t.info != nil {
			bq.Columns = t.info.Columns
		}
		q, err := t.cs().language().Browse(t.ref, bq)
		if err != nil {
			t.running, t.loadErr = false, err
			return
		}
		t.query = q
		var big *db.DeferredBrowse
		var cells *cellSource
		if canDefer && t.info != nil {
			if b, ok := dfl.BrowseDeferred(t.ref, bq, t.info.PrimaryKey); ok {
				big = b
				cells = &cellSource{conn: t.cs().conn, lang: dfl, ref: t.ref, info: t.info, readOnly: a.connReadOnly(t.connID)}
			}
		}
		fetch, info := a.prefs.Fetch(), t.info
		ctx, cancel := context.WithCancel(context.Background())
		prev := t.cancelRun
		t.cancelRun = cancel
		go func() {
			start := time.Now()
			rs := &resultSet{sql: q, sortCol: -1, affected: -1, started: start, isQuery: true}
			first := func(q string, wrap func(db.Result) (db.Result, error)) (res db.Result, err error) {
				res, err = s.Execute(ctx, q)
				if prev != nil {
					prev() // only now: Execute closed its cursor
					prev = nil
				}
				if err != nil {
					return nil, err
				}
				cur := res
				if wrap != nil {
					if res, err = wrap(cur); err != nil {
						cur.Close()
						return nil, err
					}
				}
				rs.cols = res.Columns()
				vectorKinds(rs.cols, info)
				if rs.rows, rs.more, err = res.Fetch(ctx, fetch); err != nil {
					cur.Close()
					return nil, err
				}
				return res, nil
			}
			var res db.Result
			var err error
			if big != nil {
				if res, err = first(big.SQL, big.Wrap); err == nil {
					cells.cols, rs.cells = rs.cols, cells
				}
			}
			if big == nil || err != nil && ctx.Err() == nil {
				// also when the other one failed: a type that can't be
				// measured, a column dropped since the description was read
				res, err = first(q, nil)
			}
			if err == nil {
				rs.docs = docsOf(res, len(rs.rows))
				rs.growColumns(res.Columns())
				if rs.more {
					rs.res = res
				} else {
					res.Close()
				}
			}
			rs.elapsed, rs.err = time.Since(start), err
			a.post(func() {
				if gen != t.gen {
					rs.closeCursor()
					return
				}
				t.running = false
				if err != nil {
					t.loadErr = err
					return
				}
				if t.data != nil {
					t.data.rs.closeCursor()
				}
				t.data = newTableData(rs)
				t.sortCol = slices.IndexFunc(rs.cols, func(c db.Column) bool { return t.sortField != "" && c.Name == t.sortField })
				t.docs.reset()
				t.grid.SetModel(t.data)
				t.grid.SortCol, t.grid.SortDesc = t.sortCol, t.sortDsc
				if t.sortCol < 0 && len(t.order) > 0 {
					t.grid.SortCol = t.pkSortCol() // the default key order shows on its column
				}
			})
		}()
	}, func(err error) {
		if gen == t.gen {
			t.running, t.loadErr = false, err
		}
	})
}

func (t *TableTab) sortBy(c int) {
	if t.data == nil || !t.flushEdits() {
		return
	}
	if t.data.pending() > 0 {
		t.a.flash("Save or revert the pending changes before sorting", true)
		return
	}
	if why := t.cs().language().SortUnsupported(); why != "" {
		t.a.flash(why, true)
		return
	}
	switch {
	case t.sortCol < 0 && c == t.pkSortCol():
		// already ascending by this key column (default order): descending
		t.sortCol, t.sortDsc = c, true
	case t.sortCol != c:
		t.sortCol, t.sortDsc = c, false
	case !t.sortDsc:
		t.sortDsc = true
	default:
		t.sortCol = -1
	}
	t.sortField = ""
	if t.sortCol >= 0 {
		t.sortField = t.data.rs.cols[t.sortCol].Name
	}
	t.reload() // builds the ORDER BY
}

// pkSortCol is the result column of a single-column primary key used as
// the default order (-1 otherwise).
func (t *TableTab) pkSortCol() int {
	if t.info == nil || len(t.info.PrimaryKey) != 1 || t.data == nil || !t.a.prefs.OrderByPrimaryKey() || t.cs().language().SortUnsupported() != "" {
		return -1
	}
	for i, c := range t.data.rs.cols {
		if c.Name == t.info.PrimaryKey[0] {
			return i
		}
	}
	return -1
}

// setText applies a grid edit (parsed for the column kind).
func (t *TableTab) setText(r, c int, s string, null bool) bool {
	err := t.setCell(r, c, s, null)
	switch {
	case err == nil:
		return true
	case t.cellBlocked(r, c) != "":
		t.a.flash("This cell can't be edited: "+err.Error(), true)
	case err == errNotLoaded:
		t.a.flash("Load the value before editing it", true)
	default:
		t.a.flash(t.data.rs.cols[c].Name+": "+err.Error()+" (Esc restores the value)", true)
	}
	return false
}

// openEdit reports whether a cell editor or the value panel holds a change
// not added to the pending ones yet.
func (t *TableTab) openEdit() bool { return t.grid.editChanged() || t.value.pendingEdit() }

// flushEdits adds the edits still open to the pending changes; false when
// one is not valid (it stays open, the reason is shown).
func (t *TableTab) flushEdits() bool { return t.grid.applyEdit() && t.value.flush() }

// revert drops every unsaved change, open editors included.
func (t *TableTab) revert() {
	t.grid.editing = false
	t.value.discard()
	if t.data != nil {
		t.data.revert()
	}
}

func (t *TableTab) addRow() {
	if t.data == nil || t.saving || !t.settled() || !t.cs().caps().Insert || t.readOnlyReason() == "views are read-only" || t.a.connReadOnly(t.connID) {
		t.a.flash("Rows can't be added here", true)
		return
	}
	if !t.flushEdits() {
		return
	}
	t.data.inserted = append(t.data.inserted, make(db.Row, len(t.data.rs.cols)))
	t.data.insSet = append(t.data.insSet, map[int]bool{})
	r := t.data.Rows() - 1
	t.grid.SelectCell(r, 0)
}

func (t *TableTab) deleteRows(rows []int) {
	// new rows are only dropped: no key needed
	saved := t.data != nil && slices.ContainsFunc(rows, func(r int) bool { return r < len(t.data.rs.rows) })
	if t.data == nil || t.saving || !t.settled() || saved && (t.readOnlyReason() != "" || !t.cs().caps().Delete) {
		why := t.readOnlyReason()
		if why == "" {
			why = "not now"
		}
		t.a.flash("Rows can't be deleted: "+why, true)
		return
	}
	if !t.flushEdits() {
		return
	}
	// inserted rows are simply dropped (from the last one)
	sort.Sort(sort.Reverse(sort.IntSlice(rows)))
	n := t.data.Rows()
	for k, r := range rows {
		if r < 0 || r >= n || k > 0 && rows[k-1] == r {
			continue
		}
		i, isBase := t.data.base(r)
		if !isBase {
			t.data.inserted = append(t.data.inserted[:i], t.data.inserted[i+1:]...)
			t.data.insSet = append(t.data.insSet[:i], t.data.insSet[i+1:]...)
			continue
		}
		t.data.deleted[i] = !t.data.deleted[i]
		if !t.data.deleted[i] {
			delete(t.data.deleted, i)
		}
	}
}

// review shows the generated SQL before applying it.
func (t *TableTab) review() {
	a := t.a
	if t.data == nil || !t.flushEdits() || t.data.pending() == 0 {
		return
	}
	if !a.allowMutation(t.connID, "Saving changes") {
		return
	}
	changes, err := t.data.changes(t.info)
	if err != nil {
		a.flash(err.Error(), true)
		return
	}
	lang := t.cs().language()
	var b strings.Builder
	for _, ch := range changes {
		b.WriteString(lang.Terminate(lang.RenderChange(t.ref, ch)) + "\n")
	}
	warn := t.cs().caps().EditNeedsWarning
	a.overlay = newSQLReview(a, t.connID, "Save changes to "+t.ref.Name, b.String(), warn, len(changes), func() { t.apply(changes) })
}

func (t *TableTab) apply(changes []db.Change) {
	a := t.a
	if t.saving {
		return
	}
	a.releaseCursors(t.connID)
	t.saving = true
	t.withSession(func(s db.Session) {
		cs := t.cs()
		conn, ref := cs.conn, t.ref
		desc := fmt.Sprintf("Saving %d change(s) to %s", len(changes), ref.Name)
		if t.data != nil {
			t.data.rs.interrupt("cursor closed by the save (reload to fetch more)")
		}
		a.flash(desc+"…", false)
		go func() {
			applied, err := db.Apply(context.Background(), s, conn, ref, changes)
			a.post(func() {
				t.saving = false
				delete(cs.tables, ref)
				if err != nil {
					if len(applied) > 0 && t.data != nil {
						// no transactions: what was applied must not be
						// applied again
						t.data.dropApplied(len(applied))
						a.flash(fmt.Sprintf("%d of %d change(s) saved to %s before an error", len(applied), len(changes), ref.Name), true)
						a.pushOverlay(newErrorDialog(a, "Changes partly saved", fmt.Sprintf("%s: %d of %d change(s) were applied before the error (reload to see them).\n\n%v",
							desc, len(applied), len(changes), err)))
						return
					}
					a.flash(fmt.Sprintf("%s failed: %v", desc, err), true)
					a.pushOverlay(newErrorDialog(a, "Changes not saved", fmt.Sprintf("%s failed.\n\n%v", desc, err)))
					return
				}
				a.flash(desc+" — done", false)
				if t.data != nil {
					t.data.revert()
				}
				t.running = false
				t.reload()
			})
		}()
	}, func(err error) {
		t.saving = false
		a.flash("Save: "+err.Error(), true)
		a.pushOverlay(newErrorDialog(a, "Changes not saved", err.Error()))
	})
}

func (t *TableTab) countRows() {
	a := t.a
	w := strings.TrimSpace(t.where.Text())
	if err := t.checkWhere(w); err != nil {
		a.flash(err.Error(), true)
		return
	}
	t.count = "counting…"
	gen := t.gen
	// on its own short-lived session: running it on the tab session would
	// close the open cursor of the browsed rows
	a.connectOr(t.connID, func(cs *connState) {
		conn := cs.conn
		q, err := cs.language().Count(t.ref, w)
		if err != nil {
			t.count = ""
			a.flash("Count: "+err.Error(), true)
			return
		}
		ro := a.connReadOnly(t.connID)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			var n string
			s, err := conn.Session(ctx)
			if err == nil {
				defer s.Close()
				if ro {
					if e := s.SetReadOnly(ctx, true); e != nil && !errors.Is(e, db.ErrNotSupported) {
						err = e
					}
				}
			}
			if err == nil {
				var res db.Result
				res, err = s.Execute(ctx, q)
				if err == nil {
					rows, _, ferr := res.Fetch(ctx, 1)
					res.Close()
					err = ferr
					if len(rows) == 1 && len(rows[0]) == 1 {
						n = db.FormatValue(rows[0][0], db.KindInt)
					}
				}
			}
			a.post(func() {
				if gen != t.gen {
					t.count = ""
					return
				}
				if err != nil {
					t.count = ""
					a.flash("Count: "+err.Error(), true)
					return
				}
				t.count = n
			})
		}()
	}, func(error) { t.count = "" })
}

// checkWhere validates the filter: one condition, nothing that changes
// data (it is pasted into the browse query, so "1=1; DELETE …" must not
// pass).
func (t *TableTab) checkWhere(w string) error {
	return t.cs().language().ValidateFilter(w)
}

// loadDDL fetches the object's DDL.
func (t *TableTab) loadDDL() {
	if t.ddlState != 0 {
		return
	}
	t.ddlState = 1
	t.ddlGen++
	gen := t.ddlGen
	a := t.a
	a.connectOr(t.connID, func(cs *connState) {
		conn, ref := cs.conn, t.ref
		t.ddl.setLanguage(conn.Language())
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), db.MetaTimeout)
			defer cancel()
			s, err := conn.Catalog().DDL(ctx, ref)
			a.post(func() {
				if gen != t.ddlGen {
					return // reloaded meanwhile
				}
				t.ddlState, t.ddlErr = 2, err
				if err == nil {
					t.ddl.SetText(s)
					t.ddl.SetCaretOffset(0)
				}
			})
		}()
	}, func(err error) {
		if gen == t.ddlGen {
			t.ddlState, t.ddlErr = 2, err
		}
	})
}

func (t *TableTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	a.escUsers = append(a.escUsers, t.grid.wantsEscape)
	views, labels := []string{"data", "structure", "ddl"}, []string{"Data", "Structure", "DDL"}
	if t.isDocCollection() {
		views, labels = append(views, "schema", "stats"), append(labels, "Schema", "Stats")
	}
	for i, v := range views {
		if t.viewBtns[i].Clicked(gtx) {
			t.show(v)
		}
	}
	if t.ref.Type.Relation() {
		t.ensureInfo()
	}
	switch t.view {
	case "data":
		if t.data == nil && !t.running && !t.wantRun && t.loadErr == nil {
			t.reload()
		}
	case "ddl":
		t.loadDDL()
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return iconText(gtx, th, objIcon(t.ref.Type), 13, pal.TextBright, t.ref.String())
						}),
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
						layout.Rigid(func(gtx C) D {
							if !t.ref.Type.Relation() {
								return D{}
							}
							sel := map[string]int{"data": 0, "structure": 1, "ddl": 2, "schema": 3, "stats": 4}[t.view]
							return segmented(gtx, th, t.viewBtns[:len(views)], labels, sel)
						}),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			switch t.view {
			case "structure":
				return t.layoutStructure(gtx)
			case "schema":
				return t.layoutSchema(gtx)
			case "stats":
				return t.layoutStats(gtx)
			case "ddl":
				return t.layoutDDL(gtx)
			}
			return t.layoutData(gtx)
		}),
	)
}

func (t *TableTab) layoutData(gtx C) D {
	a, th := t.a, t.a.th
	lang := t.cs().language()
	if lang != t.langSet {
		// highlighting and completion follow the connection's language
		t.langSet = lang
		for _, e := range []*CodeEditor{t.where, t.proj, t.sortEd} {
			e.setLanguage(lang)
		}
	}
	t.where.Hint = lang.FilterHint()
	_, isDoc := lang.(db.DocumentLanguage)
	for {
		ev, ok := t.limit.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			t.refresh(nil)
		}
	}
	if t.insDocBtn.Clicked(gtx) {
		t.insertDocument()
	}
	if t.editDocBtn.Clicked(gtx) {
		if r, ok := t.currentRow(); ok {
			t.editDocument(r)
		} else {
			a.flash("Select a document first", false)
		}
	}
	docs := isDoc && t.data != nil && t.data.rs.hasDocs()
	if t.refreshBtn.Clicked(gtx) {
		t.refreshAll()
	}
	if t.stopBtn.Clicked(gtx) {
		t.stop()
	}
	// quick loads show nothing: no flicker
	busy, elapsed := t.running || t.wantRun, gtx.Now.Sub(t.runStart)
	slow := busy && elapsed > 300*time.Millisecond
	if busy {
		gtx.Execute(op.InvalidateCmd{At: gtx.Now.Add(100 * time.Millisecond)})
	}
	progress := "Loading… " + fmtDur(elapsed.Round(100*time.Millisecond)) + "  (Esc to stop)"
	if t.clearWhere.Clicked(gtx) {
		t.refresh(func() { t.where.SetText("") })
	}
	if t.addBtn.Clicked(gtx) {
		t.addRow()
	}
	if t.delBtn.Clicked(gtx) {
		if s, ok := t.grid.Selection(); ok {
			var rows []int
			for r := s.r0; r <= s.r1; r++ {
				rows = append(rows, r)
			}
			t.deleteRows(rows)
		}
	}
	if t.saveBtn.Clicked(gtx) {
		t.review()
	}
	if t.revertBtn.Clicked(gtx) {
		t.revert()
	}
	if t.countBtn.Clicked(gtx) {
		t.countRows()
	}
	if t.exportBtn.Clicked(gtx) && t.data != nil {
		ref := t.ref
		a.overlay = newExportDialog(a, t.connID, t.data.rs, &ref)
	}
	if t.valueBtn.Clicked(gtx) {
		t.value.toggle()
	}
	pending := 0
	if t.data != nil {
		pending = t.data.pending()
	}
	if pending == 0 && t.openEdit() {
		pending = 1 // the value being edited: Save applies it first
	}
	ro := t.readOnlyReason()
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 8, Right: 8, Top: 6, Bottom: 6}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontMono, 12, pal.Keyword, lang.FilterLabel()+" ") }),
					layout.Flexed(1, func(gtx C) D { return queryField(gtx, t.where) }),
					layout.Rigid(func(gtx C) D {
						if t.where.Text() == "" {
							return D{}
						}
						return iconOnly(gtx, &t.clearWhere, icClear, 15)
					}),
					layout.Rigid(layout.Spacer{Width: 6}.Layout),
					layout.Rigid(func(gtx C) D {
						if slow {
							return iconOnly(gtx, &t.stopBtn, icStop, 17)
						}
						return iconOnly(gtx, &t.refreshBtn, icRefresh, 17)
					}),
					layout.Rigid(func(gtx C) D { return layout.Inset{Left: 6, Right: 6}.Layout(gtx, vsep) }),
					layout.Rigid(func(gtx C) D {
						if ro != "" {
							return lbl(gtx, th, fontSans, 11.5, pal.TextDim, "read-only: "+ro)
						}
						return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.addBtn, icRowAdd, "Row", pal.Text, colorNRGBA{}) }),
							layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delBtn, icRowDel, "Delete", pal.Text, colorNRGBA{}) }),
						)
					}),
					layout.Rigid(func(gtx C) D {
						if pending == 0 {
							return D{}
						}
						return layout.Inset{Left: 6}.Layout(gtx, func(gtx C) D {
							return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.revertBtn, icUndo, "Revert", pal.Text, pal.Hover) }),
								layout.Rigid(layout.Spacer{Width: 4}.Layout),
								layout.Rigid(func(gtx C) D {
									return pillButton(gtx, th, &t.saveBtn, icSave, fmt.Sprintf("Save %d change(s)…", pending), pal.OnAccent, pal.Accent)
								}),
							)
						})
					}),
					layout.Rigid(func(gtx C) D { return layout.Inset{Left: 6, Right: 6}.Layout(gtx, vsep) }),
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.countBtn, nil, "Count", pal.TextDim, colorNRGBA{}) }),
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.exportBtn, icExport, "", pal.TextDim, colorNRGBA{}) }),
					layout.Rigid(func(gtx C) D {
						b := colorNRGBA{}
						if t.value.open {
							b = pal.Selected
						}
						return pillButton(gtx, th, &t.valueBtn, icDescribe, "", pal.TextDim, b)
					}),
				)
			})
		}),
		layout.Rigid(func(gtx C) D {
			if !isDoc {
				return D{}
			}
			return layout.Inset{Left: 8, Right: 8, Bottom: 6}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontMono, 12, pal.Keyword, "Project ") }),
					layout.Flexed(1, func(gtx C) D { return queryField(gtx, t.proj) }),
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontMono, 12, pal.Keyword, "  Sort ") }),
					layout.Flexed(0.7, func(gtx C) D { return queryField(gtx, t.sortEd) }),
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontMono, 12, pal.Keyword, "  Limit ") }),
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(80), gtx.Dp(80)
						return textField(gtx, th, &t.limit, "none", true)
					}),
					layout.Rigid(func(gtx C) D { return layout.Inset{Left: 8, Right: 8}.Layout(gtx, vsep) }),
					layout.Rigid(func(gtx C) D {
						for i := range t.modeBtns {
							if t.modeBtns[i].Clicked(gtx) {
								t.mode = i
							}
						}
						return segmented(gtx, th, t.modeBtns[:], viewNames[:], t.mode)
					}),
					layout.Rigid(func(gtx C) D { return layout.Inset{Left: 8}.Layout(gtx, t.dataTools) }),
					layout.Rigid(func(gtx C) D {
						if t.readOnlyReason() != "" {
							return D{}
						}
						return layout.Inset{Left: 8}.Layout(gtx, func(gtx C) D {
							return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.insDocBtn, icAdd, "Insert…", pal.Text, colorNRGBA{}) }),
								layout.Rigid(func(gtx C) D {
									return pillButton(gtx, th, &t.editDocBtn, icEdit, "Edit document…", pal.Text, colorNRGBA{})
								}),
							)
						})
					}),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			switch {
			case t.loadErr == errStopped:
				return inset(16).Layout(gtx, func(gtx C) D {
					return iconText(gtx, th, icStop, 13, pal.Warn, "Loading stopped: "+errStopped.Error())
				})
			case t.loadErr != nil:
				return inset(16).Layout(gtx, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return iconText(gtx, th, icError, 13, pal.Err, "Query failed") }),
						layout.Rigid(layout.Spacer{Height: 6}.Layout),
						layout.Rigid(func(gtx C) D {
							return a.selText(gtx, "tblerr/"+t.ref.String(), fontMono, 12, pal.TextBright, db.AsError(t.loadErr).Error(), 0)
						}),
					)
				})
			case t.data == nil:
				return layout.Center.Layout(gtx, func(gtx C) D {
					if !slow {
						return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading…")
					}
					return lbl(gtx, th, fontSans, 12.5, pal.Text, progress)
				})
			case docs && t.mode != viewTable:
				return t.docs.Layout(gtx, t.data.rs, lang, t.mode)
			}
			return t.value.layoutWith(gtx, t.grid, func(r, c int) (any, db.Column, bool) {
				if r >= 0 && r < t.data.Rows() && c >= 0 && c < len(t.data.rs.cols) {
					return t.data.Value(r, c), t.data.rs.cols[c], true
				}
				return nil, db.Column{}, false
			}, t.setText)
		}),
		layout.Rigid(func(gtx C) D {
			if t.data == nil {
				return D{}
			}
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 10, Top: 3, Bottom: 3}.Layout(gtx, func(gtx C) D {
					if slow {
						return lbl(gtx, th, fontMono, 11, pal.Warn, progress)
					}
					return lbl(gtx, th, fontMono, 11, pal.TextDim, t.query+"   ·   "+t.data.rs.summary())
				})
			})
		}),
	)
}

func (t *TableTab) gridMenu(at image.Point) {
	a := t.a
	if t.data == nil {
		return
	}
	sel, ok := t.grid.Selection()
	if !ok {
		return
	}
	items := copyMenuItems(a, t.grid, t.data.rs.cols, t.data.Value, t.cs().language(), t.ref)
	items = append(items, &menuItem{sep: true})
	if t.editable(sel.r1, sel.c1) {
		items = append(items,
			&menuItem{icon: icEdit, label: "Edit cell", hint: "F2", action: func() { t.value.show() }},
		)
		items = append(items, t.valueItems(rowsOf(sel), sel.c0, sel.c1)...)
		items = append(items, &menuItem{icon: icPaste, label: "Paste", hint: shortcutLabel("V"), action: func() { t.grid.requestPaste(false) }})
	}
	items = append(items, &menuItem{icon: icDescribe, label: "Show row", hint: "Space", action: func() { t.value.showRow() }})
	if t.readOnlyReason() == "" {
		items = append(items,
			&menuItem{icon: icRowAdd, label: "Add row", action: t.addRow},
			&menuItem{icon: icPaste, label: "Paste as new rows", hint: shortcutLabel("Shift V"), action: func() { t.grid.requestPaste(true) }},
			&menuItem{icon: icCopyText, label: "Duplicate selected rows", hint: shortcutLabel("D"), action: func() { t.duplicateRows(rowsOf(sel)) }},
			&menuItem{icon: icRowDel, label: "Delete selected rows", hint: "Del", danger: true, action: func() {
				var rows []int
				for r := sel.r0; r <= sel.r1; r++ {
					rows = append(rows, r)
				}
				t.deleteRows(rows)
			}},
		)
	}
	if links := t.linkItems(sel.r1, sel.c1); len(links) > 0 {
		items = append(append(items, &menuItem{sep: true}), links...)
	}
	col, v := t.data.rs.cols[sel.c1], t.data.Value(sel.r1, sel.c1)
	if isDeferred(v) || isSpecial(v) {
		a.overlay = &ContextMenu{app: a, at: at, items: items, sel: -1}
		return
	}
	cond := t.cs().language().EqualsFilter(col.Name, v, col.Kind)
	if _, doc := t.docLang(); !doc && strings.ContainsAny(cond, "\r\n") {
		// the filter is one line: the value would change
		a.overlay = &ContextMenu{app: a, at: at, items: items, sel: -1}
		return
	}
	items = append(items, &menuItem{icon: icFilter, label: "Filter by this value", action: func() { t.filterBy(cond, false) }})
	if strings.TrimSpace(t.where.Text()) != "" {
		items = append(items, &menuItem{icon: icFilter, label: "Filter by this value only", action: func() { t.filterBy(cond, true) }})
	}
	a.overlay = &ContextMenu{app: a, at: at, items: items, sel: -1}
}

// fillStructure prepares the structure grids.
func (t *TableTab) fillStructure() {
	info := t.info
	var cols [][]any
	for _, c := range info.Columns {
		pk := ""
		if c.PrimaryKeyNo > 0 {
			pk = "PK " + itoa(c.PrimaryKeyNo)
		}
		null := "NOT NULL"
		if c.Nullable {
			null = ""
		}
		def := c.Default
		if c.Generated != "" {
			def = "generated: " + c.Generated
			if c.Virtual {
				def += " (virtual)"
			}
		}
		if c.AutoIncr && def == "" {
			def = "auto increment"
		}
		cols = append(cols, []any{c.Name, c.Type, null, def, pk, c.Comment})
	}
	t.structGrids[0].SetModel(&sliceModel{cols: textCols("Column", "Type", "Null", "Default", "Key", "Comment"), rows: cols})
	var idx [][]any
	for _, ix := range info.Indexes {
		kind := ""
		switch {
		case ix.Primary:
			kind = "PRIMARY"
		case ix.Unique:
			kind = "UNIQUE"
		}
		idx = append(idx, []any{ix.Name, strings.Join(ix.Columns, ", "), kind, ix.Method, ix.Where})
	}
	t.structGrids[1].SetModel(&sliceModel{cols: textCols("Index", "Columns", "Kind", "Method", "Where"), rows: idx})
	var fks [][]any
	for _, fk := range info.ForeignKeys {
		fks = append(fks, []any{fk.Name, strings.Join(fk.Columns, ", "), fk.RefTable.String(), strings.Join(fk.RefColumns, ", "), fk.OnUpdate, fk.OnDelete})
	}
	t.structGrids[2].SetModel(&sliceModel{cols: textCols("Foreign key", "Columns", "References", "Columns", "On update", "On delete"), rows: fks})
	var cons [][]any
	for _, c := range info.Constraints {
		cons = append(cons, []any{c.Name, c.Type, strings.Join(c.Columns, ", "), c.Definition})
	}
	t.structGrids[3].SetModel(&sliceModel{cols: textCols("Constraint", "Type", "Columns", "Definition"), rows: cons})
	var trg [][]any
	for _, tr := range info.Triggers {
		trg = append(trg, []any{tr.Name, tr.Timing, tr.Events, oneLineSQL(tr.Definition)})
	}
	t.structGrids[4].SetModel(&sliceModel{cols: textCols("Trigger", "Timing", "Events", "Definition"), rows: trg})
	var props [][]any
	if info.Comment != "" {
		props = append(props, []any{"Comment", info.Comment})
	}
	if info.RowEstimate >= 0 {
		props = append(props, []any{"Estimated rows", itoa(int(info.RowEstimate))})
	}
	for _, kv := range info.Extra {
		props = append(props, []any{kv[0], kv[1]})
	}
	t.structGrids[5].SetModel(&sliceModel{cols: textCols("Property", "Value"), rows: props})
}

func oneLineSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (t *TableTab) layoutStructure(gtx C) D {
	th := t.a.th
	if t.structReload.Clicked(gtx) {
		t.refreshAll()
	}
	reload := func(gtx C) D {
		return pillButton(gtx, th, &t.structReload, icRefresh, "Reload", pal.Text, colorNRGBA{})
	}
	if t.info == nil {
		return layout.Center.Layout(gtx, func(gtx C) D {
			if t.infoErr != nil {
				return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.Err, t.infoErr.Error()) }),
					layout.Rigid(layout.Spacer{Height: 8}.Layout),
					layout.Rigid(reload),
				)
			}
			return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading structure…")
		})
	}
	labels := []string{
		fmt.Sprintf("Columns (%d)", len(t.info.Columns)),
		fmt.Sprintf("Indexes (%d)", len(t.info.Indexes)),
		fmt.Sprintf("Foreign keys (%d)", len(t.info.ForeignKeys)),
		fmt.Sprintf("Constraints (%d)", len(t.info.Constraints)),
		fmt.Sprintf("Triggers (%d)", len(t.info.Triggers)),
		"Properties",
	}
	for i := range t.structBtns {
		if t.structBtns[i].Clicked(gtx) {
			t.structTab = i
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 8, Right: 8, Top: 6, Bottom: 6}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return segmented(gtx, th, t.structBtns[:], labels, t.structTab) }),
					layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
					layout.Rigid(t.structureTools),
					layout.Rigid(reload),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, t.structGrids[t.structTab].Layout),
	)
}

func (t *TableTab) layoutDDL(gtx C) D {
	a, th := t.a, t.a.th
	if t.copyDDLBtn.Clicked(gtx) {
		a.copyLater(t.ddl.Text())
	}
	if t.consoleBtn.Clicked(gtx) {
		a.newConsole(t.connID, t.ref.Schema, t.ddl.Text())
	}
	if t.refreshDDL.Clicked(gtx) {
		t.ddlState = 0
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 8, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.copyDDLBtn, icCopyText, "Copy", pal.Text, colorNRGBA{}) }),
					layout.Rigid(func(gtx C) D {
						return pillButton(gtx, th, &t.consoleBtn, icConsole, "Open in console", pal.Text, colorNRGBA{})
					}),
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.refreshDDL, icRefresh, "Reload", pal.Text, colorNRGBA{}) }),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			switch {
			case t.ddlState < 2:
				return layout.Center.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading DDL…") })
			case t.ddlErr != nil:
				return inset(16).Layout(gtx, func(gtx C) D {
					return a.selText(gtx, "ddlerr/"+t.ref.String(), fontSans, 12.5, pal.Err, t.ddlErr.Error(), 0)
				})
			}
			return t.ddl.Layout(gtx)
		}),
	)
}

// allowMutation applies the read-only policy of a connection.
func (a *App) allowMutation(connID, what string) bool {
	if a.connReadOnly(connID) {
		a.flash(what+" blocked: "+a.connState(connID).name()+" is read-only", true)
		return false
	}
	return true
}
