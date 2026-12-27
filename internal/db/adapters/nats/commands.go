package nats

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/cmdlang"
)

// The console runs a subset of the nats command line tool, with the same
// names and flags. The differences: configurations are given inline
// (--config '{…}'), bodies are sent as written (no {{templates}}), nothing
// is read from files, and what the tool asks to confirm is up to the
// policies of the connection.

type flag struct {
	name  string // "--subject", "-s|--subject"
	value string // name of its value, "" = a switch
	help  string
}

type cmd struct {
	path  string // "stream purge"
	alias string // other names of the last word, separated by spaces
	usage string // "STREAM [SEQ]", last one with … for more
	help  string
	kind  db.StmtKind
	flags []flag
	run   func(ctx context.Context, c *conn, a *call) (*result, error)
}

// call is a command line understood.
type call struct {
	cmd   *cmd
	args  []string
	flags map[string][]string // by long name, without dashes
}

func (a *call) arg(i int) string {
	if i < len(a.args) {
		return a.args[i]
	}
	return ""
}

func (a *call) has(f string) bool { return len(a.flags[f]) > 0 }

func (a *call) flag(f string) string {
	if v := a.flags[f]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func (a *call) count(f string, def int) (int, error) {
	if !a.has(f) {
		return def, nil
	}
	n, err := strconv.Atoi(a.flag(f))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("--%s: %q is not a count", f, a.flag(f))
	}
	return n, nil
}

func (a *call) dur(f string, def time.Duration) (time.Duration, error) {
	if !a.has(f) {
		return def, nil
	}
	d, err := db.ParseTTL(a.flag(f))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--%s: %q is not a duration (5s, 10m, 36h…)", f, a.flag(f))
	}
	return d, nil
}

func (a *call) seq(i int) (uint64, error) {
	n, err := strconv.ParseUint(a.arg(i), 10, 64)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%q is not a sequence", a.arg(i))
	}
	return n, nil
}

var (
	force      = flag{"-f|--force", "", "accepted and ignored: the connection decides what to confirm"}
	configFlag = flag{"--config", "JSON", "the configuration, inline"}
	headerFlag = flag{"-H|--header", "NAME:VALUE", "adds a header (can be repeated)"}

	streamFlags = []flag{configFlag,
		{"--subjects", "SUBJECTS", "subjects stored, separated by commas"}, {"--description", "TEXT", ""},
		{"--storage", "file|memory", ""}, {"--retention", "limits|workqueue|interest", ""}, {"--replicas", "N", ""}, {"--discard", "old|new", ""},
		{"--max-msgs", "N", ""}, {"--max-bytes", "N", ""}, {"--max-age", "DURATION", ""}, {"--max-msg-size", "N", ""},
		{"--max-msgs-per-subject", "N", ""}, {"--dupe-window", "DURATION", ""}, {"--compression", "none|s2", ""},
		{"--allow-direct", "", "messages are read from any replica"}, {"--allow-msg-ttl", "", "messages can expire one by one"},
		{"--allow-rollup", "", ""}, {"--deny-delete", "", ""}, {"--deny-purge", "", ""}}
	consumerFlags = []flag{configFlag, {"--description", "TEXT", ""}, {"--filter", "SUBJECT", "can be repeated"},
		{"--ack", "explicit|all|none", ""}, {"--wait", "DURATION", "time to acknowledge"},
		{"--max-deliver", "N", ""}, {"--max-pending", "N", "messages waiting for an ack"}, {"--replay", "instant|original", ""}}
	bucketFlags = []flag{configFlag, {"--description", "TEXT", ""}, {"--ttl", "DURATION", "keys expire after it"}, {"--storage", "file|memory", ""},
		{"--replicas", "N", ""}, {"--max-bucket-size", "BYTES", ""}, {"--compress", "", ""}}
	keysFlags = append(slices.Clone(bucketFlags), flag{"--history", "N", "revisions kept per key"}, flag{"--max-value-size", "BYTES", ""},
		flag{"--marker-ttl", "DURATION", "allows expirations of single keys"})
	publishFlags = []flag{headerFlag, {"--reply", "SUBJECT", "where answers go"}, {"-J|--jetstream", "", "waits until a stream confirms that it stored it"}}
)

