package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

// What the longer commands of the console do.

func streamSubjects(ctx context.Context, c *conn, a *call) (*result, error) {
	if err := checkName("stream", a.arg(0)); err != nil {
		return nil, err
	}
	filter := a.flag("filter")
	if filter == "" {
		filter = ">"
	}
	if err := checkSubject(filter, true); err != nil {
		return nil, err
	}
	r := &result{cols: []db.Column{nameCol("subject"), intCol("messages")}, affected: -1}
	off, over := 0, false
	r.next = func(ctx context.Context) ([]db.Row, bool, error) {
		if over {
			return nil, false, nil
		}
		var si struct {
			Total int `json:"total"`
			State struct {
				Subjects map[string]int64 `json:"subjects"`
			} `json:"state"`
		}
		if err := c.js(ctx, "STREAM.INFO."+a.arg(0), map[string]any{"subjects_filter": filter, "offset": off}, &si); err != nil {
			return nil, false, err
		}
		var rows []db.Row
		for _, s := range sortedKeys(si.State.Subjects) {
			rows = append(rows, db.Row{s, si.State.Subjects[s]})
		}
		off += len(rows)
		over = len(rows) == 0 || off >= si.Total
		return rows, !over, nil
	}
	return r, r.first(ctx)
}

func streamView(ctx context.Context, c *conn, a *call) (*result, error) {
	want := 0
	if s := a.arg(1); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("%q is not a number of messages", s)
		}
		want = n
	}
	r := &result{cols: messageCols(), affected: -1}
	q := db.LogQuery{Subject: a.flag("subject")}
	if a.has("last") {
		if a.has("id") || a.has("since") {
			return nil, errors.New("--last reads from the end: it can't be used with --id or --since")
		}
		if q.Limit = want; want == 0 {
			q.Limit = 100
		}
		l, more, err := c.readStream(ctx, a.arg(0), q)
		if err != nil {
			return nil, err
		}
		for _, m := range l {
			r.rows = append(r.rows, messageRow(m))
		}
		if more && want == 0 {
			r.msgs = []string{"The last 100 messages: type how many to read after the name of the stream."}
		}
		return r, nil
	}
	q.Oldest = true
	switch {
	case a.has("id") && a.has("since"):
		return nil, errors.New("give either --id or --since")
	case a.has("id"):
		if q.From = a.flag("id"); !isDigits(q.From) {
			return nil, fmt.Errorf("--id: %q is not a sequence", q.From)
		}
	case a.has("since"):
		q.From = a.flag("since")
	}
	got := 0
	r.next = func(ctx context.Context) ([]db.Row, bool, error) {
		if q.Limit = 500; want > 0 {
			q.Limit = min(500, want-got)
		}
		l, more, err := c.readStream(ctx, a.arg(0), q)
		if err != nil {
			return nil, false, err
		}
		var rows []db.Row
		for _, m := range l {
			rows = append(rows, messageRow(m))
			q.From = strconv.FormatUint(m.Seq+1, 10)
		}
		got += len(l)
		return rows, more && (want == 0 || got < want), nil
	}
	return r, r.first(ctx)
}

func consumerList(ctx context.Context, c *conn, a *call) (*result, error) {
	l, err := c.LogConsumers(ctx, "", a.arg(0))
	if err != nil {
		return nil, err
	}
	r := &result{affected: -1, cols: []db.Column{nameCol("name"), textCol("state"), intCol("not delivered"), intCol("ack pending"), intCol("redelivered"), textCol("last delivered"),
		intCol("waiting")}}
	for _, x := range l {
		r.rows = append(r.rows, db.Row{x.Name, x.State, x.Lag, x.Pending, x.Redelivered, x.Position, x.Consumers})
	}
	return r, nil
}

