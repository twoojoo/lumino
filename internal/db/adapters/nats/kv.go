package nats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nuid"

	"github.com/twoojoo/lumino/internal/db"
)

// Key-value buckets (db.KeyBrowser). A bucket is a stream KV_<bucket> with
// a subject per key; the last message of a subject is the value.

var (
	_ db.KeyBrowser        = (*conn)(nil)
	_ db.KeyHistorian      = (*conn)(nil)
	_ db.KeySpaceDescriber = (*conn)(nil)
	_ db.KeyPurger         = (*conn)(nil)
	_ db.SpaceAnalyzer     = (*conn)(nil)
)

const (
	kvStream = "KV_"
	kvType   = "value"

	hdrOp       = "KV-Operation"
	hdrMarker   = "Nats-Marker-Reason"
	hdrTTL      = "Nats-TTL"
	hdrSize     = "Nats-Msg-Size"
	hdrRollup   = "Nats-Rollup"
	hdrExpected = "Nats-Expected-Last-Subject-Sequence"
)

var (
	bucketRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	keyRe    = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)
)

func checkBucket(s string) error {
	if !bucketRe.MatchString(s) {
		return fmt.Errorf("invalid name of a bucket: %q (letters, digits, _ and -)", s)
	}
	return nil
}

func checkKey(s string) error {
	if !keyRe.MatchString(s) || s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return fmt.Errorf("invalid key %q: letters, digits, - / _ = and dots between the parts", s)
	}
	return nil
}

type bucket struct {
	name     string
	si       *streamInfo
	pre, put string // prefixes of the subjects, to read and to write
}

func (c *conn) bucket(ctx context.Context, name string) (*bucket, error) {
	if err := checkBucket(name); err != nil {
		return nil, err
	}
	si, err := c.stream(ctx, kvStream+name)
	if err != nil {
		if hasCode(err, errStreamNotFound) {
			return nil, &db.Error{Msg: "there is no bucket " + name, Err: err}
		}
		return nil, err
	}
	b := &bucket{name: name, si: si, pre: "$KV." + name + "."}
	b.put = b.pre
	if c.api != "$JS.API" {
		b.put = c.api + "." + b.pre
	}
	if m := si.Config.Mirror; m != nil {
		b.pre = "$KV." + strings.TrimPrefix(m.Name, kvStream) + "."
		b.put = b.pre
		if m.External != nil && m.External.API != "" {
			b.put = m.External.API + "." + b.pre
		} else if c.api != "$JS.API" {
			b.put = c.api + "." + b.pre
		}
	}
	return b, nil
}

// operation is what a revision did to its key.
func operation(h natsgo.Header) string {
	switch op := h.Get(hdrOp); op {
	case "DEL":
		return "delete"
	case "PURGE":
		return "purge"
	case "", "PUT":
	default:
		return strings.ToLower(op)
	}
	switch r := h.Get(hdrMarker); r {
	case "":
		return "put"
	case "MaxAge":
		return "expired"
	default: // Purge, Remove
		return "removed"
	}
}

func gone(h natsgo.Header) bool { return operation(h) != "put" }