// settings of the flags, by kind of object: JSON name and whether it is a
// number (n), a duration (d), a switch (b), a list (l) or a text (t)
var flagSettings = map[string]map[string]string{
	db.ConfigLog: {"subjects": "l subjects", "description": "t description", "storage": "t storage", "retention": "t retention", "replicas": "n num_replicas",
		"discard": "t discard", "max-msgs": "n max_msgs", "max-bytes": "n max_bytes", "max-age": "d max_age", "max-msg-size": "n max_msg_size",
		"max-msgs-per-subject": "n max_msgs_per_subject", "dupe-window": "d duplicate_window", "compression": "t compression", "allow-direct": "b allow_direct",
		"allow-msg-ttl": "b allow_msg_ttl", "allow-rollup": "b allow_rollup_hdrs", "deny-delete": "b deny_delete", "deny-purge": "b deny_purge"},
	db.ConfigConsumer: {"description": "t description", "filter": "l filter_subjects", "ack": "t ack_policy", "wait": "d ack_wait", "max-deliver": "n max_deliver",
		"max-pending": "n max_ack_pending", "replay": "t replay_policy"},
	db.ConfigKeys: {"description": "t description", "ttl": "d ttl", "storage": "t storage", "replicas": "n num_replicas", "max-bucket-size": "n max_bytes",
		"compress": "b compression", "history": "n history", "max-value-size": "n max_value_size", "marker-ttl": "d limit_marker_ttl"},
	db.ConfigBlobs: {"description": "t description", "ttl": "d ttl", "storage": "t storage", "replicas": "n num_replicas", "max-bucket-size": "n max_bytes",
		"compress": "b compression"},
}

// settings merges --config and the other flags.
func (a *call) settings(kind string) (config, error) {
	m := config{}
	if a.has("config") {
		var err error
		if m, err = readConfig(a.flag("config")); err != nil {
			return nil, err
		}
	}
	for f, vs := range a.flags {
		typ, name, ok := strings.Cut(flagSettings[kind][f], " ")
		if !ok {
			continue
		}
		v := vs[len(vs)-1]
		switch typ {
		case "t":
			m[name] = v
		case "b":
			m[name] = v != "false"
		case "n":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("--%s: %q is not a number", f, v)
			}
			m[name] = n
		case "d":
			d, err := toNanos(v)
			if err != nil {
				return nil, fmt.Errorf("--%s: %w", f, err)
			}
			m[name] = d
		case "l":
			l := []any{}
			for _, x := range vs {
				for _, s := range strings.Split(x, ",") {
					if s = strings.TrimSpace(s); s != "" {
						l = append(l, s)
					}
				}
			}
			m[name] = l
		}
	}
	return m, nil
}

func (a *call) headers() (natsgo.Header, error) {
	var l [][2]string
	for _, h := range a.flags["header"] {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			return nil, fmt.Errorf("header %q: write name:value", h)
		}
		l = append(l, [2]string{strings.TrimSpace(k), strings.TrimPrefix(v, " ")})
	}
	return header(l)
}

func done(format string, a ...any) *result {
	return &result{affected: -1, msgs: []string{fmt.Sprintf(format, a...)}}
}

func seqCol() db.Column  { return col("seq", "INTEGER", db.KindInt) }
func timeCol() db.Column { return col("time", "TIMESTAMP", db.KindTimestampTZ) }

func messageCols() []db.Column {
	return []db.Column{seqCol(), timeCol(), nameCol("subject"), textCol("payload"), col("headers", "JSON", db.KindJSON)}
}

