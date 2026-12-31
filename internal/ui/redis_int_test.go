//go:build dev && integration

package ui

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// keyHarness drives the app on a key-value target. The tests of this file
// use databases of their own, so they can run together.
type keyHarness struct {
	*harness
	t      *testing.T
	id     string
	schema string
	conn   db.Conn
	s      db.Session
}

func newKeyHarness(t *testing.T, target, schema string, change func(*db.Config)) *keyHarness {
	t.Helper()
	tg := dbtest.KeyTargets()[target]
	if schema != "" {
		tg.Schema = schema
	}
	conn := dbtest.OpenKeys(t, tg)
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "kv-"+target, target+" dev", true
	if change != nil {
		change(&cfg)
	}
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	h.wait = 20 * time.Second
	k := &keyHarness{harness: h, t: t, id: cfg.ID, schema: tg.Schema, conn: conn, s: dbtest.KeySession(t, conn, tg.Schema)}
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState(cfg.ID).status == stReady })
	return k
}

// one runs a command and returns the first value of its result.
func (h *keyHarness) one(cmd string) string {
	h.t.Helper()
	rows := dbtest.Cmd(h.t, h.s, cmd)
	if len(rows) == 0 || len(rows[0]) == 0 || rows[0][0] == nil {
		return "<nil>"
	}
	return db.FormatValue(rows[0][len(rows[0])-1], db.KindText)
}

func (h *keyHarness) want(cmd, want string) {
	h.t.Helper()
	if got := h.one(cmd); got != want {
		h.t.Fatalf("%s = %q, want %q", cmd, got, want)
	}
}

// review checks the statements of the review dialog and applies them.
func (h *keyHarness) review(want string) {
	h.t.Helper()
	var rev *SQLReview
	h.waitFor("review of "+want, func() bool { rev, _ = h.a.overlay.(*SQLReview); return rev != nil })
	if !strings.Contains(rev.ed.Text(), want) {
		h.t.Fatalf("review %q misses %q", rev.ed.Text(), want)
	}
	h.a.overlay = nil
	rev.done = true
	rev.apply()
}

func (h *keyHarness) form(vals ...string) {
	h.t.Helper()
	var f *FormDialog
	h.waitFor("form", func() bool { f, _ = h.a.overlay.(*FormDialog); return f != nil })
	h.frame()
	for i, v := range vals {
		if f.fields[i].plain {
			f.fields[i].text.SetText(v)
		} else {
			f.fields[i].code.SetText(v)
		}
	}
	f.run()
	if f.err != "" {
		h.t.Fatalf("form: %s", f.err)
	}
}

func (h *keyHarness) confirm() {
	h.t.Helper()
	var c *Confirm
	h.waitFor("confirmation", func() bool { c, _ = h.a.overlay.(*Confirm); return c != nil })
	h.a.overlay = nil
	c.onOK(nil)
}

func (h *keyHarness) openKey(kt *KeysTab, k string) *keyDetail {
	h.t.Helper()
	kt.showKey(k)
	d := kt.detail
	h.waitFor("key "+k, func() bool { return !d.loading && (d.data != nil || d.err != nil) && d.key == k })
	if d.err != nil {
		h.t.Fatalf("%s: %v", k, d.err)
	}
	return d
}

