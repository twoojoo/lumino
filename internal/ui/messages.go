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

// maxMessages and maxMsgBytes bound the messages kept by a view.
const (
	maxMessages = 10000
	maxMsgBytes = 128 << 20
)

// msgSize is about what a message takes in memory.
func msgSize(m *db.Message) int {
	n := 200 + len(m.ID) + len(m.Subject) + len(m.Reply)
	switch p := m.Payload.(type) {
	case string:
		n += len(p)
	case []byte:
		n += len(p)
	}
	for _, h := range m.Headers {
		n += len(h[0]) + len(h[1])
	}
	return n
}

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
	bytes   int // msgSize of msgs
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
	m.msgs, m.first, m.dropped, m.bytes, m.shown, m.fields = nil, 0, 0, 0, nil, nil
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
		m.bytes += msgSize(&msgs[i])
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
	k := 0 // rows that go away
	x := max(len(m.msgs)-maxMessages, 0)
	for i := range x {
		m.bytes -= msgSize(&m.msgs[i])
	}
	for m.bytes > maxMsgBytes && x < len(m.msgs)-1 { // the last one stays
		m.bytes -= msgSize(&m.msgs[x])
		x++
	}
	if x > 0 {
		for n := m.first; n < m.first+x; n++ {
			delete(m.parsed, n)
		}
		m.msgs = append([]db.Message(nil), m.msgs[x:]...)
		m.first += x
		m.dropped += x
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
	if s := m.grid.sel.norm(); m.grid.hasSel && k > 0 { // the oldest rows went away
		if !m.newest {
			m.grid.sel.r0 -= k
			m.grid.sel.r1 -= k
			s = m.grid.sel.norm()
		}
		if s.r0 < 0 || s.r1 >= len(m.shown) {
			m.grid.hasSel = false // not another message
		}
	}
	if was < 30 && added > 0 && !m.grid.resized {
		m.grid.colW = nil // sized on the headers and on a few messages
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
	for _, h := range x.Headers {
		if strings.Contains(strings.ToLower(h[0]+": "+h[1]), m.text) {
			return true
		}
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
	size int
	lost int
	busy bool
	fn   func(msgs []db.Message, lost int)
}

func (f *feed) push(m db.Message) {
	f.mx.Lock()
	defer f.mx.Unlock()
	f.lost += int(m.Lost)
	if notice := m.ID == "" && m.Subject == "" && m.Payload == nil; !notice {
		f.buf = append(f.buf, m)
		f.size += msgSize(&m)
	}
	for len(f.buf) > maxMessages || f.size > maxMsgBytes && len(f.buf) > 1 {
		f.lost++
		f.size -= msgSize(&f.buf[0])
		f.buf[0] = db.Message{}
		f.buf = f.buf[1:]
	}
	if f.busy {
		return
	}
	f.busy = true
	time.AfterFunc(80*time.Millisecond, func() { f.a.post(f.flush) })
}

// flush shows the messages received so far (UI goroutine).
func (f *feed) flush() {
	f.mx.Lock()
	b, l := f.buf, f.lost
	f.buf, f.size, f.lost, f.busy = nil, 0, 0, false
	f.mx.Unlock()
	if len(b) > 0 || l > 0 {
		f.fn(b, l)
	}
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
	subject         widget.Editor // LogTraits.Subjects
	list            *msgList
	lost            int
	more            bool
	loading         bool
	err             error
	gen             int
	started         bool
	follow          context.CancelFunc
	live            bool // following, and the position is set

	view       int // 0 messages, 1 consumers
	groups     []db.LogConsumer
	pend       []db.PendingMessage
	groupSel   string
	groupGen   int
	infoGen    int
	infoOf     string // consumer of info
	followNext bool   // once the read is over
	groupGrid  *DataGrid
	pendGrid   *DataGrid
	groupErr   error
	info       *db.ConfigInfo // of the consumer, when NoPending
	infoErr    error

	viewBtn, orderBtn                                         [2]widget.Clickable
	readBtn, followBtn, pubBtn, delBtn, trimBtn, valBtn       widget.Clickable
	newGroup, moveGroup, delGroup, ackBtn, refGroup, clearBtn widget.Clickable
	editGroup, pauseGroup, cfgBtn                             widget.Clickable
}

// traits says what the logs of the connection are like.
func (a *App) logTraits(connID string) db.LogTraits {
	if cs := a.connState(connID); cs.conn != nil {
		if d, ok := db.As[db.LogDescriber](cs.conn); ok {
			return d.LogTraits()
		}
	}
	return db.LogTraits{}
}

// consumerNoun names a consumer of the log, whole and short.
func consumerNoun(tr db.LogTraits) (noun, short string) {
	if tr.Consumer != "" {
		return tr.Consumer, tr.Consumer
	}
	return "consumer group", "group"
}

// can reports whether a management statement is available.
func can(tr db.LogTraits, op string) bool {
	switch op {
	case "purge", "pauseConsumer", "resumeConsumer":
		return slices.Contains(tr.Ops, op)
	}
	return !slices.Contains(tr.Missing, op)
}

// show opens the messages (0) or the consumers (1).
func (t *LogTab) show(view int) {
	if t.view = view; view == 1 {
		t.loadGroups()
	}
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
	tr := a.logTraits(connID)
	if tr.Subjects {
		// any payload: it is shown whole
		t.list = newMsgList(a, false, textCols("sequence", "time", "subject", "headers"), func(m *db.Message) []any {
			return []any{m.ID, fmtMsgTime(m.Time), m.Subject, pairs(m.Headers)}
		})
	} else {
		t.list = newMsgList(a, true, textCols("id", "time"), func(m *db.Message) []any { return []any{m.ID, fmtMsgTime(m.Time)} })
	}
	t.list.grid.OnContextMenu = t.list.menu(a, connID, log)
	t.list.grid.OnDeleteRows = func([]int) { t.deleteSelected() }
	for _, e := range []*widget.Editor{&t.from, &t.to, &t.limit, &t.subject} {
		e.SingleLine, e.Submit = true, true
	}
	t.limit.SetText("500")
	noun, _ := consumerNoun(tr)
	t.groupGrid.Empty, t.pendGrid.Empty = "No "+noun+"s", "No pending messages"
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
	return gtx.Focused(&t.from) || gtx.Focused(&t.subject) || gtx.Focused(&t.to) || gtx.Focused(&t.limit) || t.list.focused(gtx) || t.groupGrid.Focused(gtx) || t.pendGrid.Focused(gtx)
}
func (t *LogTab) Dirty() string         { return "" }
func (t *LogTab) State() prefs.TabState { return prefs.TabState{} }
func (t *LogTab) Disconnected() {
	t.gen++
	t.groupGen++
	t.infoGen++
	t.loading = false
	t.unfollow()
}
func (t *LogTab) Dispose() { t.Disconnected() }
func (t *LogTab) stopTab() { t.unfollow() }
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
	t.live, t.followNext = false, false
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
	q := db.LogQuery{From: t.from.Text(), To: t.to.Text(), Oldest: !t.list.newest, Limit: min(n, maxMessages), Subject: strings.TrimSpace(t.subject.Text())}
	t.unfollow()
	t.gen++
	gen := t.gen
	t.loading, t.err, t.lost = true, nil, 0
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
			if t.followNext {
				t.followNext = false
				t.startFollow()
			}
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
	if t.loading { // its result would replace the messages followed
		t.followNext = true
		return
	}
	t.list.newest = true
	ctx, cancel := context.WithCancel(context.Background())
	t.follow, t.err = cancel, nil
	f := &feed{a: a, fn: func(m []db.Message, lost int) {
		if ctx.Err() == nil {
			t.list.add(m)
			t.lost += lost
		}
	}}
	ready := func() { a.post(func() { t.live = ctx.Err() == nil }) }
	subject := strings.TrimSpace(t.subject.Text())
	sf, _ := db.As[db.SubjectFollower](a.connState(t.connID).conn)
	go func() {
		var err error
		if sf != nil && subject != "" {
			err = sf.FollowSubject(ctx, t.schema, t.log, subject, ready, f.push)
		} else {
			err = ml.FollowLog(ctx, t.schema, t.log, ready, f.push)
		}
		a.post(func() {
			if ctx.Err() == nil {
				f.flush() // the last messages before the error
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
	tr := a.logTraits(t.connID)
	t.groupGen++
	gen := t.groupGen
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		g, err := ml.LogConsumers(ctx, t.schema, t.log)
		a.post(func() {
			if gen != t.groupGen {
				return
			}
			t.groups, t.groupErr = g, err
			m := &sliceModel{cols: textCols("group", "consumers", "pending", "not delivered yet", "last delivered")}
			for i := 1; i < 4; i++ {
				m.cols[i].Kind = db.KindInt
			}
			if tr.NoPending != "" {
				m = &sliceModel{cols: textCols("consumer", "not delivered yet", "waiting for an ack", "redelivered", "last delivered", "clients waiting", "state")}
				for i := 1; i < 6; i++ {
					m.cols[i].Kind = db.KindInt
				}
			}
			for _, x := range g {
				var lag any
				if x.Lag >= 0 {
					lag = x.Lag
				}
				if tr.NoPending != "" {
					m.rows = append(m.rows, []any{x.Name, lag, x.Pending, x.Redelivered, x.Position, x.Consumers, x.State})
					continue
				}
				m.rows = append(m.rows, []any{x.Name, x.Consumers, x.Pending, lag, x.Position})
			}
			t.groupGrid.SetModel(m)
			if i := slices.IndexFunc(g, func(x db.LogConsumer) bool { return x.Name == t.groupSel }); i >= 0 {
				if s, ok := t.groupGrid.Selection(); !ok || s.r1 != i { // the same one, on another row
					t.groupGrid.SelectCell(i, s.c0)
				}
			} else {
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
	if a.logTraits(t.connID).NoPending != "" {
		t.loadInfo()
		return
	}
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

// loadInfo describes the selected consumer, where its messages can't be
// listed.
func (t *LogTab) loadInfo() {
	a, ca, g := t.a, t.a.configAdmin(t.connID), t.groupSel
	t.infoGen++
	gen := t.infoGen
	if t.infoOf != g || ca == nil {
		t.info, t.infoErr, t.infoOf = nil, nil, g
	}
	if ca == nil || g == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		info, err := ca.ReadConfig(ctx, db.ConfigConsumer, t.log, g)
		a.post(func() {
			if gen == t.infoGen {
				t.info, t.infoErr = info, err
			}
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
	if a := t.a; a.logTraits(t.connID).Subjects {
		m := db.Message{}
		if s := t.list.selected(); len(s) > 0 {
			m = *s[0]
		} else if n := len(t.list.msgs); n > 0 {
			m = t.list.msgs[n-1]
		}
		if _, text := m.Payload.(string); !text || msgSize(&m) > 64<<10 {
			m.Payload = ""
		}
		// a repeated id would be dropped as a duplicate, a rollup would delete
		m.Headers = slices.DeleteFunc(slices.Clone(m.Headers), func(h [2]string) bool {
			return slices.ContainsFunc(a.logTraits(t.connID).Control, func(pre string) bool {
				return len(h[0]) >= len(pre) && strings.EqualFold(h[0][:len(pre)], pre)
			})
		})
		t.publishDialog(m, "")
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

// publishDialog edits a message to publish; it comes back with it when it
// isn't published.
func (t *LogTab) publishDialog(m db.Message, why string) {
	a := t.a
	f := a.newMessageDialog("Publish to "+t.display(), "The server confirms that a stream stored the message.", m, func(m db.Message) error {
		p, ok := db.As[db.MessagePublisher](a.connState(t.connID).conn)
		if !ok {
			return db.ErrNotSupported
		}
		st, err := p.MessageStatement(m, true)
		if err == nil {
			a.reviewRunWith(t.connID, t.schema, "Publish on "+m.Subject, st, runHooks{done: t.changed, cancelled: func() { t.publishDialog(m, "") },
				failed: func(err error) { t.publishDialog(m, db.AsError(err).Error()) }})
		}
		return err
	})
	f.err = why
	switch {
	case why != "" && a.overlay != nil:
		a.pushOverlay(f)
	default:
		a.overlay = f
	}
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
	if can(t.a.logTraits(t.connID), "purge") {
		t.a.overlay = newFormDialog(t.a, nil, "Purge "+t.display(), "Deletes messages for good. Without conditions, all of them.", func(v []string) error {
			title := "Purge " + t.display()
			if v[0]+v[1]+v[2] == "" {
				title = "Delete all the messages of " + t.display()
			}
			return t.run(title, t.read, "purge", v...)
		}, plainField("Only this subject", "all, or orders.* events.>", strings.TrimSpace(t.subject.Text()), false),
			plainField("Only before this sequence", "", "", false), plainField("Except the last messages (how many to keep)", "", "", false))
		return
	}
	t.a.overlay = newFormDialog(t.a, nil, "Trim "+t.display(), "Deletes the oldest messages.", func(v []string) error {
		return t.run("Trim the messages", t.read, "trim", v[0])
	}, plainField("Messages to keep", "1000", "", false))
}

func (t *LogTab) groupDialog(create bool) {
	noun, _ := consumerNoun(t.a.logTraits(t.connID))
	if !t.a.allowMutation(t.connID, "Changing "+noun+"s") {
		return
	}
	if ca := t.a.configAdmin(t.connID); ca != nil {
		if create {
			t.a.openConfig(t.connID, db.ConfigConsumer, t.log, "", t.loadGroups)
			return
		}
		if t.groupSel == "" {
			t.a.flash("Select a "+noun+" first", false)
			return
		}
		g := t.groupSel
		t.a.overlay = newFormDialog(t.a, nil, "Start "+g+" again", "The "+noun+" delivers again the messages from this one on, also the ones acknowledged already. Needs a recent server.",
			func(v []string) error { return t.run("Move the "+noun+" "+g, t.loadGroups, "setPosition", g, v[0]) },
			plainField("Sequence", "1", "", false))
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

// paused reports whether the selected consumer is paused.
func (t *LogTab) paused() bool {
	for _, g := range t.groups {
		if g.Name == t.groupSel {
			return strings.Contains(g.State, "paused")
		}
	}
	return false
}

func (t *LogTab) pause() {
	g := t.groupSel
	if !t.a.allowMutation(t.connID, "Pausing") {
		return
	}
	switch {
	case g == "":
		t.a.flash("Select a consumer first", false)
	case t.paused():
		t.flashErr(t.run("Resume "+g, t.loadGroups, "resumeConsumer", g))
	default:
		t.a.overlay = newFormDialog(t.a, nil, "Pause "+g, "No message is delivered until the end of the pause.", func(v []string) error {
			return t.run("Pause "+g, t.loadGroups, "pauseConsumer", g, v[0])
		}, plainField("For how long, or until", "30m, 2h, 2026-01-31 10:00", "1h", false))
	}
}

func (t *LogTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	tr := a.logTraits(t.connID)
	noun, _ := consumerNoun(tr)
	if t.cfgBtn.Clicked(gtx) {
		a.openConfig(t.connID, db.ConfigLog, "", t.log, nil)
	}
	for _, e := range []*widget.Editor{&t.from, &t.to, &t.limit, &t.subject} {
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
							return iconText(gtx, th, icLogs, 13, pal.TextBright, strings.TrimSpace(t.schema+"  "+t.display()))
						}),
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
						layout.Rigid(func(gtx C) D {
							return segmented(gtx, th, t.viewBtn[:], []string{"Messages", upper(noun[:1]) + noun[1:] + "s"}, t.view)
						}),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D {
							if t.view == 1 || a.connReadOnly(t.connID) {
								return D{}
							}
							add, trim := "Add…", "Trim…"
							if tr.Subjects {
								add = "Publish…"
							}
							if can(tr, "purge") {
								trim = "Purge…"
							}
							return layout.Flex{}.Layout(gtx,
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.pubBtn, icSend, add, pal.Text, colorNRGBA{}) }),
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delBtn, icRowDel, "Delete…", pal.Text, colorNRGBA{}) }),
								layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.trimBtn, icClear, trim, pal.Text, colorNRGBA{}) }),
							)
						}),
						layout.Rigid(func(gtx C) D {
							if a.configAdmin(t.connID) == nil {
								return D{}
							}
							return pillButton(gtx, th, &t.cfgBtn, icSettings, "Configuration…", pal.Text, colorNRGBA{})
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
		if t.lost > 0 {
			status += fmt.Sprintf(" %d could not be shown: they came too fast, or were removed first.", t.lost)
		}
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
				subject := layout.Rigid(func(gtx C) D { return D{} })
				if a.logTraits(t.connID).Subjects {
					subject = layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &t.subject, "subject: all, or orders.*", true) })
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					subject, name("From"), field(&t.from, "the first", 130), name("to"), field(&t.to, "the last", 130), name("limit"), field(&t.limit, "500", 64),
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
	tr := a.logTraits(t.connID)
	_, short := consumerNoun(tr)
	if t.delGroup.Clicked(gtx) && a.allowMutation(t.connID, "Deleting a "+short) {
		t.flashErr(t.run("Delete the "+short+" "+t.groupSel, t.loadGroups, "deleteConsumer", t.groupSel))
	}
	if t.pauseGroup.Clicked(gtx) {
		t.pause()
	}
	if t.editGroup.Clicked(gtx) {
		if t.groupSel == "" {
			a.flash("Select a "+short+" first", false)
		} else {
			a.openConfig(t.connID, db.ConfigConsumer, t.log, t.groupSel, t.loadGroups)
		}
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
						layout.Rigid(func(gtx C) D {
							return pillButton(gtx, th, &t.newGroup, icAdd, "New "+short+"…", pal.Text, colorNRGBA{})
						}),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.moveGroup, icForward, "Move…", pal.Text, colorNRGBA{}) }),
						layout.Rigid(func(gtx C) D {
							if !can(tr, "pauseConsumer") {
								return D{}
							}
							if t.paused() {
								return pillButton(gtx, th, &t.pauseGroup, icRun, "Resume", pal.Text, colorNRGBA{})
							}
							return pillButton(gtx, th, &t.pauseGroup, icHistory, "Pause…", pal.Text, colorNRGBA{})
						}),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delGroup, icDelete, "Delete…", pal.Text, colorNRGBA{}) }))
				}
				if a.configAdmin(t.connID) != nil {
					ch = append(ch, layout.Rigid(func(gtx C) D {
						return pillButton(gtx, th, &t.editGroup, icSettings, "Its configuration…", pal.Text, colorNRGBA{})
					}))
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx, ch...)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(0.45, t.groupGrid.Layout),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			if tr.NoPending != "" {
				return D{}
			}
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
		layout.Flexed(0.55, func(gtx C) D {
			if tr.NoPending != "" {
				return t.layoutInfo(gtx, tr.NoPending)
			}
			return t.pendGrid.Layout(gtx)
		}),
	)
}

