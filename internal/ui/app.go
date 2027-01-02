// Package ui is the native Gio front-end of lumino.
package ui

import (
	"fmt"
	"image"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"gioui.org/app"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/notify"
	"github.com/twoojoo/lumino/internal/prefs"
	"github.com/twoojoo/lumino/internal/secrets"
)

// Options configure the UI.
type Options struct {
	// Connection opens (and connects) a saved connection by name or id.
	Connection string
}

// App is the root UI state. All fields are owned by the UI goroutine;
// background work hands results back through post.
type App struct {
	w    *app.Window
	th   *material.Theme
	opts Options

	inboxMx sync.Mutex
	inbox   []func()

	prefs *prefs.Prefs
	conns map[string]*connState

	status    string
	statusErr bool
	statusAt  time.Time
	statusBtn widget.Clickable

	sidebar *Sidebar
	title   *TitleBar
	ai      *AIPanel

	maximized, winFocused  bool
	cornerRadius           int // of the window in pixels, 0 when square
	rootTag                int
	pointer                image.Point
	pendingCopyMsg         string
	gridClip               *gridClip // last cells copied from a grid
	pendingCopy            *string
	pendingPaste           *CodeEditor
	tabs                   []Tab
	tabIdx                 int
	tabBtns                []widget.Clickable
	tabClose               []widget.Clickable
	tabTags                []int
	newTabBtn              widget.Clickable
	newConnBtn             widget.Clickable
	backdropTag, dialogTag int
	overlay                overlay
	shownOverlay           overlay // overlay of the previous frame
	overlayQueue           []overlay
	welcome                welcome

	updBtn        widget.Clickable
	upd           updState
	tip           tooltip
	tipTags       map[string]*tipTag
	frame         uint64
	sels          map[string]*selState
	focusBack     event.Tag // focused before the open overlay
	shownTab      Tab       // active tab of the last frame
	tabStrip      hstrip
	tabListBtn    widget.Clickable
	selFocused    bool // a selectable text has the keyboard focus (this frame)
	selWasFocused bool // … in the previous frame (keys are handled first)
	// escUsers are the widgets on screen Escape may belong to (this frame,
	// then the previous one): the shortcuts are handled before the widgets
	// and would take the key from them.
	escUsers, escWere []func(C) bool
	lineSel           *lineSelect // line selection with the focus (this frame)
	lineSelPrev       *lineSelect

	notifier *notify.Notifier
	saveAt   time.Time // debounced workspace save

	onInvalidate func() // headless harness hook
}

// overlay is a modal layer (picker, dialog, menu).
type overlay interface {
	Layout(gtx C) D
	// Done reports whether the overlay asked to be dismissed.
	Done() bool
}

// canceler is implemented by overlays that must know when they are
// dismissed from outside (Esc, click on the backdrop).
type canceler interface{ cancelled() }

// unsaver is implemented by forms: unsaved reports whether dismissing them
// would lose something typed.
type unsaver interface{ unsaved() bool }

// Version is the lumino release, shown in the preferences.
var Version = "dev"

