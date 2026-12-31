package ui

import (
	"context"
	"fmt"
	"image"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// Live views of document databases: change streams and server activity.

// maxEvents bounds the events kept by a change stream view.
const maxEvents = 10000

// WatchTab follows the change stream of a collection (or database).
type WatchTab struct {
	a      *App
	connID string
	ref    db.ObjectRef
	filter *CodeEditor
	cancel context.CancelFunc
	open   bool // the stream is open (changes from now on are seen)
	err    error
	paused bool
	rs     *resultSet
	grid   *DataGrid
	docs   *docView
	mode   int
	modeB  [3]widget.Clickable

	startBtn, clearBtn widget.Clickable
}

func (a *App) openWatch(connID string, ref db.ObjectRef) {
	cs := a.connState(connID)
	if cs.docTools() == nil {
		a.flash("Change streams are not available on this connection", true)
		return
	}
	t := &WatchTab{a: a, connID: connID, ref: ref, grid: newDataGrid(a), docs: newDocView(a)}
	t.filter = newCodeEditor(a, "")
	t.filter.SingleLine = true
	t.filter.Hint = `pipeline, e.g. [{$match: {operationType: "insert"}}]  (Enter to restart)`
	t.filter.setLanguage(cs.language())
	t.filter.OnSubmit = func() { t.stop(); t.start() }
	t.clear()
	a.addTab(t)
	t.start()
}

func (t *WatchTab) clear() {
	t.rs = &resultSet{sortCol: -1, affected: -1, isQuery: true, docs: []db.Document{},
		cols: textCols("time", "operation", "_id", "fields", "namespace")}
	t.grid.SetModel(t.rs)
	t.docs.reset()
}

func (t *WatchTab) start() {
	a := t.a
	tools := a.connState(t.connID).docTools()
	if tools == nil || t.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel, t.err, t.open = cancel, nil, false
	ref, pipe := t.ref, t.filter.Text()
	type change struct {
		row db.Row
		doc db.Document
	}
	var mx sync.Mutex
	var buf []change
	flush := func() {
		mx.Lock()
		l := buf
		buf = nil
		mx.Unlock()
		if ctx.Err() != nil || t.paused || len(l) == 0 {
			return
		}
		rows, docs := make([]db.Row, 0, len(l)+len(t.rs.rows)), make([]db.Document, 0, len(l)+len(t.rs.rows))
		for _, c := range slices.Backward(l) { // newest first
			rows, docs = append(rows, c.row), append(docs, c.doc)
		}
		t.rs.rows, t.rs.docs = append(rows, t.rs.rows...), append(docs, t.rs.docs...)
		if g := t.grid; t.rs.sortCol < 0 { // the same rows stay selected and visible
			g.sel.r0 += len(l)
			g.sel.r1 += len(l)
			if g.scrollY > 0 {
				g.scrollY += len(l) * g.rowH
			}
		}
		if len(t.rs.rows) > maxEvents {
			t.rs.rows, t.rs.docs = t.rs.rows[:maxEvents], t.rs.docs[:maxEvents]
			if s := t.grid.sel.norm(); s.r1 >= maxEvents {
				t.grid.hasSel = false
			}
		}
		t.rs.resort()
		t.grid.validate()
	}
	go func() {
		err := tools.Watch(ctx, ref, pipe, func() { a.post(func() { t.open = ctx.Err() == nil }) }, func(ev db.ChangeEvent) {
			mx.Lock()
			defer mx.Unlock()
			if buf = append(buf, change{db.Row{time.Now().Format("15:04:05.000"), ev.Op, ev.Key, ev.Fields, ev.NS}, db.NodeDocument(ev.Doc)}); len(buf) > maxEvents {
				buf = append([]change(nil), buf[len(buf)-maxEvents:]...)
			} else if len(buf) == 1 {
				time.AfterFunc(80*time.Millisecond, func() { a.post(flush) })
			}
		})
		a.post(func() {
			if ctx.Err() != nil { // stopped, maybe started again
				return
			}
			flush()
			t.stop()
			t.err = err
		})
	}()
}

func (t *WatchTab) stop() {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.open = false
}

func (t *WatchTab) Title() string {
	if t.ref.Name == "" {
		return t.ref.Schema + " · changes"
	}
	return t.ref.Name + " · changes"
}
func (t *WatchTab) Icon() *widget.Icon    { return icEye }
func (t *WatchTab) ConnID() string        { return t.connID }
func (t *WatchTab) Focused(gtx C) bool    { return t.filter.Focused(gtx) || t.grid.Focused(gtx) }
func (t *WatchTab) Dirty() string         { return "" }
func (t *WatchTab) State() prefs.TabState { return prefs.TabState{} }
func (t *WatchTab) Disconnected()         { t.stop() }
func (t *WatchTab) Dispose()              { t.stop() }
func (t *WatchTab) StatusInfo() string {
	return fmt.Sprintf("%s · %d change(s)", t.Title(), len(t.rs.rows))
}

func (t *WatchTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	if t.startBtn.Clicked(gtx) {
		if t.cancel != nil {
			t.stop()
		} else {
			t.start()
		}
	}
	if t.clearBtn.Clicked(gtx) {
		t.clear()
	}
	for i := range t.modeB {
		if t.modeB[i].Clicked(gtx) {
			t.mode = i
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return iconText(gtx, th, icEye, 13, pal.TextBright, "Changes of "+t.ref.String()) }),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Flexed(1, func(gtx C) D { return queryField(gtx, t.filter) }),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.cancel != nil {
								return pillButton(gtx, th, &t.startBtn, icStop, "Stop", pal.Text, pal.Hover)
							}
							return pillButton(gtx, th, &t.startBtn, icRun, "Watch", pal.OnAccent, pal.Accent)
						}),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.clearBtn, icClear, "Clear", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D {
							return layout.Inset{Left: 8}.Layout(gtx, func(gtx C) D { return segmented(gtx, th, t.modeB[:], viewNames[:], t.mode) })
						}),
						layout.Rigid(func(gtx C) D {
							return layout.Inset{Left: 8}.Layout(gtx, func(gtx C) D { return a.connBadges(gtx, t.connID) })
						}),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			s := "Watching: changes appear as they happen (newest first)."
			c := pal.TextDim
			switch {
			case t.err != nil:
				s, c = db.AsError(t.err).Error(), pal.Err
			case t.cancel == nil:
				s = "Stopped."
			case !t.open:
				s = "Opening the change stream…"
			}
			return layout.Inset{Left: 10, Top: 4, Bottom: 4}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 11.5, c, s) })
		}),
		layout.Flexed(1, func(gtx C) D {
			if t.mode != viewTable {
				return t.docs.Layout(gtx, t.rs, a.connState(t.connID).language(), t.mode)
			}
			return t.grid.Layout(gtx)
		}),
	)
}

