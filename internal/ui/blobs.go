package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// maxBlobs bounds the objects listed.
const maxBlobs = 100_000

// BlobsTab lists the objects (files) of a db.BlobStore, uploads and
// downloads them.
type BlobsTab struct {
	a      *App
	connID string
	store  string

	blobs   []db.Blob
	shown   []db.Blob // the rows
	filter  widget.Editor
	text    string
	grid    *DataGrid
	value   *valuePanel
	loading bool
	cut     bool // more objects than maxBlobs
	err     error
	gen     int
	cancel  context.CancelFunc // of the listing

	// the running transfer
	what  string
	moved int64
	size  int64
	stop  context.CancelFunc

	refBtn, upBtn, downBtn, delBtn, cfgBtn, stopBtn, valBtn widget.Clickable
}

func (a *App) blobStore(connID string) db.BlobStore {
	cs := a.connState(connID)
	if cs.conn == nil {
		return nil
	}
	bs, _ := db.As[db.BlobStore](cs.conn)
	return bs
}

func (a *App) openBlobs(connID, store string) *BlobsTab {
	if i := a.findTab(func(t Tab) bool {
		b, ok := t.(*BlobsTab)
		return ok && b.connID == connID && b.store == store
	}); i >= 0 {
		a.tabIdx = i
		return a.tabs[i].(*BlobsTab)
	}
	t := &BlobsTab{a: a, connID: connID, store: store, grid: newDataGrid(a), value: newValuePanel(a)}
	t.filter.SingleLine = true
	t.grid.OnActivate = func(int, int) { t.download() }
	t.grid.OnDeleteRows = func([]int) { t.remove() }
	t.grid.OnContextMenu = t.menu
	a.addTab(t)
	t.refreshTab()
	return t
}

func (t *BlobsTab) Title() string      { return t.store + " · objects" }
func (t *BlobsTab) Icon() *widget.Icon { return icPackage }
func (t *BlobsTab) ConnID() string     { return t.connID }
func (t *BlobsTab) Focused(gtx C) bool {
	return gtx.Focused(&t.filter) || t.grid.Focused(gtx) || t.value.focused(gtx)
}
func (t *BlobsTab) Dirty() string {
	if t.stop != nil {
		return t.what + " is still running."
	}
	return ""
}
func (t *BlobsTab) State() prefs.TabState { return prefs.TabState{} }
func (t *BlobsTab) StatusInfo() string {
	return fmt.Sprintf("%s · %d object(s)", t.store, len(t.blobs))
}
func (t *BlobsTab) Disconnected() {
	t.gen++
	t.loading = false
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.stopTab()
}
func (t *BlobsTab) Dispose() { t.Disconnected() }
func (t *BlobsTab) stopTab() {
	if t.stop != nil {
		t.stop()
	}
}

