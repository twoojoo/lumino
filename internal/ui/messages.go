package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// Views of messages: persistent logs with their consumers (LogTab) and
// live subscriptions (LiveTab).

// maxMessages bounds the messages kept by a view.
const maxMessages = 10000

// msgList is a grid model of messages: newest first unless oldest is set,
// narrowed by a text filter. Payloads that are objects have a column per
// field.
type msgList struct {
	grid   *DataGrid
	value  *valuePanel
	filter widget.Editor

	base    []db.Column // before the payload
	fixed   func(*db.Message) []any
	msgs    []db.Message // in order of arrival
	fields  []string     // columns of the payload fields
	parsed  map[int]map[string]any
	first   int // number of msgs[0] (older ones were dropped)
	shown   []int
	text    string // filter in use
	newest  bool   // newest first
	dropped int
	cols    []db.Column
	split   bool // payloads are objects
}

func newMsgList(a *App, split bool, base []db.Column, fixed func(*db.Message) []any) *msgList {
	m := &msgList{grid: newDataGrid(a), value: newValuePanel(a), base: base, fixed: fixed, newest: true, split: split}
	m.filter.SingleLine = true
	m.grid.OnActivate = func(int, int) { m.value.open = true }
	m.set(nil)
	return m
}

func (m *msgList) set(msgs []db.Message) {
	m.msgs, m.first, m.dropped, m.shown, m.fields = nil, 0, 0, nil, nil
	m.parsed = map[int]map[string]any{}
	m.columns()
	m.add(msgs)
	m.grid.SetModel(m)
	m.grid.scrollY = 0
}

func (m *msgList) columns() {
	m.cols = slices.Clone(m.base)
	if !m.split {
		m.cols = append(m.cols, textCols("payload")...)
		return
	}
	m.cols = append(m.cols, textCols(m.fields...)...)
	m.cols = append(m.cols, db.Column{Name: "message", DBType: "JSON", Kind: db.KindJSON})
}

// parse reads the fields of an object payload, in order.
func parsePayload(s string) (names []string, vals map[string]any) {
	d := json.NewDecoder(strings.NewReader(s))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, nil
	}
	vals = map[string]any{}
	for d.More() {
		k, err := d.Token()
		if err != nil {
			break
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			break
		}
		name, v := k.(string), any(string(raw))
		var x string
		if json.Unmarshal(raw, &x) == nil {
			v = x
		}
		if _, dup := vals[name]; !dup {
			names = append(names, name)
		}
		vals[name] = v
	}
	return names, vals
}

// add appends messages, keeping the selection on its message.
func (m *msgList) add(msgs []db.Message) {
	cols := false
	was := len(m.shown)
	for i := range msgs {
		n := m.first + len(m.msgs)
		m.msgs = append(m.msgs, msgs[i])
		if s, ok := msgs[i].Payload.(string); ok && m.split {
			names, vals := parsePayload(s)
			m.parsed[n] = vals
			for _, f := range names {
				if len(m.fields) < 40 && !slices.Contains(m.fields, f) {
					m.fields = append(m.fields, f)
					cols = true
				}
			}
		}
		if m.match(n) {
			m.shown = append(m.shown, n)
		}
	}
	added := len(m.shown) - was
	if x := len(m.msgs) - maxMessages; x > 0 {
		for n := m.first; n < m.first+x; n++ {
			delete(m.parsed, n)
		}
		m.msgs = append([]db.Message(nil), m.msgs[x:]...)
		m.first += x
		m.dropped += x
		k := 0
		for k < len(m.shown) && m.shown[k] < m.first {
			k++
		}
		m.shown = m.shown[k:]
	}
	if cols {
		// new columns: the selection and the position stay
		g := m.grid
		sel, has, x, y := g.sel, g.hasSel, g.scrollX, g.scrollY
		m.columns()
		g.SetModel(m)
		g.sel, g.hasSel, g.scrollX, g.scrollY = sel, has, x, y
	}
	if m.newest && added > 0 && was > 0 {
		m.grid.sel.r0 += added
		m.grid.sel.r1 += added
		if m.grid.scrollY > 0 {
			m.grid.scrollY += added * m.grid.rowH
		}
	}
	if was == 0 && added > 0 {
		m.grid.colW = nil // sized on the headers only
	}
	m.grid.validate()
}

func (m *msgList) match(n int) bool {
	if m.text == "" {
		return true
	}
	x := &m.msgs[n-m.first]
	if strings.Contains(strings.ToLower(x.Subject+"\n"+x.ID), m.text) {
		return true
	}
	switch p := x.Payload.(type) {
	case string:
		return strings.Contains(strings.ToLower(p), m.text)
	case []byte:
		return bytes.Contains(bytes.ToLower(p), []byte(m.text))
	}
	return false
}