func consumerCall(verb, did string) func(context.Context, *conn, *call) (*result, error) {
	return func(ctx context.Context, c *conn, a *call) (*result, error) {
		if err := errors.Join(checkName("stream", a.arg(0)), checkName("consumer", a.arg(1))); err != nil {
			return nil, err
		}
		req := map[string]any{}
		switch did {
		case "moved":
			if !c.since(2, 14) && c.level < 4 {
				return nil, &db.Error{Msg: "this server can't move a consumer (NATS 2.14 or later can)", Hint: "Create another consumer starting where you need."}
			}
			if a.has("seq") {
				n, err := strconv.ParseUint(a.flag("seq"), 10, 64)
				if err != nil || n == 0 { // 0 would mean the last acknowledged one
					return nil, fmt.Errorf("--seq: %q is not a sequence", a.flag("seq"))
				}
				req["seq"] = n
			}
		case "paused":
			t, err := pauseUntil(a.arg(2))
			if err != nil {
				return nil, err
			}
			req["pause_until"] = t.UTC()
		}
		var r struct {
			Paused bool          `json:"paused"`
			Left   time.Duration `json:"pause_remaining"`
		}
		if err := c.js(ctx, "CONSUMER."+verb+"."+a.arg(0)+"."+a.arg(1), req, &r); err != nil {
			return nil, err
		}
		if did == "paused" && !r.Paused {
			return nil, errors.New("the server did not pause the consumer")
		}
		if verb == "PAUSE" {
			c.awaitPause(ctx, a.arg(0), a.arg(1), did == "paused")
		}
		if did == "paused" {
			return done("consumer %s paused for %s", a.arg(1), db.FormatTTL(r.Left)), nil
		}
		return done("consumer %s %s", a.arg(1), did), nil
	}
}

