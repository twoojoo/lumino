package ui

import (
	"context"
	"fmt"
	"image"
	"slices"
	"sort"
	"strings"
	"time"

	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// The key browser of key-value stores (db.KeyBrowser): the keys found by
// an incremental scan on the left, as a tree or a list, and the selected
// key on the right (keydetail.go).

const (
	keysPerScan = 1000    // keys added by "Load more"
	maxKeys     = 500_000 // kept in memory
)

// keyEntry is a listed key; at is when it was read (its TTL goes down).
type keyEntry struct {
	db.KeyInfo
	at time.Time
}

// ttlLeft is the time a key has left.
func (e *keyEntry) ttlLeft() time.Duration {
	if e.TTL < 0 {
		return db.NoTTL
	}
	return max(0, e.TTL-time.Since(e.at))
}

// keyNode is a prefix of the tree.
type keyNode struct {
	name   string
	prefix string // whole, with the final separator
	kids   map[string]*keyNode
	leaves []*keyEntry
	n      int // keys below
}

// keyLine is a visible line: a prefix or a key.
type keyLine struct {
	node  *keyNode
	key   *keyEntry
	depth int
	label string
}

func (l keyLine) id() string {
	if l.node != nil {
		return "p|" + l.node.prefix
	}
	return "k|" + l.key.Key
}

// KeysTab browses the keys of a database.
type KeysTab struct {
	a      *App
	connID string
	schema string

	pattern  widget.Editor
	typ      string // "" = all types
	keys     map[string]*keyEntry
	cursor   string
	finished bool
	scanned  int64
	scanning bool
	all      bool // the scan goes on to the end
	started  bool
	cancel   context.CancelFunc
	finding  context.CancelFunc // deletePrefix
	findGen  int
	gen      int
	err      error
	connGen  int

	flat     bool // list instead of tree
	expanded map[string]bool
	lines    []keyLine
	stale    bool // lines must be built again
	sel      map[string]bool
	cur      string // line id
	list     widget.List
	clicks   map[string]*widget.Clickable
	tags     map[string]*int
	focusTag int
	width    int // px of the list
	dragTag  int
	dragging bool
	grabX    float32

	detail *keyDetail
	traits db.KeySpaceTraits

	typeBtn, searchBtn, clearBtn, newBtn, moreBtn, allBtn, delBtn, menuBtn widget.Clickable
	viewBtn                                                                [2]widget.Clickable
}

func newKeysTab(a *App, st prefs.TabState) *KeysTab {
	t := &KeysTab{a: a, connID: st.ConnID, schema: st.Schema, typ: st.SortField, flat: st.View == "list",
		expanded: map[string]bool{}, sel: map[string]bool{}, clicks: map[string]*widget.Clickable{}, tags: map[string]*int{}}
	t.pattern.SingleLine, t.pattern.Submit = true, true
	t.pattern.SetText(st.Filter)
	t.list.Axis = layout.Vertical
	t.detail = newKeyDetail(t)
	t.reset()
	return t
}

// openKeys shows the key browser of a database, reusing its tab; pattern
// "" leaves the current one.
func (a *App) openKeys(connID, schema, pattern string) *KeysTab {
	if i := a.findTab(func(t Tab) bool {
		k, ok := t.(*KeysTab)
		return ok && k.connID == connID && k.schema == schema
	}); i >= 0 {
		a.tabIdx = i
		t := a.tabs[i].(*KeysTab)
		if pattern != "" {
			t.search(pattern)
		}
		return t
	}
	t := newKeysTab(a, prefs.TabState{ConnID: connID, Schema: schema, Filter: pattern})
	a.addTab(t)
	return t
}

func (t *KeysTab) kb() db.KeyBrowser {
	cs := t.a.connState(t.connID)
	if cs.conn == nil {
		return nil
	}
	kb, _ := db.As[db.KeyBrowser](cs.conn)
	return kb
}

// loadTraits learns what can be done in the key space.
func (t *KeysTab) loadTraits() {
	cs := t.a.connState(t.connID)
	if cs.conn == nil {
		return
	}
	d, ok := db.As[db.KeySpaceDescriber](cs.conn)
	if !ok {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tr, err := d.KeySpaceTraits(ctx, t.schema)
		t.a.post(func() {
			if err == nil { // else the scan shows the error
				t.traits = tr
			}
		})
	}()
}

// oneType reports whether all the keys are of the same type: nothing to
// tell apart.
func (t *KeysTab) oneType() bool {
	kb := t.kb()
	return kb != nil && len(kb.KeyTypes()) == 1
}

func (t *KeysTab) Title() string      { return t.schema + " · keys" }
func (t *KeysTab) Icon() *widget.Icon { return icKey }
func (t *KeysTab) ConnID() string     { return t.connID }
func (t *KeysTab) Focused(gtx C) bool {
	return gtx.Focused(&t.pattern) || t.detail.focused(gtx)
}
func (t *KeysTab) Dirty() string { return t.detail.dirty() }
func (t *KeysTab) StatusInfo() string {
	s := fmt.Sprintf("%s · %d key(s) listed", t.schema, len(t.keys))
	if n := len(t.selected()); n > 1 {
		s += fmt.Sprintf(" · %d selected", n)
	}
	return s
}
func (t *KeysTab) State() prefs.TabState {
	st := prefs.TabState{Kind: "keys", ConnID: t.connID, Schema: t.schema, Filter: t.pattern.Text(), SortField: t.typ}
	if t.flat {
		st.View = "list"
	}
	return st
}
func (t *KeysTab) Disconnected() {
	t.stop()
	t.stopFinding()
	t.detail.disconnected()
}
func (t *KeysTab) Dispose()    { t.forgetScan(t.cursor); t.Disconnected() }
func (t *KeysTab) refreshTab() { t.search(t.pattern.Text()) }
func (t *KeysTab) saveTab()    { t.detail.save() }
func (t *KeysTab) stopFinding() {
	t.findGen++
	if t.finding != nil {
		t.finding()
		t.finding = nil
	}
}
func (t *KeysTab) stopTab() {
	if t.finding != nil {
		t.stopFinding()
		t.a.flash("Stopped: nothing was deleted", false)
		return
	}
	if t.scanning {
		t.stop()
		t.a.flash("Scan stopped", false)
	}
}

// forgetScan tells the server that nobody goes on with a scan.
func (t *KeysTab) forgetScan(cursor string) {
	cs := t.a.connState(t.connID)
	if cursor == "" || cs.conn == nil {
		return
	}
	if e, ok := db.As[db.KeyScanEnder](cs.conn); ok {
		go e.EndScan(cursor)
	}
}

func (t *KeysTab) reset() {
	t.forgetScan(t.cursor)
	t.keys, t.cursor, t.finished, t.scanned, t.err = map[string]*keyEntry{}, "", false, 0, nil
	t.sel, t.stale, t.all = map[string]bool{}, true, false
	t.list.Position = layout.Position{}
	if len(t.clicks) > 2000 {
		t.clicks, t.tags = map[string]*widget.Clickable{}, map[string]*int{}
	}
}

func (t *KeysTab) stop() {
	t.gen++
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.scanning, t.all = false, false
}

// search starts a new scan.
func (t *KeysTab) search(pattern string) {
	t.stop()
	if t.pattern.Text() != pattern {
		t.pattern.SetText(pattern)
	}
	t.reset()
	t.a.scheduleSave()
	t.scan(false)
}

// scan goes on until it found more keys (all: until the end).
func (t *KeysTab) scan(all bool) {
	t.started = true
	if t.scanning || t.finished {
		t.all = t.all || all
		return
	}
	a := t.a
	t.scanning, t.all, t.err = true, all, nil
	t.gen++
	gen := t.gen
	q := db.KeyQuery{Pattern: t.pattern.Text(), Type: t.typ}
	a.connectOr(t.connID, func(cs *connState) {
		if gen != t.gen {
			return
		}
		kb := t.kb()
		if kb == nil {
			t.scanning, t.err = false, fmt.Errorf("this database has no key browser")
			return
		}
		if t.cursor == "" {
			t.loadTraits()
		}
		t.connGen = cs.gen
		ctx, cancel := context.WithCancel(context.Background())
		t.cancel = cancel
		target := len(t.keys) + keysPerScan
		var step func(cursor string)
		step = func(cursor string) {
			go func() {
				p, err := kb.ScanKeys(ctx, t.schema, q, cursor, keysPerScan)
				at := time.Now()
				a.post(func() {
					if gen != t.gen {
						// these keys aren't listed: going on from the cursor
						// before must find them again
						t.forgetScan(p.Cursor)
						return
					}
					for _, k := range p.Keys {
						t.keys[k.Key] = &keyEntry{k, at}
					}
					t.stale = t.stale || len(p.Keys) > 0
					t.scanned += p.Scanned
					if err != nil {
						t.stop()
						t.err = err
						return
					}
					t.cursor, t.finished = p.Cursor, p.Cursor == ""
					switch {
					case t.finished, !t.all && len(t.keys) >= target, len(t.keys) >= maxKeys:
						if len(t.keys) >= maxKeys && !t.finished {
							a.flash(fmt.Sprintf("%d keys listed: narrow the pattern to see others", len(t.keys)), true)
						}
						t.stop()
					default:
						step(p.Cursor)
					}
				})
			}()
		}
		step(t.cursor)
	}, func(err error) {
		if gen == t.gen {
			t.scanning, t.err = false, err
		}
	})
}

// natLess orders names with their numbers by value.
func natLess(a, b string) bool {
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if digit(a[i]) && digit(b[j]) {
			si, sj := i, j
			for i < len(a) && digit(a[i]) {
				i++
			}
			for j < len(b) && digit(b[j]) {
				j++
			}
			x, y := strings.TrimLeft(a[si:i], "0"), strings.TrimLeft(b[sj:j], "0")
			if len(x) != len(y) {
				return len(x) < len(y)
			}
			if x != y {
				return x < y
			}
			continue
		}
		if a[i] != b[j] {
			return a[i] < b[j]
		}
		i, j = i+1, j+1
	}
	if len(a)-i != len(b)-j {
		return len(a)-i < len(b)-j
	}
	return a < b
}

