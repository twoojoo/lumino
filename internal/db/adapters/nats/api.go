package nats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
)

// The JetStream API, spoken directly: configurations stay JSON, so that
// settings this program doesn't know survive an edit.

// apiError is the error of a JetStream answer.
type apiError struct {
	Code        int    `json:"code"`
	ErrCode     int    `json:"err_code"`
	Description string `json:"description"`
}

func (e *apiError) Error() string { return e.Description }

// Codes of the server's errors.
const (
	errStreamNotFound   = 10059
	errConsumerNotFound = 10014
	errNoMessage        = 10037
	errWrongSequence    = 10071
	errNoAccountJS      = 10039
	errNoServerJS       = 10076
	errAtomicOff        = 10174
	errTTLOff           = 10166
)

func hasCode(err error, codes ...int) bool {
	var e *apiError
	if errors.As(err, &e) {
		for _, c := range codes {
			if e.ErrCode == c {
				return true
			}
		}
	}
	return false
}

func isDenied(err error) bool {
	var e *db.Error
	return errors.As(err, &e) && e.Code == "PERMISSION"
}

func (c *conn) apiErr(e *apiError) error {
	out := &db.Error{Msg: e.Description, Err: e}
	if e.ErrCode != 0 {
		out.Code = strconv.Itoa(e.ErrCode)
	}
	switch e.ErrCode {
	case errNoAccountJS:
		out.Msg = "JetStream is not enabled for the account of this user"
	case errNoServerJS:
		out.Msg = "JetStream is not enabled on this server"
	case errAtomicOff:
		out.Hint = "The stream needs allow_atomic."
	case errTTLOff:
		out.Hint = "The stream needs allow_msg_ttl (for a bucket: limit_marker_ttl)."
	}
	if out.Msg == "" {
		out.Msg = fmt.Sprintf("JetStream error %d", e.Code)
	}
	return out
}

// noJetStream reports whether err says that there is no JetStream here.
func noJetStream(err error) bool {
	return hasCode(err, errNoAccountJS, errNoServerJS) || errors.Is(err, natsgo.ErrNoResponders)
}

// js calls the JetStream API: subject comes after the prefix.
func (c *conn) js(ctx context.Context, subject string, req, resp any) error {
	var data []byte
	switch x := req.(type) {
	case nil:
	case []byte:
		data = x
	default:
		var err error
		if data, err = json.Marshal(req); err != nil {
			return err
		}
	}
	r, err := c.request(ctx, &natsgo.Msg{Subject: c.api + "." + subject, Data: data})
	if err != nil {
		if errors.Is(err, natsgo.ErrNoResponders) {
			e := &db.Error{Msg: "JetStream is not available here", Err: err}
			if d := c.cfg.Param(paramDomain); d != "" {
				e.Msg = "no JetStream answers for the domain " + d
			}
			return e
		}
		return err
	}
	var e struct {
		Error *apiError `json:"error"`
	}
	if err := json.Unmarshal(r.Data, &e); err != nil {
		return fmt.Errorf("answer of the JetStream API: %w", err)
	}
	if e.Error != nil {
		return c.apiErr(e.Error)
	}
	if resp == nil {
		return nil
	}
	return json.Unmarshal(r.Data, resp)
}

type accountInfo struct {
	Memory    int64  `json:"memory"`
	Storage   int64  `json:"storage"`
	Streams   int64  `json:"streams"`
	Consumers int64  `json:"consumers"`
	Domain    string `json:"domain"`
	API       struct {
		Level  int   `json:"level"`
		Total  int64 `json:"total"`
		Errors int64 `json:"errors"`
	} `json:"api"`
	Limits limits            `json:"limits"`
	Tiers  map[string]tier   `json:"tiers"`
	Extra  map[string]string `json:"-"`
}

type limits struct {
	MaxMemory    int64 `json:"max_memory"`
	MaxStorage   int64 `json:"max_storage"`
	MaxStreams   int64 `json:"max_streams"`
	MaxConsumers int64 `json:"max_consumers"`
}

type tier struct {
	Memory    int64  `json:"memory"`
	Storage   int64  `json:"storage"`
	Streams   int64  `json:"streams"`
	Consumers int64  `json:"consumers"`
	Limits    limits `json:"limits"`
}