// awaitPause waits for a pause or a resume to show in the state of the
// consumer: a cluster answers before applying it, and who reads the list
// right after would get the old state. The change is accepted already, so
// not seeing it (in time, or for lack of permissions) is no error.
func (c *conn) awaitPause(ctx context.Context, stream, name string, paused bool) {
	ctx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	for {
		if ci, err := c.consumer(ctx, stream, name); err != nil || ci.Paused == paused {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func consumerNext(ctx context.Context, c *conn, a *call) (*result, error) {
	n, err := a.count("count", 1)
	if err != nil {
		return nil, err
	}
	if n > 1000 {
		return nil, errors.New("--count: up to 1000 messages")
	}
	wait, err := a.dur("wait", 5*time.Second)
	if err != nil {
		return nil, err
	}
	ci, err := c.consumer(ctx, a.arg(0), a.arg(1))
	if err != nil {
		return nil, err
	}
	if ci.Config.DeliverSubject != "" {
		return nil, &db.Error{Msg: "this is a push consumer: the server sends its messages to " + ci.Config.DeliverSubject}
	}
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return nil, c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	req, _ := json.Marshal(map[string]any{"batch": n, "expires": wait.Nanoseconds()})
	if err := c.nc.PublishRequest(c.api+".CONSUMER.MSG.NEXT."+a.arg(0)+"."+a.arg(1), inbox, req); err != nil {
		return nil, c.mapError(err)
	}
	r := &result{cols: append(messageCols(), intCol("delivery")), affected: -1}
	ctx, cancel := context.WithTimeout(ctx, wait+2*time.Second)
	defer cancel()
	ack := !a.has("no-ack") && a.flag("ack") != "false" && ci.Config.AckPolicy != "none"
	for len(r.rows) < n {
		m, err := sub.NextMsgWithContext(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if err != nil {
			return r.partial(c.mapError(err))
		}
		md, err := m.Metadata()
		if err != nil { // a status
			if st := m.Header.Get("Status"); st == "404" || st == "408" {
				break
			}
			return r.partial(&db.Error{Msg: m.Header.Get("Description"), Code: m.Header.Get("Status")})
		}
		x := &stored{Subject: m.Subject, Seq: md.Sequence.Stream, Time: md.Timestamp, Header: m.Header, Data: m.Data}
		r.rows = append(r.rows, append(messageRow(x), int64(md.NumDelivered)))
		if ack {
			if _, err := c.request(ctx, &natsgo.Msg{Subject: m.Reply, Data: []byte("+ACK")}); err != nil {
				return r.partial(fmt.Errorf("message %d was delivered, but its acknowledgement was not confirmed: %w", x.Seq, err))
			}
		}
	}
	switch {
	case len(r.rows) == 0:
		r.msgs = []string{"No message to deliver."}
	case ack:
		r.msgs = []string{fmt.Sprintf("%d message(s) delivered and acknowledged", len(r.rows))}
	default:
		r.msgs = []string{fmt.Sprintf("%d message(s) delivered, not acknowledged", len(r.rows))}
	}
	return r, nil
}

func keyList(ctx context.Context, c *conn, a *call) (*result, error) {
	if len(a.args) == 0 {
		return list(ctx, c, isBucket, kvStream)
	}
	r := &result{cols: []db.Column{nameCol("key"), intCol("size"), textCol("expires in")}, affected: -1}
	cursor := ""
	r.next = func(ctx context.Context) ([]db.Row, bool, error) {
		p, err := c.ScanKeys(ctx, a.arg(0), db.KeyQuery{Pattern: a.arg(1)}, cursor, 1000)
		if err != nil {
			return nil, false, err
		}
		var rows []db.Row
		for _, k := range p.Keys {
			var ttl any
			if k.TTL >= 0 {
				ttl = db.FormatTTL(k.TTL)
			}
			rows = append(rows, db.Row{k.Key, k.Size, ttl})
		}
		cursor = p.Cursor
		return rows, cursor != "", nil
	}
	r.close = func() {
		if rest, ok := strings.CutPrefix(cursor, "c|"); ok {
			name, _, _ := strings.Cut(rest, "|")
			c.endScan(name)
		}
	}
	return r, r.first(ctx)
}

func revisionRows(key string, l []db.KeyRevision) *result {
	r := &result{cols: []db.Column{nameCol("key"), textCol("value"), intCol("revision"), textCol("operation"), timeCol()}, affected: -1}
	for _, x := range l {
		n, _ := strconv.ParseInt(x.Revision, 10, 64)
		r.rows = append(r.rows, db.Row{key, x.Value, n, x.Op, x.Time})
	}
	return r
}

func keyGet(ctx context.Context, c *conn, a *call) (*result, error) {
	b, err := c.bucket(ctx, a.arg(0))
	if err != nil {
		return nil, err
	}
	key := a.arg(1)
	var m *stored
	live := true
	if a.has("revision") {
		n, err := strconv.ParseUint(a.flag("revision"), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("--revision: %q is not a revision", a.flag("revision"))
		}
		if err := checkKey(key); err != nil {
			return nil, err
		}
		if m, err = c.leaderGet(ctx, b.si.Config.Name, getReq{Seq: n}); errors.Is(err, errNoMsg) || err == nil && m.Subject != b.pre+key {
			return nil, &db.Error{Msg: fmt.Sprintf("%s has no revision %d", key, n)}
		}
		if err != nil {
			return nil, err
		}
	} else if m, live, err = c.current(ctx, b, key); err != nil {
		return nil, err
	}
	if m == nil || !live {
		return nil, &db.Error{Msg: "there is no key " + key + " in " + a.arg(0), Err: db.ErrKeyNotFound}
	}
	x := db.KeyRevision{Revision: strconv.FormatUint(m.Seq, 10), Time: m.Time.Local(), Op: operation(m.Header)}
	if x.Op == "put" {
		x.Value = value(m.Data)
	}
	return revisionRows(key, []db.KeyRevision{x}), nil
}

func keyHistory(ctx context.Context, c *conn, a *call) (*result, error) {
	l, err := c.KeyHistory(ctx, a.arg(0), a.arg(1))
	if err != nil {
		return nil, err
	}
	return revisionRows(a.arg(1), l), nil
}

func objectList(ctx context.Context, c *conn, a *call) (*result, error) {
	if len(a.args) == 0 {
		return list(ctx, c, isStore, objStream)
	}
	r := &result{cols: []db.Column{nameCol("name"), intCol("size"), timeCol(), textCol("description"), textCol("link")}, affected: -1}
	err := c.ListBlobs(ctx, a.arg(0), func(l []db.Blob) error {
		for _, b := range l {
			r.rows = append(r.rows, db.Row{b.Name, b.Size, b.Time, b.Description, b.Link})
		}
		return nil
	})
	if err != nil {
		return r.partial(err)
	}
	return r, nil
}

func objectInfo(ctx context.Context, c *conn, a *call) (*result, error) {
	if len(a.args) == 1 {
		return info(db.ConfigBlobs)(ctx, c, a)
	}
	s, err := c.objects(ctx, a.arg(0))
	if err != nil {
		return nil, err
	}
	o, err := c.object(ctx, s, a.arg(1))
	if err != nil {
		return nil, err
	}
	if o == nil || o.Deleted {
		return nil, &db.Error{Msg: "there is no object " + a.arg(1) + " in " + a.arg(0)}
	}
	b := o.blob()
	r := &result{cols: []db.Column{nameCol("name"), textCol("value")}, affected: -1, rows: []db.Row{{"Name", b.Name}, {"Description", b.Description},
		{"Size", db.HumanBytes(b.Size)}, {"Stored", b.Time.Format("2006-01-02 15:04:05")}, {"Digest", b.Digest}, {"Chunks", strconv.FormatInt(b.Chunks, 10)}}}
	if b.Link != "" {
		r.rows = append(r.rows, db.Row{"Link to", b.Link})
	}
	for _, h := range b.Headers {
		r.rows = append(r.rows, db.Row{h[0], h[1]})
	}
	for _, m := range b.Metadata {
		r.rows = append(r.rows, db.Row{m[0], m[1]})
	}
	return r, nil
}

func liveRow(m db.Message) db.Row {
	var reply any
	if m.Reply != "" {
		reply = m.Reply
	}
	return db.Row{m.Time, m.Subject, m.Payload, headersJSON(m.Headers), reply}
}

func liveResult() *result {
	return &result{cols: []db.Column{timeCol(), nameCol("subject"), textCol("payload"), col("headers", "JSON", db.KindJSON), textCol("reply")}, affected: -1}
}

func request(ctx context.Context, c *conn, a *call) (*result, error) {
	n, err := a.count("replies", 1)
	if err != nil {
		return nil, err
	}
	wait, err := a.dur("timeout", 5*time.Second)
	if err != nil {
		return nil, err
	}
	h, err := a.headers()
	if err != nil {
		return nil, err
	}
	r := liveResult()
	err = c.Request(ctx, db.Message{Subject: a.arg(0), Payload: a.arg(1), Headers: headerList(h)}, wait, n, func(m db.Message) { r.rows = append(r.rows, liveRow(m)) })
	return r, err
}

func subscribe(ctx context.Context, c *conn, a *call) (*result, error) {
	n, err := a.count("count", 100)
	if err != nil {
		return nil, err
	}
	wait, err := a.dur("timeout", 10*time.Second)
	if err != nil {
		return nil, err
	}
	n = min(n, 10_000)
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	r := liveResult()
	size := 0
	note := ""
	err = c.subscribe(ctx, a.args, nil, func(m db.Message) {
		if len(r.rows) < n && size < maxRead {
			r.rows = append(r.rows, liveRow(m))
			size += len(str(m.Payload))
		}
		if len(r.rows) >= n || size >= maxRead {
			cancel()
		}
	}, func(s string) { note = s })
	if err := outer.Err(); err != nil {
		return nil, err
	}
	if errors.Is(err, context.DeadlineExceeded) { // while connecting
		err = errors.New("the time was over before the subscription started")
	}
	if len(r.rows) == 0 {
		r.msgs = []string{"No message in " + wait.String() + "."}
	}
	if note != "" {
		r.msgs = append(r.msgs, note)
	}
	return r, err
}

func connectionRows(ctx context.Context, c *conn) (*result, error) {
	l, total, err := c.operations(ctx, true)
	if err != nil {
		return nil, err
	}
	r := &result{affected: -1, cols: []db.Column{textCol("connection"), textCol("client"), textCol("account"), textCol("address"), textCol("name"), intCol("idle s"), textCol("activity")}}
	for _, o := range l {
		r.rows = append(r.rows, db.Row{o.ID, o.Op, o.NS, o.Client, o.Desc, o.Seconds, o.Command})
	}
	if total > len(l) {
		r.msgs = append(r.msgs, fmt.Sprintf("Only %d of %d connections: the most recently active ones.", len(l), total))
	}
	return r, nil
}

func accountRows(ctx context.Context, c *conn, _ *call) (*result, error) {
	r, err := reportRows(c.Report(ctx, repUser))
	if err != nil {
		return nil, err
	}
	ai, err := c.accountInfo(ctx)
	if err != nil {
		r.rows = append(r.rows, db.Row{"JetStream", err.Error()})
		return r, nil
	}
	r.rows = append(r.rows, db.Row{"streams", ai.Streams}, db.Row{"consumers", ai.Consumers}, db.Row{"stored on disk", db.HumanBytes(ai.Storage) + " of " + limit(ai.Limits.MaxStorage, true)},
		db.Row{"stored in memory", db.HumanBytes(ai.Memory) + " of " + limit(ai.Limits.MaxMemory, true)})
	for i := range r.rows {
		r.rows[i][1] = str(r.rows[i][1])
	}
	return r, nil
}

// printable cuts a payload for a statement: exported rows can hold bytes.
func printable(v any) bool {
	b, ok := v.([]byte)
	return !ok || utf8.Valid(b)
}