func TestUIRedisKeys(t *testing.T) {
	h := newKeyHarness(t, "redis", "db8", nil)
	a := h.a
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	_, _ = w.Write([]byte(`{"compressed": true, "items": [1, 2, 3]}`))
	w.Close()
	dbtest.Cmd(t, h.s, `HSET user:1 name Ada email ada@example.com "last login" 2024-05-01
HSET user:2 name Linus
HSET user:10 name Grace
SET session:abc '{"user": 1, "roles": ["admin", "dev"], "expires": "2030-01-01"}' EX 5000
SET session:def token-def EX 40
SET counter 42
RPUSH queue:mail first second third
SADD tags redis database cache
ZADD board:day 10 ada 25.5 grace 7 linus
XADD events * type login user 1
XADD events * type logout user 1
JSON.SET doc:1 $ '{"name": "Ada", "langs": ["en", "it"], "age": 36}'
PFADD visitors a b c
SETBIT bits 7 1
GEOADD places 9.19 45.46 Milano 12.49 41.90 Roma`)
	dbtest.Cmd(t, h.s, "SET zipped "+quoteRedis(gz.String()))
	for i := 0; i < 3000; i += 500 {
		var b strings.Builder
		b.WriteString("MSET")
		for j := i; j < i+500; j++ {
			fmt.Fprintf(&b, " cache:page:%d v%d", j, j)
		}
		dbtest.Cmd(t, h.s, b.String())
	}

	// the navigator lists the databases with their keys; a click browses
	h.a.connState(h.id).refreshCatalog("")
	h.waitFor("databases", func() bool {
		return slices.ContainsFunc(a.sidebar.rows, func(r treeRow) bool { return r.label == h.schema && strings.Contains(r.extra, "keys") })
	})
	for _, r := range a.sidebar.rows {
		if r.label == h.schema {
			if r.expandable {
				t.Fatal("databases have nothing below")
			}
			a.sidebar.activate(r)
		}
	}
	kt, ok := a.activeTab().(*KeysTab)
	if !ok {
		t.Fatalf("no key browser: %T", a.activeTab())
	}
	h.waitFor("first keys", func() bool { return !kt.scanning && len(kt.keys) >= 1000 })
	if kt.finished {
		t.Fatal("the scan should stop after a page")
	}
	kt.scan(true)
	h.waitFor("all keys", func() bool { return kt.finished && !kt.scanning })
	if n := len(kt.keys); n != 3015 {
		t.Fatalf("%d keys", n)
	}
	kt.toggle("user:")
	h.frame()
	var labels []string
	for _, l := range kt.lines {
		labels = append(labels, l.label)
	}
	if s := strings.Join(labels, " "); !strings.Contains(s, "user 1 2 10 ") {
		t.Fatalf("tree: %s", s)
	}

	// a hash: edit, add with a TTL, delete, through the grid
	d := h.openKey(kt, "user:1")
	h.settle(100 * time.Millisecond)
	h.shot("redis-01-hash")
	row := func(name string) int {
		for r := 0; r < d.data.Rows(); r++ {
			if d.data.Value(r, 0) == name {
				return r
			}
		}
		t.Fatalf("no element %s", name)
		return -1
	}
	if !d.setText(row("name"), 1, "Ada Lovelace", false) {
		t.Fatal("not editable")
	}
	d.deleteRows([]int{row("last login")})
	d.addRow()
	n := d.data.Rows() - 1
	d.setText(n, 0, "otp", false)
	d.setText(n, 1, "991", false)
	if d.setText(n, 2, "soon", false) {
		t.Fatal("bad TTL accepted")
	}
	d.setText(n, 2, "10m", false)
	h.frame()
	h.shot("redis-02-hash-edit")
	if kt.Dirty() == "" || d.pending() != 3 {
		t.Fatalf("pending %d", d.pending())
	}
	// another key asks before the changes are lost
	kt.showKey("counter")
	c, ok := a.overlay.(*Confirm)
	if !ok || d.key != "user:1" {
		t.Fatalf("changes dropped silently (%T)", a.overlay)
	}
	c.done, a.overlay = true, nil
	h.press("S", key.ModShortcut)
	h.frame()
	h.shot("redis-03-review")
	h.review("HSET user:1 name 'Ada Lovelace'")
	h.waitFor("saved", func() bool { return d.data != nil && d.pending() == 0 && !d.saving && !d.loading })
	h.want("HGET user:1 name", "Ada Lovelace")
	h.want("HEXISTS user:1 \"last login\"", "0")
	if n := h.one("HTTL user:1 FIELDS 1 otp"); n == "-1" || n == "<nil>" {
		t.Fatalf("no field TTL: %s", n)
	}

	// a conflict writes nothing
	d.setText(row("email"), 1, "mine@example.com", false)
	dbtest.Cmd(t, h.s, "HSET user:1 email theirs@example.com")
	d.save()
	h.review("mine@example.com")
	h.waitFor("conflict", func() bool { _, ok := a.overlay.(*ErrorDialog); return ok })
	h.shot("redis-04-conflict")
	a.overlay = nil
	h.want("HGET user:1 email", "theirs@example.com")
	if d.pending() != 1 {
		t.Fatal("the edit was lost")
	}
	d.revert()

	// server-side filter of the elements
	d.filter.SetText("em*")
	d.read(false)
	h.waitFor("filter", func() bool { return !d.loading })
	if d.data.Rows() != 1 {
		t.Fatalf("filter: %d rows", d.data.Rows())
	}

	// a JSON string: shown as JSON, edited in the panel
	d = h.openKey(kt, "session:abc")
	h.settle(100 * time.Millisecond)
	if d.value.mode != 1 {
		t.Fatalf("JSON text in mode %d", d.value.mode)
	}
	h.shot("redis-05-json-string")
	d.value.jed.SetText(`{"user": 2}`)
	d.value.jsonChanged = true
	h.frame()
	if d.dirty() == "" {
		t.Fatal("an edit in the panel isn't pending")
	}
	d.save()
	h.review("KEEPTTL")
	h.waitFor("saved string", func() bool { return !d.saving && !d.loading && d.pending() == 0 })
	h.want("GET session:abc", `{"user":2}`)
	if n := h.one("TTL session:abc"); n == "-1" {
		t.Fatal("the edit removed the expiration")
	}

	// compressed values are decoded
	d = h.openKey(kt, "zipped")
	h.settle(100 * time.Millisecond)
	if d.value.mode != 3 {
		t.Fatalf("gzip value in mode %d", d.value.mode)
	}
	h.shot("redis-06-gzip")

	for i, k := range []string{"queue:mail", "tags", "board:day", "events", "doc:1", "visitors", "bits", "places", "counter"} {
		d = h.openKey(kt, k)
		h.settle(60 * time.Millisecond)
		h.shot(fmt.Sprintf("redis-07-%d-%s", i, strings.ReplaceAll(k, ":", "-")))
	}
	d = h.openKey(kt, "board:day")
	d.setText(row("ada"), 1, "99.5", false)
	d.save()
	h.review("ZADD board:day")
	h.waitFor("score", func() bool { return !d.saving && d.pending() == 0 && !d.loading })
	h.want("ZSCORE board:day ada", "99.5")

	// expiration, rename
	d = h.openKey(kt, "counter")
	d.editTTL()
	h.form("2h")
	h.review("PEXPIRE counter 7200000")
	h.waitFor("ttl", func() bool { return d.ttlLeft() > time.Hour })
	h.shot("redis-08-ttl")
	d.rename()
	h.form("counter:main")
	h.review("RENAMENX counter counter:main")
	h.waitFor("renamed", func() bool { return d.key == "counter:main" && !d.loading && d.data != nil })
	h.want("EXISTS counter", "0")
	if kt.keys["counter"] != nil || !kt.sel["counter:main"] {
		t.Fatal("the list still has the old name")
	}

	// new keys
	d.newKey("new:")
	h.frame()
	h.shot("redis-09-new")
	kb := kt.kb()
	for _, ty := range kb.KeyTypes() {
		if !ty.Creates {
			continue
		}
		d.newKey("new:")
		d.setType(ty)
		name := "new:" + ty.Short
		d.name.SetText(name)
		d.ttl.SetText("1h")
		r, val := 0, "1"
		for c, col := range ty.Columns {
			if col.Nullable && !ty.Single {
				continue
			}
			switch {
			case col.Kind == db.KindJSON:
				val = `{"a": "b"}`
			case strings.Contains(strings.ToLower(ty.Label), "vector") && c == 1:
				val = "[1, 2, 3]"
			}
			if !d.setText(r, c, val, false) {
				t.Fatalf("%s: can't set %s: %s", ty.Name, col.Name, a.status)
			}
		}
		h.frame()
		d.save()
		if a.overlay == nil {
			t.Fatalf("%s: no review: %s", ty.Name, a.status)
		}
		h.review(name)
		h.waitFor("created "+ty.Name, func() bool { return !d.create && !d.loading && !d.saving && d.data != nil || d.err != nil })
		if d.err != nil || d.info.Type != ty.Name || d.info.TTL < 0 {
			t.Fatalf("%s: %v %+v", ty.Name, d.err, d.info)
		}
	}
	h.shot("redis-10-created")

	// a creation never overwrites
	d.newKey("")
	d.name.SetText("doc:1")
	d.setText(0, 0, "x", false)
	d.save()
	h.review("doc:1")
	h.waitFor("refused", func() bool { _, ok := a.overlay.(*ErrorDialog); return ok })
	a.overlay = nil
	d.revert()
	d.close()

	// pattern and type
	kt.search("user:*")
	h.waitFor("pattern", func() bool { return !kt.scanning && kt.finished })
	if len(kt.keys) != 3 {
		t.Fatalf("pattern: %d", len(kt.keys))
	}
	kt.typ = "zset"
	kt.search("")
	h.waitFor("type", func() bool { return !kt.scanning && kt.finished })
	for _, k := range kt.keys {
		if k.Type != "zset" {
			t.Fatalf("type filter: %+v", k)
		}
	}
	kt.typ = ""

	// delete below a prefix, listed or not
	kt.search("nothing*")
	h.waitFor("empty", func() bool { return kt.finished })
	kt.deletePrefix("cache:page:")
	h.confirm()
	h.waitFor("deleted", func() bool { return strings.Contains(a.status, "3000 key(s) deleted") })
	h.want("EXISTS cache:page:1 cache:page:2999", "0")
	h.want("EXISTS user:1", "1")

	// keyboard: choose the keys with the arrows, delete the selected one
	kt.search("user:*")
	h.waitFor("list", func() bool { return kt.finished && len(kt.keys) == 3 })
	kt.flat, kt.stale = true, true
	h.frame()
	h.r.Source().Execute(key.FocusCmd{Tag: &kt.focusTag})
	h.press(key.NameDownArrow)
	h.press(key.NameDownArrow)
	h.waitFor("second key", func() bool { return kt.detail.key == "user:2" && kt.detail.data != nil })
	h.press(key.NameDeleteForward)
	h.confirm()
	h.waitFor("one deleted", func() bool { return kt.keys["user:2"] == nil && !kt.detail.opened })
	h.want("EXISTS user:2", "0")

	// a key that expired leaves the list
	dbtest.Cmd(t, h.s, "DEL user:10")
	kt.showKey("user:10")
	h.waitFor("gone", func() bool { return kt.detail.err != nil })
	if kt.keys["user:10"] != nil {
		t.Fatal("still listed")
	}
	h.shot("redis-11-gone")

	// the tab comes back with the workspace
	st := kt.State()
	if st.Kind != "keys" || st.Schema != h.schema || st.Filter != "user:*" || st.View != "list" {
		t.Fatalf("%+v", st)
	}
	// light theme
	a.setThemeName("ayu-light")
	kt.flat = false
	kt.search("")
	h.waitFor("list again", func() bool { return kt.finished })
	kt.toggle("user:")
	h.openKey(kt, "user:1")
	h.settle(100 * time.Millisecond)
	h.shot("redis-12-light")
	a.setThemeName("ayu-dark")
}

