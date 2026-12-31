package nats

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// Configurations (db.ConfigAdmin) are JSON objects with the names of the
// server, except that durations are written "36h" and that the settings of
// buckets and object stores are the ones of the nats tool, not the ones of
// the streams behind them.

var _ db.ConfigAdmin = (*conn)(nil)

type config = map[string]any

// durations are the settings the server keeps in nanoseconds.
var durations = map[string]bool{
	"max_age": true, "duplicate_window": true, "subject_delete_marker_ttl": true, "inactive_threshold": true, "ack_wait": true, "backoff": true,
	"max_expires": true, "idle_heartbeat": true, "priority_timeout": true, "ttl": true, "limit_marker_ttl": true,
}

// configOrder puts first what people look for.
var configOrder = []string{"name", "durable_name", "description", "subjects", "filter_subject", "filter_subjects", "deliver_policy", "opt_start_seq",
	"opt_start_time", "ack_policy", "ack_wait", "max_deliver", "backoff", "max_ack_pending", "history", "ttl", "limit_marker_ttl", "retention", "storage",
	"num_replicas", "compression", "max_msgs", "max_bytes", "max_age", "max_msg_size", "max_value_size", "max_msgs_per_subject", "discard"}

func parseConfig(s string) (config, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var m config
	if err := d.Decode(&m); err != nil {
		return nil, fmt.Errorf("the configuration is not a JSON object: %w", err)
	}
	if d.More() || m == nil {
		return nil, errors.New("the configuration must be one JSON object")
	}
	return m, nil
}

// convert walks the durations of a configuration, nested ones too.
func convert(v any, fn func(any) (any, error)) error {
	m, ok := v.(config)
	if !ok {
		return nil
	}
	for k, x := range m {
		if !durations[k] {
			if k == "metadata" {
				continue
			}
			if err := convert(x, fn); err != nil {
				return err
			}
			continue
		}
		l, isList := x.([]any)
		if !isList {
			y, err := fn(x)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			m[k] = y
			continue
		}
		for i := range l {
			y, err := fn(l[i])
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			l[i] = y
		}
	}
	return nil
}

func toNanos(v any) (any, error) {
	s, ok := v.(string)
	if !ok { // nanoseconds, as the server writes them
		return v, nil
	}
	if s = strings.TrimSpace(s); s == "" || s == "0" || s == "0s" {
		return 0, nil
	}
	d, err := time.ParseDuration(s) // 1h2m3.5s
	if err != nil {
		if d, err = db.ParseTTL(s); err != nil || isDigits(s) {
			return nil, fmt.Errorf("%q is not a duration (90s, 15m, 36h, 7d…)", s)
		}
	}
	return int64(d), nil
}

func fromNanos(v any) (any, error) {
	n, ok := v.(json.Number)
	if !ok {
		return v, nil
	}
	i, err := n.Int64()
	if err != nil {
		return v, nil //nolint:nilerr // shown as it is
	}
	return duration(time.Duration(i)), nil
}

// readConfig parses what the user wrote.
func readConfig(s string) (config, error) {
	m, err := parseConfig(s)
	if err != nil {
		return nil, err
	}
	return m, convert(m, toNanos)
}

// showConfig writes a configuration for people.
func showConfig(m config) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	if m, err = parseConfig(string(b)); err != nil {
		return "", err
	}
	if err := convert(m, fromNanos); err != nil {
		return "", err
	}
	if md, ok := m["metadata"].(config); ok { // written by the server
		for k := range md {
			if strings.HasPrefix(k, "_nats.") {
				delete(md, k)
			}
		}
		if len(md) == 0 {
			delete(m, "metadata")
		}
	}
	keys := sortedKeys(m)
	slices.SortStableFunc(keys, func(a, b string) int {
		i, j := slices.Index(configOrder, a), slices.Index(configOrder, b)
		if i < 0 {
			i = len(configOrder)
		}
		if j < 0 {
			j = len(configOrder)
		}
		return i - j
	})
	var out bytes.Buffer
	out.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			out.WriteString(",")
		}
		out.WriteString("\n  " + marshal(k) + ": ")
		var v bytes.Buffer
		if err := json.Indent(&v, []byte(marshal(m[k])), "  ", "  "); err != nil {
			return "", err
		}
		s := v.String()
		if len(s) < 120 { // short lists on a line
			// texts hold no line ends: they stay as they are
			s = strings.NewReplacer("[\n    ", "[", "\n    ", " ", "\n  ", "").Replace(s)
		}
		out.WriteString(s)
	}
	out.WriteString("\n}")
	return out.String(), nil
}