func headersJSON(h [][2]string) any {
	if len(h) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < len(h); {
		j := i
		var vs []string
		for ; j < len(h) && h[j][0] == h[i][0]; j++ {
			vs = append(vs, h[j][1])
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(marshal(h[i][0]) + ": ")
		if len(vs) == 1 {
			b.WriteString(marshal(vs[0]))
		} else {
			b.WriteString(marshal(vs))
		}
		i = j
	}
	b.WriteByte('}')
	return b.String()
}

func messageRow(m *stored) db.Row {
	return db.Row{int64(m.Seq), m.Time.Local(), m.Subject, value(m.Data), headersJSON(headerList(m.Header))}
}

func infoRows(info *db.ConfigInfo) *result {
	r := &result{cols: []db.Column{nameCol("name"), textCol("value")}, affected: -1}
	for _, f := range info.Facts {
		r.rows = append(r.rows, db.Row{f[0], f[1]})
	}
	r.rows = append(r.rows, db.Row{"Configuration", info.Config})
	if info.Warning != "" {
		r.msgs = append(r.msgs, info.Warning)
	}
	return r
}

func reportRows(r *db.Report, err error) (*result, error) {
	if err != nil {
		return nil, err
	}
	out := &result{cols: r.Columns, rows: r.Rows, affected: -1}
	if r.Note != "" {
		out.msgs = []string{r.Note}
	}
	if out.cols == nil {
		out.cols = []db.Column{textCol("note")}
		out.rows = []db.Row{{r.Note}}
	}
	return out, nil
}

func info(kind string) func(context.Context, *conn, *call) (*result, error) {
	return func(ctx context.Context, c *conn, a *call) (*result, error) {
		parent, name := "", a.arg(0)
		if kind == db.ConfigConsumer {
			parent, name = name, a.arg(1)
		}
		i, err := c.ReadConfig(ctx, kind, parent, name)
		if err != nil {
			return nil, err
		}
		return infoRows(i), nil
	}
}

// saveBucket is kv add/edit and object add/edit.
func saveBucket(kind string, edit bool) func(context.Context, *conn, *call) (*result, error) {
	return func(ctx context.Context, c *conn, a *call) (*result, error) {
		in, err := a.settings(kind)
		if err != nil {
			return nil, err
		}
		name, pre, what := a.arg(0), kvStream, "bucket"
		if kind == db.ConfigBlobs {
			pre, what = objStream, "object store"
		}
		if err := checkBucket(name); err != nil {
			return nil, err
		}
		if !edit {
			cfg, err := streamOf(kind, name, in, nil)
			if err != nil {
				return nil, err
			}
			if _, err := c.newStream(ctx, pre+name, cfg); err != nil {
				return nil, err
			}
			return done("%s %s created", what, name), nil
		}
		si, err := c.stream(ctx, pre+name)
		if err != nil {
			return nil, err
		}
		base, err := parseConfig(string(si.Raw))
		if err != nil {
			return nil, err
		}
		cfg, err := streamOf(kind, name, in, base)
		if err != nil {
			return nil, err
		}
		if _, err := c.saveStream(ctx, pre+name, cfg, true); err != nil {
			return nil, err
		}
		return done("%s %s changed", what, name), nil
	}
}

// list shows the streams of a kind.
func list(ctx context.Context, c *conn, keep func(string) bool, pre string) (*result, error) {
	l, err := c.streams(ctx)
	if err != nil {
		return nil, err
	}
	r := &result{affected: -1, cols: []db.Column{nameCol("name"), textCol("description"), textCol("subjects"), intCol("messages"), textCol("size"), intCol("consumers"),
		col("last message", "TIMESTAMP", db.KindTimestampTZ)}}
	if pre != "" {
		r.cols[2].Name = "ttl"
	}
	for _, s := range l {
		if !keep(s.Config.Name) {
			continue
		}
		var last any
		if s.State.LastTime.Unix() > 0 {
			last = s.State.LastTime.Local()
		}
		row := db.Row{strings.TrimPrefix(s.Config.Name, pre), s.Config.Description, strings.Join(s.Config.Subjects, " "), int64(s.State.Messages),
			db.HumanBytes(int64(s.State.Bytes)), s.State.Consumers, last}
		if pre != "" {
			if row[2] = nil; s.Config.MaxAge > 0 {
				row[2] = duration(s.Config.MaxAge)
			}
		}
		if s.silent {
			row = db.Row{row[0], notAnswering, nil, nil, nil, nil, nil}
		}
		r.rows = append(r.rows, row)
	}
	return r, nil
}

func isBucket(s string) bool { return strings.HasPrefix(s, kvStream) }
func isStore(s string) bool  { return strings.HasPrefix(s, objStream) }

// revise is kv put, create and update.
func revise(ctx context.Context, c *conn, a *call) (*result, error) {
	b, err := c.bucket(ctx, a.arg(0))
	if err != nil {
		return nil, err
	}
	key := a.arg(1)
	if err := checkKey(key); err != nil {
		return nil, err
	}
	h := natsgo.Header{}
	if a.has("ttl") {
		d, err := a.dur("ttl", 0)
		if err != nil {
			return nil, err
		}
		if !b.si.Config.AllowTTL {
			return nil, errors.New("this bucket doesn't take expirations of single keys (limit_marker_ttl is off)")
		}
		h.Set(hdrTTL, ttlHeader(d))
	}
	if err := c.uncovers(ctx, b, key, h); err != nil {
		return nil, err
	}
	data := []byte(a.arg(2))
	var seq uint64
	switch a.cmd.path {
	case "kv put":
		ack, err := c.store(ctx, &natsgo.Msg{Subject: b.put + key, Header: h, Data: data})
		if err != nil {
			return nil, err
		}
		seq = ack.Seq
	case "kv create":
		m, live, err := c.current(ctx, b, key)
		if err != nil {
			return nil, err
		}
		if live {
			return nil, &db.Error{Msg: "the key " + key + " already exists"}
		}
		rev := uint64(0)
		if m != nil {
			rev = m.Seq
		}
		if seq, err = c.write(ctx, b, key, data, h, rev); err != nil {
			return nil, err
		}
	default:
		rev, err := a.seq(3)
		if err != nil {
			return nil, err
		}
		if seq, err = c.write(ctx, b, key, data, h, rev); err != nil {
			return nil, err
		}
	}
	return done("revision %d", seq), nil
}

// monitorName finds a report by its lower case name.
func monitorName(s string) (string, bool) {
	for _, n := range (*conn)(nil).ReportNames() {
		if strings.EqualFold(n, s) {
			return n, true
		}
	}
	return "", false
}

var commands []*cmd

func init() {
	commands = []*cmd{
		// ---- streams
		{path: "stream ls", alias: "list", help: "lists the streams", flags: []flag{{"-a|--all", "", "the ones of buckets and object stores too"}},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				return list(ctx, c, func(n string) bool { return a.has("all") || !isBucket(n) && !isStore(n) }, "")
			}},
		{path: "stream info", alias: "state", usage: "STREAM", help: "state and configuration", run: info(db.ConfigLog)},
		{path: "stream subjects", usage: "STREAM", help: "subjects with their number of messages", flags: []flag{{"--filter", "SUBJECT", ""}}, run: streamSubjects},
		{path: "stream get", usage: "STREAM [SEQ]", help: "reads a message, without consuming it", flags: []flag{{"-S|--last-for", "SUBJECT", "the last one of a subject"}},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if err := checkName("stream", a.arg(0)); err != nil {
					return nil, err
				}
				var req getReq
				if s := a.flag("last-for"); s != "" {
					if err := checkSubject(s, true); err != nil {
						return nil, err
					}
					req.LastBy = s
				} else {
					n, err := a.seq(1)
					if err != nil {
						return nil, err
					}
					req.Seq = n
				}
				m, err := c.leaderGet(ctx, a.arg(0), req)
				if errors.Is(err, errNoMsg) {
					return nil, &db.Error{Msg: "there is no such message in " + a.arg(0)}
				}
				if err != nil {
					return nil, err
				}
				return &result{cols: messageCols(), rows: []db.Row{messageRow(m)}, affected: -1}, nil
			}},
		{path: "stream view", usage: "STREAM [COUNT]", help: "reads the messages in order, without consuming them", flags: []flag{
			{"--id", "SEQ", "starts from a sequence"}, {"--since", "AGE", "starts from an age (2h) or a date"}, {"--subject", "SUBJECT", "only the subjects matching it"},
			{"--last", "", "the last ones, newest first"}}, run: streamView},
		{path: "stream add", alias: "create new", usage: "STREAM", help: "creates a stream", kind: db.StmtDDL, flags: streamFlags,
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				cfg, err := a.settings(db.ConfigLog)
				if err != nil {
					return nil, err
				}
				for k, v := range (config{"retention": "limits", "storage": "file", "discard": "old", "num_replicas": 1, "max_consumers": -1, "max_msgs": -1, "max_bytes": -1,
					"max_msgs_per_subject": -1, "max_msg_size": -1, "max_age": 0}) {
					if _, ok := cfg[k]; !ok {
						cfg[k] = v
					}
				}
				if _, ok := cfg["allow_direct"]; !ok && cfg["mirror"] == nil {
					cfg["allow_direct"] = true
				}
				if _, err := c.newStream(ctx, a.arg(0), cfg); err != nil {
					return nil, err
				}
				return done("stream %s created", a.arg(0)), nil
			}},
		{path: "stream edit", alias: "update", usage: "STREAM", help: "changes the configuration: --config replaces it whole", kind: db.StmtDDL, flags: append(slices.Clone(streamFlags), force),
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				cfg, err := a.settings(db.ConfigLog)
				if err != nil {
					return nil, err
				}
				if !a.has("config") {
					si, err := c.stream(ctx, a.arg(0))
					if err != nil {
						return nil, err
					}
					base, err := parseConfig(string(si.Raw))
					if err != nil {
						return nil, err
					}
					for k, v := range cfg {
						base[k] = v
					}
					cfg = base
				}
				if _, err := c.saveStream(ctx, a.arg(0), cfg, true); err != nil {
					return nil, err
				}
				return done("stream %s changed", a.arg(0)), nil
			}},
		{path: "stream rm", alias: "delete del", usage: "STREAM", help: "deletes a stream with its messages and consumers", kind: db.StmtDestructive, flags: []flag{force},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if err := checkName("stream", a.arg(0)); err != nil {
					return nil, err
				}
				if err := c.js(ctx, "STREAM.DELETE."+a.arg(0), nil, nil); err != nil {
					return nil, err
				}
				return done("stream %s deleted", a.arg(0)), nil
			}},
		{path: "stream purge", usage: "STREAM", help: "deletes the messages of a stream", kind: db.StmtDestructive, flags: []flag{force,
			{"--subject", "SUBJECT", "only the subjects matching it"}, {"--seq", "SEQ", "only the ones before a sequence"}, {"--keep", "N", "all but the last ones"}},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if err := checkName("stream", a.arg(0)); err != nil {
					return nil, err
				}
				req := map[string]any{}
				if s := a.flag("subject"); a.has("subject") {
					if err := checkSubject(s, true); err != nil {
						return nil, err
					}
					req["filter"] = s
				}
				for f, k := range map[string]string{"seq": "seq", "keep": "keep"} {
					if a.has(f) {
						n, err := strconv.ParseUint(a.flag(f), 10, 64)
						if err != nil || n == 0 { // 0 would mean everything
							return nil, fmt.Errorf("--%s: %q is not a positive number", f, a.flag(f))
						}
						req[k] = n
					}
				}
				if a.has("seq") && a.has("keep") {
					return nil, errors.New("give either --seq or --keep")
				}
				var r struct {
					Purged int64 `json:"purged"`
				}
				if err := c.js(ctx, "STREAM.PURGE."+a.arg(0), req, &r); err != nil {
					return nil, err
				}
				return &result{affected: r.Purged, msgs: []string{fmt.Sprintf("%d message(s) deleted", r.Purged)}}, nil
			}},
		{path: "stream rmm", usage: "STREAM SEQ…", help: "deletes messages by their sequence", kind: db.StmtDestructive, flags: []flag{force},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if err := checkName("stream", a.arg(0)); err != nil {
					return nil, err
				}
				var seqs []uint64
				for i := range a.args[1:] {
					n, err := a.seq(i + 1)
					if err != nil {
						return nil, err
					}
					seqs = append(seqs, n)
				}
				for i, n := range seqs {
					if err := c.js(ctx, "STREAM.MSG.DELETE."+a.arg(0), map[string]any{"seq": n, "no_erase": true}, nil); err != nil {
						if i > 0 {
							err = fmt.Errorf("message %d (the previous %d were deleted): %w", n, i, err)
						}
						return nil, err
					}
				}
				return &result{affected: int64(len(seqs)), msgs: []string{fmt.Sprintf("%d message(s) deleted", len(seqs))}}, nil
			}},
		// ---- consumers
		{path: "consumer ls", alias: "list", usage: "STREAM", help: "lists the consumers of a stream", run: consumerList},
		{path: "consumer info", usage: "STREAM CONSUMER", help: "state and configuration", run: info(db.ConfigConsumer)},
		{path: "consumer next", usage: "STREAM CONSUMER", help: "takes messages as a client would: they count as delivered", kind: db.StmtWrite, flags: []flag{
			{"--count", "N", "how many (1)"}, {"--no-ack", "", "doesn't acknowledge them: they are delivered again later"}, {"--ack", "", "acknowledges them (default)"},
			{"--wait", "DURATION", "how long to wait for them (5s)"}}, run: consumerNext},
		{path: "consumer add", alias: "create new", usage: "STREAM CONSUMER", help: "creates a consumer (pull, unless the configuration has deliver_subject)", kind: db.StmtDDL,
			flags: append(slices.Clone(consumerFlags), flag{"--deliver", "START", "all, new, last, last_per_subject, a sequence, a date or an age"},
				flag{"--ephemeral", "", "removed by the server when nobody uses it"}, flag{"--pull", "", "accepted: it is the default"}),
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				cfg, err := a.settings(db.ConfigConsumer)
				if err != nil {
					return nil, err
				}
				if a.has("deliver") {
					p, err := deliverPolicy(a.flag("deliver"))
					if err != nil {
						return nil, err
					}
					for k, v := range p {
						cfg[k] = v
					}
				}
				if a.has("ephemeral") {
					cfg["durable_name"] = ""
				}
				if _, err := c.saveConsumer(ctx, a.arg(0), a.arg(1), cfg, false); err != nil {
					return nil, err
				}
				return done("consumer %s created", a.arg(1)), nil
			}},
		{path: "consumer edit", alias: "update", usage: "STREAM CONSUMER", help: "changes the configuration: --config replaces it whole", kind: db.StmtDDL,
			flags: append(slices.Clone(consumerFlags), force),
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				cfg, err := a.settings(db.ConfigConsumer)
				if err != nil {
					return nil, err
				}
				if !a.has("config") {
					ci, err := c.consumer(ctx, a.arg(0), a.arg(1))
					if err != nil {
						return nil, err
					}
					base, err := parseConfig(string(ci.Raw))
					if err != nil {
						return nil, err
					}
					if a.has("filter") {
						delete(base, "filter_subject")
					}
					for k, v := range cfg {
						base[k] = v
					}
					cfg = base
				}
				if _, err := c.saveConsumer(ctx, a.arg(0), a.arg(1), cfg, true); err != nil {
					return nil, err
				}
				return done("consumer %s changed", a.arg(1)), nil
			}},
		{path: "consumer rm", alias: "delete del", usage: "STREAM CONSUMER", help: "deletes a consumer: its position is lost", kind: db.StmtDestructive, flags: []flag{force},
			run: consumerCall("DELETE", "deleted")},
		{path: "consumer reset", usage: "STREAM CONSUMER", help: "moves a consumer back or ahead (NATS 2.14+): messages can be delivered again or skipped", kind: db.StmtDestructive,
			flags: []flag{force, {"--seq", "SEQ", "delivers again from this sequence (default: from the last acknowledged one)"}}, run: consumerCall("RESET", "moved")},
		{path: "consumer pause", usage: "STREAM CONSUMER UNTIL", help: "stops the deliveries until a date or for a time (30m)", kind: db.StmtDDL, flags: []flag{force},
			run: consumerCall("PAUSE", "paused")},
		{path: "consumer resume", usage: "STREAM CONSUMER", help: "ends a pause", kind: db.StmtDDL, flags: []flag{force}, run: consumerCall("PAUSE", "resumed")},
		// ---- buckets
		{path: "kv ls", alias: "list", usage: "[BUCKET] [KEYS]", help: "lists the buckets, or the keys of one (KEYS: orders.> or part of a key)", run: keyList},
		{path: "kv info", alias: "status", usage: "BUCKET", help: "state and configuration", run: info(db.ConfigKeys)},
		{path: "kv get", usage: "BUCKET KEY", help: "reads a key", flags: []flag{{"--revision", "N", "one of the revisions kept"}}, run: keyGet},
		{path: "kv history", usage: "BUCKET KEY", help: "revisions kept of a key", run: keyHistory},
		{path: "kv put", usage: "BUCKET KEY VALUE", help: "writes a key", kind: db.StmtWrite, flags: []flag{{"--ttl", "DURATION", "the key expires after it"}}, run: revise},
		{path: "kv create", usage: "BUCKET KEY VALUE", help: "writes a key that must not exist", kind: db.StmtWrite, flags: []flag{{"--ttl", "DURATION", "the key expires after it"}}, run: revise},
		{path: "kv update", usage: "BUCKET KEY VALUE REVISION", help: "writes a key if it is still at a revision", kind: db.StmtWrite, run: revise},
		{path: "kv del", alias: "rm delete", usage: "BUCKET [KEY]", help: "deletes a key, keeping its history; without a key, the whole bucket", kind: db.StmtWrite, flags: []flag{force},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if len(a.args) == 1 {
					if err := checkBucket(a.arg(0)); err != nil {
						return nil, err
					}
					if err := c.js(ctx, "STREAM.DELETE."+kvStream+a.arg(0), nil, nil); err != nil {
						return nil, err
					}
					return done("bucket %s deleted", a.arg(0)), nil
				}
				if _, err := c.DeleteKeys(ctx, a.arg(0), a.args[1:], nil); err != nil {
					return nil, err
				}
				return done("key %s deleted", a.arg(1)), nil
			}},
		{path: "kv purge", usage: "BUCKET KEY", help: "deletes a key with its history", kind: db.StmtDestructive, flags: []flag{force},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if _, err := c.PurgeKeys(ctx, a.arg(0), a.args[1:], nil); err != nil {
					return nil, err
				}
				return done("key %s purged", a.arg(1)), nil
			}},
		{path: "kv add", alias: "new", usage: "BUCKET", help: "creates a bucket", kind: db.StmtDDL, flags: keysFlags, run: saveBucket(db.ConfigKeys, false)},
		{path: "kv edit", usage: "BUCKET", help: "changes the settings given", kind: db.StmtDDL, flags: keysFlags, run: saveBucket(db.ConfigKeys, true)},
		// ---- object stores
		{path: "object ls", alias: "list", usage: "[STORE]", help: "lists the object stores, or the objects of one", run: objectList},
		{path: "object info", alias: "status", usage: "STORE [OBJECT]", help: "what is known of a store or of an object", run: objectInfo},
		{path: "object del", alias: "rm delete", usage: "STORE [OBJECT]", help: "deletes an object; without an object, the whole store", kind: db.StmtDestructive, flags: []flag{force},
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				if len(a.args) == 1 {
					if err := checkBucket(a.arg(0)); err != nil {
						return nil, err
					}
					if err := c.js(ctx, "STREAM.DELETE."+objStream+a.arg(0), nil, nil); err != nil {
						return nil, err
					}
					return done("object store %s deleted", a.arg(0)), nil
				}
				if err := c.deleteObject(ctx, a.arg(0), a.arg(1)); err != nil {
					return nil, err
				}
				return done("object %s deleted", a.arg(1)), nil
			}},
		{path: "object add", alias: "new", usage: "STORE", help: "creates an object store", kind: db.StmtDDL, flags: bucketFlags, run: saveBucket(db.ConfigBlobs, false)},
		{path: "object edit", usage: "STORE", help: "changes the settings given", kind: db.StmtDDL, flags: bucketFlags, run: saveBucket(db.ConfigBlobs, true)},
		// ---- messages
		{path: "pub", alias: "publish", usage: "SUBJECT [BODY]", help: "publishes a message", kind: db.StmtWrite, flags: publishFlags,
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				h, err := a.headers()
				if err != nil {
					return nil, err
				}
				if err := checkSubject(a.arg(0), false); err != nil {
					return nil, err
				}
				m := &natsgo.Msg{Subject: a.arg(0), Header: h, Data: []byte(a.arg(1))}
				if a.has("reply") {
					if m.Reply = a.flag("reply"); a.has("jetstream") {
						return nil, errors.New("give either --reply or --jetstream: the confirmation of the stream is the answer")
					}
					if err := checkSubject(m.Reply, false); err != nil {
						return nil, err
					}
				}
				if !a.has("jetstream") {
					if err := c.publish(ctx, m); err != nil {
						return nil, err
					}
					return done("published (nobody confirms that it was received: --jetstream waits for a stream)"), nil
				}
				ack, err := c.store(ctx, m)
				if err != nil {
					return nil, err
				}
				if ack.Duplicate {
					return done("already stored in %s as message %d (same Nats-Msg-Id): nothing was added", ack.Stream, ack.Seq), nil
				}
				return done("stored in %s as message %d", ack.Stream, ack.Seq), nil
			}},
		{path: "request", alias: "req", usage: "SUBJECT [BODY]", help: "publishes a message and shows the answers", kind: db.StmtWrite, flags: []flag{headerFlag,
			{"--replies", "N", "answers to wait for (1)"}, {"--timeout", "DURATION", "how long to wait (5s)"}}, run: request},
		{path: "sub", alias: "subscribe", usage: "SUBJECT…", help: "shows the messages published from now on", flags: []flag{{"--count", "N", "stops after so many (100)"},
			{"--timeout", "DURATION", "stops after a time (10s)"}}, run: subscribe},
		// ---- server
		{path: "server info", usage: "", help: "the servers, as far as this user can see", run: func(ctx context.Context, c *conn, _ *call) (*result, error) {
			return reportRows(c.Report(ctx, repServers))
		}},
		{path: "server report", usage: "REPORT", help: "servers, accounts, jetstream, replicas, routes or connections", run: func(ctx context.Context, c *conn, a *call) (*result, error) {
			if strings.EqualFold(a.arg(0), "connections") {
				return connectionRows(ctx, c)
			}
			n, ok := monitorName(a.arg(0))
			if !ok {
				return nil, errors.New("reports: servers, accounts, jetstream, replicas, routes, connections")
			}
			return reportRows(c.Report(ctx, n))
		}},
		{path: "server request kick", usage: "CONNECTION SERVER", help: "closes the connection of a client (system account)", kind: db.StmtDestructive,
			run: func(ctx context.Context, c *conn, a *call) (*result, error) {
				id, err := strconv.ParseUint(a.arg(0), 10, 64)
				if err != nil {
					return nil, fmt.Errorf("%q is not the number of a connection", a.arg(0))
				}
				if err := c.kick(ctx, id, a.arg(1)); err != nil {
					return nil, err
				}
				return done("connection %d closed (most clients connect again by themselves)", id), nil
			}},
		{path: "account info", usage: "", help: "the user, its permissions and the use of JetStream", run: accountRows},
		{path: "rtt", usage: "", help: "round trip time to the server", run: func(ctx context.Context, c *conn, _ *call) (*result, error) {
			ctx, cancel := context.WithTimeout(ctx, requestTimeout)
			defer cancel()
			at := time.Now()
			if err := c.nc.FlushWithContext(ctx); err != nil {
				return nil, c.mapError(err)
			}
			return &result{cols: []db.Column{textCol("server"), textCol("rtt")}, rows: []db.Row{{c.nc.ConnectedAddr(), time.Since(at).Round(time.Microsecond).String()}}, affected: -1}, nil
		}},
	}
	for _, c := range commands {
		n := len(strings.Fields(c.path))
		for i, w := range strings.Fields(c.path) {
			if i < n-1 {
				containers[strings.Join(strings.Fields(c.path)[:i+1], " ")] = true
			}
			vocabulary[w] = true
		}
		for _, w := range strings.Fields(c.alias) {
			vocabulary[w] = true
		}
	}
}

