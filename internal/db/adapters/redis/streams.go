package redis

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/twoojoo/lumino/internal/db"
)

// Streams (db.MessageLog) and publish/subscribe (db.LiveMessages).

var (
	_ db.MessageLog   = (*conn)(nil)
	_ db.LiveMessages = (*conn)(nil)
)

func (*conn) PositionHint() string {
	return "id (1718900000000-0), date (2026-01-31 10:00) or age (15m, 2h, 7d)"
}

// position turns what the user typed into a stream id: an id, a date (in
// local time) or an age.
func position(s string, end bool) (string, error) {
	t := strings.TrimSpace(s)
	switch t {
	case "":
		if end {
			return "+", nil
		}
		return "-", nil
	case "-", "+":
		return t, nil
	}
	if a, b, ok := strings.Cut(strings.TrimPrefix(t, "("), "-"); isDigits(a) && (!ok || isDigits(b)) && len(a) > 8 {
		return t, nil
	}
	if d, err := db.ParseTTL(t); err == nil && d > 0 && !isDigits(t) {
		return strconv.FormatInt(time.Now().Add(-d).UnixMilli(), 10), nil
	}
	for _, f := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if at, err := time.ParseInLocation(f, t, time.Local); err == nil {
			ms := at.UnixMilli()
			if end {
				switch f {
				case "2006-01-02":
					ms = at.AddDate(0, 0, 1).UnixMilli() - 1
				case "2006-01-02 15:04":
					ms += 59_999
				default:
					ms += 999
				}
			}
			return strconv.FormatInt(ms, 10), nil
		}
	}
	return "", fmt.Errorf("%q is not a position: id, date (2026-01-31 10:00) or age (15m, 2h, 7d)", s)
}

func isDigits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

func message(log string, e any) (db.Message, bool) {
	kv, ok := e.([]any)
	if !ok || len(kv) != 2 {
		return db.Message{}, false
	}
	id := str(kv[0])
	f, _ := kv[1].([]any)
	m := db.Message{ID: id, Subject: log, Payload: fieldsJSON(f)}
	ms, _, _ := strings.Cut(id, "-")
	if n, err := strconv.ParseInt(ms, 10, 64); err == nil {
		m.Time = time.UnixMilli(n)
	}
	return m, true
}

func (c *conn) ReadLog(ctx context.Context, schema, log string, q db.LogQuery) ([]db.Message, bool, error) {
	cl, err := c.clientFor(schema)
	if err != nil {
		return nil, false, err
	}
	from, err := position(q.From, false)
	if err != nil {
		return nil, false, err
	}
	to, err := position(q.To, true)
	if err != nil {
		return nil, false, err
	}
	n := q.Limit
	if n <= 0 {
		n = 200
	}
	args := []any{"xrevrange", log, to, from, "count", n + 1}
	if q.Oldest {
		args = []any{"xrange", log, from, to, "count", n + 1}
	}
	l, err := cl.Do(ctx, args...).Slice()
	if err != nil {
		return nil, false, c.mapError(err)
	}
	more := len(l) > n
	if more {
		l = l[:n]
	}
	out := make([]db.Message, 0, len(l))
	for _, e := range l {
		if m, ok := message(log, e); ok {
			out = append(out, m)
		}
	}
	return out, more, nil
}

func (c *conn) FollowLog(ctx context.Context, schema, log string, ready func(), fn func(db.Message)) error {
	n := c.database
	if schema != "" {
		var err error
		if n, err = dbIndex(schema); err != nil {
			return err
		}
	}
	// a connection of its own: XREAD blocks it
	t := &tracker{}
	cl := c.newClient(n, c.mode, t)
	defer cl.Close()
	stop := context.AfterFunc(ctx, t.closeAll)
	defer stop()
	last := "0-0"
	l, err := cl.Do(ctx, "xrevrange", log, "+", "-", "count", 1).Slice()
	if err != nil {
		return c.mapError(err)
	}
	if len(l) > 0 {
		if m, ok := message(log, l[0]); ok {
			last = m.ID
		}
	}
	if ready != nil {
		ready()
	}
	for ctx.Err() == nil {
		v, err := cl.Do(ctx, "xread", "count", 500, "block", 5000, "streams", log, last).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			return c.mapError(err)
		}
		ss, _ := v.([]any)
		for _, s := range ss {
			st, _ := s.([]any)
			if len(st) != 2 {
				continue
			}
			es, _ := st[1].([]any)
			for _, e := range es {
				if m, ok := message(log, e); ok {
					last = m.ID
					fn(m)
				}
			}
		}
	}
	return nil
}