// parseTTL reads the header with the time to live of a message.
func parseTTL(s string) (time.Duration, bool) {
	if s == "" || strings.EqualFold(s, "never") {
		return 0, false
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d, d > 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return time.Duration(n) * time.Second, err == nil && n > 0
}

// ttl is what is left to live to a revision: its own expiration, or the
// one of the bucket.
func (b *bucket) ttl(at time.Time, h natsgo.Header) time.Duration {
	left := db.NoTTL
	if d, ok := parseTTL(h.Get(hdrTTL)); ok {
		left = max(time.Until(at.Add(d)), 0)
	}
	if a := b.si.Config.MaxAge; a > 0 && !strings.EqualFold(h.Get(hdrTTL), "never") {
		if d := max(time.Until(at.Add(a)), 0); left < 0 || d < left {
			left = d
		}
	}
	return left
}

func (*conn) KeySeparator() string { return "." }

// valueCol: a key has a value, empty at least.
var valueCol = db.Column{Name: "value", DBType: "STRING", Kind: db.KindText}

func (*conn) KeyTypes() []db.KeyType {
	return []db.KeyType{{Name: kvType, Label: "Value", Short: "VAL", Columns: []db.Column{valueCol}, EditCols: []int{0},
		Single: true, Creates: true}}
}

func (*conn) PatternHint() string { return "part of a key, or subjects: orders.*.state orders.>" }

func (*conn) PrefixPattern(prefix string) string {
	return strings.TrimSuffix(prefix, ".") + ".>"
}

func (*conn) DisplayKey(key string) string { return key }

func (*conn) ReadStatement(bucket, key, _ string) string { return keyCommand("get", bucket, key) }

// keyCommand is a command about a key: its name can start with a dash.
func keyCommand(verb, bucket, key string) string {
	if key != "" && key[0] == '-' {
		return command("kv", verb, "--", bucket, key)
	}
	return command("kv", verb, bucket, key)
}

// keyFilter splits a pattern into the subjects the server filters and what
// is left to check here.
func keyFilter(p string) (subject string, match func(string) bool) {
	p = strings.TrimSpace(p)
	if p == "" || p == ">" || p == "*" {
		return ">", nil
	}
	if !strings.ContainsAny(p, "*>") {
		low := strings.ToLower(p)
		return ">", func(k string) bool { return strings.Contains(strings.ToLower(k), low) }
	}
	if checkSubject(p, true) == nil {
		whole := true
		for _, t := range strings.Split(p, ".") {
			whole = whole && (t == "*" || t == ">" || !strings.ContainsAny(t, "*>"))
		}
		if whole {
			return p, nil
		}
	}
	// * inside a part: anything; the parts before it narrow the listing
	subject = ">"
	parts := strings.Split(p, ".")
	n := 0
	for n < len(parts)-1 && !strings.ContainsAny(parts[n], "*>") && parts[n] != "" {
		n++
	}
	if n > 0 && checkKey(strings.Join(parts[:n], ".")) == nil {
		subject = strings.Join(parts[:n], ".") + ".>"
	}
	rx := regexp.MustCompile("^" + strings.NewReplacer(`\*`, ".*", `>`, ".*").Replace(regexp.QuoteMeta(p)) + "$")
	return subject, rx.MatchString
}

// A listing goes through a consumer of its own, that keeps nothing on disk
// and gets no payloads. The server forgets it when it isn't used.
const scanIdle = 5 * time.Minute

func (c *conn) newScan(ctx context.Context, stream, filter string, headersOnly bool) (string, error) {
	name := "lumino-" + nuid.Next()
	cfg := map[string]any{"name": name, "deliver_policy": "last_per_subject", "ack_policy": "none", "replay_policy": "instant",
		"filter_subject": filter, "headers_only": headersOnly, "mem_storage": true, "num_replicas": 1, "inactive_threshold": scanIdle,
		"max_deliver": 1}
	// known before it is made: if the answer doesn't come, it may exist
	c.mx.Lock()
	c.scans[name] = stream
	c.mx.Unlock()
	err := c.js(ctx, "CONSUMER.CREATE."+stream+"."+name+"."+filter, map[string]any{"stream_name": stream, "action": "create", "config": cfg}, nil)
	if err != nil {
		var refused *apiError
		if errors.As(err, &refused) || isDenied(err) {
			c.mx.Lock()
			delete(c.scans, name)
			c.mx.Unlock()
		} else {
			go c.endScan(name)
		}
		return "", err
	}
	return name, nil
}

func (c *conn) endScan(name string) {
	c.mx.Lock()
	stream, ok := c.scans[name]
	delete(c.scans, name)
	c.mx.Unlock()
	if ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.js(ctx, "CONSUMER.DELETE."+stream+"."+name, nil, nil)
	}
}

// EndScan forgets a scan that nobody goes on with.
func (c *conn) EndScan(cursor string) {
	if kind, rest, _ := strings.Cut(cursor, "|"); kind == "c" {
		name, _, _ := strings.Cut(rest, "|")
		c.endScan(name)
	}
}

var errScanGone = errors.New("the listing is over")

