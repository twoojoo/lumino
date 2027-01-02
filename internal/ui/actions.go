package ui

import (
	"context"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gioui.org/io/clipboard"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/desktop"
	"github.com/twoojoo/lumino/internal/history"
	"github.com/twoojoo/lumino/internal/prefs"
	"github.com/twoojoo/lumino/internal/secrets"
)

func opInvalidateIn(gtx C, d time.Duration) op.InvalidateCmd {
	return op.InvalidateCmd{At: gtx.Now.Add(d)}
}

// shortPath abbreviates the home directory.
func shortPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + p[len(home):]
	}
	return p
}

// pasteInto pastes the clipboard into an editor (next frame).
func (a *App) pasteInto(ed *CodeEditor) {
	a.pendingPaste = ed
	a.invalidate()
}

func (a *App) duplicateConn(id string) {
	c, ok := a.prefs.Conn(id)
	if !ok {
		return
	}
	n := *c
	n.ID = newID()
	n.Name = c.Name + " (copy)"
	if c.SSH != nil {
		s := *c.SSH
		n.SSH = &s
	}
	a.prefs.PutConn(n)
	a.savePrefs()
	a.await(func() {
		if pw, ok := secrets.Get(id, secrets.Password); ok {
			_ = secrets.Set(n.ID, secrets.Password, pw, n.SavePassword)
		}
		if s, ok := secrets.Get(id, secrets.SSH); ok {
			_ = secrets.Set(n.ID, secrets.SSH, s, n.SavePassword)
		}
	}, func() {
		if _, ok := a.prefs.Conn(n.ID); ok {
			a.openConnDialog(n.ID)
		}
	})
}

func (a *App) deleteConn(id string) {
	c, ok := a.prefs.Conn(id)
	if !ok {
		return
	}
	name := c.Name
	cf := newConfirm(a, "Delete connection", fmt.Sprintf("Delete the connection %q, its saved password, saved queries and history?\nThe database itself is not touched.", name), true, func(bool) {
		for i := len(a.tabs) - 1; i >= 0; i-- {
			if a.tabs[i].ConnID() == id {
				a.removeTab(a.tabs[i])
			}
		}
		a.disconnect(id)
		delete(a.conns, id)
		a.await(func() { secrets.DeleteAll(id) }, func() {})
		_ = history.Clear(id)
		a.prefs.RemoveConn(id)
		a.savePrefs()
		a.flash("Deleted "+name, false)
	})
	cf.okLabel = "Delete"
	a.overlay = cf
}

// dropObject drops (or truncates) an object after a policy-aware confirmation.
func (a *App) dropObject(connID string, ref db.ObjectRef, truncate bool) {
	if !a.allowMutation(connID, "Drop") {
		return
	}
	cs := a.connState(connID)
	if cs.conn == nil {
		return
	}
	stmt, verb, ok := cs.language().DropStatement(ref, truncate)
	if !ok {
		a.flash("This object can't be dropped from here", true)
		return
	}
	title := verb + " " + string(ref.Type)
	if truncate {
		title = verb + " of " + string(ref.Type)
	}
	c := newConfirm(a, title, "This runs:\n\n"+stmt+"\n\nIt can't be undone.", true, func(bool) {
		a.releaseCursors(connID)
		conn := cs.conn
		if conn == nil {
			a.flash("Not connected", true)
			return
		}
		a.do(verb+" "+ref.Name, func() error {
			s, err := conn.Session(context.Background())
			if err != nil {
				return err
			}
			defer s.Close()
			res, err := s.Execute(context.Background(), stmt)
			if err == nil {
				res.Close()
			}
			return err
		}, func() {
			cs.refreshSchema(keyOf(ref))
			if !truncate {
				for i := len(a.tabs) - 1; i >= 0; i-- {
					if a.tabs[i].ConnID() == connID && showsObject(a.tabs[i], ref) {
						a.removeTab(a.tabs[i])
					}
				}
			}
		})
	})
	c.typeName = ref.Name // always typed: dropping is irreversible
	if a.connProtected(connID) {
		c.prodCtx = cs.name()
	}
	c.okLabel = verb
	a.overlay = c
}

