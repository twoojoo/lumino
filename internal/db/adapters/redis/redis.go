// Package redis is the adapter of Redis and compatible servers (Valkey,
// Dragonfly, KeyDB, managed services): standalone, Sentinel and Cluster.
// The numbered databases are the schema level and are opened as a whole
// by the key browser (keys.go); the console language is redis-cli's
// (parse.go), classified by classes.go.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"
	"github.com/redis/go-redis/v9/maintnotifications"

	"github.com/twoojoo/lumino/internal/db"
)

func init() {
	redis.SetLogger(&logging.VoidLogger{})
	db.Register(Driver{id: "redis", name: "Redis", schemes: []string{"redis", "rediss"}})
	db.Register(Driver{id: "valkey", name: "Valkey", schemes: []string{"valkey", "valkeys"}})
	db.Register(Driver{id: "dragonfly", name: "Dragonfly", schemes: []string{"dragonfly", "dragonflys"}})
}

// Driver opens connections to Redis-compatible servers.
type Driver struct {
	id, name string
	schemes  []string
}

const (
	defaultPort  = 6379
	sentinelPort = 26379

	paramTopology = "topology" // "" (detected) | standalone | cluster | sentinel
	paramMaster   = "masterName"
)

// Transactions stays false: MULTI queues commands without showing their
// replies and can't be rolled back once run, so consoles have no manual
// mode (MULTI/EXEC typed by hand work). Read-only sessions are enforced by
// the adapter, not by the server.
var caps = db.Capabilities{Schemas: true, Cancel: true, TLS: true}

func (d Driver) Info() db.Info {
	return db.Info{
		ID: d.id, Name: d.name, DefaultPort: defaultPort, DefaultDB: "0",
		DatabaseLabel: "Database number",
		Fields:        []db.Field{db.FieldHost, db.FieldPort, db.FieldDatabase, db.FieldUser, db.FieldPassword},
		Caps:          caps,
		Schemes:       d.schemes,
		DialectName:   "redis",
		Folders:       []db.ObjectType{},
		Choices: []db.Choice{{Param: paramTopology, Label: "Topology",
			Hint:   "Cluster and Sentinel take several hosts (host:port, comma-separated). Sentinel: add masterName=… to the parameters when it watches several masters.",
			Values: []string{"", "standalone", "cluster", "sentinel"},
			Labels: []string{"Detect", "Standalone", "Cluster", "Sentinel"}}},
	}
}

// DialsTunnel: the nodes of clusters and the masters announced by
// sentinels are all reached through the SSH bastion.
func (Driver) DialsTunnel() bool { return true }

// ParseURL reads redis://user:password@host:port/db (rediss: with TLS;
// several hosts are a cluster or its sentinels).
func (d Driver) ParseURL(s string) (db.Config, bool, error) {
	var cfg db.Config
	scheme, rest, ok := strings.Cut(strings.TrimSpace(s), "://")
	scheme = strings.ToLower(scheme)
	if !ok || scheme != d.schemes[0] && scheme != d.schemes[1] {
		return cfg, false, nil
	}
	cfg.Driver = d.id
	if scheme == d.schemes[1] {
		cfg.TLS.Mode = "verify-full"
	}
	rest, query, _ := strings.Cut(rest, "?")
	rest, path, _ := strings.Cut(rest, "/")
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		user, pass, hasPass := strings.Cut(rest[:i], ":")
		var err error
		if cfg.User, err = url.PathUnescape(user); err != nil {
			return cfg, true, fmt.Errorf("user: %w", err)
		}
		if hasPass {
			if cfg.Password, err = url.PathUnescape(pass); err != nil {
				return cfg, true, fmt.Errorf("password: %w", err)
			}
		}
		rest = rest[i+1:]
	}
	cfg.Host = rest
	if !strings.Contains(rest, ",") {
		if h, p, err := net.SplitHostPort(rest); err == nil {
			n, err := strconv.Atoi(p)
			if err != nil {
				return cfg, true, fmt.Errorf("invalid port %q", p)
			}
			cfg.Host, cfg.Port = h, n
		}
	}
	if cfg.Host == "" {
		return cfg, true, errors.New("the URL names no host")
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return cfg, true, err
	}
	cfg.Database = strings.Trim(path, "/")
	if v := q.Get("db"); v != "" && cfg.Database == "" {
		cfg.Database = v
	}
	if cfg.Database != "" {
		if _, err := dbIndex(cfg.Database); err != nil {
			return cfg, true, err
		}
	}
	for _, k := range []string{paramTopology, paramMaster} {
		if v := q.Get(k); v != "" {
			if cfg.Params == nil {
				cfg.Params = map[string]string{}
			}
			cfg.Params[k] = v
		}
	}
	return cfg, true, nil
}