// next takes n messages from a listing; more is false at its end.
func (c *conn) next(ctx context.Context, stream, name string, n int, fn func(*stored)) (more bool, err error) {
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return false, c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	req, _ := json.Marshal(map[string]any{"batch": n, "no_wait": true})
	if err := c.nc.PublishRequest(c.api+".CONSUMER.MSG.NEXT."+stream+"."+name, inbox, req); err != nil {
		return false, c.mapError(err)
	}
	for got := 0; got < n; got++ {
		mctx, cancel := context.WithTimeout(ctx, requestTimeout)
		r, err := sub.NextMsgWithContext(mctx)
		cancel()
		if errors.Is(err, natsgo.ErrNoResponders) {
			return false, errScanGone
		}
		if err != nil {
			return false, c.mapError(err)
		}
		md, err := r.Metadata()
		if err != nil { // a status
			switch st := r.Header.Get("Status"); st {
			case "404", "408":
				return false, nil
			case "503", "409":
				return false, errScanGone
			default:
				return false, &db.Error{Msg: "listing: " + r.Header.Get("Description"), Code: st}
			}
		}
		fn(&stored{Subject: r.Subject, Seq: md.Sequence.Stream, Time: md.Timestamp, Header: r.Header, Data: r.Data})
		if md.NumPending == 0 {
			return false, nil
		}
	}
	return true, nil
}

// Cursors: c|consumer|last sequence, d|next sequence.
func (c *conn) ScanKeys(ctx context.Context, schema string, q db.KeyQuery, cursor string, n int) (db.KeyPage, error) {
	var page db.KeyPage
	b, err := c.bucket(ctx, schema)
	if err != nil {
		c.EndScan(cursor)
		return page, err
	}
	if n <= 0 {
		n = 1000
	}
	filter, match := keyFilter(q.Pattern)
	add := func(m *stored) {
		k := strings.TrimPrefix(m.Subject, b.pre)
		if gone(m.Header) || match != nil && !match(k) {
			return
		}
		ki := db.KeyInfo{Key: k, Type: kvType, TTL: b.ttl(m.Time, m.Header), Size: int64(len(m.Data))}
		if s, err := strconv.ParseInt(m.Header.Get(hdrSize), 10, 64); err == nil {
			ki.Size = s
		}
		page.Keys = append(page.Keys, ki)
	}
	kind, rest, _ := strings.Cut(cursor, "|")
	if kind == "d" {
		from, err := strconv.ParseUint(rest, 10, 64)
		if err != nil {
			return page, errors.New("invalid cursor")
		}
		return page, c.scanDirect(ctx, b, filter, from, n, add, &page)
	}
	name, last := "", uint64(0)
	if kind == "c" {
		var s string
		name, s, _ = strings.Cut(rest, "|")
		last, _ = strconv.ParseUint(s, 10, 64)
	}
	done := last
	for try := 0; len(page.Keys) < n && page.Scanned < 20_000; {
		if name == "" {
			if name, err = c.newScan(ctx, b.si.Config.Name, b.pre+filter, true); err != nil {
				if isDenied(err) && c.batches(b.si) {
					return page, c.scanDirect(ctx, b, filter, last+1, n, add, &page)
				}
				return page, err
			}
		}
		more, err := c.next(ctx, b.si.Config.Name, name, min(max(n, 100), 1000), func(m *stored) {
			if m.Seq <= done { // listed before the consumer was created again
				return
			}
			page.Scanned++
			last = m.Seq
			add(m)
		})
		if errors.Is(err, errScanGone) && try < 3 {
			c.endScan(name)
			name, done = "", last
			try++
			continue
		}
		if err != nil {
			c.endScan(name)
			return page, err
		}
		if !more {
			c.endScan(name)
			return page, nil
		}
	}
	page.Cursor = "c|" + name + "|" + strconv.FormatUint(last, 10)
	return page, nil
}