// showsObject reports whether a tab of the same connection is the view of
// an object.
func showsObject(t Tab, ref db.ObjectRef) bool {
	switch t := t.(type) {
	case *TableTab:
		return t.ref == ref
	case *LogTab:
		return ref.Type == db.ObjStream && t.log == ref.Name
	case *KeysTab:
		return ref.Type == db.ObjBucket && t.schema == ref.Name
	case *SpaceTab:
		return ref.Type == db.ObjBucket && t.schema == ref.Name
	case *BlobsTab:
		return ref.Type == db.ObjBlobStore && t.store == ref.Name
	}
	return false
}

// generateDML opens a console with INSERT/UPDATE/DELETE templates.
func (a *App) generateDML(connID string, ref db.ObjectRef) {
	cs := a.connState(connID)
	cs.loadTable(ref, func(info *db.TableInfo, err error) {
		if err != nil {
			a.flash(err.Error(), true)
			return
		}
		b := cs.language().Templates(ref, info)
		a.newConsoleIn(connID, ref.Catalog, ref.Schema, b)
	})
}

// ---- SQL review (grid edits) ----

// SQLReview shows generated statements before applying them.
type SQLReview struct {
	app        *App
	connID     string
	title      string
	warn       string
	n          int
	ed         *CodeEditor
	apply      func()
	onCancel   func() // nil = nothing
	done       bool
	typed      widget.Editor
	ok, cancel widget.Clickable
	d          dialog
}

// cancelled implements canceler.
func (r *SQLReview) cancelled() {
	if f := r.onCancel; f != nil {
		r.onCancel = nil
		f()
	}
}

func newSQLReview(a *App, connID, title, sql, warn string, n int, apply func()) *SQLReview {
	r := &SQLReview{app: a, connID: connID, title: title, warn: warn, n: n, apply: apply}
	r.ed = newCodeEditor(a, sql)
	r.ed.ReadOnly = true
	if cs := a.connState(connID); cs.conn != nil {
		r.ed.setLanguage(cs.language())
	}
	r.ed.SetCaretOffset(0)
	r.typed.SingleLine = true
	return r
}

func (r *SQLReview) Done() bool { return r.done }

func (r *SQLReview) Layout(gtx C) D {
	a, th := r.app, r.app.th
	protected := a.connProtected(r.connID)
	name := a.connState(r.connID).name()
	armed := !protected || strings.TrimSpace(r.typed.Text()) == name
	if r.cancel.Clicked(gtx) || r.d.close.Clicked(gtx) {
		r.done = true
		r.cancelled()
	}
	if r.ok.Clicked(gtx) && armed {
		r.done = true
		r.apply()
	}
	return r.d.layout(gtx, th, 860, icSave, r.title, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return lbl(gtx, th, fontSans, 12.5, pal.Text, fmt.Sprintf("%d statement(s), applied in one transaction where supported:", r.n))
			}),
			layout.Rigid(layout.Spacer{Height: 8}.Layout),
			layout.Rigid(func(gtx C) D {
				h := min(gtx.Dp(360), max(gtx.Dp(120), r.ed.buf.lineCount()*gtx.Dp(21)+gtx.Dp(30)))
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, h))
				return rborder(gtx, pal.Border, pal.CodeBg, 6, func(gtx C) D { return inset(1).Layout(gtx, r.ed.Layout) })
			}),
			layout.Rigid(func(gtx C) D {
				if r.warn == "" {
					return D{}
				}
				return layout.Inset{Top: 10}.Layout(gtx, func(gtx C) D {
					l := material.Body2(th, "⚠ "+r.warn)
					l.Color, l.TextSize = pal.Warn, 12
					return l.Layout(gtx)
				})
			}),
			layout.Rigid(func(gtx C) D {
				if !protected {
					return D{}
				}
				return layout.Inset{Top: 12}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return iconText(gtx, th, icWarning, 12, pal.Err, "Protected connection: type "+name+" to confirm")
						}),
						layout.Rigid(layout.Spacer{Height: 6}.Layout),
						layout.Rigid(func(gtx C) D { return textField(gtx, th, &r.typed, name, true) }),
					)
				})
			}),
		)
	}, footerButtons(nil,
		func(gtx C) D { return pillButton(gtx, th, &r.cancel, nil, "Cancel", pal.Text, pal.Hover) },
		func(gtx C) D {
			c := pal.Accent
			if !armed {
				c = pal.Border
			}
			return button(gtx, th, &r.ok, "Apply", c)
		},
	))
}

