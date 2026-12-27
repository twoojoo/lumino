package ui

import (
	"context"
	"errors"
	"image"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
)

// Objects of message brokers in the navigator: logs, key spaces and blob
// stores open in views of their own, and are created and changed through
// a configuration (db.ConfigAdmin).

// ownView reports whether objects of a type open in a view of their own
// instead of a table.
func ownView(t db.ObjectType) bool {
	return t == db.ObjStream || t == db.ObjBucket || t == db.ObjBlobStore
}

// openOwnView opens such an object.
func (a *App) openOwnView(connID string, ref db.ObjectRef) {
	switch ref.Type {
	case db.ObjStream:
		a.openLog(connID, ref.Schema, ref.Name)
	case db.ObjBucket:
		a.openKeys(connID, ref.Name, "")
	case db.ObjBlobStore:
		a.openBlobs(connID, ref.Name)
	}
}

// configKinds are the kinds of configuration of the object types.
var configKinds = map[db.ObjectType]string{db.ObjStream: db.ConfigLog, db.ObjBucket: db.ConfigKeys, db.ObjBlobStore: db.ConfigBlobs}

// configNames are the kinds for people.
var configNames = map[string]string{db.ConfigLog: "stream", db.ConfigConsumer: "consumer", db.ConfigKeys: "bucket", db.ConfigBlobs: "object store"}

func (a *App) configAdmin(connID string) db.ConfigAdmin {
	cs := a.connState(connID)
	if cs.conn == nil {
		return nil
	}
	ca, _ := db.As[db.ConfigAdmin](cs.conn)
	return ca
}

// newObjectItem is the menu entry creating an object of a type.
func (a *App) newObjectItem(connID string, t db.ObjectType) *menuItem {
	kind := configKinds[t]
	return &menuItem{icon: icAdd, label: "New " + configNames[kind] + "…", action: func() { a.openConfig(connID, kind, "", "", nil) }}
}

// brokerMenu lists what the connections with such objects can do.
func (a *App) brokerMenu(connID string) []*menuItem {
	cs := a.connState(connID)
	if cs.conn == nil || cs.opensSchemas() {
		return nil
	}
	var items []*menuItem
	if _, ok := db.As[db.LiveMessages](cs.conn); ok {
		items = append(items, &menuItem{icon: icEye, label: "Live messages", action: func() { a.openLive(connID, "") }})
	}
	if a.configAdmin(connID) != nil && !a.connReadOnly(connID) {
		for _, t := range cs.info().Folders {
			if ownView(t) {
				items = append(items, a.newObjectItem(connID, t))
			}
		}
	}
	return items
}

// ownViewMenu lists the actions on an object with a view of its own.
func (a *App) ownViewMenu(connID string, ref db.ObjectRef) []*menuItem {
	var items []*menuItem
	add := func(ic *widget.Icon, label, hint string, fn func()) {
		items = append(items, &menuItem{icon: ic, label: label, hint: hint, action: fn})
	}
	cs := a.connState(connID)
	kind, ro := configKinds[ref.Type], a.connReadOnly(connID)
	ca := a.configAdmin(connID)
	switch ref.Type {
	case db.ObjStream:
		add(icLogs, "Messages", "⏎", func() { a.openLog(connID, ref.Schema, ref.Name).show(0) })
		add(icPerson, "Consumers", "", func() { a.openLog(connID, ref.Schema, ref.Name).show(1) })
		if ca != nil && !ro {
			add(icAdd, "New consumer…", "", func() {
				t := a.openLog(connID, ref.Schema, ref.Name)
				t.show(1)
				a.openConfig(connID, db.ConfigConsumer, ref.Name, "", t.loadGroups)
			})
		}
	case db.ObjBucket:
		add(icKey, "Browse keys", "⏎", func() { a.openKeys(connID, ref.Name, "") })
		if cs.conn != nil {
			if _, ok := db.As[db.SpaceAnalyzer](cs.conn); ok {
				add(icTree, "Space analysis", "", func() { a.openSpace(connID, ref.Name) })
			}
		}
	case db.ObjBlobStore:
		add(icPackage, "Objects", "⏎", func() { a.openBlobs(connID, ref.Name) })
	}
	if ca != nil {
		add(icSettings, "Configuration…", "", func() { a.openConfig(connID, kind, "", ref.Name, nil) })
		if log := ca.LogOf(kind, ref.Name); log != "" {
			add(icLogs, "Messages of its stream", "", func() { a.openLog(connID, ref.Schema, log) })
		}
	}
	return items
}

