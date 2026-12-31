//go:build dev && integration

package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/ai"
	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
	"github.com/twoojoo/lumino/internal/secrets"
)

// quick fails when f waits for the locked keyring (unlocked after a while so
// that the test ends anyway).
func quick(t *testing.T, unlock func(), what string, f func()) {
	t.Helper()
	tm := time.AfterFunc(3*time.Second, unlock)
	defer tm.Stop()
	start := time.Now()
	f()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("%s: the interface was blocked for %v by the locked keyring", what, d)
	}
}

// A locked keyring waits for the user: the interface must go on meanwhile.
func TestLockedKeyringDoesNotBlockUI(t *testing.T) {
	if !dbtest.Reachable("127.0.0.1:55432") {
		t.Skip("database not running (make db-up)")
	}
	tg := dbtest.Targets()["postgres"]
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "kr-pg", "keyring pg", true
	h := newHarness(t, []db.Config{cfg}, Options{})
	a := h.a
	cs := a.connState(cfg.ID)
	h.frame()

	unlock := secrets.LockMock()
	quick(t, unlock, "connect", func() { a.connect(cfg.ID, nil); h.frame() })
	if cs.status != stConnecting || a.overlay != nil {
		t.Fatalf("status %v, overlay %T", cs.status, a.overlay)
	}
	unlock()
	h.waitFor("connected", func() bool { return cs.status == stReady })

	// form: the password comes later, what was typed stays
	unlock = secrets.LockMock()
	quick(t, unlock, "form", func() { a.openConnDialog(cfg.ID); h.frame() })
	d := a.overlay.(*ConnDialog)
	d.name.SetText("renamed pg")
	if !d.unsaved() {
		t.Fatal("the change of the name is not seen")
	}
	unlock()
	h.waitFor("password", func() bool { return d.password.Text() == cfg.Password })
	if !d.unsaved() {
		t.Fatal("the change of the name was forgotten")
	}

	unlock = secrets.LockMock()
	d.password.SetText("other")
	quick(t, unlock, "save", func() { d.save(false); h.frame() })
	unlock()
	h.waitFor("saved", func() bool { return d.done })
	if pw, _ := secrets.Get(cfg.ID, secrets.Password); pw != "other" || cs.name() != "renamed pg" {
		t.Fatalf("saved %q %q", pw, cs.name())
	}

	unlock = secrets.LockMock()
	quick(t, unlock, "duplicate", func() { a.duplicateConn(cfg.ID); h.frame() })
	unlock()
	h.waitFor("copy", func() bool {
		c, ok := a.overlay.(*ConnDialog)
		return ok && c.editing != cfg.ID && c.password.Text() == "other"
	})

	// keys of the assistant
	cfgAI := ai.ReadConfig()
	cfgAI.Set("openai", ai.ProviderConfig{APIKey: "sk-test", Model: "m"})
	if err := cfgAI.Save(); err != nil {
		t.Fatal(err)
	}
	unlock = secrets.LockMock()
	quick(t, unlock, "assistant", func() { a.ai = newAIPanel(a); a.overlay = newAISettings(a, a.ai); h.frame() })
	unlock()
	h.waitFor("API key", func() bool { return a.overlay.(*AISettings).apiKey.Text() == "sk-test" })
}

// A proposal goes to a console on the schema it was written for: the same
// table can exist in the schema of the active console.
func TestProposalGoesToItsSchema(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.Header().Set("Content-Type", "text/event-stream")
		delta := `{"role":"assistant","content":"Done"}`
		if n == 1 {
			delta = `{"role":"assistant","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"propose_sql","arguments":"{\"sql\":\"DELETE FROM items\"}"}}]}`
		}
		fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\ndata: [DONE]\n\n", delta)
	}))
	defer srv.Close()
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local sqlite", Driver: "sqlite", File: sqliteFixture(t, 3)}}, Options{Connection: "local sqlite"})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("lite").status == stReady })
	a.ai.cfg.Set("custom", ai.ProviderConfig{BaseURL: srv.URL, Model: "m"})
	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "items", Type: db.ObjTable}, "")
	a.ai.send("empty the table")
	h.waitFor("answer", func() bool { return !a.ai.running })
	var it *chatItem
	for _, x := range a.ai.items {
		if x.kind == chatProposal {
			it = x
		}
	}
	if it == nil {
		t.Fatal("no proposal")
	}
	temp := a.newConsole("lite", "temp", "SELECT 1")
	a.ai.insert(it)
	c := h.console()
	if strings.Contains(temp.ed.Text(), "DELETE") || c.schema != "main" || !strings.Contains(c.ed.Text(), "DELETE FROM items") {
		t.Fatalf("proposal for main inserted in a console on %q", c.schema)
	}
	it.state = 0
	a.ai.insert(it)
	if h.console() != c || strings.Count(c.ed.Text(), "DELETE") != 2 {
		t.Fatal("not inserted in the active console of the same schema")
	}
}