func (m *msgList) refilter() {
	t := strings.ToLower(strings.TrimSpace(m.filter.Text()))
	if t == m.text {
		return
	}
	m.text, m.shown = t, nil
	for i := range m.msgs {
		if n := m.first + i; m.match(n) {
			m.shown = append(m.shown, n)
		}
	}
	m.grid.scrollY, m.grid.hasSel = 0, false
}

// at is the message of a row.
func (m *msgList) at(r int) (*db.Message, int, bool) {
	if r < 0 || r >= len(m.shown) {
		return nil, 0, false
	}
	n := m.shown[r]
	if m.newest {
		n = m.shown[len(m.shown)-1-r]
	}
	return &m.msgs[n-m.first], n, true
}

func (m *msgList) Columns() []db.Column      { return m.cols }
func (m *msgList) Rows() int                 { return len(m.shown) }
func (m *msgList) RowState(int) rowState     { return rowNormal }
func (m *msgList) CellChanged(int, int) bool { return false }
func (m *msgList) Value(r, c int) any {
	x, n, ok := m.at(r)
	if !ok || c >= len(m.cols) {
		return nil
	}
	if c < len(m.base) {
		return m.fixed(x)[c]
	}
	if c == len(m.cols)-1 {
		return x.Payload
	}
	if v, ok := m.parsed[n][m.fields[c-len(m.base)]]; ok {
		return v
	}
	return nil
}

func (m *msgList) selected() []*db.Message {
	s, ok := m.grid.Selection()
	if !ok {
		return nil
	}
	var out []*db.Message
	for r := s.r0; r <= s.r1; r++ {
		if x, _, ok := m.at(r); ok {
			out = append(out, x)
		}
	}
	return out
}

func (m *msgList) focused(gtx C) bool {
	return gtx.Focused(&m.filter) || m.grid.Focused(gtx) || m.value.focused(gtx)
}

func (m *msgList) Layout(gtx C) D {
	return m.value.layoutWith(gtx, m.grid, func(r, c int) (any, db.Column, bool) {
		if r < 0 || r >= m.Rows() || c < 0 || c >= len(m.cols) {
			return nil, db.Column{}, false
		}
		v, col := m.Value(r, c), m.cols[c]
		if looksJSON(v) {
			col.Kind = db.KindJSON
		}
		return v, col, true
	}, nil)
}

func (m *msgList) menu(a *App, connID, name string, more ...*menuItem) func(image.Point) {
	return func(at image.Point) {
		items := copyMenuItems(a, m.grid, m.cols, m.Value, a.connState(connID).language(), db.ObjectRef{Name: name})
		items = append(items, &menuItem{sep: true}, &menuItem{icon: icDescribe, label: "Show value", action: func() { m.value.open = true }})
		a.overlay = &ContextMenu{app: a, at: at, items: append(items, more...), sel: -1}
	}
}

// feed hands messages from a goroutine to the UI in batches: thousands
// per second don't mean as many frames.
type feed struct {
	a    *App
	mx   sync.Mutex
	buf  []db.Message
	lost int
	busy bool
	fn   func(msgs []db.Message, lost int)
}

func (f *feed) push(m db.Message) {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.buf = append(f.buf, m)
	if len(f.buf) > maxMessages {
		f.lost++
		f.buf = f.buf[1:]
	}
	if f.busy {
		return
	}
	f.busy = true
	time.AfterFunc(80*time.Millisecond, func() {
		f.a.post(func() {
			f.mx.Lock()
			b, l := f.buf, f.lost
			f.buf, f.lost, f.busy = nil, 0, false
			f.mx.Unlock()
			f.fn(b, l)
		})
	})
}

func fmtMsgTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Local().Format("2006-01-02 15:04:05.000")
}

// ---- message log ----

// LogTab reads a message log (a stream) and manages its consumers.
type LogTab struct {
	a      *App
	connID string
	schema string
	log    string

	from, to, limit widget.Editor
	list            *msgList
	more            bool
	loading         bool
	err             error
	gen             int
	started         bool
	follow          context.CancelFunc
	live            bool // following, and the position is set

	view      int // 0 messages, 1 consumers
	groups    []db.LogConsumer
	pend      []db.PendingMessage
	groupSel  string
	groupGrid *DataGrid
	pendGrid  *DataGrid
	groupErr  error

	viewBtn, orderBtn                                         [2]widget.Clickable
	readBtn, followBtn, pubBtn, delBtn, trimBtn, valBtn       widget.Clickable
	newGroup, moveGroup, delGroup, ackBtn, refGroup, clearBtn widget.Clickable
}