func marshal(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// compact puts a configuration on a line, for a statement.
func compact(s string) (string, error) {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		return "", fmt.Errorf("the configuration is not JSON: %w", err)
	}
	return b.String(), nil
}

func number(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

// settings of a bucket or store → the ones of its stream
var shared = map[string]string{
	"description": "description", "ttl": "max_age", "max_bytes": "max_bytes", "storage": "storage", "num_replicas": "num_replicas",
	"placement": "placement", "metadata": "metadata",
}
var onlyKeys = map[string]string{
	"history": "max_msgs_per_subject", "max_value_size": "max_msg_size", "limit_marker_ttl": "subject_delete_marker_ttl", "republish": "republish",
	"allow_atomic": "allow_atomic",
}

// streamOf builds the configuration of the stream behind a bucket (kind
// ConfigKeys) or a store (ConfigBlobs): base is the one it has now, nil for
// a new one.
func streamOf(kind, name string, in, base config) (config, error) {
	if err := checkBucket(name); err != nil {
		return nil, err
	}
	out := config{}
	for k, v := range base {
		out[k] = v
	}
	pre := kvStream
	if kind == db.ConfigBlobs {
		pre = objStream
	}
	if base == nil {
		out = config{"name": pre + name, "retention": "limits", "storage": "file", "num_replicas": 1, "max_consumers": -1, "max_msgs": -1, "max_bytes": -1,
			"max_age": 0, "max_msg_size": -1, "discard": "new", "allow_rollup_hdrs": true, "allow_direct": true, "compression": "none",
			"max_msgs_per_subject": 1, "deny_delete": true, "subjects": []string{"$KV." + name + ".>"}}
		if kind == db.ConfigBlobs {
			delete(out, "deny_delete")
			out["max_msgs_per_subject"] = -1
			out["subjects"] = []string{"$O." + name + ".C.>", "$O." + name + ".M.>"}
		}
	}
	for k, v := range in {
		to, ok := shared[k]
		if !ok && kind == db.ConfigKeys {
			to, ok = onlyKeys[k]
		}
		switch {
		case ok:
			out[to] = v
			if n, isNum := number(v); k == "history" && (!isNum || n < 1 || n > 64) {
				return nil, errors.New("history: between 1 and 64 revisions per key")
			} else if isNum && n == 0 && (k == "max_bytes" || k == "max_value_size") {
				out[to] = -1
			}
			if n, _ := number(v); k == "limit_marker_ttl" && n > 0 {
				out["allow_msg_ttl"] = true
			}
		case k == "bucket" || k == "name":
			if v != name {
				return nil, fmt.Errorf("the configuration names %v, not %s", v, name)
			}
		case k == "compression":
			out[k] = "none"
			if v == true || v == "s2" {
				out[k] = "s2"
			}
		case k == "mirror" && kind == db.ConfigKeys && base == nil:
			m, _ := v.(config)
			n, _ := m["name"].(string)
			if n == "" {
				return nil, errors.New(`mirror: write {"name": "bucket"}`)
			}
			if !strings.HasPrefix(n, kvStream) {
				m["name"] = kvStream + n
			}
			out["mirror"], out["mirror_direct"] = m, true
			delete(out, "subjects")
		case k == "sources" && kind == db.ConfigKeys && base == nil:
			l, _ := v.([]any)
			for _, e := range l {
				m, _ := e.(config)
				n, _ := m["name"].(string)
				if n == "" {
					return nil, errors.New(`sources: write [{"name": "bucket"}]`)
				}
				n = strings.TrimPrefix(n, kvStream)
				m["name"] = kvStream + n
				if n != name && m["subject_transforms"] == nil {
					m["subject_transforms"] = []config{{"src": "$KV." + n + ".>", "dest": "$KV." + name + ".>"}}
				}
			}
			out["sources"] = l
		default:
			return nil, fmt.Errorf("unknown setting %q", k)
		}
	}
	if base == nil {
		out["duplicate_window"] = int64(2 * time.Minute)
	}
	if age, _ := number(out["max_age"]); age > 0 {
		if w, _ := number(out["duplicate_window"]); w > age {
			out["duplicate_window"] = age
		}
	}
	return out, nil
}

// settingsOf is the inverse of streamOf, for the settings that can change.
func settingsOf(kind string, si *streamInfo) (config, error) {
	st, err := parseConfig(string(si.Raw))
	if err != nil {
		return nil, err
	}
	out := config{}
	take := func(m map[string]string) {
		for k, from := range m {
			if v, ok := st[from]; ok && v != "" {
				out[k] = v
			}
		}
	}
	take(shared)
	if kind == db.ConfigKeys {
		take(onlyKeys)
	}
	out["compression"] = si.Config.Compression == "s2"
	return out, nil
}

func (c *conn) ReadConfig(ctx context.Context, kind, parent, name string) (*db.ConfigInfo, error) {
	n := func(v any) string { return fmt.Sprint(v) }
	when := func(t time.Time) string {
		if t.Unix() <= 0 {
			return "never"
		}
		return t.Local().Format("2006-01-02 15:04:05")
	}
	if kind == db.ConfigConsumer {
		ci, err := c.consumer(ctx, parent, name)
		if err != nil {
			return nil, err
		}
		m, err := parseConfig(string(ci.Raw))
		if err != nil {
			return nil, err
		}
		info := &db.ConfigInfo{Facts: [][2]string{{"Not delivered yet", n(ci.Pending)}, {"Waiting for an ack", n(ci.AckPending)}, {"Redelivered", n(ci.Redelivered)},
			{"Last delivered", n(ci.Delivered.Stream)}, {"Acknowledged up to", n(ci.AckFloor.Stream)}, {"Waiting requests", n(ci.Waiting)}, {"Created", when(ci.Created)}}}
		if ci.Paused {
			info.Facts = append(info.Facts, [2]string{"Paused for", db.FormatTTL(ci.PauseLeft)})
		}
		if s := ci.Cluster.String(); s != "" {
			info.Facts = append(info.Facts, [2]string{"Replicas", s})
		}
		if ci.Config.Durable == "" {
			info.Warning = "This consumer is ephemeral: the server removes it when nobody uses it."
		}
		info.Config, err = showConfig(m)
		return info, err
	}
	stream := name
	switch kind {
	case db.ConfigKeys:
		stream = kvStream + name
	case db.ConfigBlobs:
		stream = objStream + name
	}
	si, err := c.stream(ctx, stream)
	if err != nil {
		return nil, err
	}
	st := &si.State
	info := &db.ConfigInfo{Facts: [][2]string{{"Messages", n(st.Messages)}, {"Size", db.HumanBytes(int64(st.Bytes))}, {"Subjects", n(st.Subjects)},
		{"Sequences", fmt.Sprintf("%d – %d", st.FirstSeq, st.LastSeq)}, {"First message", when(st.FirstTime)}, {"Last message", when(st.LastTime)},
		{"Consumers", n(st.Consumers)}, {"Created", when(si.Created)}}}
	if kind == db.ConfigKeys {
		info.Facts[0][0], info.Facts[2][0] = "Revisions stored", "Keys (deleted ones too)"
	}
	if kind == db.ConfigLog && len(si.Config.Subjects) > 0 {
		info.Facts = append([][2]string{{"Stores", strings.Join(si.Config.Subjects, " ")}}, info.Facts...)
	}
	if s := si.Cluster.String(); s != "" {
		info.Facts = append(info.Facts, [2]string{"Replicas", s})
	}
	lag := func(what string, s *streamSource) {
		v := fmt.Sprintf("%s, %d messages behind", s.Name, s.Lag)
		if s.Error != nil {
			v = s.Name + ": " + s.Error.Description
		}
		info.Facts = append(info.Facts, [2]string{what, v})
	}
	if si.Mirror != nil {
		lag("Mirror of", si.Mirror)
	}
	for i := range si.Sources {
		lag("Source", &si.Sources[i])
	}
	m, err := parseConfig(string(si.Raw))
	if err != nil {
		return nil, err
	}
	switch {
	case kind != db.ConfigLog:
		if m, err = settingsOf(kind, si); err != nil {
			return nil, err
		}
	case strings.HasPrefix(name, kvStream):
		info.Warning = "This stream holds the key-value bucket " + strings.TrimPrefix(name, kvStream) + ": changing it can break the bucket."
	case strings.HasPrefix(name, objStream):
		info.Warning = "This stream holds the object store " + strings.TrimPrefix(name, objStream) + ": changing it can break the store."
	}
	if si.Config.Sealed {
		info.Warning = "This stream is sealed: it can't change any more."
	}
	info.Config, err = showConfig(m)
	return info, err
}

func (*conn) ConfigTemplate(kind string) string {
	switch kind {
	case db.ConfigLog:
		return `{
  "subjects": ["orders.>"],
  "description": "",
  "retention": "limits",
  "storage": "file",
  "num_replicas": 1,
  "max_age": "7d",
  "max_bytes": -1,
  "max_msgs": -1,
  "max_msgs_per_subject": -1,
  "discard": "old",
  "duplicate_window": "2m",
  "allow_direct": true
}`
	case db.ConfigConsumer:
		return `{
  "description": "",
  "filter_subjects": [],
  "deliver_policy": "all",
  "ack_policy": "explicit",
  "ack_wait": "30s",
  "max_deliver": -1,
  "max_ack_pending": 1000
}`
	case db.ConfigKeys:
		return `{
  "description": "",
  "history": 1,
  "ttl": "0s",
  "limit_marker_ttl": "0s",
  "max_value_size": -1,
  "max_bytes": -1,
  "storage": "file",
  "num_replicas": 1,
  "compression": false,
  "allow_atomic": false
}`
	case db.ConfigBlobs:
		return `{
  "description": "",
  "ttl": "0s",
  "max_bytes": -1,
  "storage": "file",
  "num_replicas": 1,
  "compression": false
}`
	}
	return "{}"
}

func (*conn) ConfigHint(kind string) string {
	switch kind {
	case db.ConfigLog:
		return "retention: limits, workqueue (a message goes away when it is acknowledged) or interest (when all the consumers acknowledged it). storage: file or memory. discard: old or new. Durations: 90s, 36h, 7d. allow_direct makes reading faster; allow_atomic, allow_msg_ttl and deny_purge can be added."
	case db.ConfigConsumer:
		return "deliver_policy: all, new, last, last_per_subject, by_start_sequence (opt_start_seq) or by_start_time (opt_start_time). ack_policy: explicit, all or none. deliver_subject makes it a push consumer."
	case db.ConfigKeys:
		return "history: revisions kept per key, up to 64. ttl: keys expire after it. limit_marker_ttl (1s or more, NATS 2.11+) allows expirations of single keys; it can't be turned off again. allow_atomic allows renaming keys."
	case db.ConfigBlobs:
		return "ttl: objects expire after it. compression: true compresses what is stored."
	}
	return ""
}

func (c *conn) ConfigStatement(kind, parent, name, cfg string, edit bool) (string, error) {
	m, err := readConfig(cfg)
	if err != nil {
		return "", err
	}
	line, err := compact(cfg)
	if err != nil {
		return "", err
	}
	verb := "add"
	if edit {
		verb = "edit"
	}
	switch kind {
	case db.ConfigLog:
		if err := sameName(m, name, "name"); err != nil {
			return "", err
		}
		return command("stream", verb, name, "--config", line), checkName("stream", name)
	case db.ConfigConsumer:
		if err := errors.Join(checkName("stream", parent), checkName("consumer", name), sameName(m, name, "name", "durable_name")); err != nil {
			return "", err
		}
		return command("consumer", verb, parent, name, "--config", line), nil
	case db.ConfigKeys, db.ConfigBlobs:
		if _, err := streamOf(kind, name, m, nil); err != nil {
			return "", err
		}
		what := "kv"
		if kind == db.ConfigBlobs {
			what = "object"
		}
		return command(what, verb, name, "--config", line), nil
	}
	return "", db.ErrNotSupported
}

func sameName(m config, name string, fields ...string) error {
	for _, f := range fields {
		if v, ok := m[f]; ok && v != "" && v != name {
			return fmt.Errorf("the configuration names %v, not %s: names can't change", v, name)
		}
	}
	return nil
}

// saveStream creates a stream or changes its configuration.
func (c *conn) saveStream(ctx context.Context, name string, cfg config, edit bool) (*streamInfo, error) {
	if err := errors.Join(checkName("stream", name), sameName(cfg, name, "name")); err != nil {
		return nil, err
	}
	cfg["name"] = name
	verb := "CREATE"
	if edit {
		verb = "UPDATE"
	}
	var si streamInfo
	if err := c.js(ctx, "STREAM."+verb+"."+name, cfg, &si); err != nil {
		return nil, err
	}
	return &si, si.decode()
}

// newStream creates a stream that must not exist: asking twice for the
// same configuration is not an error for the server.
func (c *conn) newStream(ctx context.Context, name string, cfg config) (*streamInfo, error) {
	if err := checkName("stream", name); err != nil {
		return nil, err
	}
	if _, err := c.stream(ctx, name); err == nil {
		return nil, &db.Error{Msg: name + " already exists"}
	}
	return c.saveStream(ctx, name, cfg, false)
}

// saveConsumer creates a consumer (a durable one, unless its configuration
// says otherwise) or changes it.
func (c *conn) saveConsumer(ctx context.Context, stream, name string, cfg config, edit bool) (*consumerInfo, error) {
	if err := errors.Join(checkName("stream", stream), checkName("consumer", name), sameName(cfg, name, "name", "durable_name")); err != nil {
		return nil, err
	}
	cfg["name"] = name
	action := "create"
	if edit {
		action = "update"
	} else {
		if _, ok := cfg["durable_name"]; !ok && cfg["inactive_threshold"] == nil {
			cfg["durable_name"] = name
		}
		if cfg["ack_policy"] == nil {
			cfg["ack_policy"] = "explicit"
		}
	}
	if cfg["durable_name"] == "" {
		delete(cfg, "durable_name")
	}
	subject := "CONSUMER.CREATE." + stream + "." + name
	if l, ok := cfg["filter_subjects"].([]any); ok {
		if len(l) == 0 {
			delete(cfg, "filter_subjects")
		}
		if len(l) == 1 && (cfg["filter_subject"] == nil || cfg["filter_subject"] == "") {
			cfg["filter_subject"] = l[0]
			delete(cfg, "filter_subjects")
		}
	}
	if f, _ := cfg["filter_subject"].(string); f != "" {
		if err := checkSubject(f, true); err != nil {
			return nil, err
		}
		subject += "." + f
	}
	if !edit {
		if _, err := c.consumer(ctx, stream, name); err == nil {
			return nil, &db.Error{Msg: "the consumer " + name + " already exists"}
		}
	}
	var ci consumerInfo
	if err := c.js(ctx, subject, config{"stream_name": stream, "action": action, "config": cfg}, &ci); err != nil {
		return nil, err
	}
	return &ci, ci.decode()
}

// LogOf is the stream behind a bucket or a store.
func (*conn) LogOf(kind, name string) string {
	switch kind {
	case db.ConfigKeys:
		return kvStream + name
	case db.ConfigBlobs:
		return objStream + name
	}
	return ""
}