// New consoles start where the active tab is, not in the schema of another
// connection selected in the tree.
func TestNewConsolePlace(t *testing.T) {
	path := sqliteFixture(t, 3)
	h := newHarness(t, []db.Config{
		{ID: "lite", Name: "local sqlite", Driver: "sqlite", File: path},
		{ID: "other", Name: "other sqlite", Driver: "sqlite", File: path},
	}, Options{Connection: "local sqlite"})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("lite").status == stReady })
	a.openObject("lite", db.ObjectRef{Catalog: "cat", Schema: "main", Name: "items", Type: db.ObjTable}, "ddl")
	a.sidebar.rows = []treeRow{{key: "x", connID: "other", ref: db.ObjectRef{Schema: "temp"}}}
	a.sidebar.sel = "x"
	if cat, schema := a.currentPlace(); a.currentConn() != "lite" || cat != "cat" || schema != "main" {
		t.Fatalf("new console of lite on %q %q", cat, schema)
	}
	a.newConsoleIn("lite", "cat", "main", "")
	if cat, schema := a.currentPlace(); cat != "cat" || schema != "main" {
		t.Fatalf("new console on %q %q instead of the one of the active console", cat, schema)
	}
}

// The active tab is restored even with tabs that aren't (activity, logs…).
func TestRestoreActiveTab(t *testing.T) {
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local sqlite", Driver: "sqlite", File: sqliteFixture(t, 3)}}, Options{Connection: "local sqlite"})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil })
	first := h.console()
	first.ed.SetText("SELECT 'first'")
	a.newConsole("lite", "", "SELECT 'second'")
	a.tabs = append([]Tab{&WatchTab{a: a, connID: "lite"}}, a.tabs...)
	a.tabIdx = 1
	a.saveWorkspace()
	b := newApp(Options{}, nil)
	b.restoreTabs()
	if c, ok := b.activeTab().(*ConsoleTab); !ok || c.ed.Text() != "SELECT 'first'" {
		t.Fatalf("active tab %d of %d", b.tabIdx, len(b.tabs))
	}
	a.tabs = a.tabs[1:]
}

// Enter in the pipeline of a change stream restarts it: the end of the old
// stream must not stop the new one.
func TestWatchRestart(t *testing.T) {
	if !dbtest.Reachable("127.0.0.1:55017") {
		t.Skip("database not running (make db-up)")
	}
	tg := dbtest.Targets()["mongo"]
	tg.Schema = "lumino_watch_regress"
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "watch-re", "watch restart", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState(cfg.ID).status == stReady })
	s, err := a.connState(cfg.ID).conn.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetCurrentSchema(context.Background(), tg.Schema); err != nil {
		t.Fatal(err)
	}
	run := func(q string) {
		t.Helper()
		if _, _, err := dbtest.Query(context.Background(), s, q); err != nil {
			t.Fatal(err)
		}
	}
	defer run(`db.dropDatabase()`)
	run(`db.w.insertOne({n: 0})`)

	a.openWatch(cfg.ID, db.ObjectRef{Schema: tg.Schema, Name: "w", Type: db.ObjCollection})
	wt := a.activeTab().(*WatchTab)
	h.waitFor("watching", func() bool { return wt.open })
	wt.filter.OnSubmit()
	h.waitFor("watching again", func() bool { return wt.open || wt.err != nil })
	h.settle(500 * time.Millisecond)
	if wt.cancel == nil || wt.err != nil {
		t.Fatalf("the new stream was stopped with the old one: %v", wt.err)
	}
	run(`db.w.insertOne({_id: "first", n: 1})`)
	h.waitFor("event", func() bool { return len(wt.rs.rows) == 1 })

	// the selected change stays selected when others come before it
	wt.grid.SelectCell(0, 2)
	run(`db.w.insertMany([{_id: "a"}, {_id: "b"}, {_id: "c"}])`)
	h.waitFor("events", func() bool { return len(wt.rs.rows) == 4 })
	r, ok := wt.grid.Selection()
	if !ok || !strings.Contains(fmt.Sprint(wt.rs.rows[r.r0][2]), "first") {
		t.Fatalf("selected row %+v of %v", r, wt.rs.rows)
	}
	if !strings.Contains(fmt.Sprint(wt.rs.rows[0][2]), "c") {
		t.Fatalf("order %v", wt.rs.rows)
	}
}

// fakeConn is a connection whose metadata and messages are scripted.
type fakeConn struct {
	db.Conn
	cat       db.Catalog
	subscribe func(ctx context.Context, ready func(), fn func(db.Message)) error
}

