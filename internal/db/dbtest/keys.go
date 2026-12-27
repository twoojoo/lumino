package dbtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// KeyTarget is a server of the Redis family under test. Its database
// Schema is emptied.
type KeyTarget struct {
	Name    string
	Config  db.Config
	Schema  string
	Cluster bool
	Modules bool // JSON, search, time series…
	Product string
	// features some products don't have
	NoMemory, NoFieldTTL, NoKeyEvents, NoLatency, NoLag bool
}

// KeyTargets returns the key-value servers of scripts/dbs, by name.
func KeyTargets() map[string]KeyTarget {
	local := func(driver string, port int) db.Config {
		return db.Config{Driver: driver, Host: "127.0.0.1", Port: port}
	}
	cert := func(f string) string { return devDir() + "/certs/" + f }
	secure := local("redis", 55377)
	secure.Host, secure.User, secure.Password = "localhost", "lumino", "lumino"
	secure.TLS = db.TLSConfig{Mode: "verify-full", CAFile: cert("ca.crt"), CertFile: cert("client.crt"), KeyFile: cert("client.key")}
	cluster := local("redis", 55371)
	cluster.Host = "127.0.0.1:55371,127.0.0.1:55372"
	sentinel := local("redis", 55383)
	sentinel.Host, sentinel.Password = "127.0.0.1:55383,127.0.0.1:55384,127.0.0.1:55385", "lumino"
	return map[string]KeyTarget{
		"redis":          {Name: "redis", Config: local("redis", 55379), Schema: "db3", Modules: true, Product: "Redis"},
		"valkey":         {Name: "valkey", Config: local("valkey", 55380), Schema: "db3", Product: "Valkey"},
		"dragonfly":      {Name: "dragonfly", Config: local("dragonfly", 55378), Schema: "db3", Product: "Dragonfly", NoMemory: true},
		"redis-secure":   {Name: "redis-secure", Config: secure, Schema: "db3", Modules: true, Product: "Redis", NoKeyEvents: true},
		"redis-cluster":  {Name: "redis-cluster", Config: cluster, Schema: "db0", Cluster: true, Product: "Redis", NoKeyEvents: true},
		"redis-sentinel": {Name: "redis-sentinel", Config: sentinel, Schema: "db3", Product: "Redis", NoKeyEvents: true},
	}
}

// OpenKeys connects to a key-value target (skipping the test when it
// isn't running) and empties its database.
func OpenKeys(t *testing.T, tg KeyTarget) db.Conn {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", tg.Config.Port)
	if !Reachable(addr) {
		t.Skipf("%s not reachable (scripts/dbs/dbs.sh up %s)", addr, tg.Name)
	}
	cfg := tg.Config
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	s := KeySession(t, conn, tg.Schema)
	Cmd(t, s, "FLUSHDB")
	return conn
}

// KeySession opens a session on a database.
func KeySession(t *testing.T, c db.Conn, schema string) db.Session {
	t.Helper()
	s, err := c.Session(context.Background())
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.SetCurrentSchema(context.Background(), schema); err != nil {
		t.Fatalf("select %s: %v", schema, err)
	}
	return s
}

// Cmd runs the commands of a script and returns the rows of the last one.
func Cmd(t *testing.T, s db.Session, script string) []db.Row {
	t.Helper()
	var rows []db.Row
	for _, st := range strings.Split(script, "\n") {
		if strings.TrimSpace(st) == "" {
			continue
		}
		var err error
		if _, rows, err = Query(context.Background(), s, st); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
	}
	return rows
}

func scanAll(t *testing.T, kb db.KeyBrowser, schema string, q db.KeyQuery, n int) map[string]db.KeyInfo {
	t.Helper()
	out := map[string]db.KeyInfo{}
	cursor := ""
	for i := 0; ; i++ {
		p, err := kb.ScanKeys(context.Background(), schema, q, cursor, n)
		if err != nil {
			t.Fatalf("scan %+v: %v", q, err)
		}
		for _, k := range p.Keys {
			out[k.Key] = k
		}
		if cursor = p.Cursor; cursor == "" {
			return out
		}
		if i > 10000 {
			t.Fatal("the scan never ends")
		}
	}
}

func one(rows []db.Row) string {
	if len(rows) != 1 || len(rows[0]) == 0 {
		return fmt.Sprintf("%d rows", len(rows))
	}
	return db.FormatValue(rows[0][len(rows[0])-1], db.KindText)
}