// ConfigDialog shows the state and the configuration of an object, and
// creates or changes it.
type ConfigDialog struct {
	app              *App
	connID           string
	kind             string
	parent           string // log of a consumer
	name             string // "" = new
	nameEd           widget.Editor
	info             *db.ConfigInfo
	code             *CodeEditor
	was              string
	hint             string
	err              string
	loading, done    bool
	again            bool // "Read again" was clicked with unsaved changes
	then             func()
	ok, canc, reload widget.Clickable
	d                dialog
}

// openConfig opens the configuration of an object (name "" = a new one);
// then runs after a change.
func (a *App) openConfig(connID, kind, parent, name string, then func()) *ConfigDialog {
	ca := a.configAdmin(connID)
	if ca == nil {
		a.flash("Not connected", true)
		return nil
	}
	if name == "" && !a.allowMutation(connID, "New "+configNames[kind]) {
		return nil
	}
	c := &ConfigDialog{app: a, connID: connID, kind: kind, parent: parent, name: name, then: then, hint: ca.ConfigHint(kind), code: newCodeEditor(a, "")}
	c.nameEd.SingleLine = true
	c.code.setLanguage(db.GenericSQL)
	c.code.setJSON()
	c.code.ReadOnly = a.connReadOnly(connID)
	if name == "" {
		c.setConfig(ca.ConfigTemplate(kind))
	} else {
		c.load()
	}
	a.overlay = c
	return c
}

func (c *ConfigDialog) setConfig(s string) {
	c.code.SetText(s)
	c.code.SetCaretOffset(0)
	c.was = c.code.Text()
}

func (c *ConfigDialog) load() {
	a, ca := c.app, c.app.configAdmin(c.connID)
	if ca == nil || c.loading {
		return
	}
	c.loading, c.err, c.again = true, "", false
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		info, err := ca.ReadConfig(ctx, c.kind, c.parent, c.name)
		a.post(func() {
			c.loading = false
			if err != nil {
				c.err = db.AsError(err).Error()
				return
			}
			c.info = info
			c.setConfig(info.Config)
		})
	}()
}

func (c *ConfigDialog) Done() bool { return c.done }
func (c *ConfigDialog) unsaved() bool {
	return c.code.Text() != c.was || strings.TrimSpace(c.nameEd.Text()) != ""
}

// apply reviews the statement; the dialog comes back when it fails, with
// what was written.
func (c *ConfigDialog) apply() {
	a, ca := c.app, c.app.configAdmin(c.connID)
	name, title := c.name, "Change the "+configNames[c.kind]+" "+c.name
	if c.name == "" {
		name = strings.TrimSpace(c.nameEd.Text())
		title = "Create the " + configNames[c.kind] + " " + name
	}
	st, err := "", errors.New("not connected")
	switch {
	case ca == nil:
	case name == "":
		err = errors.New("type a name")
	default:
		st, err = ca.ConfigStatement(c.kind, c.parent, name, c.code.Text(), c.name != "")
	}
	if err != nil {
		c.err = err.Error()
		return
	}
	if !a.allowMutation(c.connID, title) {
		return
	}
	c.err, c.done = "", true
	back := func(why string) {
		c.err, c.done = why, false
		if a.overlay == nil {
			a.overlay = c
		} else {
			a.pushOverlay(c)
		}
	}
	h := runHooks{failed: func(err error) { back(db.AsError(err).Error()) }}
	h.cancelled = func() { c.done, a.overlay = false, c }
	if c.info != nil { // the statement replaces the configuration whole
		seen, kind, parent := c.info.Config, c.kind, c.parent
		h.before = func(ctx context.Context, conn db.Conn) error {
			ca, ok := db.As[db.ConfigAdmin](conn)
			if !ok {
				return db.ErrNotSupported
			}
			now, err := ca.ReadConfig(ctx, kind, parent, name)
			if err == nil && now.Config != seen {
				err = errors.New("another client changed the configuration since it was read: nothing was written (copy your changes, then read it again)")
			}
			return err
		}
	}
	h.done = func() {
		if c.kind != db.ConfigConsumer {
			a.connState(c.connID).refreshSchema(metaKey{})
			// the open views show what they can do now
			for _, t := range a.tabs {
				if k, ok := t.(*KeysTab); ok && k.connID == c.connID && k.schema == name {
					k.loadTraits()
				}
			}
		}
		if c.then != nil {
			c.then()
		}
	}
	a.reviewRunWith(c.connID, "", title, st, h)
}

