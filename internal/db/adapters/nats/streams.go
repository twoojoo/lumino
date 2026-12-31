package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

// Streams and consumers (db.MessageLog).

var (
	_ db.MessageLog       = (*conn)(nil)
	_ db.LogDescriber     = (*conn)(nil)
	_ db.SubjectFollower  = (*conn)(nil)
	_ db.MessagePublisher = (*conn)(nil)
)

func (*conn) LogTraits() db.LogTraits {
	return db.LogTraits{
		Consumer: "consumer", Subjects: true, Control: []string{"Nats-", "KV-"},
		NoPending: "The server tells how many messages wait for an acknowledgement, not which ones.",
		Ops:       []string{"purge", "pauseConsumer", "resumeConsumer"},
		Missing:   []string{"ack"},
	}
}

func (*conn) PositionHint() string {
	return "sequence (1200), date (2026-01-31 10:00) or age (15m, 2h, 7d)"
}

// value is the payload of a message: bytes when it isn't text.
func value(b []byte) any {
	if s := string(b); utf8.Valid(b) && !strings.ContainsRune(s, 0) {
		return s
	}
	return b
}

func (m *stored) message() db.Message {
	return db.Message{ID: strconv.FormatUint(m.Seq, 10), Time: m.Time.Local(), Subject: m.Subject, Payload: value(m.Data), Headers: headerList(m.Header)}
}

func isDigits(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
}

// place is a position typed by the user: a sequence or a time.
type place struct {
	seq uint64
	at  time.Time // zero = seq
}

func parsePlace(s string, end bool) (place, error) {
	t := strings.TrimSpace(s)
	if isDigits(t) {
		n, err := strconv.ParseUint(t, 10, 64)
		if err != nil {
			return place{}, fmt.Errorf("%q is not a sequence", s)
		}
		return place{seq: n}, nil
	}
	if d, err := db.ParseTTL(t); err == nil && d > 0 {
		return place{at: time.Now().Add(-d)}, nil
	}
	for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		at, err := time.ParseInLocation(f, t, time.Local)
		if err != nil {
			continue
		}
		if end { // the whole second, minute or day
			switch f {
			case "2006-01-02":
				at = at.AddDate(0, 0, 1).Add(-1)
			case "2006-01-02 15:04":
				at = at.Add(time.Minute - 1)
			case "2006-01-02T15:04:05", "2006-01-02 15:04:05":
				at = at.Add(time.Second - 1)
			case time.RFC3339Nano:
				if !strings.Contains(t, ".") {
					at = at.Add(time.Second - 1)
				}
			}
		}
		return place{at: at}, nil
	}
	return place{}, fmt.Errorf("%q is not a position: sequence, date (2026-01-31 10:00) or age (15m, 2h, 7d)", s)
}

// firstAt is the sequence of the first message stored at a time or later
// (LastSeq+1 when there is none).
func (c *conn) firstAt(ctx context.Context, si *streamInfo, at time.Time) (uint64, error) {
	st := &si.State
	if st.Messages == 0 || at.After(st.LastTime) {
		return st.LastSeq + 1, nil
	}
	if !at.After(st.FirstTime) {
		return st.FirstSeq, nil
	}
	lo, hi := st.FirstSeq, st.LastSeq // lo is before at, hi isn't
	for lo+1 < hi {
		mid := lo + (hi-lo)/2
		var m *stored
		err := c.walkOne(ctx, si, mid, &m)
		if err != nil {
			return 0, err
		}
		switch {
		case m == nil || m.Seq >= hi: // deleted up to hi
			hi = mid
		case m.Time.Before(at):
			lo = m.Seq
		default:
			hi = mid
		}
	}
	return hi, nil
}

// walkOne reads the first message from a sequence on (nil = none).
func (c *conn) walkOne(ctx context.Context, si *streamInfo, from uint64, m **stored) error {
	return c.walk(ctx, si, from, "", 1, func(x *stored) bool { *m = x; return false })
}