func (a *App) messageLog(connID string) db.MessageLog {
	cs := a.connState(connID)
	if cs.conn == nil {
		return nil
	}
	ml, _ := db.As[db.MessageLog](cs.conn)
	return ml
}

func (a *App) openLog(connID, schema, log string) *LogTab {
	if i := a.findTab(func(t Tab) bool {
		l, ok := t.(*LogTab)
		return ok && l.connID == connID && l.schema == schema && l.log == log
	}); i >= 0 {
		a.tabIdx = i
		return a.tabs[i].(*LogTab)
	}
	t := &LogTab{a: a, connID: connID, schema: schema, log: log, groupGrid: newDataGrid(a), pendGrid: newDataGrid(a)}
	t.list = newMsgList(a, true, textCols("id", "time"), func(m *db.Message) []any { return []any{m.ID, fmtMsgTime(m.Time)} })
	t.list.grid.OnContextMenu = t.list.menu(a, connID, log)
	t.list.grid.OnDeleteRows = func([]int) { t.deleteSelected() }
	for _, e := range []*widget.Editor{&t.from, &t.to, &t.limit} {
		e.SingleLine, e.Submit = true, true
	}
	t.limit.SetText("500")
	t.groupGrid.Empty, t.pendGrid.Empty = "No consumer groups", "No pending messages"
	a.addTab(t)
	t.read()
	return t
}

func (t *LogTab) display() string {
	if cs := t.a.connState(t.connID); cs.conn != nil {
		if kb, ok := db.As[db.KeyBrowser](cs.conn); ok {
			return kb.DisplayKey(t.log)
		}
	}
	return t.log
}

func (t *LogTab) Title() string      { return t.display() + " · messages" }
func (t *LogTab) Icon() *widget.Icon { return icLogs }
func (t *LogTab) ConnID() string     { return t.connID }
func (t *LogTab) Focused(gtx C) bool {
	return gtx.Focused(&t.from) || gtx.Focused(&t.to) || gtx.Focused(&t.limit) || t.list.focused(gtx) || t.groupGrid.Focused(gtx) || t.pendGrid.Focused(gtx)
}
func (t *LogTab) Dirty() string         { return "" }
func (t *LogTab) State() prefs.TabState { return prefs.TabState{} }
func (t *LogTab) Disconnected()         { t.gen++; t.loading = false; t.unfollow() }
func (t *LogTab) Dispose()              { t.Disconnected() }
func (t *LogTab) stopTab()              { t.unfollow() }
func (t *LogTab) StatusInfo() string {
	return fmt.Sprintf("%s · %d message(s)", t.display(), len(t.list.msgs))
}
func (t *LogTab) refreshTab() {
	if t.view == 1 {
		t.loadGroups()
	} else {
		t.read()
	}
}

func (t *LogTab) unfollow() {
	if t.follow != nil {
		t.follow()
		t.follow = nil
	}
	t.live = false
}

func (t *LogTab) read() {
	a := t.a
	ml := a.messageLog(t.connID)
	if ml == nil {
		t.err = errors.New("not connected")
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(t.limit.Text()))
	if err != nil || n <= 0 {
		n = 500
	}
	q := db.LogQuery{From: t.from.Text(), To: t.to.Text(), Oldest: !t.list.newest, Limit: min(n, maxMessages)}
	t.unfollow()
	t.gen++
	gen := t.gen
	t.loading, t.err = true, nil
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		msgs, more, err := ml.ReadLog(ctx, t.schema, t.log, q)
		a.post(func() {
			if gen != t.gen {
				return
			}
			t.loading, t.err = false, err
			if err != nil {
				return
			}
			if !q.Oldest {
				slices.Reverse(msgs)
			}
			t.more = more
			t.list.set(msgs)
		})
	}()
}

// startFollow shows the messages added from now on.
func (t *LogTab) startFollow() {
	a := t.a
	ml := a.messageLog(t.connID)
	if ml == nil || t.follow != nil {
		return
	}
	t.list.newest = true
	ctx, cancel := context.WithCancel(context.Background())
	t.follow, t.err = cancel, nil
	f := &feed{a: a, fn: func(m []db.Message, _ int) {
		if ctx.Err() == nil {
			t.list.add(m)
		}
	}}
	go func() {
		err := ml.FollowLog(ctx, t.schema, t.log, func() {
			a.post(func() { t.live = ctx.Err() == nil })
		}, f.push)
		a.post(func() {
			if ctx.Err() == nil {
				t.unfollow()
				t.err = err
			}
		})
	}()
}