// Run opens the main window and blocks until it is closed.
func Run(opts Options) error {
	a := newApp(opts, new(app.Window))
	a.w.Option(app.Title(AppName), app.Size(unit.Dp(1440), unit.Dp(900)), app.MinSize(unit.Dp(860), unit.Dp(520)),
		app.Decorated(false), app.CornerRadius(desktopCornerRadius()))
	a.start()

	// app.Main never returns on Linux and Windows: the loop goroutine ends
	// the process once the window is gone
	go func() {
		err := a.loop()
		if err != nil {
			fmt.Fprintln(os.Stderr, "lumino:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}()
	// SIGTERM / SIGINT (logout, kill): save the workspace and close the
	// sessions like a window close
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		a.post(func() {
			a.shutdown()
			os.Exit(0)
		})
		time.Sleep(5 * time.Second) // the UI goroutine is stuck
		os.Exit(1)
	}()
	app.Main()
	return nil
}

func newApp(opts Options, w *app.Window) *App {
	a := App{opts: opts, th: newTheme(), w: w, prefs: prefs.Load(), conns: map[string]*connState{},
		tipTags: map[string]*tipTag{}, sels: map[string]*selState{}}
	a.prefs.InUse = a.connInUse
	setTheme(a.th, a.prefs.Theme)
	if w != nil {
		a.notifier = notify.New(AppName)
	}
	a.sidebar = newSidebar(&a)
	a.title = newTitleBar(&a)
	a.ai = newAIPanel(&a)
	return &a
}

// start restores the workspace and opens the requested connection.
func (a *App) start() {
	if err := a.prefs.LoadError; err != nil {
		a.flash("Settings: "+err.Error(), true)
	}
	if err := a.ai.cfg.LoadError; err != nil {
		a.flash("Assistant settings: "+err.Error(), true)
	}
	a.startUpdateChecks()
	a.restoreTabs()
	if n := a.opts.Connection; n != "" {
		for _, c := range a.prefs.Connections {
			if c.Name == n || c.ID == n {
				id := c.ID
				a.connect(id, func(cs *connState) {
					if a.findTab(func(t Tab) bool { return t.ConnID() == id }) < 0 {
						a.newConsole(id, "", "")
					}
				})
				return
			}
		}
		a.flash("No saved connection named "+n, true)
	}
}

func (a *App) loop() error {
	var ops op.Ops
	for {
		switch e := a.w.Event().(type) {
		case app.DestroyEvent:
			a.shutdown()
			return e.Err
		case app.ConfigEvent:
			a.maximized = e.Config.Mode == app.Maximized || e.Config.Mode == app.Fullscreen
			a.winFocused = e.Config.Focused
			a.cornerRadius = e.Config.CornerRadius
			a.w.Invalidate()
		case app.FrameEvent:
			a.drain()
			gtx := app.NewContext(&ops, e)
			a.layout(gtx)
			e.Frame(gtx.Ops)
		}
	}
}

// post schedules f on the UI goroutine and wakes the window.
func (a *App) post(f func()) {
	a.inboxMx.Lock()
	a.inbox = append(a.inbox, f)
	a.inboxMx.Unlock()
	a.invalidate()
}

// await runs fn, which may wait for the system keyring (locked: until the user
// types its password), in background and then on the UI goroutine: at once
// when fn is quick.
func (a *App) await(fn, then func()) {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
		then()
	case <-time.After(100 * time.Millisecond):
		go func() {
			<-done
			a.post(then)
		}()
	}
}

func (a *App) drain() {
	a.inboxMx.Lock()
	q := a.inbox
	a.inbox = nil
	a.inboxMx.Unlock()
	for _, f := range q {
		f()
	}
}

func (a *App) shutdown() {
	a.saveWorkspace()
	for _, t := range a.tabs {
		t.Dispose()
	}
	// close the pools (sessions roll back), but never hang the exit on a
	// server that doesn't answer
	done := make(chan struct{})
	go func() {
		for _, cs := range a.conns {
			if cs.conn != nil {
				cs.conn.Close()
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		slog.Warn("shutdown: connections still closing, exiting anyway")
	}
	secrets.Flush(3 * time.Second)
}

// flash shows a status message.
func (a *App) flash(msg string, isErr bool) {
	a.status, a.statusErr, a.statusAt = msg, isErr, time.Now()
	if isErr {
		slog.Warn(msg)
	}
	a.invalidate()
}

// do runs fn in background and flashes its outcome.
func (a *App) do(desc string, fn func() error, then func()) {
	a.flash(desc+"…", false)
	go func() {
		err := fn()
		a.post(func() {
			if err != nil {
				a.flash(fmt.Sprintf("%s failed: %v", desc, err), true)
				return
			}
			a.flash(desc+" — done", false)
			if then != nil {
				then()
			}
		})
	}()
}

// copyLater copies text on the next frame (needs a gtx).
func (a *App) copyLater(s string) {
	a.pendingCopy, a.pendingCopyMsg = &s, ""
	a.invalidate()
}

// copyLaterMsg is copyLater with the status message to show.
func (a *App) copyLaterMsg(s, msg string) {
	a.pendingCopy, a.pendingCopyMsg = &s, msg
	a.invalidate()
}

// syncFocus moves the keyboard when a dialog opens or closes and when the
// active tab changes.
func (a *App) syncFocus(gtx C) {
	if a.overlay != a.shownOverlay {
		// a new modal takes the keyboard from the widget behind it (the
		// overlay focuses its own inputs when laid out, later this frame)
		if a.overlay != nil {
			if a.shownOverlay == nil {
				a.focusBack = a.focusedInput(gtx)
			}
			gtx.Execute(key.FocusCmd{})
		} else if a.focusBack != nil && a.activeTab() == a.shownTab {
			gtx.Execute(key.FocusCmd{Tag: a.focusBack})
		} else {
			a.focusTab(gtx)
		}
		a.shownOverlay = a.overlay
	}
	if t := a.activeTab(); t != a.shownTab && a.overlay == nil {
		// the tree keeps the keyboard while it opens tables, the assistant
		// while it works in the tabs
		_, table := t.(*TableTab)
		if !(table && gtx.Focused(&a.sidebar.focusTag)) && !a.ai.focused(gtx) {
			a.focusTab(gtx)
		}
		a.shownTab = t
	}
}

// textFocused reports whether a text input currently owns the keyboard.
func (a *App) textFocused(gtx C) bool {
	if a.overlay != nil {
		return true
	}
	if t := a.activeTab(); t != nil && t.Focused(gtx) {
		return true
	}
	return a.sidebar.focused(gtx) || a.ai.focused(gtx)
}

// focusTab gives the keyboard to the main widget of the active tab.
func (a *App) focusTab(gtx C) {
	switch t := a.activeTab().(type) {
	case *ConsoleTab:
		gtx.Execute(key.FocusCmd{Tag: t.ed})
	case *TableTab:
		if t.view == "data" && t.data != nil && t.loadErr == nil && (t.mode == viewTable || !t.data.rs.hasDocs()) {
			gtx.Execute(key.FocusCmd{Tag: &t.grid.tag})
		}
	}
}

// focusedInput is the widget with the keyboard, to give it back once a
// dialog closes (nil = none of the known ones).
func (a *App) focusedInput(gtx C) event.Tag {
	tags := []event.Tag{&a.sidebar.focusTag, &a.sidebar.filter, &a.ai.input}
	switch t := a.activeTab().(type) {
	case *ConsoleTab:
		tags = append(tags, t.ed, &t.grid.tag, &t.value.ed, t.value.jed)
	case *TableTab:
		tags = append(tags, &t.grid.tag, &t.grid.editor, t.where, t.proj, t.sortEd, &t.limit, &t.value.ed, t.value.jed, t.ddl)
	}
	for _, tag := range tags {
		if gtx.Focused(tag) {
			return tag
		}
	}
	return nil
}

// dismissOverlay closes the overlay from outside (Esc, backdrop).
// A form holding typed text asks first.
func (a *App) dismissOverlay(gtx C) {
	ov := a.overlay
	cancel := func() {
		if c, ok := ov.(canceler); ok {
			c.cancelled()
		}
	}
	gtx.Execute(key.FocusCmd{})
	if f, ok := ov.(unsaver); ok && f.unsaved() {
		c := newConfirm(a, "Discard changes?", "What you typed in this form will be lost.", true, func(bool) { cancel() })
		c.okLabel, c.cancelLabel = "Discard", "Keep editing"
		c.onCancel = func() { a.overlay = ov }
		a.overlay = c
		return
	}
	cancel()
	if a.overlay == ov { // cancelling may reopen another one
		a.overlay = nil
	}
	a.nextOverlay()
}

// pushOverlay shows o, or queues it behind the open overlay: prompts
// raised by background work (passwords, host keys) must not replace a
// dialog the user is filling in, nor each other.
func (a *App) pushOverlay(o overlay) {
	if a.overlay == nil {
		a.overlay = o
		a.invalidate()
		return
	}
	a.overlayQueue = append(a.overlayQueue, o)
}

// dropOverlay removes o, open or still queued.
func (a *App) dropOverlay(o overlay) {
	a.overlayQueue = slices.DeleteFunc(a.overlayQueue, func(x overlay) bool { return x == o })
	if a.overlay == o {
		a.overlay = nil
	}
	a.invalidate()
}

// nextOverlay shows the next queued overlay once none is open.
func (a *App) nextOverlay() {
	if a.overlay == nil && len(a.overlayQueue) > 0 {
		a.overlay = a.overlayQueue[0]
		a.overlayQueue = a.overlayQueue[1:]
		a.invalidate()
	}
}

func (a *App) layout(gtx C) {
	if s := float32(a.uiScale()); s != 1 {
		gtx.Metric.PxPerDp *= s
		gtx.Metric.PxPerSp *= s
	}
	a.frame++
	a.selWasFocused, a.selFocused = a.selFocused, false
	a.lineSelPrev, a.lineSel = a.lineSel, nil
	a.escWere, a.escUsers = a.escUsers, a.escWere[:0]
	fill(gtx, pal.Bg)
	if a.overlay != nil && a.overlay.Done() {
		a.overlay = nil
		gtx.Execute(key.FocusCmd{})
	}
	a.nextOverlay()
	a.handleKeys(gtx)
	// after handleKeys: an overlay opened by a shortcut must be seen this
	// frame, or the focus it asks for when laid out is cleared next frame
	a.syncFocus(gtx)
	if a.pendingCopy != nil {
		copyText(gtx, *a.pendingCopy)
		msg := a.pendingCopyMsg
		if msg == "" {
			msg = "Copied to clipboard"
		}
		a.flash(msg, false)
		a.pendingCopy, a.pendingCopyMsg = nil, ""
	}

	// root handler: tracks the pointer in window coordinates (context menus)
	root := clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops)
	event.Op(gtx.Ops, &a.rootTag)
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: &a.rootTag, Kinds: pointer.Move | pointer.Press | pointer.Drag})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok {
			a.pointer = pe.Position.Round()
		}
	}
	defer root.Pop()

	layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.title.Layout),
		layout.Flexed(1, func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(a.sidebar.Layout),
				layout.Rigid(func(gtx C) D { return vline(gtx, pal.Border) }),
				layout.Flexed(1, a.layoutMain),
				layout.Rigid(func(gtx C) D {
					if !a.ai.open {
						return D{}
					}
					return layout.Flex{}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return vline(gtx, pal.Border) }),
						layout.Rigid(a.ai.Layout),
					)
				}),
			)
		}),
		layout.Rigid(a.layoutStatus),
	)

	a.layoutPolicyFrame(gtx)
	if a.overlay != nil {
		a.syncFocus(gtx) // opened by a click in this frame
		a.layoutModal(gtx)
	}
	a.layoutTooltip(gtx)
	a.layoutWindowOutline(gtx)
	a.pruneSels()
	if !a.saveAt.IsZero() && gtx.Now.After(a.saveAt) {
		a.saveAt = time.Time{}
		a.saveWorkspace()
	} else if !a.saveAt.IsZero() {
		gtx.Execute(op.InvalidateCmd{At: a.saveAt})
	}
}