// ---- errors ----

// ErrorDialog shows a whole error message, to read and copy.
type ErrorDialog struct {
	app         *App
	title, text string
	copy, close widget.Clickable
	done        bool
	d           dialog
}

func newErrorDialog(a *App, title, text string) *ErrorDialog {
	return &ErrorDialog{app: a, title: title, text: text}
}

func (e *ErrorDialog) Done() bool { return e.done }

func (e *ErrorDialog) Layout(gtx C) D {
	a, th := e.app, e.app.th
	if e.close.Clicked(gtx) || e.d.close.Clicked(gtx) {
		e.done = true
	}
	if e.copy.Clicked(gtx) {
		a.copyLater(e.text)
	}
	return e.d.layout(gtx, th, 640, icError, e.title, func(gtx C) D {
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		return layout.Inset{Top: 12, Bottom: 12}.Layout(gtx, func(gtx C) D {
			return a.selText(gtx, "errdialog", fontMono, 12, pal.TextBright, e.text, 0)
		})
	}, footerButtons(nil,
		func(gtx C) D { return pillButton(gtx, th, &e.copy, icCopyText, "Copy", pal.Text, pal.Hover) },
		func(gtx C) D { return button(gtx, th, &e.close, "Close", pal.Accent) },
	))
}

// ---- history / saved queries ----

func (a *App) openHistory(connID string) {
	entries, err := history.Load(connID)
	if err != nil {
		a.flash("History: "+err.Error(), true)
		return
	}
	if len(entries) == 0 {
		a.flash("No history yet for "+a.connState(connID).name(), false)
		return
	}
	items := make([]string, len(entries))
	for i, e := range entries {
		sql := strings.Join(strings.Fields(e.SQL), " ")
		if len(sql) > 140 {
			sql = sql[:140] + "…"
		}
		info := e.At.Format("Jan 2 15:04") + " · " + fmtDur(time.Duration(e.Millis)*time.Millisecond)
		if e.Error != "" {
			info += " · error"
		} else if e.Rows >= 0 {
			info += " · " + itoa(int(e.Rows)) + " rows"
		}
		items[i] = sql + "  ·  " + info
	}
	p := newPicker(a, "History of "+a.connState(connID).name()+" (Enter opens the statement in the console)", items, false, nil)
	p.onPickIndex = func(i int) { a.insertInConsole(connID, entries[i].SQL, entries[i].Schema) }
	p.icon = icHistory
	a.overlay = p
}

// insertInConsole appends SQL to the active console of the connection
// (or opens a new one).
func (a *App) insertInConsole(connID, sql, schema string) {
	if t, ok := a.activeTab().(*ConsoleTab); ok && t.connID == connID {
		ed := t.ed
		end := ed.buf.end()
		ed.caret, ed.anchor = end, end
		prefix := ""
		if strings.TrimSpace(ed.Text()) != "" {
			prefix = "\n\n"
		}
		ed.Insert(prefix + t.ed.lang.Terminate(sql))
		return
	}
	a.newConsole(connID, schema, a.connState(connID).language().Terminate(sql)+"\n")
}

// SaveQueryDialog names a saved query.
type SaveQueryDialog struct {
	app     *App
	connID  string
	sql     string
	name    widget.Editor
	anyConn bool
	anyBtn  widget.Clickable
	ok      widget.Clickable
	cancel  widget.Clickable
	done    bool
	focused bool
	d       dialog
	// close-tab flow: after saving / when dismissed
	onSaved, onCancel func()
}

func (a *App) saveQueryDialog(connID, sql string) {
	a.saveQueryDialogThen(connID, sql, "", nil, nil)
}