// containers are the words followed by a subcommand; groups have the short
// names of the tool.
var (
	containers = map[string]bool{}
	vocabulary = map[string]bool{"nats": true}
	groups     = map[string]string{"str": "stream", "s": "stream", "streams": "stream", "con": "consumer", "c": "consumer", "consumers": "consumer",
		"obj": "object", "srv": "server", "a": "account", "req": "request"}
)

// find looks for the command of a line, and the number of its words.
func find(args []string) (*cmd, int) {
	skip := 0
	if len(args) > 0 && strings.EqualFold(args[0], "nats") {
		args, skip = args[1:], 1
	}
	if len(args) == 0 {
		return nil, skip
	}
	first := strings.ToLower(args[0])
	if g, ok := groups[first]; ok {
		first = g
	}
	for _, c := range commands {
		words := strings.Fields(c.path)
		if len(args) < len(words) {
			continue
		}
		ok := true
		for i, w := range words {
			x := strings.ToLower(args[i])
			if i == 0 {
				x = first
			}
			ok = ok && (x == w || i == len(words)-1 && slices.Contains(strings.Fields(c.alias), x))
		}
		if ok {
			return c, skip + len(words)
		}
	}
	return nil, skip
}

func (f *flag) names() []string { return strings.Split(f.name, "|") }

