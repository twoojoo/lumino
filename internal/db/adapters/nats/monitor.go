package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

// Server activity. The whole servers are seen by the users of the system
// account and through the HTTP monitoring port (monitorURL); the others
// see the connections and the traffic of their account.

var (
	_ db.ServerMonitor   = (*conn)(nil)
	_ db.OperationTitles = (*conn)(nil)
	_ db.OperationKiller = (*conn)(nil)
	_ db.ServerReports   = (*conn)(nil)
)

const (
	bySystem  = "system account"
	byHTTP    = "monitoring port"
	byAccount = "own account"
)

func (c *conn) source() string {
	switch {
	case c.system:
		return bySystem
	case c.cfg.Param(paramMonitor) != "":
		return byHTTP
	}
	return byAccount
}

const monitorHelp = "Connect with a user of the system account, or set the monitoring URL of the connection (http_port of the server), to see it."

type serverID struct {
	Name    string `json:"name"`
	ID      string `json:"id"`
	Cluster string `json:"cluster"`
	Version string `json:"ver"`
}

type reply struct {
	Server serverID        `json:"server"`
	Data   json.RawMessage `json:"data"`
	Error  *apiError       `json:"error"`
}

// ask sends a request that every server answers, and waits until they
// stop answering.
func (c *conn) ask(ctx context.Context, subject string, req any) ([]reply, error) {
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	w := c.wait(subject, fail)
	defer c.unwait(w)
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return nil, c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := c.nc.PublishRequest(subject, inbox, data); err != nil {
		return nil, c.mapError(err)
	}
	var out []reply
	wait := 5 * time.Second
	c.mx.Lock()
	expected := c.answers[subject] // the servers that answered the last time
	c.mx.Unlock()
	for {
		mctx, cancel := context.WithTimeout(ctx, wait)
		m, err := sub.NextMsgWithContext(mctx)
		cancel()
		if err != nil {
			var de *db.Error
			switch {
			case errors.As(context.Cause(ctx), &de):
				return nil, de
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case errors.Is(err, context.DeadlineExceeded) && len(out) > 0:
				sort.Slice(out, func(i, j int) bool { return out[i].Server.Name < out[j].Server.Name })
				c.mx.Lock()
				if c.answers == nil {
					c.answers = map[string]int{}
				}
				c.answers[subject] = len(out)
				c.mx.Unlock()
				return out, nil
			case errors.Is(err, natsgo.ErrNoResponders):
				return nil, &db.Error{Msg: "the user of this connection can't see this", Hint: monitorHelp, Err: err}
			}
			return nil, c.mapError(err)
		}
		var r reply
		if err := json.Unmarshal(m.Data, &r); err != nil {
			return nil, fmt.Errorf("answer of %s: %w", subject, err)
		}
		if r.Error != nil {
			return nil, c.apiErr(r.Error)
		}
		if r.Data == nil { // some answers have no envelope
			r.Data = m.Data
			_ = json.Unmarshal(m.Data, &r.Server)
		}
		out = append(out, r)
		if wait = 300 * time.Millisecond; len(out) < expected { // a slow one
			wait = 2 * time.Second
		}
	}
}