// scanDirect lists the keys for users who can't create consumers: it reads
// the revisions in order, with their values, and keeps the last ones.
func (c *conn) scanDirect(ctx context.Context, b *bucket, filter string, from uint64, n int, add func(*stored), page *db.KeyPage) error {
	var got []*stored
	pending, err := c.directBatch(ctx, b.si.Config.Name, getReq{Seq: max(from, 1), NextBy: b.pre + filter, Batch: min(max(n, 100), 1000), MaxBytes: batchBytes},
		func(m *stored) { got = append(got, m) })
	if errors.Is(err, errNoMsg) || err == nil && len(got) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	lasts := map[string]uint64{}
	if b.si.Config.MaxPerSubject != 1 {
		var subjects []string
		for _, m := range got {
			if _, ok := lasts[m.Subject]; !ok {
				lasts[m.Subject] = 0
				subjects = append(subjects, m.Subject)
			}
		}
		for part := range slices.Chunk(subjects, 500) {
			// the answers stop at a number of bytes: ask for the rest
			for miss := part; len(miss) > 0; {
				if _, err := c.directBatch(ctx, b.si.Config.Name, getReq{Multi: miss}, func(m *stored) { lasts[m.Subject] = m.Seq }); err != nil && !errors.Is(err, errNoMsg) {
					return err
				}
				left := slices.DeleteFunc(slices.Clone(miss), func(s string) bool { return lasts[s] != 0 })
				if len(left) == len(miss) {
					break // gone since
				}
				miss = left
			}
		}
	}
	for _, m := range got {
		page.Scanned++
		if l, ok := lasts[m.Subject]; !ok || l == m.Seq {
			add(m)
		}
	}
	if pending > 0 {
		page.Cursor = "d|" + strconv.FormatUint(got[len(got)-1].Seq+1, 10)
	}
	return nil
}

// current is the last revision of a key; live is false when it was deleted.
func (c *conn) current(ctx context.Context, b *bucket, key string) (m *stored, live bool, err error) {
	if err := checkKey(key); err != nil {
		return nil, false, err
	}
	m, err = c.lastBy(ctx, b.si.Config.Name, b.pre+key)
	if isDenied(err) && b.si.Config.AllowDirect {
		// good enough to look at; a write still checks the revision
		var d *stored
		_, e := c.directBatch(ctx, b.si.Config.Name, getReq{Multi: []string{b.pre + key}}, func(x *stored) { d = x })
		if m, err = d, e; d == nil && e == nil {
			err = errNoMsg
		}
	}
	if errors.Is(err, errNoMsg) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return m, !gone(m.Header), nil
}

func (c *conn) ReadKey(ctx context.Context, schema, key, _, _ string, _ int) (*db.KeyContent, error) {
	b, err := c.bucket(ctx, schema)
	if err != nil {
		return nil, err
	}
	m, live, err := c.current(ctx, b, key)
	if err != nil {
		return nil, err
	}
	if !live {
		return nil, db.ErrKeyNotFound
	}
	v := value(m.Data)
	col := valueCol
	if _, ok := v.([]byte); ok {
		col = db.Column{Name: "value", DBType: "BYTES", Kind: db.KindBytes}
	}
	kc := &db.KeyContent{Info: db.KeyInfo{Key: key, Type: kvType, TTL: b.ttl(m.Time, m.Header), Size: int64(len(m.Data)), Rev: strconv.FormatUint(m.Seq, 10)},
		Columns: []db.Column{col}, Rows: []db.Row{{v}}, Total: int64(len(m.Data)),
		Details: [][2]string{{"Revision", strconv.FormatUint(m.Seq, 10)}, {"Written", m.Time.Local().Format("2006-01-02 15:04:05")}}}
	if h := b.si.Config.MaxPerSubject; h > 1 {
		kc.Details = append(kc.Details, [2]string{"History", fmt.Sprintf("last %d revisions kept", h)})
	}
	return kc, nil
}

func (c *conn) KeyHistory(ctx context.Context, schema, key string) ([]db.KeyRevision, error) {
	b, err := c.bucket(ctx, schema)
	if err != nil {
		return nil, err
	}
	if err := checkKey(key); err != nil {
		return nil, err
	}
	var out []db.KeyRevision
	size := 0
	err = c.walk(ctx, b.si, 1, b.pre+key, 0, func(m *stored) bool {
		r := db.KeyRevision{Revision: strconv.FormatUint(m.Seq, 10), Time: m.Time.Local(), Op: operation(m.Header), Size: int64(len(m.Data))}
		if r.Op == "put" {
			r.Value = value(m.Data)
		}
		size = cutHistory(out, size+len(m.Data), maxRead)
		out = append(out, r)
		return true
	})
	slices.Reverse(out)
	return out, err
}