func (c *cmd) flag(name string) *flag {
	for i := range c.flags {
		if slices.Contains(c.flags[i].names(), name) {
			return &c.flags[i]
		}
	}
	return nil
}

// parse understands a command line. Commands and flags that aren't known
// are errors: nothing is sent.
func parse(args []string) (*call, error) {
	c, n := find(args)
	if c == nil {
		return nil, &db.Error{Msg: "unknown command " + strconv.Quote(strings.Join(args[:min(len(args), 3)], " ")) + ": nothing was sent",
			Hint: "The console knows a part of the commands of the nats tool: press Ctrl+Space to see them."}
	}
	a := &call{cmd: c, flags: map[string][]string{}}
	rest := args[n:]
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if w == "--" {
			a.args = append(a.args, rest[i+1:]...)
			break
		}
		if len(w) < 2 || w[0] != '-' || w[1] >= '0' && w[1] <= '9' {
			a.args = append(a.args, w)
			continue
		}
		name, val, eq := w, "", false
		if strings.HasPrefix(w, "--") {
			name, val, eq = strings.Cut(w, "=")
		}
		no := false
		f := c.flag(name)
		if f == nil && strings.HasPrefix(name, "--no-") {
			f, no = c.flag("--"+name[5:]), true
			if f != nil && f.value != "" {
				f = nil
			}
		}
		if f == nil {
			return nil, &db.Error{Msg: "unknown flag " + name + " of " + c.path + ": nothing was sent", Hint: c.syntax()}
		}
		long := strings.TrimLeft(f.names()[len(f.names())-1], "-")
		switch {
		case f.value == "" && no:
			val = "false"
		case f.value == "" && !eq:
			val = "true"
		case f.value == "" && val != "true" && val != "false":
			return nil, &db.Error{Msg: name + " takes no value: nothing was sent"}
		case f.value != "" && !eq:
			if i++; i >= len(rest) {
				return nil, &db.Error{Msg: name + " needs a value (" + f.value + "): nothing was sent"}
			}
			val = rest[i]
		}
		if f.value == "" && val == "false" && flagOff[long] {
			delete(a.flags, long)
			continue
		}
		a.flags[long] = append(a.flags[long], val)
	}
	least, most := c.arity()
	if len(a.args) < least || most >= 0 && len(a.args) > most {
		what := "missing"
		if len(a.args) >= least {
			what = "too many"
		}
		return nil, &db.Error{Msg: what + " arguments: nothing was sent", Hint: c.syntax()}
	}
	return a, nil
}