// RunKeys checks an adapter of the Redis family.
func RunKeys(t *testing.T, tg KeyTarget) {
	conn := OpenKeys(t, tg)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	kb, ok := db.As[db.KeyBrowser](conn)
	if !ok {
		t.Fatal("no KeyBrowser")
	}
	lang := conn.Language()
	s := KeySession(t, conn, tg.Schema)
	read := func(t *testing.T, key string) *db.KeyContent {
		t.Helper()
		kc, err := kb.ReadKey(ctx, tg.Schema, key, "", "", 500)
		if err != nil {
			t.Fatalf("read %q: %v", key, err)
		}
		return kc
	}
	edit := func(t *testing.T, e db.KeyEdit) {
		t.Helper()
		e.DB = tg.Schema
		st, err := kb.KeyStatements(e)
		if err != nil || len(st) == 0 {
			t.Fatalf("statements of %+v: %v", e, err)
		}
		if err := kb.ApplyKeyEdit(ctx, e); err != nil {
			t.Fatalf("apply %v: %v", st, err)
		}
	}
	rows := func(t *testing.T, key string) string {
		t.Helper()
		var l []string
		for _, r := range read(t, key).Rows {
			var c []string
			for _, v := range r {
				if v == nil {
					c = append(c, "-")
				} else {
					c = append(c, db.FormatValue(v, db.KindText))
				}
			}
			l = append(l, strings.Join(c, "="))
		}
		return strings.Join(l, " ")
	}
	want := func(t *testing.T, key, w string) {
		t.Helper()
		if g := rows(t, key); g != w {
			t.Fatalf("%s: got %q, want %q", key, g, w)
		}
	}

	t.Run("version", func(t *testing.T) {
		if v := conn.ServerVersion(); !strings.HasPrefix(v, tg.Product+" ") || !strings.ContainsAny(v, "0123456789") {
			t.Fatalf("version %q", v)
		}
		if err := conn.Ping(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("console", func(t *testing.T) {
		if r := Cmd(t, s, "SET c:a \"line\\nbreak \\xff\"\nGET c:a"); one(r) == "" {
			t.Fatal(r)
		} else if b, ok := r[0][0].([]byte); !ok || string(b) != "line\nbreak \xff" {
			t.Fatalf("%q", r[0][0])
		}
		Cmd(t, s, "HSET c:h name Ada city London")
		cols, r, err := Query(ctx, s, "HGETALL c:h")
		if err != nil || len(cols) != 2 || cols[0].Name != "field" || len(r) != 2 {
			t.Fatalf("%v %v %v", cols, r, err)
		}
		if r := Cmd(t, s, "GET c:missing"); len(r) != 1 || r[0][0] != nil {
			t.Fatalf("missing key: %v", r)
		}
		if r := Cmd(t, s, "XADD c:s 1-1 a 1 b 2\nXADD c:s 2-1 b 3 c 4\nXRANGE c:s - +"); len(r) != 2 || len(r[0]) != 4 || r[0][3] != nil || r[1][1] != nil {
			t.Fatalf("stream entries: %v", r)
		}
		var de *db.Error
		if _, _, err := Query(ctx, s, "INCR c:h"); !errors.As(err, &de) || de.Code != "WRONGTYPE" {
			t.Fatalf("error: %#v", err)
		}
		if _, _, err := Query(ctx, s, `SET a "b`); err == nil {
			t.Fatal("unbalanced quotes accepted")
		}
		for _, c := range []string{"MONITOR", "SUBSCRIBE a", "AUTH x", "HELLO 3", "QUIT", "CLIENT REPLY OFF"} {
			if _, _, err := Query(ctx, s, c); err == nil || !strings.Contains(err.Error(), "not sent") {
				t.Fatalf("%s: %v", c, err)
			}
		}
		// the session still answers in order after errors
		if r := Cmd(t, s, "ECHO still"); one(r) != "still" {
			t.Fatal(r)
		}
	})

	t.Run("sessions", func(t *testing.T) {
		if tg.Cluster {
			if _, _, err := Query(ctx, s, "MULTI"); err == nil {
				t.Fatal("MULTI accepted")
			}
			return
		}
		a := KeySession(t, conn, "db3")
		if n, _ := a.CurrentSchema(ctx); n != "db3" {
			t.Fatal(n)
		}
		Cmd(t, a, "SELECT 4\nSET here 4")
		if n, _ := a.CurrentSchema(ctx); n != "db4" {
			t.Fatal(n)
		}
		if k := scanAll(t, kb, "db4", db.KeyQuery{Pattern: "here"}, 100); len(k) != 1 {
			t.Fatal(k)
		}
		Cmd(t, a, "DEL here\nSELECT 3\nMULTI\nSET m:1 a\nINCR m:1")
		if !a.TxActive() {
			t.Fatal("MULTI not followed")
		}
		if r := Cmd(t, s, "EXISTS m:1"); one(r) != "0" {
			t.Fatal("queued command already run")
		}
		r := Cmd(t, a, "EXEC")
		if len(r) != 2 || r[0][0] != "SET m:1 a" || !strings.HasPrefix(fmt.Sprint(r[1][1]), "(error)") || a.TxActive() {
			t.Fatalf("exec: %v", r)
		}
		Cmd(t, a, "MULTI\nSET m:2 a\nDISCARD")
		if r := Cmd(t, s, "EXISTS m:2"); one(r) != "0" || a.TxActive() {
			t.Fatal("discarded command run")
		}
		// a database selected by a transaction is followed
		Cmd(t, a, "MULTI\nSELECT 4\nEXEC")
		if n, _ := a.CurrentSchema(ctx); n != "db4" {
			t.Fatalf("database after EXEC: %s", n)
		}
		if err := a.SetCurrentSchema(ctx, "db3"); err != nil {
			t.Fatal(err)
		}
		Cmd(t, a, "SET m:3 here")
		if k := scanAll(t, kb, "db3", db.KeyQuery{Pattern: "m:3"}, 100); len(k) != 1 {
			t.Fatal("written in another database")
		}
		Cmd(t, a, "WATCH m:1")
		Cmd(t, s, "SET m:1 other")
		Cmd(t, a, "MULTI\nSET m:1 mine")
		if _, _, err := Query(ctx, a, "EXEC"); err == nil {
			t.Fatal("watched key changed: EXEC should fail")
		}
		// keys watched on a lost connection aren't watched any more
		id := one(Cmd(t, a, "CLIENT ID"))
		Cmd(t, a, "WATCH m:1")
		Cmd(t, s, "CLIENT KILL ID "+id)
		_, _, _ = Query(ctx, a, "PING") // finds out
		if _, _, err := Query(ctx, a, "MULTI"); err == nil || a.TxActive() {
			t.Fatal("MULTI ran without the watched keys")
		}
		Cmd(t, a, "WATCH m:1\nMULTI\nSET m:1 again\nEXEC")
	})

	t.Run("cancel", func(t *testing.T) {
		a := KeySession(t, conn, tg.Schema)
		for name, stop := range map[string]func(context.CancelFunc){"context": func(c context.CancelFunc) { c() }, "session": func(context.CancelFunc) { a.Cancel() }} {
			cctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(300*time.Millisecond, func() { stop(cancel) })
			start := time.Now()
			_, _, err := Query(cctx, a, "BLPOP nothing:here 20")
			cancel()
			if err == nil || time.Since(start) > 5*time.Second {
				t.Fatalf("%s: %v after %v", name, err, time.Since(start))
			}
			if r := Cmd(t, a, "ECHO alive"); one(r) != "alive" {
				t.Fatalf("%s: session broken: %v", name, r)
			}
		}
		if n, _ := a.CurrentSchema(ctx); n != tg.Schema {
			t.Fatalf("database lost: %s", n)
		}
	})

	t.Run("read-only", func(t *testing.T) {
		ro := KeySession(t, conn, tg.Schema)
		if err := ro.SetReadOnly(ctx, true); err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{"SET x 1", "DEL c:a", "FLUSHALL", "EVAL \"return redis.call('set','x','1')\" 1 x", "CONFIG SET maxmemory 1", "NOSUCHCMD a",
			"GETDEL c:a", "SORT c:l STORE x", "PUBLISH a b"} {
			if _, _, err := Query(ctx, ro, c); err == nil || !strings.Contains(err.Error(), "read-only") {
				t.Fatalf("%s: %v", c, err)
			}
		}
		Cmd(t, ro, "GET c:a\nSCAN 0\nINFO\nHGETALL c:h")
		cfg := tg.Config
		cfg.ReadOnly = true
		rc, err := db.Open(ctx, &cfg, db.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		rk, _ := db.As[db.KeyBrowser](rc)
		if err := rk.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "c:a", Type: "string", Delete: true}); err == nil {
			t.Fatal("edit of a read-only connection")
		}
		if _, err := rk.DeleteKeys(ctx, tg.Schema, []string{"c:a"}, nil); err == nil {
			t.Fatal("delete on a read-only connection")
		}
	})

	t.Run("scan", func(t *testing.T) {
		var b strings.Builder
		for i := range 3000 {
			fmt.Fprintf(&b, "SET scan:%d:v %d\n", i, i)
		}
		Cmd(t, s, b.String()+"SET scan:exact[1] x\nSADD scan:set a")
		if k := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: "scan:*"}, 500); len(k) != 3002 {
			t.Fatalf("%d keys", len(k))
		}
		if k := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: "scan:12?:v"}, 500); len(k) != 10 {
			t.Fatalf("%d keys", len(k))
		}
		if k := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: ":299"}, 500); len(k) != 11 {
			t.Fatalf("%d keys", len(k))
		}
		if k := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: "scan:*", Type: "set"}, 500); len(k) != 1 || k["scan:set"].Type != "set" {
			t.Fatalf("%v", k)
		}
		if k := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: `scan:exact\[*`}, 500); len(k) != 1 {
			t.Fatalf("%v", k)
		}
		p, err := kb.ScanKeys(ctx, tg.Schema, db.KeyQuery{Pattern: "scan:77:v"}, "", 200)
		if err != nil || len(p.Keys) == 0 || p.Keys[0].Key != "scan:77:v" {
			t.Fatalf("the exact key comes first: %v %v", p, err)
		}
		if k := p.Keys[0]; k.TTL != db.NoTTL || k.Type != "string" || k.Size <= 0 && !tg.NoMemory {
			t.Fatalf("%+v", k)
		}
		var keys []string
		for k := range scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: "scan:*"}, 1000) {
			keys = append(keys, k)
		}
		var last int64
		n, err := kb.DeleteKeys(ctx, tg.Schema, keys, func(n int64) { last = n })
		if err != nil || n != 3002 || last != n {
			t.Fatalf("deleted %d (%d): %v", n, last, err)
		}
	})

	t.Run("string", func(t *testing.T) {
		ttl := time.Hour
		k := "e:str"
		edit(t, db.KeyEdit{Key: k, Type: "string", Create: true, Ops: []db.KeyOp{{New: db.Row{"one"}}}, TTL: &ttl})
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "string", Create: true, Ops: []db.KeyOp{{New: db.Row{"x"}}}}); err == nil {
			t.Fatal("create overwrote a key")
		}
		edit(t, db.KeyEdit{Key: k, Type: "string", Ops: []db.KeyOp{{Old: db.Row{"one"}, New: db.Row{[]byte("t\xffwo")}}}})
		kc := read(t, k)
		if b, ok := kc.Rows[0][0].([]byte); !ok || string(b) != "t\xffwo" || kc.Info.TTL <= 50*time.Minute {
			t.Fatalf("%+v", kc)
		}
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "string", Ops: []db.KeyOp{{Old: db.Row{"one"}, New: db.Row{"3"}}}}); !errors.Is(err, db.ErrKeyConflict) {
			t.Fatalf("conflict: %v", err)
		}
		never := db.NoTTL
		edit(t, db.KeyEdit{Key: k, Type: "string", TTL: &never})
		if i := read(t, k).Info; i.TTL != db.NoTTL {
			t.Fatal(i)
		}
		Cmd(t, s, "SET {e:str}:taken 1")
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "string", Rename: "{e:str}:taken"}); err == nil || !strings.Contains(err.Error(), "exists") {
			t.Fatal("rename overwrote a key")
		}
		if tg.Cluster {
			err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "string", Rename: "elsewhere"})
			var de *db.Error
			if !errors.As(err, &de) || !strings.Contains(de.Hint, "hash tag") {
				t.Fatalf("rename to another slot: %#v", err)
			}
		}
		edit(t, db.KeyEdit{Key: k, Type: "string", Rename: "{e:str}:new"})
		edit(t, db.KeyEdit{Key: "{e:str}:new", Type: "string", Delete: true})
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "string", TTL: &ttl}); err == nil {
			t.Fatal("edit of a missing key")
		}
		if _, err := kb.ReadKey(ctx, tg.Schema, k, "", "", 10); err == nil {
			t.Fatal("read of a missing key")
		}
		Cmd(t, s, "SETRANGE e:big 5000000 x")
		if kc := read(t, "e:big"); !kc.Partial || kc.Total != 5000001 {
			t.Fatalf("big value: partial %v, %d", kc.Partial, kc.Total)
		}
	})

	t.Run("hash", func(t *testing.T) {
		k := "e:hash"
		edit(t, db.KeyEdit{Key: k, Type: "hash", Create: true, Ops: []db.KeyOp{{New: db.Row{"a", "1"}}, {New: db.Row{"b", "2"}}, {New: db.Row{"c", "3"}}}})
		edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{
			{Old: db.Row{"a", "1"}, New: db.Row{"a", "one"}}, {Old: db.Row{"b", "2"}, New: db.Row{"bb", "2"}}, {Old: db.Row{"c", "3"}}, {New: db.Row{"d", "4"}}}})
		got := map[string]string{}
		for _, r := range read(t, k).Rows {
			got[r[0].(string)] = r[1].(string)
		}
		if !reflect.DeepEqual(got, map[string]string{"a": "one", "bb": "2", "d": "4"}) {
			t.Fatal(got)
		}
		for _, op := range []db.KeyOp{{Old: db.Row{"a", "1"}, New: db.Row{"a", "x"}}, {New: db.Row{"a", "x"}}} {
			if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "hash", Ops: []db.KeyOp{{New: db.Row{"z", "1"}}, op}}); err == nil {
				t.Fatalf("%v applied", op)
			}
		}
		if r := Cmd(t, s, "HEXISTS e:hash z"); one(r) != "0" {
			t.Fatal("a refused edit was partly applied")
		}
		ht := slices.IndexFunc(kb.KeyTypes(), func(k db.KeyType) bool { return k.Name == "hash" })
		if len(kb.KeyTypes()[ht].Columns) == 3 {
			edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{New: db.Row{"t", "1", "1h"}}}})
			edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"t", "1", "1h"}, New: db.Row{"t", "2", "1h"}}}})
			var row db.Row
			for _, r := range read(t, k).Rows {
				if r[0] == "t" {
					row = r
				}
			}
			if len(row) != 3 || row[1] != "2" || row[2] == nil {
				t.Fatalf("field TTL lost: %v", row)
			}
			edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{Old: row, New: db.Row{"t", "2", nil}}}})
			for _, r := range read(t, k).Rows {
				if r[2] != nil {
					t.Fatalf("field TTL kept: %v", r)
				}
			}
			// the expiration given back is the one of now, exact, whatever
			// the row said when it was read
			for _, field := range []string{"p", "q"} {
				Cmd(t, s, "HSET e:hash p 1\nHPEXPIRE e:hash 97199000 FIELDS 1 p")
				edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"p", "1", "26h"}, New: db.Row{field, "2", "26h"}}}})
				if ms, _ := strconv.Atoi(one(Cmd(t, s, "HPTTL e:hash FIELDS 1 "+field))); ms < 97100000 || ms > 97199000 {
					t.Fatalf("%s: %d ms left", field, ms)
				}
			}
			Cmd(t, s, "HPERSIST e:hash FIELDS 1 q") // by someone else
			edit(t, db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"q", "2", "26h"}, New: db.Row{"q", "3", "26h"}}}})
			if ms := one(Cmd(t, s, "HPTTL e:hash FIELDS 1 q")); ms != "-1" {
				t.Fatalf("expiration back: %s", ms)
			}
		} else if tg.Product == "Redis" {
			t.Fatal("no field TTL")
		}
		var b strings.Builder
		b.WriteString("HSET e:hbig")
		for i := range 2500 {
			fmt.Fprintf(&b, " f%d %d", i, i)
		}
		Cmd(t, s, b.String())
		seen, cursor := map[any]bool{}, ""
		for {
			kc, err := kb.ReadKey(ctx, tg.Schema, "e:hbig", "", cursor, 300)
			if err != nil || kc.Total != 2500 {
				t.Fatal(kc, err)
			}
			for _, r := range kc.Rows {
				seen[r[0]] = true
			}
			if cursor = kc.Cursor; cursor == "" {
				break
			}
		}
		if len(seen) != 2500 {
			t.Fatalf("%d fields", len(seen))
		}
		n, cursor := 0, ""
		for {
			kc, err := kb.ReadKey(ctx, tg.Schema, "e:hbig", "f249", cursor, 300)
			if err != nil {
				t.Fatal(err)
			}
			n += len(kc.Rows)
			if cursor = kc.Cursor; cursor == "" {
				break
			}
		}
		if n != 11 {
			t.Fatalf("filter: %d", n)
		}
	})

	t.Run("list", func(t *testing.T) {
		k := "e:list"
		edit(t, db.KeyEdit{Key: k, Type: "list", Create: true, Ops: []db.KeyOp{{New: db.Row{nil, "a"}}, {New: db.Row{nil, "b"}}, {New: db.Row{nil, "b"}}, {New: db.Row{nil, "c"}}}})
		want(t, k, "0=a 1=b 2=b 3=c")
		edit(t, db.KeyEdit{Key: k, Type: "list", Ops: []db.KeyOp{{Old: db.Row{int64(1), "b"}}, {Old: db.Row{int64(3), "c"}, New: db.Row{int64(3), "C"}},
			{New: db.Row{int64(0), "head"}}, {New: db.Row{nil, "tail"}}}})
		want(t, k, "0=head 1=a 2=b 3=C 4=tail")
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "list", Ops: []db.KeyOp{{Old: db.Row{int64(0), "a"}}}}); !errors.Is(err, db.ErrKeyConflict) {
			t.Fatalf("conflict: %v", err)
		}
		kc, err := kb.ReadKey(ctx, tg.Schema, k, "", "", 2)
		if err != nil || len(kc.Rows) != 2 || kc.Cursor == "" {
			t.Fatal(kc, err)
		}
		kc, err = kb.ReadKey(ctx, tg.Schema, k, "", kc.Cursor, 10)
		if err != nil || len(kc.Rows) != 3 || kc.Cursor != "" || kc.Rows[0][0] != int64(2) {
			t.Fatal(kc, err)
		}
	})

	t.Run("sets", func(t *testing.T) {
		edit(t, db.KeyEdit{Key: "e:set", Type: "set", Create: true, Ops: []db.KeyOp{{New: db.Row{"a"}}, {New: db.Row{"b"}}, {New: db.Row{""}}}})
		edit(t, db.KeyEdit{Key: "e:set", Type: "set", Ops: []db.KeyOp{{Old: db.Row{"a"}, New: db.Row{"A"}}, {Old: db.Row{""}}, {New: db.Row{"c"}}}})
		l := strings.Fields(rows(t, "e:set"))
		sort.Strings(l)
		if fmt.Sprint(l) != "[A b c]" {
			t.Fatal(l)
		}
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "e:set", Type: "set", Ops: []db.KeyOp{{New: db.Row{"b"}}}}); err == nil {
			t.Fatal("member already there")
		}
		edit(t, db.KeyEdit{Key: "e:z", Type: "zset", Create: true, Ops: []db.KeyOp{{New: db.Row{"a", 1.5}}, {New: db.Row{"b", "2"}}, {New: db.Row{"c", 3}}}})
		edit(t, db.KeyEdit{Key: "e:z", Type: "zset", Ops: []db.KeyOp{{Old: db.Row{"a", 1.5}, New: db.Row{"a", 10}}, {Old: db.Row{"b", 2.0}, New: db.Row{"B", 2.0}}, {Old: db.Row{"c", 3.0}}}})
		want(t, "e:z", "B=2 a=10")
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "e:z", Type: "zset", Ops: []db.KeyOp{{Old: db.Row{"a", 1.5}}}}); !errors.Is(err, db.ErrKeyConflict) {
			t.Fatalf("conflict: %v", err)
		}
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "e:z", Type: "zset", Ops: []db.KeyOp{{New: db.Row{"n", "abc"}}}}); err == nil {
			t.Fatal("score abc accepted")
		}
		kc, err := kb.ReadKey(ctx, tg.Schema, "e:z", "a", "", 10)
		if err != nil || len(kc.Rows) != 1 {
			t.Fatal(kc, err)
		}
		// the last element takes the key with it
		edit(t, db.KeyEdit{Key: "e:z", Type: "zset", Ops: []db.KeyOp{{Old: db.Row{"a", 10.0}}, {Old: db.Row{"B", 2.0}}}})
		if r := Cmd(t, s, "EXISTS e:z"); one(r) != "0" {
			t.Fatal("still there")
		}
	})

	t.Run("expiration kept", func(t *testing.T) {
		for typ, x := range map[string]struct {
			create string
			ops    []db.KeyOp
		}{
			"hash":   {"HSET e:keep a 1", []db.KeyOp{{Old: db.Row{"a", "1"}, New: db.Row{"b", "1"}}}},
			"set":    {"SADD e:keep a", []db.KeyOp{{Old: db.Row{"a"}, New: db.Row{"b"}}}},
			"zset":   {"ZADD e:keep 1 a", []db.KeyOp{{Old: db.Row{"a", 1.0}, New: db.Row{"b", 1.0}}}},
			"list":   {"RPUSH e:keep a b", []db.KeyOp{{Old: db.Row{int64(0), "a"}}, {Old: db.Row{int64(1), "b"}}, {New: db.Row{nil, "c"}}}},
			"string": {"SET e:keep a", []db.KeyOp{{Old: db.Row{"a"}, New: db.Row{"b"}}}},
		} {
			Cmd(t, s, "DEL e:keep\n"+x.create+"\nPEXPIRE e:keep 500000")
			edit(t, db.KeyEdit{Key: "e:keep", Type: typ, Ops: x.ops})
			if ms, _ := strconv.Atoi(one(Cmd(t, s, "PTTL e:keep"))); ms < 400000 {
				t.Errorf("%s: the key lost its expiration (%d)", typ, ms)
			}
		}
		if slices.ContainsFunc(kb.KeyTypes(), func(k db.KeyType) bool { return k.Name == "ReJSON-RL" }) {
			for _, ttl := range []int{500000, 0} {
				Cmd(t, s, "DEL e:keep\nJSON.SET e:keep $ 1")
				if ttl > 0 {
					Cmd(t, s, fmt.Sprintf("PEXPIRE e:keep %d", ttl))
				}
				edit(t, db.KeyEdit{Key: "e:keep", Type: "ReJSON-RL", Ops: []db.KeyOp{{Old: read(t, "e:keep").Rows[0], New: db.Row{"2"}}}})
				if ms, _ := strconv.Atoi(one(Cmd(t, s, "PTTL e:keep"))); ms < ttl-100000 || ttl == 0 && ms != -1 {
					t.Errorf("JSON: expiration %d after %d", ms, ttl)
				}
			}
		} else if tg.Product == "Dragonfly" {
			t.Error("no JSON")
		}
	})

	t.Run("binary keys", func(t *testing.T) {
		k := "bin:\x00\xff \"q\" ✓"
		edit(t, db.KeyEdit{Key: k, Type: "hash", Create: true, Ops: []db.KeyOp{{New: db.Row{"\xfe", []byte{0, 1}}}}})
		if m := scanAll(t, kb, tg.Schema, db.KeyQuery{Pattern: "bin:*"}, 100); len(m) != 1 || m[k].Type != "hash" {
			t.Fatalf("%+v", m)
		}
		_, r, err := Query(ctx, s, kb.ReadStatement(tg.Schema, k, "hash"))
		if err != nil || len(r) != 1 || !reflect.DeepEqual(r[0], db.Row{[]byte("\xfe"), []byte{0, 1}}) {
			t.Fatalf("%q %v", r, err)
		}
		if d := kb.DisplayKey(k); !strings.Contains(d, `\xff`) || !strings.Contains(d, "✓") {
			t.Fatal(d)
		}
		// what the review shows does what the edit does
		st, _ := kb.KeyStatements(db.KeyEdit{Key: k, Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"\xfe", []byte{0, 1}}, New: db.Row{"\xfe", "it's \"x\"\n"}}}})
		Cmd(t, s, strings.Join(st, "\n"))
		if kc := read(t, k); kc.Rows[0][1] != "it's \"x\"\n" {
			t.Fatalf("%q", kc.Rows)
		}
	})

	t.Run("streams", func(t *testing.T) { runStream(t, ctx, conn, s, tg, edit) })
	t.Run("live messages", func(t *testing.T) { runLive(t, ctx, conn, s, tg) })
	t.Run("monitor", func(t *testing.T) { runMonitor(t, ctx, conn, s, tg) })
	if tg.Modules {
		t.Run("modules", func(t *testing.T) { runModules(t, ctx, conn, s, tg, read, edit) })
	}

	t.Run("catalog", func(t *testing.T) {
		Cmd(t, s, "HSET cat:user:1 name a password x\nHSET cat:user:2 name b mail m")
		sc, err := conn.Catalog().Schemas(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(sc, func(x db.Schema) bool { return x.Name == tg.Schema })
		if i < 0 || !strings.Contains(sc[i].Extra, "key") || !tg.Cluster && len(sc) < 5 {
			t.Fatalf("%+v", sc)
		}
		objs, err := conn.Catalog().Objects(ctx, db.ObjectRef{Schema: tg.Schema})
		if err != nil || !slices.ContainsFunc(objs, func(o db.Object) bool { return o.Ref.Name == "cat:user:*" }) {
			t.Fatalf("%+v %v", objs, err)
		}
		ti, err := conn.Catalog().Table(ctx, db.ObjectRef{Schema: tg.Schema, Name: "cat:user:*", Type: db.ObjKeys})
		if err != nil || len(ti.Columns) != 3 {
			t.Fatalf("%+v %v", ti, err)
		}
	})

	t.Run("completion", func(t *testing.T) {
		ac := lang.(db.ArgCompleter)
		has := func(stmt, label string) {
			t.Helper()
			items, start := ac.CompleteArg(ctx, tg.Schema, stmt, len(stmt))
			if !slices.ContainsFunc(items, func(i db.ArgItem) bool { return i.Label == label }) {
				t.Fatalf("%q: no %s among %d (start %d)", stmt, label, len(items), start)
			}
		}
		has("HGE", "HGETALL")
		has("CONFIG ", "GET")
		has("HGETALL cat:us", "cat:user:1")
		if tg.Product != "Dragonfly" {
			has("SET a b ", "KEEPTTL")
		}
	})
}

