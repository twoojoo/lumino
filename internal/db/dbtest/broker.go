package dbtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// BrokerTarget is a NATS server under test. The tests only touch objects
// whose names start with "t-".
type BrokerTarget struct {
	Name     string
	Config   db.Config
	Replicas int // of the objects created
	System   db.Config
}

// BrokerTargets returns the message brokers of scripts/dbs, by name.
func BrokerTargets() map[string]BrokerTarget {
	at := func(port int, user string) db.Config {
		return db.Config{Driver: "nats", Host: "127.0.0.1", Port: port, User: user, Password: user}
	}
	cert := func(f string) string { return devDir() + "/certs/" + f }
	file := func(f string) string {
		b, _ := os.ReadFile(devDir() + "/nats/" + f)
		return strings.TrimSpace(string(b))
	}
	tls := db.TLSConfig{Mode: "verify-full", CAFile: cert("ca.crt"), CertFile: cert("client.crt"), KeyFile: cert("client.key"), ServerName: "localhost"}
	secure := at(55412, "lumino")
	secure.TLS = tls
	secureSys := at(55412, "sys")
	secureSys.TLS = tls
	nkey := at(55412, "")
	nkey.TLS, nkey.Password, nkey.Params = tls, file("nkey.seed"), map[string]string{"auth": "nkey"}
	creds := at(55416, "")
	creds.TLS = db.TLSConfig{Mode: "verify-full", CAFile: cert("ca.crt"), ServerName: "localhost"}
	creds.Password, creds.Params = file("user.creds"), map[string]string{"auth": "creds", "tlsFirst": "true"}
	token := at(55417, "")
	token.Password, token.Params = "lumino-token", map[string]string{"auth": "token", "domain": "hub"}
	cluster := at(55413, "app")
	cluster.Host = "127.0.0.1:55413,127.0.0.1:55414,127.0.0.1:55415"
	return map[string]BrokerTarget{
		"nats":         {Name: "nats", Config: at(55410, "app"), System: at(55410, "sys"), Replicas: 1},
		"nats-secure":  {Name: "nats-secure", Config: secure, System: secureSys, Replicas: 1},
		"nats-nkey":    {Name: "nats-nkey", Config: nkey, Replicas: 1},
		"nats-creds":   {Name: "nats-creds", Config: creds, Replicas: 1},
		"nats-token":   {Name: "nats-token", Config: token, Replicas: 1},
		"nats-cluster": {Name: "nats-cluster", Config: cluster, System: func() db.Config { c := at(55413, "sys"); c.Host = cluster.Host; return c }(), Replicas: 3},
	}
}

// OpenBroker connects to a broker, skipping the test when it isn't running.
func OpenBroker(t *testing.T, cfg db.Config) db.Conn {
	t.Helper()
	if addr := fmt.Sprintf("127.0.0.1:%d", cfg.Port); !Reachable(addr) {
		t.Skipf("%s not reachable (scripts/dbs/dbs.sh up nats nats-secure nats-cluster)", addr)
	}
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// Eventually retries a check: replicas and counters lag behind.
func Eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// RunBroker checks an adapter of a message broker with streams, key-value
// buckets and object stores.
func RunBroker(t *testing.T, tg BrokerTarget) {
	conn := OpenBroker(t, tg.Config)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s := KeySession(t, conn, "")
	run := func(t *testing.T, script string) []db.Row { t.Helper(); return Cmd(t, s, script) }
	fails := func(t *testing.T, cmd, want string) {
		t.Helper()
		if _, _, err := Query(ctx, s, cmd); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v (want %q)", cmd, err, want)
		}
	}
	// what a test creates goes away with it
	fresh := func(t *testing.T, what, name, args string) {
		t.Helper()
		rm := map[string]string{"stream": "stream rm ", "kv": "kv del ", "object": "object del "}[what] + name
		_, _, _ = Query(ctx, s, rm)
		run(t, fmt.Sprintf("%s add %s --replicas %d %s", what, name, tg.Replicas, args))
		t.Cleanup(func() { _, _, _ = Query(context.Background(), s, rm) })
	}

	t.Run("version", func(t *testing.T) {
		if v := conn.ServerVersion(); !strings.HasPrefix(v, "NATS 2.") {
			t.Fatal(v)
		}
		if err := conn.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		if r := run(t, "rtt"); len(r) != 1 {
			t.Fatal(r)
		}
	})
	t.Run("streams", func(t *testing.T) { brokerStreams(t, ctx, conn, tg, run, fails, fresh) })
	t.Run("consumers", func(t *testing.T) { brokerConsumers(t, ctx, conn, run, fails, fresh) })
	t.Run("keys", func(t *testing.T) { brokerKeys(t, ctx, conn, run, fails, fresh) })
	t.Run("objects", func(t *testing.T) { brokerObjects(t, ctx, conn, run, fresh) })
	t.Run("live", func(t *testing.T) { brokerLive(t, ctx, conn, run, fails) })
	t.Run("no side effects", func(t *testing.T) { brokerQuiet(t, ctx, conn, run, fails, fresh) })
	t.Run("versions", func(t *testing.T) { brokerVersions(t, ctx, conn, run, fresh) })
	t.Run("config", func(t *testing.T) { brokerConfig(t, ctx, conn, tg, run, fresh) })
	t.Run("monitor", func(t *testing.T) { brokerMonitor(t, ctx, conn, tg) })
	t.Run("read-only", func(t *testing.T) {
		fresh(t, "stream", "t-ro", "--subjects t.ro")
		fresh(t, "kv", "t-ro", "")
		ro := KeySession(t, conn, "")
		if err := ro.SetReadOnly(ctx, true); err != nil {
			t.Fatal(err)
		}
		cfg := tg.Config
		cfg.ReadOnly = true
		c2 := OpenBroker(t, cfg)
		s2 := KeySession(t, c2, "")
		for _, c := range []string{"pub t.ro x", "request t.ro x", "stream purge t-ro", "stream rm t-ro", "stream add t-no --subjects t.no", "kv put t-ro a b", "kv del t-ro",
			"consumer add t-ro c", "consumer next t-ro c", "object add t-no", "server request kick 1 x"} {
			for _, x := range []db.Session{ro, s2} {
				if _, _, err := Query(ctx, x, c); err == nil || !strings.Contains(err.Error(), "read-only") {
					t.Fatalf("%s: %v", c, err)
				}
			}
		}
		kb, _ := db.As[db.KeyBrowser](c2)
		bs, _ := db.As[db.BlobStore](c2)
		if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "t-ro", Key: "a", Create: true, Ops: []db.KeyOp{{New: db.Row{"x"}}}}); err == nil {
			t.Fatal("a read-only connection wrote a key")
		}
		if _, err := kb.DeleteKeys(ctx, "t-ro", []string{"a"}, nil); err == nil {
			t.Fatal("a read-only connection deleted a key")
		}
		if err := bs.WriteBlob(ctx, "t-ro", db.Blob{Name: "x"}, strings.NewReader("x"), false, nil); err == nil {
			t.Fatal("a read-only connection stored an object")
		}
		if r := run(t, "stream view t-ro"); len(r) != 0 {
			t.Fatal(r)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		done := make(chan error, 1)
		x := KeySession(t, conn, "")
		go func() {
			_, _, err := Query(ctx, x, "sub t.silent --timeout 60s")
			done <- err
		}()
		time.Sleep(300 * time.Millisecond)
		x.Cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still running")
		}
		if _, _, err := Query(ctx, x, "rtt"); err != nil {
			t.Fatal(err)
		}
	})
}