func (c *conn) LogConsumers(ctx context.Context, schema, log string) ([]db.LogConsumer, error) {
	cl, err := c.clientFor(schema)
	if err != nil {
		return nil, err
	}
	l, err := cl.Do(ctx, "xinfo", "groups", log).Slice()
	if err != nil {
		return nil, c.mapError(err)
	}
	var out []db.LogConsumer
	for _, g := range l {
		kv, _ := g.([]any)
		lc := db.LogConsumer{Lag: -1}
		for i := 0; i+1 < len(kv); i += 2 {
			n, isInt := kv[i+1].(int64)
			switch str(kv[i]) {
			case "name":
				lc.Name = str(kv[i+1])
			case "consumers":
				lc.Consumers = n
			case "pending":
				lc.Pending = n
			case "last-delivered-id":
				lc.Position = str(kv[i+1])
			case "lag":
				if isInt {
					lc.Lag = n
				}
			}
		}
		out = append(out, lc)
	}
	return out, nil
}

func (c *conn) LogPending(ctx context.Context, schema, log, consumer string, limit int) ([]db.PendingMessage, error) {
	cl, err := c.clientFor(schema)
	if err != nil {
		return nil, err
	}
	l, err := cl.Do(ctx, "xpending", log, consumer, "-", "+", limit).Slice()
	if err != nil {
		return nil, c.mapError(err)
	}
	var out []db.PendingMessage
	for _, e := range l {
		p, _ := e.([]any)
		if len(p) != 4 {
			continue
		}
		idle, _ := p[2].(int64)
		n, _ := p[3].(int64)
		out = append(out, db.PendingMessage{ID: str(p[0]), Consumer: str(p[1]), Idle: time.Duration(idle) * time.Millisecond, Deliveries: n})
	}
	return out, nil
}

func (*conn) LogStatement(op, log string, args ...string) (string, error) {
	need := func(n int, what string) error {
		if len(args) < n {
			return errors.New(what)
		}
		for _, a := range args[:n] {
			if strings.TrimSpace(a) == "" {
				return errors.New(what)
			}
		}
		return nil
	}
	groupPos := func(s string) (string, error) {
		s = strings.TrimSpace(s)
		if s == "$" || s == "0" || s == "0-0" {
			return s, nil
		}
		return position(s, false)
	}
	switch op {
	case "publish":
		if len(args) == 1 { // a JSON object
			kv, err := parseFields(args[0])
			if err != nil {
				return "", err
			}
			args = kv
		}
		if len(args) == 0 || len(args)%2 != 0 {
			return "", errors.New("a message needs fields and values")
		}
		return command(append([]string{"XADD", log, "*"}, args...)...), nil
	case "delete":
		if err := need(1, "select the messages to delete"); err != nil {
			return "", err
		}
		return command(append([]string{"XDEL", log}, args...)...), nil
	case "trim":
		if len(args) != 1 || !isDigits(strings.TrimSpace(args[0])) {
			return "", errors.New("type how many messages to keep")
		}
		return command("XTRIM", log, "MAXLEN", strings.TrimSpace(args[0])), nil
	case "createConsumer":
		if err := need(2, "type the name of the group and where it starts ($ = new messages, 0 = the first)"); err != nil {
			return "", err
		}
		p, err := groupPos(args[1])
		if err != nil {
			return "", err
		}
		return command("XGROUP", "CREATE", log, args[0], p), nil
	case "setPosition":
		if err := need(2, "type the new position ($ = the end, 0 = the start)"); err != nil {
			return "", err
		}
		p, err := groupPos(args[1])
		if err != nil {
			return "", err
		}
		return command("XGROUP", "SETID", log, args[0], p), nil
	case "deleteConsumer":
		if err := need(1, "select a group"); err != nil {
			return "", err
		}
		return command("XGROUP", "DESTROY", log, args[0]), nil
	case "ack":
		if err := need(2, "select the messages to acknowledge"); err != nil {
			return "", err
		}
		return command(append([]string{"XACK", log}, args...)...), nil
	}
	return "", db.ErrNotSupported
}

