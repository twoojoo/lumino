package redis

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/cmdlang"
	"github.com/twoojoo/lumino/internal/db/sqlx"
)

func TestParseArgs(t *testing.T) {
	for in, want := range map[string][]string{
		`SET a b`:                     {"SET", "a", "b"},
		`  SET  "a b"  'c "d"' `:      {"SET", "a b", `c "d"`},
		`SET a "\x00\xff\n\"\\"`:      {"SET", "a", "\x00\xff\n\"\\"},
		`SET a 'it\'s \n'`:            {"SET", "a", `it's \n`},
		`SET a ""`:                    {"SET", "a", ""},
		"# note\nGET a":               {"GET", "a"},
		"EVAL \"return\n 1\" 0":       {"EVAL", "return\n 1", "0"},
		`HSET k f#1 #2`:               {"HSET", "k", "f#1", "#2"},
		"# only a comment":            {},
		`PUBLISH c {"a":1}`:           nil,
		`SET a "b`:                    nil,
		`SET a "b"c`:                  nil,
		`SET a 'b`:                    nil,
		`JSON.SET k $ '{"a": "b c"}'`: {"JSON.SET", "k", "$", `{"a": "b c"}`},
	} {
		got, err := argValues(in)
		if want == nil {
			if err == nil {
				t.Errorf("%q: got %q, want an error", in, got)
			}
			continue
		}
		if err != nil || len(got) != len(want) || len(got) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
}

// whatever the arguments, a rendered command parses back to them and
// stays one statement.
func TestQuoteRoundTrip(t *testing.T) {
	alphabet := []string{"a", " ", `"`, `'`, `\`, "\n", "\r", "\t", "\x00", "\xff", "é", "✓", "#", "{", "x41", "\u200b", "\u00a0", "\u2028", "\ufffd"}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		args := []string{"SET"}
		for range r.IntN(4) {
			var b strings.Builder
			for range r.IntN(7) {
				b.WriteString(alphabet[r.IntN(len(alphabet))])
			}
			args = append(args, b.String())
		}
		c := command(args...)
		got, err := argValues(c)
		if err != nil || !reflect.DeepEqual(got, args) {
			t.Fatalf("%q → %s → %q %v", args, c, got, err)
		}
		if st := split("PING\n" + c + "\nPING"); len(st) != 3 || st[1].Text != c {
			t.Fatalf("%s split into %+v", c, st)
		}
	}
}

func TestSplit(t *testing.T) {
	src := "# setup\nSET a 1\n\n  EVAL \"local x = 1\nreturn x\" 0  \r\nSET b it's\nGET b # not a comment\n"
	var got []string
	for _, s := range split(src) {
		if src[s.Start:s.End] != s.Text {
			t.Fatalf("offsets of %q", s.Text)
		}
		got = append(got, s.Text)
	}
	want := []string{"SET a 1", "EVAL \"local x = 1\nreturn x\" 0", "SET b it's", "GET b # not a comment"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%q", got)
	}
	// tokens cover the text exactly
	at := 0
	for _, k := range words.Tokens(src) {
		if k.Start != at || k.End <= k.Start {
			t.Fatalf("token %+v at %d", k, at)
		}
		at = k.End
	}
	if at != len(src) {
		t.Fatalf("tokens end at %d of %d", at, len(src))
	}
	ts, _ := words.LexLine("CONFIG SET maxmemory 100", cmdlang.State{})
	if ts[0].Kind != sqlx.TWord || ts[2].Kind != sqlx.TWord || ts[4].Kind == sqlx.TWord || ts[6].Kind != sqlx.TNumber {
		t.Fatalf("%+v", ts)
	}
}

func TestClassify(t *testing.T) {
	l := Language()
	for stmt, want := range map[string]db.StmtKind{
		"GET a": db.StmtRead, "get a": db.StmtRead, `"GET" a`: db.StmtRead, `"\x47ET" a`: db.StmtRead,
		"SCAN 0": db.StmtRead, "INFO": db.StmtRead, "CONFIG GET *": db.StmtRead, "ACL LIST": db.StmtRead, "ACL LOG": db.StmtRead,
		"SORT l": db.StmtRead, "XRANGE s - +": db.StmtRead, "JSON.GET k": db.StmtRead, "FT.SEARCH i q": db.StmtRead,
		"EVAL_RO x 0": db.StmtRead, "XPENDING s g": db.StmtRead, "OBJECT ENCODING k": db.StmtRead, "": db.StmtRead,
		"SET a b": db.StmtWrite, "GETDEL a": db.StmtWrite, "GETEX a": db.StmtWrite, "SORT l STORE d": db.StmtWrite, "EVAL x 0": db.StmtWrite, "FCALL f 0": db.StmtWrite,
		"DEL a": db.StmtWrite, "ACL LOG RESET": db.StmtWrite, "PUBLISH a b": db.StmtWrite, "NOSUCH a": db.StmtWrite, "XREADGROUP GROUP g c STREAMS s >": db.StmtWrite,
		"GEORADIUS k 1 1 1 m STORE d": db.StmtWrite, "CLIENT KILL ID 3": db.StmtWrite, "XGROUP CREATE s g $": db.StmtWrite, "JSON.SET k $ 1": db.StmtWrite,
		"CONFIG SET a b": db.StmtDDL, "ACL SETUSER x": db.StmtDDL, "FT.CREATE i SCHEMA t TEXT": db.StmtDDL,
		"FLUSHALL": db.StmtDestructive, "flushdb async": db.StmtDestructive, "SHUTDOWN": db.StmtDestructive, "SWAPDB 0 1": db.StmtDestructive,
		"DEBUG SLEEP 1": db.StmtDestructive, "CLUSTER RESET": db.StmtDestructive, "XGROUP DESTROY s g": db.StmtDestructive, "FT.DROPINDEX i": db.StmtDestructive,
		"REPLICAOF a 1": db.StmtDestructive, "SELECT 1": db.StmtSession, "MULTI": db.StmtTx, "EXEC": db.StmtTx,
		`SET a "b`: db.StmtWrite, "# c\nFLUSHALL": db.StmtDestructive,
	} {
		if got := l.Classify(stmt); got != want {
			t.Errorf("%q: %v, want %v", stmt, got, want)
		}
	}
	for _, c := range []string{"timeseries.clusterset", "search.clusterrefresh", "new.clusterset"} {
		if k := classify([]string{c, "a"}, map[string]bool{c: true}); !k.Modifies() {
			t.Errorf("%s: %v", c, k)
		}
	}
	// commands of modules the tables don't know: the server's flag
	if k := classify([]string{"MY.READ", "a"}, map[string]bool{"my.read": true}); k != db.StmtRead {
		t.Error(k)
	}
	if k := classify([]string{"EVAL", "a"}, map[string]bool{"eval": true}); k != db.StmtWrite {
		t.Error("a server can't relax the tables", k)
	}
	for c := range readOnlySet() {
		for _, w := range []set1{writeSet()} {
			if w[c] {
				t.Errorf("%s is both read and write", c)
			}
		}
	}
}

type set1 = map[string]bool

func readOnlySet() set1 { return set(readOnlyCmds) }
func writeSet() set1    { return set(writeCmds) }

func TestParseURL(t *testing.T) {
	d, _ := db.Lookup("redis")
	p := d.(interface {
		ParseURL(string) (db.Config, bool, error)
	})
	c, ok, err := p.ParseURL("rediss://ada:p%40ss@example.com:6380/3?masterName=m")
	if !ok || err != nil || c.Host != "example.com" || c.Port != 6380 || c.User != "ada" || c.Password != "p@ss" || c.Database != "3" || c.TLS.Mode != "verify-full" || c.Params["masterName"] != "m" {
		t.Fatalf("%+v %v %v", c, ok, err)
	}
	c, _, err = p.ParseURL("redis://:secret@a:1,b:2")
	if err != nil || c.User != "" || c.Password != "secret" || c.Host != "a:1,b:2" || len(addrs(&c, 6379)) != 2 {
		t.Fatalf("%+v %v", c, err)
	}
	c, _, err = p.ParseURL("redis://[::1]:6380")
	if err != nil || c.Host != "::1" || !reflect.DeepEqual(addrs(&c, 6379), []string{"[::1]:6380"}) {
		t.Fatalf("%+v %v", c, addrs(&c, 6379))
	}
	if _, ok, _ := p.ParseURL("postgres://a"); ok {
		t.Fatal("not ours")
	}
	for _, bad := range []string{"redis://", "redis://a/x", "redis://a:99999x"} {
		if _, _, err := p.ParseURL(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestShape(t *testing.T) {
	r := shape("scan", []string{"SCAN", "0"}, []any{"17", []any{"a", "\xff"}}, db.StmtRead)
	if len(r.rows) != 2 || !strings.Contains(r.msgs[0], "17") || !reflect.DeepEqual(r.rows[1][0], []byte("\xff")) {
		t.Fatalf("%+v", r)
	}
	r = shape("xread", []string{"XREAD"}, []any{[]any{"s1", []any{[]any{"1-0", []any{"a", "1"}}}}, []any{"s2", []any{[]any{"2-0", []any{"b", "2"}}}}}, db.StmtRead)
	if len(r.cols) != 4 || len(r.rows) != 2 || r.rows[1][0] != "s2" || r.rows[0][3] != nil || r.rows[1][3] != "2" {
		t.Fatalf("%+v", r)
	}
	r = shape("lrange", []string{"LRANGE"}, []any{[]any{"x", int64(1)}, nil}, db.StmtRead)
	if r.rows[0][0] != `["x",1]` || r.rows[1][0] != nil {
		t.Fatalf("%+v", r.rows)
	}
	r = shape("mget", []string{"MGET", "a", "b"}, []any{"1", nil}, db.StmtRead)
	if r.rows[1][0] != "b" || r.rows[1][1] != nil {
		t.Fatalf("%+v", r.rows)
	}
	r = shape("xrange", []string{"XRANGE"}, []any{[]any{"1-0", []any{"a", "1", "a", "2", "b", "3"}}}, db.StmtRead)
	if r.rows[0][1] != `["1","2"]` || r.rows[0][2] != "3" {
		t.Fatalf("%+v", r.rows)
	}
	r = shape("ft.search", []string{"FT.SEARCH", "i", "*", "RETURN", "0"}, []any{int64(4), "k1", "k2", "k3", "k4"}, db.StmtRead)
	if len(r.rows) != 4 {
		t.Fatalf("%+v", r.rows)
	}
	for _, c := range []string{"GETDEL k", "SET k v GET", "HGET h f", "EVAL x 0"} {
		a := strings.Fields(c)
		for _, v := range []string{"OK", "QUEUED"} {
			if r = shape(strings.ToLower(a[0]), a, v, classify(a, nil)); len(r.rows) != 1 || r.rows[0][0] != v {
				t.Fatalf("%s: %+v", c, r)
			}
		}
	}
	if r = shape("set", []string{"SET", "get", "get"}, "OK", db.StmtWrite); len(r.rows) != 0 {
		t.Fatalf("%+v", r)
	}
	// odd replies never panic
	for _, n := range []string{"scan", "xrange", "xread", "slowlog|get", "ft.search", "ft.aggregate", "hgetall", "time", "geopos", "xinfo|groups", "ts.range", "arscan", "config|get", "xpending", "zrange"} {
		for _, v := range []any{[]any{}, []any{"a"}, []any{nil, nil, nil}, []any{int64(1), "x"}, []any{[]any{}}, []any{[]any{"a"}}, []any{[]any{nil, nil}}, nil, int64(1), "s"} {
			res := shape(n, []string{n, "x", "WITHSCORES", "y", "z"}, v, db.StmtRead)
			for _, row := range res.rows {
				if len(row) != len(res.cols) {
					t.Fatalf("%s %v: %d columns, row %v", n, v, len(res.cols), row)
				}
			}
		}
	}
}

func TestPositions(t *testing.T) {
	for in, ok := range map[string]bool{"": true, "-": true, "1718900000000-3": true, "1718900000000": true, "(1718900000000-3": true,
		"15m": true, "7d": true, "2026-01-31": true, "2026-01-31 10:00": true, "2026-01-31T10:00:00Z": true, "soon": false, "12": false, "-5m": false} {
		if p, err := position(in, false); (err == nil) != ok {
			t.Errorf("%q → %q %v", in, p, err)
		}
	}
}

func TestGroupOf(t *testing.T) {
	for in, want := range map[string]string{"user:42": "user:*", "user:42:cart": "user:*:*", "a:b:c": "a:b:*", "config": "config", "cart:{7}:items": "cart:*:*",
		"session:9f86d081884c7d65:data": "session:*:*", "we[ird:1": `we\[ird:*`} {
		if got := groupOf(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestPlan(t *testing.T) {
	c := &conn{lang: &language{server: map[string]bool{"hpttl": true}}}
	ttl := 90 * time.Second
	for _, x := range []struct {
		e    db.KeyEdit
		want string
	}{
		{db.KeyEdit{Key: "k", Type: "string", Ops: []db.KeyOp{{Old: db.Row{"a"}, New: db.Row{"b"}}}}, "SET k b KEEPTTL"},
		{db.KeyEdit{Key: "k", Type: "string", Create: true, Ops: []db.KeyOp{{New: db.Row{"b"}}}, TTL: &ttl}, "SET k b|PEXPIRE k 90000"},
		{db.KeyEdit{Key: "k", Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"f", "1", "1h"}, New: db.Row{"f", "2", "1h"}}}}, "HSET k f 2|HPEXPIRE k 3600000 FIELDS 1 f"},
		{db.KeyEdit{Key: "k", Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"f", "1", "1h"}, New: db.Row{"f", "1", nil}}}}, "HPERSIST k FIELDS 1 f"},
		{db.KeyEdit{Key: "k", Type: "list", Ops: []db.KeyOp{{New: db.Row{nil, "z"}}, {Old: db.Row{int64(1), "x"}}}}, "LSET k 1 " + tombstone + "|RPUSH k z|LREM k 0 " + tombstone},
		{db.KeyEdit{Key: "k", Type: "string", Rename: "a b"}, "RENAMENX k 'a b'"},
		// additions first: an empty key would lose its expiration
		{db.KeyEdit{Key: "k", Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"f", "1", nil}, New: db.Row{"g", "1", nil}}}}, "HSET k g 1|HDEL k f"},
		{db.KeyEdit{Key: "k", Type: "set", Ops: []db.KeyOp{{Old: db.Row{"a"}}, {New: db.Row{"b"}}}}, "SADD k b|SREM k a"},
		{db.KeyEdit{Key: "k", Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"f", "1", nil}, New: db.Row{"f", "1", "never"}}}, Rename: "z"}, "RENAMENX k z"},
		{db.KeyEdit{Key: "k", Type: "hash", Ops: []db.KeyOp{{New: db.Row{"f", "1", "-1"}}}}, "HSET k f 1"},
		{db.KeyEdit{Key: "k", Type: "stream", Ops: []db.KeyOp{{New: db.Row{nil, `{"a":1}`}}, {New: db.Row{"5-1", `{"a":2}`}}, {New: db.Row{"5-*", `{"a":3}`}}}}, "XADD k 5-1 a 2|XADD k 5-* a 3|XADD k * a 1"},
	} {
		st, err := c.KeyStatements(x.e)
		if got := strings.Join(st, "|"); err != nil || got != x.want {
			t.Errorf("got %s (%v), want %s", got, err, x.want)
		}
	}
	for _, e := range []db.KeyEdit{
		{Key: "k", Type: "string"}, {Key: "", Type: "string", Create: true, Ops: []db.KeyOp{{New: db.Row{"a"}}}},
		{Key: "k", Type: "set", Create: true}, {Key: "k", Type: "nope", Ops: []db.KeyOp{{New: db.Row{"a"}}}},
		{Key: "k", Type: "stream", Ops: []db.KeyOp{{Old: db.Row{"1-0", "{}"}, New: db.Row{"1-0", `{"a":1}`}}}},
		{Key: "k", Type: "stream", Ops: []db.KeyOp{{New: db.Row{nil, `[1]`}}}},
		{Key: "k", Type: "hash", Ops: []db.KeyOp{{New: db.Row{nil, "v"}}}},
		// two changes ending in the same place
		{Key: "k", Type: "hash", Ops: []db.KeyOp{{Old: db.Row{"a", "A"}, New: db.Row{"c", "A"}}, {Old: db.Row{"b", "B"}, New: db.Row{"c", "B"}}}},
		{Key: "k", Type: "zset", Ops: []db.KeyOp{{New: db.Row{"a", 1}}, {New: db.Row{"a", 2}}}},
		{Key: "k", Type: "stream", Ops: []db.KeyOp{{New: db.Row{"5-1", `{"a":1}`}}, {New: db.Row{"5-1", `{"a":1}`}}}},
		{Key: "k", Type: "stream", Ops: []db.KeyOp{{New: db.Row{"x-1", `{"a":1}`}}}},
		{Key: "k", Type: "stream", Create: true, Ops: []db.KeyOp{{New: db.Row{"0-0", `{"a":1}`}}}},
		{Key: "k", Type: "TSDB-TYPE", Ops: []db.KeyOp{{New: db.Row{nil, 1}}, {New: db.Row{nil, 2}}}},
	} {
		if st, err := c.KeyStatements(e); err == nil {
			t.Errorf("%+v accepted: %q", e, st)
		}
	}
}