// cutHistory forgets the oldest values while there are more than limit
// bytes of them (the last ones matter), and returns what is left.
func cutHistory(out []db.KeyRevision, size, limit int) int {
	for i := 0; i < len(out) && size > limit; i++ {
		if r := &out[i]; r.Value != nil && !r.Cut {
			size -= int(r.Size)
			r.Cut = true
			r.Value = "(" + db.HumanBytes(r.Size) + " not loaded)"
		}
	}
	return size
}

func (c *conn) KeySpaceTraits(ctx context.Context, schema string) (db.KeySpaceTraits, error) {
	t := db.KeySpaceTraits{Stored: "in the bucket", Deleted: "a marker of the deletion stays in the bucket, and the history is kept: purging the key removes the history too"}
	b, err := c.bucket(ctx, schema)
	if err != nil {
		return t, err
	}
	cfg := b.si.Config
	if !cfg.AllowAtomic {
		t.NoRename = "This bucket can't change two keys at once (allow_atomic is off), so a rename could stop halfway: copy the key to its new name, check it, then delete the old one."
	}
	if !cfg.AllowTTL {
		t.NoTTL = "This bucket doesn't take expirations of single keys (limit_marker_ttl is off)."
		if cfg.MaxAge > 0 {
			t.NoTTL += " All its keys expire " + duration(cfg.MaxAge) + " after they are written."
		}
	} else {
		t.TTLNote = "Whole seconds. Changing the expiration writes the value again, as a new revision."
		if cfg.MaxPerSubject != 1 {
			t.TTLNote += " This bucket keeps a history: only keys without older values can expire, or the previous value would come back."
			if cfg.MarkerTTL > time.Second {
				t.TTLNote += " The server raises expirations shorter than " + duration(cfg.MarkerTTL) + "."
			}
		}
	}
	return t, nil
}

// ---- edits ----

// ttlHeader is a time to live as the server takes it: whole seconds.
func ttlHeader(d time.Duration) string {
	return strconv.FormatInt(max(int64((d+time.Second-1)/time.Second), 1), 10) + "s"
}