// saveQueryDialogThen asks a name for sql (prefilled with name); saved
// runs after saving, cancelled when the dialog is dismissed.
func (a *App) saveQueryDialogThen(connID, sql, name string, saved, cancelled func()) {
	if strings.TrimSpace(sql) == "" {
		a.flash("Nothing to save", false)
		return
	}
	d := &SaveQueryDialog{app: a, connID: connID, sql: sql, onSaved: saved, onCancel: cancelled}
	d.name.SingleLine, d.name.Submit = true, true
	d.name.SetText(name)
	d.name.SetCaret(len(name), 0)
	a.overlay = d
}

func (d *SaveQueryDialog) Done() bool { return d.done }

// cancelled implements canceler (Esc, click outside).
func (d *SaveQueryDialog) cancelled() {
	if f := d.onCancel; f != nil {
		d.onCancel = nil
		f()
	}
}

func (d *SaveQueryDialog) save() {
	name := strings.TrimSpace(d.name.Text())
	if name == "" {
		return
	}
	q := prefs.SavedQuery{Name: name, ConnID: d.connID, SQL: d.sql}
	if d.anyConn {
		q.ConnID = ""
	}
	if old, ok := d.app.prefs.SavedQuery(q); ok && old.SQL != q.SQL {
		c := newConfirm(d.app, "Replace the saved query?", "A query named "+name+" is already saved, with a different text. Replacing it can't be undone.", true,
			func(bool) { d.store(q) })
		c.okLabel = "Replace"
		c.onCancel = func() { // back to the name
			d.focused = false
			d.app.overlay = d
		}
		d.app.overlay = c
		return
	}
	d.store(q)
}

func (d *SaveQueryDialog) store(q prefs.SavedQuery) {
	d.app.prefs.SaveQuery(q)
	d.app.savePrefs()
	d.app.flash("Saved query "+q.Name, false)
	d.done = true
	d.onCancel = nil
	if d.onSaved != nil {
		d.onSaved()
	}
}

func (d *SaveQueryDialog) Layout(gtx C) D {
	th := d.app.th
	if !d.focused {
		d.focused = true
		gtx.Execute(key.FocusCmd{Tag: &d.name})
	}
	for {
		ev, ok := d.name.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			d.save()
		}
	}
	if d.ok.Clicked(gtx) {
		d.save()
	}
	if d.cancel.Clicked(gtx) || d.d.close.Clicked(gtx) {
		d.done = true
		d.cancelled()
	}
	if d.anyBtn.Clicked(gtx) {
		d.anyConn = !d.anyConn
	}
	return d.d.layout(gtx, th, 460, icBookmark, "Save query", func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, "Name", 70, func(gtx C) D { return textField(gtx, th, &d.name, "monthly report", false) })
			}),
			layout.Rigid(func(gtx C) D { return toggle(gtx, th, &d.anyBtn, "Available on every connection", d.anyConn) }),
		)
	}, footerButtons(nil,
		func(gtx C) D { return pillButton(gtx, th, &d.cancel, nil, "Cancel", pal.Text, pal.Hover) },
		func(gtx C) D { return button(gtx, th, &d.ok, "Save", pal.Accent) },
	))
}

// openSavedQueries lists saved queries of the current connection.
func (a *App) openSavedQueries() {
	id := a.currentConn()
	qs := a.prefs.QueriesFor(id)
	if len(qs) == 0 {
		a.flash("No saved queries (save one from a console toolbar)", false)
		return
	}
	items := make([]string, len(qs))
	for i, q := range qs {
		items[i] = q.Name + "  ·  " + strings.Join(strings.Fields(q.SQL), " ")
	}
	p := newPicker(a, "Saved queries", items, false, nil)
	p.onPickIndex = func(i int) {
		if id == "" {
			a.flash("Select a connection first", true)
			return
		}
		a.insertInConsole(id, qs[i].SQL, "")
	}
	p.icon = icBookmark
	a.overlay = p
}

// ---- command palette ----

type paletteCmd struct {
	label string
	icon  *widget.Icon
	run   func()
}