// layoutModal draws the active overlay over a dimmed backdrop. A click on
// the backdrop (outside the dialog) dismisses it, like Esc.
func (a *App) layoutModal(gtx C) {
	gtx.Constraints.Min = gtx.Constraints.Max
	size := gtx.Constraints.Max
	ov := a.overlay

	// lay out the dialog first (recorded) to know its bounds
	m := op.Record(gtx.Ops)
	top := gtx.Dp(70)
	dg := gtx
	dg.Constraints.Min = image.Point{}
	dg.Constraints.Max.Y = max(0, size.Y-top-gtx.Dp(20))
	anchored, isMenu := ov.(interface{ anchor() image.Point })
	if isMenu {
		dg.Constraints.Max.Y = size.Y
	}
	dims := ov.Layout(dg)
	content := m.Stop()
	x := (size.X - dims.Size.X) / 2
	box := image.Rectangle{Min: image.Pt(x, top), Max: image.Pt(x+dims.Size.X, top+dims.Size.Y)}
	if isMenu {
		// popup at the pointer, kept inside the window
		p := anchored.anchor()
		p.X = max(0, min(p.X, size.X-dims.Size.X-gtx.Dp(4)))
		if p.Y+dims.Size.Y > size.Y {
			p.Y = max(0, p.Y-dims.Size.Y)
		}
		box = image.Rectangle{Min: p, Max: p.Add(dims.Size)}
	}

	// backdrop: dims the app, swallows input, dismisses on press
	backdrop := clip.Rect{Max: size}.Push(gtx.Ops)
	event.Op(gtx.Ops, &a.backdropTag)
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: &a.backdropTag, Kinds: pointer.Press | pointer.Release | pointer.Cancel | pointer.Scroll, ScrollY: pointer.ScrollRange{Min: -1e6, Max: 1e6}})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok && pe.Kind == pointer.Press && !pe.Position.Round().In(box) && a.overlay == ov {
			a.dismissOverlay(gtx)
		}
	}
	if !isMenu {
		fill(gtx, pal.Backdrop)
	}
	backdrop.Pop()

	// dialog: a blocker under its content keeps clicks on padding/labels
	// from reaching the backdrop
	st := op.Offset(box.Min).Push(gtx.Ops)
	blk := clip.Rect{Max: dims.Size}.Push(gtx.Ops)
	event.Op(gtx.Ops, &a.dialogTag)
	for {
		if _, ok := gtx.Event(pointer.Filter{Target: &a.dialogTag, Kinds: pointer.Press | pointer.Release | pointer.Cancel | pointer.Scroll, ScrollY: pointer.ScrollRange{Min: -1e6, Max: 1e6}}); !ok {
			break
		}
	}
	content.Add(gtx.Ops)
	blk.Pop()
	st.Pop()
}