// dbIndex reads a database number, or its schema name ("db3").
func dbIndex(s string) (int, error) {
	t := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "db")
	if t == "" && strings.TrimSpace(s) == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(t)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid database number %q", s)
	}
	return n, nil
}

func dbName(n int) string { return "db" + strconv.Itoa(n) }

// addrs lists the configured nodes.
func addrs(cfg *db.Config, defPort int) []string {
	if h := strings.TrimSpace(cfg.Host); strings.HasPrefix(h, "/") {
		return []string{h} // unix socket
	}
	var out []string
	for _, h := range strings.Split(cfg.Host, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(h); err != nil {
			p := cfg.Port
			if p == 0 {
				p = defPort
			}
			h = net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(p))
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		p := cfg.Port
		if p == 0 {
			p = defPort
		}
		out = []string{net.JoinHostPort("127.0.0.1", strconv.Itoa(p))}
	}
	return out
}

// tracker remembers the open sockets of a client, to break them when a
// command is cancelled (a blocked read doesn't see its context).
type tracker struct {
	mx    sync.Mutex
	conns map[net.Conn]bool
}

type trackedConn struct {
	net.Conn
	t *tracker
}

func (c *trackedConn) Close() error {
	c.t.mx.Lock()
	delete(c.t.conns, c.Conn)
	c.t.mx.Unlock()
	return c.Conn.Close()
}

func (t *tracker) add(c net.Conn) net.Conn {
	t.mx.Lock()
	defer t.mx.Unlock()
	if t.conns == nil {
		t.conns = map[net.Conn]bool{}
	}
	t.conns[c] = true
	return &trackedConn{c, t}
}

func (t *tracker) closeAll() {
	t.mx.Lock()
	defer t.mx.Unlock()
	for c := range t.conns {
		c.Close()
	}
	t.conns = nil
}

// conn is an open connection: a client per database, sessions with a
// client of their own.
type conn struct {
	drv      Driver
	cfg      db.Config
	tls      *tls.Config
	mode     string // standalone | cluster | sentinel
	nodes    []string
	master   string // sentinel
	sentUser string
	sentPass string
	database int
	product  string // Redis, Valkey, Dragonfly, KeyDB
	version  string
	major    int
	minor    int
	lang     *language

	mx      sync.Mutex
	clients map[int]redis.UniversalClient
	closed  bool // the clients made from now on are closed
}

// dialer opens the sockets: directly or through the SSH tunnel, then TLS.
func (c *conn) dialer(t *tracker) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "/") {
			network = "unix"
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var nc net.Conn
		var err error
		if c.cfg.Dial != nil && network != "unix" {
			nc, err = c.cfg.Dial(ctx, network, addr)
		} else {
			d := net.Dialer{KeepAlive: 30 * time.Second}
			nc, err = d.DialContext(ctx, network, addr)
		}
		if err != nil {
			return nil, err
		}
		if t != nil {
			nc = t.add(nc)
		}
		if c.tls == nil {
			return nc, nil
		}
		tc := c.tls.Clone()
		if tc.ServerName == "" && !tc.InsecureSkipVerify {
			// verify-full: each node has its own name
			tc.ServerName, _, _ = net.SplitHostPort(addr)
		}
		s := tls.Client(nc, tc)
		if err := s.HandshakeContext(ctx); err != nil {
			nc.Close()
			return nil, err
		}
		return s, nil
	}
}

