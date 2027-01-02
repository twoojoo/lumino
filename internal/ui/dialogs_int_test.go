//go:build dev && integration

package ui

import (
	"testing"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
)

// A new connection starts from the choice of the database: a pasted URL or the
// name typed and Enter lead to the filled form.
func TestUIConnPicker(t *testing.T) {
	h := newHarness(t, nil, Options{})
	open := func() *ConnDialog {
		h.a.openConnDialog("")
		h.frame()
		h.frame()
		d := h.a.overlay.(*ConnDialog)
		if !d.picking || !h.r.Source().Focused(&d.urlEd) {
			t.Fatal("the form doesn't start from the search of a database")
		}
		return d
	}
	d := open()
	h.events(key.EditEvent{Text: "mysql://app:secret@db.example.com:3307/shop"})
	if d.picking || d.info().ID != "mysql" || d.host.Text() != "db.example.com" || d.port.Text() != "3307" ||
		d.user.Text() != "app" || d.password.Text() != "secret" || d.database.Text() != "shop" {
		t.Fatalf("pasted URL: picking %v, %s %q:%q/%q, error %q", d.picking, d.info().ID, d.host.Text(), d.port.Text(), d.database.Text(), d.err)
	}
	d = open()
	h.events(key.EditEvent{Text: "sqli"})
	h.press(key.NameReturn)
	if d.picking || d.info().ID != "sqlite" {
		t.Fatalf("typed name: picking %v, %s", d.picking, d.info().ID)
	}
	// the sections follow the database
	if s := d.sections(); s[secTLS] || s[secSSH] {
		t.Fatalf("SQLite sections: %v", s)
	}
}

// Sections mark what is set, and saving keeps what isn't shown.
func TestUIConnSections(t *testing.T) {
	cfg := db.Config{ID: "s", Name: "s", Driver: "postgres", Host: "127.0.0.1", Port: 55432,
		SSH: &db.SSHConfig{Host: "bastion", User: "deploy", Auth: "agent"}, TLS: db.TLSConfig{Mode: "verify-full", ServerName: "x"}, InitSQL: "SELECT 1"}
	h := newHarness(t, []db.Config{cfg}, Options{})
	h.a.openConnDialog("s")
	d := h.a.overlay.(*ConnDialog)
	h.frame()
	for i := range secCount {
		if want := i == secTLS || i == secSSH || i == secAdvanced; d.customized(i) != want {
			t.Errorf("section %d marked: %v", i, !want)
		}
		d.railBtns[i].Click()
		h.frame()
		if d.section != i {
			t.Errorf("section %d not shown", i)
		}
	}
	d.saveBtn.Click()
	h.waitFor("saved", func() bool { return h.a.overlay == nil })
	c, _ := h.a.prefs.Conn("s")
	if c.SSH == nil || *c.SSH != *cfg.SSH || c.TLS != cfg.TLS || c.InitSQL != cfg.InitSQL || c.Port != cfg.Port {
		t.Fatalf("saved %+v", c)
	}
}

// Preferences have no Save: numbers are stored when their field is left,
// never an invalid one.
func TestUIPrefsNumbers(t *testing.T) {
	h := newHarness(t, nil, Options{})
	p := newPrefsPanel(h.a)
	h.a.overlay = p
	p.section = 1
	h.frame()
	focus := func(tag any) { h.r.Source().Execute(key.FocusCmd{Tag: tag}); h.frame(); h.frame() }
	focus(&p.fetch)
	p.fetch.SetText("700")
	h.frame()
	if h.a.prefs.Fetch() != 500 {
		t.Fatal("saved while typing")
	}
	focus(&p.notif)
	focus(nil)
	if h.a.prefs.Fetch() != 700 {
		t.Fatalf("rows per page %d, want 700", h.a.prefs.Fetch())
	}
	p.fetch.SetText("7")
	p.d.close.Click()
	h.frame()
	if h.a.prefs.Fetch() != 700 || p.err == "" || h.a.overlay == nil {
		t.Fatalf("invalid number: saved %d, error %q", h.a.prefs.Fetch(), p.err)
	}
}