// ---- server activity ----

// MonitorTab shows server statistics and running operations, refreshed
// every two seconds.
type MonitorTab struct {
	a       *App
	connID  string
	stats   *db.ServerStats
	prev    *db.ServerStats
	prevAt  time.Time
	at      time.Time
	tried   time.Time // last refresh, failed ones too
	rates   map[string]float64
	ops     []db.Operation
	err     error
	loading bool
	paused  bool
	idle    bool
	grid    *DataGrid
	list    widget.List
	// other facts about the server: view 0 are the operations
	view    int
	report  *db.Report
	repErr  error
	repGrid *DataGrid

	pauseBtn, idleBtn, killBtn widget.Clickable
	viewBtns                   []widget.Clickable
}

// monitor returns what reads the activity of the server (nil = nothing).
func (cs *connState) monitor() db.ServerMonitor {
	if cs.conn == nil {
		return nil
	}
	if m, ok := db.As[db.ServerMonitor](cs.conn); ok {
		return m
	}
	if t := cs.docTools(); t != nil {
		return t
	}
	return nil
}

func (a *App) openMonitor(connID string) {
	if a.connState(connID).monitor() == nil {
		a.flash("Server activity is not available on this connection", true)
		return
	}
	t := &MonitorTab{a: a, connID: connID, grid: newDataGrid(a), repGrid: newDataGrid(a), rates: map[string]float64{}}
	t.list.Axis = layout.Vertical
	a.addTab(t)
	t.refresh()
}