func (t *LogTab) loadGroups() {
	a := t.a
	ml := a.messageLog(t.connID)
	if ml == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		g, err := ml.LogConsumers(ctx, t.schema, t.log)
		a.post(func() {
			t.groups, t.groupErr = g, err
			m := &sliceModel{cols: textCols("group", "consumers", "pending", "not delivered yet", "last delivered")}
			for i := 1; i < 4; i++ {
				m.cols[i].Kind = db.KindInt
			}
			for _, x := range g {
				var lag any
				if x.Lag >= 0 {
					lag = x.Lag
				}
				m.rows = append(m.rows, []any{x.Name, x.Consumers, x.Pending, lag, x.Position})
			}
			t.groupGrid.SetModel(m)
			if !slices.ContainsFunc(g, func(x db.LogConsumer) bool { return x.Name == t.groupSel }) {
				t.groupSel = ""
				if len(g) > 0 {
					t.groupSel = g[0].Name
					t.groupGrid.SelectCell(0, 0)
				}
			}
			t.loadPending()
		})
	}()
}

func (t *LogTab) loadPending() {
	a := t.a
	ml := a.messageLog(t.connID)
	g := t.groupSel
	t.pend = nil
	t.pendGrid.SetModel(&sliceModel{cols: textCols("id", "consumer", "idle", "deliveries")})
	if ml == nil || g == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		p, err := ml.LogPending(ctx, t.schema, t.log, g, 1000)
		a.post(func() {
			if g != t.groupSel {
				return
			}
			t.pend = p
			if err != nil {
				t.groupErr = err
			}
			m := &sliceModel{cols: textCols("id", "consumer", "idle", "deliveries")}
			m.cols[3].Kind = db.KindInt
			for _, x := range p {
				m.rows = append(m.rows, []any{x.ID, x.Consumer, db.FormatTTL(x.Idle), x.Deliveries})
			}
			t.pendGrid.SetModel(m)
		})
	}()
}

// run reviews and runs a management statement.
func (t *LogTab) run(title string, done func(), op string, args ...string) error {
	ml := t.a.messageLog(t.connID)
	if ml == nil {
		return errors.New("not connected")
	}
	st, err := ml.LogStatement(op, t.log, args...)
	if err != nil {
		return err
	}
	t.a.reviewRunIn(t.connID, t.schema, title, st, "", done)
	return nil
}

func (t *LogTab) flashErr(err error) {
	if err != nil {
		t.a.flash(err.Error(), true)
	}
}

// changed reads again after a change (a live view shows it by itself).
func (t *LogTab) changed() {
	if t.follow == nil {
		t.read()
	}
}

func (t *LogTab) publish() {
	if !t.a.allowMutation(t.connID, "Publishing") {
		return
	}
	last := `{"field": "value"}`
	if n := len(t.list.msgs); n > 0 {
		if s, ok := t.list.msgs[n-1].Payload.(string); ok && len(s) < 2000 {
			last = s // same fields as the last message
		}
	}
	f := newFormDialog(t.a, db.GenericSQL, "Add a message to "+t.display(), "A JSON object: its fields are the fields of the message.",
		func(v []string) error { return t.run("Add a message", t.changed, "publish", v[0]) }, multiField("Message", last))
	f.fields[0].code.setJSON()
	t.a.overlay = f
}

func (t *LogTab) deleteSelected() {
	if !t.a.allowMutation(t.connID, "Deleting messages") {
		return
	}
	var ids []string
	for _, m := range t.list.selected() {
		ids = append(ids, m.ID)
	}
	t.flashErr(t.run(fmt.Sprintf("Delete %d message(s)", len(ids)), t.read, "delete", ids...))
}

func (t *LogTab) trim() {
	if !t.a.allowMutation(t.connID, "Trimming") {
		return
	}
	t.a.overlay = newFormDialog(t.a, nil, "Trim "+t.display(), "Deletes the oldest messages.", func(v []string) error {
		return t.run("Trim the messages", t.read, "trim", v[0])
	}, plainField("Messages to keep", "1000", "", false))
}