func runStream(t *testing.T, ctx context.Context, conn db.Conn, s db.Session, tg KeyTarget, edit func(*testing.T, db.KeyEdit)) {
	ml, ok := db.As[db.MessageLog](conn)
	if !ok {
		t.Fatal("no MessageLog")
	}
	k := "st:log"
	edit(t, db.KeyEdit{Key: k, Type: "stream", Create: true, Ops: []db.KeyOp{{New: db.Row{"1700000000000-0", `{"n": 0, "a": "x y"}`}}}})
	for i := 1; i < 10; i++ {
		Cmd(t, s, fmt.Sprintf("XADD %s 17000000%02d000-0 n %d", k, i, i))
	}
	msgs, more, err := ml.ReadLog(ctx, tg.Schema, k, db.LogQuery{Limit: 4})
	if err != nil || len(msgs) != 4 || !more || msgs[0].Payload != `{"n": "9"}` || msgs[0].Time.UnixMilli() != 1700000009000 {
		t.Fatalf("%+v %v %v", msgs, more, err)
	}
	msgs, more, err = ml.ReadLog(ctx, tg.Schema, k, db.LogQuery{Oldest: true, Limit: 50, From: "2000-01-01", To: "1700000004000"})
	if err != nil || len(msgs) != 5 || more || msgs[0].Payload != `{"n": "0", "a": "x y"}` {
		t.Fatalf("%+v %v %v", msgs, more, err)
	}
	if msgs, _, err = ml.ReadLog(ctx, tg.Schema, k, db.LogQuery{From: "1h"}); err != nil || len(msgs) != 0 {
		t.Fatalf("%+v %v", msgs, err)
	}
	if _, _, err = ml.ReadLog(ctx, tg.Schema, k, db.LogQuery{From: "yesterday"}); err == nil {
		t.Fatal("bad position accepted")
	}

	// an id that can't be added: nothing is written
	kb, _ := db.As[db.KeyBrowser](conn)
	if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: k, Type: "stream", Ops: []db.KeyOp{{New: db.Row{nil, `{"a":1}`}}, {New: db.Row{"1-1", `{"a":1}`}}}}); err == nil || errors.Is(err, db.ErrKeyPartial) {
		t.Fatalf("old id: %v", err)
	}
	if r := Cmd(t, s, "XLEN "+k); one(r) != "10" {
		t.Fatalf("partly written: %v", r)
	}

	fctx, stop := context.WithCancel(ctx)
	defer stop()
	ready, got, done := make(chan bool, 1), make(chan db.Message, 10), make(chan error, 1)
	go func() {
		done <- ml.FollowLog(fctx, tg.Schema, k, func() { ready <- true }, func(m db.Message) { got <- m })
	}()
	waitFor(t, ready)
	run := func(op string, args ...string) []db.Row {
		t.Helper()
		st, err := ml.LogStatement(op, k, args...)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return Cmd(t, s, st)
	}
	run("publish", "text", "hello world")
	if m := waitFor(t, got); m.Payload != `{"text": "hello world"}` {
		t.Fatalf("%+v", m)
	}
	stop()
	if err := waitFor(t, done); err != nil {
		t.Fatalf("follow: %v", err)
	}

	run("createConsumer", "workers", "0")
	Cmd(t, s, "XREADGROUP GROUP workers w1 COUNT 3 STREAMS "+k+" >")
	cs, err := ml.LogConsumers(ctx, tg.Schema, k)
	if err != nil || len(cs) != 1 || cs[0].Name != "workers" || cs[0].Pending != 3 || cs[0].Consumers != 1 || cs[0].Lag != 8 && !tg.NoLag {
		t.Fatalf("%+v %v", cs, err)
	}
	ps, err := ml.LogPending(ctx, tg.Schema, k, "workers", 10)
	if err != nil || len(ps) != 3 || ps[0].Consumer != "w1" || ps[0].Deliveries != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	run("ack", "workers", ps[0].ID, ps[1].ID)
	if ps, _ = ml.LogPending(ctx, tg.Schema, k, "workers", 10); len(ps) != 1 {
		t.Fatalf("%+v", ps)
	}
	run("setPosition", "workers", "$")
	run("delete", "1700000001000-0")
	run("trim", "5")
	if r := Cmd(t, s, "XLEN "+k); one(r) != "5" {
		t.Fatal(r)
	}
	if conn.Language().Classify("XGROUP DESTROY a b") != db.StmtDestructive {
		t.Fatal("deleting a group is destructive")
	}
	run("deleteConsumer", "workers")
	if cs, _ = ml.LogConsumers(ctx, tg.Schema, k); len(cs) != 0 {
		t.Fatal(cs)
	}
	kc, err := kb.ReadKey(ctx, tg.Schema, k, "", "", 3)
	if err != nil || len(kc.Rows) != 3 || kc.Cursor == "" {
		t.Fatal(kc, err)
	}
	last := kc.Rows[2][0]
	kc, err = kb.ReadKey(ctx, tg.Schema, k, "", kc.Cursor, 3)
	if err != nil || len(kc.Rows) != 2 || kc.Rows[0][0] == last {
		t.Fatal(kc, err)
	}
	edit(t, db.KeyEdit{Key: k, Type: "stream", Ops: []db.KeyOp{{Old: kc.Rows[0]}}})
}