func (a *App) openPalette() {
	var cmds []paletteCmd
	add := func(ic *widget.Icon, label string, f func()) { cmds = append(cmds, paletteCmd{label, ic, f}) }
	cur := a.currentConn()
	if cur != "" {
		add(icConsole, "New console  ·  "+a.connState(cur).name(), func() {
			catalog, schema := a.currentPlace()
			a.newConsoleIn(cur, catalog, schema, "")
		})
		add(icHistory, "Query history  ·  "+a.connState(cur).name(), func() { a.openHistory(cur) })
	}
	add(icBookmark, "Saved queries", a.openSavedQueries)
	add(icAdd, "New connection…", func() { a.openConnDialog("") })
	for _, c := range a.prefs.Connections {
		id := c.ID
		add(icDatabase, "Connect  ·  "+c.Name, func() {
			a.sidebar.expand(connKey(id), true)
			a.connect(id, func(cs *connState) { a.newConsole(id, cs.defaultSchema(""), "") })
		})
	}
	// cached objects of connected databases: quick open
	var objs []paletteCmd
	for _, c := range a.prefs.Connections {
		cs, ok := a.conns[c.ID]
		if !ok || cs.status != stReady {
			continue
		}
		id := c.ID
		if cs.opensSchemas() {
			for _, sc := range cs.schemas[""] {
				if sc.Extra != "" || sc.Current {
					add(icKey, "Browse keys  ·  "+sc.Name+" · "+c.Name, func() { a.openKeys(id, sc.Name, "") })
				}
			}
			for _, it := range a.keySpaceMenu(id, cs.defaultSchema(""), false) {
				add(it.icon, it.label+"  ·  "+c.Name, it.action)
			}
		} else if cs.monitor() != nil {
			add(icCluster, "Server activity  ·  "+c.Name, func() { a.openMonitor(id) })
		}
		for _, it := range a.brokerMenu(id) {
			add(it.icon, it.label+"  ·  "+c.Name, it.action)
		}
		for k, list := range cs.objects {
			for _, o := range list {
				ref := o.Ref
				label := ref.Name + "  ·  " + strings.TrimPrefix(k.catalog+"."+k.schema, ".") + " · " + string(ref.Type) + " · " + c.Name
				view := "data"
				if !ref.Type.Relation() && !ownView(ref.Type) {
					view = "ddl"
				}
				objs = append(objs, paletteCmd{label, objIcon(ref.Type), func() { a.openObject(id, ref, view) }})
			}
		}
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].label < objs[j].label })
	cmds = append(cmds, objs...)
	for _, t := range Themes {
		id := t.ID
		add(icSun, "Theme  ·  "+t.Name, func() { a.setThemeName(id) })
	}
	add(icSettings, "Preferences", func() { a.overlay = newPrefsPanel(a) })
	add(icZoomIn, "Zoom in", func() { a.zoom(1) })
	add(icZoomOut, "Zoom out", func() { a.zoom(-1) })
	add(icSearch, "Reset zoom", func() { a.zoom(0) })
	add(icAI, "Assistant", func() { a.ai.open = !a.ai.open })
	add(icDownload, "Check for updates", func() { a.checkUpdates(true) })
	items := make([]string, len(cmds))
	icons := make([]*widget.Icon, len(cmds))
	for i, c := range cmds {
		items[i], icons[i] = c.label, c.icon
	}
	p := newPicker(a, "Commands, connections and objects", items, false, nil)
	p.onPickIndex = func(i int) { cmds[i].run() }
	p.itemIcons = icons
	a.overlay = p
}