// build makes the visible lines.
func (t *KeysTab) build() {
	t.stale = false
	kb := t.kb()
	sep := ":"
	display := func(s string) string { return s }
	if kb != nil {
		sep, display = kb.KeySeparator(), kb.DisplayKey
	}
	t.lines = t.lines[:0]
	sorted := make([]*keyEntry, 0, len(t.keys))
	for _, k := range t.keys {
		sorted = append(sorted, k)
	}
	sort.Slice(sorted, func(i, j int) bool { return natLess(sorted[i].Key, sorted[j].Key) })
	if t.flat {
		for _, k := range sorted {
			t.lines = append(t.lines, keyLine{key: k, label: display(k.Key)})
		}
		return
	}
	root := &keyNode{}
	for _, k := range sorted {
		n, rest := root, k.Key
		n.n++
		for {
			i := strings.Index(rest, sep)
			if i < 0 || i+len(sep) >= len(rest) {
				break
			}
			part := rest[:i]
			rest = rest[i+len(sep):]
			kid := n.kids[part]
			if kid == nil {
				kid = &keyNode{name: part, prefix: k.Key[:len(k.Key)-len(rest)]}
				if n.kids == nil {
					n.kids = map[string]*keyNode{}
				}
				n.kids[part] = kid
			}
			kid.n++
			n = kid
		}
		n.leaves = append(n.leaves, k)
	}
	var walk func(n *keyNode, depth int)
	walk = func(n *keyNode, depth int) {
		names := make([]string, 0, len(n.kids))
		for k := range n.kids {
			names = append(names, k)
		}
		sort.Slice(names, func(i, j int) bool { return natLess(names[i], names[j]) })
		for _, name := range names {
			kid := n.kids[name]
			label := display(name)
			if name == "" {
				label = `""`
			}
			t.lines = append(t.lines, keyLine{node: kid, depth: depth, label: label})
			if t.expanded[kid.prefix] {
				walk(kid, depth+1)
			}
		}
		for _, k := range n.leaves {
			t.lines = append(t.lines, keyLine{key: k, depth: depth, label: display(k.Key[len(n.prefix):])})
		}
	}
	walk(root, 0)
}

