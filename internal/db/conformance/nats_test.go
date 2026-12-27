//go:build integration

package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"golang.org/x/crypto/ssh"

	"github.com/twoojoo/lumino/internal/ai"
	"github.com/twoojoo/lumino/internal/db"
	_ "github.com/twoojoo/lumino/internal/db/adapters/nats"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

func runBroker(t *testing.T, name string) { dbtest.RunBroker(t, dbtest.BrokerTargets()[name]) }

func TestNATS(t *testing.T)        { runBroker(t, "nats") }
func TestNATSSecure(t *testing.T)  { runBroker(t, "nats-secure") }
func TestNATSNKey(t *testing.T)    { runBroker(t, "nats-nkey") }
func TestNATSCreds(t *testing.T)   { runBroker(t, "nats-creds") }
func TestNATSToken(t *testing.T)   { runBroker(t, "nats-token") }
func TestNATSCluster(t *testing.T) { runBroker(t, "nats-cluster") }

func openNATS(cfg db.Config) (db.Conn, error) {
	return db.Open(context.Background(), &cfg, db.OpenOptions{})
}

// what goes wrong while connecting is explained.
func TestNATSConnect(t *testing.T) {
	needs(t, "127.0.0.1:55410")
	needs(t, "127.0.0.1:55412")
	tg := dbtest.BrokerTargets()
	refused := func(name string, cfg db.Config, want string, asks bool) {
		t.Helper()
		c, err := openNATS(cfg)
		if err == nil {
			c.Close()
			t.Errorf("%s: accepted", name)
			return
		}
		if !strings.Contains(strings.ToLower(err.Error()), want) || errors.Is(err, db.ErrPasswordRequired) != asks {
			t.Errorf("%s: %v (asks for the secret: %v)", name, err, errors.Is(err, db.ErrPasswordRequired))
		}
	}
	with := func(name string, fn func(*db.Config)) db.Config {
		c := tg[name].Config
		p := map[string]string{}
		for k, v := range c.Params {
			p[k] = v
		}
		c.Params = p
		fn(&c)
		return c
	}
	refused("wrong password", with("nats-secure", func(c *db.Config) { c.Password = "x" }), "refused the credentials", false)
	refused("no password", with("nats-secure", func(c *db.Config) { c.Password = "" }), "refused the credentials", true)
	refused("no client certificate", with("nats-secure", func(c *db.Config) { c.TLS.CertFile, c.TLS.KeyFile = "", "" }), "", false)
	refused("unknown authority", with("nats-secure", func(c *db.Config) { c.TLS.CAFile = "" }), "certificate", false)
	refused("wrong host name", with("nats-secure", func(c *db.Config) { c.TLS.ServerName = "elsewhere" }), "certificate", false)
	refused("no TLS", with("nats-secure", func(c *db.Config) { c.TLS = db.TLSConfig{} }), "", false)
	refused("no token", with("nats-token", func(c *db.Config) { c.Password = "" }), "token is missing", true)
	refused("wrong token", with("nats-token", func(c *db.Config) { c.Password = "x" }), "refused the credentials", false)
	refused("no seed", with("nats-nkey", func(c *db.Config) { c.Password = "" }), "seed is missing", true)
	refused("not a seed", with("nats-nkey", func(c *db.Config) { c.Password = "x" }), "not an nkey seed", false)
	refused("no creds", with("nats-creds", func(c *db.Config) { c.Password = "" }), "credentials are missing", true)
	refused("TLS wanted and not offered", with("nats", func(c *db.Config) { c.TLS.Mode = "require" }), "tls", false)
	refused("nobody there", with("nats", func(c *db.Config) { c.Port = 55999 }), "", false)
	refused("password in the monitoring URL", with("nats", func(c *db.Config) { c.Params["monitorURL"] = "http://a:b@127.0.0.1:55411" }), "password", false)

	c, err := openNATS(with("nats-creds", func(c *db.Config) {
		c.Password = ""
		c.Params["credsFile"] = "../../../.dev/nats/user.creds"
	}))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	// a domain that isn't there: the rest works
	c, err = openNATS(with("nats", func(c *db.Config) { c.Params["domain"] = "nowhere" }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Catalog().Objects(context.Background(), db.ObjectRef{}); err == nil || !strings.Contains(err.Error(), "domain nowhere") {
		t.Fatal(err)
	}
}

// users that may not do everything get reasons, not empty views.
func TestNATSPermissions(t *testing.T) {
	needs(t, "127.0.0.1:55412")
	tg := dbtest.BrokerTargets()["nats-secure"]
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin := dbtest.KeySession(t, dbtest.OpenBroker(t, tg.Config), "")
	clean := func() {
		for _, s := range []string{"stream rm OPEN", "stream rm CLOSED", "kv del t-perm"} {
			_, _, _ = dbtest.Query(context.Background(), admin, s)
		}
	}
	clean()
	defer clean()
	dbtest.Cmd(t, admin, "stream add OPEN --subjects 'open.>'\nstream add CLOSED --subjects 'closed.>' --no-allow-direct\nkv add t-perm\nkv put t-perm a 1\nkv put t-perm b 2\npub open.a x --jetstream\npub closed.a x --jetstream")

	cfg := tg.Config
	cfg.User, cfg.Password = "reader", "reader"
	conn := dbtest.OpenBroker(t, cfg)
	s := dbtest.KeySession(t, conn, "")
	if r := dbtest.Cmd(t, s, "stream view OPEN"); len(r) != 1 {
		t.Fatal(r)
	}
	quick := func(cmd string, want string) {
		t.Helper()
		at := time.Now()
		if _, _, err := dbtest.Query(ctx, s, cmd); err == nil || !strings.Contains(err.Error(), want) || time.Since(at) > 3*time.Second {
			t.Errorf("%s: %v after %v", cmd, err, time.Since(at))
		}
	}
	quick("stream view CLOSED", "may not publish on $JS.API.STREAM.MSG.GET.CLOSED")
	quick("pub open.a x", "may not publish on open.a")
	quick("pub open.a x --jetstream", "may not publish on open.a")
	quick("request open.a x", "may not publish on open.a")
	quick("stream purge OPEN", "may not publish")
	quick("consumer ls OPEN", "may not publish")
	quick("sub closed.a --timeout 2s", "may not subscribe to closed.a")
	quick("kv put t-perm a 2", "may not publish")
	// no consumers for this user: the keys are listed anyway
	if r := dbtest.Cmd(t, s, "kv ls t-perm"); len(r) != 2 {
		t.Fatal(r)
	}
	if r := dbtest.Cmd(t, s, "kv get t-perm a"); len(r) != 1 {
		t.Fatal(r)
	}
	bs, _ := db.As[db.LiveMessages](conn)
	if _, err := bs.Channels(ctx); err == nil || !strings.Contains(err.Error(), "may not publish") {
		t.Fatal(err)
	}

	// an account without JetStream: core messaging works
	cfg.User, cfg.Password = "plain", "plain"
	plain := dbtest.OpenBroker(t, cfg)
	if _, err := plain.Catalog().Objects(ctx, db.ObjectRef{}); err == nil || !strings.Contains(err.Error(), "JetStream is not enabled for the account") || !strings.Contains(err.Error(), "Live messages") {
		t.Fatal(err)
	}
	dbtest.Cmd(t, dbtest.KeySession(t, plain, ""), "pub a b")
}

// the HTTP monitoring port, for users who aren't of the system account.
func TestNATSMonitoringPort(t *testing.T) {
	needs(t, "127.0.0.1:55411")
	cfg := dbtest.BrokerTargets()["nats"].Config
	cfg.Params = map[string]string{"monitorURL": "http://127.0.0.1:55411/"}
	conn := dbtest.OpenBroker(t, cfg)
	ctx := context.Background()
	mon, _ := db.As[db.ServerMonitor](conn)
	st, err := mon.ServerStats(ctx)
	if err != nil || st.Uptime <= 0 {
		t.Fatalf("%+v %v", st, err)
	}
	if ops, err := mon.Operations(ctx, true); err != nil || len(ops) == 0 {
		t.Fatal(ops, err)
	}
	rep, _ := db.As[db.ServerReports](conn)
	for _, n := range rep.ReportNames() {
		if r, err := rep.Report(ctx, n); err != nil || len(r.Rows) == 0 && r.Note == "" {
			t.Errorf("%s: %+v %v", n, r, err)
		}
	}
	cfg.Params["monitorURL"] = "http://127.0.0.1:55998"
	conn = dbtest.OpenBroker(t, cfg)
	mon, _ = db.As[db.ServerMonitor](conn)
	if _, err := mon.ServerStats(ctx); err == nil || !strings.Contains(err.Error(), "monitoring port") {
		t.Fatal(err)
	}
}

func TestNATSSSH(t *testing.T) {
	needs(t, "127.0.0.1:55222")
	needs(t, "127.0.0.1:55410")
	conn := ping(t, db.Config{Driver: "nats", Host: "nats", Port: 55410, User: "app", Password: "app", Params: map[string]string{"monitorURL": "http://nats:55411"},
		SSH: &db.SSHConfig{Host: "127.0.0.1", Port: 55222, User: "lumino", Auth: "password", Secret: "lumino"}},
		db.OpenOptions{HostKey: func(string, net.Addr, ssh.PublicKey) error { return nil }})
	mon, ok := db.As[db.ServerMonitor](conn)
	if !ok {
		t.Fatal("optional interfaces hidden by the tunnel")
	}
	if _, err := mon.ServerStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := dbtest.KeySession(t, conn, "")
	if _, _, err := dbtest.Query(context.Background(), s, "sub t.ssh --timeout 300ms"); err != nil {
		t.Fatal(err)
	}
}

// link is a connection to a server that the test can cut.
type link struct {
	l     net.Listener
	mx    sync.Mutex
	conns []net.Conn
	down  bool
	mute  atomic.Bool // the answers are lost
}

func newLink(t *testing.T, to string) *link {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	k := &link{l: l}
	t.Cleanup(func() { l.Close(); k.cut(true) })
	go func() {
		for {
			a, err := l.Accept()
			if err != nil {
				return
			}
			k.mx.Lock()
			down := k.down
			k.mx.Unlock()
			b, err := net.Dial("tcp", to)
			if err != nil || down {
				a.Close()
				if b != nil {
					b.Close()
				}
				continue
			}
			k.mx.Lock()
			k.conns = append(k.conns, a, b)
			k.mx.Unlock()
			go func() { _, _ = io.Copy(b, a); b.Close() }()
			go func() {
				buf := make([]byte, 64<<10)
				for {
					n, err := b.Read(buf)
					if err != nil {
						a.Close()
						return
					}
					if !k.mute.Load() {
						_, _ = a.Write(buf[:n])
					}
				}
			}()
		}
	}()
	return k
}

func (k *link) cut(down bool) {
	k.mx.Lock()
	defer k.mx.Unlock()
	for _, c := range k.conns {
		c.Close()
	}
	k.conns, k.down = nil, down
}

// a connection that breaks: views go on, writes are never repeated nor
// done later.
func TestNATSReconnect(t *testing.T) {
	needs(t, "127.0.0.1:55410")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tg := dbtest.BrokerTargets()["nats"]
	direct := dbtest.KeySession(t, dbtest.OpenBroker(t, tg.Config), "")
	for _, s := range []string{"stream rm t-net", "kv del t-net"} {
		_, _, _ = dbtest.Query(ctx, direct, s)
		defer func() { _, _, _ = dbtest.Query(context.Background(), direct, s) }()
	}
	dbtest.Cmd(t, direct, "stream add t-net --subjects 't.net.>'\nkv add t-net\nkv put t-net k one")
	k := newLink(t, "127.0.0.1:55410")
	cfg := tg.Config
	cfg.Port = k.l.Addr().(*net.TCPAddr).Port
	conn, err := openNATS(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := dbtest.KeySession(t, conn, "")

	log, _ := db.As[db.MessageLog](conn)
	got := make(chan db.Message, 100)
	ready := make(chan struct{})
	fctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- log.FollowLog(fctx, "", "t-net", func() { close(ready) }, func(m db.Message) { got <- m })
	}()
	<-ready
	dbtest.Cmd(t, direct, "pub t.net.a 1 --jetstream")
	k.cut(true)
	dbtest.Cmd(t, direct, "pub t.net.a 2 --jetstream")
	// while it is down a write fails, and stays undone
	dbtest.Eventually(t, "the write is refused at once", func() bool {
		_, _, err := dbtest.Query(ctx, s, "pub t.net.late x --jetstream")
		return err != nil && strings.Contains(err.Error(), "nothing was sent")
	})
	k.cut(false)
	dbtest.Eventually(t, "the connection is back", func() bool { _, _, err := dbtest.Query(ctx, s, "rtt"); return err == nil })
	dbtest.Cmd(t, direct, "pub t.net.a 3 --jetstream")
	for _, w := range []string{"1", "2", "3"} {
		select {
		case m := <-got:
			if m.Payload != w {
				t.Fatalf("followed %+v, want %s", m, w)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("nothing followed after the cut")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// the confirmation of an edit is lost: it may not be said that nothing
	// was written, nor done twice
	kb, _ := db.As[db.KeyBrowser](conn)
	res := make(chan error, 1)
	time.AfterFunc(0, func() {
		res <- kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "t-net", Key: "k", Ops: []db.KeyOp{{Old: db.Row{"one"}, New: db.Row{"two"}}}})
	})
	dbtest.Eventually(t, "the edit is stored", func() bool {
		r := dbtest.Cmd(t, direct, "kv get t-net k")
		return r[0][1] == "two"
	})
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	k.mute.Store(true)
	mctx, mstop := context.WithTimeout(ctx, 500*time.Millisecond)
	defer mstop()
	ms := dbtest.KeySession(t, conn, "")
	_, err = ms.Execute(mctx, "pub t.net.mute x --jetstream")
	if err == nil || !strings.Contains(err.Error(), "may have been stored or not") {
		t.Fatal(err)
	}
	k.mute.Store(false)
	k.cut(false)
	if r := dbtest.Cmd(t, direct, "stream view t-net --subject t.net.late"); len(r) != 0 {
		t.Fatalf("written after the failure was told: %v", r)
	}
	if r := dbtest.Cmd(t, direct, "stream view t-net --subject t.net.mute"); len(r) != 1 {
		t.Fatal(r)
	}
}

// the leader of a stream moves while somebody reads and writes.
func TestNATSLeaderChange(t *testing.T) {
	needs(t, "127.0.0.1:55413")
	conn := dbtest.OpenBroker(t, dbtest.BrokerTargets()["nats-cluster"].Config)
	s := dbtest.KeySession(t, conn, "")
	_, _, _ = dbtest.Query(context.Background(), s, "kv del t-lead")
	dbtest.Cmd(t, s, "kv add t-lead --replicas 3\nkv put t-lead k 0")
	defer dbtest.Cmd(t, s, "kv del t-lead")
	kb, _ := db.As[db.KeyBrowser](conn)
	at := 0
	for i := range 3 {
		dbtest.Cmd(t, s, "request '$JS.API.STREAM.LEADER.STEPDOWN.KV_t-lead' '' --timeout 5s")
		dbtest.Eventually(t, "an edit after the leader moved", func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			kc, err := kb.ReadKey(ctx, "t-lead", "k", "", "", 1)
			if err != nil {
				return false
			}
			if kc.Rows[0][0] == strconv.Itoa(i+1) { // written by an attempt without an answer
				return true
			}
			if kc.Rows[0][0] != strconv.Itoa(i) {
				t.Fatalf("lost an edit: %v at step %d", kc.Rows, i)
			}
			return kb.ApplyKeyEdit(ctx, db.KeyEdit{DB: "t-lead", Key: "k", Ops: []db.KeyOp{{Old: kc.Rows[0], New: db.Row{strconv.Itoa(i + 1)}}}}) == nil
		})
		at++
	}
	if r := dbtest.Cmd(t, s, "kv get t-lead k"); r[0][1] != "3" || at != 3 {
		t.Fatal(r)
	}
}

// TestNATSAI: the assistant reads streams and buckets, changes nothing and
// never sees credentials.
func TestNATSAI(t *testing.T) {
	needs(t, "127.0.0.1:55410")
	conn := dbtest.OpenBroker(t, dbtest.BrokerTargets()["nats"].Config)
	s := dbtest.KeySession(t, conn, "")
	clean := func() {
		for _, c := range []string{"stream rm t-ai", "kv del t-ai", "object del t-ai"} {
			_, _, _ = dbtest.Query(context.Background(), s, c)
		}
	}
	clean()
	defer clean()
	dbtest.Cmd(t, s, `stream add t-ai --subjects 't.ai.>' --config '{"metadata": {"api_key": "leak-meta"}, "description": "password=leak-description"}'
consumer add t-ai worker --config '{"metadata": {"token": "leak-consumer"}}'
kv add t-ai --history 3
object add t-ai
pub t.ai.a '{"user": "ada", "nested": [{"password": "leak-nested"}], "body": "{\"secret\": \"leak-inner\"}"}' --jetstream
pub t.ai.a 'ada' -H 'Authorization: Bearer leak-header' -H 'X-Api-Key: leak-key' --jetstream
pub t.ai.token.1 leak-subject --jetstream
pub t.ai.bin "\x00\x01password=leak-binary-value" --jetstream
kv put t-ai user.1 ada
kv put t-ai user.password leak-value
kv put t-ai conf '{"db": {"password": "leak-conf"}, "user": "ada"}'`)
	bs, _ := db.As[db.BlobStore](conn)
	if err := bs.WriteBlob(context.Background(), "t-ai", db.Blob{Name: "ada", Headers: [][2]string{{"Authorization", "leak-object"}}, Metadata: [][2]string{{"secret", "leak-object"}}}, strings.NewReader("x"), false, nil); err != nil {
		t.Fatal(err)
	}
	tools := &ai.Tools{Conn: conn, AllowQueries: true}
	call := func(name string, args map[string]string) (string, error) {
		b, _ := json.Marshal(args)
		return tools.Run(context.Background(), ai.ToolCall{Name: name, Args: b})
	}
	ask := func(cmd string) (string, error) { return call("run_query", map[string]string{"sql": cmd}) }
	for _, c := range []struct {
		tool string
		args map[string]string
		want string
	}{
		{"list_objects", nil, "stream t-ai"},
		{"describe_table", map[string]string{"table": "t-ai"}, "Revisions stored"},
		{"get_ddl", map[string]string{"name": "t-ai"}, "kv add"},
		{"sample_rows", map[string]string{"table": "t-ai"}, "user.1"},
	} {
		out, err := call(c.tool, c.args)
		if err != nil || !strings.Contains(out, c.want) || strings.Contains(out, "leak") {
			t.Errorf("%s: %s %v", c.tool, out, err)
		}
	}
	for cmd, want := range map[string]string{
		"stream view t-ai": "ada", "stream view t-ai --last": "ada", "stream get t-ai 1": "ada", "stream get t-ai 2": "ada", "stream get t-ai 3": "", "stream get t-ai 4": "binary data",
		"stream info t-ai": "t.ai.>", "consumer info t-ai worker": "worker", "consumer ls t-ai": "worker", "stream subjects t-ai": "t.ai.a",
		"kv ls t-ai": "user.1", "kv get t-ai user.1": "ada", "kv get t-ai user.password": "", "kv history t-ai user.password": "", "kv get t-ai conf": "ada", "kv info t-ai": "history",
		"object ls t-ai": "ada", "object info t-ai ada": "ada", "account info": "APP", "server report connections": "APP", "stream ls": "t-ai",
	} {
		out, err := ask(cmd)
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "leak") || strings.Contains(out, "6c65616b") {
			t.Errorf("%s: %s %v", cmd, out, err)
		}
	}
	for _, cmd := range []string{"pub t.ai.a x", "request t.ai.a x", "sub t.ai.a", "consumer next t-ai worker", "stream purge t-ai", "stream rm t-ai", "kv put t-ai a b", "kv del t-ai",
		"kv get t-ai conf\nkv del t-ai conf", "nosuch", "stream ls --nosuch", "consumer pause t-ai worker 1h", "object del t-ai ada", "stream edit t-ai --max-msgs 1"} {
		if out, err := ask(cmd); err == nil {
			t.Errorf("%s ran: %s", cmd, out)
		}
	}
	cs, err := func() ([]db.LogConsumer, error) {
		l, _ := db.As[db.MessageLog](conn)
		return l.LogConsumers(context.Background(), "", "t-ai")
	}()
	if err != nil || len(cs) != 1 || cs[0].Lag != 4 {
		t.Fatalf("the assistant changed a consumer: %+v %v", cs, err)
	}
}

// TestNATSNotAnswering: what the servers of a cluster only know the name of
// is listed as such. A made-up JetStream domain answers like a cluster that
// lost a server.
func TestNATSNotAnswering(t *testing.T) {
	cfg := dbtest.BrokerTargets()["nats"].Config
	nc, err := natsgo.Connect(fmt.Sprintf("nats://%s:%d", cfg.Host, cfg.Port), natsgo.UserInfo(cfg.User, cfg.Password))
	if err != nil {
		t.Skipf("%v (scripts/dbs/dbs.sh up)", err)
	}
	defer nc.Close()
	const pre = "$JS.t-fake.API."
	if _, err := nc.Subscribe(pre+">", func(m *natsgo.Msg) {
		out := `{"type": "io.nats.jetstream.api.v1.account_info_response"}`
		switch strings.TrimPrefix(m.Subject, pre) {
		case "STREAM.LIST":
			out = `{"total": 3, "offset": 0, "limit": 256, "missing": ["LOST", "KV_lost"], "streams": [{"config": {"name": "S"}, "state": {"messages": 1}}]}`
		case "CONSUMER.LIST.S":
			out = `{"total": 2, "offset": 0, "limit": 256, "missing": ["gone"], "consumers": [{"stream_name": "S", "name": "c", "config": {"ack_policy": "none"}}]}`
		}
		_ = m.Respond([]byte(out))
	}); err != nil {
		t.Fatal(err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatal(err)
	}
	cfg.Params = map[string]string{"domain": "t-fake"}
	conn := dbtest.OpenBroker(t, cfg)
	l, err := conn.Catalog().Objects(context.Background(), db.ObjectRef{})
	if err != nil || len(l) != 3 {
		t.Fatal(l, err)
	}
	for _, o := range l {
		if (o.Extra == "unavailable") != (strings.EqualFold(o.Ref.Name, "lost")) {
			t.Errorf("%+v", o)
		}
	}
	log, _ := db.As[db.MessageLog](conn)
	cs, err := log.LogConsumers(context.Background(), "", "S")
	if err != nil || len(cs) != 2 || cs[0].State == cs[1].State || !strings.Contains(cs[1].State, "unavailable") {
		t.Fatal(cs, err)
	}
}