func (t *LogTab) groupDialog(create bool) {
	if !t.a.allowMutation(t.connID, "Changing consumer groups") {
		return
	}
	hint := "$ = only new messages, 0 = from the first"
	if ml := t.a.messageLog(t.connID); ml != nil {
		hint += ", " + ml.PositionHint()
	}
	if create {
		t.a.overlay = newFormDialog(t.a, nil, "New consumer group", hint, func(v []string) error {
			return t.run("Create the group "+v[0], t.loadGroups, "createConsumer", v[0], v[1])
		}, plainField("Name", "", "", false), plainField("Starts from", "$", "$", false))
		return
	}
	if t.groupSel == "" {
		t.a.flash("Select a group first", false)
		return
	}
	g := t.groupSel
	t.a.overlay = newFormDialog(t.a, nil, "Move "+g, hint, func(v []string) error {
		return t.run("Move the group "+g, t.loadGroups, "setPosition", g, v[0])
	}, plainField("Next messages after", "$", "$", false))
}

func (t *LogTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	for _, e := range []*widget.Editor{&t.from, &t.to, &t.limit} {
		for {
			ev, ok := e.Update(gtx)
			if !ok {
				break
			}
			if _, ok := ev.(widget.SubmitEvent); ok {
				t.read()
			}
		}
	}
	for i := range t.viewBtn {
		if t.viewBtn[i].Clicked(gtx) {
			t.view = i
			if i == 1 {
				t.loadGroups()
			}
		}
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							gtx.Constraints.Max.X /= 2
							return iconText(gtx, th, icLogs, 13, pal.TextBright, t.schema+"  "+t.display())
						}),
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
						layout.Rigid(func(gtx C) D {
							return segmented(gtx, th, t.viewBtn[:], []string{"Messages", "Consumer groups"}, t.view)
						}),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D {
							if t.view == 1 || a.connReadOnly(t.connID) {
								return D{}
							}
							return layout.Flex{}.Layout(gtx,
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.pubBtn, icSend, "Add…", pal.Text, colorNRGBA{}) }),
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delBtn, icRowDel, "Delete…", pal.Text, colorNRGBA{}) }),
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.trimBtn, icClear, "Trim…", pal.Text, colorNRGBA{}) }),
							)
						}),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			if t.view == 1 {
				return t.layoutGroups(gtx)
			}
			return t.layoutMessages(gtx)
		}),
	)
}

func (t *LogTab) layoutMessages(gtx C) D {
	a, th := t.a, t.a.th
	t.list.refilter()
	if t.readBtn.Clicked(gtx) {
		t.read()
	}
	if t.followBtn.Clicked(gtx) {
		if t.follow != nil {
			t.unfollow()
		} else {
			t.startFollow()
		}
	}
	if t.pubBtn.Clicked(gtx) {
		t.publish()
	}
	if t.delBtn.Clicked(gtx) {
		t.deleteSelected()
	}
	if t.trimBtn.Clicked(gtx) {
		t.trim()
	}
	if t.valBtn.Clicked(gtx) {
		t.list.value.toggle()
	}
	for i := range t.orderBtn {
		if t.orderBtn[i].Clicked(gtx) && t.list.newest != (i == 0) {
			t.list.newest = i == 0
			t.read()
		}
	}
	hint := ""
	if ml := a.messageLog(t.connID); ml != nil {
		hint = ml.PositionHint()
	}
	field := func(e *widget.Editor, hint string, w int) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(unitDp(w)), gtx.Dp(unitDp(w))
			return textField(gtx, th, e, hint, false)
		})
	}
	name := func(s string) layout.FlexChild {
		return layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.TextDim, "  "+s+"  ") })
	}
	order := 1
	if t.list.newest {
		order = 0
	}
	status, sc := "", pal.TextDim
	switch {
	case t.err != nil:
		status, sc = db.AsError(t.err).Error(), pal.Err
	case t.follow != nil && !t.live:
		status = "Opening…"
	case t.follow != nil:
		status, sc = fmt.Sprintf("Live: new messages appear as they are added. %d listed.", len(t.list.msgs)), pal.Ok
	case t.loading:
		status = "Loading…"
	default:
		status = fmt.Sprintf("%d message(s)", len(t.list.msgs))
		if t.more {
			status += " (there are more: raise the limit or narrow the range)"
		}
	}
	if t.list.text != "" {
		status += fmt.Sprintf("  ·  %d match the filter", len(t.list.shown))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 4, Right: 8, Top: 6, Bottom: 4}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					name("From"), field(&t.from, "the first", 170), name("to"), field(&t.to, "the last", 170), name("limit"), field(&t.limit, "500", 64),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					layout.Rigid(func(gtx C) D { return segmented(gtx, th, t.orderBtn[:], []string{"Newest", "Oldest"}, order) }),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.readBtn, icRefresh, "Read", pal.Text, pal.Hover) }),
					layout.Rigid(layout.Spacer{Width: 6}.Layout),
					layout.Rigid(func(gtx C) D {
						if t.follow != nil {
							return pillButton(gtx, th, &t.followBtn, icStop, "Stop", pal.Text, pal.Hover)
						}
						return pillButton(gtx, th, &t.followBtn, icRun, "Follow", pal.OnAccent, pal.Accent)
					}),
				)
			})
		}),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 10, Right: 8, Bottom: 5}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx C) D {
						s := status
						if hint != "" && t.err == nil && t.follow == nil {
							s += "   ·   from / to: " + hint
						}
						return a.tipLbl(gtx, "logstatus", fontSans, 11.5, sc, s)
					}),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					field(&t.list.filter, "filter these messages", 230),
					layout.Rigid(func(gtx C) D { return valueToggle(gtx, a, &t.valBtn, t.list.value) }),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, t.list.Layout),
	)
}

