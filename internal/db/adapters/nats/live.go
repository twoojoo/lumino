package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

// Core messaging: subscriptions, publishing, requests.

var (
	_ db.LiveMessages = (*conn)(nil)
	_ db.Requester    = (*conn)(nil)
)

func (*conn) SubjectHint() string {
	return "subjects, separated by spaces: orders.new orders.* events.>"
}

func (c *conn) SubjectPresets(string) [][2]string {
	return [][2]string{
		{"All messages (without the internal ones)", ">"},
		{"JetStream advisories", "$JS.EVENT.ADVISORY.>"},
		{"Changes of the key-value buckets", "$KV.>"},
		{"JetStream API calls", "$JS.API.>"},
	}
}

func (*conn) PublishStatement(subject, payload string) string {
	if strings.HasPrefix(payload, "-") {
		return command("pub", "--", subject, payload)
	}
	return command("pub", subject, payload)
}

// covers reports whether all the subjects of b match a.
func covers(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i, t := range x {
		if t == ">" {
			return len(y) > i
		}
		if i >= len(y) || y[i] == ">" || t != "*" && t != y[i] {
			return false
		}
	}
	return len(x) == len(y)
}

// internal reports whether a subject belongs to the server and to its
// clients: shown only to who asks for it by name.
func (c *conn) internal(subject string) bool {
	return strings.HasPrefix(subject, "$") || strings.HasPrefix(subject, "_INBOX.") || strings.HasPrefix(subject, c.inbox)
}

// Messages waiting to be read; the ones over are dropped and counted.
const (
	livePending = 20_000
	liveBytes   = 32 << 20
)

// Subscribe uses a connection of its own: a burst of messages must not
// close the one of the other views.
func (c *conn) Subscribe(ctx context.Context, _ string, subjects []string, ready func(), fn func(db.Message)) error {
	return c.subscribe(ctx, subjects, ready, fn, nil)
}

// deliveries refuses subjects where a push consumer delivers: listening
// there makes the server deliver (and, for some streams, delete) messages
// meant for an application. Only the very same subject does it: the server
// ignores wildcards when it looks for the clients of a consumer. known is
// false when this user can't list the consumers.
func (c *conn) deliveries(ctx context.Context, subjects []string) (known bool, err error) {
	subjects = slices.DeleteFunc(slices.Clone(subjects), func(s string) bool {
		return slices.ContainsFunc(strings.Split(s, "."), func(p string) bool { return p == "*" || p == ">" })
	})
	if len(subjects) == 0 {
		return true, nil
	}
	l, err := c.streams(ctx)
	switch {
	case noJetStream(err):
		return true, nil
	case isDenied(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("looking for consumers delivering on these subjects: %w", err)
	}
	known = true
	var mx sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, si := range l {
		if !si.silent && si.State.Consumers == 0 {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			cs, e := c.consumers(ctx, si.Config.Name)
			mx.Lock()
			defer mx.Unlock()
			switch {
			case e == nil, hasCode(e, errStreamNotFound):
			case isDenied(e):
				known = false
			default:
				err = errors.Join(err, fmt.Errorf("looking for consumers delivering on these subjects: %w", e))
			}
			known = known && !si.silent
			for _, ci := range cs {
				if known = known && !ci.silent; ci.Config.DeliverGroup == "" && slices.Contains(subjects, ci.Config.DeliverSubject) {
					err = &db.Error{Msg: "not subscribed: the consumer " + ci.Name + " of the stream " + si.Config.Name + " delivers on " + ci.Config.DeliverSubject +
						", and listening there would take the messages of its application", Hint: "Read the messages of the stream " + si.Config.Name + " instead: that changes nothing."}
				}
			}
		}()
	}
	wg.Wait()
	return known, err
}

func (c *conn) subscribe(ctx context.Context, subjects []string, ready func(), fn func(db.Message), note func(string)) error {
	if len(subjects) == 0 {
		return errors.New("type a subject")
	}
	var pats []string
	for _, s := range subjects {
		if err := checkSubject(s, true); err != nil {
			return err
		}
	}
	for i, s := range subjects {
		if !slices.ContainsFunc(subjects, func(o string) bool { return o != s && covers(o, s) && !(wild(o) && c.internal(s)) }) && !slices.Contains(subjects[:i], s) {
			pats = append(pats, s)
		}
	}
	known, err := c.deliveries(ctx, pats)
	if err != nil {
		return err
	}
	if !known && note != nil {
		note("This user can't see all the consumers: if one delivers on these subjects, its messages were taken by this subscription.")
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	own := *c2opts(c)
	own.opts = append(slices.Clone(c.opts), natsgo.ErrorHandler(func(_ *natsgo.Conn, _ *natsgo.Subscription, err error) {
		if m := quotedSubject.FindStringSubmatch(err.Error()); m != nil && strings.EqualFold(m[1], "subscription") {
			fail(denied(m[1], m[2], err))
		}
	}), natsgo.ClosedHandler(func(nc *natsgo.Conn) {
		if err := nc.LastError(); err != nil {
			fail(c.mapError(err))
		} else {
			fail(errors.New("the connection was closed"))
		}
	}))
	nc, err := own.dial(ctx)
	if err != nil {
		return err
	}
	defer nc.Close()
	// one channel for all the subscriptions keeps the messages in order
	raw := make(chan *natsgo.Msg, 512)
	index := map[string]int{} // of the subscriptions, by subject
	subs := make([]*natsgo.Subscription, len(pats))
	for i, p := range pats {
		index[p] = i
		if subs[i], err = nc.ChanSubscribe(p, raw); err != nil {
			return c.mapError(err)
		}
	}
	wanted := func(m *natsgo.Msg) bool {
		hidden := c.internal(m.Subject)
		i := index[m.Sub.Subject]
		if hidden && wild(pats[i]) {
			return false
		}
		// a message matching several patterns is shown once
		for _, o := range pats[:i] {
			if matches(o, m.Subject) && !(hidden && wild(o)) {
				return false
			}
		}
		return true
	}
	ch := make(chan *natsgo.Msg, livePending)
	var mx sync.Mutex
	size, lost := 0, int64(0)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-raw:
				if !wanted(m) {
					continue
				}
				mx.Lock()
				if size+m.Size() > liveBytes && size > 0 {
					lost++
				} else {
					select {
					case ch <- m:
						size += m.Size()
					default:
						lost++
					}
				}
				mx.Unlock()
			}
		}
	}()
	dropped := 0 // by the client, before the ones counted here
	before := nc.LastError()
	flush, done := context.WithTimeout(ctx, requestTimeout) // it wants a deadline
	err = nc.FlushWithContext(flush)
	done()
	if err != nil {
		if cause := context.Cause(ctx); cause != nil && ctx.Err() != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
		return c.mapError(err)
	}
	if err := refusal(before, nc.LastError(), ""); err != nil {
		return err
	}
	if ready != nil {
		ready()
	}
	for {
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
				return cause
			}
			return nil
		case m := <-ch:
			mx.Lock()
			size -= m.Size()
			n := lost
			lost = 0
			mx.Unlock()
			total := 0
			for _, sub := range subs {
				d, _ := sub.Dropped()
				total += d
			}
			n += int64(total - dropped)
			dropped = total
			out := live(m)
			out.Lost = n
			fn(out)
		}
	}
}

