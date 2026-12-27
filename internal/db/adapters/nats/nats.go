// Package nats is the adapter of NATS servers: core messaging, JetStream
// streams and consumers, key-value buckets and object stores. The console
// language is a subset of the nats command line tool (commands.go).
//
// Reading never consumes messages nor touches the consumers of the user:
// streams are read with the direct and message get APIs (api.go). Only the
// listing of a bucket or of an object store uses a consumer of its own,
// without payloads for buckets, on streams that keep their messages.
package nats

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/twoojoo/lumino/internal/db"
)

func init() { db.Register(Driver{}) }

// Driver opens connections to NATS servers.
type Driver struct{}

const (
	defaultPort = 4222

	paramAuth     = "auth" // "" (user and password) | token | nkey | creds
	paramCreds    = "credsFile"
	paramDomain   = "domain"
	paramMonitor  = "monitorURL"
	paramTLSFirst = "tlsFirst"
	paramInbox    = "inboxPrefix"
)

// There are no transactions, and no read-only sessions on the server:
// the adapter refuses the commands that write.
var caps = db.Capabilities{Cancel: true, TLS: true}

func (Driver) Info() db.Info {
	return db.Info{
		ID: "nats", Name: "NATS", DefaultPort: defaultPort,
		Fields:      []db.Field{db.FieldHost, db.FieldPort, db.FieldUser, db.FieldPassword},
		Caps:        caps,
		Schemes:     []string{"nats", "tls"},
		DialectName: "nats",
		Folders:     []db.ObjectType{db.ObjStream, db.ObjBucket, db.ObjBlobStore},
		Choices: []db.Choice{
			{Param: paramAuth, Label: "Authentication",
				Hint:    "Several servers of a cluster: host:port, comma-separated.",
				Values:  []string{"", "token", "nkey", "creds"},
				Labels:  []string{"User and password", "Token", "NKey", "Credentials"},
				Secrets: []string{"", "Token", "NKey seed", "Credentials"}},
			{Param: paramTLSFirst, Label: "TLS starts", Values: []string{"", "true"},
				Labels: []string{"When the server asks", "First (handshake_first)"}},
		},
		Params: []db.ParamField{
			{Param: paramCreds, Label: "Creds file", Hint: "path of a .creds file, or paste its content above", When: map[string][]string{paramAuth: {"creds"}}},
			{Param: paramDomain, Label: "JetStream domain", Hint: "optional"},
			{Param: paramMonitor, Label: "Monitoring URL", Hint: "optional, http://host:8222 (else what the user of the connection can see)"},
		},
	}
}

// DialsTunnel: all the servers of a cluster are reached through SSH.
func (Driver) DialsTunnel() bool { return true }

