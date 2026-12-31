package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/twoojoo/lumino/internal/db"
)

// session is a console session: a client with a single connection, whose
// state (database, MULTI) is followed by looking at the commands.
type session struct {
	c        *conn
	database int

	mx        sync.Mutex // guards cl, track, running, multi (Cancel, TxActive)
	cl        redis.UniversalClient
	sticky    *redis.Conn // standalone and sentinel
	track     *tracker
	running   bool
	multi     bool
	used      time.Time
	queued    []string // commands of the open MULTI
	watching  bool     // keys are watched
	unwatched bool     // they were, on a connection that is gone
	readOnly  bool
	closed    bool
}

var _ db.Session = (*session)(nil)

// open returns the client, reconnecting after a cancel or a broken link.
func (s *session) open() {
	if s.cl != nil {
		return
	}
	s.track = &tracker{}
	s.cl = s.c.newClient(s.database, s.c.mode, s.track)
	if c, ok := s.cl.(*redis.Client); ok {
		s.sticky = c.Conn()
	}
}

// drop closes the client: the next command opens another one. An open
// MULTI is lost with it (the server discards it).
func (s *session) drop() {
	if s.cl == nil {
		return
	}
	s.track.closeAll()
	if s.sticky != nil {
		s.sticky.Close()
	}
	s.cl.Close()
	s.cl, s.sticky = nil, nil
	s.unwatched = s.unwatched || s.watching
	s.multi, s.queued, s.watching = false, nil, false
}

func (s *session) process(ctx context.Context, cmd *redis.Cmd) error {
	if s.sticky != nil {
		return s.sticky.Process(ctx, cmd)
	}
	return s.c.routed(ctx, s.cl.(*redis.ClusterClient), s.c.keyOf(ctx, cmd.Args()), func(n *redis.Client, asking bool) error {
		if !asking {
			return n.Process(ctx, cmd)
		}
		_, err := n.Pipelined(ctx, func(p redis.Pipeliner) error {
			p.Do(ctx, "asking")
			return p.Process(ctx, cmd)
		})
		if cmd.Err() != nil {
			return cmd.Err()
		}
		return err
	})
}

// routed runs fn on the master of a key. The client's own routing also
// repeats commands whose reply was lost, which could write twice: here
// only the ones the cluster redirected (so didn't run) are sent again.
func (c *conn) routed(ctx context.Context, cl *redis.ClusterClient, key string, fn func(n *redis.Client, asking bool) error) error {
	n, err := cl.MasterForKey(ctx, key)
	if err != nil {
		return err
	}
	asking := false
	for try := 0; ; try++ {
		err := fn(n, asking)
		var re redis.Error
		if err == nil || try == 5 || !errors.As(err, &re) {
			return err
		}
		f := strings.Fields(re.Error())
		switch {
		case len(f) == 3 && (f[0] == "MOVED" || f[0] == "ASK"):
			asking = f[0] == "ASK"
			cl.ReloadState(ctx)
			ms, e := c.masters(ctx, cl)
			if e != nil {
				return err
			}
			var to *redis.Client
			for _, m := range ms {
				if m.Options().Addr == f[2] {
					to = m
				}
			}
			if to == nil {
				if to, e = cl.MasterForKey(ctx, key); e != nil {
					return err
				}
				asking = false
			}
			n = to
		case len(f) > 0 && (f[0] == "TRYAGAIN" || f[0] == "CLUSTERDOWN"):
		default:
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(try) * 100 * time.Millisecond):
		}
	}
}

// keyOf is the first key of a command, "" when it has none.
func (c *conn) keyOf(ctx context.Context, args []any) string {
	if len(args) < 2 {
		return ""
	}
	name := strings.ToLower(str(args[0]))
	if pos := c.lang.firstKey[name]; pos > 0 && !containers[name] {
		if pos < len(args) {
			return str(args[pos])
		}
		return ""
	}
	if c.lang.keyless[name] && !containers[name] {
		return ""
	}
	// the position depends on the arguments: the server knows it
	keys, err := c.client(0).Do(ctx, append([]any{"command", "getkeys"}, args...)...).Slice()
	if err != nil || len(keys) == 0 {
		return ""
	}
	return str(keys[0])
}

// anys converts arguments for the client.
func anys(args []string) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a
	}
	return out
}