// selected lists the selected keys.
func (t *KeysTab) selected() []string {
	var out []string
	for k := range t.sel {
		if t.keys[k] != nil {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (t *KeysTab) typeOf(name string) (db.KeyType, int) {
	if kb := t.kb(); kb != nil {
		for i, x := range kb.KeyTypes() {
			if x.Name == name {
				return x, i
			}
		}
	}
	return db.KeyType{Name: name, Label: name, Short: strings.ToUpper(name)}, -1
}

// typeColor tells the types apart.
func typeColor(i int) colorNRGBA {
	c := []colorNRGBA{pal.Info, pal.Accent, pal.Ok, pal.Func, pal.Number, pal.Keyword, pal.Warn, pal.Type}
	if i < 0 {
		return pal.TextDim
	}
	return c[i%len(c)]
}

func (t *KeysTab) typeBadge(gtx C, name string, w unit.Dp) D {
	ty, i := t.typeOf(name)
	c := typeColor(i)
	return rbg(gtx, withAlpha(c, 0x26), 4, func(gtx C) D {
		gtx.Constraints.Min = image.Pt(gtx.Dp(w), 0)
		if w > 0 {
			gtx.Constraints.Max.X = gtx.Dp(w)
		}
		return insetHV(4, 1).Layout(gtx, func(gtx C) D {
			return layout.Center.Layout(gtx, func(gtx C) D { return lbl(gtx, t.a.th, fontBold, 9.5, c, ty.Short) })
		})
	})
}

func (t *KeysTab) index(id string) int {
	return slices.IndexFunc(t.lines, func(l keyLine) bool { return l.id() == id })
}

// choose selects a line: a key is shown, a prefix opens (toggle).
func (t *KeysTab) choose(i int, mods key.Modifiers, toggle bool) {
	if i < 0 || i >= len(t.lines) {
		return
	}
	l := t.lines[i]
	switch {
	case l.node != nil:
		t.cur = l.id()
		if toggle {
			t.toggle(l.node.prefix)
		}
		if !mods.Contain(key.ModShortcut) {
			t.sel = map[string]bool{}
		}
		return
	case mods.Contain(key.ModShortcut):
		if t.sel[l.key.Key] {
			delete(t.sel, l.key.Key)
		} else {
			t.sel[l.key.Key] = true
		}
		t.cur = l.id()
		return
	case mods.Contain(key.ModShift):
		if j := t.index(t.cur); j >= 0 {
			t.sel = map[string]bool{}
			for x := min(i, j); x <= max(i, j); x++ {
				if k := t.lines[x].key; k != nil {
					t.sel[k.Key] = true
				}
			}
		}
		return // the range keeps its start
	}
	k := l.key.Key
	t.detail.leave(func() {
		t.sel, t.cur = map[string]bool{k: true}, "k|"+k
		t.detail.open(k)
	})
}

func (t *KeysTab) toggle(prefix string) {
	if t.expanded[prefix] {
		delete(t.expanded, prefix)
	} else {
		t.expanded[prefix] = true
	}
	t.stale = true
}

// reveal selects a key and opens the prefixes above it.
func (t *KeysTab) reveal(k string) {
	sep := ":"
	if kb := t.kb(); kb != nil {
		sep = kb.KeySeparator()
	}
	for i := 0; i < len(k); i++ {
		if strings.HasPrefix(k[i:], sep) {
			t.expanded[k[:i+len(sep)]] = true
		}
	}
	t.sel, t.cur, t.stale = map[string]bool{k: true}, "k|"+k, true
}

// showKey lists and opens a key (from another view).
func (t *KeysTab) showKey(k string) { t.showThen(k, func() {}) }

// showThen goes on with then, unless the user keeps the unsaved changes of
// another key.
func (t *KeysTab) showThen(k string, then func()) {
	t.detail.leave(func() {
		if t.keys[k] == nil {
			t.keys[k] = &keyEntry{db.KeyInfo{Key: k, TTL: db.NoTTL, Size: -1}, time.Now()}
		}
		t.reveal(k)
		t.detail.open(k)
		then()
	})
}

// updated stores what was just read of a key.
func (t *KeysTab) updated(i db.KeyInfo) {
	t.keys[i.Key] = &keyEntry{i, time.Now()}
	t.stale = true
}

func (t *KeysTab) removed(k string) {
	delete(t.keys, k)
	delete(t.sel, k)
	t.stale = true
}

// deleteKeys deletes keys after a confirmation.
func (t *KeysTab) deleteKeys(keys []string, what string) { t.dropKeys(keys, what, false) }

// dropKeys deletes keys, or purges them with their history.
func (t *KeysTab) dropKeys(keys []string, what string, purge bool) {
	a, kb := t.a, t.kb()
	if len(keys) == 0 || kb == nil || !a.allowMutation(t.connID, "Deleting keys") {
		return
	}
	var b strings.Builder
	ask := "Delete"
	if purge {
		ask = "Purge"
	}
	fmt.Fprintf(&b, "%s %s from %s of %s?\n", ask, what, t.schema, a.connState(t.connID).name())
	for i, k := range keys {
		if i == 10 {
			fmt.Fprintf(&b, "\n… and %d more", len(keys)-10)
			break
		}
		b.WriteString("\n" + kb.DisplayKey(k))
	}
	verb, title, run := "Delete", "Delete keys", kb.DeleteKeys
	switch {
	case purge:
		p, ok := db.As[db.KeyPurger](a.connState(t.connID).conn)
		if !ok {
			return
		}
		verb, title, run = "Purge", "Purge keys", p.PurgeKeys
		b.WriteString("\n\nTheir history is deleted too. It can't be undone.")
	case t.traits.Deleted != "":
		b.WriteString("\n\n" + upper(t.traits.Deleted[:1]) + t.traits.Deleted[1:] + ".")
	default:
		b.WriteString("\n\nIt can't be undone.")
	}
	c := newConfirm(a, title, b.String(), true, func(bool) {
		desc := fmt.Sprintf("Deleting %d key(s)", len(keys))
		a.flash(desc+"…", false)
		go func() {
			n, err := run(context.Background(), t.schema, keys, func(n int64) {
				a.post(func() { a.flash(fmt.Sprintf("%s: %d done…", desc, n), false) })
			})
			a.post(func() {
				if err != nil {
					a.flash(fmt.Sprintf("%s failed after %d: %v", desc, n, err), true)
					if a.connState(t.connID).status == stReady { // a scan would connect again
						t.search(t.pattern.Text())
					}
					return
				}
				a.flash(fmt.Sprintf("%d key(s) deleted", n), false)
				for _, k := range keys {
					t.removed(k)
					if t.detail.key == k {
						t.detail.close()
					}
				}
				a.connState(t.connID).refreshCatalog("")
			})
		}()
	})
	c.okLabel = verb
	if a.connProtected(t.connID) {
		c.typeName, c.prodCtx = a.connState(t.connID).name(), a.connState(t.connID).name()
	}
	a.pushOverlay(c) // it may come from a scan, over another dialog
}

// deletePrefix finds every key below a prefix (listed or not), then asks.
func (t *KeysTab) deletePrefix(prefix string) {
	a, kb := t.a, t.kb()
	if kb == nil || !a.allowMutation(t.connID, "Deleting keys") {
		return
	}
	t.stopFinding()
	gen := t.findGen
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.finding = cancel
	a.flash("Looking for the keys under "+kb.DisplayKey(prefix)+"… (Esc stops)", false)
	go func() {
		defer cancel()
		found := map[string]bool{}
		cursor := ""
		for {
			p, err := kb.ScanKeys(ctx, t.schema, db.KeyQuery{Pattern: kb.PrefixPattern(prefix)}, cursor, 1000)
			if err != nil {
				a.post(func() {
					if gen == t.findGen {
						t.finding = nil
						a.flash("Delete: "+err.Error(), true)
					}
				})
				return
			}
			for _, k := range p.Keys {
				if strings.HasPrefix(k.Key, prefix) {
					found[k.Key] = true
				}
			}
			if cursor = p.Cursor; cursor == "" {
				break
			}
			n := len(found)
			a.post(func() {
				if gen == t.findGen {
					a.flash(fmt.Sprintf("Looking for the keys under %s: %d found… (Esc stops)", kb.DisplayKey(prefix), n), false)
				}
			})
		}
		keys := make([]string, 0, len(found))
		for k := range found {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		a.post(func() {
			if gen != t.findGen {
				return // stopped
			}
			t.finding = nil
			if len(keys) == 0 {
				a.flash("No key left under "+kb.DisplayKey(prefix), false)
				t.search(t.pattern.Text())
				return
			}
			t.deleteKeys(keys, fmt.Sprintf("the %d key(s) under %s", len(keys), kb.DisplayKey(prefix)))
		})
	}()
}

func (t *KeysTab) contextMenu(l keyLine) {
	a, kb := t.a, t.kb()
	if kb == nil {
		return
	}
	var items []*menuItem
	add := func(ic *widget.Icon, label string, danger bool, fn func()) {
		items = append(items, &menuItem{icon: ic, label: label, danger: danger, action: fn})
	}
	ro := a.connReadOnly(t.connID)
	if l.node != nil {
		p := l.node.prefix
		add(icFilter, "Show only this prefix", false, func() { t.search(kb.PrefixPattern(p)) })
		if !ro {
			add(icAdd, "New key here…", false, func() { t.detail.leave(func() { t.detail.newKey(p) }) })
		}
		add(icCopyText, "Copy prefix", false, func() { a.copyLater(p) })
		if !ro {
			items = append(items, &menuItem{sep: true})
			add(icDelete, "Delete the keys under it…", true, func() { t.deletePrefix(p) })
		}
	} else {
		k := l.key.Key
		add(icOpen, "Open", false, func() { t.showKey(k) })
		add(icConsole, "Read in new console", false, func() { a.newConsole(t.connID, t.schema, kb.ReadStatement(t.schema, k, l.key.Type)) })
		if ty, _ := t.typeOf(l.key.Type); ty.Log {
			add(icLogs, "Messages", false, func() { a.openLog(t.connID, t.schema, k) })
		}
		if _, ok := db.As[db.KeyHistorian](a.connState(t.connID).conn); ok {
			add(icHistory, "History", false, func() { t.showThen(k, t.detail.showHistory) })
		}
		add(icCopyText, "Copy name", false, func() { a.copyLater(k) })
		if !ro {
			items = append(items, &menuItem{sep: true})
			add(icDelete, "Delete…", true, func() { t.deleteKeys([]string{k}, "this key") })
			if _, ok := db.As[db.KeyPurger](a.connState(t.connID).conn); ok {
				add(icClear, "Purge with its history…", true, func() { t.dropKeys([]string{k}, "this key", true) })
			}
			if s := t.selected(); len(s) > 1 && t.sel[k] {
				add(icDelete, fmt.Sprintf("Delete the %d selected keys…", len(s)), true, func() { t.deleteKeys(s, fmt.Sprintf("the %d selected keys", len(s))) })
			}
		}
	}
	a.overlay = &ContextMenu{app: a, at: a.pointer, title: l.label, items: items, sel: -1}
}

func (t *KeysTab) pickType() {
	kb := t.kb()
	if kb == nil {
		return
	}
	names, items := []string{""}, []string{"All types"}
	for _, x := range kb.KeyTypes() {
		names, items = append(names, x.Name), append(items, x.Label)
	}
	p := newPicker(t.a, "Type of the keys", items, false, nil)
	p.onPickIndex = func(i int) {
		t.typ = names[i]
		t.search(t.pattern.Text())
	}
	t.a.overlay = p
}

func (t *KeysTab) onKey(e key.Event) {
	i := t.index(t.cur)
	switch e.Name {
	case key.NameDownArrow, key.NameUpArrow:
		d := 1
		if e.Name == key.NameUpArrow {
			d = -1
		}
		if i += d; i < 0 && d > 0 {
			i = 0
		}
		if i >= 0 && i < len(t.lines) {
			t.choose(i, 0, false)
			if p := t.list.Position; i < p.First {
				t.list.ScrollTo(i)
			} else if p.Count > 0 && i >= p.First+p.Count-1 {
				t.list.ScrollTo(max(0, i-p.Count+2))
			}
		}
	case key.NameRightArrow, key.NameLeftArrow, key.NameReturn, key.NameEnter:
		if i < 0 {
			return
		}
		if n := t.lines[i].node; n != nil {
			if open := t.expanded[n.prefix]; e.Name != key.NameRightArrow && e.Name != key.NameLeftArrow || open == (e.Name == key.NameLeftArrow) {
				t.toggle(n.prefix)
			}
		} else if e.Name == key.NameLeftArrow {
			for j := i - 1; j >= 0; j-- {
				if t.lines[j].depth < t.lines[i].depth {
					t.choose(j, 0, false)
					break
				}
			}
		}
	case key.NameDeleteForward:
		if s := t.selected(); len(s) > 0 {
			t.deleteKeys(s, fmt.Sprintf("%d key(s)", len(s)))
		}
	case "A":
		for _, l := range t.lines {
			if l.key != nil {
				t.sel[l.key.Key] = true
			}
		}
	case "C":
		if s := t.selected(); len(s) > 0 {
			t.a.copyLater(strings.Join(s, "\n"))
		}
	}
}

func (t *KeysTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	if !t.started {
		t.scan(false)
	}
	for {
		ev, ok := t.pattern.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			t.search(t.pattern.Text())
		}
	}
	if t.searchBtn.Clicked(gtx) {
		if t.scanning {
			t.stopTab()
		} else {
			t.search(t.pattern.Text())
		}
	}
	if t.clearBtn.Clicked(gtx) {
		t.search("")
	}
	if t.typeBtn.Clicked(gtx) {
		t.pickType()
	}
	if t.newBtn.Clicked(gtx) && a.allowMutation(t.connID, "New key") {
		t.detail.leave(func() { t.detail.newKey("") })
	}
	if t.moreBtn.Clicked(gtx) {
		t.scan(false)
	}
	if t.allBtn.Clicked(gtx) {
		t.scan(true)
	}
	if t.delBtn.Clicked(gtx) {
		s := t.selected()
		t.deleteKeys(s, fmt.Sprintf("the %d selected keys", len(s)))
	}
	if t.menuBtn.Clicked(gtx) {
		a.overlay = &ContextMenu{app: a, at: a.pointer, items: a.keySpaceMenu(t.connID, t.schema, true), sel: -1}
	}
	for i := range t.viewBtn {
		if t.viewBtn[i].Clicked(gtx) {
			t.flat, t.stale = i == 1, true
			a.scheduleSave()
		}
	}
	hint := "pattern"
	if kb := t.kb(); kb != nil {
		hint = kb.PatternHint()
	}
	ty, ti := t.typeOf(t.typ)
	label, tc := "All types", pal.Text
	if t.typ != "" {
		label, tc = ty.Label, typeColor(ti)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return iconText(gtx, th, icKey, 13, pal.TextBright, t.schema) }),
						layout.Rigid(layout.Spacer{Width: 12}.Layout),
						layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &t.pattern, hint, true) }),
						layout.Rigid(func(gtx C) D {
							if t.pattern.Text() == "" {
								return D{}
							}
							return iconOnly(gtx, &t.clearBtn, icClear, 15)
						}),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.oneType() {
								return D{}
							}
							return pillButton(gtx, th, &t.typeBtn, icFilter, label, tc, pal.Hover)
						}),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.scanning {
								return pillButton(gtx, th, &t.searchBtn, icStop, "Stop", pal.Text, pal.Hover)
							}
							return pillButton(gtx, th, &t.searchBtn, icSearch, "Search", pal.OnAccent, pal.Accent)
						}),
						layout.Rigid(func(gtx C) D { return layout.Inset{Left: 8, Right: 8}.Layout(gtx, vsep) }),
						layout.Rigid(func(gtx C) D {
							if a.connReadOnly(t.connID) {
								return D{}
							}
							return pillButton(gtx, th, &t.newBtn, icAdd, "New key", pal.Text, colorNRGBA{})
						}),
						layout.Rigid(func(gtx C) D { return iconOnly(gtx, &t.menuBtn, icMore, 17) }),
						layout.Rigid(func(gtx C) D {
							return layout.Inset{Left: 6}.Layout(gtx, func(gtx C) D { return a.connBadges(gtx, t.connID) })
						}),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, func(gtx C) D {
			w := t.width
			if w == 0 {
				w = gtx.Constraints.Max.X * 2 / 5
			}
			w = max(gtx.Dp(240), min(w, gtx.Constraints.Max.X-gtx.Dp(320)))
			d := layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					gtx.Constraints = layout.Exact(image.Pt(w, gtx.Constraints.Max.Y))
					return t.layoutKeys(gtx)
				}),
				layout.Rigid(func(gtx C) D { return vline(gtx, pal.Border) }),
				layout.Flexed(1, t.detail.Layout),
			)
			t.layoutResize(gtx, d.Size, w)
			return d
		}),
	)
}