func waitFor[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(15 * time.Second):
		t.Fatal("nothing arrived")
	}
	panic("unreachable")
}

func runLive(t *testing.T, ctx context.Context, conn db.Conn, s db.Session, tg KeyTarget) {
	lm, ok := db.As[db.LiveMessages](conn)
	if !ok {
		t.Fatal("no LiveMessages")
	}
	sctx, stop := context.WithCancel(ctx)
	defer stop()
	ready, got, done := make(chan bool, 1), make(chan db.Message, 100), make(chan error, 1)
	go func() {
		done <- lm.Subscribe(sctx, tg.Schema, []string{"news", "ev.*"}, func() { ready <- true }, func(m db.Message) { got <- m })
	}()
	waitFor(t, ready)
	Cmd(t, s, lm.PublishStatement("news", "a b\n\"c\"")+"\n"+lm.PublishStatement("ev.1", "x")+"\n"+lm.PublishStatement("other", "no"))
	a, b := waitFor(t, got), waitFor(t, got)
	if a.Subject != "news" {
		a, b = b, a
	}
	if a.Payload != "a b\n\"c\"" || b.Subject != "ev.1" || b.Payload != "x" {
		t.Fatalf("%+v %+v", a, b)
	}
	cs, err := lm.Channels(ctx)
	if err != nil || !slices.ContainsFunc(cs, func(c db.LiveChannel) bool { return c.Name == "news" && c.Subscribers == 1 }) {
		t.Fatalf("%+v %v", cs, err)
	}
	stop()
	if err := waitFor(t, done); err != nil {
		t.Fatal(err)
	}
	if len(got) > 0 {
		t.Fatalf("extra message %+v", <-got)
	}
	if tg.NoKeyEvents {
		return
	}
	kctx, stop2 := context.WithCancel(ctx)
	defer stop2()
	go func() {
		done <- lm.Subscribe(kctx, tg.Schema, []string{lm.SubjectPresets(tg.Schema)[1][1]}, func() { ready <- true }, func(m db.Message) { got <- m })
	}()
	waitFor(t, ready)
	if tg.Product == "Dragonfly" {
		return // only expirations are notified
	}
	Cmd(t, s, "SET live:k 1")
	if m := waitFor(t, got); !strings.HasSuffix(m.Subject, ":set") || m.Payload != "live:k" {
		t.Fatalf("%+v", m)
	}
}