// do runs one command on the session connection.
func (s *session) do(ctx context.Context, args []string) (any, error) {
	s.mx.Lock()
	if s.closed {
		s.mx.Unlock()
		return nil, errors.New("the session is closed")
	}
	idle := s.cl != nil && !s.multi && time.Since(s.used) > 30*time.Second
	s.open()
	track := s.track
	s.running = true
	s.mx.Unlock()
	if idle {
		// the server may have closed an idle connection: find out before
		// sending something that must not run twice
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.process(pctx, redis.NewCmd(pctx, "ping"))
		cancel()
		var re redis.Error
		if err != nil && !errors.As(err, &re) {
			s.mx.Lock()
			s.drop()
			s.open()
			track = s.track
			s.mx.Unlock()
		}
	}
	if name := strings.ToLower(args[0]); name == "multi" || name == "watch" {
		// without this error EXEC would run whatever changed in between
		s.mx.Lock()
		lost := s.unwatched
		s.unwatched = false
		if lost {
			s.running, s.used = false, time.Now()
		}
		s.mx.Unlock()
		if lost {
			return nil, &db.Error{Msg: "the connection was reopened: the keys watched before are not watched any more",
				Hint: "Nothing was run. Start again from WATCH, reading the keys after it."}
		}
	}
	// a blocked read doesn't see the context: its socket is closed
	stop := context.AfterFunc(ctx, track.closeAll)
	cmd := redis.NewCmd(ctx, anys(args)...)
	err := s.process(ctx, cmd)
	stop()
	s.mx.Lock()
	defer s.mx.Unlock()
	s.running, s.used = false, time.Now()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		var re redis.Error
		if ctx.Err() != nil || !errors.As(err, &re) {
			lost := s.multi
			s.drop()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			err = s.c.mapError(err)
			switch {
			case lost && strings.EqualFold(args[0], "exec"):
				err = fmt.Errorf("%w (before answering EXEC: the queued commands may have run)", err)
			case lost:
				err = fmt.Errorf("%w (the open MULTI was discarded)", err)
			}
			return nil, err
		}
		return nil, s.c.mapError(err)
	}
	return cmd.Val(), nil
}

func (s *session) Execute(ctx context.Context, stmt string, _ ...any) (db.Result, error) {
	args, err := argValues(stmt)
	if err != nil {
		return nil, &db.Error{Msg: err.Error()}
	}
	if len(args) == 0 {
		return &result{affected: -1}, nil
	}
	name := cmdName(args)
	for _, n := range []string{name, strings.ToLower(args[0])} {
		if why, ok := refused[n]; ok {
			return nil, &db.Error{Msg: strings.ToUpper(strings.ReplaceAll(n, "|", " ")) + " was not sent: " + why}
		}
	}
	kind := s.c.lang.classify(args)
	if (s.readOnly || s.c.cfg.ReadOnly) && kind.Modifies() {
		return nil, &db.Error{Msg: fmt.Sprintf("read-only session: %s is a %s command", strings.ToUpper(strings.ReplaceAll(name, "|", " ")), kind)}
	}
	var msgs []string
	if name == "keys" {
		msgs = append(msgs, "KEYS blocks the server while it looks at every key: on big databases use the key browser or SCAN.")
	}
	if s.c.mode == "cluster" {
		res, done, err := s.clusterWide(ctx, name, args, &msgs)
		if done {
			if err != nil {
				return nil, err
			}
			res.msgs = append(msgs, res.msgs...)
			return res, nil
		}
	}
	v, err := s.do(ctx, args)
	s.mx.Lock()
	queued := s.queued
	switch {
	case name == "exec" || name == "discard":
		if s.multi || err == nil {
			s.watching = false
		}
		s.multi, s.queued = false, nil
		if l, ok := v.([]any); ok && err == nil && name == "exec" {
			for i, e := range l {
				if _, failed := e.(error); failed || i >= len(queued) {
					continue
				}
				if a, _ := argValues(queued[i]); cmdName(a) == "select" && len(a) == 2 {
					if n, e := dbIndex(a[1]); e == nil {
						s.database = n
					}
				}
			}
		}
	case name == "unwatch" && err == nil && !s.multi:
		s.watching, s.unwatched = false, false
	case err != nil:
	case name == "watch" && !s.multi:
		s.watching = true
	case name == "multi":
		s.multi, s.queued = true, nil
	case s.multi && v == "QUEUED":
		s.queued = append(s.queued, stmt)
	case name == "select" && len(args) == 2:
		if n, e := dbIndex(args[1]); e == nil {
			s.database = n
		}
	}
	s.mx.Unlock()
	if err != nil {
		return nil, err
	}
	var r *result
	switch {
	case v == "QUEUED" && s.TxActive() && name != "multi":
		r = &result{affected: -1, msgs: []string{"QUEUED (runs at EXEC)"}}
	case name == "exec":
		if v == nil {
			return nil, &db.Error{Msg: "nothing was run: a watched key was changed by another client"}
		}
		r = execResult(queued, v)
	default:
		r = shape(name, args, v, kind)
	}
	r.msgs = append(msgs, r.msgs...)
	return r, nil
}

