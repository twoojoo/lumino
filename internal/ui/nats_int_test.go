//go:build dev && integration

package ui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// newBrokerHarness drives the app on a message broker. The tests of this
// file only touch objects whose names start with "ui-<their prefix>".
func newBrokerHarness(t *testing.T, target string, change func(*db.Config)) *keyHarness {
	t.Helper()
	tg := dbtest.BrokerTargets()[target]
	conn := dbtest.OpenBroker(t, tg.Config)
	cfg := tg.Config
	cfg.ID, cfg.Name, cfg.SavePassword = "br-"+target, target+" dev", true
	if change != nil {
		change(&cfg)
	}
	h := newHarness(t, []db.Config{cfg}, Options{Connection: cfg.Name})
	h.wait = 20 * time.Second
	k := &keyHarness{harness: h, t: t, id: cfg.ID, conn: conn, s: dbtest.KeySession(t, conn, "")}
	h.waitFor("console", func() bool { return h.console() != nil && h.a.connState(cfg.ID).status == stReady })
	return k
}

// fresh runs a script making objects, removed before and after the test:
// "stream ui-x", "kv ui-y"…
func (h *keyHarness) fresh(script string, objects ...string) {
	h.t.Helper()
	drop := func() {
		for _, o := range objects {
			what, name, _ := strings.Cut(o, " ")
			verb := map[string]string{"stream": "rm", "kv": "del", "object": "del"}[what]
			_, _, _ = dbtest.Query(context.Background(), h.s, what+" "+verb+" "+name)
		}
	}
	drop()
	h.t.Cleanup(drop)
	dbtest.Cmd(h.t, h.s, script)
	h.a.connState(h.id).refreshAll()
}

// wantValue checks the value of a key of a bucket.
func (h *keyHarness) wantValue(bucket, k, want string) {
	h.t.Helper()
	rows := dbtest.Cmd(h.t, h.s, "kv get "+bucket+" "+k)
	if len(rows) != 1 || fmt.Sprint(rows[0][1]) != want {
		h.t.Fatalf("%s %s = %v, want %q", bucket, k, rows, want)
	}
}

func (h *keyHarness) row(label string) treeRow {
	h.t.Helper()
	var r treeRow
	h.waitFor("row "+label, func() bool {
		i := slices.IndexFunc(h.a.sidebar.rows, func(r treeRow) bool { return r.label == label })
		if i >= 0 {
			r = h.a.sidebar.rows[i]
		}
		return i >= 0
	})
	return r
}

func (h *keyHarness) menuOf(label string) []string {
	h.t.Helper()
	h.a.pointer.X, h.a.pointer.Y = 260, 120
	h.a.sidebar.contextMenu(h.row(label))
	m, ok := h.a.overlay.(*ContextMenu)
	if !ok {
		h.t.Fatalf("no menu for %s", label)
	}
	var out []string
	for _, it := range m.items {
		out = append(out, it.label)
	}
	return out
}