func (t *MonitorTab) Title() string         { return t.a.connState(t.connID).name() + " · activity" }
func (t *MonitorTab) Icon() *widget.Icon    { return icCluster }
func (t *MonitorTab) ConnID() string        { return t.connID }
func (t *MonitorTab) Focused(gtx C) bool    { return t.grid.Focused(gtx) || t.repGrid.Focused(gtx) }
func (t *MonitorTab) Dirty() string         { return "" }
func (t *MonitorTab) State() prefs.TabState { return prefs.TabState{} }
func (t *MonitorTab) Disconnected()         {}
func (t *MonitorTab) Dispose()              { t.paused = true }
func (t *MonitorTab) StatusInfo() string    { return fmt.Sprintf("%d operation(s)", len(t.ops)) }

func (t *MonitorTab) refresh() {
	a := t.a
	tools := a.connState(t.connID).monitor()
	if tools == nil || t.loading {
		return
	}
	t.loading, t.tried = true, time.Now()
	idle := t.idle
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		st, err := tools.ServerStats(ctx)
		var ops []db.Operation
		if err == nil {
			ops, err = tools.Operations(ctx, idle)
		}
		now := time.Now()
		a.post(func() {
			t.loading, t.err = false, err
			if err != nil {
				return
			}
			t.prev, t.prevAt = t.stats, t.at
			t.stats, t.at = st, now
			if t.prev != nil {
				dt := now.Sub(t.prevAt).Seconds()
				for k, v := range st.Counters {
					if dt > 0 {
						t.rates[k] = max(0, v-t.prev.Counters[k]) / dt // counters restart with the server
					}
				}
			}
			sort.Slice(ops, func(i, j int) bool { return ops[i].Seconds > ops[j].Seconds })
			// the selection follows its operation, not its row
			id, sel := "", t.grid.sel
			if s, ok := t.grid.Selection(); ok && s.r1 < len(t.ops) {
				id = t.ops[s.r1].ID
			}
			t.ops = ops
			m := &sliceModel{cols: textCols("opid", "op", "namespace", "seconds", "client", "description", "command")}
			if _, reports := t.reports(); len(reports) > 0 { // clients, not operations
				m.cols = textCols("client id", "last command", "database", "idle (s)", "address", "name", "details")
			}
			if ot, ok := db.As[db.OperationTitles](a.connState(t.connID).conn); ok {
				m.cols = textCols(ot.OperationTitles()...)
			}
			m.cols[3].Kind = db.KindInt
			for _, o := range ops {
				m.rows = append(m.rows, []any{o.ID, o.Op, o.NS, o.Seconds, o.Client, o.Desc, o.Command})
			}
			t.grid.SetModel(m)
			if id != "" {
				if i := slices.IndexFunc(ops, func(o db.Operation) bool { return o.ID == id }); i >= 0 {
					sel.r0, sel.r1 = i, i
					t.grid.sel, t.grid.hasSel = sel, true
				} else {
					t.grid.hasSel = false
				}
			}
		})
	}()
}

func (t *MonitorTab) refreshTab() {
	t.refresh()
	t.loadReport()
}

// reports lists the other views of the tab.
func (t *MonitorTab) reports() (db.ServerReports, []string) {
	cs := t.a.connState(t.connID)
	if cs.conn == nil {
		return nil, nil
	}
	sr, ok := db.As[db.ServerReports](cs.conn)
	if !ok {
		return nil, nil
	}
	return sr, sr.ReportNames()
}