func (a *App) layoutMain(gtx C) D {
	if len(a.tabs) == 0 {
		return a.welcome.layout(gtx, a)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(a.layoutTabs),
		layout.Flexed(1, func(gtx C) D {
			gtx.Constraints.Min = gtx.Constraints.Max
			if a.tabIdx < 0 || a.tabIdx >= len(a.tabs) { // the last tab was closed by the strip
				return D{Size: gtx.Constraints.Max}
			}
			return a.tabs[a.tabIdx].Layout(gtx)
		}),
	)
}

func (a *App) layoutStatus(gtx C) D {
	h := gtx.Dp(24)
	gtx.Constraints.Min.Y, gtx.Constraints.Max.Y = h, h
	fill(gtx, pal.Header)
	fillRect(gtx, pal.Border, image.Rect(0, 0, gtx.Constraints.Max.X, gtx.Dp(1)))
	th := a.th
	fg := pal.TextDim
	center := func(w layout.Widget) layout.Widget {
		return func(gtx C) D {
			gtx.Constraints.Min.Y = h
			return layout.W.Layout(gtx, w)
		}
	}
	if a.updBtn.Clicked(gtx) && a.upd.rel != nil {
		a.pushOverlay(newUpdateDialog(a))
	}
	t := a.activeTab()
	var cs *connState
	if t != nil {
		cs = a.conns[t.ConnID()]
	}
	return insetHV(10, 0).Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(center(func(gtx C) D {
				if cs == nil {
					return iconText(gtx, th, icCloudOff, 11, fg, "no connection")
				}
				c := pal.TextDim
				switch cs.status {
				case stReady:
					c = pal.Ok
				case stConnecting:
					c = pal.Warn
				case stFailed:
					c = pal.Err
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return dot(gtx, c, 7) }),
					layout.Rigid(layout.Spacer{Width: 6}.Layout),
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.Text, cs.name()) }),
				)
			})),
			layout.Rigid(center(func(gtx C) D {
				if cs == nil || cs.conn == nil {
					return D{}
				}
				return layout.Inset{Left: 14}.Layout(gtx, func(gtx C) D {
					return lbl(gtx, th, fontSans, 11, fg, cs.conn.ServerVersion())
				})
			})),
			layout.Rigid(center(func(gtx C) D {
				if t == nil {
					return D{}
				}
				s := t.StatusInfo()
				if s == "" {
					return D{}
				}
				return layout.Inset{Left: 14}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 11, fg, s) })
			})),
			layout.Rigid(layout.Spacer{Width: 20}.Layout),
			layout.Flexed(1, center(func(gtx C) D {
				// messages fade: errors stay longer; a click dismisses them,
				// showing errors in full (the bar cuts them)
				if a.statusBtn.Clicked(gtx) {
					if a.statusErr && a.status != "" {
						a.pushOverlay(newErrorDialog(a, "Error", a.status))
					}
					a.status = ""
				}
				life := 8 * time.Second
				if a.statusErr {
					life = 20 * time.Second
				}
				end := a.statusAt.Add(life)
				if a.status == "" || !gtx.Now.Before(end) {
					return D{}
				}
				gtx.Execute(op.InvalidateCmd{At: end})
				return a.statusBtn.Layout(gtx, func(gtx C) D {
					if a.statusErr {
						return iconText(gtx, th, icError, 11, pal.Err, a.status)
					}
					return iconText(gtx, th, icStatusDone, 11, pal.Text, a.status)
				})
			})),
			layout.Rigid(center(func(gtx C) D {
				if a.upd.rel == nil {
					return D{}
				}
				txt := "Update " + a.upd.rel.Version
				if a.upd.ready {
					txt = "Restart to update"
				}
				return layout.Inset{Right: 12}.Layout(gtx, func(gtx C) D {
					return a.updBtn.Layout(gtx, func(gtx C) D {
						return rbg(gtx, pal.Accent, 4, func(gtx C) D {
							return insetHV(6, 2).Layout(gtx, func(gtx C) D {
								return iconText(gtx, th, icDownload, 11, pal.OnAccent, txt)
							})
						})
					})
				})
			})),
			layout.Rigid(center(func(gtx C) D {
				hints := [][2]string{{shortcutLabel("K"), "commands"}, {shortcutLabel("Enter"), "run"}, {shortcutLabel("T"), "console"}}
				var ch []layout.FlexChild
				for _, k := range hints {
					k := k
					ch = append(ch, layout.Rigid(func(gtx C) D {
						return layout.Inset{Left: 10}.Layout(gtx, func(gtx C) D { return keyHint(gtx, th, k[0], k[1]) })
					}))
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx, ch...)
			})),
		)
	})
}