// ParseURL reads nats://user:password@host:port, nats://token@host and
// comma-separated lists of them; tls:// turns TLS on.
func (Driver) ParseURL(s string) (db.Config, bool, error) {
	var cfg db.Config
	s = strings.TrimSpace(s)
	scheme, rest, ok := strings.Cut(s, "://")
	switch scheme = strings.ToLower(scheme); {
	case !ok || scheme != "nats" && scheme != "tls":
		return cfg, false, nil
	case scheme == "tls":
		cfg.TLS.Mode = "verify-full"
	}
	cfg.Driver = "nats"
	rest, query, _ := strings.Cut(rest, "?")
	var hosts []string
	for i, h := range strings.Split(rest, ",") {
		if sc, r, ok := strings.Cut(h, "://"); ok {
			if sc = strings.ToLower(strings.TrimSpace(sc)); sc != "nats" && sc != "tls" {
				return cfg, true, fmt.Errorf("%s:// servers are not supported", sc)
			}
			h = r
		}
		h = strings.TrimRight(strings.TrimSpace(h), "/")
		if j := strings.LastIndexByte(h, '@'); j >= 0 {
			user, pass, hasPass := strings.Cut(h[:j], ":")
			user, err := url.PathUnescape(user)
			if err != nil {
				return cfg, true, fmt.Errorf("user: %w", err)
			}
			if pass, err = url.PathUnescape(pass); err != nil {
				return cfg, true, fmt.Errorf("password: %w", err)
			}
			if i == 0 || cfg.Password == "" && cfg.User == "" {
				if cfg.User, cfg.Password = user, pass; !hasPass {
					cfg.User, cfg.Password = "", user
					cfg.Params = map[string]string{paramAuth: "token"}
				}
			}
			h = h[j+1:]
		}
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return cfg, true, errors.New("the URL names no host")
	}
	cfg.Host = strings.Join(hosts, ",")
	if len(hosts) == 1 {
		if h, p, err := net.SplitHostPort(hosts[0]); err == nil {
			n, err := strconv.Atoi(p)
			if err != nil {
				return cfg, true, fmt.Errorf("invalid port %q", p)
			}
			cfg.Host, cfg.Port = h, n
		}
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return cfg, true, err
	}
	for _, k := range []string{paramAuth, paramCreds, paramDomain, paramMonitor, paramTLSFirst, paramInbox} {
		if v := q.Get(k); v != "" {
			if cfg.Params == nil {
				cfg.Params = map[string]string{}
			}
			cfg.Params[k] = v
		}
	}
	return cfg, true, checkMonitor(cfg.Param(paramMonitor))
}

// CheckConfig refuses a password in the monitoring URL: it would be saved
// in clear.
func (Driver) CheckConfig(cfg *db.Config) error { return checkMonitor(cfg.Param(paramMonitor)) }

// servers are the URLs of the configured servers.
func servers(cfg *db.Config) []string {
	port := cfg.Port
	if port == 0 {
		port = defaultPort
	}
	var out []string
	for _, h := range strings.Split(cfg.Host, ",") {
		if h = strings.TrimSpace(h); h == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(h); err != nil {
			h = net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(port))
		}
		out = append(out, "nats://"+h)
	}
	if len(out) == 0 {
		out = []string{"nats://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	}
	return out
}

var (
	jwtRe  = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	seedRe = regexp.MustCompile(`\bS[A-Z][A-Z2-7]{56}\b`)
)

// credentials are the options authenticating cfg.
func credentials(cfg *db.Config) ([]natsgo.Option, error) {
	secret := strings.TrimSpace(cfg.Password)
	missing := func(what string) error {
		return &db.Error{Msg: what, Err: db.ErrPasswordRequired}
	}
	switch auth := cfg.Param(paramAuth); auth {
	case "":
		if cfg.User == "" && cfg.Password == "" {
			return nil, nil
		}
		return []natsgo.Option{natsgo.UserInfo(cfg.User, cfg.Password)}, nil
	case "token":
		if secret == "" {
			return nil, missing("the token is missing")
		}
		return []natsgo.Option{natsgo.Token(secret)}, nil
	case "nkey":
		if secret == "" {
			return nil, missing("the NKey seed is missing")
		}
		kp, err := nkeys.FromSeed([]byte(seedRe.FindString(secret)))
		if err != nil {
			return nil, errors.New("this is not an NKey seed (58 characters starting with SU)")
		}
		pub, err := kp.PublicKey()
		if err != nil {
			return nil, err
		}
		return []natsgo.Option{natsgo.Nkey(pub, kp.Sign)}, nil
	case "creds":
		if f := cfg.Param(paramCreds); secret == "" && f != "" {
			if rest, ok := strings.CutPrefix(f, "~/"); ok {
				if home, err := os.UserHomeDir(); err == nil {
					f = home + "/" + rest
				}
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("credentials: %w", err)
			}
			secret = string(b)
		}
		if secret == "" {
			return nil, missing("the credentials are missing: paste the content of the .creds file, or give its path")
		}
		// a field of one line turns the line ends into spaces
		jwt, seed := jwtRe.FindString(secret), seedRe.FindString(secret)
		if jwt == "" || seed == "" {
			return nil, errors.New("these are not credentials: a .creds file holds a user JWT and an NKey seed")
		}
		return []natsgo.Option{natsgo.UserJWTAndSeed(jwt, seed)}, nil
	default:
		return nil, fmt.Errorf("unknown authentication %q (token, nkey or creds)", auth)
	}
}

// conn is an open connection.
type conn struct {
	cfg    db.Config
	opts   []natsgo.Option
	nc     *natsgo.Conn
	lang   *language
	api    string // prefix of the JetStream API
	level  int    // of the JetStream API of the server (1 = 2.11)
	inbox  string // prefix of the reply subjects
	user   string
	acc    string // account
	system bool   // the user is of the system account

	mx      sync.Mutex
	waiters map[*waiter]bool
	answers map[string]int    // servers that answered a request to all of them, by subject
	scans   map[string]string // consumers of the open listings → stream
}

// waiter is a request that the server may refuse: refusals come apart
// from the replies, naming the subject.
type waiter struct {
	pub  string
	fail context.CancelCauseFunc
}

type dialer struct {
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	timeout time.Duration
}

func (d dialer) Dial(network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d.timeout)
	defer cancel()
	return d.dial(ctx, network, addr)
}