// quoteRedis writes bytes as a redis-cli argument.
func quoteRedis(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, `\x%02x`, s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func TestUIRedisConsole(t *testing.T) {
	h := newKeyHarness(t, "redis", "db9", nil)
	a := h.a
	dbtest.Cmd(t, h.s, "HSET user:1 name Ada password s3cret\nSET user:2 x\nSET \"my key\" 1")
	a.newConsole(h.id, h.schema, "")
	c := h.console()
	h.focusEditor(c)
	h.typeText("hge")
	h.waitFor("commands", func() bool { return c.ed.comp != nil && len(c.ed.comp.items) > 0 })
	if l := c.ed.comp.items[0].label; !strings.HasPrefix(l, "HGET") {
		t.Fatalf("completion: %s", l)
	}
	h.shot("redis-20-completion")
	h.press(key.NameReturn)
	if got := c.ed.Text(); got != "HGET" {
		t.Fatalf("accepted %q", got)
	}
	h.typeText(" user:")
	h.waitFor("keys", func() bool {
		return c.ed.comp != nil && slices.ContainsFunc(c.ed.comp.items, func(i compItem) bool { return i.label == "user:1" })
	})
	h.shot("redis-21-keys")
	for c.ed.comp.items[c.ed.comp.sel].label != "user:1" {
		h.press(key.NameDownArrow)
	}
	h.press(key.NameReturn)
	h.typeText(" name")
	h.settle(150 * time.Millisecond)
	c.ed.comp = nil
	if got := c.ed.Text(); got != "HGET user:1 name" {
		t.Fatalf("accepted %q", got)
	}
	h.press(key.NameReturn, key.ModShortcut)
	h.waitFor("result", func() bool { return !c.running && len(c.results) == 1 })
	if r := c.results[0]; r.err != nil || r.rows[0][0] != "Ada" {
		t.Fatalf("%v %v", r.err, r.rows)
	}
	// a script, one result per command
	c.ed.SetText("# hashes\nHGETALL user:1\nSET n 1\nINCR n\nLRANGE user:1 0 -1\nGET n")
	h.press(key.NameReturn, key.ModShortcut|key.ModShift)
	h.waitFor("script", func() bool { return !c.running && len(c.results) >= 4 })
	if len(c.results) != 4 || c.results[3].err == nil || !strings.Contains(c.results[3].err.Error(), "WRONGTYPE") && !strings.Contains(c.results[3].err.Error(), "wrong kind") {
		t.Fatalf("%d results, %v", len(c.results), c.results[len(c.results)-1].err)
	}
	h.settle(100 * time.Millisecond)
	h.shot("redis-22-script")
	if r := c.results[0]; len(r.cols) != 2 || len(r.rows) != 2 {
		t.Fatalf("hash result: %v %v", r.cols, r.rows)
	}
	c.ed.SetText("GET a\nGET b")
	c.ed.anchor, c.ed.caret = tpos{0, 0}, tpos{1, 5}
	if got := c.pickedSQL(); got != "GET a\nGET b" {
		t.Fatalf("picked %q", got)
	}
	// Esc stops a blocking command
	c.ed.SetText("BLPOP nothing 0")
	h.focusEditor(c)
	c.run(false)
	h.settle(300 * time.Millisecond)
	if !c.running {
		t.Fatal("not running")
	}
	h.press(key.NameEscape)
	h.waitFor("cancelled", func() bool { return !c.running })
	c.ed.SetText("PING")
	c.run(false)
	h.waitFor("after cancel", func() bool { return !c.running && len(c.results) == 1 && c.results[0].err == nil })
	// command palette
	a.openPalette()
	h.typeText("browse")
	h.settle(80 * time.Millisecond)
	h.shot("redis-23-palette")
	if p, ok := a.overlay.(*Picker); !ok || !slices.ContainsFunc(p.items, func(s string) bool { return strings.Contains(s, "Browse keys") }) {
		t.Fatal("no key browser in the palette")
	}
	a.overlay = nil
}

// TestUIRedisPolicies: read-only connections offer and run no write,
// protected ones ask.
func TestUIRedisPolicies(t *testing.T) {
	h := newKeyHarness(t, "redis", "db10", func(c *db.Config) { c.ReadOnly = true })
	a := h.a
	dbtest.Cmd(t, h.s, "HSET h a 1\nXADD log * a 1")
	kt := a.openKeys(h.id, h.schema, "")
	h.waitFor("keys", func() bool { return kt.finished })
	d := h.openKey(kt, "h")
	h.frame()
	h.shot("redis-30-readonly")
	if d.editable(0, 1) || d.setText(0, 1, "2", false) {
		t.Fatal("editable on a read-only connection")
	}
	d.addRow()
	d.deleteRows([]int{0})
	if d.data.pending() != 0 {
		t.Fatal("pending changes on a read-only connection")
	}
	kt.deleteKeys([]string{"h"}, "this key")
	d.review("Delete", db.KeyEdit{Key: "h", Type: "hash", Delete: true}, func() {})
	lt := a.openLog(h.id, h.schema, "log")
	h.waitFor("log", func() bool { return len(lt.list.msgs) == 1 })
	lt.publish()
	lt.trim()
	if a.overlay != nil {
		t.Fatalf("%T on a read-only connection", a.overlay)
	}
	lv := a.openLive(h.id, h.schema)
	lv.subject.SetText("x")
	lv.publish()
	if !strings.Contains(a.status, "read-only") {
		t.Fatalf("status %q", a.status)
	}
	a.newConsole(h.id, h.schema, "DEL h")
	c := h.console()
	c.run(false)
	h.waitFor("refused", func() bool { return !c.running && (len(c.results) == 1 || strings.Contains(a.status, "read-only")) })
	h.want("EXISTS h", "1")
}

func TestUIRedisProtected(t *testing.T) {
	h := newKeyHarness(t, "redis", "db11", func(c *db.Config) { yes := true; c.Protected = &yes })
	a := h.a
	if !a.connProtected(h.id) {
		t.Skip("the environment isn't protected by default")
	}
	dbtest.Cmd(t, h.s, "SET k 1")
	a.newConsole(h.id, h.schema, "DEL k")
	c := h.console()
	h.frame()
	c.run(false)
	h.waitFor("confirmation", func() bool { return a.overlay != nil })
	h.shot("redis-31-protected")
	h.want("EXISTS k", "1")
	a.overlay = nil
	// a read, but one that blocks the server
	a.newConsole(h.id, h.schema, "KEYS *")
	h.frame()
	h.console().run(false)
	if cf, ok := a.overlay.(*Confirm); !ok || cf.typeName != "" {
		t.Fatalf("KEYS on a protected connection must be confirmed: %T", a.overlay)
	}
	a.overlay = nil
	kt := a.openKeys(h.id, h.schema, "")
	h.waitFor("keys", func() bool { return kt.finished })
	kt.deleteKeys([]string{"k"}, "this key")
	if cf, ok := a.overlay.(*Confirm); !ok || cf.typeName == "" {
		t.Fatal("deleting keys on a protected connection must be typed")
	}
	a.overlay = nil
	lv := a.openLive(h.id, h.schema)
	lv.subject.SetText("x")
	lv.publish()
	if _, ok := a.overlay.(*SQLReview); !ok {
		t.Fatal("publishing on a protected connection must be reviewed")
	}
}

func TestUIRedisStream(t *testing.T) { testStream(t, "redis", "db12") }

func testStream(t *testing.T, target, schema string) {
	h := newKeyHarness(t, target, schema, nil)
	a := h.a
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "XADD ui:log 1700000%03d000-0 type %s user %d body '{\"n\": %d}'\n", i, []string{"login", "logout"}[i%2], i, i)
	}
	b.WriteString("XGROUP CREATE ui:log workers 0\nXREADGROUP GROUP workers w1 COUNT 4 STREAMS ui:log >")
	dbtest.Cmd(t, h.s, b.String())
	lt := a.openLog(h.id, h.schema, "ui:log")
	h.waitFor("messages", func() bool { return !lt.loading })
	if lt.err != nil || lt.list.Rows() != 30 || lt.list.Value(0, 0) != "1700000030000-0" {
		t.Fatalf("%v, %d rows, first %v", lt.err, lt.list.Rows(), lt.list.Value(0, 0))
	}
	names := []string{}
	for _, c := range lt.list.cols {
		names = append(names, c.Name)
	}
	if s := strings.Join(names, " "); s != "id time type user body message" {
		t.Fatalf("columns %s", s)
	}
	lt.list.grid.SelectCell(2, 4)
	lt.list.value.open = true
	h.settle(100 * time.Millisecond)
	h.shot("redis-40-stream")

	// filter, range, order, limit
	lt.list.filter.SetText("logout")
	h.frame()
	if lt.list.Rows() != 15 {
		t.Fatalf("filter: %d", lt.list.Rows())
	}
	lt.list.filter.SetText("")
	lt.from.SetText("1700000010000")
	lt.to.SetText("1700000012000")
	lt.read()
	h.waitFor("range", func() bool { return !lt.loading })
	if lt.err != nil || lt.list.Rows() != 3 {
		t.Fatalf("range: %v %d", lt.err, lt.list.Rows())
	}
	lt.from.SetText("")
	lt.to.SetText("")
	lt.limit.SetText("5")
	lt.list.newest = false
	lt.read()
	h.waitFor("oldest", func() bool { return !lt.loading })
	if lt.list.Rows() != 5 || !lt.more || lt.list.Value(0, 0) != "1700000001000-0" {
		t.Fatalf("oldest: %d %v %v", lt.list.Rows(), lt.more, lt.list.Value(0, 0))
	}
	lt.list.newest = true
	lt.limit.SetText("500")
	lt.read()
	h.waitFor("all", func() bool { return !lt.loading && lt.list.Rows() == 30 })

	// follow: new messages appear, the selection stays on its message
	lt.startFollow()
	h.waitFor("live", func() bool { return lt.live })
	lt.list.grid.SelectCell(0, 0)
	dbtest.Cmd(t, h.s, "XADD ui:log * type new extra 1")
	h.waitFor("new message", func() bool { return lt.list.Rows() == 31 })
	if s := lt.list.selected(); len(s) != 1 || s[0].ID != "1700000030000-0" {
		t.Fatalf("the selection moved to %v", s[0].ID)
	}
	h.shot("redis-41-follow")
	lt.publish()
	h.form(`{"type": "published", "user": "me"}`)
	h.review("XADD ui:log * type published user me")
	h.waitFor("published", func() bool { return lt.list.Rows() == 32 })
	h.press(key.NameEscape)
	if lt.follow != nil {
		t.Fatal("Esc didn't stop the follow")
	}

	// delete, trim
	lt.list.grid.SelectCell(0, 0)
	lt.deleteSelected()
	h.review("XDEL ui:log")
	h.waitFor("deleted", func() bool { return !lt.loading && lt.list.Rows() == 31 })
	lt.trim()
	h.form("25")
	h.review("XTRIM ui:log MAXLEN 25")
	h.waitFor("trimmed", func() bool { return !lt.loading && lt.list.Rows() == 25 })

	// consumer groups
	lt.view = 1
	lt.loadGroups()
	h.waitFor("groups", func() bool { return len(lt.groups) == 1 && len(lt.pend) > 0 })
	h.shot("redis-42-groups")
	if g := lt.groups[0]; g.Name != "workers" || g.Pending != 4 || g.Consumers != 1 {
		t.Fatalf("%+v", g)
	}
	n := len(lt.pend)
	lt.pendGrid.SelectCell(0, 0)
	h.frame()
	id := lt.pend[0].ID
	if err := lt.run("ack", lt.loadGroups, "ack", "workers", id); err != nil {
		t.Fatal(err)
	}
	h.review("XACK ui:log workers " + id)
	h.waitFor("acked", func() bool { return len(lt.pend) == n-1 })
	lt.groupDialog(true)
	h.form("audit", "0")
	h.review("XGROUP CREATE ui:log audit 0")
	h.waitFor("group created", func() bool { return len(lt.groups) == 2 })
	i := slices.IndexFunc(lt.groups, func(g db.LogConsumer) bool { return g.Name == "audit" })
	lt.groupGrid.SelectCell(i, 0)
	h.waitFor("selected", func() bool { return lt.groupSel == "audit" })
	lt.groupDialog(false)
	h.form("$")
	h.review("XGROUP SETID ui:log audit $")
	h.waitFor("moved", func() bool {
		return slices.ContainsFunc(lt.groups, func(g db.LogConsumer) bool { return g.Name == "audit" && g.Position != "0-0" })
	})
	if err := lt.run("del", lt.loadGroups, "deleteConsumer", "audit"); err != nil {
		t.Fatal(err)
	}
	h.review("XGROUP DESTROY ui:log audit")
	h.waitFor("group deleted", func() bool { return len(lt.groups) == 1 })
}