// handleKeys implements global shortcuts.
func (a *App) handleKeys(gtx C) {
	if a.pendingPaste != nil {
		gtx.Execute(clipboard.ReadCmd{Tag: a.pendingPaste})
		a.pendingPaste = nil
	}
	var esc []event.Filter
	if !slices.ContainsFunc(a.escWere, func(wants func(C) bool) bool { return wants(gtx) }) {
		esc = append(esc, key.Filter{Name: key.NameEscape})
	}
	for {
		ev, ok := gtx.Event(append(esc,
			key.Filter{Name: "K", Required: key.ModShortcut},
			key.Filter{Name: "P", Required: key.ModShortcut, Optional: key.ModShift},
			key.Filter{Name: "T", Required: key.ModShortcut},
			key.Filter{Name: "W", Required: key.ModShortcut},
			key.Filter{Name: "N", Required: key.ModShortcut | key.ModShift},
			key.Filter{Name: key.NameTab, Required: key.ModCtrl, Optional: key.ModShift},
			key.Filter{Name: ",", Required: key.ModShortcut},
			key.Filter{Name: "S", Required: key.ModShortcut},
			key.Filter{Name: "R", Required: key.ModShortcut},
			key.Filter{Name: "J", Required: key.ModShortcut},
			key.Filter{Name: key.NameF5},
			key.Filter{Name: "=", Required: key.ModShortcut, Optional: key.ModShift},
			key.Filter{Name: "+", Required: key.ModShortcut, Optional: key.ModShift},
			key.Filter{Name: "-", Required: key.ModShortcut},
			key.Filter{Name: "0", Required: key.ModShortcut},
		)...)
		if !ok {
			break
		}
		e, ok := ev.(key.Event)
		if !ok || e.State != key.Press {
			continue
		}
		a.onKey(gtx, e)
	}
}

func (a *App) onKey(gtx C, e key.Event) {
	short := e.Modifiers.Contain(key.ModShortcut)
	switch {
	case e.Name == key.NameEscape:
		a.escape(gtx)
	case short && (e.Name == "=" || e.Name == "+"):
		a.zoom(1)
	case short && e.Name == "-":
		a.zoom(-1)
	case short && e.Name == "0":
		a.zoom(0)
	case a.overlay != nil:
		return
	case short && (e.Name == "K" || e.Name == "P"):
		a.openPalette()
	case short && e.Name == "T":
		if id := a.currentConn(); id != "" {
			catalog, schema := a.currentPlace()
			a.newConsoleIn(id, catalog, schema, "")
		} else {
			a.flash("Select a connection first", true)
		}
	case short && e.Name == "N":
		a.openConnDialog("")
	case short && e.Name == "W":
		a.closeTab(a.tabIdx)
	case e.Name == key.NameTab:
		if e.Modifiers.Contain(key.ModShift) {
			a.cycleTab(-1)
		} else {
			a.cycleTab(1)
		}
	case short && e.Name == ",":
		a.overlay = newPrefsPanel(a)
	case short && e.Name == "S":
		if t, ok := a.activeTab().(*TableTab); ok {
			t.review()
		} else if t, ok := a.activeTab().(*ConsoleTab); ok {
			a.saveQueryDialog(t.connID, t.ed.Text())
		} else if t, ok := a.activeTab().(interface{ saveTab() }); ok {
			t.saveTab()
		}
	case short && e.Name == "J":
		a.ai.open = !a.ai.open
	case short && e.Name == "R" || e.Name == key.NameF5:
		switch t := a.activeTab().(type) {
		case *TableTab:
			t.refreshAll()
		case *ConsoleTab:
			t.run(false)
		case interface{ refreshTab() }:
			t.refreshTab()
		}
	}
}

func (a *App) escape(gtx C) {
	switch {
	case a.overlay != nil:
		a.dismissOverlay(gtx)
	case a.selWasFocused || a.lineSelActive():
		gtx.Execute(key.FocusCmd{})
		a.clearLineSels()
	default:
		switch t := a.activeTab().(type) {
		case *ConsoleTab:
			t.cancel() // when running
		case *TableTab:
			t.stop() // when loading
		case interface{ stopTab() }:
			t.stopTab()
		}
	}
}

// ---- policy frame ----

// layoutPolicyFrame outlines the window while a protected connection is
// the active tab.
func (a *App) layoutPolicyFrame(gtx C) {
	t := a.activeTab()
	if t == nil || !a.connProtected(t.ConnID()) {
		return
	}
	sz := gtx.Constraints.Max
	th := gtx.Dp(2)
	c := pal.Err
	if a.cornerRadius > 0 {
		a.strokeWindow(gtx, c, th)
		return
	}
	fillRect(gtx, c, image.Rect(0, 0, sz.X, th))
	fillRect(gtx, c, image.Rect(0, sz.Y-th, sz.X, sz.Y))
	fillRect(gtx, c, image.Rect(0, 0, th, sz.Y))
	fillRect(gtx, c, image.Rect(sz.X-th, 0, sz.X, sz.Y))
}

