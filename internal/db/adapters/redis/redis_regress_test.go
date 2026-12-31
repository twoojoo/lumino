package redis

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// bulk renders a string of the protocol, list an array of replies.
func bulk(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }
func list(l ...string) string {
	return fmt.Sprintf("*%d\r\n%s", len(l), strings.Join(l, ""))
}

// fakeServer answers the commands with raw replies ("" = closes the
// connection without an answer); what the client asks to connect is
// answered here.
func fakeServer(t *testing.T, version string, reply func(args []string) string) db.Conn {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	serve := func(nc net.Conn) {
		defer nc.Close()
		r := bufio.NewReader(nc)
		num := func() (int, error) {
			s, err := r.ReadString('\n')
			if err != nil || len(s) < 3 {
				return 0, io.EOF
			}
			return strconv.Atoi(strings.TrimSpace(s[1:]))
		}
		for {
			n, err := num()
			if err != nil {
				return
			}
			args := make([]string, n)
			for i := range args {
				size, err := num()
				if err != nil {
					return
				}
				b := make([]byte, size+2)
				if _, err := io.ReadFull(r, b); err != nil {
					return
				}
				args[i] = string(b[:size])
			}
			out := ""
			switch strings.ToLower(args[0]) {
			case "hello", "client", "command":
				out = "-ERR unknown command\r\n"
			case "ping":
				out = "+PONG\r\n"
			case "info":
				out = bulk("redis_version:" + version + "\r\nredis_mode:standalone\r\n")
			default:
				out = reply(args)
			}
			if out == "" {
				return
			}
			if _, err := io.WriteString(nc, out); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go serve(nc)
		}
	}()
	d, _ := db.Lookup("redis")
	c, err := d.Open(context.Background(), &db.Config{Driver: "redis", Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// EXEC whose reply is lost may have run: the error must not tell that the
// transaction was discarded.
func TestExecReplyLost(t *testing.T) {
	for _, last := range []string{"EXEC", "SET k v"} {
		c := fakeServer(t, "7.4.0", func(args []string) string {
			switch strings.Join(args, " ") {
			case last:
				return ""
			case "MULTI":
				return "+OK\r\n"
			}
			return "+QUEUED\r\n"
		})
		s, err := c.Session(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range []string{"MULTI", "INCR n"} {
			if _, err := s.Execute(context.Background(), st); err != nil {
				t.Fatal(st, err)
			}
		}
		_, err = s.Execute(context.Background(), last)
		if err == nil {
			t.Fatal("no error")
		}
		if discarded := strings.Contains(err.Error(), "discarded"); discarded != (last != "EXEC") {
			t.Errorf("%s: %v", last, err)
		}
		if last == "EXEC" && !strings.Contains(err.Error(), "may have run") {
			t.Error(err)
		}
		if s.TxActive() {
			t.Error("still in MULTI")
		}
		s.Close()
	}
}

// Redis 6.0 and 6.1 have no exclusive ranges ("(id").
func TestStreamPagesOldServer(t *testing.T) {
	ids := []string{"5-1", "5-0", "4-3"}
	c := fakeServer(t, "6.0.20", func(args []string) string {
		switch strings.ToLower(args[0]) {
		case "type":
			return "+stream\r\n"
		case "pttl":
			return ":-1\r\n"
		case "memory", "xlen":
			return ":3\r\n"
		case "object":
			return bulk("stream")
		case "xrevrange":
			end := streamID{ms: ^uint64(0), seq: ^uint64(0)}
			if args[2] != "+" {
				a, b, _ := strings.Cut(args[2], "-")
				ms, err1 := strconv.ParseUint(a, 10, 64)
				seq, err2 := strconv.ParseUint(b, 10, 64)
				if err1 != nil || err2 != nil {
					return "-ERR Invalid stream ID specified as stream command argument\r\n"
				}
				end = streamID{ms: ms, seq: seq}
			}
			n, _ := strconv.Atoi(args[5])
			var out []string
			for _, id := range ids {
				if x, _ := parseStreamID(id); !x.after(end) && len(out) < n {
					out = append(out, list(bulk(id), list(bulk("f"), bulk("v"))))
				}
			}
			return list(out...)
		}
		return "-ERR unknown command\r\n"
	})
	kb := c.(db.KeyBrowser)
	var got []string
	for cursor, i := "", 0; i < 10; i++ {
		kc, err := kb.ReadKey(context.Background(), "db0", "s", "", cursor, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range kc.Rows {
			got = append(got, str(r[0]))
		}
		if cursor = kc.Cursor; cursor == "" {
			break
		}
	}
	if strings.Join(got, " ") != strings.Join(ids, " ") {
		t.Fatal(got)
	}
}

func TestClassifyDropIfExists(t *testing.T) {
	for _, s := range []string{"FT._DROPINDEXIFX i DD", "FT._DROPIFX i"} {
		if k := Language().Classify(s); k != db.StmtDestructive {
			t.Errorf("%s: %v", s, k)
		}
	}
}

// Rows copied as commands build the same key again.
func TestInsertTextTypes(t *testing.T) {
	c := &conn{lang: &language{server: map[string]bool{"hpttl": true, "json.get": true, "ts.range": true, "arscan": true, "vrange": true}}}
	cols := func(typ string) []db.Column {
		k, ok := c.keyType(typ)
		if !ok {
			t.Fatal(typ)
		}
		return k.Columns
	}
	ref := db.ObjectRef{Name: "k"}
	at := time.UnixMilli(1700000000123)
	for _, x := range []struct {
		cols []db.Column
		row  db.Row
		want string
	}{
		{cols("list"), db.Row{int64(4), "a b"}, "RPUSH k 'a b'"},
		{cols("array"), db.Row{int64(4), "x"}, "ARSET k 4 x"},
		{cols("stream"), db.Row{"5-1", `{"a": "1", "a": "2"}`}, "XADD k * a 1 a 2"},
		{cols("TSDB-TYPE"), db.Row{at, 1.5}, "TS.ADD k 1700000000123 1.5"},
		{cols("ReJSON-RL"), db.Row{`{"a":1}`}, `JSON.SET k $ '{"a":1}'`},
		{cols("hash"), db.Row{"f", "v", nil}, "HSET k f v"},
		{cols("zset"), db.Row{"m", 2.0}, "ZADD k 2 m"},
		{cols("set"), db.Row{"m"}, "SADD k m"},
		{cols("vectorset"), db.Row{"e", nil}, ""},
	} {
		if got := c.lang.InsertText(ref, x.cols, x.row); got != x.want {
			t.Errorf("got %q, want %q", got, x.want)
		}
	}
	// entries read in a console: the id is no field
	r := shape("xrange", []string{"XRANGE"}, []any{[]any{"5-1", []any{"id", "7", "a", "1"}}}, db.StmtRead)
	if got := c.lang.InsertText(ref, r.cols, r.rows[0]); got != "XADD k * id 7 a 1" {
		t.Error(got)
	}
	r = shape("xread", []string{"XREAD"}, []any{[]any{"s1", []any{[]any{"5-1", []any{"a", "1"}}}}}, db.StmtRead)
	if got := c.lang.InsertText(db.ObjectRef{}, r.cols, r.rows[0]); got != "XADD s1 * a 1" {
		t.Error(got)
	}
	// a key that isn't there must not be created empty
	r = shape("mget", []string{"MGET", "gone"}, []any{nil}, db.StmtRead)
	if got := c.lang.InsertText(db.ObjectRef{}, r.cols, r.rows[0]); !strings.HasPrefix(got, "#") {
		t.Error(got)
	}
}