func TestUIRedisLive(t *testing.T) { testLive(t, "redis", "db13") }

func testLive(t *testing.T, target, schema string) {
	h := newKeyHarness(t, target, schema, nil)
	a := h.a
	ch := "ui-" + target
	lv := a.openLive(h.id, h.schema)
	lv.start(ch + ":*")
	h.waitFor("subscribed", func() bool { return lv.open || lv.err != nil })
	if lv.err != nil {
		t.Fatal(lv.err)
	}
	for i := 0; i < 200; i++ {
		if _, err := h.s.Execute(context.Background(), fmt.Sprintf(`PUBLISH %s:%d '{"n": %d}'`, ch, i%3, i)); err != nil {
			t.Fatal(err)
		}
	}
	h.waitFor("messages", func() bool { return len(lv.list.msgs) == 200 })
	if v := lv.list.Value(0, 2); v != `{"n": 199}` {
		t.Fatalf("newest: %v", v)
	}
	lv.list.grid.SelectCell(0, 2)
	h.settle(80 * time.Millisecond)
	h.shot("redis-50-live-" + target)
	lv.list.filter.SetText(ch + ":1")
	h.frame()
	if n := lv.list.Rows(); n != 67 {
		t.Fatalf("filter: %d", n)
	}
	lv.list.filter.SetText("")
	lv.paused = true
	dbtest.Cmd(t, h.s, "PUBLISH "+ch+":1 hidden")
	h.waitFor("skipped", func() bool { return lv.skipped == 1 })
	lv.paused = false
	lv.subject.SetText(ch + ":9")
	lv.payload.SetText("hello world")
	lv.publish()
	h.waitFor("published", func() bool { return len(lv.list.msgs) == 201 && strings.Contains(a.status, "Published on "+ch) })
	lv.pickChannel()
	h.settle(300 * time.Millisecond)
	a.overlay = nil
	h.press(key.NameEscape)
	if lv.cancel != nil {
		t.Fatal("Esc didn't stop the subscription")
	}
	// more messages than kept
	msgs := make([]db.Message, maxMessages+50)
	for i := range msgs {
		msgs[i] = db.Message{Subject: "s", Payload: fmt.Sprint(i), Time: time.Now()}
	}
	lv.list.set(msgs)
	if len(lv.list.msgs) != maxMessages || lv.list.dropped != 50 || lv.list.Rows() != maxMessages || lv.list.Value(maxMessages-1, 2) != "50" {
		t.Fatalf("cap: %d kept, %d dropped", len(lv.list.msgs), lv.list.dropped)
	}
	// Esc / closing the tab ends the subscription
	lv.start(ch + ":x")
	h.waitFor("subscribed again", func() bool { return lv.open })
	lv.Dispose()
	if lv.cancel != nil {
		t.Fatal("still subscribed")
	}
}