type (
	runner  = func(*testing.T, string) []db.Row
	failer  = func(t *testing.T, cmd, want string)
	creator = func(t *testing.T, what, name, args string)
)

func ids2(l []db.Message) string {
	var out []string
	for _, m := range l {
		out = append(out, m.ID)
	}
	return strings.Join(out, " ")
}

func brokerStreams(t *testing.T, ctx context.Context, conn db.Conn, tg BrokerTarget, run runner, fails failer, fresh creator) {
	log, _ := db.As[db.MessageLog](conn)
	for _, direct := range []string{"--allow-direct", "--no-allow-direct"} {
		t.Run(strings.TrimLeft(direct, "-"), func(t *testing.T) {
			fresh(t, "stream", "t-log", "--subjects 't.log.>' "+direct)
			for i := range 30 {
				run(t, fmt.Sprintf(`pub t.log.%s 'n %d' -H "X-N: %d" --jetstream`, []string{"a", "b", "c"}[i%3], i+1, i+1))
			}
			run(t, `pub t.log.bin "\x00\xff" --jetstream`)
			run(t, "stream rmm t-log 4 5 6 28")
			get := func(q db.LogQuery) (string, bool) {
				t.Helper()
				l, more, err := log.ReadLog(ctx, "", "t-log", q)
				if err != nil {
					t.Fatal(err)
				}
				return ids2(l), more
			}
			for _, c := range []struct {
				q    db.LogQuery
				want string
				more bool
			}{
				{db.LogQuery{Limit: 3}, "31 30 29", true},
				{db.LogQuery{Limit: 5, Oldest: true}, "1 2 3 7 8", true},
				{db.LogQuery{Limit: 10, From: "2", To: "8", Oldest: true}, "2 3 7 8", false},
				{db.LogQuery{Limit: 10, From: "2", To: "8"}, "8 7 3 2", false},
				{db.LogQuery{Limit: 2, From: "2", To: "8"}, "8 7", true},
				{db.LogQuery{Limit: 3, Subject: "t.log.a"}, "25 22 19", true},
				{db.LogQuery{Limit: 20, Subject: "t.log.a"}, "25 22 19 16 13 10 7 1", false},
				{db.LogQuery{Limit: 3, Subject: "t.log.a", Oldest: true}, "1 7 10", true},
				{db.LogQuery{Limit: 3, Subject: "*.log.bin"}, "31", false},
				{db.LogQuery{Limit: 3, Subject: "other.>"}, "", false},
				{db.LogQuery{Limit: 3, From: "1h", Oldest: true}, "1 2 3", true},
				{db.LogQuery{Limit: 3, To: "1h"}, "", false},
				{db.LogQuery{Limit: 3, From: "100"}, "", false},
			} {
				if got, more := get(c.q); got != c.want || more != c.more {
					t.Errorf("%+v: %q %v, want %q %v", c.q, got, more, c.want, c.more)
				}
			}
			l, _, err := log.ReadLog(ctx, "", "t-log", db.LogQuery{Limit: 2})
			if err != nil {
				t.Fatal(err)
			}
			if b, ok := l[0].Payload.([]byte); !ok || string(b) != "\x00\xff" {
				t.Fatalf("binary: %#v", l[0].Payload)
			}
			if m := l[1]; m.Payload != "n 30" || m.Subject != "t.log.c" || len(m.Headers) != 1 || m.Headers[0] != [2]string{"X-N", "30"} || time.Since(m.Time) > time.Minute {
				t.Fatalf("message: %+v", m)
			}
			// a date between two messages
			at := l[1].Time.Add(time.Nanosecond).UTC().Format(time.RFC3339Nano)
			if got, _ := get(db.LogQuery{From: at}); got != "31" {
				t.Fatalf("from %s: %s", at, got)
			}
			if _, _, err := log.ReadLog(ctx, "", "t-log", db.LogQuery{From: "yesterday"}); err == nil {
				t.Fatal("position accepted")
			}
			if r := run(t, "stream view t-log 7 --id 2"); len(r) != 7 || r[0][0] != int64(2) || r[3][0] != int64(8) {
				t.Fatal(r)
			}
			if r := run(t, "stream get t-log --last-for t.log.a"); one2(r, 3) != "n 25" {
				t.Fatal(r)
			}
			fails(t, "stream get t-log 5", "no such message")
			if r := run(t, "stream subjects t-log"); len(r) != 4 {
				t.Fatal(r)
			}
		})
	}
	t.Run("work queue", func(t *testing.T) { // reading takes nothing
		fresh(t, "stream", "t-wq", "--subjects t.wq --retention workqueue")
		run(t, "consumer add t-wq worker\npub t.wq a --jetstream\npub t.wq b --jetstream")
		if r := run(t, "stream view t-wq"); len(r) != 2 {
			t.Fatal(r)
		}
		if l, _, err := log.ReadLog(ctx, "", "t-wq", db.LogQuery{}); err != nil || len(l) != 2 {
			t.Fatal(l, err)
		}
		cs, err := log.LogConsumers(ctx, "", "t-wq")
		if err != nil || len(cs) != 1 || cs[0].Lag != 2 || cs[0].Pending != 0 || cs[0].Position != "0" {
			t.Fatalf("%+v %v", cs, err)
		}
		if r := run(t, "consumer next t-wq worker"); one2(r, 3) != "a" {
			t.Fatal(r)
		}
		Eventually(t, "the acknowledged message leaves the queue", func() bool { return len(run(t, "stream view t-wq")) == 1 })
	})
	t.Run("follow", func(t *testing.T) {
		fresh(t, "stream", "t-follow", "--subjects 't.f.>'")
		run(t, "pub t.f.a before --jetstream")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ready := make(chan struct{})
		got := make(chan db.Message, 1000)
		done := make(chan error, 1)
		f, _ := db.As[db.SubjectFollower](conn)
		go func() {
			done <- f.FollowSubject(ctx, "", "t-follow", "t.f.a", func() { close(ready) }, func(m db.Message) { got <- m })
		}()
		<-ready
		for i := range 20 {
			run(t, fmt.Sprintf("pub t.f.a %d --jetstream\npub t.f.b no --jetstream", i))
		}
		for i := range 20 {
			if m := waitMsg(t, got); m.Payload != strconv.Itoa(i) {
				t.Fatalf("%d: %+v", i, m)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	// the new stream is already past the last message read: the first ones
	// are read too, each once
	t.Run("follow a stream created again", func(t *testing.T) {
		fresh(t, "stream", "t-again", "--subjects 't.again.>'")
		run(t, "pub t.again.a old --jetstream\npub t.again.a old --jetstream")
		fctx, stop := context.WithCancel(ctx)
		defer stop()
		ready := make(chan struct{})
		got := make(chan db.Message, 1000)
		go func() {
			_ = log.FollowLog(fctx, "", "t-again", func() { close(ready) }, func(m db.Message) { got <- m })
		}()
		<-ready
		fresh(t, "stream", "t-again", "--subjects 't.again.>'")
		for i := range 6 {
			run(t, fmt.Sprintf("pub t.again.a %d --jetstream", i))
		}
		seen := map[string]int{}
		for range 6 {
			seen[str2(waitMsg(t, got).Payload)]++
		}
		if len(seen) != 6 {
			t.Fatal(seen)
		}
		run(t, "pub t.again.a last --jetstream")
		if m := waitMsg(t, got); str2(m.Payload) != "last" {
			t.Fatalf("%+v", m)
		}
	})
	t.Run("statements", func(t *testing.T) {
		fresh(t, "stream", "t-st", "--subjects 't.st.>'")
		pub, _ := db.As[db.MessagePublisher](conn)
		for _, p := range []any{"plain", "-dash 'quoted'\nlines", []byte{0, 1, 0xfe}, ""} {
			st, err := pub.MessageStatement(db.Message{Subject: "t.st.a", Payload: p, Headers: [][2]string{{"K", "v: 1"}, {"K", "w"}}}, true)
			if err != nil {
				t.Fatal(err)
			}
			run(t, st)
			l, _, err := log.ReadLog(ctx, "", "t-st", db.LogQuery{Limit: 1})
			if err != nil || db.FormatValue(l[0].Payload, db.KindText) != db.FormatValue(p, db.KindText) || !slices.Equal(l[0].Headers, [][2]string{{"K", "v: 1"}, {"K", "w"}}) {
				t.Fatalf("%s: %+v %v", st, l, err)
			}
		}
		for _, bad := range []db.Message{{Subject: "a b"}, {Subject: "a.*"}, {Subject: ""}, {Subject: "a", Headers: [][2]string{{"a b", "x"}}}, {Subject: "a", Headers: [][2]string{{"a", "x\r\nB: y"}}}} {
			if st, err := pub.MessageStatement(bad, false); err == nil {
				t.Errorf("accepted: %s", st)
			}
		}
		for _, c := range []struct {
			op   string
			args []string
			left string
		}{
			{"delete", []string{"1"}, "4 3 2"}, {"purge", []string{"", "3", ""}, "4 3"}, {"purge", []string{"t.st.b", "", ""}, "4 3"}, {"trim", []string{"1"}, "4"},
			{"purge", []string{"t.st.a", "", ""}, ""},
		} {
			st, err := log.LogStatement(c.op, "t-st", c.args...)
			if err != nil {
				t.Fatal(err)
			}
			if k := conn.Language().Classify(st); k != db.StmtDestructive {
				t.Errorf("%s is %s", st, k)
			}
			run(t, st)
			l, _, err := log.ReadLog(ctx, "", "t-st", db.LogQuery{})
			if err != nil || ids2(l) != c.left {
				t.Fatalf("%s: %s %v", st, ids2(l), err)
			}
		}
		fails(t, "pub t.nobody.stores x --jetstream", "no stream")
		fails(t, "stream purge t-st --keep 0", "positive")
		fails(t, "stream add t-st --subjects t.other", "already exists")
	})
}

func one2(rows []db.Row, i int) string {
	if len(rows) != 1 || len(rows[0]) <= i {
		return fmt.Sprintf("%d rows", len(rows))
	}
	return db.FormatValue(rows[0][i], db.KindText)
}

func brokerConsumers(t *testing.T, ctx context.Context, conn db.Conn, run runner, fails failer, fresh creator) {
	log, _ := db.As[db.MessageLog](conn)
	fresh(t, "stream", "t-con", "--subjects 't.con.>'")
	for i := range 10 {
		run(t, fmt.Sprintf("pub t.con.%s %d --jetstream", []string{"a", "b"}[i%2], i+1))
	}
	st := func(op string, args ...string) {
		t.Helper()
		s, err := log.LogStatement(op, "t-con", args...)
		if err != nil {
			t.Fatal(err)
		}
		run(t, s)
	}
	get := func(name string) db.LogConsumer {
		t.Helper()
		l, err := log.LogConsumers(ctx, "", "t-con")
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(l, func(c db.LogConsumer) bool { return c.Name == name })
		if i < 0 {
			t.Fatalf("no consumer %s in %+v", name, l)
		}
		return l[i]
	}
	st("createConsumer", "all", "all")
	st("createConsumer", "from", "6")
	st("createConsumer", "new", "new")
	run(t, "consumer add t-con some --filter t.con.a --ack explicit --wait 1s")
	if a, f, n, s := get("all"), get("from"), get("new"), get("some"); a.Lag != 10 || f.Lag != 5 || n.Lag != 0 || s.Lag != 5 || !strings.Contains(s.State, "t.con.a") {
		t.Fatalf("%+v %+v %+v %+v", a, f, n, s)
	}
	if r := run(t, "consumer next t-con some --count 2 --no-ack"); len(r) != 2 || r[1][3] != "3" {
		t.Fatal(r)
	}
	if c := get("some"); c.Pending != 2 || c.Lag != 3 || c.Position != "3" {
		t.Fatalf("%+v", c)
	}
	time.Sleep(1200 * time.Millisecond)
	if r := run(t, "consumer next t-con some"); len(r) != 1 || r[0][3] != "1" || r[0][5] != int64(2) {
		t.Fatal(r)
	}
	st("pauseConsumer", "all", "1h")
	if c := get("all"); !strings.Contains(c.State, "paused") {
		t.Fatalf("%+v", c)
	}
	st("resumeConsumer", "all")
	if c := get("all"); strings.Contains(c.State, "paused") {
		t.Fatalf("%+v", c)
	}
	if r := run(t, "consumer next t-con all --count 4"); len(r) != 4 {
		t.Fatal(r)
	}
	st("setPosition", "all", "2")
	if r := run(t, "consumer next t-con all"); one2(r, 3) == "5" {
		t.Fatalf("not moved: %v", r)
	}
	run(t, "consumer edit t-con all --description changed --max-deliver 7")
	if r := run(t, "consumer info t-con all"); !strings.Contains(fmt.Sprint(r), "changed") {
		t.Fatal(r)
	}
	st("deleteConsumer", "all")
	fails(t, "consumer info t-con all", "consumer not found")
	fails(t, "consumer add t-con some", "already exists")
	if _, err := log.LogPending(ctx, "", "t-con", "some", 10); err == nil {
		t.Fatal("pending messages listed")
	}
	fails(t, "consumer next t-con nobody", "consumer not found")
}

func brokerKeys(t *testing.T, ctx context.Context, conn db.Conn, run runner, fails failer, fresh creator) {
	kb, _ := db.As[db.KeyBrowser](conn)
	hist, _ := db.As[db.KeyHistorian](conn)
	pur, _ := db.As[db.KeyPurger](conn)
	desc, _ := db.As[db.KeySpaceDescriber](conn)
	fresh(t, "kv", "t-kv", `--history 5 --config '{"allow_atomic": true, "limit_marker_ttl": "1s"}'`)
	fresh(t, "kv", "t-plain", "")
	read := func(t *testing.T, bucket, key string) (any, *db.KeyContent) {
		t.Helper()
		kc, err := kb.ReadKey(ctx, bucket, key, "", "", 1)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		return kc.Rows[0][0], kc
	}
	edit := func(e db.KeyEdit) error {
		if e.DB == "" {
			e.DB = "t-kv"
		}
		if st, err := kb.KeyStatements(e); err != nil || len(st) == 0 {
			return fmt.Errorf("statements: %w", err)
		}
		return kb.ApplyKeyEdit(ctx, e)
	}
	op := func(old, now any) []db.KeyOp {
		if old == nil {
			return []db.KeyOp{{New: db.Row{now}}}
		}
		return []db.KeyOp{{Old: db.Row{old}, New: db.Row{now}}}
	}
	ttl := func(d time.Duration) *time.Duration { return &d }

	t.Run("edit", func(t *testing.T) {
		if err := edit(db.KeyEdit{Key: "a.1", Create: true, Ops: op(nil, "one")}); err != nil {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Create: true, Ops: op(nil, "again")}); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Ops: op("one", "two")}); err != nil {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Ops: op("one", "three")}); !errors.Is(err, db.ErrKeyConflict) {
			t.Fatalf("conflict: %v", err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Ops: op("two", []byte{0, 0xff})}); err != nil {
			t.Fatal(err)
		}
		if v, _ := read(t, "t-kv", "a.1"); !bytes.Equal(v.([]byte), []byte{0, 0xff}) {
			t.Fatalf("%#v", v)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Delete: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := kb.ReadKey(ctx, "t-kv", "a.1", "", "", 1); !errors.Is(err, db.ErrKeyNotFound) {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Ops: op([]byte{0, 0xff}, "x")}); !errors.Is(err, db.ErrKeyNotFound) {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "a.1", Create: true, Ops: op(nil, "back")}); err != nil {
			t.Fatalf("over a deletion: %v", err)
		}
		h, err := hist.KeyHistory(ctx, "t-kv", "a.1")
		if err != nil || len(h) != 5 || h[0].Value != "back" || h[1].Op != "delete" || h[1].Value != nil || h[4].Value != "one" {
			t.Fatalf("%+v %v", h, err)
		}
		if n, err := pur.PurgeKeys(ctx, "t-kv", []string{"a.1"}, nil); n != 1 || err != nil {
			t.Fatal(n, err)
		}
		if h, _ := hist.KeyHistory(ctx, "t-kv", "a.1"); len(h) != 1 || h[0].Op != "purge" {
			t.Fatalf("%+v", h)
		}
		for _, k := range []string{"", "a b", "a.*", ".a", "a.", "a..b", "a>"} {
			if err := edit(db.KeyEdit{Key: k, Create: true, Ops: op(nil, "x")}); err == nil {
				t.Errorf("key %q accepted", k)
			}
		}
	})
	t.Run("racing writers", func(t *testing.T) { // one of them wins
		run(t, "kv put t-kv race 0")
		var wg sync.WaitGroup
		var mx sync.Mutex
		won := 0
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "t-kv", Key: "race", Ops: op("0", fmt.Sprintf("w%d", i))})
				mx.Lock()
				defer mx.Unlock()
				if err == nil {
					won++
				} else if !errors.Is(err, db.ErrKeyConflict) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if won != 1 {
			t.Fatalf("%d writers won", won)
		}
	})
	t.Run("rename", func(t *testing.T) {
		run(t, "kv put t-kv old v\nkv put t-kv taken x")
		if err := edit(db.KeyEdit{Key: "old", Rename: "taken"}); err == nil {
			t.Fatal("overwrote a key")
		}
		if err := edit(db.KeyEdit{Key: "old", Rename: "new"}); err != nil {
			t.Fatal(err)
		}
		if v, _ := read(t, "t-kv", "new"); v != "v" {
			t.Fatal(v)
		}
		if _, err := kb.ReadKey(ctx, "t-kv", "old", "", "", 1); !errors.Is(err, db.ErrKeyNotFound) {
			t.Fatal(err)
		}
		if err := edit(db.KeyEdit{Key: "new", Rename: "old"}); err != nil {
			t.Fatalf("over a deletion: %v", err)
		}
		run(t, "kv put t-plain old v")
		if err := edit(db.KeyEdit{DB: "t-plain", Key: "old", Rename: "new"}); err == nil || !strings.Contains(err.Error(), "nothing was written") {
			t.Fatal(err)
		}
		if tr, err := desc.KeySpaceTraits(ctx, "t-plain"); err != nil || tr.NoRename == "" || tr.NoTTL == "" {
			t.Fatalf("%+v %v", tr, err)
		}
		if tr, err := desc.KeySpaceTraits(ctx, "t-kv"); err != nil || tr.NoRename != "" || tr.NoTTL != "" {
			t.Fatalf("%+v %v", tr, err)
		}
	})
	t.Run("expiration", func(t *testing.T) {
		fresh(t, "kv", "t-ttl", "--marker-ttl 1s")
		if err := edit(db.KeyEdit{DB: "t-ttl", Key: "ttl", Create: true, Ops: op(nil, "x"), TTL: ttl(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		left := func(lo, hi time.Duration) {
			t.Helper()
			if _, kc := read(t, "t-ttl", "ttl"); kc.Info.TTL < lo || kc.Info.TTL > hi {
				t.Fatalf("ttl %v", kc.Info.TTL)
			}
		}
		left(59*time.Minute, time.Hour)
		if err := edit(db.KeyEdit{DB: "t-ttl", Key: "ttl", Ops: op("x", "y")}); err != nil {
			t.Fatal(err)
		}
		left(59*time.Minute, time.Hour) // kept
		if err := edit(db.KeyEdit{DB: "t-ttl", Key: "ttl", TTL: ttl(2 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		left(119*time.Minute, 2*time.Hour)
		if err := edit(db.KeyEdit{DB: "t-ttl", Key: "ttl", TTL: ttl(db.NoTTL)}); err != nil {
			t.Fatal(err)
		}
		if v, kc := read(t, "t-ttl", "ttl"); kc.Info.TTL != db.NoTTL || v != "y" {
			t.Fatal(kc.Info, v)
		}
		if err := edit(db.KeyEdit{DB: "t-ttl", Key: "ttl", TTL: ttl(time.Second)}); err != nil {
			t.Fatal(err)
		}
		Eventually(t, "the key expires", func() bool {
			_, err := kb.ReadKey(ctx, "t-ttl", "ttl", "", "", 1)
			return errors.Is(err, db.ErrKeyNotFound)
		})
		if err := edit(db.KeyEdit{DB: "t-plain", Key: "ttl", Create: true, Ops: op(nil, "x"), TTL: ttl(time.Hour)}); err == nil {
			t.Fatal("expiration accepted")
		}
		// with a history, the value before would come back
		run(t, "kv put t-kv hist one")
		if err := edit(db.KeyEdit{Key: "hist", TTL: ttl(time.Minute)}); err == nil || !strings.Contains(err.Error(), "shows the previous value again") {
			t.Fatal(err)
		}
		fails(t, "kv put t-kv hist two --ttl 1m", "shows the previous value again")
		run(t, "kv purge t-kv hist\nkv create t-kv hist one --ttl 1h\nkv put t-kv hist two --ttl 1h")
		if err := edit(db.KeyEdit{Key: "hist", Ops: op("two", "three")}); err != nil {
			t.Fatal(err)
		}
		if _, kc := read(t, "t-kv", "hist"); kc.Info.TTL < 59*time.Minute {
			t.Fatal(kc.Info.TTL)
		}
	})
	t.Run("scan", func(t *testing.T) {
		fresh(t, "kv", "t-scan", "--history 2")
		var script strings.Builder
		for i := range 250 {
			fmt.Fprintf(&script, "kv put t-scan user.%d.name n%d\n", i, i)
		}
		script.WriteString("kv put t-scan user.1.name again\nkv put t-scan Order.7 x\nkv put t-scan top y\nkv del t-scan user.3.name\n")
		run(t, script.String())
		for _, c := range []struct {
			p string
			n int
		}{{"", 251}, {"user.*.name", 249}, {"user.>", 249}, {"order", 1}, {"user.1*", 111}, {"*.7", 1}, {"nothing", 0}, {"user.1.name", 1}, {kb.PrefixPattern("user.12."), 1}} {
			for _, page := range []int{7, 1000} {
				if page == 7 && c.n > 250 {
					page = 60
				}
				if got := scanAll(t, kb, "t-scan", db.KeyQuery{Pattern: c.p}, page); len(got) != c.n {
					t.Errorf("%q by %d: %d keys, want %d", c.p, page, len(got), c.n)
				}
			}
		}
		if k := scanAll(t, kb, "t-scan", db.KeyQuery{Pattern: "user.1.name"}, 10)["user.1.name"]; k.Size != 5 || k.TTL != db.NoTTL {
			t.Fatalf("%+v", k)
		}
		sp, _ := db.As[db.SpaceAnalyzer](conn)
		rep, err := sp.AnalyzeSpace(ctx, "t-scan", 100000, nil)
		if err != nil || rep.Sampled != 251 || rep.Groups[0].Prefix != "user.*.*" {
			t.Fatalf("%+v %v", rep, err)
		}
		// the listings leave nothing behind
		if r := run(t, "consumer ls KV_t-scan"); len(r) != 0 {
			t.Fatal(r)
		}
		if n, err := kb.DeleteKeys(ctx, "t-scan", []string{"user.4.name", "user.5.name"}, nil); n != 2 || err != nil {
			t.Fatal(n, err)
		}
		if got := scanAll(t, kb, "t-scan", db.KeyQuery{}, 1000); len(got) != 249 {
			t.Fatal(len(got))
		}
	})
	t.Run("console", func(t *testing.T) {
		run(t, "kv create t-plain c 1")
		fails(t, "kv create t-plain c 2", "already exists")
		rev := one2(run(t, "kv get t-plain c"), 2)
		run(t, "kv update t-plain c 2 "+rev)
		fails(t, "kv update t-plain c 3 "+rev, "changed by another client")
		if r := run(t, "kv get t-plain c"); one2(r, 1) != "2" {
			t.Fatal(r)
		}
		run(t, "kv del t-plain c")
		fails(t, "kv get t-plain c", "no key")
		fails(t, "kv get t-nothing c", "no bucket")
		run(t, "kv put t-kv h 1\nkv put t-kv h 2")
		if r := run(t, "kv history t-kv h"); len(r) != 2 {
			t.Fatal(r)
		}
	})
}

func brokerObjects(t *testing.T, ctx context.Context, conn db.Conn, run runner, fresh creator) {
	bs, _ := db.As[db.BlobStore](conn)
	fresh(t, "object", "t-obj", "")
	big := make([]byte, 5<<20+17)
	_, _ = rand.Read(big)
	put := func(name string, data []byte, replace bool) error {
		return bs.WriteBlob(ctx, "t-obj", db.Blob{Name: name, Description: "d", Headers: [][2]string{{"Content-Type", "x/y"}}, Metadata: [][2]string{{"m", "1"}}}, bytes.NewReader(data), replace, nil)
	}
	get := func(name string) ([]byte, error) {
		var b bytes.Buffer
		err := bs.ReadBlob(ctx, "t-obj", name, &b, nil)
		return b.Bytes(), err
	}
	list := func() map[string]db.Blob {
		t.Helper()
		out := map[string]db.Blob{}
		if err := bs.ListBlobs(ctx, "t-obj", func(l []db.Blob) error {
			for _, b := range l {
				out[b.Name] = b
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, data := range map[string][]byte{"big file/è.bin": big, "empty": nil, "small": []byte("hello")} {
		if err := put(name, data, false); err != nil {
			t.Fatal(err)
		}
		if got, err := get(name); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %d bytes %v", name, len(got), err)
		}
	}
	if err := put("small", []byte("x"), false); !errors.Is(err, db.ErrBlobExists) {
		t.Fatal(err)
	}
	if err := put("small", []byte("replaced"), true); err != nil {
		t.Fatal(err)
	}
	if got, err := get("small"); err != nil || string(got) != "replaced" {
		t.Fatalf("%q %v", got, err)
	}
	l := list()
	if b := l["small"]; len(l) != 3 || b.Size != 8 || b.Description != "d" || len(b.Headers) != 1 || len(b.Metadata) != 1 || b.Digest == "" {
		t.Fatalf("%+v", l)
	}
	size := func() string { return one2(run(t, "stream info OBJ_t-obj")[1:2], 1) }
	before := size()
	// an upload that fails leaves nothing
	bad := io.MultiReader(bytes.NewReader(big), errReader{})
	if err := bs.WriteBlob(ctx, "t-obj", db.Blob{Name: "broken"}, bad, false, nil); err == nil {
		t.Fatal("stored half an object")
	}
	cctx, cancel := context.WithCancel(ctx)
	if err := bs.WriteBlob(cctx, "t-obj", db.Blob{Name: "cancelled"}, bytes.NewReader(big), false, func(n int64) {
		if n > 1<<20 {
			cancel()
		}
	}); err == nil {
		t.Fatal("cancelled upload stored")
	}
	if now := size(); now != before || len(list()) != 3 {
		t.Fatalf("messages before %s, after %s", before, now)
	}
	st := bs.DeleteBlobStatement("t-obj", "big file/è.bin")
	if k := conn.Language().Classify(st); k != db.StmtDestructive {
		t.Fatal(k)
	}
	run(t, st)
	if _, err := get("big file/è.bin"); err == nil || len(list()) != 2 {
		t.Fatal("still there", err)
	}
	if err := put("big file/è.bin", []byte("new"), false); err != nil {
		t.Fatalf("over a deletion: %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("disk on fire") }

func brokerLive(t *testing.T, ctx context.Context, conn db.Conn, run runner, fails failer) {
	live, _ := db.As[db.LiveMessages](conn)
	req, _ := db.As[db.Requester](conn)
	sub := func(subjects ...string) (<-chan db.Message, func()) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background()) // views subscribe without a deadline
		ready, got, done := make(chan struct{}), make(chan db.Message, 1000), make(chan error, 1)
		go func() {
			done <- live.Subscribe(ctx, "", subjects, func() { close(ready) }, func(m db.Message) { got <- m })
		}()
		select {
		case <-ready:
		case err := <-done:
			cancel()
			t.Fatal(err)
		}
		return got, func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	got, stop := sub("t.live.*", "t.live.a", "t.deep.>")
	settle(t, got, func() { run(t, "pub t.deep.probe x") })
	run(t, `pub t.live.a hello -H k:v --reply t.answers`+"\npub t.live.x.y no\npub t.deep.x.y \"\\x00\\x01\"")
	if m := waitMsg(t, got); m.Subject != "t.live.a" || m.Payload != "hello" || m.Reply != "t.answers" || len(m.Headers) != 1 {
		t.Fatalf("%+v", m)
	}
	if m := waitMsg(t, got); m.Subject != "t.deep.x.y" {
		t.Fatalf("not once, or not in order: %+v", m)
	}
	stop()
	got, stop = sub(">") // the internal traffic stays out
	settle(t, got, func() { run(t, "pub t.live.probe x") })
	run(t, "stream ls\npub t.live.z end")
	if m := waitMsg(t, got); m.Subject != "t.live.z" {
		t.Fatalf("%+v", m)
	}
	stop()

	// the other nodes of a cluster learn a little later that > is gone
	Eventually(t, "nobody answers", func() bool {
		err := req.Request(ctx, db.Message{Subject: "t.nobody", Payload: "x"}, 300*time.Millisecond, 1, func(db.Message) {})
		if err == nil || !strings.Contains(err.Error(), "nobody answers") && !strings.Contains(err.Error(), "didn't answer") {
			t.Fatal(err)
		}
		return strings.Contains(err.Error(), "nobody answers")
	})
	// somebody listens, nobody answers
	got, stop = sub("t.silent", "t.silent.probe")
	settle(t, got, func() { run(t, "pub t.silent.probe x") })
	at := time.Now()
	if err := req.Request(ctx, db.Message{Subject: "t.silent"}, 300*time.Millisecond, 1, func(db.Message) {}); err == nil || !strings.Contains(err.Error(), "didn't answer") || time.Since(at) > 3*time.Second {
		t.Fatal(err)
	}
	stop()
	// an answer: the requests of the JetStream API are requests like others
	n := 0
	api := "$JS.API.INFO"
	if d := conn.Info(); d.ID != "nats" {
		t.Skip("no request with a known answer")
	}
	if err := req.Request(ctx, db.Message{Subject: api}, 3*time.Second, 1, func(m db.Message) {
		if strings.Contains(str2(m.Payload), "account_info") {
			n++
		}
	}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	fails(t, "sub 'a b'", "spaces")
	fails(t, "pub 'a.*' x", "wildcard")
	for _, bad := range []string{"a..b", ">.a", ""} {
		if err := live.Subscribe(ctx, "", []string{bad}, nil, nil); err == nil {
			t.Errorf("subject %q accepted", bad)
		}
	}
}

// settle publishes a probe (a subject ending with "probe") until a
// subscription gets it: it has a connection of its own, and in a cluster the
// node of the publisher may learn about it a little later.
func settle(t *testing.T, got <-chan db.Message, publish func()) {
	t.Helper()
	Eventually(t, "the subscription is known to every node", func() bool {
		publish()
		for {
			select {
			case m := <-got:
				if strings.HasSuffix(m.Subject, "probe") {
					return true
				}
			case <-time.After(50 * time.Millisecond):
				return false
			}
		}
	})
}

// waitMsg returns the next message that isn't a probe of settle.
func waitMsg(t *testing.T, got <-chan db.Message) db.Message {
	t.Helper()
	for {
		if m := waitFor(t, got); !strings.HasSuffix(m.Subject, "probe") {
			return m
		}
	}
}

func str2(v any) string { return db.FormatValue(v, db.KindText) }

func brokerConfig(t *testing.T, ctx context.Context, conn db.Conn, tg BrokerTarget, run runner, fresh creator) {
	adm, _ := db.As[db.ConfigAdmin](conn)
	cat := conn.Catalog()
	for kind, rm := range map[string]string{db.ConfigLog: "stream rm", db.ConfigKeys: "kv del", db.ConfigBlobs: "object del"} {
		_, _, _ = Query(ctx, KeySession(t, conn, ""), rm+" t-cfg")
		cfg := strings.ReplaceAll(adm.ConfigTemplate(kind), "orders.>", "t.cfg.>")
		st, err := adm.ConfigStatement(kind, "", "t-cfg", cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		if k := conn.Language().Classify(st); k != db.StmtDDL {
			t.Fatalf("%s: %s", st, k)
		}
		run(t, st)
		t.Cleanup(func() { _, _, _ = Query(context.Background(), KeySession(t, conn, ""), rm+" t-cfg") })
		info, err := adm.ReadConfig(ctx, kind, "", "t-cfg")
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(info.Config, "{", `{"description": "it's edited",`, 1)
		edited = strings.Replace(edited, `"max_bytes": -1`, `"max_bytes": 1000000`, 1)
		if st, err = adm.ConfigStatement(kind, "", "t-cfg", edited, true); err != nil {
			t.Fatalf("%s: %v", edited, err)
		}
		run(t, st)
		if info, err = adm.ReadConfig(ctx, kind, "", "t-cfg"); err != nil || !strings.Contains(info.Config, "it's edited") || !strings.Contains(info.Config, "1000000") {
			t.Fatalf("%+v %v", info, err)
		}
		if _, err := adm.ConfigStatement(kind, "", "t-cfg", `{"name": "other"}`, true); err == nil {
			t.Error("another name accepted")
		}
	}
	// the DDL creates the same object
	for _, ref := range []db.ObjectRef{{Name: "t-cfg", Type: db.ObjStream}, {Name: "t-cfg", Type: db.ObjBucket}, {Name: "t-cfg", Type: db.ObjBlobStore}} {
		ddl, err := cat.DDL(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		drop, _, _ := conn.Language().DropStatement(ref, false)
		run(t, drop)
		run(t, strings.Join(strings.Fields(ddl), " "))
		if again, err := cat.DDL(ctx, ref); err != nil || again != ddl {
			t.Errorf("%s\n%s\n%v", ddl, again, err)
		}
		if _, err := cat.Table(ctx, ref); err != nil {
			t.Error(err)
		}
	}
	objs, err := cat.Objects(ctx, db.ObjectRef{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		if strings.Contains(o.Ref.Name, "t-cfg") {
			names = append(names, string(o.Ref.Type)+" "+o.Ref.Name)
		}
	}
	slices.Sort(names)
	if got := strings.Join(names, ", "); got != "bucket t-cfg, object store t-cfg, stream t-cfg" {
		t.Fatal(got)
	}
	run(t, `consumer add t-cfg c --config '`+strings.Join(strings.Fields(adm.ConfigTemplate(db.ConfigConsumer)), " ")+`'`)
	info, err := adm.ReadConfig(ctx, db.ConfigConsumer, "t-cfg", "c")
	if err != nil || !strings.Contains(info.Config, `"ack_wait": "30s"`) {
		t.Fatalf("%+v %v", info, err)
	}
	st, err := adm.ConfigStatement(db.ConfigConsumer, "t-cfg", "c", strings.Replace(info.Config, "30s", "45s", 1), true)
	if err != nil {
		t.Fatal(err)
	}
	run(t, st)
	if info, _ = adm.ReadConfig(ctx, db.ConfigConsumer, "t-cfg", "c"); !strings.Contains(info.Config, "45s") {
		t.Fatal(info.Config)
	}
}

func brokerMonitor(t *testing.T, ctx context.Context, conn db.Conn, tg BrokerTarget) {
	check := func(t *testing.T, conn db.Conn, sys bool) {
		mon, _ := db.As[db.ServerMonitor](conn)
		rep, _ := db.As[db.ServerReports](conn)
		kill, _ := db.As[db.OperationKiller](conn)
		st, err := mon.ServerStats(ctx)
		if err != nil || len(st.Gauges) == 0 || st.Counters["net.bytesIn"] <= 0 {
			t.Fatalf("%+v %v", st, err)
		}
		ops, err := mon.Operations(ctx, true)
		if err != nil || len(ops) == 0 {
			t.Fatal(ops, err)
		}
		if k := kill.KillStatement(ops[0].ID); (k != "") != sys {
			t.Fatalf("kill: %q", k)
		}
		for _, n := range rep.ReportNames() {
			r, err := rep.Report(ctx, n)
			if err != nil || len(r.Rows) == 0 && r.Note == "" {
				t.Errorf("%s: %+v %v", n, r, err)
			}
		}
		if r, err := rep.Report(ctx, "Servers"); sys && (err != nil || len(r.Rows) != max(tg.Replicas, 1)) {
			t.Errorf("servers: %+v %v", r, err)
		}
	}
	t.Run("own account", func(t *testing.T) { check(t, conn, false) })
	if tg.System.Driver == "" {
		return
	}
	t.Run("system account", func(t *testing.T) {
		sys := OpenBroker(t, tg.System)
		check(t, sys, true)
		if _, err := sys.Catalog().Objects(ctx, db.ObjectRef{}); err == nil || !strings.Contains(err.Error(), "system account") {
			t.Fatal(err)
		}
		// close the connection of a client: it comes back
		victim := OpenBroker(t, tg.Config)
		s := KeySession(t, victim, "")
		mon, _ := db.As[db.ServerMonitor](sys)
		own, _ := db.As[db.ServerMonitor](victim)
		all, err := own.Operations(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		_ = mon
		kill, _ := db.As[db.OperationKiller](sys)
		last := all[0]
		for _, o := range all {
			a, _ := strconv.Atoi(strings.Split(o.ID, "@")[0])
			b, _ := strconv.Atoi(strings.Split(last.ID, "@")[0])
			if a > b {
				last = o
			}
		}
		Cmd(t, KeySession(t, sys, ""), kill.KillStatement(last.ID))
		Eventually(t, "the client is back", func() bool { _, _, err := Query(ctx, s, "rtt"); return err == nil })
	})
}

// brokerQuiet: looking at things leaves them as they were, and what can't
// be shown is told.
func brokerQuiet(t *testing.T, ctx context.Context, conn db.Conn, run runner, fails failer, fresh creator) {
	live, _ := db.As[db.LiveMessages](conn)
	log, _ := db.As[db.MessageLog](conn)
	kb, _ := db.As[db.KeyBrowser](conn)
	info := func(t *testing.T, cmd, name string) string {
		t.Helper()
		for _, r := range run(t, cmd) {
			if strings.Contains(strings.ToLower(str2(r[0])), name) {
				return str2(r[1])
			}
		}
		return ""
	}
	t.Run("push consumers", func(t *testing.T) {
		fresh(t, "stream", "t-push", "--subjects t.push.in --retention interest")
		run(t, `consumer add t-push app --config '{"deliver_subject": "t.push.out", "ack_policy": "none"}'`+"\npub t.push.in 1 --jetstream\npub t.push.in 2 --jetstream")
		fails(t, "sub t.push.out --timeout 500ms", "take the messages of its application")
		if err := live.Subscribe(ctx, "", []string{"t.other", "t.push.out"}, nil, nil); err == nil || !strings.Contains(err.Error(), "app") {
			t.Fatal(err)
		}
		run(t, "sub 't.push.*' --timeout 500ms\nsub t.push.in --timeout 200ms") // wildcards don't count for the server
		if n := info(t, "stream info t-push", "messages"); !strings.HasPrefix(n, "2") {
			t.Fatalf("messages left: %q", n)
		}
	})
	t.Run("abandoned scans", func(t *testing.T) {
		fresh(t, "kv", "t-aband", "")
		var b strings.Builder
		for i := range 300 {
			fmt.Fprintf(&b, "kv put t-aband k%d x\n", i)
		}
		run(t, b.String())
		cs := func() int {
			l, err := log.LogConsumers(ctx, "", "KV_t-aband")
			if err != nil {
				t.Fatal(err)
			}
			return len(l)
		}
		for _, cancelled := range []bool{true, false} {
			p, err := kb.ScanKeys(ctx, "t-aband", db.KeyQuery{}, "", 100)
			if err != nil || p.Cursor == "" || cs() != 1 {
				t.Fatal(p.Cursor, err, cs())
			}
			if cancelled {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				if _, err := kb.ScanKeys(cctx, "t-aband", db.KeyQuery{}, p.Cursor, 100); err == nil {
					t.Fatal("no error")
				}
			} else {
				e, _ := db.As[db.KeyScanEnder](conn)
				e.EndScan(p.Cursor)
			}
			Eventually(t, "the consumer goes away", func() bool { return cs() == 0 })
		}
	})
	t.Run("internal subjects next to >", func(t *testing.T) {
		fresh(t, "kv", "t-int", "")
		sctx, stop := context.WithCancel(ctx)
		defer stop()
		ready, got := make(chan struct{}), make(chan db.Message, 100)
		go func() {
			_ = live.Subscribe(sctx, "", []string{">", "$KV.t-int.>"}, func() { close(ready) }, func(m db.Message) { got <- m })
		}()
		<-ready
		settle(t, got, func() { run(t, "kv put t-int probe x") })
		run(t, "kv put t-int a 1\npub t.int.end x")
		for _, want := range []string{"$KV.t-int.a", "t.int.end"} {
			m := waitMsg(t, got)
			for strings.HasPrefix(m.Subject, "t.") && !strings.HasPrefix(m.Subject, "t.int") { // other tests
				m = waitMsg(t, got)
			}
			if !strings.HasSuffix(m.Subject, want) { // with the prefix of the domain
				t.Fatalf("%s, want %s", m.Subject, want)
			}
		}
	})
	t.Run("messages gone before they are followed", func(t *testing.T) {
		fresh(t, "stream", "t-gone", "--subjects t.gone --retention workqueue")
		fctx, stop := context.WithCancel(ctx)
		defer stop()
		ready := make(chan struct{})
		var n, lost atomic.Int64
		go func() {
			_ = log.FollowLog(fctx, "", "t-gone", func() { close(ready) }, func(m db.Message) {
				if lost.Add(m.Lost); m.ID != "" {
					n.Add(1)
				}
			})
		}()
		<-ready
		run(t, "pub t.gone 1 --jetstream\nstream rmm t-gone 1\npub t.gone 2 --jetstream")
		Eventually(t, "both are accounted for", func() bool { return n.Load()+lost.Load() == 2 && n.Load() >= 1 })
	})
	t.Run("damaged object", func(t *testing.T) {
		bs, _ := db.As[db.BlobStore](conn)
		fresh(t, "object", "t-bad", "")
		if err := bs.WriteBlob(ctx, "t-bad", db.Blob{Name: "good"}, strings.NewReader("x"), false, nil); err != nil {
			t.Fatal(err)
		}
		run(t, "pub '$O.t-bad.M.YmFk' 'not json' --jetstream")
		var names []string
		err := bs.ListBlobs(ctx, "t-bad", func(l []db.Blob) error {
			for _, b := range l {
				names = append(names, b.Name)
			}
			return nil
		})
		if err == nil || len(names) != 1 || len(run(t, "object ls t-bad")) != 1 {
			t.Fatal(names, err)
		}
	})
}

// brokerVersions: edits are for the revision the user saw.
func brokerVersions(t *testing.T, ctx context.Context, conn db.Conn, run runner, fresh creator) {
	kb, _ := db.As[db.KeyBrowser](conn)
	fresh(t, "kv", "t-ver", `--config '{"allow_atomic": true, "limit_marker_ttl": "1s"}'`)
	run(t, "kv put t-ver k v1")
	kc, err := kb.ReadKey(ctx, "t-ver", "k", "", "", 1)
	if err != nil || kc.Info.Rev == "" {
		t.Fatal(kc, err)
	}
	run(t, "kv put t-ver k v2")
	hour := time.Hour
	for _, e := range []db.KeyEdit{{Delete: true}, {Rename: "z"}, {TTL: &hour}, {Ops: []db.KeyOp{{Old: db.Row{"v2"}, New: db.Row{"v3"}}}}} {
		e.DB, e.Key, e.Rev = "t-ver", "k", kc.Info.Rev
		if err := kb.ApplyKeyEdit(ctx, e); !errors.Is(err, db.ErrKeyConflict) {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if kc, err = kb.ReadKey(ctx, "t-ver", "k", "", "", 1); err != nil || kc.Rows[0][0] != "v2" {
		t.Fatal(kc, err)
	}
	if err := kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "t-ver", Key: "k", Rev: kc.Info.Rev, Delete: true}); err != nil {
		t.Fatal(err)
	}

	// the expiration of the bucket, over a revision that never expires
	fresh(t, "kv", "t-never", `--history 5 --ttl 1h --marker-ttl 1s`)
	run(t, "pub '$KV.t-never.k' old -H Nats-TTL:never --jetstream")
	never := time.Duration(db.NoTTL)
	for _, e := range []db.KeyEdit{{Ops: []db.KeyOp{{New: db.Row{"new"}}}, TTL: &never}, {Delete: true}} {
		e.DB, e.Key = "t-never", "k"
		if err := kb.ApplyKeyEdit(ctx, e); err == nil || !strings.Contains(err.Error(), "previous value again") {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if _, err := kb.DeleteKeys(ctx, "t-never", []string{"k"}, nil); err == nil {
		t.Error("deleted for an hour only")
	}
	run(t, "kv put t-never other 1\nkv put t-never other 2\nkv purge t-never k\nkv put t-never k v")
}