func (t *MonitorTab) loadReport() {
	sr, names := t.reports()
	view := t.view
	if view == 0 || view > len(names) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r, err := sr.Report(ctx, names[view-1])
		t.a.post(func() {
			if view != t.view {
				return
			}
			t.report, t.repErr = r, err
			m := &sliceModel{}
			if err == nil {
				m.cols = r.Columns
				for _, row := range r.Rows {
					m.rows = append(m.rows, row)
				}
			}
			t.repGrid.SetModel(m)
		})
	}()
}

func (t *MonitorTab) kill() {
	a := t.a
	sel, ok := t.grid.Selection()
	if !ok || sel.r1 >= len(t.ops) {
		a.flash("Select an operation first", false)
		return
	}
	op := t.ops[sel.r1]
	if k, ok := db.As[db.OperationKiller](a.connState(t.connID).conn); ok {
		st := k.KillStatement(op.ID)
		if st == "" {
			a.overlay = newMessage(a, "Not allowed", "The user of this connection can't end the connections of the clients: connect with an administrator of the server.", false)
			return
		}
		a.reviewRun(t.connID, strings.TrimSpace("Kill "+op.Client+" "+op.Desc), st, "", t.refresh)
		return
	}
	dl, ok := a.connState(t.connID).docLanguage()
	if !ok {
		return
	}
	stmt, err := dl.AdminStatement("killOp", db.ObjectRef{}, op.ID)
	if err != nil {
		a.flash(err.Error(), true)
		return
	}
	a.reviewRun(t.connID, "Kill operation "+op.ID, stmt, "", t.refresh)
}

func fmtRate(v float64) string {
	switch {
	case v >= 1e6:
		return fmt.Sprintf("%.1fM/s", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.1fk/s", v/1e3)
	}
	return fmt.Sprintf("%.1f/s", v)
}

func (t *MonitorTab) tiles() [][2]string {
	st := t.stats
	if st == nil {
		return nil
	}
	up := time.Duration(st.Uptime) * time.Second
	version := st.Version
	if t.a.connState(t.connID).docTools() != nil {
		version = "MongoDB " + version
	}
	out := [][2]string{{"Server", version}, {"Role", st.Role}, {"Uptime", up.String()}}
	out = append(out, st.Gauges...)
	for _, k := range [][2]string{{"insert", "Inserts"}, {"query", "Queries"}, {"update", "Updates"}, {"delete", "Deletes"},
		{"getmore", "Get mores"}, {"command", "Commands"}} {
		if v, ok := t.rates["ops."+k[0]]; ok {
			out = append(out, [2]string{k[1], fmtRate(v)})
		}
	}
	// counters named for people
	var named []string
	for k := range t.rates {
		if !strings.Contains(k, ".") {
			named = append(named, k)
		}
	}
	sort.Strings(named)
	for _, k := range named {
		out = append(out, [2]string{k, fmtRate(t.rates[k])})
	}
	if v, ok := t.rates["net.bytesIn"]; ok {
		out = append(out, [2]string{"Network in", db.HumanBytes(int64(v)) + "/s"})
	}
	if v, ok := t.rates["net.bytesOut"]; ok {
		out = append(out, [2]string{"Network out", db.HumanBytes(int64(v)) + "/s"})
	}
	return out
}

func (t *MonitorTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	if t.pauseBtn.Clicked(gtx) {
		t.paused = !t.paused
	}
	if t.idleBtn.Clicked(gtx) {
		t.idle = !t.idle
		t.refresh()
	}
	if t.killBtn.Clicked(gtx) {
		t.kill()
	}
	if !t.paused && !t.loading && gtx.Now.Sub(t.tried) > 2*time.Second {
		t.refresh()
	}
	if !t.paused {
		gtx.Execute(opInvalidateIn(gtx, time.Second))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return iconText(gtx, th, icCluster, 13, pal.TextBright, "Server activity of "+a.connState(t.connID).name())
						}),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Rigid(func(gtx C) D {
							label := "Pause"
							if t.paused {
								label = "Resume"
							}
							return pillButton(gtx, th, &t.pauseBtn, nil, label, pal.Text, pal.Hover)
						}),
						layout.Rigid(func(gtx C) D {
							gtx.Constraints.Max.X = min(gtx.Constraints.Max.X, gtx.Dp(150)) // toggles take the whole line
							return toggle(gtx, th, &t.idleBtn, "Idle connections", t.idle)
						}),
						layout.Rigid(func(gtx C) D {
							return pillButton(gtx, th, &t.killBtn, icStop, "Kill selected…", pal.Text, colorNRGBA{})
						}),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			if t.err != nil {
				return inset(12).Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.Err, db.AsError(t.err).Error()) })
			}
			return inset(8).Layout(gtx, func(gtx C) D { return t.layoutTiles(gtx, th) })
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D { return t.layoutViews(gtx, th) }),
		layout.Flexed(1, func(gtx C) D {
			if t.view > 0 {
				return t.repGrid.Layout(gtx)
			}
			return t.grid.Layout(gtx)
		}),
	)
}