// ---- welcome ----

type welcome struct {
	newBtn  widget.Clickable
	connBtn []widget.Clickable
}

func (w *welcome) layout(gtx C, a *App) D {
	th := a.th
	if w.newBtn.Clicked(gtx) {
		a.openConnDialog("")
	}
	conns := a.prefs.Connections
	if len(w.connBtn) < len(conns) {
		w.connBtn = make([]widget.Clickable, len(conns)+4)
	}
	for i, c := range conns {
		if w.connBtn[i].Clicked(gtx) {
			id := c.ID
			a.sidebar.expand(connKey(id), true)
			a.connect(id, func(cs *connState) { a.newConsole(id, cs.defaultSchema(""), "") })
		}
	}
	return layout.Center.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return drawWordmark(gtx, 68) }),
			layout.Rigid(layout.Spacer{Height: 10}.Layout),
			layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 13, pal.TextDim, "a fast, native database IDE") }),
			layout.Rigid(layout.Spacer{Height: 18}.Layout),
			layout.Rigid(func(gtx C) D {
				return pillButton(gtx, th, &w.newBtn, icAdd, "New connection", pal.OnAccent, pal.Accent)
			}),
			layout.Rigid(layout.Spacer{Height: 18}.Layout),
			layout.Rigid(func(gtx C) D {
				if len(conns) == 0 {
					return D{}
				}
				var ch []layout.FlexChild
				ch = append(ch, layout.Rigid(func(gtx C) D {
					return layout.Inset{Bottom: 6}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontBold, 11, pal.TextDim, "OPEN A CONNECTION") })
				}))
				for i, c := range conns {
					if i == 8 {
						break
					}
					i, c := i, c
					ch = append(ch, layout.Rigid(func(gtx C) D {
						return w.connBtn[i].Layout(gtx, func(gtx C) D {
							b := colorNRGBA{}
							if w.connBtn[i].Hovered() {
								b = pal.Hover
							}
							return rbg(gtx, b, 6, func(gtx C) D {
								gtx.Constraints.Min.X = gtx.Dp(320)
								return insetHV(10, 6).Layout(gtx, func(gtx C) D {
									return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
										layout.Rigid(func(gtx C) D { return mdi(gtx, icDatabase, a.connColor(c.ID), 16) }),
										layout.Rigid(layout.Spacer{Width: 8}.Layout),
										layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 13, pal.Text, c.Name) }),
										layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.TextDim, driverName(c.Driver)) }),
									)
								})
							})
						})
					}))
				}
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
			}),
			layout.Rigid(layout.Spacer{Height: 18}.Layout),
			layout.Rigid(func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return keyHint(gtx, th, shortcutLabel("K"), "commands") }),
					layout.Rigid(layout.Spacer{Width: 14}.Layout),
					layout.Rigid(func(gtx C) D { return keyHint(gtx, th, shortcutLabel("Shift N"), "new connection") }),
					layout.Rigid(layout.Spacer{Width: 14}.Layout),
					layout.Rigid(func(gtx C) D { return keyHint(gtx, th, shortcutLabel("+/−"), "zoom") }),
				)
			}),
		)
	})
}

func driverName(id string) string {
	if d, ok := db.Lookup(id); ok {
		return d.Info().Name
	}
	return id
}

// keyEvent builds a synthetic key press.
func keyEvent(name key.Name) key.Event {
	return key.Event{Name: name, Modifiers: key.ModShortcut | key.ModShift, State: key.Press}
}

var _ = filepath.Join

func copyText(gtx C, s string) {
	gtx.Execute(clipboard.WriteCmd{Type: "application/text", Data: io.NopCloser(strings.NewReader(s))})
}

// openBrowser opens url with the desktop handler.
func openBrowser(url string) error { return desktop.Open(url) }

// openURL is openBrowser, replaced in tests.
var openURL = openBrowser