// layoutInfo shows the state of the selected consumer.
func (t *LogTab) layoutInfo(gtx C, note string) D {
	a, th := t.a, t.a.th
	gtx.Constraints.Min = gtx.Constraints.Max
	return inset(12).Layout(gtx, func(gtx C) D {
		gtx.Constraints.Min.Y = 0
		switch {
		case t.groupSel == "":
			return lbl(gtx, th, fontSans, 12, pal.TextDim, "Select a consumer to see its state")
		case t.infoErr != nil:
			return a.selText(gtx, "coninfo", fontMono, 12, pal.Err, db.AsError(t.infoErr).Error(), 0)
		case t.info == nil:
			return lbl(gtx, th, fontSans, 12, pal.TextDim, "Loading…")
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontBold, 13, pal.TextBright, t.groupSel) }),
			layout.Rigid(layout.Spacer{Height: 8}.Layout),
			layout.Rigid(func(gtx C) D { return a.factLines(gtx, "con/"+t.groupSel, t.info.Facts) }),
			layout.Rigid(func(gtx C) D {
				if t.info.Warning == "" {
					return D{}
				}
				return layout.Inset{Top: 6}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.Warn, t.info.Warning) })
			}),
			layout.Rigid(func(gtx C) D {
				return layout.Inset{Top: 6}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.TextDim, note) })
			}),
		)
	})
}