// layoutResize lets the edge between the list and the key be dragged.
func (t *KeysTab) layoutResize(gtx C, size image.Point, w int) {
	st := clip.Rect(image.Rect(w-gtx.Dp(3), 0, w+gtx.Dp(3), size.Y)).Push(gtx.Ops)
	pointer.CursorColResize.Add(gtx.Ops)
	event.Op(gtx.Ops, &t.dragTag)
	st.Pop()
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: &t.dragTag, Kinds: pointer.Press | pointer.Drag | pointer.Release | pointer.Cancel})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok {
			switch pe.Kind {
			case pointer.Press:
				t.dragging, t.grabX = true, pe.Position.X-float32(w)
			case pointer.Drag:
				if t.dragging {
					t.width = int(pe.Position.X - t.grabX)
				}
			default:
				t.dragging = false
			}
		}
	}
}

func (t *KeysTab) layoutKeys(gtx C) D {
	a, th := t.a, t.a.th
	if t.stale {
		t.build()
	}
	area := clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops)
	event.Op(gtx.Ops, &t.focusTag)
	area.Pop()
	filters := []event.Filter{key.FocusFilter{Target: &t.focusTag}, key.Filter{Focus: &t.focusTag, Name: "A", Required: key.ModShortcut},
		key.Filter{Focus: &t.focusTag, Name: "C", Required: key.ModShortcut}}
	for _, n := range []key.Name{key.NameUpArrow, key.NameDownArrow, key.NameLeftArrow, key.NameRightArrow, key.NameReturn, key.NameEnter, key.NameDeleteForward} {
		filters = append(filters, key.Filter{Focus: &t.focusTag, Name: n})
	}
	for {
		ev, ok := gtx.Event(filters...)
		if !ok {
			break
		}
		if e, ok := ev.(key.Event); ok && e.State == key.Press {
			t.onKey(e)
		}
	}
	if len(t.lines) > 0 {
		gtx.Execute(opInvalidateIn(gtx, time.Second)) // the TTLs go down
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Flexed(1, func(gtx C) D {
			gtx.Constraints.Min = gtx.Constraints.Max
			switch {
			case t.err != nil && len(t.keys) == 0:
				return inset(12).Layout(gtx, func(gtx C) D {
					return a.selText(gtx, "keyserr/"+t.connID+t.schema, fontMono, 12, pal.Err, db.AsError(t.err).Error(), 0)
				})
			case len(t.keys) == 0:
				s := "No keys here yet"
				switch {
				case t.scanning:
					s = "Looking for keys…"
				case !t.finished:
					s = "No key found so far"
				case strings.TrimSpace(t.pattern.Text()) != "" || t.typ != "":
					s = "No key matches"
				}
				return layout.Center.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.TextDim, s) })
			}
			return material.List(th, &t.list).Layout(gtx, len(t.lines), t.layoutLine)
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 8, Right: 6, Top: 3, Bottom: 3}.Layout(gtx, t.layoutFooter)
			})
		}),
	)
}