// fetch reads a page of the monitoring port.
func (c *conn) fetch(ctx context.Context, page string) ([]reply, error) {
	base := strings.TrimRight(c.cfg.Param(paramMonitor), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+page, nil)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{DisableKeepAlives: true}
	if c.cfg.Dial != nil {
		tr.DialContext = c.cfg.Dial
	}
	cl := http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, err := cl.Do(req)
	if err != nil {
		return nil, &db.Error{Msg: "monitoring port: " + err.Error(), Err: err}
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if r.StatusCode != http.StatusOK {
		return nil, &db.Error{Msg: fmt.Sprintf("monitoring port: %s answers %s", base, r.Status), Hint: "The URL must be the http_port of a NATS server."}
	}
	var id struct {
		ID   string `json:"server_id"`
		Name string `json:"server_name"`
	}
	if err := json.Unmarshal(b, &id); err != nil {
		return nil, &db.Error{Msg: "monitoring port: the answer is not of a NATS server"}
	}
	if id.Name == "" {
		id.Name = id.ID
	}
	return []reply{{Server: serverID{Name: id.Name, ID: id.ID}, Data: b}}, nil
}

// decodeAll decodes the answers of the servers.
func decodeAll[T any](rs []reply, err error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	out := make([]T, len(rs))
	for i, r := range rs {
		if err := json.Unmarshal(r.Data, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type varz struct {
	Name          string    `json:"server_name"`
	Version       string    `json:"version"`
	Host          string    `json:"host"`
	Port          int       `json:"port"`
	Start         time.Time `json:"start"`
	Now           time.Time `json:"now"`
	Mem           int64     `json:"mem"`
	CPU           float64   `json:"cpu"`
	Cores         int       `json:"cores"`
	Connections   int64     `json:"connections"`
	Total         int64     `json:"total_connections"`
	Routes        int64     `json:"routes"`
	Leafs         int64     `json:"leafnodes"`
	InMsgs        int64     `json:"in_msgs"`
	OutMsgs       int64     `json:"out_msgs"`
	InBytes       int64     `json:"in_bytes"`
	OutBytes      int64     `json:"out_bytes"`
	SlowConsumers int64     `json:"slow_consumers"`
	Subscriptions int64     `json:"subscriptions"`
	Cluster       struct {
		Name string `json:"name"`
	} `json:"cluster"`
	JetStream struct {
		Config *struct {
			MaxMemory  int64  `json:"max_memory"`
			MaxStorage int64  `json:"max_storage"`
			Domain     string `json:"domain"`
		} `json:"config"`
		Stats *struct {
			Memory  int64 `json:"memory"`
			Storage int64 `json:"storage"`
			API     struct {
				Total  int64 `json:"total"`
				Errors int64 `json:"errors"`
			} `json:"api"`
		} `json:"stats"`
	} `json:"jetstream"`
}

func (c *conn) varz(ctx context.Context) ([]varz, error) {
	if c.source() == byHTTP {
		return decodeAll[varz](c.fetch(ctx, "varz"))
	}
	return decodeAll[varz](c.ask(ctx, "$SYS.REQ.SERVER.PING.VARZ", nil))
}

type traffic struct {
	Msgs  int64 `json:"msgs"`
	Bytes int64 `json:"bytes"`
}

type accountStat struct {
	ID            string  `json:"acc"`
	Name          string  `json:"name"`
	Conns         int64   `json:"conns"`
	Leafs         int64   `json:"leafnodes"`
	Total         int64   `json:"total_conns"`
	Subscriptions int64   `json:"num_subscriptions"`
	Sent          traffic `json:"sent"`
	Received      traffic `json:"received"`
	SlowConsumers int64   `json:"slow_consumers"`
}

// accountStats sums the servers.
func (c *conn) accountStats(ctx context.Context) ([]accountStat, error) {
	type statz struct {
		Accounts []accountStat `json:"account_statz"`
	}
	var l []statz
	var err error
	if c.source() == byHTTP {
		l, err = decodeAll[statz](c.fetch(ctx, "accstatz?unused=1"))
	} else {
		l, err = decodeAll[statz](c.ask(ctx, "$SYS.REQ.ACCOUNT.PING.STATZ", map[string]bool{"include_unused": true}))
	}
	if err != nil {
		return nil, err
	}
	sum := map[string]accountStat{}
	for _, s := range l {
		for _, a := range s.Accounts {
			t := sum[a.ID]
			t.ID, t.Name = a.ID, a.Name
			t.Conns += a.Conns
			t.Leafs += a.Leafs
			t.Total += a.Total
			t.Subscriptions += a.Subscriptions
			t.Sent.Msgs += a.Sent.Msgs
			t.Sent.Bytes += a.Sent.Bytes
			t.Received.Msgs += a.Received.Msgs
			t.Received.Bytes += a.Received.Bytes
			t.SlowConsumers += a.SlowConsumers
			sum[a.ID] = t
		}
	}
	var out []accountStat
	for _, k := range sortedKeys(sum) {
		out = append(out, sum[k])
	}
	return out, nil
}

func (c *conn) ServerStats(ctx context.Context) (*db.ServerStats, error) {
	st := &db.ServerStats{Version: c.ServerVersion(), Host: c.nc.ConnectedAddr(), Counters: map[string]float64{}}
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	if c.source() == byAccount {
		l, err := c.accountStats(ctx)
		if err != nil {
			return nil, err
		}
		st.Role = "account " + c.acc
		var a accountStat
		if len(l) > 0 {
			a = l[0]
		}
		st.Counters["Messages from clients"], st.Counters["Messages to clients"] = float64(a.Received.Msgs), float64(a.Sent.Msgs)
		st.Counters["net.bytesIn"], st.Counters["net.bytesOut"] = float64(a.Received.Bytes), float64(a.Sent.Bytes)
		st.Gauges = [][2]string{{"Connections", n(a.Conns)}, {"Subscriptions", n(a.Subscriptions)}, {"Slow consumers", n(a.SlowConsumers)}}
		if ai, err := c.accountInfo(ctx); err == nil {
			st.Gauges = append(st.Gauges, [2]string{"Streams", n(ai.Streams)}, [2]string{"Consumers", n(ai.Consumers)},
				[2]string{"Stored on disk", db.HumanBytes(ai.Storage)}, [2]string{"Stored in memory", db.HumanBytes(ai.Memory)})
		}
		st.Gauges = append(st.Gauges, [2]string{"Seen", "only the account " + c.acc})
		return st, nil
	}
	vs, err := c.varz(ctx)
	if err != nil {
		return nil, err
	}
	var s varz
	var disk, mem, api, apiErrors int64
	for _, v := range vs {
		if s.Start.IsZero() || v.Start.Before(s.Start) {
			s.Start, s.Now = v.Start, v.Now
		}
		s.Mem += v.Mem
		s.CPU += v.CPU
		s.Connections += v.Connections
		s.Subscriptions += v.Subscriptions
		s.SlowConsumers += v.SlowConsumers
		s.InMsgs += v.InMsgs
		s.OutMsgs += v.OutMsgs
		s.InBytes += v.InBytes
		s.OutBytes += v.OutBytes
		if js := v.JetStream.Stats; js != nil {
			disk += js.Storage
			mem += js.Memory
			api += js.API.Total
			apiErrors += js.API.Errors
		}
	}
	st.Uptime = int64(s.Now.Sub(s.Start) / time.Second)
	switch {
	case len(vs) > 1:
		st.Role = fmt.Sprintf("%d servers", len(vs))
	case c.source() == byHTTP:
		st.Role = "server " + vs[0].Name + " only"
	case len(vs) == 1:
		st.Role = "server " + vs[0].Name
	}
	st.Counters["Messages from clients"], st.Counters["Messages to clients"] = float64(s.InMsgs), float64(s.OutMsgs)
	st.Counters["JetStream API calls"], st.Counters["JetStream API errors"] = float64(api), float64(apiErrors)
	st.Counters["net.bytesIn"], st.Counters["net.bytesOut"] = float64(s.InBytes), float64(s.OutBytes)
	st.Gauges = [][2]string{{"Connections", n(s.Connections)}, {"Subscriptions", n(s.Subscriptions)}, {"Slow consumers", n(s.SlowConsumers)},
		{"Memory", db.HumanBytes(s.Mem)}, {"CPU", fmt.Sprintf("%.1f%%", s.CPU)}, {"Stored on disk", db.HumanBytes(disk)}, {"Stored in memory", db.HumanBytes(mem)}}
	return st, nil
}

type connInfo struct {
	server  serverID
	CID     uint64    `json:"cid"`
	Kind    string    `json:"kind"`
	Type    string    `json:"type"`
	IP      string    `json:"ip"`
	Port    int       `json:"port"`
	Start   time.Time `json:"start"`
	Last    time.Time `json:"last_activity"`
	RTT     string    `json:"rtt"`
	Uptime  string    `json:"uptime"`
	Pending int64     `json:"pending_bytes"`
	InMsgs  int64     `json:"in_msgs"`
	OutMsgs int64     `json:"out_msgs"`
	Subs    int64     `json:"subscriptions"`
	Name    string    `json:"name"`
	Lang    string    `json:"lang"`
	Version string    `json:"version"`
	User    string    `json:"authorized_user"`
	Account string    `json:"account"`
	List    []string  `json:"subscriptions_list"`
	now     time.Time
}

const connLimit = 1024 // per server, the most recently active ones

// connections lists the clients; own: of the account of the user only.
func (c *conn) connections(ctx context.Context, own bool) (out []connInfo, total int, err error) {
	var rs []reply
	req := map[string]any{"auth": true, "subscriptions": true, "limit": connLimit, "sort": "last"}
	switch src := c.source(); {
	case own || src == byAccount:
		rs, err = c.ask(ctx, "$SYS.REQ.ACCOUNT.PING.CONNZ", req)
	case src == byHTTP:
		rs, err = c.fetch(ctx, fmt.Sprintf("connz?auth=1&subs=1&limit=%d&sort=last", connLimit))
	default:
		rs, err = c.ask(ctx, "$SYS.REQ.SERVER.PING.CONNZ", req)
	}
	if err != nil {
		return nil, 0, err
	}
	for _, r := range rs {
		var z struct {
			Now   time.Time  `json:"now"`
			Total int        `json:"total"`
			Conns []connInfo `json:"connections"`
		}
		if err := json.Unmarshal(r.Data, &z); err != nil {
			return nil, 0, err
		}
		total += z.Total
		for _, ci := range z.Conns {
			ci.server, ci.now = r.Server, z.Now
			out = append(out, ci)
		}
	}
	return out, total, nil
}

func (*conn) OperationTitles() []string {
	return []string{"connection", "client", "account", "idle", "address", "name", "activity"}
}

// Operations lists the connections of the clients: the ones active in the
// last seconds, or all of them.
func (c *conn) Operations(ctx context.Context, all bool) ([]db.Operation, error) {
	l, _, err := c.operations(ctx, all)
	return l, err
}

// operations also tells how many connections there are.
func (c *conn) operations(ctx context.Context, all bool) ([]db.Operation, int, error) {
	l, total, err := c.connections(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	var out []db.Operation
	for _, ci := range l {
		idle := max(int64(ci.now.Sub(ci.Last)/time.Second), 0)
		if !all && idle > 5 {
			continue
		}
		desc := ci.Name
		if ci.User != "" {
			desc = strings.TrimSpace(desc + " user " + ci.User)
		}
		lib := strings.TrimSpace(ci.Lang + " " + ci.Version)
		if lib == "" {
			lib = ci.Type
		}
		act := fmt.Sprintf("up %s, %d subscription(s), %d msgs in, %d out", ci.Uptime, ci.Subs, ci.InMsgs, ci.OutMsgs)
		if ci.Pending > 0 {
			act += ", " + db.HumanBytes(ci.Pending) + " waiting to be sent"
		}
		if ci.RTT != "" {
			act += ", rtt " + ci.RTT
		}
		if len(ci.List) > 0 {
			subs := strings.Join(ci.List[:min(len(ci.List), 20)], " ")
			act += ": " + subs
		}
		out = append(out, db.Operation{ID: strconv.FormatUint(ci.CID, 10) + "@" + ci.server.Name, Op: lib, NS: ci.Account,
			Client: net.JoinHostPort(ci.IP, strconv.Itoa(ci.Port)), Desc: desc, Seconds: idle, Command: act})
	}
	return out, total, nil
}

// KillStatement: only the system account can close a connection.
func (c *conn) KillStatement(id string) string {
	cid, server, ok := strings.Cut(id, "@")
	if !ok || !c.system {
		return ""
	}
	return command("server", "request", "kick", cid, server)
}

// kick closes the connection of a client; server is a name or an id.
func (c *conn) kick(ctx context.Context, cid uint64, server string) error {
	rs, err := c.ask(ctx, "$SYS.REQ.SERVER.PING.IDZ", nil)
	if err != nil {
		return err
	}
	for _, r := range rs {
		if id := r.Server; id.ID == server || id.Name == server {
			res, err := c.ask(ctx, "$SYS.REQ.SERVER."+id.ID+".KICK", map[string]uint64{"cid": cid})
			if err != nil {
				return err
			}
			if len(res) == 0 {
				return errors.New("the server did not answer")
			}
			return nil
		}
	}
	return &db.Error{Msg: "there is no server " + server}
}

// Channels lists the subjects with subscribers in the account of the user.
func (c *conn) Channels(ctx context.Context) ([]db.LiveChannel, error) {
	l, _, err := c.connections(ctx, true)
	if err != nil {
		return nil, err
	}
	count := map[string]int64{}
	for _, ci := range l {
		for _, s := range ci.List {
			if !c.internal(s) && !strings.HasPrefix(s, "_") {
				count[s]++
			}
		}
	}
	var out []db.LiveChannel
	for _, k := range sortedKeys(count) {
		out = append(out, db.LiveChannel{Name: k, Subscribers: count[k]})
	}
	return out, nil
}

const (
	repServers   = "Servers"
	repAccounts  = "Accounts"
	repJetStream = "JetStream"
	repReplicas  = "Replicas"
	repRoutes    = "Routes"
	repUser      = "This user"
)

func (c *conn) ReportNames() []string {
	return []string{repServers, repAccounts, repJetStream, repReplicas, repRoutes, repUser}
}

func bytesCol(name string) db.Column { return textCol(name) }

func limit(n int64, human bool) string {
	switch {
	case n < 0:
		return "unlimited"
	case human:
		return db.HumanBytes(n)
	}
	return strconv.FormatInt(n, 10)
}

func (c *conn) Report(ctx context.Context, name string) (*db.Report, error) {
	r := &db.Report{Name: name}
	src := c.source()
	switch name {
	case repServers:
		if src == byAccount {
			r.Columns = []db.Column{nameCol("name"), textCol("value")}
			r.Note = "Only the server of this connection is known. " + monitorHelp
			r.Rows = []db.Row{{"server", c.nc.ConnectedServerName()}, {"address", c.nc.ConnectedAddr()}, {"version", c.nc.ConnectedServerVersion()},
				{"cluster", c.nc.ConnectedClusterName()}, {"max payload", db.HumanBytes(c.nc.MaxPayload())}, {"announced servers", strings.Join(c.nc.DiscoveredServers(), " ")}}
			return r, nil
		}
		vs, err := c.varz(ctx)
		if err != nil {
			return nil, err
		}
		if src == byHTTP {
			r.Note = "The monitoring port tells about its own server only."
		}
		r.Columns = []db.Column{textCol("server"), textCol("version"), textCol("cluster"), textCol("uptime"), intCol("connections"), intCol("subscriptions"),
			intCol("slow consumers"), bytesCol("memory"), textCol("cpu"), intCol("msgs in"), intCol("msgs out"), textCol("jetstream disk"), textCol("jetstream memory"),
			textCol("domain")}
		for _, v := range vs {
			row := db.Row{v.Name, v.Version, v.Cluster.Name, db.FormatTTL(v.Now.Sub(v.Start)), v.Connections, v.Subscriptions, v.SlowConsumers,
				db.HumanBytes(v.Mem), fmt.Sprintf("%.1f%% of %d cores", v.CPU, v.Cores), v.InMsgs, v.OutMsgs, "off", "off", nil}
			if js := v.JetStream; js.Stats != nil && js.Config != nil {
				row[11] = db.HumanBytes(js.Stats.Storage) + " of " + db.HumanBytes(js.Config.MaxStorage)
				row[12] = db.HumanBytes(js.Stats.Memory) + " of " + db.HumanBytes(js.Config.MaxMemory)
				row[13] = js.Config.Domain
			}
			r.Rows = append(r.Rows, row)
		}
	case repAccounts:
		l, err := c.accountStats(ctx)
		if err != nil {
			return nil, err
		}
		if src == byAccount {
			r.Note = "Only the account of this user. " + monitorHelp
		}
		r.Columns = []db.Column{textCol("account"), textCol("id"), intCol("connections"), intCol("leaf nodes"), intCol("subscriptions"), intCol("msgs in"),
			bytesCol("bytes in"), intCol("msgs out"), bytesCol("bytes out"), intCol("slow consumers")}
		for _, a := range l {
			r.Rows = append(r.Rows, db.Row{a.Name, a.ID, a.Conns, a.Leafs, a.Subscriptions, a.Received.Msgs, db.HumanBytes(a.Received.Bytes), a.Sent.Msgs,
				db.HumanBytes(a.Sent.Bytes), a.SlowConsumers})
		}
	case repJetStream:
		if src != byAccount {
			return c.jetStreamReport(ctx, r)
		}
		ai, err := c.accountInfo(ctx)
		if err != nil {
			if noJetStream(err) {
				r.Note = "JetStream is not enabled for the account of this user."
				return r, nil
			}
			return nil, err
		}
		r.Note = "Use and limits of the account " + c.acc + "."
		r.Columns = []db.Column{textCol("tier"), textCol("disk"), textCol("disk limit"), textCol("memory"), textCol("memory limit"), intCol("streams"),
			textCol("streams limit"), intCol("consumers"), textCol("consumers limit")}
		add := func(name string, disk, mem, streams, consumers int64, l limits) {
			r.Rows = append(r.Rows, db.Row{name, db.HumanBytes(disk), limit(l.MaxStorage, true), db.HumanBytes(mem), limit(l.MaxMemory, true), streams,
				limit(l.MaxStreams, false), consumers, limit(l.MaxConsumers, false)})
		}
		if len(ai.Tiers) == 0 {
			add("all", ai.Storage, ai.Memory, ai.Streams, ai.Consumers, ai.Limits)
		}
		for _, k := range sortedKeys(ai.Tiers) {
			t := ai.Tiers[k]
			add(k, t.Storage, t.Memory, t.Streams, t.Consumers, t.Limits)
		}
	case repReplicas:
		return c.replicasReport(ctx, r)
	case repRoutes:
		return c.routesReport(ctx, r)
	case repUser:
		u, err := c.userInfo(ctx)
		if err != nil {
			return nil, err
		}
		r.Columns = []db.Column{nameCol("name"), textCol("value")}
		r.Rows = []db.Row{{"user", u.User}, {"account", u.Account}}
		if u.Expires > 0 {
			r.Rows = append(r.Rows, db.Row{"expires in", db.FormatTTL(time.Duration(u.Expires))})
		}
		type rule struct{ Allow, Deny []string }
		var p struct {
			Publish, Subscribe rule
		}
		if len(u.Permissions) > 0 && json.Unmarshal(u.Permissions, &p) == nil {
			for _, x := range []struct {
				name string
				l    []string
			}{{"may publish on", p.Publish.Allow}, {"may not publish on", p.Publish.Deny}, {"may subscribe to", p.Subscribe.Allow}, {"may not subscribe to", p.Subscribe.Deny}} {
				for _, s := range x.l {
					r.Rows = append(r.Rows, db.Row{x.name, s})
				}
			}
		} else {
			r.Note = "No permission limits this user inside its account."
		}
		if src == bySystem {
			r.Note = "A user of the system account: it sees the servers, not the streams nor the messages of the other accounts."
		}
	default:
		return nil, db.ErrNotSupported
	}
	return r, nil
}

type jsz struct {
	Disabled  bool   `json:"disabled"`
	Memory    int64  `json:"memory"`
	Storage   int64  `json:"storage"`
	Streams   int64  `json:"streams"`
	Consumers int64  `json:"consumers"`
	Messages  int64  `json:"messages"`
	Assets    int64  `json:"ha_assets"`
	ID        string `json:"server_id"`
	Meta      *struct {
		Leader string `json:"leader"`
	} `json:"meta_cluster"`
	Accounts []struct {
		Name    string `json:"name"`
		Memory  int64  `json:"memory"`
		Storage int64  `json:"storage"`
		Streams []struct {
			Name    string       `json:"name"`
			Cluster *clusterInfo `json:"cluster"`
			State   struct {
				Messages int64 `json:"messages"`
				Bytes    int64 `json:"bytes"`
			} `json:"state"`
		} `json:"stream_detail"`
	} `json:"account_details"`
}

func (c *conn) jsz(ctx context.Context, streams bool) ([]reply, []jsz, error) {
	var rs []reply
	var err error
	if c.source() == byHTTP {
		page := "jsz?accounts=1"
		if streams {
			page += "&streams=1"
		}
		rs, err = c.fetch(ctx, page)
	} else {
		rs, err = c.ask(ctx, "$SYS.REQ.SERVER.PING.JSZ", map[string]any{"accounts": true, "streams": streams, "limit": 1024})
	}
	l, err := decodeAll[jsz](rs, err)
	return rs, l, err
}

func (c *conn) jetStreamReport(ctx context.Context, r *db.Report) (*db.Report, error) {
	rs, l, err := c.jsz(ctx, false)
	if err != nil {
		return nil, err
	}
	r.Columns = []db.Column{textCol("server"), textCol("account"), textCol("disk"), textCol("memory"), intCol("streams"), intCol("consumers"), intCol("messages"),
		intCol("replicated assets")}
	for i, z := range l {
		if z.Disabled {
			r.Rows = append(r.Rows, db.Row{rs[i].Server.Name, "JetStream is off", nil, nil, nil, nil, nil, nil})
			continue
		}
		r.Rows = append(r.Rows, db.Row{rs[i].Server.Name, "(all)", db.HumanBytes(z.Storage), db.HumanBytes(z.Memory), z.Streams, z.Consumers, z.Messages, z.Assets})
		for _, a := range z.Accounts {
			r.Rows = append(r.Rows, db.Row{rs[i].Server.Name, a.Name, db.HumanBytes(a.Storage), db.HumanBytes(a.Memory), nil, nil, nil, nil})
		}
		if z.Meta != nil && z.Meta.Leader != "" {
			r.Note = "Leader of the JetStream cluster: " + z.Meta.Leader + "."
		}
	}
	return r, nil
}

func (c *conn) replicasReport(ctx context.Context, r *db.Report) (*db.Report, error) {
	r.Columns = []db.Column{textCol("account"), textCol("stream"), textCol("leader"), textCol("replicas"), intCol("messages"), textCol("bytes")}
	add := func(acc, name string, ci *clusterInfo, msgs, bytes int64) {
		row := db.Row{acc, name, nil, "not replicated", msgs, db.HumanBytes(bytes)}
		if ci != nil && (ci.Leader != "" || len(ci.Replicas) > 0) {
			row[2] = ci.Leader
			if len(ci.Replicas) > 0 {
				_, row[3], _ = strings.Cut(ci.String(), ", ")
			}
			if ci.Leader == "" {
				row[2] = "NO LEADER"
			}
		}
		r.Rows = append(r.Rows, row)
	}
	if c.source() == byAccount {
		l, err := c.streams(ctx)
		if err != nil {
			if noJetStream(err) {
				r.Note = "JetStream is not enabled for the account of this user."
				return r, nil
			}
			return nil, err
		}
		for _, s := range l {
			if s.silent {
				r.Rows = append(r.Rows, db.Row{c.acc, s.Config.Name, "NOT ANSWERING", nil, nil, nil}[:len(r.Columns)])
				continue
			}
			add(c.acc, s.Config.Name, s.Cluster, int64(s.State.Messages), int64(s.State.Bytes))
		}
		r.Note = "The streams of the account " + c.acc + "."
		return r, nil
	}
	rs, l, err := c.jsz(ctx, true)
	if err != nil {
		return nil, err
	}
	type id struct{ acc, stream string }
	seen := map[id]bool{}
	for pass := range 2 { // the leaders know the replicas
		for i, z := range l {
			for _, a := range z.Accounts {
				for _, s := range a.Streams {
					k := id{a.Name, s.Name}
					leads := s.Cluster == nil || s.Cluster.Leader == "" || s.Cluster.Leader == rs[i].Server.Name
					if seen[k] || pass == 0 && !leads {
						continue
					}
					seen[k] = true
					add(a.Name, s.Name, s.Cluster, s.State.Messages, s.State.Bytes)
				}
			}
		}
	}
	sort.SliceStable(r.Rows, func(i, j int) bool {
		return str(r.Rows[i][0])+"\x00"+str(r.Rows[i][1]) < str(r.Rows[j][0])+"\x00"+str(r.Rows[j][1])
	})
	if len(r.Rows) == 0 {
		r.Note = "There are no streams."
	}
	return r, nil
}

func (c *conn) routesReport(ctx context.Context, r *db.Report) (*db.Report, error) {
	if c.source() == byAccount {
		r.Note = "The routes between the servers are not visible to this user. " + monitorHelp
		return r, nil
	}
	var rs []reply
	var err error
	if c.source() == byHTTP {
		rs, err = c.fetch(ctx, "routez")
	} else {
		rs, err = c.ask(ctx, "$SYS.REQ.SERVER.PING.ROUTEZ", nil)
	}
	type routez struct {
		Routes []struct {
			Name    string `json:"remote_name"`
			IP      string `json:"ip"`
			Port    int    `json:"port"`
			RTT     string `json:"rtt"`
			Uptime  string `json:"uptime"`
			Pending int64  `json:"pending_size"`
			InMsgs  int64  `json:"in_msgs"`
			OutMsgs int64  `json:"out_msgs"`
			Subs    int64  `json:"subscriptions"`
			Account string `json:"account"`
		} `json:"routes"`
	}
	l, err := decodeAll[routez](rs, err)
	if err != nil {
		return nil, err
	}
	r.Columns = []db.Column{textCol("server"), textCol("connected to"), textCol("address"), textCol("account"), textCol("rtt"), textCol("uptime"), intCol("msgs in"),
		intCol("msgs out"), intCol("subscriptions"), textCol("waiting")}
	for i, z := range l {
		for _, x := range z.Routes {
			r.Rows = append(r.Rows, db.Row{rs[i].Server.Name, x.Name, net.JoinHostPort(x.IP, strconv.Itoa(x.Port)), x.Account, x.RTT, x.Uptime, x.InMsgs, x.OutMsgs, x.Subs, db.HumanBytes(x.Pending)})
		}
	}
	if len(r.Rows) == 0 {
		r.Note = "This server is not part of a cluster."
	}
	return r, nil
}