func valueToggle(gtx C, a *App, b *widget.Clickable, v *valuePanel) D {
	c := colorNRGBA{}
	if v.open {
		c = pal.Selected
	}
	return pillButton(gtx, a.th, b, icDescribe, "", pal.TextDim, c)
}

func (t *LogTab) layoutGroups(gtx C) D {
	a, th := t.a, t.a.th
	ro := a.connReadOnly(t.connID)
	if s, ok := t.groupGrid.Selection(); ok && s.r1 < len(t.groups) && t.groups[s.r1].Name != t.groupSel {
		t.groupSel = t.groups[s.r1].Name
		t.loadPending()
	}
	if t.refGroup.Clicked(gtx) {
		t.loadGroups()
	}
	if t.newGroup.Clicked(gtx) {
		t.groupDialog(true)
	}
	if t.moveGroup.Clicked(gtx) {
		t.groupDialog(false)
	}
	if t.delGroup.Clicked(gtx) && a.allowMutation(t.connID, "Deleting a group") {
		t.flashErr(t.run("Delete the group "+t.groupSel, t.loadGroups, "deleteConsumer", t.groupSel))
	}
	if t.ackBtn.Clicked(gtx) && a.allowMutation(t.connID, "Acknowledging messages") {
		args := []string{t.groupSel}
		if s, ok := t.pendGrid.Selection(); ok {
			for _, r := range rowsOf(s) {
				if r < len(t.pend) {
					args = append(args, t.pend[r].ID)
				}
			}
		}
		t.flashErr(t.run(fmt.Sprintf("Acknowledge %d message(s)", len(args)-1), t.loadGroups, "ack", args...))
	}
	title := "Delivered, not acknowledged yet"
	if t.groupSel != "" {
		title += " by " + t.groupSel
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 8, Right: 8, Top: 6, Bottom: 6}.Layout(gtx, func(gtx C) D {
				if t.groupErr != nil {
					return lbl(gtx, th, fontSans, 12, pal.Err, db.AsError(t.groupErr).Error())
				}
				ch := []layout.FlexChild{layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.refGroup, icRefresh, "Refresh", pal.Text, pal.Hover) })}
				if !ro {
					ch = append(ch,
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.newGroup, icAdd, "New group…", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.moveGroup, icForward, "Move…", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delGroup, icDelete, "Delete…", pal.Text, colorNRGBA{}) }))
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx, ch...)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(0.45, t.groupGrid.Layout),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.Text, title) }),
					layout.Rigid(func(gtx C) D {
						if ro || len(t.pend) == 0 {
							return D{}
						}
						return pillButton(gtx, th, &t.ackBtn, icOK, "Acknowledge selected…", pal.Text, pal.Hover)
					}),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(0.55, t.pendGrid.Layout),
	)
}

// ---- live messages ----

// LiveTab subscribes to channels and publishes on them.
type LiveTab struct {
	a      *App
	connID string
	schema string

	subjects   widget.Editor
	list       *msgList
	cancel     context.CancelFunc
	open       bool
	paused     bool
	disposed   bool // the tab was closed
	skipped    int
	err        error
	subject    widget.Editor // publish
	payload    widget.Editor
	startBtn   widget.Clickable
	pauseBtn   widget.Clickable
	clearBtn   widget.Clickable
	presetBtn  widget.Clickable
	chanBtn    widget.Clickable
	publishBtn widget.Clickable
	valBtn     widget.Clickable
}

func (a *App) liveMessages(connID string) db.LiveMessages {
	cs := a.connState(connID)
	if cs.conn == nil {
		return nil
	}
	lm, _ := db.As[db.LiveMessages](cs.conn)
	return lm
}