func (t *KeysTab) layoutFooter(gtx C) D {
	th := t.a.th
	s, c := fmt.Sprintf("%d keys", len(t.keys)), pal.TextDim
	switch {
	case t.err != nil:
		s, c = db.AsError(t.err).Error(), pal.Err
	case t.scanning:
		s += fmt.Sprintf(", ~%d looked at…", t.scanned)
	case !t.finished:
		s += ", there are more"
	}
	sel := t.selected()
	view := 0
	if t.flat {
		view = 1
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx C) D { return segmented(gtx, th, t.viewBtn[:], []string{"Tree", "List"}, view) }),
		layout.Rigid(layout.Spacer{Width: 8}.Layout),
		layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 11.5, c, s) }),
		layout.Rigid(func(gtx C) D {
			if len(sel) < 2 || t.a.connReadOnly(t.connID) {
				return D{}
			}
			return pillButton(gtx, th, &t.delBtn, icDelete, fmt.Sprintf("Delete %d…", len(sel)), pal.Err, colorNRGBA{})
		}),
		layout.Rigid(func(gtx C) D {
			if t.finished || t.scanning {
				return D{}
			}
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.moreBtn, nil, "More", pal.Text, pal.Hover) }),
				layout.Rigid(layout.Spacer{Width: 4}.Layout),
				layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &t.allBtn, nil, "All", pal.Text, pal.Hover) }),
			)
		}),
	)
}