func TestUIRedisServer(t *testing.T) { testServer(t, "redis", "db14") }

func testServer(t *testing.T, target, schema string) {
	h := newKeyHarness(t, target, schema, nil)
	a := h.a
	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, "SET cache:{%d}:page %s\nHSET user:%d name n%d\n", i, strings.Repeat("x", 500), i, i)
	}
	dbtest.Cmd(t, h.s, b.String()+"SET big "+strings.Repeat("y", 50000))
	a.openMonitor(h.id)
	mt, ok := a.activeTab().(*MonitorTab)
	if !ok {
		t.Fatalf("%T %s", a.activeTab(), a.status)
	}
	h.waitFor("stats", func() bool { return mt.stats != nil || mt.err != nil })
	if mt.err != nil {
		t.Fatal(mt.err)
	}
	h.waitFor("rates", func() bool { return mt.rates["Commands"] > 0 })
	h.shot("redis-60-monitor-" + target)
	_, names := mt.reports()
	for i, n := range names {
		mt.view, mt.report, mt.repErr = i+1, nil, nil
		mt.loadReport()
		h.waitFor("report "+n, func() bool { return mt.report != nil || mt.repErr != nil })
		if mt.repErr != nil {
			t.Fatalf("%s: %v", n, mt.repErr)
		}
		h.shot(fmt.Sprintf("redis-61-%s-%d", target, i))
	}
	mt.view = 0
	// end a client: the one of another session
	if target != "redis-cluster" {
		victim := dbtest.KeySession(t, h.conn, h.schema)
		dbtest.Cmd(t, victim, "CLIENT SETNAME ui-victim")
		mt.idle = true
		at := func() int {
			return slices.IndexFunc(mt.ops, func(o db.Operation) bool { return strings.HasPrefix(o.Desc, "ui-victim") })
		}
		h.waitFor("victim", func() bool { return at() >= 0 })
		mt.paused = true
		h.waitFor("idle", func() bool { return !mt.loading })
		mt.grid.SelectCell(at(), 0)
		mt.kill()
		h.review("CLIENT KILL ID")
		h.waitFor("killed", func() bool {
			if !mt.loading && at() < 0 {
				return true
			}
			mt.refresh()
			return false
		})
	}

	st := a.openSpace(h.id, h.schema)
	h.waitFor("space", func() bool { return st.cancel == nil && (st.rep != nil || st.err != nil) })
	if st.err != nil || st.rep.Sampled != 101 || len(st.rep.Groups) < 2 {
		t.Fatalf("%v %+v", st.err, st.rep)
	}
	h.shot("redis-62-space-" + target)
	st.view = 1
	h.frame()
	h.shot("redis-63-biggest-" + target)
	if st.rep.Biggest[0].Key != "big" {
		t.Fatalf("biggest: %+v", st.rep.Biggest[0])
	}
	st.grids[1].OnActivate(0, 0)
	kt, ok := a.activeTab().(*KeysTab)
	if !ok {
		t.Fatalf("%T", a.activeTab())
	}
	h.waitFor("biggest open", func() bool { return kt.detail.key == "big" && kt.detail.data != nil })
	i := slices.IndexFunc(st.rep.Groups, func(g db.SpaceGroup) bool { return strings.HasPrefix(g.Prefix, "user") })
	a.tabIdx = a.findTab(func(x Tab) bool { return x == st })
	st.grids[0].OnActivate(i, 0)
	h.waitFor("group open", func() bool { return kt.finished && len(kt.keys) == 50 })
}