func TestUINATSNavigator(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	h.fresh("stream add ui-nav --subjects 'ui.nav.>'\nkv add ui-nav-kv\nobject add ui-nav-obj\nkv put ui-nav-kv a.b 1",
		"stream ui-nav", "kv ui-nav-kv", "object ui-nav-obj")
	for _, ty := range []db.ObjectType{db.ObjStream, db.ObjBucket, db.ObjBlobStore} {
		a.sidebar.expand(folderKey(h.id, metaKey{}, ty), true)
	}
	h.row("ui-nav")
	h.row("ui-nav-kv")
	h.row("ui-nav-obj")
	for _, r := range a.sidebar.rows {
		if strings.HasPrefix(r.label, "KV_") || strings.HasPrefix(r.label, "OBJ_") {
			t.Fatalf("%s is listed twice", r.label)
		}
	}
	s := strings.Join(h.menuOf("ui-nav"), "|")
	for _, w := range []string{"Messages", "Consumers", "New consumer…", "Configuration…", "Purge…", "Delete…", "Command creating it"} {
		if !strings.Contains(s, w) {
			t.Errorf("menu %s misses %s", s, w)
		}
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-01-navigator")
	if s := strings.Join(h.menuOf("Streams"), "|"); !strings.HasPrefix(s, "New stream…") {
		t.Errorf("folder menu: %s", s)
	}
	if s := strings.Join(h.menuOf("nats dev"), "|"); !strings.Contains(s, "Live messages") || !strings.Contains(s, "Server activity") {
		t.Errorf("connection menu: %s", s)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-02-menu")
	a.overlay = nil

	// a double click opens each kind in its view
	a.sidebar.activate(h.row("ui-nav"))
	if x, ok := a.activeTab().(*LogTab); !ok || x.log != "ui-nav" {
		t.Fatalf("%T", a.activeTab())
	}
	a.sidebar.activate(h.row("ui-nav-kv"))
	if x, ok := a.activeTab().(*KeysTab); !ok || x.schema != "ui-nav-kv" {
		t.Fatalf("%T", a.activeTab())
	}
	a.sidebar.activate(h.row("ui-nav-obj"))
	if x, ok := a.activeTab().(*BlobsTab); !ok || x.store != "ui-nav-obj" {
		t.Fatalf("%T", a.activeTab())
	}

	// create a stream; a refusal of the server brings the dialog back
	c := a.openConfig(h.id, db.ConfigLog, "", "", nil)
	c.nameEd.SetText("ui-nav-new")
	c.code.SetText(`{"subjects": ["ui.nav.x"]}`)
	h.settle(80 * time.Millisecond)
	h.shot("nats-03-new-stream")
	c.apply()
	h.review("stream add ui-nav-new")
	h.waitFor("the dialog again", func() bool { return a.overlay == c && c.err != "" })
	if !strings.Contains(c.err, "overlap") || !strings.Contains(c.code.Text(), "ui.nav.x") {
		t.Fatalf("%q %q", c.err, c.code.Text())
	}
	h.shot("nats-04-refused")
	a.overlay = nil
	c = a.openConfig(h.id, db.ConfigLog, "", "", nil)
	c.nameEd.SetText("ui-nav-new")
	c.code.SetText(`{"subjects": ["ui.new.>"], "max_age": "36h"}`)
	t.Cleanup(func() { _, _, _ = dbtest.Query(context.Background(), h.s, "stream rm ui-nav-new") })
	c.apply()
	h.review("36h")
	h.row("ui-nav-new")

	// change it
	c = a.openConfig(h.id, db.ConfigLog, "", "ui-nav-new", nil)
	h.waitFor("configuration", func() bool { return c.info != nil })
	if !strings.Contains(c.code.Text(), `"max_age": "36h`) {
		t.Fatal(c.code.Text())
	}
	c.code.SetText(strings.Replace(c.code.Text(), "36h", "48h", 1))
	h.settle(80 * time.Millisecond)
	h.shot("nats-05-config")
	done := false
	c.then = func() { done = true }
	c.apply()
	h.review("stream edit ui-nav-new")
	h.waitFor("changed", func() bool { return done })

	// drop it, typing its name; its tab closes
	a.openLog(h.id, "", "ui-nav-new")
	a.dropObject(h.id, db.ObjectRef{Name: "ui-nav-new", Type: db.ObjStream}, false)
	if cf := a.overlay.(*Confirm); cf.typeName != "ui-nav-new" {
		t.Fatal("the name isn't asked")
	}
	h.confirm()
	h.waitFor("dropped", func() bool {
		return a.findTab(func(t Tab) bool { l, ok := t.(*LogTab); return ok && l.log == "ui-nav-new" }) < 0
	})
}

func TestUINATSStream(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	var b strings.Builder
	b.WriteString("stream add ui-log --subjects 'ui.log.>'\nconsumer add ui-log worker --ack explicit\nconsumer add ui-log audit --deliver new --filter ui.log.b\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "pub ui.log.%s '{\"order\": %d, \"total\": %d.5}' -H 'Trace-Id: t-%d' -H 'Source: ui' --jetstream\n", []string{"a", "b"}[i%2], i, i, i)
	}
	h.fresh(b.String(), "stream ui-log")
	dbtest.Cmd(t, h.s, "consumer next ui-log worker --count 4 --no-ack")
	lt := a.openLog(h.id, "", "ui-log")
	h.waitFor("messages", func() bool { return !lt.loading })
	if lt.err != nil || lt.list.Rows() != 30 || lt.list.Value(0, 0) != "30" || lt.list.Value(0, 2) != "ui.log.a" {
		t.Fatalf("%v %d %v", lt.err, lt.list.Rows(), lt.list.Value(0, 2))
	}
	if s := fmt.Sprint(lt.list.Value(0, 3)); s != "Source: ui  ·  Trace-Id: t-30" && s != "Trace-Id: t-30  ·  Source: ui" {
		t.Fatalf("headers %q", s)
	}
	lt.list.grid.SelectCell(2, 4)
	lt.list.value.open = true
	h.settle(100 * time.Millisecond)
	h.shot("nats-10-stream")

	// subject, sequences, local filter on a header
	lt.subject.SetText("ui.log.b")
	lt.from.SetText("10")
	lt.read()
	h.waitFor("filtered", func() bool { return !lt.loading })
	if lt.err != nil || lt.list.Rows() != 10 {
		t.Fatalf("%v %d", lt.err, lt.list.Rows())
	}
	lt.list.filter.SetText("t-11")
	h.frame()
	if lt.list.Rows() != 1 {
		t.Fatalf("filter on headers: %d", lt.list.Rows())
	}
	lt.list.filter.SetText("")
	lt.from.SetText("")

	// follow only a subject
	lt.startFollow()
	h.waitFor("live", func() bool { return lt.live || lt.err != nil })
	n := len(lt.list.msgs)
	dbtest.Cmd(t, h.s, "pub ui.log.a no --jetstream\npub ui.log.b yes --jetstream")
	h.waitFor("new message", func() bool { return len(lt.list.msgs) == n+1 })
	if v := lt.list.Value(0, 4); v != "yes" {
		t.Fatalf("%v", v)
	}
	// publish with headers, starting from the selected message
	lt.list.grid.SelectCell(0, 0)
	lt.publish()
	h.settle(80 * time.Millisecond)
	h.shot("nats-11-publish")
	h.form("ui.log.b", "K: v", "from the form")
	h.review("--jetstream")
	h.waitFor("published", func() bool { return len(lt.list.msgs) == n+2 && fmt.Sprint(lt.list.Value(0, 3)) == "K: v" })
	h.press(key.NameEscape)
	if lt.follow != nil {
		t.Fatal("Esc didn't stop the follow")
	}

	// delete and purge
	lt.subject.SetText("")
	lt.read()
	h.waitFor("all", func() bool { return !lt.loading && len(lt.list.msgs) == 33 })
	lt.list.grid.SelectCell(0, 0)
	lt.deleteSelected()
	h.review("stream rmm ui-log 33")
	h.waitFor("deleted", func() bool { return !lt.loading && len(lt.list.msgs) == 32 })
	lt.trim()
	h.settle(80 * time.Millisecond)
	h.shot("nats-12-purge")
	h.form("ui.log.a", "11", "")
	h.review("--seq 11")
	h.waitFor("purged", func() bool { return !lt.loading && len(lt.list.msgs) == 27 })

	// consumers
	lt.show(1)
	h.waitFor("consumers", func() bool { return len(lt.groups) == 2 })
	i := slices.IndexFunc(lt.groups, func(g db.LogConsumer) bool { return g.Name == "worker" })
	lt.groupGrid.SelectCell(i, 0)
	h.waitFor("state", func() bool { return lt.groupSel == "worker" && lt.info != nil && lt.info.Facts != nil })
	if g := lt.groups[i]; g.Pending != 2 { // two of the four were purged
		t.Fatalf("%+v", g)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-13-consumers")
	lt.pause()
	h.form("30m")
	h.review("consumer pause ui-log worker 30m")
	h.waitFor("paused", func() bool { return lt.paused() })
	h.shot("nats-14-paused")
	lt.pause()
	h.review("consumer resume ui-log worker")
	h.waitFor("resumed", func() bool { return !lt.paused() })
	lt.groupDialog(false)
	h.form("20")
	h.review("consumer reset ui-log worker --seq 20")
	h.waitFor("moved", func() bool {
		return slices.ContainsFunc(lt.groups, func(g db.LogConsumer) bool { return g.Name == "worker" && g.Pending == 0 })
	})
	lt.groupDialog(true)
	c, ok := a.overlay.(*ConfigDialog)
	if !ok {
		t.Fatalf("%T", a.overlay)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-15-new-consumer")
	c.nameEd.SetText("third")
	c.apply()
	h.review("consumer add ui-log third")
	h.waitFor("created", func() bool { return len(lt.groups) == 3 })
	if err := lt.run("del", lt.loadGroups, "deleteConsumer", "third"); err != nil {
		t.Fatal(err)
	}
	h.review("consumer rm ui-log third")
	h.waitFor("removed", func() bool { return len(lt.groups) == 2 })
}

func TestUINATSKeys(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	var b strings.Builder
	b.WriteString("kv add ui-kv --history 5\nkv add ui-ttl --marker-ttl 1s --config '{\"allow_atomic\": true}'\n")
	for i := range 40 {
		fmt.Fprintf(&b, "kv put ui-kv user.%d.name n%d\n", i, i)
	}
	b.WriteString("kv put ui-kv config '{\"theme\": \"dark\"}'\nkv put ui-kv config '{\"theme\": \"light\", \"size\": 12}'\nkv put ui-kv bin \"\\x00\\xff\"\nkv put ui-ttl session abc --ttl 1h\nkv put ui-ttl plain x")
	h.fresh(b.String(), "kv ui-kv", "kv ui-ttl")
	kt := a.openKeys(h.id, "ui-kv", "")
	h.waitFor("keys", func() bool { return kt.finished && len(kt.keys) == 42 && kt.traits.NoRename != "" })
	kt.expanded["user."] = true
	kt.stale = true
	d := h.openKey(kt, "config")
	h.settle(100 * time.Millisecond)
	h.shot("nats-20-keys")
	if strings.Contains(kt.pattern.Text(), "KV_") {
		t.Fatal("stream name in the pattern")
	}

	// edit, conflict
	if !d.setText(0, 0, `{"theme": "blue"}`, false) {
		t.Fatal("not editable")
	}
	d.save()
	h.review("kv put ui-kv config")
	h.waitFor("saved", func() bool { return !d.saving && d.pending() == 0 && !d.loading })
	d.setText(0, 0, "mine", false)
	h.wantValue("ui-kv", "config", `{"theme": "blue"}`)
	dbtest.Cmd(t, h.s, "kv put ui-kv config theirs")
	d.save()
	h.review("kv put")
	h.waitFor("conflict", func() bool { _, ok := a.overlay.(*ErrorDialog); return ok })
	h.wantValue("ui-kv", "config", "theirs")
	a.overlay = nil
	d.revert()

	// history and restore
	d.showHistory()
	h.waitFor("history", func() bool { return d.hist != nil && !d.hist.loading })
	if n := len(d.hist.revs); n != 4 {
		t.Fatalf("%d revisions", n)
	}
	d.hist.grid.SelectCell(3, 1)
	h.settle(100 * time.Millisecond)
	h.shot("nats-21-history")
	d.open("config")
	h.waitFor("read", func() bool { return !d.loading })
	d.showHistory()
	h.waitFor("history", func() bool { return !d.hist.loading })
	d.hist.grid.SelectCell(3, 1)
	d.restore()
	h.review("dark")
	h.waitFor("restored", func() bool { return d.hist == nil && !d.loading && !d.saving })
	h.wantValue("ui-kv", "config", `{"theme": "dark"}`)

	// deleted keys keep their history: made again from it
	kt.deleteKeys([]string{"config"}, "this key")
	if c := a.overlay.(*Confirm); !strings.Contains(c.msg, "history is kept") {
		t.Fatal(c.msg)
	}
	h.confirm()
	h.waitFor("deleted", func() bool { return kt.keys["config"] == nil && a.overlay == nil && !d.opened })
	d.open("config")
	h.waitFor("gone", func() bool { return d.err != nil })
	d.showHistory()
	h.waitFor("history", func() bool { return !d.hist.loading })
	if d.hist.revs[0].Op == "put" {
		t.Fatalf("%+v", d.hist.revs[0])
	}
	h.shot("nats-22-deleted-history")
	d.hist.grid.SelectCell(1, 1)
	d.restore()
	h.review("kv create ui-kv config")
	h.waitFor("made again", func() bool { return d.hist == nil && d.data != nil && !d.loading })
	h.wantValue("ui-kv", "config", `{"theme": "dark"}`)

	// no atomic rename in this bucket: a copy, the original stays
	d.rename()
	h.settle(80 * time.Millisecond)
	h.shot("nats-23-copy")
	h.form("config2")
	h.review("kv create ui-kv config2")
	h.waitFor("copied", func() bool { return d.key == "config2" && d.data != nil && !d.loading })
	h.wantValue("ui-kv", "config", `{"theme": "dark"}`)
	// nor expirations of single keys: the reason
	d.editTTL()
	if m, ok := a.overlay.(*Message); !ok || !strings.Contains(m.msg, "limit_marker_ttl") {
		t.Fatalf("%T", a.overlay)
	}
	a.overlay = nil

	// binary value
	d = h.openKey(kt, "bin")
	if _, ok := d.data.Value(0, 0).([]byte); !ok {
		t.Fatalf("%T", d.data.Value(0, 0))
	}
	// purge
	kt.dropKeys([]string{"bin"}, "this key", true)
	h.confirm()
	h.waitFor("purged", func() bool { return kt.keys["bin"] == nil })

	// the other bucket renames and expires
	k2 := a.openKeys(h.id, "ui-ttl", "")
	h.waitFor("keys", func() bool { return k2.finished && len(k2.keys) == 2 && k2.traits.TTLNote != "" })
	d2 := h.openKey(k2, "session")
	if left := d2.ttlLeft(); left <= 50*time.Minute || left > time.Hour {
		t.Fatalf("ttl %s", left)
	}
	d2 = h.openKey(k2, "plain")
	d2.editTTL()
	h.form("2h")
	h.review("--ttl 7200s")
	h.waitFor("expires", func() bool { return !d2.loading && !d2.saving && d2.ttlLeft() > time.Hour })
	h.shot("nats-24-ttl")
	d2.rename()
	h.form("renamed")
	h.review("atomic")
	h.waitFor("renamed", func() bool { return d2.key == "renamed" && !d2.loading && k2.keys["plain"] == nil })

	// new key
	k2.detail.newKey("fresh.")
	d2.name.SetText("fresh.one")
	d2.setText(0, 0, "v1", false)
	h.settle(80 * time.Millisecond)
	h.shot("nats-25-new-key")
	d2.save()
	h.review("kv create ui-ttl fresh.one v1")
	h.waitFor("created", func() bool { return d2.key == "fresh.one" && !d2.create && !d2.loading })

	st := a.openSpace(h.id, "ui-kv")
	h.waitFor("space", func() bool { return st.rep != nil || st.err != nil })
	if st.err != nil || st.rep.Sampled == 0 {
		t.Fatalf("%v", st.err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-26-space")
}

func TestUINATSObjects(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	h.fresh("object add ui-obj", "object ui-obj")
	dir := t.TempDir()
	t.Setenv("LUMINO_DOWNLOAD_DIR", dir)
	content := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	src := filepath.Join(dir, "source.bin")
	if err := os.WriteFile(src, content, 0o600); err != nil {
		t.Fatal(err)
	}
	bt := a.openBlobs(h.id, "ui-obj")
	h.waitFor("empty", func() bool { return !bt.loading })
	bt.uploadDialog()
	h.settle(80 * time.Millisecond)
	h.shot("nats-30-upload")
	h.form(src, "reports/2026/../a:b.bin", "a report")
	h.waitFor("uploaded", func() bool { return len(bt.blobs) == 1 && bt.stop == nil })
	if b := bt.blobs[0]; b.Size != int64(len(content)) || b.Description != "a report" {
		t.Fatalf("%+v", b)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-31-objects")

	// download: the path in the name isn't followed, the content is the same
	bt.grid.SelectCell(0, 0)
	bt.download()
	f := a.overlay.(*FormDialog)
	dst := f.fields[0].text.Text()
	if dst != filepath.Join(dir, "a_b.bin") {
		t.Fatal(dst)
	}
	h.form()
	h.waitFor("downloaded", func() bool { return bt.stop == nil && strings.Contains(a.status, "Saved") })
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("%v, %d bytes", err, len(got))
	}
	a.overlay = nil
	// never over an existing file
	bt.download()
	f = a.overlay.(*FormDialog)
	f.run()
	if !strings.Contains(f.err, "exists") {
		t.Fatalf("%q", f.err)
	}
	a.overlay = nil

	// the same name again: asks
	if err := os.WriteFile(src, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	bt.upload(src, db.Blob{Name: bt.blobs[0].Name}, false)
	h.confirm()
	h.waitFor("replaced", func() bool { return bt.stop == nil && !bt.loading && len(bt.blobs) == 1 && bt.blobs[0].Size == 5 })

	bt.grid.SelectCell(0, 0)
	bt.remove()
	h.review("object del ui-obj")
	h.waitFor("deleted", func() bool { return !bt.loading && len(bt.blobs) == 0 })
	if l, _ := filepath.Glob(filepath.Join(dir, ".lumino-*")); len(l) > 0 {
		t.Fatalf("left behind: %v", l)
	}
}

func TestUINATSLive(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	lv := a.openLive(h.id, "")
	lv.start("ui.live.> ui.other")
	h.waitFor("subscribed", func() bool { return lv.open || lv.err != nil })
	if lv.err != nil {
		t.Fatal(lv.err)
	}
	dbtest.Cmd(t, h.s, `pub ui.live.a '{"n": 1}' -H 'K: v' --reply back.to.me`+"\npub ui.live.b.c two\npub ui.other three\npub ui.no four")
	h.waitFor("messages", func() bool { return len(lv.list.msgs) == 3 })
	if r := []any{lv.list.Value(2, 1), lv.list.Value(2, 2), lv.list.Value(2, 3), lv.list.Value(2, 4)}; fmt.Sprint(r) != `[ui.live.a back.to.me K: v {"n": 1}]` {
		t.Fatalf("%v", r)
	}
	// publish with headers
	lv.subject.SetText("ui.live.z")
	lv.payload.SetText("-dash 'quoted'")
	lv.editHeaders()
	h.form("Trace: 1\nOther: a:b")
	a.overlay = nil
	lv.publish()
	h.waitFor("published", func() bool { return len(lv.list.msgs) == 4 })
	if fmt.Sprint(lv.list.Value(0, 3)) != "Trace: 1  ·  Other: a:b" && fmt.Sprint(lv.list.Value(0, 3)) != "Other: a:b  ·  Trace: 1" || lv.list.Value(0, 4) != "-dash 'quoted'" {
		t.Fatalf("%v %v", lv.list.Value(0, 3), lv.list.Value(0, 4))
	}

	// request: somebody answers, or nobody does
	lm, _ := db.As[db.LiveMessages](h.conn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan bool)
	answerer := dbtest.KeySession(t, h.conn, "")
	go func() {
		_ = lm.Subscribe(ctx, "", []string{"ui.ask"}, func() { close(ready) }, func(m db.Message) {
			_, _, _ = dbtest.Query(ctx, answerer, "pub "+m.Reply+" pong")
		})
	}()
	<-ready
	lv.subject.SetText("ui.ask")
	lv.request(5*time.Second, 1)
	h.waitFor("answer", func() bool { return !lv.asking && len(lv.list.msgs) == 5 })
	if lv.list.Value(0, 1) != "answer to ui.ask" || lv.list.Value(0, 4) != "pong" {
		t.Fatalf("%v %v", lv.list.Value(0, 1), lv.list.Value(0, 4))
	}
	lv.list.grid.SelectCell(3, 4)
	h.settle(80 * time.Millisecond)
	h.shot("nats-40-live")
	cancel()
	lv.subject.SetText("ui.nobody")
	lv.request(2*time.Second, 1)
	h.waitFor("nobody", func() bool { return !lv.asking })
	if !strings.Contains(a.status, "Request:") {
		t.Fatalf("status %q", a.status)
	}

	// big messages are bounded by their size too
	big := strings.Repeat("x", 1<<20)
	msgs := make([]db.Message, 200)
	for i := range msgs {
		msgs[i] = db.Message{Subject: "s", Payload: big, Time: time.Now()}
	}
	lv.list.set(msgs)
	if n := len(lv.list.msgs); n >= 128 || n < 100 || lv.list.dropped != 200-n || lv.list.Rows() != n {
		t.Fatalf("%d kept, %d dropped", n, lv.list.dropped)
	}
	h.press(key.NameEscape)
	if lv.cancel != nil {
		t.Fatal("Esc didn't stop the subscription")
	}
}

func TestUINATSServer(t *testing.T) {
	tg := dbtest.BrokerTargets()["nats"]
	h := newBrokerHarness(t, "nats", func(c *db.Config) { c.User, c.Password = tg.System.User, tg.System.Password })
	a := h.a
	// the system account has no streams: the tree says why
	h.waitFor("explained", func() bool {
		return slices.ContainsFunc(a.sidebar.rows, func(r treeRow) bool { return r.isErr && strings.Contains(r.label, "system account has no streams") })
	})
	a.openMonitor(h.id)
	mt := a.activeTab().(*MonitorTab)
	mt.idle = true
	mt.refresh()
	h.waitFor("clients", func() bool { return mt.err != nil || mt.stats != nil && len(mt.ops) > 0 })
	if mt.err != nil {
		t.Fatal(mt.err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-50-activity")
	_, names := mt.reports()
	for i, n := range names {
		mt.view, mt.report, mt.repErr = i+1, nil, nil
		mt.loadReport()
		h.waitFor("report "+n, func() bool { return mt.report != nil || mt.repErr != nil })
		if mt.repErr != nil {
			t.Fatalf("%s: %v", n, mt.repErr)
		}
		h.settle(60 * time.Millisecond)
		h.shot(fmt.Sprintf("nats-51-report-%d", i))
	}
	// others can't end connections
	h2 := newBrokerHarness(t, "nats", nil)
	h2.a.openMonitor(h2.id)
	mt = h2.a.activeTab().(*MonitorTab)
	mt.idle = true
	mt.refresh()
	h2.waitFor("clients", func() bool { return mt.err != nil || len(mt.ops) > 0 })
	if mt.err != nil {
		t.Fatal(mt.err)
	}
	mt.grid.SelectCell(0, 0)
	mt.kill()
	if m, ok := h2.a.overlay.(*Message); !ok || m.title != "Not allowed" {
		t.Fatalf("%T", h2.a.overlay)
	}
}

func TestUINATSConsole(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	h.fresh("stream add ui-con --subjects 'ui.con.>'\npub ui.con.a 1 --jetstream\npub ui.con.b '{\"x\": 2}' --jetstream", "stream ui-con")
	c := h.console()
	h.focusEditor(c)
	h.typeText("stream view ui-c")
	h.waitFor("completion", func() bool {
		return c.ed.comp != nil && slices.ContainsFunc(c.ed.comp.items, func(i compItem) bool { return i.label == "ui-con" })
	})
	h.shot("nats-60-completion")
	c.ed.SetText("# messages\nstream view ui-con 10\n\nconsumer ls ui-con\nstream info ui-con")
	c.ed.SetCaretOffset(14)
	c.run(true)
	h.waitFor("results", func() bool { return !c.running && len(c.results) == 3 })
	for i, r := range c.results {
		if r.err != nil {
			t.Fatalf("%d: %v", i, r.err)
		}
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-61-console")
	a.sidebar.expand(folderKey(h.id, metaKey{}, db.ObjStream), true)
	r := h.row("ui-con")
	a.openObject(h.id, r.ref, "ddl")
	tt, ok := a.activeTab().(*TableTab)
	if !ok {
		t.Fatalf("%T", a.activeTab())
	}
	h.settle(400 * time.Millisecond)
	h.shot("nats-62-ddl")
	_ = tt
	a.generateDML(h.id, r.ref)
	h.waitFor("templates", func() bool {
		x, ok := a.activeTab().(*ConsoleTab)
		return ok && strings.Contains(x.ed.Text(), "stream purge")
	})
}

func TestUINATSPolicies(t *testing.T) {
	h := newBrokerHarness(t, "nats", func(c *db.Config) { c.ReadOnly = true })
	a := h.a
	h.fresh("stream add ui-ro --subjects ui.ro\nkv add ui-ro-kv\nkv put ui-ro-kv k v\nobject add ui-ro-obj\npub ui.ro 1 --jetstream\nconsumer add ui-ro c",
		"stream ui-ro", "kv ui-ro-kv", "object ui-ro-obj")
	blocked := func(what string, fn func()) {
		t.Helper()
		a.overlay, a.status = nil, ""
		fn()
		h.frame()
		if a.overlay != nil || !strings.Contains(a.status, "read-only") {
			t.Errorf("%s isn't blocked: %T %q", what, a.overlay, a.status)
		}
	}
	lt := a.openLog(h.id, "", "ui-ro")
	h.waitFor("messages", func() bool { return !lt.loading && len(lt.list.msgs) == 1 })
	lt.show(1)
	h.waitFor("consumers", func() bool { return len(lt.groups) == 1 })
	lt.list.grid.SelectCell(0, 0)
	blocked("publish", lt.publish)
	blocked("delete message", lt.deleteSelected)
	blocked("purge", lt.trim)
	blocked("new consumer", func() { lt.groupDialog(true) })
	blocked("reset", func() { lt.groupDialog(false) })
	blocked("pause", lt.pause)
	blocked("new stream", func() { a.openConfig(h.id, db.ConfigLog, "", "", nil) })
	blocked("drop", func() { a.dropObject(h.id, db.ObjectRef{Name: "ui-ro", Type: db.ObjStream}, false) })
	lv := a.openLive(h.id, "")
	lv.subject.SetText("ui.ro")
	blocked("live publish", lv.publish)
	blocked("request", func() { lv.request(time.Second, 1) })
	bt := a.openBlobs(h.id, "ui-ro-obj")
	blocked("upload", bt.uploadDialog)
	blocked("upload of a file", func() { bt.upload("/x", db.Blob{Name: "x"}, false) })
	blocked("delete object", bt.remove)
	kt := a.openKeys(h.id, "ui-ro-kv", "")
	d := h.openKey(kt, "k")
	blocked("delete key", func() { kt.deleteKeys([]string{"k"}, "k") })
	blocked("purge key", func() { kt.dropKeys([]string{"k"}, "k", true) })
	d.showHistory()
	h.waitFor("history", func() bool { return !d.hist.loading })
	blocked("restore", d.restore)
	h.settle(80 * time.Millisecond)
	h.shot("nats-70-readonly")
	// the configuration can be read
	c := a.openConfig(h.id, db.ConfigKeys, "", "ui-ro-kv", nil)
	h.waitFor("configuration", func() bool { return c.info != nil })
	if !c.code.ReadOnly {
		t.Error("the configuration can be written")
	}
	c.apply()
	h.frame()
	if _, rev := a.overlay.(*SQLReview); rev {
		t.Error("the configuration can be changed")
	}
	a.overlay = nil
	if s := strings.Join(h.menuOf("nats dev"), "|"); strings.Contains(s, "New stream") {
		t.Errorf("menu %s", s)
	}
}

func TestUINATSProtected(t *testing.T) {
	on := true
	h := newBrokerHarness(t, "nats", func(c *db.Config) { c.Protected = &on })
	a := h.a
	h.fresh("stream add ui-pro --subjects ui.pro\npub ui.pro 1 --jetstream\nobject add ui-pro-obj", "stream ui-pro", "object ui-pro-obj")
	lv := a.openLive(h.id, "")
	lv.subject.SetText("ui.pro")
	lv.publish()
	if _, ok := a.overlay.(*SQLReview); !ok {
		t.Fatalf("publish without review: %T", a.overlay)
	}
	a.overlay = nil
	lv.request(time.Second, 1)
	if c, ok := a.overlay.(*Confirm); !ok || c.typeName == "" || c.armed() {
		t.Fatalf("request without confirmation: %T", a.overlay)
	}
	a.overlay = nil
	lt := a.openLog(h.id, "", "ui-pro")
	h.waitFor("messages", func() bool { return !lt.loading })
	lt.trim()
	f := a.overlay.(*FormDialog)
	f.run()
	h.settle(80 * time.Millisecond)
	h.shot("nats-71-protected")
	rev, ok := a.overlay.(*SQLReview)
	if !ok {
		t.Fatalf("%T", a.overlay)
	}
	if !strings.Contains(rev.title, "all the messages") {
		t.Fatal(rev.title)
	}
	a.overlay = nil
	bt := a.openBlobs(h.id, "ui-pro-obj")
	src := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(src, []byte("x"), 0o600)
	bt.uploadDialog()
	h.form(src, "f", "")
	h.waitFor("upload confirmation", func() bool { c, ok := a.overlay.(*Confirm); return ok && c.prodCtx != "" })
	h.confirm()
	h.waitFor("uploaded", func() bool { return len(bt.blobs) == 1 && bt.stop == nil })
	bt.upload(src, db.Blob{Name: "f"}, false)
	h.waitFor("typed", func() bool { c, ok := a.overlay.(*Confirm); return ok && c.typeName != "" })
	a.overlay = nil
}

// TestUINATSNoJetStream: a user without streams sees why, and live
// messages work.
func TestUINATSNoJetStream(t *testing.T) {
	h := newBrokerHarness(t, "nats-secure", func(c *db.Config) { c.User, c.Password = "plain", "plain" })
	a := h.a
	h.waitFor("explained", func() bool {
		return slices.ContainsFunc(a.sidebar.rows, func(r treeRow) bool { return r.isErr && strings.Contains(r.label, "Live messages and requests work") })
	})
	lv := a.openLive(h.id, "")
	lv.start(">")
	h.waitFor("subscribed", func() bool { return lv.open || lv.err != nil })
	if lv.err != nil {
		t.Fatal(lv.err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-72-nojetstream")
}

func TestUINATSForm(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	a.openConnDialog("")
	d := a.overlay.(*ConnDialog)
	d.user.SetText("stale")
	if err := d.fromURL("nats://s3cret@127.0.0.1:55417,127.0.0.1:55418?domain=hub"); err != nil {
		t.Fatal(err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-80-form-token")
	c, err := d.config()
	if err != nil || c.Driver != "nats" || c.User != "" || c.Password != "s3cret" || c.Param("auth") != "token" || c.Param("domain") != "hub" ||
		c.Host != "127.0.0.1:55417,127.0.0.1:55418" || strings.Contains(d.params.Text(), "domain") {
		t.Fatalf("%+v %v %q", c, err, d.params.Text())
	}
	// credentials: the file, and nothing of the other choices, the token
	// least of all
	pick := func(value string) { d.choose("auth", slices.Index(d.info().Choices[0].Values, value)) }
	pick("creds")
	if c, err = d.config(); err != nil || c.Password != "" {
		t.Fatalf("%q %v", c.Password, err)
	}
	pick("token")
	if c, _ = d.config(); c.Password != "s3cret" {
		t.Fatalf("the token was lost: %q", c.Password)
	}
	pick("creds")
	d.user.SetText("someone")
	d.paramEd("credsFile").SetText("~/user.creds")
	if c, err = d.config(); err != nil || c.User != "" || c.Param("credsFile") != "~/user.creds" || c.Param("auth") != "creds" {
		t.Fatalf("%+v %v", c, err)
	}
	h.settle(80 * time.Millisecond)
	h.shot("nats-81-form-creds")
	pick("")
	if c, err = d.config(); err != nil || c.User != "someone" || c.Param("credsFile") != "" {
		t.Fatalf("%+v %v", c, err)
	}
	// what was saved comes back in its fields
	c.Params = map[string]string{"auth": "creds", "credsFile": "/x.creds", "monitorURL": "http://127.0.0.1:55411", "inboxPrefix": "_IN"}
	d.load(&c)
	if d.paramEd("credsFile").Text() != "/x.creds" || d.param("auth") != "creds" || d.params.Text() != "inboxPrefix=_IN" {
		t.Fatalf("%q %q", d.paramEd("credsFile").Text(), d.params.Text())
	}
	// a password in the monitoring URL would be saved in clear
	d.paramEd("monitorURL").SetText("http://admin:hunter2@127.0.0.1:55411")
	n := len(a.prefs.Connections)
	d.save(false)
	if d.done || d.err == "" || strings.Contains(d.err, "hunter2") || len(a.prefs.Connections) != n {
		t.Fatalf("saved: %q", d.err)
	}
	// asks for the token by its name
	a.overlay = nil
	tok := dbtest.BrokerTargets()["nats-token"].Config
	tok.Password = ""
	p := newSecretPrompt(a, &tok, true, false, func(string, string, bool) {}, nil)
	a.overlay = p
	h.settle(80 * time.Millisecond)
	h.shot("nats-82-prompt")
}

// TestUINATSReview: what the review of the interface found.
func TestUINATSReview(t *testing.T) {
	h := newBrokerHarness(t, "nats", nil)
	a := h.a
	h.fresh(`stream add ui-rev --subjects 'ui.rev.>'
consumer add ui-rev bbb
consumer add ui-rev ccc --deliver new
pub ui.rev.a one -H Nats-Msg-Id:x1 -H Trace:7 --jetstream
kv add ui-rev-kv --history 5
kv put ui-rev-kv a v1
kv put ui-rev-kv b v2
object add ui-rev-obj`, "stream ui-rev", "kv ui-rev-kv", "object ui-rev-obj")
	run := func(s string) { t.Helper(); dbtest.Cmd(t, h.s, s) }

	// following while reading: nothing is replaced nor missed
	lt := a.openLog(h.id, "", "ui-rev")
	lt.read()
	lt.startFollow()
	if !lt.loading || lt.follow != nil {
		t.Fatal("follows before the read is over")
	}
	h.waitFor("live", func() bool { return lt.live })
	run("pub ui.rev.b two --jetstream")
	h.waitFor("both", func() bool { return len(lt.list.msgs) == 2 })

	// a message made from another one hasn't its id
	lt.list.grid.SelectCell(1, 0)
	lt.publish()
	f := a.overlay.(*FormDialog)
	if s := f.fields[1].code.Text(); strings.Contains(s, "Nats-") || !strings.Contains(s, "Trace: 7") {
		t.Fatalf("headers %q", s)
	}
	// one that no stream takes comes back, and so does one not confirmed
	h.form("ui.nobody", "K: v", "typed with care")
	h.review("ui.nobody")
	h.waitFor("the form again", func() bool { f, _ = a.overlay.(*FormDialog); return f != nil && f.err != "" })
	if f.fields[2].code.Text() != "typed with care" {
		t.Fatal(f.fields[2].code.Text())
	}
	a.overlay = nil
	h.waitFor("no queue", func() bool { return a.overlay == nil })
	lt.publish()
	h.form("ui.rev.a", "Nats-Msg-Id: x1", "typed again")
	h.waitFor("review", func() bool { _, ok := a.overlay.(*SQLReview); return ok })
	h.press(key.NameEscape)
	if f, _ = a.overlay.(*FormDialog); f == nil || f.fields[2].code.Text() != "typed again" {
		t.Fatalf("%T", a.overlay)
	}
	h.form()
	h.review("x1")
	h.waitFor("a duplicate is told", func() bool { return strings.Contains(a.status, "already stored") })

	// the selected consumer stays the selected one
	lt.show(1)
	h.waitFor("consumers", func() bool { return len(lt.groups) == 2 })
	lt.groupGrid.SelectCell(1, 0)
	h.waitFor("state", func() bool { return lt.groupSel == "ccc" && lt.info != nil })
	run("consumer add ui-rev aaa")
	lt.loadGroups()
	h.waitFor("three", func() bool { return len(lt.groups) == 3 })
	h.settle(50 * time.Millisecond)
	if s, _ := lt.groupGrid.Selection(); lt.groupSel != "ccc" || s.r0 != 2 {
		t.Fatalf("%s, row %d", lt.groupSel, s.r0)
	}
	lt.groupSel = "aaa"
	lt.loadInfo()
	if lt.info != nil {
		t.Fatal("the state of another consumer")
	}

	// a configuration comes back when the review is cancelled…
	c := a.openConfig(h.id, db.ConfigLog, "", "ui-rev", nil)
	h.waitFor("configuration", func() bool { return c.info != nil })
	mine := strings.Replace(c.code.Text(), `"description": ""`, `"description": "mine"`, 1)
	if mine == c.code.Text() {
		mine = strings.Replace(mine, "{", `{"description": "mine",`, 1)
	}
	c.code.SetText(mine)
	c.apply()
	h.waitFor("review", func() bool { _, ok := a.overlay.(*SQLReview); return ok })
	h.press(key.NameEscape)
	h.frame()
	if a.overlay != overlay(c) || c.code.Text() != mine {
		t.Fatalf("%T", a.overlay)
	}
	// …isn't read again over the changes at the first click…
	if c.reread(); c.loading || !c.again {
		t.Fatal("the changes were lost")
	}
	// …and doesn't undo what another client changed meanwhile
	run("stream edit ui-rev --max-msgs 77")
	c.apply()
	h.review("mine")
	h.waitFor("refused", func() bool { return a.overlay == overlay(c) && strings.Contains(c.err, "another client") })
	a.overlay = nil

	// history of a key while another one has changes
	kt := a.openKeys(h.id, "ui-rev-kv", "")
	h.waitFor("keys", func() bool { return kt.finished })
	d := h.openKey(kt, "a")
	d.setText(0, 0, "unsaved", false)
	kt.showThen("b", d.showHistory)
	if _, ok := a.overlay.(*Confirm); !ok || d.hist != nil {
		t.Fatalf("%T %v", a.overlay, d.hist)
	}
	h.confirm()
	h.waitFor("history of b", func() bool { return d.key == "b" && d.hist != nil && len(d.hist.revs) == 1 })
	// a revision that wasn't loaded isn't a value
	h.waitFor("b", func() bool { return d.data != nil && !d.loading })
	d.hist.revs[0].Cut, d.hist.revs[0].Value = true, "(5 MB not loaded)"
	d.hist.grid.SelectCell(0, 1)
	if d.restore(); a.overlay != nil {
		t.Fatalf("restores a note: %T", a.overlay)
	}
	// renaming, expiring and saving are for the revision on the screen
	if d.info.Rev == "" {
		t.Fatal("no revision")
	}

	// objects: the selection stays on its object, damaged ones don't hide
	// the others
	bs := a.blobStore(h.id)
	put := func(n string) {
		t.Helper()
		if err := bs.WriteBlob(context.Background(), "ui-rev-obj", db.Blob{Name: n}, strings.NewReader("x"), false, nil); err != nil {
			t.Fatal(err)
		}
	}
	put("m")
	put("z")
	bt := a.openBlobs(h.id, "ui-rev-obj")
	h.waitFor("objects", func() bool { return len(bt.blobs) == 2 })
	bt.grid.SelectCell(0, 0)
	put("a")
	run("pub '$O.ui-rev-obj.M.YmFk' 'not json' --jetstream")
	bt.refreshTab()
	h.waitFor("the good ones", func() bool { return !bt.loading && len(bt.blobs) == 3 })
	if s := bt.selected(); bt.err == nil || len(s) != 1 || s[0].Name != "m" {
		t.Fatal(bt.err, s)
	}
	bt.text = "z"
	bt.show()
	if s := bt.selected(); len(s) != 0 {
		t.Fatalf("%+v selected by the filter", s)
	}
}