func (c *fakeConn) Catalog() db.Catalog {
	if c.cat != nil {
		return c.cat
	}
	return c.Conn.Catalog()
}
func (c *fakeConn) Subscribe(ctx context.Context, _ string, _ []string, ready func(), fn func(db.Message)) error {
	return c.subscribe(ctx, ready, fn)
}
func (c *fakeConn) Channels(context.Context) ([]db.LiveChannel, error) { return nil, nil }
func (c *fakeConn) PublishStatement(string, string) string             { return "" }
func (c *fakeConn) SubjectHint() string                                { return "" }
func (c *fakeConn) SubjectPresets(string) [][2]string                  { return nil }

type fakeCatalog struct {
	db.Catalog
	table func(ref db.ObjectRef) (*db.TableInfo, error)
}

func (c *fakeCatalog) Table(_ context.Context, ref db.ObjectRef) (*db.TableInfo, error) {
	return c.table(ref)
}

func liteHarness(t *testing.T) (*harness, *connState) {
	h := newHarness(t, []db.Config{{ID: "lite", Name: "local sqlite", Driver: "sqlite", File: sqliteFixture(t, 3)}}, Options{Connection: "local sqlite"})
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState("lite").status == stReady })
	return h, h.a.connState("lite")
}

// The last messages before a subscription fails are shown.
func TestLiveErrorKeepsLastMessages(t *testing.T) {
	h, cs := liteHarness(t)
	cs.conn = &fakeConn{Conn: cs.conn, subscribe: func(ctx context.Context, ready func(), fn func(db.Message)) error {
		ready()
		fn(db.Message{Subject: "orders", Payload: "last words"})
		return errors.New("connection lost")
	}}
	lt := h.a.openLive("lite", "")
	lt.start("orders")
	h.waitFor("error", func() bool { return lt.err != nil })
	h.settle(200 * time.Millisecond)
	if len(lt.list.msgs) != 1 {
		t.Fatalf("%d messages shown, the subscription received 1", len(lt.list.msgs))
	}
}

// A description asked twice at once (tree and menu) that fails can be loaded
// again: the tree must not show it as loading forever.
func TestFailedTableLoadEnds(t *testing.T) {
	h, cs := liteHarness(t)
	release := make(chan struct{})
	cs.conn = &fakeConn{Conn: cs.conn, cat: &fakeCatalog{Catalog: cs.conn.Catalog(), table: func(db.ObjectRef) (*db.TableInfo, error) {
		<-release
		return nil, errors.New("timeout")
	}}}
	ref := db.ObjectRef{Schema: "main", Name: "items", Type: db.ObjTable}
	cs.loadTable(ref, nil)
	failed := false
	cs.loadTable(ref, func(_ *db.TableInfo, err error) { failed = err != nil })
	close(release)
	h.waitFor("failure", func() bool { return failed })
	h.settle(100 * time.Millisecond)
	if cs.loading[tableKey(ref)] || cs.errs[tableKey(ref)] == nil {
		t.Fatalf("still loading: %v, error %v", cs.loading[tableKey(ref)], cs.errs[tableKey(ref)])
	}
}

// Refreshing a catalog forgets the schemas whose objects aren't loaded too.
func TestRefreshCatalogForgetsEverything(t *testing.T) {
	h, cs := liteHarness(t)
	h.settle(300 * time.Millisecond)
	k := metaKey{"cat", "sales"}
	ref := db.ObjectRef{Catalog: "cat", Schema: "sales", Name: "orders", Type: db.ObjTable}
	cs.tables[ref] = &db.TableInfo{}
	cs.completion[k] = map[string][]string{"orders": {"old"}}
	other := "objects:cat\x00broken"
	cs.errs[other] = errors.New("denied")
	cs.completion[metaKey{"cat2", "x"}] = map[string][]string{}
	cs.refreshCatalog("cat")
	if cs.tables[ref] != nil || cs.completion[k] != nil || cs.errs[other] != nil {
		t.Fatalf("stale after the refresh: table %v completion %v error %v", cs.tables[ref], cs.completion[k], cs.errs[other])
	}
	if cs.completion[metaKey{"cat2", "x"}] == nil {
		t.Fatal("another catalog forgotten")
	}
}

// The models of a provider that answers late aren't offered for the one
// selected meanwhile.
func TestModelsOfAnotherProvider(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"slow-model","object":"model"}]}`)
	}))
	defer srv.Close()
	h := newHarness(t, nil, Options{})
	s := newAISettings(h.a, h.a.ai)
	h.a.overlay = s
	s.load("custom")
	s.baseURL.SetText(srv.URL)
	s.fetchModels()
	s.load("ollama")
	if s.loading {
		t.Error("still loading the models of the provider left")
	}
	close(release)
	h.settle(500 * time.Millisecond)
	if len(s.models) != 0 {
		t.Fatalf("models %q offered for %s", s.models, s.sel)
	}
	s.load("custom")
	s.baseURL.SetText(srv.URL)
	s.fetchModels()
	h.waitFor("models", func() bool { return len(s.models) == 1 && !s.loading })
}
