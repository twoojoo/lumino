//go:build dev && integration

package ui

import (
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
	"github.com/twoojoo/lumino/internal/update"
)

// The update dialog in its states; the download page opens only for copies
// that can't be updated in place.
func TestUIUpdateDialog(t *testing.T) {
	var opened []string
	old := openURL
	openURL = func(u string) error { opened = append(opened, u); return nil }
	defer func() { openURL = old }()

	h := newHarness(t, nil, Options{})
	u := &h.a.upd
	u.rel = &update.Release{Version: "9.9.9", Notes: "## What's Changed\n* A faster grid\n* A new theme"}
	u.plan = update.Plan{Kind: update.KindDeb, Target: "/usr/bin/lumino"}
	h.settle(200 * time.Millisecond)
	h.a.updBtn.Click()
	h.settle(200 * time.Millisecond)
	d, ok := h.a.overlay.(*UpdateDialog)
	if !ok {
		t.Fatalf("overlay is %T", h.a.overlay)
	}
	h.shot("update-package")
	// the release has no files: the update fails before asking anything
	d.installBtn.Click()
	h.waitFor("error", func() bool { return u.err != "" })
	h.settle(200 * time.Millisecond)
	h.shot("update-failed")
	if len(opened) != 0 {
		t.Errorf("opened %q", opened)
	}
	u.err, u.downloading, u.done, u.total = "", true, 5<<20, 5<<20
	h.settle(200 * time.Millisecond)
	h.shot("update-password")

	*u = updState{rel: u.rel, plan: update.Plan{Reason: "/opt is managed by the system: install the new version from the download page"}}
	h.settle(200 * time.Millisecond)
	h.shot("update-manual")
	d.pageBtn.Click()
	h.settle(200 * time.Millisecond)
	if len(opened) != 1 || opened[0] != update.DownloadPage {
		t.Errorf("opened %q", opened)
	}
}

// When the restart fails the app goes on: its connections were closed, so
// they are shown as such; and unsaved work is asked about before.
func TestRestartAfterUpdate(t *testing.T) {
	h, cs := liteHarness(t)
	a := h.a
	a.upd = updState{rel: &update.Release{Version: "9.9.9"}, plan: update.Plan{Kind: update.KindManual}, ready: true}
	d := newUpdateDialog(a)

	a.openObject("lite", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable}, "")
	tt := a.activeTab().(*TableTab)
	h.waitFor("rows", func() bool { return tt.data != nil && tt.data.Rows() > 0 })
	tt.data.deleted[0] = true
	if tt.Dirty() == "" {
		t.Fatal("the change isn't pending")
	}
	a.overlay = d
	d.restart()
	c, ok := a.overlay.(*Confirm)
	if !ok || cs.status != stReady {
		t.Fatalf("restarted without asking about the unsaved changes (overlay %T)", a.overlay)
	}
	a.overlay = nil
	c.onOK(nil)
	if cs.status == stReady {
		t.Fatal("the closed connection is shown as open")
	}
	a.connect("lite", nil)
	h.waitFor("connected again", func() bool { return cs.status == stReady })
	con := a.newConsole("lite", "", "SELECT 1")
	h.settle(100 * time.Millisecond)
	con.run(false)
	h.waitFor("result", func() bool { return len(con.results) > 0 && !con.running })
}

// A dialog that comes back when a statement ends doesn't replace the one
// opened meanwhile.
func TestUsersDialogWaitsItsTurn(t *testing.T) {
	if !dbtest.Reachable("127.0.0.1:55017") {
		t.Skip("database not running (make db-up)")
	}
	tg := dbtest.Targets()["mongo"]
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "mongo-users", "mongo users", true
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState(cfg.ID).status == stReady })
	a.openUsers(cfg.ID, "admin")
	u := a.overlay.(*UsersDialog)
	a.openConnDialog("")
	form := a.overlay
	u.reopen()
	if a.overlay != form {
		t.Fatalf("the form was replaced by %T", a.overlay)
	}
}