// headerLines writes headers for a text field, one per line.
func headerLines(l [][2]string) string { return joinPairs(l, "\n") }

func parseHeaders(s string) ([][2]string, error) {
	var out [][2]string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("header %q: write name: value", l)
		}
		out = append(out, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
	}
	return out, nil
}

// messageDialog writes a message with its headers.
func (a *App) newMessageDialog(title, note string, m db.Message, submit func(db.Message) error) *FormDialog {
	payload, _ := m.Payload.(string)
	f := newFormDialog(a, db.GenericSQL, title, note, func(v []string) error {
		h, err := parseHeaders(v[1])
		if err != nil {
			return err
		}
		if strings.TrimSpace(v[0]) == "" {
			return errors.New("type the subject")
		}
		return submit(db.Message{Subject: strings.TrimSpace(v[0]), Headers: h, Payload: v[2]})
	}, plainField("Subject", "orders.new", m.Subject, false), multiField("Headers (name: value, one per line)", headerLines(m.Headers)), multiField("Payload", payload))
	f.fields[1].height = 70
	f.fields[1].code.setPlain()
	if looksJSON(payload) {
		f.fields[2].code.setJSON()
	} else {
		f.fields[2].code.setPlain()
	}
	return f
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
	headers    [][2]string // of the messages sent
	asking     bool        // a request waits for its answers
	headBtn    widget.Clickable
	askBtn     widget.Clickable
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
	if a.logTraits(connID).Subjects {
		t.list = newMsgList(a, false, textCols("time", "subject", "reply to", "headers"), func(m *db.Message) []any {
			row := []any{m.Time.Local().Format("15:04:05.000"), m.Subject, m.Reply, pairs(m.Headers)}
			if m.ID != "" { // see request
				row[1], row[2] = "answer to "+m.ID, ""
			}
			return row
		})
	} else {
		t.list = newMsgList(a, false, textCols("time", "channel"), func(m *db.Message) []any {
			return []any{m.Time.Local().Format("15:04:05.000"), m.Subject}
		})
	}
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
				f.flush() // the last messages before the error
				t.stop()
				t.err = err
			}
		})
	}()
}