func (a *App) openLive(connID, schema string) *LiveTab {
	t := &LiveTab{a: a, connID: connID, schema: schema}
	t.list = newMsgList(a, false, textCols("time", "channel"), func(m *db.Message) []any {
		return []any{m.Time.Local().Format("15:04:05.000"), m.Subject}
	})
	t.list.grid.OnContextMenu = t.list.menu(a, connID, "messages")
	t.list.grid.Empty = "No messages yet"
	for _, e := range []*widget.Editor{&t.subjects, &t.subject, &t.payload} {
		e.SingleLine, e.Submit = true, true
	}
	a.addTab(t)
	return t
}

func (t *LiveTab) Title() string      { return t.a.connState(t.connID).name() + " · live" }
func (t *LiveTab) Icon() *widget.Icon { return icEye }
func (t *LiveTab) ConnID() string     { return t.connID }
func (t *LiveTab) Focused(gtx C) bool {
	return gtx.Focused(&t.subjects) || gtx.Focused(&t.subject) || gtx.Focused(&t.payload) || t.list.focused(gtx)
}
func (t *LiveTab) Dirty() string         { return "" }
func (t *LiveTab) State() prefs.TabState { return prefs.TabState{} }
func (t *LiveTab) Disconnected()         { t.stop() }
func (t *LiveTab) Dispose()              { t.disposed = true; t.stop() }
func (t *LiveTab) stopTab()              { t.stop() }
func (t *LiveTab) StatusInfo() string {
	return fmt.Sprintf("%d message(s) received", len(t.list.msgs)+t.list.dropped)
}

func (t *LiveTab) stop() {
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.open = false
}

func (t *LiveTab) start(subjects string) {
	a := t.a
	t.stop()
	if t.disposed {
		return
	}
	if t.subjects.Text() != subjects {
		t.subjects.SetText(subjects)
	}
	lm := a.liveMessages(t.connID)
	names := strings.Fields(subjects)
	if lm == nil || len(names) == 0 {
		t.err = errors.New("type what to subscribe to")
		if lm == nil {
			t.err = errors.New("not connected")
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel, t.err, t.paused = cancel, nil, false
	f := &feed{a: a, fn: func(m []db.Message, lost int) {
		switch {
		case ctx.Err() != nil:
		case t.paused:
			t.skipped += len(m) + lost
		default:
			t.list.add(m)
			t.list.dropped += lost
		}
	}}
	go func() {
		err := lm.Subscribe(ctx, t.schema, names, func() { a.post(func() { t.open = ctx.Err() == nil }) }, f.push)
		a.post(func() {
			if ctx.Err() == nil {
				t.stop()
				t.err = err
			}
		})
	}()
}

func (t *LiveTab) publish() {
	a := t.a
	lm := a.liveMessages(t.connID)
	s := strings.TrimSpace(t.subject.Text())
	if lm == nil || !a.allowMutation(t.connID, "Publishing") {
		return
	}
	if s == "" {
		a.flash("Type the channel to publish on", true)
		return
	}
	st := lm.PublishStatement(s, t.payload.Text())
	if a.connProtected(t.connID) {
		a.reviewRunIn(t.connID, t.schema, "Publish on "+s, st, "", nil)
		return
	}
	conn := a.connState(t.connID).conn
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		n, err := queryOne(ctx, conn, st)
		a.post(func() {
			if err != nil {
				a.flash("Publish: "+err.Error(), true)
				return
			}
			msg := "Published on " + s
			if n != "" && n != "0" { // nodes of a cluster count only their own
				msg += ": " + n + " subscriber(s)"
			}
			a.flash(msg, false)
		})
	}()
}

// queryOne runs a statement and returns the only value of its result.
func queryOne(ctx context.Context, conn db.Conn, stmt string) (string, error) {
	s, err := conn.Session(ctx)
	if err != nil {
		return "", err
	}
	defer s.Close()
	res, err := s.Execute(ctx, stmt)
	if err != nil {
		return "", err
	}
	defer res.Close()
	rows, _, err := res.Fetch(ctx, 1)
	if err != nil || len(rows) == 0 || len(rows[0]) == 0 {
		return "", err
	}
	return db.FormatValue(rows[0][0], db.KindText), nil
}

func (t *LiveTab) pickChannel() {
	a := t.a
	lm := a.liveMessages(t.connID)
	if lm == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cs, err := lm.Channels(ctx)
		a.post(func() {
			if t.disposed {
				return
			}
			if err != nil {
				a.flash("Channels: "+err.Error(), true)
				return
			}
			if len(cs) == 0 {
				a.flash("No channel has subscribers now", false)
				return
			}
			items := make([]string, len(cs))
			for i, c := range cs {
				items[i] = fmt.Sprintf("%s  ·  %d subscriber(s)", c.Name, c.Subscribers)
			}
			p := newPicker(a, "Channels with subscribers", items, false, nil)
			p.onPickIndex = func(i int) { t.start(cs[i].Name) }
			a.pushOverlay(p)
		})
	}()
}

