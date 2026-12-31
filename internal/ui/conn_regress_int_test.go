//go:build dev && integration

package ui

import (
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
	h.waitFor("copy", func() bool { c, ok := a.overlay.(*ConnDialog); return ok && c.editing != cfg.ID && c.password.Text() == "other" })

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
