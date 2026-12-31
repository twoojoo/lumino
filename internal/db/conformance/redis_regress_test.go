//go:build integration

package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// keysConn opens a server without emptying its databases.
func keysConn(t *testing.T, name string) db.Conn {
	t.Helper()
	tg := dbtest.KeyTargets()[name]
	needs(t, "127.0.0.1:"+map[string]string{"redis": "55379", "redis-cluster": "55371"}[name])
	conn, err := db.Open(context.Background(), &tg.Config, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// A field that got an expiration after it was read: writing its value would
// remove the expiration.
func TestRedisFieldExpirationConflict(t *testing.T) {
	ctx := context.Background()
	conn := keysConn(t, "redis")
	s := dbtest.KeySession(t, conn, "db5")
	const key = "regress:fieldttl"
	dbtest.Cmd(t, s, "DEL "+key+"\nHSET "+key+" f 1 g 1")
	defer dbtest.Cmd(t, s, "DEL "+key)
	kb, _ := db.As[db.KeyBrowser](conn)
	kc, err := kb.ReadKey(ctx, "db5", key, "f", "", 100)
	if err != nil || len(kc.Rows) != 1 || len(kc.Rows[0]) != 3 {
		t.Fatal(kc, err)
	}
	old := kc.Rows[0]
	edit := func(new db.Row) error {
		return kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "db5", Key: key, Type: "hash", Ops: []db.KeyOp{{Old: old, New: new}}})
	}
	if err := edit(db.Row{"f", "2", nil}); err != nil { // nothing changed
		t.Fatal(err)
	}
	old = db.Row{"f", "2", nil}
	dbtest.Cmd(t, s, "HPEXPIRE "+key+" 600000 FIELDS 1 f")
	for _, new := range []db.Row{{"f", "3", nil}, {"h", "2", nil}} {
		if err := edit(new); !errors.Is(err, db.ErrKeyConflict) {
			t.Errorf("%v: %v", new, err)
		}
	}
	if err := edit(db.Row{"f", "3", "2h"}); err != nil { // an expiration chosen by the user
		t.Error(err)
	}
}

// The documentation of the commands is read once: a completion abandoned
// while it is read must not leave the connection without it.
func TestRedisCompletionAfterCancel(t *testing.T) {
	conn := keysConn(t, "redis")
	ac := conn.Language().(db.ArgCompleter)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	ac.CompleteArg(gone, "db5", "SE", 2)
	items, _ := ac.CompleteArg(context.Background(), "db5", "SET k v ", 8)
	for _, i := range items {
		if i.Label == "KEEPTTL" {
			return
		}
	}
	t.Fatalf("no options: %+v", items)
}

// Every node of a cluster gets the published messages: following the key
// events (which stay on their node) too must not show them once per node.
func TestRedisClusterLiveOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := keysConn(t, "redis-cluster")
	s := dbtest.KeySession(t, conn, "db0")
	dbtest.Cmd(t, s, "CONFIG SET notify-keyspace-events KEA")
	defer dbtest.Cmd(t, s, "CONFIG SET notify-keyspace-events ''")
	lm, _ := db.As[db.LiveMessages](conn)
	ready, got := make(chan bool), make(chan db.Message, 100)
	done := make(chan error, 1)
	go func() {
		done <- lm.Subscribe(ctx, "db0", []string{"regress-news", "__keyevent@0__:set"}, func() { close(ready) }, func(m db.Message) { got <- m })
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	dbtest.Cmd(t, s, "PUBLISH regress-news x\nSET regress:a 1\nSET regress:b 1\nSET regress:c 1\nSET regress:d 1\nDEL regress:a\nDEL regress:b\nDEL regress:c\nDEL regress:d")
	n := map[string]int{}
	for {
		select {
		case m := <-got:
			n[m.Subject]++
			continue
		case <-time.After(time.Second):
		}
		break
	}
	if n["regress-news"] != 1 || n["__keyevent@0__:set"] != 4 {
		t.Fatal(n)
	}
}