// keyHint draws a keyboard chip followed by its meaning.
func keyHint(gtx C, th *material.Theme, k, what string) D {
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D { return keyChip(gtx, th, k) }),
		layout.Rigid(layout.Spacer{Width: 4}.Layout),
		layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.TextDim, what) }),
	)
}

func (a *App) invalidate() {
	if a.w != nil {
		a.w.Invalidate()
	} else if a.onInvalidate != nil {
		a.onInvalidate()
	}
}

// setThemeName switches and persists the theme.
func (a *App) setThemeName(name string) {
	a.prefs.Theme = name
	setTheme(a.th, name)
	a.savePrefs()
	a.invalidate()
}

// toggleTheme cycles dark → mirage → light.
func (a *App) toggleTheme() {
	for i, t := range Themes {
		if t.ID == a.prefs.Theme {
			a.setThemeName(Themes[(i+1)%len(Themes)].ID)
			return
		}
	}
	a.setThemeName(Themes[0].ID)
}

func (a *App) savePrefs() {
	if err := a.prefs.Save(); err != nil {
		a.flash("save preferences: "+err.Error(), true)
	}
	for id := range a.conns { // deleted in another window
		if _, ok := a.prefs.Conn(id); !ok && !a.connInUse(id) {
			delete(a.conns, id)
		}
	}
}