// reread asks before losing what was typed.
func (c *ConfigDialog) reread() {
	if !c.again && c.code.Text() != c.was {
		c.again = true
		return
	}
	c.load()
}

func (c *ConfigDialog) Layout(gtx C) D {
	a, th := c.app, c.app.th
	if c.canc.Clicked(gtx) || c.d.close.Clicked(gtx) {
		c.done = true
	}
	if c.ok.Clicked(gtx) {
		c.apply()
	}
	if c.reload.Clicked(gtx) {
		c.reread()
	}
	title := "New " + configNames[c.kind]
	if c.name != "" {
		title = upper(configNames[c.kind][:1]) + configNames[c.kind][1:] + " " + c.name
	}
	ro := a.connReadOnly(c.connID)
	note := func(s string, col colorNRGBA) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			if s == "" {
				return D{}
			}
			return layout.Inset{Bottom: 8}.Layout(gtx, func(gtx C) D { return a.selText(gtx, "cfg/"+s[:min(12, len(s))], fontSans, 12, col, s, 0) })
		})
	}
	return c.d.layout(gtx, th, 760, icSettings, title, func(gtx C) D {
		var ch []layout.FlexChild
		if c.name == "" {
			ch = append(ch, layout.Rigid(func(gtx C) D {
				return layout.Inset{Bottom: 8}.Layout(gtx, func(gtx C) D {
					return formRow(gtx, th, "Name", 60, func(gtx C) D { return textField(gtx, th, &c.nameEd, "name of the "+configNames[c.kind], true) })
				})
			}))
		}
		if c.info != nil {
			ch = append(ch, layout.Rigid(func(gtx C) D { return a.factLines(gtx, "cfg/"+c.name, c.info.Facts) }),
				layout.Rigid(layout.Spacer{Height: 8}.Layout), note(c.info.Warning, pal.Warn))
		}
		ch = append(ch, note(c.hint, pal.TextDim),
			layout.Rigid(func(gtx C) D {
				if c.loading {
					return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Loading…")
				}
				if c.name != "" && c.info == nil {
					return D{}
				}
				gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(300)))
				return rborder(gtx, pal.Border, pal.CodeBg, 6, func(gtx C) D { return inset(1).Layout(gtx, c.code.Layout) })
			}),
			layout.Rigid(func(gtx C) D {
				if c.err == "" {
					return D{}
				}
				return layout.Inset{Top: 8}.Layout(gtx, func(gtx C) D { return a.selText(gtx, "cfgerr", fontMono, 12, pal.Err, c.err, 0) })
			}))
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
	}, footerButtons(func(gtx C) D {
		if c.name == "" {
			return D{}
		}
		if c.again {
			return pillButton(gtx, th, &c.reload, icRefresh, "Discard changes and read again", pal.Warn, pal.Hover)
		}
		return pillButton(gtx, th, &c.reload, icRefresh, "Read again", pal.Text, pal.Hover)
	},
		func(gtx C) D {
			label := "Cancel"
			if ro {
				label = "Close"
			}
			return pillButton(gtx, th, &c.canc, nil, label, pal.Text, pal.Hover)
		},
		func(gtx C) D {
			if ro || c.name != "" && c.info == nil {
				return D{}
			}
			return button(gtx, th, &c.ok, "Review…", pal.Accent)
		},
	))
}

// factLines lists facts in two columns.
func (a *App) factLines(gtx C, key string, facts [][2]string) D {
	line := func(gtx C, i int) D {
		if i >= len(facts) {
			return D{Size: image.Pt(gtx.Constraints.Max.X, 0)}
		}
		f := facts[i]
		gtx.Constraints.Min.X = gtx.Constraints.Max.X
		return layout.Inset{Bottom: 3, Right: 10}.Layout(gtx, func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(150), gtx.Dp(150)
					return lbl(gtx, a.th, fontSans, 12, pal.TextDim, f[0])
				}),
				layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "fact/"+key+"/"+f[0], fontSans, 12, pal.TextBright, f[1]) }),
			)
		})
	}
	var ch []layout.FlexChild
	n := (len(facts) + 1) / 2
	for i := range n {
		ch = append(ch, layout.Rigid(func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Flexed(0.5, func(gtx C) D { return line(gtx, i) }),
				layout.Flexed(0.5, func(gtx C) D { return line(gtx, i+n) }))
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
}
