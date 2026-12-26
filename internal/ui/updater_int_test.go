//go:build dev && integration

package ui

import (
	"testing"
	"time"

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