// noun names what messages are published on.
func (t *LiveTab) noun() string {
	if t.a.logTraits(t.connID).Subjects {
		return "subject"
	}
	return "channel"
}

func (t *LiveTab) publish() {
	a := t.a
	lm := a.liveMessages(t.connID)
	s := strings.TrimSpace(t.subject.Text())
	if lm == nil || !a.allowMutation(t.connID, "Publishing") {
		return
	}
	if s == "" {
		a.flash("Type the "+t.noun()+" to publish on", true)
		return
	}
	st := lm.PublishStatement(s, t.payload.Text())
	if p, ok := db.As[db.MessagePublisher](a.connState(t.connID).conn); ok {
		var err error
		if st, err = p.MessageStatement(db.Message{Subject: s, Payload: t.payload.Text(), Headers: t.headers}, false); err != nil {
			a.flash(err.Error(), true)
			return
		}
	}
	if a.connProtected(t.connID) {
		a.reviewRunIn(t.connID, t.schema, "Publish on "+s, st, "", nil)
		return
	}
	conn := a.connState(t.connID).conn
	counts := t.noun() == "channel" // the answer is the number of subscribers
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
			if counts && n != "" && n != "0" { // nodes of a cluster count only their own
				msg += ": " + n + " subscriber(s)"
			}
			a.flash(msg, false)
		})
	}()
}