// flagOff are the switches that --no-… just turns off; the others keep the
// value false (settings of a stream).
var flagOff = map[string]bool{"all": true, "force": true, "jetstream": true, "last": true, "no-ack": true, "ephemeral": true, "pull": true}

func (c *cmd) arity() (least, most int) {
	for _, w := range strings.Fields(c.usage) {
		if w[0] != '[' {
			least++
		}
		if strings.HasSuffix(w, "…") {
			return least, -1
		}
		most++
	}
	return least, most
}

func (c *cmd) syntax() string {
	s := c.path
	if c.usage != "" {
		s += " " + c.usage
	}
	for _, f := range c.flags {
		if f.name == force.name {
			continue
		}
		n := f.names()
		s += " [" + n[len(n)-1]
		if f.value != "" {
			s += " " + f.value
		}
		s += "]"
	}
	return s
}

// classify tells what a command does; what isn't understood is a write
// (and isn't sent).
func classify(args []string) db.StmtKind {
	if len(args) == 0 {
		return db.StmtRead
	}
	a, err := parse(args)
	if err != nil {
		if c, _ := find(args); c != nil && c.kind > db.StmtWrite {
			return c.kind
		}
		return db.StmtWrite
	}
	if a.cmd.path == "kv del" && len(a.args) == 1 {
		return db.StmtDestructive
	}
	if a.cmd.kind < db.StmtDestructive && a.destroys() {
		return db.StmtDestructive
	}
	return a.cmd.kind
}