// layoutViews has the title of the table below, or the choice among the
// tables of servers with more to tell.
func (t *MonitorTab) layoutViews(gtx C, th *material.Theme) D {
	_, names := t.reports()
	ops := fmt.Sprintf("Running operations (%d), longest first", len(t.ops))
	if len(names) > 0 {
		ops = fmt.Sprintf("Clients (%d)", len(t.ops))
	}
	return layout.Inset{Left: 10, Right: 8, Top: 4, Bottom: 4}.Layout(gtx, func(gtx C) D {
		if len(names) == 0 {
			return lbl(gtx, th, fontSans, 12, pal.Text, ops)
		}
		labels := append([]string{ops}, names...)
		if len(t.viewBtns) != len(labels) {
			t.viewBtns = make([]widget.Clickable, len(labels))
		}
		for i := range t.viewBtns {
			if t.viewBtns[i].Clicked(gtx) && t.view != i {
				t.view, t.report, t.repErr = i, nil, nil
				t.repGrid.SetModel(&sliceModel{})
				t.loadReport()
			}
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return segmented(gtx, th, t.viewBtns, labels, t.view) }),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
			layout.Flexed(1, func(gtx C) D {
				switch {
				case t.view == 0:
					return D{}
				case t.repErr != nil:
					return t.a.tipLbl(gtx, "report", fontSans, 11.5, pal.Err, db.AsError(t.repErr).Error())
				case t.report == nil:
					return lbl(gtx, th, fontSans, 11.5, pal.TextDim, "Loading…")
				}
				return t.a.tipLbl(gtx, "report", fontSans, 11.5, pal.TextDim, t.report.Note)
			}),
		)
	})
}

// layoutTiles draws the statistics in rows of tiles.
func (t *MonitorTab) layoutTiles(gtx C, th *material.Theme) D { return drawTiles(gtx, th, t.tiles()) }

// drawTiles draws label / value tiles in rows.
func drawTiles(gtx C, th *material.Theme, tiles [][2]string) D {
	if len(tiles) == 0 {
		return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading…")
	}
	tileW := gtx.Dp(170)
	perRow := max(1, gtx.Constraints.Max.X/(tileW+gtx.Dp(8)))
	var rows []layout.FlexChild
	for i := 0; i < len(tiles); i += perRow {
		row := tiles[i:min(len(tiles), i+perRow)]
		rows = append(rows, layout.Rigid(func(gtx C) D {
			var ch []layout.FlexChild
			for _, tl := range row {
				tl := tl
				ch = append(ch, layout.Rigid(func(gtx C) D {
					return layout.Inset{Right: 8, Bottom: 8}.Layout(gtx, func(gtx C) D {
						gtx.Constraints.Min.X, gtx.Constraints.Max.X = tileW, tileW
						return rborder(gtx, pal.Border, pal.Panel, 8, func(gtx C) D {
							return inset(8).Layout(gtx, func(gtx C) D {
								return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
									layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.TextDim, tl[0]) }),
									layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 15, pal.TextBright, tl[1]) }),
								)
							})
						})
					})
				}))
			}
			return layout.Flex{}.Layout(gtx, ch...)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}