// span resolves the range of a query.
func (c *conn) span(ctx context.Context, si *streamInfo, q *db.LogQuery) (from, to uint64, err error) {
	from, to = si.State.FirstSeq, si.State.LastSeq
	if strings.TrimSpace(q.From) != "" {
		p, err := parsePlace(q.From, false)
		if err != nil {
			return 0, 0, err
		}
		if !p.at.IsZero() {
			if p.seq, err = c.firstAt(ctx, si, p.at); err != nil {
				return 0, 0, err
			}
		}
		from = max(from, p.seq)
	}
	if strings.TrimSpace(q.To) != "" {
		p, err := parsePlace(q.To, true)
		if err != nil {
			return 0, 0, err
		}
		if !p.at.IsZero() {
			if p.seq, err = c.firstAt(ctx, si, p.at.Add(1)); err != nil {
				return 0, 0, err
			}
			p.seq-- // sequences start from 1
		}
		to = min(to, p.seq)
	}
	return from, to, nil
}

const maxRead = 64 << 20 // bytes of messages handed out by a read

func (c *conn) ReadLog(ctx context.Context, _, log string, q db.LogQuery) ([]db.Message, bool, error) {
	msgs, more, err := c.readStream(ctx, log, q)
	if err != nil {
		return nil, false, err
	}
	out := make([]db.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m.message()
	}
	return out, more, nil
}

func (c *conn) readStream(ctx context.Context, log string, q db.LogQuery) ([]*stored, bool, error) {
	filter := strings.TrimSpace(q.Subject)
	if filter != "" {
		if err := checkSubject(filter, true); err != nil {
			return nil, false, err
		}
	}
	si, err := c.stream(ctx, log)
	if err != nil {
		return nil, false, err
	}
	n := q.Limit
	if n <= 0 {
		n = 200
	}
	if si.State.Messages == 0 {
		return nil, false, nil
	}
	from, to, err := c.span(ctx, si, &q)
	if err != nil || from > to {
		return nil, false, err
	}
	if q.Oldest {
		var out []*stored
		more, size := false, 0
		err := c.walk(ctx, si, from, filter, n+1, func(m *stored) bool {
			if m.Seq > to {
				return false
			}
			if size += m.size(); len(out) == n || size > maxRead && len(out) > 0 {
				more = true
				return false
			}
			out = append(out, m)
			return true
		})
		return out, more, err
	}
	// The API only reads forward: take windows from the end, wider and
	// wider until there are enough messages in them.
	var out []*stored // newest first
	size := 0
	hi, w := to, uint64(n+1)
	for {
		lo := from
		if hi-from >= w {
			lo = hi - w + 1
		}
		var got []*stored
		bytes, over := 0, false
		err := c.walk(ctx, si, lo, filter, 0, func(m *stored) bool {
			if m.Seq > hi {
				return false
			}
			got = append(got, m)
			bytes += m.size()
			over = lo < hi && (len(got) > 8*(n+1) || bytes > maxRead)
			return !over
		})
		if err != nil {
			return nil, false, err
		}
		if over {
			w = max((hi-lo+1)/2, 1)
			continue
		}
		slices.Reverse(got)
		for _, m := range got {
			if size += m.size(); len(out) == n || size > maxRead && len(out) > 0 {
				return out, true, nil
			}
			out = append(out, m)
		}
		if lo <= from {
			return out, false, nil
		}
		hi = lo - 1
		if len(got) <= n/4 {
			w *= 4
		}
	}
}

func (c *conn) FollowLog(ctx context.Context, schema, log string, ready func(), fn func(db.Message)) error {
	return c.FollowSubject(ctx, schema, log, "", ready, fn)
}

