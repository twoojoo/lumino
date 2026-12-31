//go:build integration

package ui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// TestUITypedTimestampZone: a timestamptz typed without offset is in the zone
// of the ones on screen, not in UTC.
func TestUITypedTimestampZone(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("", 5*3600)
	t.Cleanup(func() { time.Local = local })
	h, _ := pgConsole(t, "CREATE TABLE hunt_tz (id int PRIMARY KEY, at timestamptz, plain timestamp); INSERT INTO hunt_tz VALUES (1, '2024-01-10 10:00:00+00', '2024-01-10 10:00:00');",
		"DROP TABLE IF EXISTS hunt_tz;")
	h.a.openObject("pg", db.ObjectRef{Schema: "public", Name: "hunt_tz", Type: db.ObjTable}, "data")
	tt := h.a.activeTab().(*TableTab)
	h.loaded(tt)
	h.frame()
	shown := db.FormatValue(tt.data.Value(0, 1), db.KindTimestampTZ)
	if !strings.HasPrefix(shown, "2024-01-10 15:00:00") {
		t.Fatalf("shown %q", shown)
	}
	tt.setText(0, 1, "2024-01-10 16:00:00", false)
	tt.setText(0, 2, "2024-01-10 16:00:00", false)
	tt.review()
	r := h.a.overlay.(*SQLReview)
	if !strings.Contains(r.ed.Text(), "16:00:00 +05:00") {
		t.Errorf("review: %s", r.ed.Text())
	}
	r.ok.Click()
	h.frame()
	h.waitFor("save", func() bool { return h.a.overlay == nil && tt.data.pending() == 0 })
	h.loaded(tt)
	if got := tt.data.Value(0, 1).(time.Time); !got.Equal(time.Date(2024, 1, 10, 11, 0, 0, 0, time.UTC)) {
		t.Errorf("stored %v", got)
	}
	if got := db.FormatValue(tt.data.Value(0, 2), db.KindTimestamp); !strings.HasPrefix(got, "2024-01-10 16:00:00") {
		t.Errorf("plain timestamp %v", got)
	}
}

// TestUIConnDeletedInOtherWindow: the connections deleted in another window
// go away, except the ones in use here.
func TestUIConnDeletedInOtherWindow(t *testing.T) {
	h := newHarness(t, []db.Config{
		{ID: "idle", Name: "idle", Driver: "sqlite", File: "/nonexistent/idle.db"},
		{ID: "tab", Name: "tab", Driver: "sqlite", File: "/nonexistent/tab.db"},
	}, Options{})
	h.a.savePrefs()
	h.a.connState("idle")
	h.a.newConsole("tab", "", "")
	other := prefs.Load()
	other.RemoveConn("idle")
	other.RemoveConn("tab")
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	h.a.savePrefs()
	h.frame()
	ids := []string{}
	for _, c := range h.a.prefs.Connections {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids, []string{"tab"}) {
		t.Errorf("connections %q", ids)
	}
	if _, ok := h.a.conns["idle"]; ok {
		t.Error("the state of the deleted connection stays")
	}
}

// TestUIAttachNote: what is attached to a question is told before sending it.
func TestUIAttachNote(t *testing.T) {
	h, _ := liteHarness(t)
	h.a.newConsole(h.a.prefs.Connections[0].ID, "", "")
	h.a.ai.open = true
	h.frame()
	h.shot("ai-attach-note")
	h.a.overlay = newAISettings(h.a, h.a.ai)
	h.frame()
	h.shot("ai-settings-note")
}