// connInUse reports whether a connection is open or has tabs.
func (a *App) connInUse(id string) bool {
	if cs, ok := a.conns[id]; ok && cs.status != stIdle {
		return true
	}
	return a.findTab(func(t Tab) bool { return t.ConnID() == id }) >= 0
}

// UI scale steps (Ctrl+= / Ctrl+- / Ctrl+0, Preferences → Interface size).
var uiScales = []float64{0.8, 0.9, 1, 1.1, 1.25, 1.4, 1.6, 1.8}

func (a *App) uiScale() float64 {
	s := a.prefs.UIScale
	if !(s > 0) || math.IsInf(s, 0) { // unset or a corrupt settings file
		return 1
	}
	return max(uiScales[0], min(uiScales[len(uiScales)-1], s))
}

// setUIScale applies and saves an interface size.
func (a *App) setUIScale(s float64) {
	s = max(uiScales[0], min(uiScales[len(uiScales)-1], s))
	a.prefs.UIScale = s
	a.flash(fmt.Sprintf("Interface size %d%%", int(s*100+0.5)), false)
	a.savePrefs()
}

// zoom moves the interface size one step (dir = +1 / -1, 0 = reset).
func (a *App) zoom(dir int) {
	if dir == 0 {
		a.setUIScale(1)
		return
	}
	cur := a.uiScale()
	if dir > 0 {
		for _, s := range uiScales {
			if s > cur+0.001 {
				a.setUIScale(s)
				return
			}
		}
		return
	}
	for i := len(uiScales) - 1; i >= 0; i-- {
		if uiScales[i] < cur-0.001 {
			a.setUIScale(uiScales[i])
			return
		}
	}
}

// scheduleSave saves the workspace shortly (debounced).
func (a *App) scheduleSave() {
	if a.saveAt.IsZero() {
		a.saveAt = time.Now().Add(2 * time.Second)
		a.invalidate()
	}
}