func (Driver) Open(ctx context.Context, cfg *db.Config) (db.Conn, error) {
	c := &conn{cfg: *cfg, api: "$JS.API", inbox: natsgo.InboxPrefix, waiters: map[*waiter]bool{}, scans: map[string]string{}}
	c.lang = &language{c: c}
	if d := cfg.Param(paramDomain); d != "" {
		if !validName(d) {
			return nil, fmt.Errorf("invalid JetStream domain %q", d)
		}
		c.api = "$JS." + d + ".API"
	}
	if err := checkMonitor(cfg.Param(paramMonitor)); err != nil {
		return nil, err
	}
	auth, err := credentials(cfg)
	if err != nil {
		return nil, err
	}
	tc, err := cfg.TLS.TLS("")
	if err != nil {
		return nil, err
	}
	c.opts = append(auth, natsgo.Name("Lumino"), natsgo.Timeout(8*time.Second), natsgo.MaxReconnects(-1), natsgo.ReconnectWait(time.Second),
		// nothing is kept to be sent later: a write that failed must not
		// happen after the user was told so
		natsgo.ReconnectBufSize(-1), natsgo.ErrorHandler(c.asyncError), natsgo.RetryOnFailedConnect(false))
	if tc != nil {
		c.opts = append(c.opts, natsgo.Secure(tc))
	}
	if cfg.Param(paramTLSFirst) == "true" {
		if tc == nil {
			c.opts = append(c.opts, natsgo.Secure(&tls.Config{MinVersion: tls.VersionTLS12}))
		}
		c.opts = append(c.opts, natsgo.TLSHandshakeFirst())
	}
	if cfg.Dial != nil { // names are resolved by the SSH server
		c.opts = append(c.opts, natsgo.SetCustomDialer(dialer{cfg.Dial, 10 * time.Second}), natsgo.SkipHostLookup())
	}
	if onlyConfigured {
		c.opts = append(c.opts, natsgo.IgnoreDiscoveredServers())
	}
	if p := strings.TrimSuffix(cfg.Param(paramInbox), "."); p != "" {
		c.opts = append(c.opts, natsgo.CustomInboxPrefix(p))
		c.inbox = p + "."
	}
	if c.nc, err = c.dial(ctx); err != nil {
		return nil, err
	}
	c.identify(ctx)
	return c, nil
}