// clusterWide runs the commands without keys of a cluster: on every
// master when they are about the whole data, else on the first one (always
// the same, so that SCAN cursors stay valid).
func (s *session) clusterWide(ctx context.Context, name string, args []string, msgs *[]string) (*result, bool, error) {
	if txs[name] {
		return nil, true, &db.Error{Msg: "MULTI and WATCH are not available in the console of a cluster",
			Hint: "Use a Lua script (EVAL) on keys with a common {hash tag}."}
	}
	if s.c.keyOf(ctx, anys(args)) != "" || !s.c.lang.keyless[strings.ToLower(args[0])] {
		return nil, false, nil
	}
	ms, err := s.c.masters(ctx, s.c.client(0))
	if err == nil && len(ms) == 0 {
		err = errors.New("the cluster has no reachable master")
	}
	if err != nil {
		return nil, true, s.c.mapError(err)
	}
	run := func(cl *redis.Client) (any, error) {
		// blocked reads end with the context's deadline or this close
		t := &tracker{}
		o := *cl.Options()
		o.Dialer, o.PoolSize, o.ReadTimeout = s.c.dialer(t), 1, -1
		one := redis.NewClient(&o)
		defer one.Close()
		stop := context.AfterFunc(ctx, t.closeAll)
		defer stop()
		v, err := one.Do(ctx, anys(args)...).Result()
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return v, s.c.mapError(err)
	}
	kind := s.c.lang.classify(args)
	switch name {
	case "dbsize", "keys", "flushall", "flushdb", "script|flush", "script|load", "function|load", "function|flush", "function|delete",
		"config|set", "config|resetstat", "client|kill", "slowlog|reset", "latency|reset", "pubsub|channels":
		var sum int64
		var all []any
		var last any
		for i, m := range ms {
			v, err := run(m)
			if err != nil {
				if i > 0 {
					err = fmt.Errorf("%s (the previous %d master(s) had run it): %w", m.Options().Addr, i, err)
				}
				return nil, true, err
			}
			switch x := v.(type) {
			case int64:
				sum += x
			case []any:
				all = append(all, x...)
			}
			last = v
		}
		switch last.(type) {
		case int64:
			last = sum
		case []any:
			last = all
		}
		*msgs = append(*msgs, fmt.Sprintf("Run on the %d masters of the cluster.", len(ms)))
		return shape(name, args, last, kind), true, nil
	}
	v, err := run(ms[0])
	if err != nil {
		return nil, true, err
	}
	*msgs = append(*msgs, "Run on one node of the cluster: "+ms[0].Options().Addr+".")
	return shape(name, args, v, kind), true, nil
}

func (s *session) Cancel() {
	s.mx.Lock()
	defer s.mx.Unlock()
	if s.running && s.track != nil {
		s.track.closeAll()
	}
}

func (s *session) run(ctx context.Context, cmd string) error {
	res, err := s.Execute(ctx, cmd)
	if err != nil {
		return err
	}
	return res.Close()
}

func (s *session) Begin(ctx context.Context) error  { return s.run(ctx, "MULTI") }
func (s *session) Commit(ctx context.Context) error { return s.run(ctx, "EXEC") }
func (s *session) Rollback(ctx context.Context) error {
	if !s.TxActive() {
		return nil
	}
	return s.run(ctx, "DISCARD")
}

func (s *session) TxActive() bool {
	s.mx.Lock()
	defer s.mx.Unlock()
	return s.multi
}

func (s *session) SetReadOnly(_ context.Context, on bool) error {
	s.readOnly = on
	return nil
}

func (s *session) CurrentSchema(context.Context) (string, error) { return dbName(s.database), nil }

func (s *session) SetCurrentSchema(ctx context.Context, schema string) error {
	n, err := dbIndex(schema)
	if err != nil {
		return err
	}
	if n == s.database {
		return nil
	}
	return s.run(ctx, fmt.Sprintf("SELECT %d", n))
}

func (s *session) Close() error {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.closed = true
	s.drop()
	return nil
}
