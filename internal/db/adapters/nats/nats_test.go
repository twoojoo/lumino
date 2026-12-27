package nats

import (
	"slices"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

func TestClassify(t *testing.T) {
	l := Language()
	for stmt, want := range map[string]db.StmtKind{
		"stream ls":      db.StmtRead,
		"nats stream ls": db.StmtRead,
		"str ls -a":      db.StmtRead,
		"stream info S":  db.StmtRead,
		"stream view S 10 --last --subject 'a.>'": db.StmtRead,
		"consumer info S C":                       db.StmtRead,
		"kv get B k":                              db.StmtRead,
		"sub a.b":                                 db.StmtRead,
		"pub a b":                                 db.StmtWrite,
		"request a b":                             db.StmtWrite,
		"consumer next S C":                       db.StmtWrite,
		"kv put B k v":                            db.StmtWrite,
		"kv del B k":                              db.StmtWrite,
		"kv del B":                                db.StmtDestructive,
		"kv rm B -f":                              db.StmtDestructive,
		"kv purge B k":                            db.StmtDestructive,
		"kv add B":                                db.StmtDDL,
		"stream add S --subjects a":               db.StmtDDL,
		"stream edit S --max-age 1h":              db.StmtDestructive, // old messages go away
		"stream edit S --config '{}'":             db.StmtDestructive,
		"stream edit S --description x":           db.StmtDDL,
		"kv edit B --history 1":                   db.StmtDestructive,
		"req $JS.API.STREAM.DELETE.S ''":          db.StmtDestructive,
		"pub $JS.hub.API.STREAM.PURGE.S ''":       db.StmtDestructive,
		"pub acc.STREAM.MSG.DELETE.S '{}'":        db.StmtDestructive,
		"req $SYS.REQ.SERVER.ABC.KICK '{}'":       db.StmtDestructive,
		"req $JS.API.STREAM.INFO.S ''":            db.StmtWrite,
		"pub a.x '' -H Nats-Rollup:all":           db.StmtDestructive,
		"pub a.x '' -H 'nats-rollup : sub'":       db.StmtDestructive,
		"consumer pause S C 1h":                   db.StmtDDL,
		"stream rm S":                             db.StmtDestructive,
		"STREAM RM S":                             db.StmtDestructive,
		"stream purge S":                          db.StmtDestructive,
		"stream rmm S 1":                          db.StmtDestructive,
		"consumer rm S C":                         db.StmtDestructive,
		"consumer reset S C":                      db.StmtDestructive,
		"object del O":                            db.StmtDestructive,
		"object del O x":                          db.StmtDestructive,
		"server request kick 1 n":                 db.StmtDestructive,
		"":                                        db.StmtRead,
		"# a comment":                             db.StmtRead,
		"stream seal S":                           db.StmtWrite, // unknown: not sent
		"nosuch":                                  db.StmtWrite,
		"stream ls --nosuch":                      db.StmtWrite,
		"stream purge S --nosuch":                 db.StmtDestructive,
		"stream info":                             db.StmtWrite,
		"stream info S extra":                     db.StmtWrite,
		`kv get "a`:                               db.StmtWrite,
		"nats":                                    db.StmtWrite,
		"kv get B k --revision 1 --revision 2 --": db.StmtRead,
		"stream info S\nstream rm S":              db.StmtWrite, // too many arguments
	} {
		if got := l.Classify(stmt); got != want {
			t.Errorf("%q: %v, want %v", stmt, got, want)
		}
	}
	for _, s := range []string{"nosuch", "stream seal S", "stream ls --nosuch", "stream info", "kv get B k --revision", "stream purge S --keep"} {
		a, _ := argValues(s)
		if _, err := parse(a); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, c := range commands { // the table is consistent
		if c.run == nil || c.help == "" {
			t.Errorf("%s: incomplete", c.path)
		}
		for _, f := range c.flags {
			if f.name == "" {
				t.Errorf("%s: a flag without a name", c.path)
			}
		}
	}
}

func TestParse(t *testing.T) {
	a, err := parse([]string{"pub", "a", "-H", "k:v", "--header=x:y z", "--", "-body"})
	if err != nil || !slices.Equal(a.args, []string{"a", "-body"}) || !slices.Equal(a.flags["header"], []string{"k:v", "x:y z"}) {
		t.Fatalf("%+v %v", a, err)
	}
	h, err := a.headers()
	if err != nil || h.Get("x") != "y z" {
		t.Fatal(h, err)
	}
	a, err = parse([]string{"stream", "edit", "S", "--no-allow-direct", "--deny-purge", "--max-msgs", "-1"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := a.settings(db.ConfigLog)
	if err != nil || m["allow_direct"] != false || m["deny_purge"] != true || m["max_msgs"] != int64(-1) {
		t.Fatalf("%v %v", m, err)
	}
	if a, err = parse([]string{"stream", "ls", "--no-all"}); err != nil || a.has("all") {
		t.Fatal(a, err)
	}
}

func TestParseURL(t *testing.T) {
	d := Driver{}
	for u, want := range map[string]db.Config{
		"nats://h":                        {Host: "h"},
		"nats://u:p%40@h:4333":            {Host: "h", Port: 4333, User: "u", Password: "p@"},
		"nats://tok@h":                    {Host: "h", Password: "tok", Params: map[string]string{"auth": "token"}},
		"tls://h:1":                       {Host: "h", Port: 1, TLS: db.TLSConfig{Mode: "verify-full"}},
		"nats://u:p@a:1,nats://b:2/, c:3": {Host: "a:1,b:2,c:3", User: "u", Password: "p"},
		"nats://[::1]:4222":               {Host: "::1", Port: 4222},
		"nats://h?domain=hub&auth=nkey":   {Host: "h", Params: map[string]string{"auth": "nkey", "domain": "hub"}},
	} {
		c, ok, err := d.ParseURL(u)
		if !ok || err != nil || c.Host != want.Host || c.Port != want.Port || c.User != want.User || c.Password != want.Password || c.TLS.Mode != want.TLS.Mode {
			t.Errorf("%s: %+v %v %v", u, c, ok, err)
		}
		for k, v := range want.Params {
			if c.Param(k) != v {
				t.Errorf("%s: %s=%q", u, k, c.Param(k))
			}
		}
	}
	if _, ok, _ := d.ParseURL("redis://h"); ok {
		t.Error("redis URL accepted")
	}
	for _, u := range []string{"nats://h?monitorURL=http://admin:s3cret@h:8222", "nats://h?monitorURL=admin:s3cret@h:8222", "nats://h?monitorURL=http://admin:s3cret@h:82x"} {
		if _, ok, err := d.ParseURL(u); !ok || err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", u, err)
		}
	}
	if st, _ := (&conn{}).KeyStatements(db.KeyEdit{DB: "b", Key: "-k", Delete: true}); len(st) != 1 || Language().Classify(st[0]) != db.StmtWrite || st[0] != "kv del -- b -k" {
		t.Error(st)
	}
	if s := (&conn{}).ReadStatement("b", "-k", ""); Language().Classify(s) != db.StmtRead {
		t.Error(s)
	}
	if _, ok, err := d.ParseURL("nats://a,ws://b"); !ok || err == nil {
		t.Error("websocket accepted")
	}
	got := servers(&db.Config{Host: "a, b:5, [::1]", Port: 9})
	if strings.Join(got, " ") != "nats://a:9 nats://b:5 nats://[::1]:9" {
		t.Error(got)
	}
}

func TestCredentials(t *testing.T) {
	const jwt, seed = "eyJ0eXAiOiJKV1QifQ.eyJqdGkiOiJ4In0.c2ln", "SUACSSL3UAHUDXKFSNVUZRF5UHPMWZ6BFDTJ7M6USDXIEDNPPQYYYCU3VY"
	file := "-----BEGIN NATS USER JWT-----\n" + jwt + "\n------END NATS USER JWT------\n\n-----BEGIN USER NKEY SEED-----\n" + seed + "\n------END USER NKEY SEED------\n"
	for _, c := range []struct {
		cfg     db.Config
		n       int
		missing bool
		bad     bool
	}{
		{cfg: db.Config{}, n: 0},
		{cfg: db.Config{User: "a"}, n: 1},
		{cfg: db.Config{Params: map[string]string{"auth": "token"}}, missing: true, bad: true},
		{cfg: db.Config{Params: map[string]string{"auth": "nkey"}}, missing: true, bad: true},
		{cfg: db.Config{Params: map[string]string{"auth": "creds"}}, missing: true, bad: true},
		{cfg: db.Config{Password: seed, Params: map[string]string{"auth": "nkey"}}, n: 1},
		{cfg: db.Config{Password: "SUAxx", Params: map[string]string{"auth": "nkey"}}, bad: true},
		{cfg: db.Config{Password: file, Params: map[string]string{"auth": "creds"}}, n: 1},
		{cfg: db.Config{Password: strings.ReplaceAll(file, "\n", " "), Params: map[string]string{"auth": "creds"}}, n: 1},
		{cfg: db.Config{Password: jwt, Params: map[string]string{"auth": "creds"}}, bad: true},
		{cfg: db.Config{Params: map[string]string{"auth": "creds", "credsFile": "/nonexistent"}}, bad: true},
	} {
		o, err := credentials(&c.cfg)
		if (err != nil) != c.bad || len(o) != c.n || err != nil && strings.Contains(err.Error(), "SUA") {
			t.Errorf("%+v: %d %v", c.cfg.Params, len(o), err)
		}
		if c.missing != (err != nil && db.AsError(err).Err == db.ErrPasswordRequired) {
			t.Errorf("%+v: %v", c.cfg.Params, err)
		}
	}
}

func TestSubjects(t *testing.T) {
	for _, c := range []struct {
		p, s string
		ok   bool
	}{{"a.*", "a.b", true}, {"a.*", "a.b.c", false}, {"a.>", "a.b.c", true}, {"a.>", "a", false}, {">", "a", true}, {"a", "a", true}, {"*.b", "a.b", true}, {"a.b", "a", false}} {
		if matches(c.p, c.s) != c.ok {
			t.Errorf("matches %s %s", c.p, c.s)
		}
	}
	for _, c := range []struct {
		a, b string
		ok   bool
	}{{">", "a.*", true}, {"a.*", "a.>", false}, {"a.>", "a.*", true}, {"a.*", "a.b", true}, {"a.b", "a.*", false}, {"a.>", ">", false}} {
		if covers(c.a, c.b) != c.ok {
			t.Errorf("covers %s %s", c.a, c.b)
		}
	}
}

func TestKeyFilter(t *testing.T) {
	keys := []string{"user.1.name", "user.12.name", "Order.7", "a"}
	for p, want := range map[string]string{"": ">|4", "user.*.name": "user.*.name|2", "user.>": "user.>|2", "user.1*": "user.>|2", "order": ">|1", "*.7": "*.7|1", "u*r.1.name": ">|1", "1.": ">|1"} {
		f, m := keyFilter(p)
		n := 0
		for _, k := range keys {
			if matches(f, k) && (m == nil || m(k)) {
				n++
			}
		}
		if got := f + "|" + string(rune('0'+n)); got != want {
			t.Errorf("%q: %s, want %s", p, got, want)
		}
	}
}

func TestConfig(t *testing.T) {
	m, err := readConfig(`{"max_age": "7d", "duplicate_window": "2m30s", "backoff": ["1s", "5s"], "consumer_limits": {"inactive_threshold": "1h"}, "metadata": {"ttl": "x"}, "first_seq": 9007199254740993}`)
	if err != nil {
		t.Fatal(err)
	}
	b := marshal(m)
	for _, w := range []string{`"max_age":604800000000000`, `"duplicate_window":150000000000`, `[1000000000,5000000000]`, `"inactive_threshold":3600000000000`, `"ttl":"x"`, "9007199254740993"} {
		if !strings.Contains(b, w) {
			t.Errorf("%s misses %s", b, w)
		}
	}
	s, err := showConfig(m)
	if err != nil || !strings.Contains(s, `"max_age": "7d"`) || !strings.Contains(s, `"2m30s"`) || !strings.Contains(s, "9007199254740993") {
		t.Fatal(s, err)
	}
	if again, err := readConfig(s); err != nil || marshal(again) != b {
		t.Fatalf("%s\n%s\n%v", marshal(again), b, err)
	}
	for _, bad := range []string{"", "[]", "null", "{} {}", `{"max_age": "soon"}`} {
		if _, err := readConfig(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, bad := range []string{`{"history": 65}`, `{"nosuch": 1}`, `{"bucket": "other"}`} {
		in, _ := readConfig(bad)
		if _, err := streamOf(db.ConfigKeys, "b", in, nil); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	// what is not known of the stream stays as it is
	in, _ := readConfig(`{"history": 3}`)
	out, err := streamOf(db.ConfigKeys, "b", in, config{"name": "KV_b", "future_setting": true, "max_msgs_per_subject": 1})
	if err != nil || out["future_setting"] != true || marshal(out["max_msgs_per_subject"]) != "3" {
		t.Fatal(out, err)
	}
}

// a republished message has headers with the names of the server's.
func TestDirectHeaders(t *testing.T) {
	m, err := fromDirect(&natsgo.Msg{Data: []byte("x"), Header: natsgo.Header{"Nats-Stream": {"ORIGIN", "S"}, "Nats-Subject": {"old", "new"}, "Nats-Sequence": {"9", "12"},
		"Nats-Time-Stamp": {"2020-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}, "Nats-Last-Sequence": {"5"}, "K": {"v"}}})
	if err != nil || m.Seq != 12 || m.Subject != "new" || m.Time.Year() != 2026 {
		t.Fatalf("%+v %v", m, err)
	}
	if h := m.Header; h.Get("Nats-Stream") != "ORIGIN" || h.Get("Nats-Last-Sequence") != "5" || h.Get("K") != "v" || len(h["Nats-Sequence"]) != 1 {
		t.Fatal(h)
	}
}

func TestPlaces(t *testing.T) {
	if p, err := parsePlace("12", false); err != nil || p.seq != 12 {
		t.Fatal(p, err)
	}
	if p, err := parsePlace("2h", false); err != nil || time.Since(p.at) < 119*time.Minute {
		t.Fatal(p, err)
	}
	if p, err := parsePlace("2026-01-31", true); err != nil || p.at.Day() != 31 || p.at.Hour() != 23 {
		t.Fatal(p, err)
	}
	for _, bad := range []string{"", "x", "-1"} {
		if _, err := parsePlace(bad, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for d, w := range map[time.Duration]string{0: "0s", time.Hour: "1h", 48 * time.Hour: "2d", 90 * time.Minute: "1h30m", 1500 * time.Millisecond: "1.5s", 10 * time.Minute: "10m", 10 * time.Second: "10s"} {
		if got := duration(d); got != w {
			t.Errorf("%v: %s", d, got)
		}
		if n, err := toNanos(w); err != nil || marshal(n) != marshal(int64(d)) {
			t.Errorf("%s: %v %v", w, n, err)
		}
	}
}

func TestCompleteOffline(t *testing.T) {
	l := &language{}
	labels := func(s string) string {
		items, _ := l.CompleteArg(t.Context(), "", s, len(s))
		var out []string
		for _, i := range items {
			out = append(out, i.Label)
		}
		return strings.Join(out, " ")
	}
	for s, want := range map[string]string{"": "stream", "stream ": "purge", "nats kv ": "history", "server request ": "kick", "stream add S --retention ": "workqueue", "stream purge S --": "--keep"} {
		if got := labels(s); !strings.Contains(" "+got+" ", " "+want+" ") {
			t.Errorf("%q: %s", s, got)
		}
	}
	if got := labels("stream rm S "); strings.Contains(got, "--force") {
		t.Error(got)
	}
}