func (t *KeysTab) layoutLine(gtx C, i int) D {
	if i >= len(t.lines) {
		return D{}
	}
	a, th := t.a, t.a.th
	l := t.lines[i]
	id := l.id()
	cl, tg := t.clicks[id], t.tags[id]
	if cl == nil {
		cl, tg = new(widget.Clickable), new(int)
		t.clicks[id], t.tags[id] = cl, tg
	}
	for {
		c, ok := cl.Update(gtx)
		if !ok {
			break
		}
		gtx.Execute(key.FocusCmd{Tag: &t.focusTag})
		t.choose(i, c.Modifiers, true)
	}
	for {
		ev, ok := gtx.Event(pointer.Filter{Target: tg, Kinds: pointer.Press})
		if !ok {
			break
		}
		if pe, ok := ev.(pointer.Event); ok && pe.Buttons == pointer.ButtonSecondary {
			t.contextMenu(l)
		}
	}
	return cl.Layout(gtx, func(gtx C) D {
		sz := image.Pt(gtx.Constraints.Max.X, gtx.Dp(25))
		m := gtx.Dp(4)
		textC := pal.Text
		switch {
		case t.cur == id || l.key != nil && t.sel[l.key.Key]:
			fillRRect(gtx, pal.Selected, image.Rect(m, 0, sz.X-m, sz.Y), gtx.Dp(4))
			textC = pal.TextBright
		case cl.Hovered():
			fillRRect(gtx, pal.Hover, image.Rect(m, 0, sz.X-m, sz.Y), gtx.Dp(4))
		}
		area := clip.Rect{Max: sz}.Push(gtx.Ops)
		event.Op(gtx.Ops, tg)
		area.Pop()
		gtx.Constraints = layout.Exact(sz)
		return layout.Inset{Left: unit.Dp(8 + 14*l.depth), Right: 12}.Layout(gtx, func(gtx C) D {
			return layout.W.Layout(gtx, func(gtx C) D {
				if l.node != nil {
					ic, open := icSchema, icCollapse
					if t.expanded[l.node.prefix] {
						ic, open = icSchemaOpen, icExpand
					}
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return mdi(gtx, open, pal.TextDim, 14) }),
						layout.Rigid(layout.Spacer{Width: 3}.Layout),
						layout.Rigid(func(gtx C) D { return mdi(gtx, ic, pal.Accent, 14) }),
						layout.Rigid(layout.Spacer{Width: 7}.Layout),
						layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "keys/"+id, fontMono, 12, textC, l.label) }),
						layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.TextDim, itoa(l.node.n)) }),
					)
				}
				cell := func(s string, w unit.Dp, c colorNRGBA) layout.FlexChild {
					return layout.Rigid(func(gtx C) D {
						gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(w), gtx.Dp(w)
						return layout.E.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 11, c, s) })
					})
				}
				ttl, tc := "", pal.TextDim
				if left := l.key.ttlLeft(); left >= 0 {
					ttl = db.FormatTTL(left)
					if left < time.Minute {
						tc = pal.Warn
					}
				}
				size := ""
				if l.key.Size >= 0 {
					size = db.HumanBytes(l.key.Size)
				}
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx C) D {
						if t.oneType() {
							return mdi(gtx, icKey, pal.TextDim, 13)
						}
						return t.typeBadge(gtx, l.key.Type, 56)
					}),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					layout.Flexed(1, func(gtx C) D { return a.tipLbl(gtx, "keys/"+id, fontMono, 12, textC, l.label) }),
					cell(ttl, 66, tc),
					cell(size, 58, pal.TextDim),
				)
			})
		})
	})
}