func (c *conn) accountInfo(ctx context.Context) (*accountInfo, error) {
	var ai accountInfo
	return &ai, c.js(ctx, "INFO", nil, &ai)
}

type userInfo struct {
	User        string          `json:"user"`
	Account     string          `json:"account"`
	Permissions json.RawMessage `json:"permissions"`
	Expires     int64           `json:"expires"`
}

func (c *conn) userInfo(ctx context.Context) (*userInfo, error) {
	r, err := c.request(ctx, &natsgo.Msg{Subject: "$SYS.REQ.USER.INFO"})
	if err != nil {
		return nil, err
	}
	var v struct {
		Data  userInfo  `json:"data"`
		Error *apiError `json:"error"`
	}
	if err := json.Unmarshal(r.Data, &v); err != nil {
		return nil, err
	}
	if v.Error != nil {
		return nil, c.apiErr(v.Error)
	}
	return &v.Data, nil
}

// streamConfig are the settings this program looks at.
type streamConfig struct {
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	Subjects      []string          `json:"subjects"`
	Retention     string            `json:"retention"`
	Storage       string            `json:"storage"`
	Compression   string            `json:"compression"`
	Discard       string            `json:"discard"`
	MaxMsgs       int64             `json:"max_msgs"`
	MaxBytes      int64             `json:"max_bytes"`
	MaxAge        time.Duration     `json:"max_age"`
	MaxMsgSize    int64             `json:"max_msg_size"`
	MaxPerSubject int64             `json:"max_msgs_per_subject"`
	Replicas      int               `json:"num_replicas"`
	Sealed        bool              `json:"sealed"`
	DenyDelete    bool              `json:"deny_delete"`
	DenyPurge     bool              `json:"deny_purge"`
	AllowDirect   bool              `json:"allow_direct"`
	AllowRollup   bool              `json:"allow_rollup_hdrs"`
	AllowTTL      bool              `json:"allow_msg_ttl"`
	AllowAtomic   bool              `json:"allow_atomic"`
	MarkerTTL     time.Duration     `json:"subject_delete_marker_ttl"`
	Metadata      map[string]string `json:"metadata"`
	Mirror        *streamSource     `json:"mirror"`
	Sources       []streamSource    `json:"sources"`
}

type streamSource struct {
	Name     string `json:"name"`
	External *struct {
		API string `json:"api"`
	} `json:"external"`
	Lag    uint64        `json:"lag"`
	Active time.Duration `json:"active"`
	Error  *apiError     `json:"error"`
}

type clusterInfo struct {
	Name     string `json:"name"`
	Leader   string `json:"leader"`
	Replicas []struct {
		Name    string        `json:"name"`
		Current bool          `json:"current"`
		Offline bool          `json:"offline"`
		Active  time.Duration `json:"active"`
		Lag     uint64        `json:"lag"`
	} `json:"replicas"`
}

// String tells the leader and the replicas behind it.
func (ci *clusterInfo) String() string {
	if ci == nil || ci.Leader == "" && len(ci.Replicas) == 0 {
		return ""
	}
	s := "leader " + ci.Leader
	if ci.Leader == "" {
		s = "no leader"
	}
	for _, r := range ci.Replicas {
		s += ", " + r.Name
		switch {
		case r.Offline:
			s += " (offline)"
		case !r.Current:
			s += fmt.Sprintf(" (behind by %d)", r.Lag)
		}
	}
	return s
}

type streamInfo struct {
	Raw     json.RawMessage `json:"config"`
	Config  streamConfig    `json:"-"`
	Created time.Time       `json:"created"`
	State   struct {
		Messages  uint64            `json:"messages"`
		Bytes     uint64            `json:"bytes"`
		FirstSeq  uint64            `json:"first_seq"`
		FirstTime time.Time         `json:"first_ts"`
		LastSeq   uint64            `json:"last_seq"`
		LastTime  time.Time         `json:"last_ts"`
		Deleted   int64             `json:"num_deleted"`
		Subjects  int64             `json:"num_subjects"`
		Consumers int64             `json:"consumer_count"`
		BySubject map[string]uint64 `json:"subjects"`
	} `json:"state"`
	silent  bool           // only the name is known: its servers don't answer
	Cluster *clusterInfo   `json:"cluster"`
	Mirror  *streamSource  `json:"mirror"`
	Sources []streamSource `json:"sources"`
}