// newClient builds a client. Sessions (t != nil) have one connection and
// no time limit; nothing retries by itself: a write whose reply was lost
// must not run twice.
func (c *conn) newClient(n int, mode string, t *tracker) redis.UniversalClient {
	pool, read := 6, time.Duration(60)*time.Second
	if t != nil {
		pool, read = 1, -1
	}
	quiet := &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	switch mode {
	case "cluster":
		return redis.NewClusterClient(&redis.ClusterOptions{
			Addrs: c.nodes, Username: c.cfg.User, Password: c.cfg.Password, Protocol: 2, Dialer: c.dialer(t),
			MaxRetries: -1, MaxRedirects: 5, PoolSize: pool, ReadTimeout: read, ContextTimeoutEnabled: true,
			DisableIdentity: true, DisableRoutingPolicies: true, MaintNotificationsConfig: quiet,
		})
	case "sentinel":
		return redis.NewFailoverClient(&redis.FailoverOptions{
			MasterName: c.master, SentinelAddrs: c.nodes, SentinelUsername: c.sentUser, SentinelPassword: c.sentPass,
			Username: c.cfg.User, Password: c.cfg.Password, DB: n, Protocol: 2, Dialer: c.dialer(t),
			MaxRetries: -1, PoolSize: pool, ReadTimeout: read, ContextTimeoutEnabled: true, DisableIdentity: true,
		})
	}
	return redis.NewClient(&redis.Options{
		Addr: c.nodes[0], Username: c.cfg.User, Password: c.cfg.Password, DB: n, Protocol: 2, Dialer: c.dialer(t),
		MaxRetries: -1, PoolSize: pool, ReadTimeout: read, ContextTimeoutEnabled: true, DisableIdentity: true,
		MaintNotificationsConfig: quiet,
	})
}

// client is the shared client of a database.
func (c *conn) client(n int) redis.UniversalClient {
	c.mx.Lock()
	defer c.mx.Unlock()
	cl := c.clients[n]
	if cl == nil {
		cl = c.newClient(n, c.mode, nil)
		if c.closed { // what still runs must fail, not connect again
			cl.Close()
		}
		c.clients[n] = cl
	}
	return cl
}

// clientFor is client for a schema name.
func (c *conn) clientFor(schema string) (redis.UniversalClient, error) {
	n := c.database
	if schema != "" {
		var err error
		if n, err = dbIndex(schema); err != nil {
			return nil, err
		}
	}
	if c.mode == "cluster" && n != 0 {
		return nil, errors.New("a cluster only has database 0")
	}
	return c.client(n), nil
}