// putStatement renders the writing of a value.
func putStatement(verb, bucket, key string, v any, ttl *time.Duration, more ...string) string {
	args := []string{"kv", verb}
	s := str(v)
	if ttl != nil && *ttl > 0 {
		args = append(args, "--ttl", ttlHeader(*ttl))
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(key, "-") {
		args = append(args, "--")
	}
	return command(append(append(args, bucket, key, s), more...)...)
}

func (c *conn) checkEdit(e *db.KeyEdit) error {
	if err := errors.Join(checkBucket(e.DB), checkKey(e.Key)); err != nil {
		return err
	}
	if e.Rename != "" {
		if err := checkKey(e.Rename); err != nil {
			return err
		}
	}
	if len(e.Ops) > 1 {
		return errors.New("a key of a bucket has one value")
	}
	for _, op := range e.Ops {
		if len(op.New) == 0 {
			return errors.New("the value can't be missing: delete the key")
		}
	}
	if e.Create && len(e.Ops) == 0 {
		return errors.New("a new key needs a value")
	}
	return nil
}

func (c *conn) KeyStatements(e db.KeyEdit) ([]string, error) {
	if err := c.checkEdit(&e); err != nil {
		return nil, err
	}
	switch {
	case e.Delete:
		return []string{keyCommand("del", e.DB, e.Key)}, nil
	case e.Create:
		return []string{putStatement("create", e.DB, e.Key, e.Ops[0].New[0], e.TTL)}, nil
	}
	const same = "# only if nobody changed the key since it was read\n"
	var v any = "<the current value>"
	if len(e.Ops) == 1 {
		v = e.Ops[0].New[0]
	}
	if e.Rename != "" {
		return []string{"# both or none (atomic batch), only if nobody changed the keys\n" + putStatement("create", e.DB, e.Rename, v, e.TTL),
			keyCommand("del", e.DB, e.Key)}, nil
	}
	if len(e.Ops) == 0 && e.TTL == nil {
		return nil, errors.New("nothing changes")
	}
	note := same
	if len(e.Ops) == 0 {
		note = "# writes the value again with its new expiration, " + strings.TrimPrefix(same, "# ")
	}
	return []string{note + putStatement("put", e.DB, e.Key, v, e.TTL)}, nil
}

// errReveals explains why a revision can't expire.
func errReveals(key string) error {
	return &db.Error{Msg: "nothing was written: this bucket keeps older revisions of " + key + ", and when this one expires the server shows the previous value again",
		Hint: "Purge the key (its history goes away) and create it again with the expiration, or use a bucket with history 1."}
}

// expires checks that a revision living for ttl doesn't uncover an older
// one when it goes away: the server only removes the revision that expired.
func (c *conn) expires(ctx context.Context, b *bucket, key string, ttl time.Duration) error {
	if b.si.Config.MaxPerSubject == 1 {
		return nil
	}
	end := time.Now().Add(max(ttl, b.si.Config.MarkerTTL))
	l := []*stored{}
	if err := c.walk(ctx, b.si, 1, b.pre+key, 0, func(m *stored) bool {
		m.Data = nil
		l = append(l, m)
		return true
	}); err != nil {
		return err
	}
	slices.Reverse(l)
	for _, m := range l {
		left := b.ttl(m.Time, m.Header)
		stays := left < 0 || time.Now().Add(left).After(end.Add(time.Second))
		if stays && gone(m.Header) {
			return nil // the key stays deleted
		}
		if stays {
			return errReveals(key)
		}
	}
	return nil
}

// uncovers refuses to write a revision with the headers h if it would go
// away before an older one of its key.
func (c *conn) uncovers(ctx context.Context, b *bucket, key string, h natsgo.Header) error {
	age := b.si.Config.MaxAge
	d, ok := parseTTL(h.Get(hdrTTL))
	switch {
	case ok && age > 0:
		d = min(d, age)
	case ok:
	case age > 0 && b.si.Config.AllowTTL && !strings.EqualFold(h.Get(hdrTTL), "never"):
		d = age // older revisions may have a longer life of their own
	default:
		return nil
	}
	return c.expires(ctx, b, key, d)
}

const errWrongSequenceConst = 10164 // the same as errWrongSequence, on replicated streams

func conflict(err error) bool { return hasCode(err, errWrongSequence, errWrongSequenceConst) }

// write stores a revision of a key after the revision rev (0 = none).
func (c *conn) write(ctx context.Context, b *bucket, key string, data []byte, h natsgo.Header, rev uint64) (uint64, error) {
	if h == nil {
		h = natsgo.Header{}
	}
	h[hdrExpected] = []string{strconv.FormatUint(rev, 10)}
	a, err := c.store(ctx, &natsgo.Msg{Subject: b.put + key, Header: h, Data: data})
	switch {
	case err == nil:
		return a.Seq, nil
	case conflict(err):
		return 0, db.ErrKeyConflict
	case errors.Is(err, errUnconfirmed):
		// what is stored tells
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if m, _, e := c.current(rctx, b, key); e == nil && m != nil && m.Seq > rev && bytes.Equal(m.Data, data) && operation(m.Header) == operation(h) {
			return m.Seq, nil
		}
	}
	return 0, err
}

func (c *conn) ApplyKeyEdit(ctx context.Context, e db.KeyEdit) error {
	if c.cfg.ReadOnly {
		return errReadOnly
	}
	if err := c.checkEdit(&e); err != nil {
		return err
	}
	b, err := c.bucket(ctx, e.DB)
	if err != nil {
		return err
	}
	if e.TTL != nil && *e.TTL > 0 && !b.si.Config.AllowTTL {
		return errors.New("this bucket doesn't take expirations of single keys (limit_marker_ttl is off)")
	}
	m, live, err := c.current(ctx, b, e.Key)
	if err != nil {
		return err
	}
	rev := uint64(0)
	if m != nil {
		rev = m.Seq
	}
	if e.Create {
		if live {
			return &db.Error{Msg: "the key " + e.Key + " already exists: nothing was written"}
		}
		h := natsgo.Header{}
		if e.TTL != nil && *e.TTL > 0 {
			h.Set(hdrTTL, ttlHeader(*e.TTL))
		}
		if err := c.uncovers(ctx, b, e.Key, h); err != nil {
			return err
		}
		_, err := c.write(ctx, b, e.Key, []byte(str(e.Ops[0].New[0])), h, rev)
		return err
	}
	if !live {
		return db.ErrKeyNotFound
	}
	if e.Rev != "" && e.Rev != strconv.FormatUint(rev, 10) {
		return db.ErrKeyConflict
	}
	if e.Delete {
		h := natsgo.Header{hdrOp: {"DEL"}}
		if err := c.uncovers(ctx, b, e.Key, h); err != nil {
			return err
		}
		_, err := c.write(ctx, b, e.Key, nil, h, rev)
		return err
	}
	data := m.Data
	if len(e.Ops) == 1 {
		if op := e.Ops[0]; len(op.Old) > 0 && str(op.Old[0]) != string(m.Data) {
			return db.ErrKeyConflict
		}
		data = []byte(str(e.Ops[0].New[0]))
	}
	h := natsgo.Header{}
	switch {
	case e.TTL != nil && *e.TTL > 0:
		h.Set(hdrTTL, ttlHeader(*e.TTL))
	case e.TTL == nil: // the key keeps the expiration it had
		if d, ok := parseTTL(m.Header.Get(hdrTTL)); ok {
			h.Set(hdrTTL, ttlHeader(time.Until(m.Time.Add(d))))
		} else if v := m.Header.Get(hdrTTL); v != "" {
			h.Set(hdrTTL, v)
		}
	}
	target := e.Key
	if e.Rename != "" {
		target = e.Rename
	}
	if err := c.uncovers(ctx, b, target, h); err != nil {
		return err
	}
	if e.Rename == "" {
		_, err := c.write(ctx, b, e.Key, data, h, rev)
		return err
	}
	if !b.si.Config.AllowAtomic {
		return &db.Error{Msg: "this bucket can't change two keys at once (allow_atomic is off): nothing was written",
			Hint: "Copy the key to its new name, then delete the old one."}
	}
	to, exists, err := c.current(ctx, b, e.Rename)
	if err != nil {
		return err
	}
	if exists {
		return &db.Error{Msg: "the key " + e.Rename + " already exists: nothing was written"}
	}
	toRev := uint64(0)
	if to != nil {
		toRev = to.Seq
	}
	id := nuid.Next()
	h["Nats-Batch-Id"], h["Nats-Batch-Sequence"], h[hdrExpected] = []string{id}, []string{"1"}, []string{strconv.FormatUint(toRev, 10)}
	first := &natsgo.Msg{Subject: b.put + e.Rename, Header: h, Data: data}
	second := &natsgo.Msg{Subject: b.put + e.Key, Header: natsgo.Header{hdrOp: {"DEL"}, "Nats-Batch-Id": {id}, "Nats-Batch-Sequence": {"2"},
		"Nats-Batch-Commit": {"1"}, hdrExpected: {strconv.FormatUint(rev, 10)}}}
	if _, err := c.store(ctx, first); err != nil {
		if conflict(err) {
			return db.ErrKeyConflict
		}
		return err // without its end the server drops the batch
	}
	a, err := c.store(ctx, second)
	switch {
	case conflict(err):
		return db.ErrKeyConflict
	case errors.Is(err, errUnconfirmed):
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if old, live, e2 := c.current(rctx, b, e.Key); e2 == nil && !live && old != nil && old.Seq > rev {
			if n, live, e2 := c.current(rctx, b, e.Rename); e2 == nil && live && bytes.Equal(n.Data, data) {
				return nil
			}
		}
		return err
	case err != nil:
		return err
	case a.Count != 2:
		return errors.New("the server did not confirm the whole rename: read both keys again")
	}
	return nil
}

var errReadOnly = &db.Error{Msg: "read-only connection: nothing was written"}

func (c *conn) DeleteKeys(ctx context.Context, schema string, keys []string, progress func(int64)) (int64, error) {
	return c.mark(ctx, schema, keys, func() natsgo.Header { return natsgo.Header{hdrOp: {"DEL"}} }, progress)
}

func (c *conn) PurgeKeys(ctx context.Context, schema string, keys []string, progress func(int64)) (int64, error) {
	return c.mark(ctx, schema, keys, func() natsgo.Header { return natsgo.Header{hdrOp: {"PURGE"}, hdrRollup: {"sub"}} }, progress)
}

// mark writes deletions, some at a time; the first error stops them.
func (c *conn) mark(ctx context.Context, schema string, keys []string, h func() natsgo.Header, progress func(int64)) (int64, error) {
	if c.cfg.ReadOnly {
		return 0, errReadOnly
	}
	b, err := c.bucket(ctx, schema)
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		if err := checkKey(k); err != nil {
			return 0, err
		}
	}
	var done, next atomic.Int64
	var mx sync.Mutex
	var first error
	var wg sync.WaitGroup
	for range min(16, len(keys)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mx.Lock()
				stop := first != nil
				mx.Unlock()
				i := int(next.Add(1)) - 1
				if stop || i >= len(keys) || ctx.Err() != nil {
					return
				}
				hs := h()
				err := error(nil)
				if hs.Get(hdrRollup) == "" { // a purge leaves nothing to uncover
					err = c.uncovers(ctx, b, keys[i], hs)
				}
				if err == nil {
					_, err = c.store(ctx, &natsgo.Msg{Subject: b.put + keys[i], Header: hs})
				}
				if err != nil {
					mx.Lock()
					first = errors.Join(first, err)
					mx.Unlock()
					return
				}
				if n := done.Add(1); progress != nil && (n%100 == 0 || int(n) == len(keys)) {
					mx.Lock()
					progress(n)
					mx.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	return done.Load(), first
}

// ---- space ----

// groupOf is the pattern of the keys similar to one.
func groupOf(key string) string {
	parts := strings.Split(key, ".")
	for i, p := range parts {
		digits := 0
		for _, r := range p {
			if r >= '0' && r <= '9' {
				digits++
			}
		}
		if len(parts) > 1 && i == len(parts)-1 || digits > 0 && (digits*2 >= len(p) || len(p) >= 16) || len(p) > 40 {
			parts[i] = "*"
		}
	}
	return strings.Join(parts, ".")
}

// AnalyzeSpace sums the values of the keys by the parts of their names:
// neither the history nor the overhead of the storage.
func (c *conn) AnalyzeSpace(ctx context.Context, schema string, maxKeys int, progress func(int64)) (*db.SpaceReport, error) {
	b, err := c.bucket(ctx, schema)
	if err != nil {
		return nil, err
	}
	rep := &db.SpaceReport{Total: b.si.State.Subjects}
	groups := map[string]*db.SpaceGroup{}
	const top = 100
	biggest := func() {
		sort.SliceStable(rep.Biggest, func(i, j int) bool { return rep.Biggest[i].Size > rep.Biggest[j].Size })
		rep.Biggest = rep.Biggest[:min(top, len(rep.Biggest))]
	}
	cursor := ""
	for {
		p, err := c.ScanKeys(ctx, schema, db.KeyQuery{}, cursor, 1000)
		if err != nil {
			return nil, err
		}
		for _, k := range p.Keys {
			rep.Sampled++
			rep.Bytes += k.Size
			name := groupOf(k.Key)
			g := groups[name]
			if g == nil {
				g = &db.SpaceGroup{Prefix: name, Types: kvType}
				groups[name] = g
			}
			g.Keys++
			g.Bytes += k.Size
			if k.TTL == db.NoTTL {
				g.NoTTL++
			}
			if k.Size > g.BigSize || g.Biggest == "" {
				g.Biggest, g.BigSize = k.Key, k.Size
			}
			rep.Biggest = append(rep.Biggest, k)
		}
		if len(rep.Biggest) > 10*top {
			biggest()
		}
		if progress != nil {
			progress(rep.Sampled)
		}
		if cursor = p.Cursor; cursor == "" {
			rep.Total = rep.Sampled // without the markers of the deleted keys
			break
		}
		if rep.Sampled >= int64(maxKeys) {
			if name, _, _ := strings.Cut(strings.TrimPrefix(cursor, "c|"), "|"); strings.HasPrefix(cursor, "c|") {
				c.endScan(name)
			}
			break
		}
	}
	biggest()
	for _, n := range sortedKeys(groups) {
		rep.Groups = append(rep.Groups, *groups[n])
	}
	sort.SliceStable(rep.Groups, func(i, j int) bool { return rep.Groups[i].Bytes > rep.Groups[j].Bytes })
	return rep, nil
}