// FollowSubject reads the new messages by their sequence: a subscription
// would miss the ones stored while the connection is down, and would get
// messages that the stream refused.
func (c *conn) FollowSubject(ctx context.Context, _, log, subject string, ready func(), fn func(db.Message)) error {
	if subject = strings.TrimSpace(subject); subject != "" {
		if err := checkSubject(subject, true); err != nil {
			return err
		}
	}
	si, err := c.stream(ctx, log)
	if err != nil {
		return err
	}
	if ready != nil {
		ready()
	}
	next := si.State.LastSeq + 1
	// these streams delete what was acknowledged, before it is read here too
	vanish := subject == "" && si.Config.Retention != "" && si.Config.Retention != "limits"
	missed := func(upTo uint64) int64 {
		if !vanish || upTo <= next {
			return 0
		}
		return int64(upTo - next)
	}
	const fast, slow, check = 250 * time.Millisecond, time.Second, 5 * time.Second
	pause, checked := fast, time.Now()
	emit := func(m *stored) {
		msg := m.message()
		msg.Lost = missed(m.Seq)
		fn(msg)
	}
	// A stream deleted and created again starts from 1. When it is already
	// past next, some of its messages were read (recent: the ones since the
	// last check) and the ones before them, up to behind, were not.
	type mark struct {
		seq uint64
		at  time.Time
	}
	var recent []mark
	var behind, behindTo uint64
	refresh := func(fresh *streamInfo) {
		// a mirror keeps the sequences and the times of its origin
		if again := !fresh.Created.Equal(si.Created) && fresh.Config.Mirror == nil; again || fresh.State.LastSeq+1 < next {
			i := slices.IndexFunc(recent, func(m mark) bool { return !m.at.Before(fresh.Created) })
			if again && i >= 0 {
				behind, behindTo = 1, recent[i].seq
			} else {
				next, behind, behindTo = 1, 0, 0
			}
		}
		si, checked, recent = fresh, time.Now(), nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
		if !c.nc.IsConnected() && !c.nc.IsClosed() {
			pause = slow
			continue
		}
		got := false
		var err error
		if behind < behindTo {
			err = c.walk(ctx, si, behind, subject, 0, func(m *stored) bool {
				if m.Seq >= behindTo {
					return false
				}
				behind = m.Seq + 1
				fn(m.message())
				return ctx.Err() == nil
			})
			if err == nil && ctx.Err() == nil {
				behind = behindTo
			}
		}
		if err == nil && ctx.Err() == nil {
			err = c.walk(ctx, si, next, subject, 0, func(m *stored) bool {
				if m.Seq < next { // the stream was created again
					return false
				}
				emit(m)
				next, got = m.Seq+1, true
				recent = append(recent, mark{m.Seq, m.Time})
				return ctx.Err() == nil
			})
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && (hasCode(err, errStreamNotFound) || isDenied(err) || c.nc.IsClosed()):
			return err
		case err != nil:
			// a leader election, a server that stops: is it still there?
			if fresh, e := c.stream(ctx, log); e == nil {
				refresh(fresh)
			} else if ctx.Err() == nil && (hasCode(e, errStreamNotFound) || isDenied(e)) {
				return e
			}
			pause = slow
			continue
		case got:
			pause = fast
		default:
			pause = min(pause*3/2, slow)
		}
		if time.Since(checked) < check {
			continue
		}
		if fresh, e := c.stream(ctx, log); e == nil {
			was := next
			if refresh(fresh); !got && next == was && behind == behindTo {
				if n := missed(fresh.State.LastSeq + 1); n > 0 {
					fn(db.Message{Lost: n})
					next = fresh.State.LastSeq + 1
				}
			}
		} else if ctx.Err() == nil && hasCode(e, errStreamNotFound) {
			return e
		}
	}
}