func (si *streamInfo) decode() error { return json.Unmarshal(si.Raw, &si.Config) }

func (c *conn) stream(ctx context.Context, name string) (*streamInfo, error) {
	if err := checkName("stream", name); err != nil {
		return nil, err
	}
	var si streamInfo
	if err := c.js(ctx, "STREAM.INFO."+name, nil, &si); err != nil {
		return nil, err
	}
	return &si, si.decode()
}

// pages walks the pages of a list of the API.
func pages(limit int, page func(offset int) (n, total int, err error)) error {
	for off := 0; off < limit; {
		n, total, err := page(off)
		if err != nil {
			return err
		}
		if off += n; n == 0 || off >= total {
			break
		}
	}
	return nil
}

// notAnswering stands for the state of what the servers of a cluster only
// told the name of.
const notAnswering = "unavailable: its servers don't answer"

// streams lists the streams of the account by name.
func (c *conn) streams(ctx context.Context) ([]*streamInfo, error) {
	var out []*streamInfo
	seen := map[string]bool{} // the pages move when streams come and go
	err := pages(100_000, func(off int) (int, int, error) {
		var r struct {
			Total   int           `json:"total"`
			Streams []*streamInfo `json:"streams"`
			Missing []string      `json:"missing"`
		}
		if err := c.js(ctx, "STREAM.LIST", map[string]int{"offset": off}, &r); err != nil {
			return 0, 0, err
		}
		for _, si := range r.Streams {
			if err := si.decode(); err != nil {
				return 0, 0, err
			}
			if !seen[si.Config.Name] {
				seen[si.Config.Name] = true
				out = append(out, si)
			}
		}
		n := len(r.Streams)
		for _, name := range r.Missing { // some are in the list too
			if !slices.ContainsFunc(r.Streams, func(si *streamInfo) bool { return si.Config.Name == name }) {
				n++
			}
			if !seen[name] {
				seen[name] = true
				si := &streamInfo{silent: true}
				si.Config.Name = name
				out = append(out, si)
			}
		}
		return n, r.Total, nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Config.Name < out[j].Config.Name })
	return out, err
}

type consumerConfig struct {
	Durable        string            `json:"durable_name"`
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	Deliver        string            `json:"deliver_policy"`
	AckPolicy      string            `json:"ack_policy"`
	AckWait        time.Duration     `json:"ack_wait"`
	MaxDeliver     int64             `json:"max_deliver"`
	MaxAckPending  int64             `json:"max_ack_pending"`
	Filter         string            `json:"filter_subject"`
	Filters        []string          `json:"filter_subjects"`
	DeliverSubject string            `json:"deliver_subject"`
	DeliverGroup   string            `json:"deliver_group"`
	PauseUntil     *time.Time        `json:"pause_until"`
	Inactive       time.Duration     `json:"inactive_threshold"`
	Metadata       map[string]string `json:"metadata"`
}

type position struct {
	Consumer uint64     `json:"consumer_seq"`
	Stream   uint64     `json:"stream_seq"`
	Last     *time.Time `json:"last_active"`
}

type consumerInfo struct {
	silent      bool            // only the name is known: its servers don't answer
	Stream      string          `json:"stream_name"`
	Name        string          `json:"name"`
	Created     time.Time       `json:"created"`
	Raw         json.RawMessage `json:"config"`
	Config      consumerConfig  `json:"-"`
	Delivered   position        `json:"delivered"`
	AckFloor    position        `json:"ack_floor"`
	AckPending  int64           `json:"num_ack_pending"`
	Redelivered int64           `json:"num_redelivered"`
	Waiting     int64           `json:"num_waiting"`
	Pending     uint64          `json:"num_pending"`
	PushBound   bool            `json:"push_bound"`
	Paused      bool            `json:"paused"`
	PauseLeft   time.Duration   `json:"pause_remaining"`
	Cluster     *clusterInfo    `json:"cluster"`
}

func (ci *consumerInfo) decode() error { return json.Unmarshal(ci.Raw, &ci.Config) }