// TestUIRedisOthers: the same views on the compatible servers and in a
// cluster.
func TestUIRedisValkey(t *testing.T) {
	t.Run("server", func(t *testing.T) { testServer(t, "valkey", "db14") })
	t.Run("stream", func(t *testing.T) { testStream(t, "valkey", "db12") })
	t.Run("live", func(t *testing.T) { testLive(t, "valkey", "db13") })
}

func TestUIRedisDragonfly(t *testing.T) {
	t.Run("server", func(t *testing.T) { testServer(t, "dragonfly", "db14") })
	t.Run("stream", func(t *testing.T) { testStream(t, "dragonfly", "db12") })
	t.Run("live", func(t *testing.T) { testLive(t, "dragonfly", "db13") })
}

func TestUIRedisCluster(t *testing.T) {
	t.Run("server", func(t *testing.T) { testServer(t, "redis-cluster", "") })
	t.Run("stream", func(t *testing.T) { testStream(t, "redis-cluster", "") })
	t.Run("live", func(t *testing.T) { testLive(t, "redis-cluster", "") })
}

// TestUIRedisPassword: a server wanting a password that the connection
// doesn't have asks for it.
func TestUIRedisPassword(t *testing.T) {
	tg := dbtest.KeyTargets()["redis-sentinel"]
	dbtest.OpenKeys(t, tg)
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.Password = "kv-pw", "with password", ""
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	h.wait = 20 * time.Second
	var p *SecretPrompt
	h.waitFor("prompt", func() bool { p, _ = h.a.overlay.(*SecretPrompt); return p != nil })
	h.settle(50 * time.Millisecond)
	h.shot("redis-70-password")
	p.pw.SetText("lumino")
	h.press(key.NameReturn)
	h.waitFor("connected", func() bool { return h.a.connState(cfg.ID).status == stReady })
}