// keySpaceMenu lists what can be done on a whole database of keys.
func (a *App) keySpaceMenu(connID, schema string, console bool) []*menuItem {
	cs := a.connState(connID)
	var items []*menuItem
	add := func(ic *widget.Icon, label string, fn func()) {
		items = append(items, &menuItem{icon: ic, label: label, action: fn})
	}
	if console {
		add(icConsole, "New console here", func() { a.newConsole(connID, schema, "") })
	}
	if cs.conn == nil {
		return items
	}
	if _, ok := db.As[db.LiveMessages](cs.conn); ok {
		add(icEye, "Live messages", func() { a.openLive(connID, schema) })
	}
	if _, ok := db.As[db.SpaceAnalyzer](cs.conn); ok {
		label := "Memory analysis"
		if _, ok := db.As[db.KeySpaceDescriber](cs.conn); ok {
			label = "Space analysis"
		}
		add(icTree, label, func() { a.openSpace(connID, schema) })
	}
	if _, ok := db.As[db.ServerMonitor](cs.conn); ok {
		add(icCluster, "Server activity", func() { a.openMonitor(connID) })
	}
	if ca := a.configAdmin(connID); ca != nil && !cs.opensSchemas() {
		add(icSettings, "Configuration…", func() { a.openConfig(connID, db.ConfigKeys, "", schema, nil) })
		if log := ca.LogOf(db.ConfigKeys, schema); log != "" {
			add(icLogs, "Messages of its stream", func() { a.openLog(connID, "", log) })
		}
	}
	return items
}