// destroys finds the commands that delete data in a roundabout way: raw
// calls of the API, headers replacing the messages before, lower limits.
func (a *call) destroys() bool {
	switch a.cmd.path {
	case "pub", "request":
		for _, h := range a.flags["header"] {
			if k, _, _ := strings.Cut(h, ":"); strings.EqualFold(strings.TrimSpace(k), hdrRollup) {
				return true
			}
		}
		return apiDestroys(a.arg(0))
	case "stream edit", "kv edit", "object edit":
		for f := range a.flags {
			switch f {
			case "config", "ttl", "history", "retention":
				return true
			}
			if strings.HasPrefix(f, "max-") && f != "max-msg-size" && f != "max-value-size" {
				return true
			}
		}
	}
	return false
}

// apiDestroys reports whether a request to subject deletes something; the
// prefix of the API can be of a domain or of another account.
func apiDestroys(subject string) bool {
	parts := strings.Split(subject, ".")
	if parts[0] == "$SYS" {
		return slices.Contains([]string{"KICK", "LDM", "RELOAD", "PURGE", "DELETE", "UPDATE"}, parts[len(parts)-1])
	}
	for i := 1; i < len(parts); i++ {
		switch parts[i-1] {
		case "STREAM", "CONSUMER", "MSG", "PEER", "SERVER", "ACCOUNT":
			switch parts[i] {
			case "DELETE", "PURGE", "RESTORE", "RESET", "REMOVE", "UPDATE":
				return true
			}
		}
	}
	return false
}

var (
	argValues = cmdlang.Values
	command   = cmdlang.Command
)