// request sends the message and lists its answers with the others.
func (t *LiveTab) request(wait time.Duration, limit int) {
	a := t.a
	rq, ok := db.As[db.Requester](a.connState(t.connID).conn)
	m := db.Message{Subject: strings.TrimSpace(t.subject.Text()), Payload: t.payload.Text(), Headers: t.headers}
	switch {
	case !ok || t.asking || !a.allowMutation(t.connID, "Requests"):
		return
	case m.Subject == "":
		a.flash("Type the "+t.noun()+" of the request", true)
		return
	}
	send := func() {
		t.asking = true
		a.flash("Request sent to "+m.Subject+"…", false)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), wait+10*time.Second)
			defer cancel()
			start, n, first := time.Now(), 0, time.Duration(0)
			f := &feed{a: a, fn: func(l []db.Message, lost int) {
				if !t.disposed {
					t.list.add(l)
					t.list.dropped += lost
				}
			}}
			err := rq.Request(ctx, m, wait, limit, func(x db.Message) {
				if n++; n == 1 {
					first = time.Since(start)
				}
				x.ID = m.Subject
				f.push(x)
			})
			a.post(func() {
				t.asking = false
				switch {
				case err != nil:
					a.flash("Request: "+db.AsError(err).Error(), true)
				case n == 0:
					a.flash(fmt.Sprintf("No answer from %s in %s", m.Subject, fmtDur(wait)), true)
				default:
					a.flash(fmt.Sprintf("%d answer(s) from %s, the first in %s", n, m.Subject, fmtDur(first)), false)
				}
			})
		}()
	}
	if !a.connProtected(t.connID) {
		send()
		return
	}
	c := newConfirm(a, "Send the request?", "A request is a message published on "+m.Subject+": what it does depends on who receives it. The API of the server is made of requests too, also to delete.", false, func(bool) { send() })
	c.okLabel, c.prodCtx, c.typeName = "Send", a.connState(t.connID).name(), a.connState(t.connID).name()
	a.overlay = c
}