func (t *LiveTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	t.list.refilter()
	submit := func(e *widget.Editor) bool {
		on := false
		for {
			ev, ok := e.Update(gtx)
			if !ok {
				return on
			}
			_, s := ev.(widget.SubmitEvent)
			on = on || s
		}
	}
	if submit(&t.subjects) {
		t.start(t.subjects.Text())
	}
	if submit(&t.payload) || submit(&t.subject) || t.publishBtn.Clicked(gtx) {
		t.publish()
	}
	if t.startBtn.Clicked(gtx) {
		if t.cancel != nil {
			t.stop()
		} else {
			t.start(t.subjects.Text())
		}
	}
	if t.pauseBtn.Clicked(gtx) {
		t.paused, t.skipped = !t.paused, 0
	}
	if t.clearBtn.Clicked(gtx) {
		t.list.set(nil)
	}
	if t.chanBtn.Clicked(gtx) {
		t.pickChannel()
	}
	if t.valBtn.Clicked(gtx) {
		t.list.value.toggle()
	}
	lm := a.liveMessages(t.connID)
	hint := ""
	if lm != nil {
		hint = lm.SubjectHint()
		if t.presetBtn.Clicked(gtx) {
			var items []*menuItem
			for _, p := range lm.SubjectPresets(t.schema) {
				items = append(items, &menuItem{icon: icEye, label: p[0], action: func() { t.start(p[1]) }})
			}
			a.overlay = &ContextMenu{app: a, at: a.pointer, items: items, sel: -1}
		}
	}
	s, c := "Not subscribed.", pal.TextDim
	switch {
	case t.err != nil:
		s, c = db.AsError(t.err).Error(), pal.Err
	case t.cancel != nil && !t.open:
		s = "Subscribing…"
	case t.paused:
		s, c = fmt.Sprintf("Paused: %d message(s) skipped.", t.skipped), pal.Warn
	case t.open:
		s, c = "Subscribed: messages appear as they are published (newest first).", pal.Ok
	}
	if t.list.dropped > 0 {
		s += fmt.Sprintf(" The %d oldest were dropped.", t.list.dropped)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return iconText(gtx, th, icEye, 13, pal.TextBright, "Live messages") }),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &t.subjects, hint, true) }),
						layout.Rigid(func(gtx C) D { return iconOnly(gtx, &t.presetBtn, icExpand, 17) }),
						layout.Rigid(layout.Spacer{Width: 4}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.cancel != nil {
								return pillButton(gtx, th, &t.startBtn, icStop, "Stop", pal.Text, pal.Hover)
							}
							return pillButton(gtx, th, &t.startBtn, icRun, "Subscribe", pal.OnAccent, pal.Accent)
						}),
						layout.Rigid(layout.Spacer{Width: 4}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.cancel == nil {
								return D{}
							}
							label := "Pause"
							if t.paused {
								label = "Resume"
							}
							return pillButton(gtx, th, &t.pauseBtn, nil, label, pal.Text, pal.Hover)
						}),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.clearBtn, icClear, "Clear", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.chanBtn, icTree, "Channels…", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "livestatus", fontSans, 11.5, c, s) }),
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(230), gtx.Dp(230)
						return textField(gtx, th, &t.list.filter, "filter these messages", false)
					}),
					layout.Rigid(func(gtx C) D { return valueToggle(gtx, a, &t.valBtn, t.list.value) }),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, t.list.Layout),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			if a.connReadOnly(t.connID) {
				return D{}
			}
			return bg(gtx, pal.Header, func(gtx C) D {
				return layout.Inset{Left: 10, Right: 8, Top: 6, Bottom: 6}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.TextDim, "Publish on  ") }),
						layout.Flexed(0.3, func(gtx C) D { return textField(gtx, th, &t.subject, "channel", true) }),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Flexed(0.7, func(gtx C) D { return textField(gtx, th, &t.payload, "message (Enter to send)", true) }),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.publishBtn, icSend, "Send", pal.Text, pal.Hover) }),
					)
				})
			})
		}),
	)
}
