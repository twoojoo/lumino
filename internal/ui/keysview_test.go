package ui

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// fakeKeys is a connection with one hash of 1000 fields; reads wait for
// release when it is set.
type fakeKeys struct {
	db.Conn
	db.KeyBrowser
	release chan bool
	filters []string
	fail    error
}

func (f *fakeKeys) DisplayKey(k string) string { return k }
func (f *fakeKeys) KeySeparator() string       { return ":" }
func (f *fakeKeys) Language() db.Language      { return nil }
func (f *fakeKeys) KeyTypes() []db.KeyType {
	return []db.KeyType{{Name: "hash", Label: "Hash", Columns: []db.Column{{Name: "field", Kind: db.KindText}, {Name: "value", Kind: db.KindText}},
		EditCols: []int{0, 1}, Insert: true, Delete: true, Creates: true, Filter: true}}
}

func (f *fakeKeys) ReadKey(_ context.Context, _, key, filter, cursor string, n int) (*db.KeyContent, error) {
	if f.release != nil {
		<-f.release
	}
	f.filters = append(f.filters, filter)
	if f.fail != nil {
		return nil, f.fail
	}
	from, _ := strconv.Atoi(cursor)
	kc := &db.KeyContent{Info: db.KeyInfo{Key: key, Type: "hash", TTL: db.NoTTL}, Columns: f.KeyTypes()[0].Columns, Total: 1000}
	for i := from; i < min(from+n, 1000); i++ {
		kc.Rows = append(kc.Rows, db.Row{"f" + strconv.Itoa(i), "v"})
	}
	if from+n < 1000 {
		kc.Cursor = strconv.Itoa(from + n)
	}
	return kc, nil
}

// testKeys opens a key of a fake connection.
func testKeys(t *testing.T) (*App, *fakeKeys, *keyDetail, func(string, func() bool)) {
	t.Helper()
	t.Setenv("LUMINO_CONFIG_DIR", t.TempDir())
	a := newApp(Options{}, nil)
	f := &fakeKeys{}
	cs := a.connState("fake")
	cs.conn, cs.status = f, stReady
	wait := func(what string, cond func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
			if a.drain(); time.Now().After(end) {
				t.Fatalf("timeout: %s", what)
			}
		}
	}
	k := &KeysTab{a: a, connID: "fake", schema: "db0", keys: map[string]*keyEntry{}, sel: map[string]bool{}, expanded: map[string]bool{}}
	k.detail = newKeyDetail(k)
	d := k.detail
	d.open("h")
	wait("first page", func() bool { return !d.loading })
	if d.err != nil || d.data.Rows() != keyPageSize {
		t.Fatalf("%v", d.err)
	}
	return a, f, d, wait
}

func TestKeyDetailPaging(t *testing.T) {
	_, f, d, wait := testKeys(t)
	// rows being written don't move
	d.addRow()
	if d.grid.OnNearEnd(); d.loading {
		t.Fatal("more rows read under an inserted one")
	}
	d.revert()
	// neither when the edit starts while the page is read
	f.release = make(chan bool)
	d.grid.OnNearEnd()
	if !d.loading {
		t.Fatal("no more rows")
	}
	d.addRow()
	f.release <- true
	wait("page", func() bool { return !d.loading })
	if n := len(d.data.rs.rows); n != keyPageSize {
		t.Fatalf("%d rows under the inserted one", n)
	}
	d.revert()
	f.release = nil
	// a failed page keeps what is shown and its changes
	d.setText(1, 1, "changed", false)
	f.fail = errors.New("broken")
	d.grid.OnNearEnd()
	wait("failed page", func() bool { return !d.loading })
	if d.err != nil || d.data.pending() != 1 || d.data.Rows() != keyPageSize {
		t.Fatalf("%v, %d pending", d.err, d.data.pending())
	}
}

func TestKeyDetailFilter(t *testing.T) {
	_, f, d, wait := testKeys(t)
	// typed, not searched yet: the next page is of the rows shown
	d.filter.SetText("other")
	d.grid.OnNearEnd()
	wait("page", func() bool { return !d.loading })
	if f.filters[len(f.filters)-1] != "" || d.data.Rows() != 1000 {
		t.Fatalf("%q, %d rows", f.filters, d.data.Rows())
	}
	d.read(false)
	wait("search", func() bool { return !d.loading })
	if f.filters[len(f.filters)-1] != "other" {
		t.Fatalf("%q", f.filters)
	}
}