// ---- publish / subscribe ----

func (*conn) SubjectHint() string {
	return "channels or patterns, separated by spaces: orders.new news.*"
}

func (*conn) SubjectPresets(schema string) [][2]string {
	n, _ := dbIndex(schema)
	return [][2]string{
		{"All messages", "*"},
		{fmt.Sprintf("Key events of db%d (needs notify-keyspace-events)", n), fmt.Sprintf("__keyevent@%d__:*", n)},
	}
}

func (c *conn) Subscribe(ctx context.Context, schema string, subjects []string, ready func(), fn func(db.Message)) error {
	if len(subjects) == 0 {
		return errors.New("type a channel or a pattern")
	}
	cl, err := c.clientFor(schema)
	if err != nil {
		return err
	}
	// keyspace notifications of a cluster stay on the node of the key
	nodes := []redis.UniversalClient{cl}
	for _, s := range subjects {
		if c.mode == "cluster" && strings.HasPrefix(s, "__key") {
			ms, err := c.masters(ctx, cl)
			if err != nil {
				return c.mapError(err)
			}
			nodes = nil
			for _, m := range ms {
				nodes = append(nodes, m)
			}
			break
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	msgs := make(chan db.Message, 1000)
	errs := make(chan error, len(nodes))
	for i, n := range nodes {
		var chans, patterns []string
		for _, s := range subjects {
			switch {
			case i > 0 && !strings.HasPrefix(s, "__key"):
				// published messages reach every node: one is enough
			case hasGlob(s):
				patterns = append(patterns, s)
			default:
				chans = append(chans, s)
			}
		}
		ps := n.Subscribe(ctx)
		defer ps.Close()
		if len(chans) > 0 {
			err = ps.Subscribe(ctx, chans...)
		}
		if err == nil && len(patterns) > 0 {
			err = ps.PSubscribe(ctx, patterns...)
		}
		if err != nil {
			return c.mapError(err)
		}
		early, err := confirmed(len(chans)+len(patterns), func() (any, error) { return ps.ReceiveTimeout(ctx, 10*time.Second) })
		if err != nil {
			return c.mapError(err)
		}
		go func() {
			for {
				var m *redis.Message
				if len(early) > 0 {
					m, early = early[0], early[1:]
				} else {
					var err error
					if m, err = ps.ReceiveMessage(ctx); err != nil {
						errs <- err
						return
					}
				}
				select {
				case msgs <- db.Message{Time: time.Now(), Subject: m.Channel, Payload: value(m.Payload)}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	if ready != nil {
		ready()
	}
	for {
		select {
		case m := <-msgs:
			fn(m)
		case err := <-errs:
			if ctx.Err() != nil {
				return nil
			}
			return c.mapError(err)
		case <-ctx.Done():
			return nil
		}
	}
}

// confirmed waits for the confirmations of n subscriptions (or a refusal) and
// returns the messages that arrived among them.
func confirmed(n int, receive func() (any, error)) (early []*redis.Message, err error) {
	for n > 0 {
		r, err := receive()
		if err != nil {
			return nil, err
		}
		switch m := r.(type) {
		case *redis.Subscription:
			n--
		case *redis.Message:
			early = append(early, m)
		}
	}
	return early, nil
}

func (c *conn) Channels(ctx context.Context) ([]db.LiveChannel, error) {
	nodes, err := c.masters(ctx, c.client(c.database))
	if err != nil {
		return nil, c.mapError(err)
	}
	count := map[string]int64{}
	for _, n := range nodes {
		names, err := n.PubSubChannels(ctx, "*").Result()
		if err != nil {
			return nil, c.mapError(err)
		}
		if len(names) > 1000 {
			names = names[:1000]
		}
		if len(names) == 0 {
			continue
		}
		subs, err := n.PubSubNumSub(ctx, names...).Result()
		if err != nil {
			return nil, c.mapError(err)
		}
		for k, v := range subs {
			count[k] += v
		}
	}
	var out []db.LiveChannel
	for _, k := range sortedKeys(count) {
		out = append(out, db.LiveChannel{Name: k, Subscribers: count[k]})
	}
	return out, nil
}

func (*conn) PublishStatement(subject, payload string) string {
	return command("PUBLISH", subject, payload)
}