// TestUIRedisForm fills the form from a URL.
func TestUIRedisForm(t *testing.T) {
	h := newKeyHarness(t, "redis", "db15", nil)
	h.a.openConnDialog("")
	d, ok := h.a.overlay.(*ConnDialog)
	if !ok {
		t.Fatalf("%T", h.a.overlay)
	}
	if err := d.fromURL("redis://ann:pw@127.0.0.1:55379/2"); err != nil {
		t.Fatal(err)
	}
	c, err := d.config()
	if err != nil || c.Driver != "redis" || c.Port != 55379 || c.Database != "2" || c.User != "ann" || c.Password != "pw" {
		t.Fatalf("%+v %v", c, err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("redis-71-form")
	// the menu of a database
	h.a.overlay = nil
	for _, r := range h.a.sidebar.build() {
		if r.label == h.schema {
			h.a.pointer.X, h.a.pointer.Y = 200, 200
			h.a.sidebar.contextMenu(r)
		}
	}
	h.settle(80 * time.Millisecond)
	h.shot("redis-72-menu")
	if _, ok := h.a.overlay.(*ContextMenu); !ok {
		t.Fatal("no menu")
	}
}

// Another key opened doesn't show, nor use, the type and the expiration of the
// one before while it is read.
func TestUIRedisOpenKeyForgetsPrevious(t *testing.T) {
	h := newKeyHarness(t, "redis", "db13", nil)
	dbtest.Cmd(t, h.s, "SET regress:ttl v EX 5000\nHSET regress:hash f 1")
	defer dbtest.Cmd(t, h.s, "DEL regress:ttl regress:hash")
	kt := h.a.openKeys(h.id, h.schema, "regress:*")
	d := h.openKey(kt, "regress:ttl")
	kt.showKey("regress:hash")
	if d.key != "regress:hash" || !d.loading {
		t.Fatalf("detail %q loading %v", d.key, d.loading)
	}
	if left := d.ttlLeft(); left != db.NoTTL {
		t.Errorf("expiration of the key before: %v", left)
	}
	if d.info.Type == "string" {
		t.Error("type of the key before")
	}
	d.editTTL()
	if _, ok := h.a.overlay.(*FormDialog); ok {
		t.Error("the expiration can be changed before the key is read")
	}
	h.a.overlay = nil
	h.waitFor("hash", func() bool { return d.data != nil })
	if d.info.Type != "hash" {
		t.Fatalf("type %q", d.info.Type)
	}
	d.editTTL()
	if _, ok := h.a.overlay.(*FormDialog); !ok {
		t.Error("the expiration can't be changed")
	}
}

// TestUIRedisFailedDeletion: a deletion that fails because of a disconnection
// must not connect again to list the keys.
func TestUIRedisFailedDeletion(t *testing.T) {
	h := newKeyHarness(t, "redis", "db8", nil)
	a := h.a
	kt := a.openKeys(h.id, h.schema, "gone:*")
	h.waitFor("scan", func() bool { return !kt.scanning })
	kt.deleteKeys([]string{"gone:1"}, "this key")
	c := a.overlay.(*Confirm)
	a.overlay = nil
	a.connState(h.id).conn.Close() // disconnect closes it in background
	a.disconnect(h.id)
	c.onOK(nil)
	h.waitFor("failure", func() bool { return strings.Contains(a.status, "failed") })
	h.settle(300 * time.Millisecond)
	if st := a.connState(h.id).status; st != stIdle {
		t.Errorf("connected again (status %v)", st)
	}
}