func (ci *consumerInfo) filters() []string {
	if ci.Config.Filter != "" {
		return []string{ci.Config.Filter}
	}
	return ci.Config.Filters
}

func (c *conn) consumer(ctx context.Context, stream, name string) (*consumerInfo, error) {
	if err := errors.Join(checkName("stream", stream), checkName("consumer", name)); err != nil {
		return nil, err
	}
	var ci consumerInfo
	if err := c.js(ctx, "CONSUMER.INFO."+stream+"."+name, nil, &ci); err != nil {
		return nil, err
	}
	return &ci, ci.decode()
}

func (c *conn) consumers(ctx context.Context, stream string) ([]*consumerInfo, error) {
	if err := checkName("stream", stream); err != nil {
		return nil, err
	}
	var out []*consumerInfo
	seen := map[string]bool{}
	err := pages(100_000, func(off int) (int, int, error) {
		var r struct {
			Total     int             `json:"total"`
			Consumers []*consumerInfo `json:"consumers"`
			Missing   []string        `json:"missing"`
		}
		if err := c.js(ctx, "CONSUMER.LIST."+stream, map[string]int{"offset": off}, &r); err != nil {
			return 0, 0, err
		}
		for _, ci := range r.Consumers {
			if err := ci.decode(); err != nil {
				return 0, 0, err
			}
			if !seen[ci.Name] {
				seen[ci.Name] = true
				out = append(out, ci)
			}
		}
		n := len(r.Consumers)
		for _, name := range r.Missing {
			if !slices.ContainsFunc(r.Consumers, func(ci *consumerInfo) bool { return ci.Name == name }) {
				n++
			}
			if !seen[name] {
				seen[name] = true
				out = append(out, &consumerInfo{Name: name, silent: true})
			}
		}
		return n, r.Total, nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// ---- stored messages ----

// stored is a message of a stream.
type stored struct {
	Subject string
	Seq     uint64
	Time    time.Time
	Header  natsgo.Header
	Data    []byte
	pending uint64 // matching messages after this one (batches)
}

func (m *stored) size() int {
	n := len(m.Subject) + len(m.Data)
	for k, vs := range m.Header {
		for _, v := range vs {
			n += len(k) + len(v) + 4
		}
	}
	return n
}

// getReq is a request of the message get APIs.
type getReq struct {
	Seq      uint64   `json:"seq,omitempty"`
	LastBy   string   `json:"last_by_subj,omitempty"`
	NextBy   string   `json:"next_by_subj,omitempty"`
	Batch    int      `json:"batch,omitempty"`
	MaxBytes int      `json:"max_bytes,omitempty"`
	Multi    []string `json:"multi_last,omitempty"`
	UpTo     uint64   `json:"up_to_seq,omitempty"`
}

// errNoMsg: no message matches the request.
var errNoMsg = errors.New("no message found")

// leaderGet reads a message from the leader of the stream: the last word
// on what is stored.
func (c *conn) leaderGet(ctx context.Context, stream string, req getReq) (*stored, error) {
	var r struct {
		Message struct {
			Subject string    `json:"subject"`
			Seq     uint64    `json:"seq"`
			Time    time.Time `json:"time"`
			Hdrs    []byte    `json:"hdrs"`
			Data    []byte    `json:"data"`
		} `json:"message"`
	}
	if err := c.js(ctx, "STREAM.MSG.GET."+stream, req, &r); err != nil {
		if hasCode(err, errNoMessage) {
			return nil, errNoMsg
		}
		return nil, err
	}
	m := &stored{Subject: r.Message.Subject, Seq: r.Message.Seq, Time: r.Message.Time, Data: r.Message.Data}
	if len(r.Message.Hdrs) > 0 {
		h, err := natsgo.DecodeHeadersMsg(r.Message.Hdrs)
		if err != nil {
			return nil, fmt.Errorf("headers of message %d: %w", m.Seq, err)
		}
		m.Header = h
	}
	return m, nil
}

// headers of the direct get answers, added after the ones of the message
var directHeaders = []string{"Nats-Stream", "Nats-Subject", "Nats-Sequence", "Nats-Time-Stamp", "Nats-Num-Pending", "Nats-Last-Sequence", "Nats-UpTo-Sequence"}

// fromDirect turns an answer of the direct get API into the message: the
// message can have headers with the same names (it was republished), the
// server's come last.
func fromDirect(r *natsgo.Msg) (*stored, error) {
	last := map[string]string{}
	h := natsgo.Header{}
	for k, v := range r.Header {
		h[k] = v
	}
	batch := len(h["Nats-Num-Pending"]) > 0
	for _, k := range directHeaders {
		if !batch && (k == "Nats-Num-Pending" || k == "Nats-Last-Sequence" || k == "Nats-UpTo-Sequence") {
			continue
		}
		vs := h[k]
		if len(vs) == 0 {
			continue
		}
		last[k] = vs[len(vs)-1]
		if h[k] = vs[: len(vs)-1 : len(vs)-1]; len(h[k]) == 0 {
			delete(h, k)
		}
	}
	m := &stored{Subject: last["Nats-Subject"], Data: r.Data}
	var err error
	if m.Seq, err = strconv.ParseUint(last["Nats-Sequence"], 10, 64); err != nil {
		return nil, errors.New("the answer of the direct get API has no sequence")
	}
	if m.Time, err = time.Parse(time.RFC3339Nano, last["Nats-Time-Stamp"]); err != nil {
		return nil, fmt.Errorf("time of message %d: %w", m.Seq, err)
	}
	m.pending, _ = strconv.ParseUint(last["Nats-Num-Pending"], 10, 64)
	if len(h) > 0 {
		m.Header = h
	}
	return m, nil
}

// directBatch reads up to req.Batch messages from any replica. pending is
// the number of matching messages left after them.
func (c *conn) directBatch(ctx context.Context, stream string, req getReq, fn func(*stored)) (pending uint64, err error) {
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	subject := c.api + ".DIRECT.GET." + stream
	w := c.wait(subject, fail)
	defer c.unwait(w)
	cause := func(err error) error {
		var de *db.Error
		if errors.As(context.Cause(ctx), &de) {
			return de
		}
		return c.mapError(err)
	}
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return 0, c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	data, err := json.Marshal(req)
	if err != nil {
		return 0, err
	}
	if err := c.nc.PublishRequest(subject, inbox, data); err != nil {
		return 0, c.mapError(err)
	}
	for {
		mctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		r, err := sub.NextMsgWithContext(mctx)
		cancel()
		if err != nil {
			return 0, cause(err)
		}
		if len(r.Data) == 0 && len(r.Header["Nats-Sequence"]) == 0 {
			switch st := r.Header.Get("Status"); st {
			case "":
			case "204":
				pending, _ = strconv.ParseUint(r.Header.Get("Nats-Num-Pending"), 10, 64)
				return pending, nil
			case "404":
				return 0, errNoMsg
			case "503":
				return 0, c.mapError(natsgo.ErrNoResponders)
			default:
				return 0, &db.Error{Msg: "direct get: " + r.Header.Get("Description"), Code: st}
			}
		}
		m, err := fromDirect(r)
		if err != nil {
			return 0, err
		}
		fn(m)
	}
}

// batches reports whether messages can be read many at a time.
func (c *conn) batches(si *streamInfo) bool { return si.Config.AllowDirect && c.level >= 1 }

const (
	batchMsgs  = 1000
	batchBytes = 8 << 20
)

// walk hands out the messages of a stream from a sequence on, in order,
// the ones matching filter ("" = all), until fn returns false. Neither
// the messages nor the consumers of the stream change.
func (c *conn) walk(ctx context.Context, si *streamInfo, from uint64, filter string, want int, fn func(*stored) bool) error {
	if filter == "" {
		filter = ">"
	}
	from = max(from, 1)
	if c.batches(si) {
		read := false
		for {
			ok, next := true, from
			n := batchMsgs
			if want > 0 {
				n = min(want, batchMsgs)
			}
			pending, err := c.directBatch(ctx, si.Config.Name, getReq{Seq: from, NextBy: filter, Batch: n, MaxBytes: batchBytes}, func(m *stored) {
				if next, read = m.Seq+1, true; ok {
					ok = fn(m)
				}
			})
			switch {
			case errors.Is(err, errNoMsg):
				return nil
			case !read && (isDenied(err) || errors.Is(err, natsgo.ErrNoResponders)):
				if e := c.walkSlow(ctx, si, from, filter, fn); e == nil || !isDenied(e) {
					return e
				}
				return err
			case err != nil:
				return err
			}
			if !ok || pending == 0 || next == from {
				return nil
			}
			from = next
		}
	}
	return c.walkSlow(ctx, si, from, filter, fn)
}

// walkSlow asks the leader for the messages one by one, some at a time
// when they are likely to be next to each other.
func (c *conn) walkSlow(ctx context.Context, si *streamInfo, from uint64, filter string, fn func(*stored) bool) error {
	for {
		// the next one, wherever it is
		m, err := c.leaderGet(ctx, si.Config.Name, getReq{Seq: from, NextBy: filter})
		if errors.Is(err, errNoMsg) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fn(m) {
			return nil
		}
		from = m.Seq + 1
		if filter != ">" || from > si.State.LastSeq {
			continue
		}
		for {
			n := int(min(16, si.State.LastSeq-from+1))
			got := make([]*stored, n)
			errs := make([]error, n)
			var wg sync.WaitGroup
			for i := range got {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got[i], errs[i] = c.leaderGet(ctx, si.Config.Name, getReq{Seq: from + uint64(i)})
				}()
			}
			wg.Wait()
			found := 0
			for i, m := range got {
				if errors.Is(errs[i], errNoMsg) {
					continue
				}
				if errs[i] != nil {
					return errs[i]
				}
				if found++; !fn(m) {
					return nil
				}
			}
			from += uint64(n)
			if found < n/2 || from > si.State.LastSeq {
				break // a gap, or the messages arrived since
			}
		}
	}
}

// lastBy reads the last message of a subject, from the leader.
func (c *conn) lastBy(ctx context.Context, stream, subject string) (*stored, error) {
	return c.leaderGet(ctx, stream, getReq{LastBy: subject})
}

// ---- publishing ----

type pubAck struct {
	Stream    string    `json:"stream"`
	Seq       uint64    `json:"seq"`
	Domain    string    `json:"domain"`
	Duplicate bool      `json:"duplicate"`
	Batch     string    `json:"batch"`
	Count     int       `json:"count"`
	Error     *apiError `json:"error"`
}

// errUnconfirmed: the message was sent and nobody knows what became of it.
var errUnconfirmed = errors.New("no confirmation came: the message may have been stored or not")

// store publishes a message that a stream must store.
func (c *conn) store(ctx context.Context, m *natsgo.Msg) (*pubAck, error) {
	r, err := c.request(ctx, m)
	switch {
	case errors.Is(err, natsgo.ErrNoResponders):
		return nil, &db.Error{Msg: "no stream stores the subject " + m.Subject + ": nothing was stored", Err: err}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), errors.Is(err, natsgo.ErrTimeout), errors.Is(err, natsgo.ErrConnectionClosed), errors.Is(err, natsgo.ErrDisconnected):
		return nil, &db.Error{Msg: errUnconfirmed.Error(), Hint: "Read the stream again before publishing it once more.", Err: errors.Join(errUnconfirmed, err)}
	case err != nil:
		return nil, err
	}
	var a pubAck
	if len(bytes.TrimSpace(r.Data)) == 0 { // inside a batch
		return &a, nil
	}
	if err := json.Unmarshal(r.Data, &a); err != nil || a.Error == nil && a.Stream == "" {
		return nil, &db.Error{Msg: "the answer is not the confirmation of a stream: another program answers on " + m.Subject}
	}
	if a.Error != nil {
		return nil, c.apiErr(a.Error)
	}
	return &a, nil
}

// headerList are the headers in a stable order.
func headerList(h natsgo.Header) [][2]string {
	var out [][2]string
	for _, k := range sortedKeys(h) {
		for _, v := range h[k] {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkMonitor validates the address of the HTTP monitoring port.
func checkMonitor(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return errors.New("the monitoring URL must be like http://host:8222") // not shown: it may hold a password
	}
	if u.User != nil {
		return errors.New("the monitoring URL can't hold a password: it is not stored in the keyring")
	}
	return nil
}

// duration writes a duration the way the configurations show it.
func duration(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