func TestKeyDetailReload(t *testing.T) {
	_, f, d, wait := testKeys(t)
	f.release = make(chan bool)
	d.read(false)
	if d.editable(0, 1) {
		t.Fatal("rows about to be replaced can be edited")
	}
	d.addRow()
	d.deleteRows([]int{0})
	if d.pending() != 0 {
		t.Fatal("changes made on rows about to be replaced")
	}
	f.release <- true
	wait("reload", func() bool { return !d.loading })
	if !d.editable(0, 1) {
		t.Fatal("not editable after the reload")
	}
}

func (f *fakeKeys) KeyStatements(db.KeyEdit) ([]string, error) { return []string{"EDIT"}, nil }
func (f *fakeKeys) ApplyKeyEdit(context.Context, db.KeyEdit) error {
	return db.ErrKeyPartial
}

// a partly applied edit isn't offered again: the key is read again.
func TestKeyDetailPartial(t *testing.T) {
	a, f, d, wait := testKeys(t)
	d.setText(0, 1, "changed", false)
	reads := len(f.filters)
	d.save()
	r, ok := a.overlay.(*SQLReview)
	if !ok {
		t.Fatalf("%T", a.overlay)
	}
	r.apply()
	wait("save", func() bool { return !d.saving && !d.loading && len(f.filters) > reads })
	if d.pending() != 0 {
		t.Fatal("the changes are still there")
	}
}

func TestLiveTabDisposed(t *testing.T) {
	a, _, _, _ := testKeys(t)
	l := &LiveTab{a: a, connID: "fake"}
	l.Dispose()
	l.start("x")
	if l.cancel != nil || l.open {
		t.Fatal("a closed tab subscribed")
	}
}

type fakeMonitor struct {
	fakeKeys
	ops []db.Operation
}

func (f *fakeMonitor) ServerStats(context.Context) (*db.ServerStats, error) {
	return &db.ServerStats{}, nil
}
func (f *fakeMonitor) Operations(context.Context, bool) ([]db.Operation, error) {
	return append([]db.Operation(nil), f.ops...), nil
}

// the selection follows its operation when the rows change.
func TestMonitorSelection(t *testing.T) {
	a, _, _, wait := testKeys(t)
	f := &fakeMonitor{ops: []db.Operation{{ID: "a", Seconds: 3}, {ID: "b", Seconds: 2}}}
	a.connState("fake").conn = f
	m := &MonitorTab{a: a, connID: "fake", grid: newDataGrid(a), repGrid: newDataGrid(a), rates: map[string]float64{}}
	read := func() {
		m.refresh()
		wait("operations", func() bool { return !m.loading })
	}
	read()
	m.grid.SelectCell(1, 0) // b
	f.ops = []db.Operation{{ID: "c", Seconds: 9}, {ID: "a", Seconds: 4}, {ID: "b", Seconds: 3}}
	read()
	if s, ok := m.grid.Selection(); !ok || m.ops[s.r1].ID != "b" {
		t.Fatalf("%+v %v", s, ok)
	}
	f.ops = f.ops[:2]
	read()
	if s, ok := m.grid.Selection(); ok {
		t.Fatalf("another operation is selected: %+v", s)
	}
}

// TestMsgListTrimSelection: when the selected message leaves the list, no
// other one gets selected.
func TestMsgListTrimSelection(t *testing.T) {
	for _, newest := range []bool{true, false} {
		a, _, _, _ := testKeys(t)
		m := newMsgList(a, false, textCols("subject"), func(x *db.Message) []any { return []any{x.Subject} })
		m.newest = newest
		fill := func(n int) {
			l := make([]db.Message, n)
			for i := range l {
				l[i] = db.Message{Subject: "s", Payload: "x"}
			}
			m.add(l)
		}
		fill(maxMessages)
		oldest, last := 0, maxMessages-1
		if newest {
			oldest, last = last, oldest
		}
		m.grid.SelectCell(last, 0)
		_, id, _ := m.at(last)
		fill(3)
		s, ok := m.grid.Selection()
		if _, now, _ := m.at(s.r0); !ok || now != id {
			t.Errorf("newest %v: message %d, was %d", newest, now, id)
		}
		m.grid.SelectCell(oldest, 0)
		fill(1)
		if s, ok := m.grid.Selection(); ok {
			t.Errorf("newest %v: row %d selected", newest, s.r0)
		}
	}
}