func (d Driver) Open(ctx context.Context, cfg *db.Config) (db.Conn, error) {
	c := &conn{drv: d, cfg: *cfg, clients: map[int]redis.UniversalClient{}, mode: cfg.Param(paramTopology)}
	var err error
	if c.database, err = dbIndex(cfg.Database); err != nil {
		return nil, err
	}
	if c.tls, err = cfg.TLS.TLS(""); err != nil {
		return nil, err
	}
	defPort := defaultPort
	if c.mode == "sentinel" {
		defPort = sentinelPort
	}
	c.nodes = addrs(cfg, defPort)
	switch c.mode {
	case "", "standalone", "cluster", "sentinel":
	default:
		return nil, fmt.Errorf("unknown topology %q (standalone, cluster or sentinel)", c.mode)
	}
	if c.mode == "" {
		if c.mode, err = c.detect(ctx); err != nil {
			return nil, err
		}
	}
	if c.mode == "sentinel" {
		if err := c.findMaster(ctx); err != nil {
			return nil, err
		}
	}
	if c.mode == "cluster" && c.database != 0 {
		return nil, errors.New("a cluster only has database 0")
	}
	if err := c.probe(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// detect asks the first reachable node what it is.
func (c *conn) detect(ctx context.Context) (string, error) {
	var first error
	all := c.nodes
	defer func() { c.nodes = all }()
	for _, n := range all {
		c.nodes = []string{n}
		cl := c.newClient(0, "standalone", nil)
		info, err := cl.Info(ctx, "server").Result()
		cl.Close()
		if err != nil {
			if isDenied(err) { // INFO not allowed to this user
				if len(all) > 1 {
					return "cluster", nil
				}
				return "standalone", nil
			}
			if first == nil {
				first = c.mapError(err)
			}
			continue
		}
		switch m := infoMap(info)["redis_mode"]; m {
		case "cluster", "sentinel":
			return m, nil
		}
		if len(all) > 1 {
			return "", fmt.Errorf("%s is a standalone server: several hosts need a cluster or its sentinels", n)
		}
		return "standalone", nil
	}
	return "", first
}

// findMaster checks the sentinels: with the credentials of the server
// when they want some, and picks the master when there is only one.
func (c *conn) findMaster(ctx context.Context) error {
	want := c.cfg.Param(paramMaster)
	var first error
	for _, n := range c.nodes {
		for _, auth := range []bool{false, true} {
			user, pass := "", ""
			if auth {
				if c.cfg.Password == "" {
					break
				}
				user, pass = c.cfg.User, c.cfg.Password
			}
			sc := redis.NewSentinelClient(&redis.Options{Addr: n, Username: user, Password: pass, Protocol: 2, MaxRetries: -1,
				Dialer: c.dialer(nil), DisableIdentity: true, ContextTimeoutEnabled: true,
				MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}})
			ms, err := sc.Masters(ctx).Result()
			sc.Close()
			if err != nil {
				if first == nil || auth {
					first = fmt.Errorf("sentinel %s: %w", n, c.mapError(err))
				}
				if strings.HasPrefix(err.Error(), "NOAUTH") {
					continue
				}
				break
			}
			var names []string
			for _, m := range ms {
				if kv, ok := m.([]any); ok {
					for i := 0; i+1 < len(kv); i += 2 {
						if kv[i] == "name" {
							names = append(names, fmt.Sprint(kv[i+1]))
						}
					}
				}
			}
			sort.Strings(names)
			for _, m := range names {
				if m == want || want == "" && len(names) == 1 {
					c.master, c.sentUser, c.sentPass = m, user, pass
					return nil
				}
			}
			if want != "" {
				return fmt.Errorf("the sentinel doesn't watch a master named %q (it has: %s)", want, strings.Join(names, ", "))
			}
			return fmt.Errorf("the sentinel watches %d masters (%s): set the parameter %s", len(names), strings.Join(names, ", "), paramMaster)
		}
	}
	return first
}

// probe checks the connection and reads the server version.
func (c *conn) probe(ctx context.Context) error {
	cl := c.client(c.database)
	if err := cl.Ping(ctx).Err(); err != nil && !isDenied(err) {
		return c.mapError(err)
	}
	c.product = c.drv.name
	info, err := cl.Info(ctx, "server").Result()
	if err != nil && !isDenied(err) {
		return c.mapError(err)
	}
	m := infoMap(info)
	c.version = m["redis_version"]
	switch {
	case m["valkey_version"] != "":
		c.product, c.version = "Valkey", m["valkey_version"]
	case m["dragonfly_version"] != "":
		c.product, c.version = "Dragonfly", strings.TrimPrefix(strings.TrimPrefix(m["dragonfly_version"], "df-"), "v")
	case strings.Contains(strings.ToLower(m["executable"]), "keydb"):
		c.product = "KeyDB"
	case m["redis_version"] != "" && m["server_name"] == "":
		c.product = "Redis"
	}
	// the level of the Redis commands the server knows
	p := strings.SplitN(m["redis_version"], ".", 3)
	if len(p) >= 2 {
		c.major, _ = strconv.Atoi(p[0])
		c.minor, _ = strconv.Atoi(p[1])
		if c.major < 6 {
			return fmt.Errorf("%s %s is not supported (6.0 or newer needed)", c.product, c.version)
		}
	}
	c.lang = &language{c: c}
	if infos, err := cl.Command(ctx).Result(); err == nil {
		c.lang.server, c.lang.keyless, c.lang.firstKey = map[string]bool{}, map[string]bool{}, map[string]int{}
		for n, ci := range infos {
			n = strings.ToLower(n)
			w := false
			movable := false
			for _, f := range ci.Flags {
				w = w || f == "write"
				movable = movable || f == "movablekeys"
			}
			c.lang.server[n] = ci.ReadOnly && !w
			c.lang.keyless[n] = ci.FirstKeyPos == 0 && !movable
			c.lang.firstKey[n] = int(ci.FirstKeyPos)
			c.lang.names = append(c.lang.names, n)
		}
	}
	return nil
}

// since reports whether the server has the commands of a Redis version.
func (c *conn) since(major, minor int) bool {
	return c.major > major || c.major == major && c.minor >= minor
}

func (c *conn) Info() db.Info         { return c.drv.Info() }
func (c *conn) Caps() db.Capabilities { return caps }
func (c *conn) Language() db.Language { return c.lang }
func (c *conn) Catalog() db.Catalog   { return &catalog{c} }

func (c *conn) ServerVersion() string {
	s := strings.TrimSpace(c.product + " " + c.version)
	switch c.mode {
	case "cluster":
		s += " Cluster"
	case "sentinel":
		s += " (" + c.master + ")"
	}
	return s
}

func (c *conn) Ping(ctx context.Context) error {
	return c.mapError(c.client(c.database).Ping(ctx).Err())
}

func (c *conn) Close() error {
	c.mx.Lock()
	defer c.mx.Unlock()
	var err error
	for _, cl := range c.clients {
		err = errors.Join(err, cl.Close())
	}
	c.clients, c.closed = map[int]redis.UniversalClient{}, true
	return err
}

func (c *conn) Session(ctx context.Context) (db.Session, error) {
	s := &session{c: c, database: c.database}
	for _, st := range split(c.cfg.InitSQL) {
		res, err := s.Execute(ctx, st.Text)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("init script %q: %w", st.Text, err)
		}
		res.Close()
	}
	return s, nil
}