// dial opens a connection to the servers.
func (c *conn) dial(ctx context.Context) (*natsgo.Conn, error) {
	type opened struct {
		nc  *natsgo.Conn
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		nc, err := natsgo.Connect(strings.Join(servers(&c.cfg), ","), c.opts...)
		ch <- opened{nc, err}
	}()
	select {
	case o := <-ch:
		return o.nc, c.mapError(o.err)
	case <-ctx.Done():
		go func() {
			if o := <-ch; o.nc != nil {
				o.nc.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// identify learns who the user is and what the server offers. Users may
// be denied all of it.
func (c *conn) identify(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if u, err := c.userInfo(ctx); err == nil {
		c.user, c.acc = u.User, u.Account
	}
	// only the system account gets an answer
	_, err := c.request(ctx, &natsgo.Msg{Subject: "$SYS.REQ.SERVER.PING.IDZ"})
	c.system = err == nil
	if ai, err := c.accountInfo(ctx); err == nil {
		c.level = ai.API.Level
	} else if c.since(2, 11) {
		c.level = 1
	}
}

// since reports whether the server is at least of this version.
func (c *conn) since(major, minor int) bool {
	var a, b int
	fmt.Sscanf(c.nc.ConnectedServerVersion(), "%d.%d", &a, &b)
	return a > major || a == major && b >= minor
}

func (c *conn) Info() db.Info         { return Driver{}.Info() }
func (c *conn) Caps() db.Capabilities { return caps }
func (c *conn) Language() db.Language { return c.lang }
func (c *conn) Catalog() db.Catalog   { return &catalog{c} }

func (c *conn) ServerVersion() string {
	s := "NATS " + c.nc.ConnectedServerVersion()
	if n := c.nc.ConnectedClusterName(); n != "" {
		s += " (cluster " + n + ")"
	}
	return s
}

func (c *conn) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.mapError(c.nc.FlushWithContext(ctx))
}

func (c *conn) Close() error {
	c.mx.Lock()
	scans := c.scans
	c.scans = map[string]string{}
	c.mx.Unlock()
	if len(scans) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		for name, stream := range scans {
			_ = c.js(ctx, "CONSUMER.DELETE."+stream+"."+name, nil, nil)
		}
		cancel()
	}
	c.nc.Close()
	return nil
}

func (c *conn) Session(ctx context.Context) (db.Session, error) {
	s := &session{c: c}
	for _, st := range c.lang.Split(c.cfg.InitSQL) {
		res, err := s.Execute(ctx, st.Text)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("init script %q: %w", st.Text, err)
		}
		res.Close()
	}
	return s, nil
}

var quotedSubject = regexp.MustCompile(`(?i)permissions violation for (publish|subscription) to "([^"]+)"`)

// asyncError hands the refusals of the server to the requests waiting for
// an answer that will not come.
func (c *conn) asyncError(_ *natsgo.Conn, _ *natsgo.Subscription, err error) {
	m := quotedSubject.FindStringSubmatch(err.Error())
	if m == nil {
		return
	}
	pub := strings.EqualFold(m[1], "publish")
	if !pub && !strings.HasPrefix(m[2], c.inbox) {
		return
	}
	c.mx.Lock()
	defer c.mx.Unlock()
	for w := range c.waiters {
		if !pub || w.pub == m[2] {
			w.fail(denied(m[1], m[2], err))
		}
	}
}

// denied explains a refusal.
func denied(op, subject string, err error) error {
	e := &db.Error{Msg: "the user of this connection may not publish on " + subject, Code: "PERMISSION", Err: err}
	if !strings.EqualFold(op, "publish") {
		e.Msg = "the user of this connection may not subscribe to " + subject
	}
	if strings.HasPrefix(subject, "$JS.") {
		e.Hint = "The subject is part of the JetStream API: allow it in the permissions of the user."
	}
	return e
}

func (c *conn) wait(pub string, fail context.CancelCauseFunc) *waiter {
	w := &waiter{pub, fail}
	c.mx.Lock()
	c.waiters[w] = true
	c.mx.Unlock()
	return w
}

func (c *conn) unwait(w *waiter) {
	c.mx.Lock()
	delete(c.waiters, w)
	c.mx.Unlock()
}

// request sends a message and waits for its answer. Nothing is sent twice.
func (c *conn) request(ctx context.Context, m *natsgo.Msg) (*natsgo.Msg, error) {
	outer := ctx
	ctx, stop := context.WithTimeout(ctx, requestTimeout) // a shorter deadline of the caller stays
	defer stop()
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	w := c.wait(m.Subject, fail)
	defer c.unwait(w)
	r, err := c.nc.RequestMsgWithContext(ctx, m)
	if err != nil {
		var de *db.Error
		if cause := context.Cause(ctx); errors.As(cause, &de) {
			return nil, de
		}
		if errors.Is(err, context.DeadlineExceeded) && outer.Err() == nil {
			return nil, &db.Error{Msg: "no answer from the server on " + m.Subject + " in " + requestTimeout.String(), Err: err,
				Hint: "A stream or a consumer without a leader doesn't answer: look at the cluster."}
		}
		return nil, c.mapError(err)
	}
	return r, nil
}

const requestTimeout = 15 * time.Second

// mapError converts client errors to *db.Error.
func (c *conn) mapError(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var de *db.Error
	if errors.As(err, &de) {
		return err
	}
	e := &db.Error{Msg: strings.TrimPrefix(err.Error(), "nats: "), Err: err}
	switch {
	case errors.Is(err, natsgo.ErrAuthorization), errors.Is(err, natsgo.ErrAuthExpired), errors.Is(err, natsgo.ErrAuthRevoked):
		e.Msg = "the server refused the credentials: " + e.Msg
		if c.cfg.Password == "" && c.cfg.Param(paramCreds) == "" {
			e.Err = errors.Join(db.ErrPasswordRequired, err)
		}
	case errors.Is(err, natsgo.ErrNoResponders):
		e.Msg = "nobody answers on this subject"
	case errors.Is(err, natsgo.ErrReconnectBufExceeded), errors.Is(err, natsgo.ErrConnectionReconnecting), errors.Is(err, natsgo.ErrDisconnected):
		e.Msg = "the connection to the server is down (trying to connect again): nothing was sent"
	case errors.Is(err, natsgo.ErrConnectionClosed):
		e.Msg = "the connection is closed"
	case errors.Is(err, natsgo.ErrSecureConnWanted):
		e.Hint = "This server doesn't offer TLS: turn it off in the connection."
	case errors.Is(err, natsgo.ErrMaxPayload):
		e.Msg = "the message is bigger than the server accepts (" + db.HumanBytes(c.nc.MaxPayload()) + ")"
	}
	return e
}

// validName checks the names of streams, consumers and domains.
func validName(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t\r\n.*>/\\") && strings.IndexFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f }) < 0
}

func checkName(what, s string) error {
	if !validName(s) {
		return fmt.Errorf("invalid name of a %s: %q (no spaces, dots, slashes, * or >)", what, s)
	}
	return nil
}

// checkSubject refuses what would change the meaning of a protocol line.
func checkSubject(s string, wildcards bool) error {
	switch {
	case s == "":
		return errors.New("the subject is missing")
	case strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0:
		return fmt.Errorf("invalid subject %q: spaces are not allowed", s)
	case strings.HasPrefix(s, "."), strings.HasSuffix(s, "."), strings.Contains(s, ".."):
		return fmt.Errorf("invalid subject %q: a part between the dots is empty", s)
	}
	parts := strings.Split(s, ".")
	for i, p := range parts {
		if !wildcards && (p == "*" || p == ">") {
			return fmt.Errorf("%q has a wildcard: a message needs a plain subject", s)
		}
		if p == ">" && i < len(parts)-1 {
			return fmt.Errorf("invalid subject %q: > can only be the last part", s)
		}
	}
	return nil
}

// matches reports whether a subject matches a pattern.
func matches(pattern, subject string) bool {
	p, s := strings.Split(pattern, "."), strings.Split(subject, ".")
	for i, x := range p {
		if x == ">" {
			return len(s) > i
		}
		if i >= len(s) || x != "*" && x != s[i] {
			return false
		}
	}
	return len(p) == len(s)
}