func (t *LiveTab) requestMenu() {
	t.a.overlay = &ContextMenu{app: t.a, at: t.a.pointer, sel: -1, items: []*menuItem{
		{icon: icSend, label: "Request, the first answer", hint: "5 s", action: func() { t.request(5*time.Second, 1) }},
		{icon: icSend, label: "Request, all the answers", hint: "3 s", action: func() { t.request(3*time.Second, 1000) }},
	}}
}

func (t *LiveTab) editHeaders() {
	f := newFormDialog(t.a, db.GenericSQL, "Headers of the messages sent", "", func(v []string) (err error) {
		h, err := parseHeaders(v[0])
		if err == nil {
			t.headers = h
		}
		return err
	}, multiField("name: value, one per line", headerLines(t.headers)))
	f.fields[0].code.setPlain()
	f.fields[0].height = 110
	f.okLabel = "OK"
	t.a.overlay = f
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
				a.flash("Subscribers: "+err.Error(), true)
				return
			}
			if len(cs) == 0 {
				a.flash("No "+t.noun()+" has subscribers now", false)
				return
			}
			items := make([]string, len(cs))
			for i, c := range cs {
				items[i] = fmt.Sprintf("%s  ·  %d subscriber(s)", c.Name, c.Subscribers)
			}
			p := newPicker(a, upper(t.noun()[:1])+t.noun()[1:]+"s with subscribers", items, false, nil)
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
	if t.askBtn.Clicked(gtx) {
		t.requestMenu()
	}
	if t.headBtn.Clicked(gtx) {
		t.editHeaders()
	}
	noun := t.noun()
	_, asks := db.As[db.Requester](a.connState(t.connID).conn)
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
		s += fmt.Sprintf(" %d not kept: the oldest, or too fast to be shown.", t.list.dropped)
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
						layout.Rigid(func(gtx C) D {
							return pillButton(gtx, th, &t.chanBtn, icTree, upper(noun[:1])+noun[1:]+"s…", pal.Text, colorNRGBA{})
						}),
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
						layout.Flexed(0.3, func(gtx C) D { return textField(gtx, th, &t.subject, noun, true) }),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Flexed(0.7, func(gtx C) D { return textField(gtx, th, &t.payload, "message (Enter to send)", true) }),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Rigid(func(gtx C) D {
							if !asks {
								return D{}
							}
							label := "Headers…"
							if n := len(t.headers); n > 0 {
								label = fmt.Sprintf("Headers (%d)…", n)
							}
							return pillButton(gtx, th, &t.headBtn, nil, label, pal.Text, colorNRGBA{})
						}),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.publishBtn, icSend, "Send", pal.Text, pal.Hover) }),
						layout.Rigid(func(gtx C) D {
							if !asks {
								return D{}
							}
							label := "Request…"
							if t.asking {
								label = "Waiting…"
							}
							return layout.Inset{Left: 4}.Layout(gtx, func(gtx C) D { return pillButton(gtx, th, &t.askBtn, icForward, label, pal.Text, pal.Hover) })
						}),
					)
				})
			})
		}),
	)
}