func (c *conn) LogConsumers(ctx context.Context, _, log string) ([]db.LogConsumer, error) {
	cs, err := c.consumers(ctx, log)
	if err != nil {
		return nil, err
	}
	out := make([]db.LogConsumer, 0, len(cs))
	for _, ci := range cs {
		if ci.silent {
			out = append(out, db.LogConsumer{Name: ci.Name, State: notAnswering})
			continue
		}
		lc := db.LogConsumer{Name: ci.Name, Position: strconv.FormatUint(ci.Delivered.Stream, 10), Consumers: ci.Waiting,
			Pending: ci.AckPending, Lag: int64(ci.Pending), Redelivered: ci.Redelivered}
		var st []string
		if ci.Config.DeliverSubject != "" {
			lc.Consumers = 0
			if st = append(st, "push"); ci.PushBound {
				lc.Consumers = 1
			}
		} else {
			st = append(st, "pull")
		}
		if ci.Paused {
			st = append(st, "paused for "+db.FormatTTL(ci.PauseLeft))
		}
		if ci.Config.Durable == "" {
			st = append(st, "ephemeral")
		}
		if f := ci.filters(); len(f) > 0 {
			st = append(st, "filter "+strings.Join(f, " "))
		}
		if ci.Cluster != nil && ci.Cluster.Leader == "" && len(ci.Cluster.Replicas) > 0 {
			st = append(st, "no leader")
		}
		lc.State = strings.Join(st, ", ")
		out = append(out, lc)
	}
	return out, nil
}

func (c *conn) LogPending(context.Context, string, string, string, int) ([]db.PendingMessage, error) {
	return nil, &db.Error{Msg: c.LogTraits().NoPending, Err: db.ErrNotSupported}
}

func (c *conn) LogStatement(op, log string, args ...string) (string, error) {
	arg := func(i int) string {
		if i < len(args) {
			return strings.TrimSpace(args[i])
		}
		return ""
	}
	if err := checkName("stream", log); err != nil {
		return "", err
	}
	switch op {
	case "createConsumer", "setPosition", "deleteConsumer", "pauseConsumer", "resumeConsumer":
		if arg(0) == "" {
			return "", errors.New("type the name of the consumer")
		}
		if err := checkName("consumer", arg(0)); err != nil {
			return "", err
		}
	}
	switch op {
	case "publish":
		if arg(0) == "" || len(args) < 2 {
			return "", errors.New("a message needs a subject and a payload")
		}
		return c.MessageStatement(db.Message{Subject: arg(0), Payload: args[1]}, true)
	case "delete":
		if len(args) == 0 {
			return "", errors.New("select the messages to delete")
		}
		for _, a := range args {
			if !isDigits(a) {
				return "", fmt.Errorf("%q is not a sequence", a)
			}
		}
		return command(append([]string{"stream", "rmm", log}, args...)...), nil
	case "trim":
		if !isDigits(arg(0)) {
			return "", errors.New("type how many messages to keep")
		}
		return command("stream", "purge", log, "--keep", arg(0)), nil
	case "purge":
		out := []string{"stream", "purge", log}
		if s := arg(0); s != "" {
			if err := checkSubject(s, true); err != nil {
				return "", err
			}
			out = append(out, "--subject", s)
		}
		if s := arg(1); s != "" {
			if !isDigits(s) {
				return "", fmt.Errorf("%q is not a sequence", s)
			}
			out = append(out, "--seq", s)
		}
		if s := arg(2); s != "" {
			if !isDigits(s) {
				return "", errors.New("type how many messages to keep")
			}
			if arg(1) != "" {
				return "", errors.New("give either the sequence to stop at or how many messages to keep")
			}
			out = append(out, "--keep", s)
		}
		return command(out...), nil
	case "createConsumer":
		pos := arg(1)
		if pos == "" {
			pos = "all"
		}
		if _, err := deliverPolicy(pos); err != nil {
			return "", err
		}
		return command("consumer", "add", log, arg(0), "--deliver", pos), nil
	case "setPosition":
		if !isDigits(arg(1)) || strings.Trim(arg(1), "0") == "" { // the server takes 0 for the last acknowledged one
			return "", errors.New("type the sequence to start again from (1 = the first message)")
		}
		return command("consumer", "reset", log, arg(0), "--seq", arg(1)), nil
	case "deleteConsumer":
		return command("consumer", "rm", log, arg(0)), nil
	case "pauseConsumer":
		if _, err := pauseUntil(arg(1)); err != nil {
			return "", err
		}
		return command("consumer", "pause", log, arg(0), arg(1)), nil
	case "resumeConsumer":
		return command("consumer", "resume", log, arg(0)), nil
	}
	return "", db.ErrNotSupported
}