// wild reports whether a pattern takes subjects of any kind.
func wild(p string) bool { return p[0] == '*' || p[0] == '>' }

// c2opts copies what dialing needs.
func c2opts(c *conn) *conn { return &conn{cfg: c.cfg, nc: c.nc} }

func live(m *natsgo.Msg) db.Message {
	return db.Message{Time: time.Now(), Subject: m.Subject, Payload: value(m.Data), Headers: headerList(m.Header), Reply: m.Reply}
}

// refusal turns the error the server sent between two moments into the
// refusal of a subject ("" = any).
func refusal(before, after error, subject string) error {
	if after == nil || after == before { //nolint:errorlint // the same value, not the same kind
		return nil
	}
	m := quotedSubject.FindStringSubmatch(after.Error())
	if m == nil || subject != "" && m[2] != subject {
		return nil
	}
	return denied(m[1], m[2], after)
}

// publish sends a message that nobody has to confirm, and makes sure that
// the server got it and accepted it.
func (c *conn) publish(ctx context.Context, m *natsgo.Msg) error {
	before := c.nc.LastError()
	if err := c.nc.PublishMsg(m); err != nil {
		return c.mapError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := c.nc.FlushWithContext(ctx); err != nil {
		return &db.Error{Msg: "the message was sent, but the server did not confirm that it got it", Err: c.mapError(err)}
	}
	return refusal(before, c.nc.LastError(), m.Subject)
}

func (c *conn) Request(ctx context.Context, m db.Message, wait time.Duration, limit int, fn func(db.Message)) error {
	if err := checkSubject(m.Subject, false); err != nil {
		return err
	}
	h, err := header(m.Headers)
	if err != nil {
		return err
	}
	if wait <= 0 {
		wait = 5 * time.Second
	}
	if limit <= 0 {
		limit = 1
	}
	ctx, stop := context.WithTimeout(ctx, wait)
	defer stop()
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	w := c.wait(m.Subject, fail)
	defer c.unwait(w)
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := c.nc.PublishMsg(&natsgo.Msg{Subject: m.Subject, Reply: inbox, Header: h, Data: []byte(str(m.Payload))}); err != nil {
		return c.mapError(err)
	}
	for n := 0; n < limit; n++ {
		r, err := sub.NextMsgWithContext(ctx)
		if err != nil {
			var de *db.Error
			switch cause := context.Cause(ctx); {
			case errors.As(cause, &de):
				return de
			case errors.Is(err, natsgo.ErrNoResponders):
				return &db.Error{Msg: "nobody answers on " + m.Subject + " (no responders)", Err: err}
			case errors.Is(cause, context.DeadlineExceeded) && n > 0:
				return nil
			case errors.Is(cause, context.DeadlineExceeded):
				return &db.Error{Msg: "no answer in " + wait.String() + ": somebody listens on " + m.Subject + ", but didn't answer", Err: err}
			}
			return c.mapError(err)
		}
		if len(r.Data) == 0 && r.Header.Get("Status") == "503" {
			return &db.Error{Msg: "nobody answers on " + m.Subject + " (no responders)", Err: natsgo.ErrNoResponders}
		}
		fn(live(r))
	}
	return nil
}