func (t *BlobsTab) refreshTab() {
	a, bs := t.a, t.a.blobStore(t.connID)
	if bs == nil {
		t.err = errors.New("not connected")
		return
	}
	if t.cancel != nil {
		t.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.gen++
	gen := t.gen
	t.cancel, t.loading, t.err = cancel, true, nil
	go func() {
		defer cancel()
		var out []db.Blob
		full := errors.New("enough")
		err := bs.ListBlobs(ctx, t.store, func(b []db.Blob) error {
			if out = append(out, b...); len(out) >= maxBlobs {
				return full
			}
			return nil
		})
		cut := errors.Is(err, full)
		if cut {
			err = nil
		}
		a.post(func() {
			if gen != t.gen {
				return
			}
			t.loading, t.err, t.cut = false, err, cut
			if err == nil || len(out) > 0 { // what could be read, next to the error
				slices.SortFunc(out, func(a, b db.Blob) int { return strings.Compare(a.Name, b.Name) })
				t.blobs = out
				t.show()
			}
		})
	}()
}

// pairs writes headers and metadata on a line, for a grid.
func pairs(l [][2]string) string { return joinPairs(l, "  ·  ") }

func joinPairs(l [][2]string, sep string) string {
	s := make([]string, len(l))
	for i, kv := range l {
		s[i] = kv[0] + ": " + kv[1]
	}
	return strings.Join(s, sep)
}

// show lists the objects; the selection stays on its object or goes away,
// never on another one.
func (t *BlobsTab) show() {
	was, sel := t.names(), t.grid.sel
	m := &sliceModel{cols: textCols("name", "size", "modified", "description", "digest", "headers", "metadata", "link")}
	t.shown = nil
	for _, b := range t.blobs {
		if t.text != "" && !strings.Contains(strings.ToLower(b.Name+"\n"+b.Description), t.text) {
			continue
		}
		t.shown = append(t.shown, b)
		m.rows = append(m.rows, []any{b.Name, db.HumanBytes(b.Size), fmtMsgTime(b.Time), b.Description, b.Digest, pairs(b.Headers), pairs(b.Metadata), b.Link})
	}
	t.grid.SetModel(m)
	if len(was) == 0 {
		return
	}
	t.grid.sel, t.grid.hasSel = sel, true
	t.grid.validate()
	if slices.Equal(was, t.names()) {
		return
	}
	t.grid.hasSel = false
	if len(was) == 1 {
		for r, b := range t.shown {
			if b.Name == was[0] {
				t.grid.SelectCell(r, sel.c0)
			}
		}
	}
}

func (t *BlobsTab) names() (l []string) {
	for _, b := range t.selected() {
		l = append(l, b.Name)
	}
	return l
}

func (t *BlobsTab) selected() []db.Blob {
	s, ok := t.grid.Selection()
	if !ok {
		return nil
	}
	var out []db.Blob
	for _, r := range rowsOf(s) {
		if r >= 0 && r < len(t.shown) {
			out = append(out, t.shown[r])
		}
	}
	return out
}

func (t *BlobsTab) menu(at image.Point) {
	m, ok := t.grid.model.(*sliceModel)
	if !ok || len(t.selected()) == 0 {
		return
	}
	a := t.a
	items := []*menuItem{{icon: icDownload, label: "Download…", hint: "⏎", action: t.download}}
	if !a.connReadOnly(t.connID) {
		items = append(items, &menuItem{icon: icDelete, label: "Delete…", danger: true, action: t.remove})
	}
	items = append(items, &menuItem{sep: true})
	items = append(items, copyMenuItems(a, t.grid, m.cols, m.Value, a.connState(t.connID).language(), db.ObjectRef{Name: t.store})...)
	a.overlay = &ContextMenu{app: a, at: at, items: items, sel: -1}
}

// expandHome replaces a leading ~.
func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// transfer runs an upload or a download, one at a time.
func (t *BlobsTab) transfer(what string, size int64, fn func(ctx context.Context, progress func(int64)) error, then func(error)) {
	a := t.a
	if t.stop != nil {
		a.flash("Another transfer is running", true)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.stop, t.what, t.size, t.moved = cancel, what, size, 0
	a.invalidate()
	var last time.Time
	go func() {
		defer cancel()
		err := fn(ctx, func(n int64) {
			if time.Since(last) < 100*time.Millisecond {
				return
			}
			last = time.Now()
			a.post(func() { t.moved = n })
		})
		stopped := ctx.Err() != nil
		a.post(func() {
			t.stop, t.what = nil, ""
			switch {
			case err != nil && stopped:
				a.flash(what+" stopped", false)
			case err == nil:
				a.flash(what+" — done", false)
			}
			if stopped && err != nil {
				err = context.Canceled
			}
			then(err)
		})
	}()
}

func (t *BlobsTab) failed(what string, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		t.a.flash(what+" failed: "+db.AsError(err).Error(), true)
		t.a.pushOverlay(newErrorDialog(t.a, what+" failed", db.AsError(err).Error()))
	}
}

// fileName is a safe name for the file of an object: names can look like
// paths.
func fileName(object string) string {
	n := path.Base("/" + strings.ReplaceAll(object, `\`, "/"))
	n = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, n)
	if n = strings.Trim(n, " ."); n == "" || n == "/" {
		return "object"
	}
	return n
}

func (t *BlobsTab) download() {
	a := t.a
	sel := t.selected()
	if len(sel) != 1 {
		a.flash("Select one object", false)
		return
	}
	b := sel[0]
	f := newFormDialog(a, nil, "Download "+b.Name, db.HumanBytes(b.Size)+". The content is checked against its digest.", func(v []string) error {
		p := expandHome(v[0])
		if p == "" {
			return errors.New("type where to save the file")
		}
		if _, err := os.Lstat(p); err == nil {
			return errors.New("the file exists: choose another name")
		}
		bs := a.blobStore(t.connID)
		if bs == nil {
			return errors.New("not connected")
		}
		what := "Download of " + b.Name
		t.transfer(what, b.Size, func(ctx context.Context, progress func(int64)) error {
			return saveBlob(p, func(w io.Writer) error { return bs.ReadBlob(ctx, t.store, b.Name, w, progress) })
		}, func(err error) {
			if err == nil {
				a.flash("Saved "+p, false)
			}
			t.failed(what, err)
		})
		return nil
	}, plainField("Save as", "", filepath.Join(downloadsDir(), fileName(b.Name)), false))
	f.okLabel = "Download"
	a.overlay = f
}

// saveBlob writes a new file, which appears with its name only once its
// content was checked.
func saveBlob(p string, read func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(p), ".lumino-*.part") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = read(f)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	// never over a file made meanwhile
	if err := os.Link(f.Name(), p); err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	if _, err := os.Lstat(p); err == nil { // file systems without links
		return os.ErrExist
	}
	return os.Rename(f.Name(), p)
}

func (t *BlobsTab) uploadDialog() {
	a := t.a
	if !a.allowMutation(t.connID, "Uploading") {
		return
	}
	f := newFormDialog(a, nil, "Upload to "+t.store, "", func(v []string) error {
		p := expandHome(v[0])
		st, err := os.Stat(p)
		switch {
		case p == "":
			return errors.New("type the path of a file")
		case err != nil:
			return err
		case !st.Mode().IsRegular():
			return errors.New("this is not a file")
		}
		b := db.Blob{Name: strings.TrimSpace(v[1]), Description: strings.TrimSpace(v[2]), Size: st.Size()}
		if b.Name == "" {
			b.Name = filepath.Base(p)
		}
		if !a.connProtected(t.connID) {
			t.upload(p, b, false)
			return nil
		}
		c := newConfirm(a, "Upload", fmt.Sprintf("Upload %s (%s) as %s to %s?", p, db.HumanBytes(b.Size), b.Name, t.store), false, func(bool) { t.upload(p, b, false) })
		c.okLabel, c.prodCtx = "Upload", a.connState(t.connID).name()
		a.pushOverlay(c)
		return nil
	}, plainField("File", "/path/of/the/file", "", false), plainField("Name (empty = the name of the file)", "reports/2026.pdf", "", false), plainField("Description", "optional", "", false))
	f.okLabel = "Upload"
	a.overlay = f
}

func (t *BlobsTab) upload(p string, b db.Blob, replace bool) {
	a := t.a
	bs := a.blobStore(t.connID)
	if bs == nil || !a.allowMutation(t.connID, "Uploading") {
		return
	}
	what := "Upload of " + b.Name
	t.transfer(what, b.Size, func(ctx context.Context, progress func(int64)) error {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		return bs.WriteBlob(ctx, t.store, b, f, replace, progress)
	}, func(err error) {
		if errors.Is(err, db.ErrBlobExists) {
			c := newConfirm(a, "Replace the object?", b.Name+" exists in "+t.store+".\n\nIts content is lost once the new one is stored.", true, func(bool) { t.upload(p, b, true) })
			c.okLabel = "Replace"
			if a.connProtected(t.connID) {
				c.typeName, c.prodCtx = a.connState(t.connID).name(), a.connState(t.connID).name()
			}
			a.pushOverlay(c)
			return
		}
		t.failed(what, err)
		if err == nil {
			t.refreshTab()
			a.connState(t.connID).refreshSchema(metaKey{})
		}
	})
}

func (t *BlobsTab) remove() {
	a, bs := t.a, t.a.blobStore(t.connID)
	sel := t.selected()
	if bs == nil || !a.allowMutation(t.connID, "Deleting objects") {
		return
	}
	if len(sel) != 1 {
		a.flash("Select one object", false)
		return
	}
	a.reviewRun(t.connID, "Delete "+sel[0].Name, bs.DeleteBlobStatement(t.store, sel[0].Name), "", func() {
		t.refreshTab()
		a.connState(t.connID).refreshSchema(metaKey{})
	})
}

func (t *BlobsTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	if s := strings.ToLower(strings.TrimSpace(t.filter.Text())); s != t.text {
		t.text = s
		t.show()
	}
	for b, fn := range map[*widget.Clickable]func(){&t.refBtn: t.refreshTab, &t.upBtn: t.uploadDialog, &t.downBtn: t.download, &t.delBtn: t.remove,
		&t.stopBtn: t.stopTab, &t.valBtn: t.value.toggle, &t.cfgBtn: func() { a.openConfig(t.connID, db.ConfigBlobs, "", t.store, t.refreshTab) }} {
		if b.Clicked(gtx) {
			fn()
		}
	}
	ro := a.connReadOnly(t.connID)
	status, sc := fmt.Sprintf("%d object(s)", len(t.blobs)), pal.TextDim
	switch {
	case t.err != nil:
		status, sc = db.AsError(t.err).Error(), pal.Err
	case t.stop != nil:
		status, sc = t.what+": "+db.HumanBytes(t.moved), pal.Text
		if t.size > 0 {
			status += fmt.Sprintf(" of %s (%d%%)", db.HumanBytes(t.size), min(100, 100*t.moved/t.size))
		}
	case t.loading:
		status = "Loading…"
	case t.cut:
		status += ", there are more: open them by name in a console"
	case t.text != "":
		status += fmt.Sprintf("  ·  %d match the filter", len(t.shown))
	}
	t.grid.Empty = "No objects"
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					ch := []layout.FlexChild{
						layout.Rigid(func(gtx C) D { return iconText(gtx, th, icPackage, 13, pal.TextBright, t.store) }),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.refBtn, icRefresh, "Refresh", pal.Text, pal.Hover) }),
						layout.Rigid(func(gtx C) D {
							return pillButton(gtx, th, &t.downBtn, icDownload, "Download…", pal.Text, colorNRGBA{})
						}),
					}
					if !ro {
						ch = append(ch,
							layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.upBtn, icExport, "Upload…", pal.Text, colorNRGBA{}) }),
							layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.delBtn, icDelete, "Delete…", pal.Text, colorNRGBA{}) }))
					}
					ch = append(ch,
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D {
							if a.configAdmin(t.connID) == nil {
								return D{}
							}
							return pillButton(gtx, th, &t.cfgBtn, icSettings, "Configuration…", pal.Text, colorNRGBA{})
						}),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }))
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx, ch...)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "blobstatus", fontSans, 11.5, sc, status) }),
					layout.Rigid(func(gtx C) D {
						if t.stop == nil {
							return D{}
						}
						return pillButton(gtx, th, &t.stopBtn, icStop, "Stop", pal.Text, pal.Hover)
					}),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(230), gtx.Dp(230)
						return textField(gtx, th, &t.filter, "filter by name", false)
					}),
					layout.Rigid(func(gtx C) D { return valueToggle(gtx, a, &t.valBtn, t.value) }),
				)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			return t.value.layoutWith(gtx, t.grid, func(r, c int) (any, db.Column, bool) {
				m, ok := t.grid.model.(*sliceModel)
				if !ok || r < 0 || r >= m.Rows() || c < 0 || c >= len(m.cols) {
					return nil, db.Column{}, false
				}
				return m.Value(r, c), m.cols[c], true
			}, nil)
		}),
	)
}
