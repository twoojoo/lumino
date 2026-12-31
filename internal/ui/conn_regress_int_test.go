//go:build dev && integration

package ui

import (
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