func runMonitor(t *testing.T, ctx context.Context, conn db.Conn, s db.Session, tg KeyTarget) {
	sm, ok := db.As[db.ServerMonitor](conn)
	if !ok {
		t.Fatal("no ServerMonitor")
	}
	Cmd(t, s, "SET mon:a 1\nGET mon:a\nGET mon:none")
	st, err := sm.ServerStats(ctx)
	if err != nil || st.Counters["Commands"] <= 0 || len(st.Gauges) < 5 || st.Host == "" {
		t.Fatalf("%+v %v", st, err)
	}
	Cmd(t, KeySession(t, conn, tg.Schema), "CLIENT SETNAME victim")
	ops, err := sm.Operations(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(ops, func(o db.Operation) bool { return strings.HasPrefix(o.Desc, "victim") })
	if !tg.Cluster {
		if i < 0 {
			t.Fatalf("%+v", ops)
		}
		k, _ := db.As[db.OperationKiller](conn)
		killer := KeySession(t, conn, tg.Schema)
		Cmd(t, killer, k.KillStatement(ops[i].ID))
	} else if len(ops) == 0 {
		t.Fatal("no clients")
	}
	rs, _ := db.As[db.ServerReports](conn)
	for _, n := range rs.ReportNames() {
		r, err := rs.Report(ctx, n)
		if err != nil {
			if tg.Product == "Dragonfly" && strings.Contains(strings.ToLower(err.Error()), "unknown") {
				t.Errorf("%s is offered but not supported: %v", n, err)
				continue
			}
			t.Fatalf("%s: %v", n, err)
		}
		for _, row := range r.Rows {
			if len(row) != len(r.Columns) {
				t.Fatalf("%s: %d columns, row %v", n, len(r.Columns), row)
			}
		}
		if (n == "Configuration" || n == "Commands" || n == "Nodes" || n == "Users" || n == "Replication") && len(r.Rows) == 0 {
			t.Fatalf("%s: empty", n)
		}
		if n == "Nodes" && len(r.Rows) != 6 {
			t.Fatalf("nodes: %v", r.Rows)
		}
		if s := fmt.Sprint(r.Rows); n == "Configuration" && strings.Contains(s, "[requirepass lumino]") {
			t.Fatal("a password is shown")
		}
	}
	Cmd(t, KeySession(t, conn, tg.Schema), "SET sp:a:1 "+strings.Repeat("x", 5000)+"\nSET sp:a:2 b EX 100\nSET sp:b:1 c")
	sa, _ := db.As[db.SpaceAnalyzer](conn)
	rep, err := sa.AnalyzeSpace(ctx, tg.Schema, 100000, nil)
	if err != nil || rep.Total <= 0 || rep.Sampled != rep.Total {
		t.Fatalf("%+v %v", rep, err)
	}
	i = slices.IndexFunc(rep.Groups, func(g db.SpaceGroup) bool { return g.Prefix == "sp:a:*" })
	if i < 0 || rep.Groups[i].Keys != 2 || rep.Groups[i].NoTTL != 1 || rep.Groups[i].Biggest != "sp:a:1" || rep.Groups[i].Bytes < 5000 && !tg.NoMemory {
		t.Fatalf("%+v", rep.Groups)
	}
}

func runModules(t *testing.T, ctx context.Context, conn db.Conn, s db.Session, tg KeyTarget, read func(*testing.T, string) *db.KeyContent, edit func(*testing.T, db.KeyEdit)) {
	kb, _ := db.As[db.KeyBrowser](conn)
	edit(t, db.KeyEdit{Key: "mod:json", Type: "ReJSON-RL", Create: true, Ops: []db.KeyOp{{New: db.Row{`{"a": [1, 2]}`}}}})
	kc := read(t, "mod:json")
	edit(t, db.KeyEdit{Key: "mod:json", Type: "ReJSON-RL", Ops: []db.KeyOp{{Old: kc.Rows[0], New: db.Row{`{"a": 3}`}}}})
	if v := read(t, "mod:json").Rows[0][0]; v != `{"a":3}` {
		t.Fatal(v)
	}
	Cmd(t, s, "PEXPIRE mod:json 500000")
	edit(t, db.KeyEdit{Key: "mod:json", Type: "ReJSON-RL", Ops: []db.KeyOp{{Old: db.Row{`{"a":3}`}, New: db.Row{`{"a": 4}`}}}})
	if ms, _ := strconv.Atoi(one(Cmd(t, s, "PTTL mod:json"))); ms < 400000 {
		t.Fatalf("JSON: the key lost its expiration (%d)", ms)
	}
	if _, err := kb.KeyStatements(db.KeyEdit{Key: "x", Type: "ReJSON-RL", Create: true, Ops: []db.KeyOp{{New: db.Row{"{"}}}}); err == nil {
		t.Fatal("bad JSON accepted")
	}
	at := time.UnixMilli(1700000000000)
	edit(t, db.KeyEdit{Key: "mod:ts", Type: "TSDB-TYPE", Create: true, Ops: []db.KeyOp{{New: db.Row{at, 1.5}}, {New: db.Row{at.Add(time.Second), 2}}, {New: db.Row{at.Add(2 * time.Second), 3}}}})
	kc = read(t, "mod:ts")
	if len(kc.Rows) != 3 || kc.Rows[2][1] != 1.5 || kc.Total != 3 {
		t.Fatalf("%+v", kc)
	}
	edit(t, db.KeyEdit{Key: "mod:ts", Type: "TSDB-TYPE", Ops: []db.KeyOp{{Old: kc.Rows[2], New: db.Row{kc.Rows[2][0], 7.0}}, {Old: kc.Rows[1]}}})
	if kc = read(t, "mod:ts"); len(kc.Rows) != 2 || kc.Rows[1][1] != 7.0 {
		t.Fatalf("%+v", kc)
	}
	if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "mod:ts", Type: "TSDB-TYPE", Ops: []db.KeyOp{{New: db.Row{at.Add(time.Hour), 1}}, {New: db.Row{at, 1}}}}); err == nil || errors.Is(err, db.ErrKeyPartial) {
		t.Fatalf("sample already there: %v", err)
	}
	// a command failing in EXEC doesn't undo the others: it is told
	Cmd(t, s, "TS.CREATE mod:ret RETENTION 1000\nTS.ADD mod:ret 1700000000000 1")
	if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: tg.Schema, Key: "mod:ret", Type: "TSDB-TYPE", Ops: []db.KeyOp{{New: db.Row{at.Add(time.Second), 1}}, {New: db.Row{at.Add(-time.Hour), 1}}}}); !errors.Is(err, db.ErrKeyPartial) {
		t.Fatalf("partly applied: %v", err)
	}
	Cmd(t, s, "BF.ADD mod:bf a\nCF.ADD mod:cf a\nCMS.INITBYDIM mod:cms 100 5\nTOPK.RESERVE mod:topk 5\nTDIGEST.CREATE mod:td\nVADD mod:v VALUES 3 1 2 3 el")
	for _, k := range []string{"mod:bf", "mod:cf", "mod:cms", "mod:topk", "mod:td", "mod:v"} {
		if kc := read(t, k); len(kc.Rows) == 0 || len(kc.Columns) == 0 {
			t.Fatalf("%s: %+v", k, kc)
		}
	}
	types := map[string]bool{}
	for _, ty := range kb.KeyTypes() {
		types[ty.Name] = true
	}
	if types["array"] {
		edit(t, db.KeyEdit{Key: "mod:arr", Type: "array", Create: true, Ops: []db.KeyOp{{New: db.Row{int64(0), "a"}}, {New: db.Row{int64(10), "b"}}}})
		edit(t, db.KeyEdit{Key: "mod:arr", Type: "array", Ops: []db.KeyOp{{Old: db.Row{int64(0), "a"}}, {Old: db.Row{int64(10), "b"}, New: db.Row{int64(10), "B"}}, {New: db.Row{int64(3), "c"}}}})
		if kc := read(t, "mod:arr"); fmt.Sprint(kc.Rows) != "[[3 c] [10 B]]" {
			t.Fatalf("%+v", kc.Rows)
		}
	}
	// indexes only live in database 0
	z := KeySession(t, conn, "db0")
	Cmd(t, z, "FLUSHDB\nFT.CREATE idx ON HASH PREFIX 1 doc: SCHEMA title TEXT n NUMERIC\nHSET doc:1 title hello n 1\nHSET doc:2 title \"hello world\" n 2")
	defer Cmd(t, z, "FT.DROPINDEX idx DD")
	for i := 0; ; i++ {
		cols, r, err := Query(ctx, z, "FT.SEARCH idx hello")
		if err != nil {
			t.Fatal(err)
		}
		if len(r) == 2 && len(cols) == 3 && cols[0].Name == "key" {
			break
		}
		if i > 50 {
			t.Fatalf("%v %v", cols, r)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cols, r, err := Query(ctx, z, `FT.AGGREGATE idx * GROUPBY 1 @n REDUCE COUNT 0 AS c`)
	if err != nil || len(cols) != 2 || len(r) != 2 {
		t.Fatalf("%v %v %v", cols, r, err)
	}
}