// pauseUntil reads the end of a pause: a date or how long it lasts.
func pauseUntil(s string) (time.Time, error) {
	if d, err := db.ParseTTL(s); err == nil && d > 0 && !isDigits(s) {
		return time.Now().Add(d), nil
	}
	if p, err := parsePlace(s, false); err == nil && p.at.After(time.Now()) {
		return p.at, nil
	}
	return time.Time{}, errors.New("type how long the pause lasts (30m, 2h) or a date to come (2026-01-31 10:00)")
}

// deliverPolicy reads where a new consumer starts.
func deliverPolicy(s string) (map[string]any, error) {
	switch s {
	case "all", "last", "new", "last_per_subject":
		return map[string]any{"deliver_policy": s}, nil
	case "subject":
		return map[string]any{"deliver_policy": "last_per_subject"}, nil
	}
	p, err := parsePlace(s, false)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%q is not a start: all, new, last, last_per_subject, a sequence, a date or an age", s)
	case p.at.IsZero():
		return map[string]any{"deliver_policy": "by_start_sequence", "opt_start_seq": p.seq}, nil
	}
	return map[string]any{"deliver_policy": "by_start_time", "opt_start_time": p.at.UTC()}, nil
}

// checkHeader refuses headers that would break the message apart.
func checkHeader(k, v string) error {
	if k == "" || strings.IndexFunc(k, func(r rune) bool { return r <= ' ' || r == ':' || r >= 0x7f }) >= 0 {
		return fmt.Errorf("invalid header name %q", k)
	}
	if strings.ContainsAny(v, "\r\n") {
		return fmt.Errorf("the header %s has a line end in its value", k)
	}
	return nil
}

// MessageStatement publishes a message; stored waits for the stream.
func (c *conn) MessageStatement(m db.Message, stored bool) (string, error) {
	if err := checkSubject(m.Subject, false); err != nil {
		return "", err
	}
	args := []string{"pub", m.Subject, str(m.Payload)}
	if strings.HasPrefix(args[2], "-") {
		args = []string{"pub", "--", m.Subject, args[2]}
		// flags come before
		args = args[1:]
	}
	flags := []string{}
	for _, h := range m.Headers {
		if err := checkHeader(h[0], h[1]); err != nil {
			return "", err
		}
		flags = append(flags, "-H", h[0]+":"+h[1])
	}
	if m.Reply != "" {
		if err := checkSubject(m.Reply, false); err != nil {
			return "", err
		}
		flags = append(flags, "--reply", m.Reply)
	}
	if stored {
		flags = append(flags, "--jetstream")
	}
	if args[0] == "--" {
		return command(append(append([]string{"pub"}, flags...), args...)...), nil
	}
	return command(append(args, flags...)...), nil
}

// str is the text of a row value.
func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	return db.FormatValue(v, db.KindText)
}

// header builds the headers of a message.
func header(l [][2]string) (natsgo.Header, error) {
	if len(l) == 0 {
		return nil, nil
	}
	h := natsgo.Header{}
	for _, kv := range l {
		if err := checkHeader(kv[0], kv[1]); err != nil {
			return nil, err
		}
		h[kv[0]] = append(h[kv[0]], kv[1])
	}
	return h, nil
}