// masters are the clients of the nodes holding the data, by address.
func (c *conn) masters(ctx context.Context, cl redis.UniversalClient) ([]*redis.Client, error) {
	switch x := cl.(type) {
	case *redis.ClusterClient:
		var mx sync.Mutex
		var out []*redis.Client
		err := x.ForEachMaster(ctx, func(_ context.Context, n *redis.Client) error {
			mx.Lock()
			out = append(out, n)
			mx.Unlock()
			return nil
		})
		sort.Slice(out, func(i, j int) bool { return out[i].Options().Addr < out[j].Options().Addr })
		return out, err
	case *redis.Client:
		return []*redis.Client{x}, nil
	}
	return nil, errors.New("unexpected client")
}

// isDenied reports an ACL refusal.
func isDenied(err error) bool { return err != nil && strings.HasPrefix(err.Error(), "NOPERM") }

// mapError converts client errors to *db.Error.
func (c *conn) mapError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var de *db.Error
	if errors.As(err, &de) {
		return err
	}
	var re redis.Error
	if !errors.As(err, &re) {
		if errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed) {
			return &db.Error{Msg: "the server closed the connection", Err: err}
		}
		return &db.Error{Msg: err.Error(), Err: err}
	}
	msg := re.Error()
	e := &db.Error{Msg: msg, Err: err}
	if code, rest, ok := strings.Cut(msg, " "); ok && code == strings.ToUpper(code) {
		e.Code, e.Msg = code, rest
	}
	switch e.Code {
	case "NOAUTH":
		if c.cfg.Password == "" {
			e.Err = errors.Join(db.ErrPasswordRequired, err)
		}
	case "CROSSSLOT":
		e.Hint = "In a cluster a command can only use keys of the same slot: give them a common {hash tag}."
	case "READONLY":
		e.Hint = "This server is a replica: connect to its master to write."
	}
	return e
}

// infoMap reads the key:value lines of INFO.
func infoMap(s string) map[string]string {
	m := map[string]string{}
	for _, l := range strings.Split(s, "\n") {
		if k, v, ok := strings.Cut(strings.TrimRight(l, "\r"), ":"); ok && !strings.HasPrefix(l, "#") {
			m[k] = v
		}
	}
	return m
}
