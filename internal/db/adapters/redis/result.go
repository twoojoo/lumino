package redis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/twoojoo/lumino/internal/db"
)

// result is a reply turned into rows: replies come whole.
type result struct {
	cols     []db.Column
	rows     []db.Row
	msgs     []string
	affected int64
}

func (r *result) Columns() []db.Column { return r.cols }

func (r *result) Fetch(ctx context.Context, n int) ([]db.Row, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	n = min(max(n, 0), len(r.rows))
	out := r.rows[:n:n]
	r.rows = r.rows[n:]
	return out, len(r.rows) > 0, nil
}
func (r *result) RowsAffected() int64                         { return r.affected }
func (r *result) NextResultSet(context.Context) (bool, error) { return false, nil }
func (r *result) Messages() []string                          { return r.msgs }
func (r *result) Close() error                                { r.rows = nil; return nil }

func col(name, typ string, k db.Kind) db.Column {
	return db.Column{Name: name, DBType: typ, Kind: k, Nullable: true}
}
func textCol(name string) db.Column { return col(name, "STRING", db.KindText) }

// nameCol holds names of what the next columns contain (hash fields,
// settings): the assistant redacts the rows of sensitive ones.
func nameCol(name string) db.Column { return col(name, "FIELD", db.KindText) }
func intCol(name string) db.Column  { return col(name, "INTEGER", db.KindInt) }

// value is the row value of a string: bytes when it isn't text.
func value(s string) any {
	if utf8.ValidString(s) && !strings.ContainsRune(s, 0) {
		return s
	}
	return []byte(s)
}

// str is the string of a reply element or row value.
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

// cell is the row value of any reply element: nested ones as JSON.
func cell(v any) any {
	switch x := v.(type) {
	case nil, int64, float64, bool:
		return x
	case string:
		return value(x)
	case error:
		return "(error) " + x.Error()
	case []any, map[any]any:
		return toJSON(x)
	}
	return fmt.Sprint(v)
}

func plain(v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = plain(e)
		}
		return out
	case map[any]any:
		out := map[string]any{}
		for k, e := range x {
			out[str(k)] = plain(e)
		}
		return out
	case string:
		if !utf8.ValidString(x) {
			return quoteArg(x)
		}
	case error:
		return "(error) " + x.Error()
	}
	return v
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

func toJSON(v any) string { return marshal(plain(v)) }

// fieldsJSON writes name, value pairs as an object, in their order (names
// can repeat in stream entries).
func fieldsJSON(kv []any) string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(marshal(plain(str(kv[i]))) + ": " + toJSON(kv[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}

func rows1(name string, l []any) *result {
	r := &result{cols: []db.Column{textCol(name)}, affected: -1}
	for _, v := range l {
		r.rows = append(r.rows, db.Row{cell(v)})
	}
	return r
}

func pairs(a, b string, l []any) *result {
	r := &result{cols: []db.Column{nameCol(a), textCol(b)}, affected: -1}
	for i := 0; i+1 < len(l); i += 2 {
		r.rows = append(r.rows, db.Row{cell(l[i]), cell(l[i+1])})
	}
	return r
}

// records turns a list of name, value lists into columns.
func records(l []any) (*result, bool) {
	r := &result{affected: -1}
	idx := map[string]int{}
	for _, e := range l {
		kv, ok := e.([]any)
		if !ok || len(kv)%2 != 0 || len(kv) == 0 {
			return nil, false
		}
		row := make(db.Row, len(r.cols))
		for i := 0; i < len(kv); i += 2 {
			n, ok := kv[i].(string)
			if !ok {
				return nil, false
			}
			c, ok := idx[n]
			if !ok {
				c = len(r.cols)
				idx[n] = c
				r.cols = append(r.cols, textCol(n))
				row = append(row, nil)
			}
			row[c] = cell(kv[i+1])
		}
		r.rows = append(r.rows, row)
	}
	r.pad()
	return r, len(l) > 0
}

// pad completes the rows read before a column showed up.
func (r *result) pad() {
	for i := range r.rows {
		for len(r.rows[i]) < len(r.cols) {
			r.rows[i] = append(r.rows[i], nil)
		}
	}
}

// entries shows stream entries: the id and a column per field.
func entries(first []db.Column, prefix db.Row, l []any, r *result, idx map[string]int) {
	if r.cols == nil {
		r.cols = append(append(r.cols, first...), textCol("id"))
	}
	for _, e := range l {
		kv, ok := e.([]any)
		if !ok || len(kv) < 2 {
			continue
		}
		row := append(append(db.Row{}, prefix...), cell(kv[0]))
		for len(row) < len(r.cols) {
			row = append(row, nil)
		}
		fields, _ := kv[1].([]any)
		again := map[int][]any{} // values of the fields repeated in the entry
		for i := 0; i+1 < len(fields); i += 2 {
			n := str(fields[i])
			c, ok := idx[n]
			if !ok {
				c = len(r.cols)
				idx[n] = c
				r.cols = append(r.cols, textCol(n))
				row = append(row, nil)
			}
			again[c] = append(again[c], fields[i+1])
			if row[c] = cell(fields[i+1]); len(again[c]) > 1 {
				row[c] = toJSON(again[c])
			}
		}
		r.rows = append(r.rows, row)
	}
	r.pad()
}

// table shows a list of lists with the given columns.
func table(cols []db.Column, l []any) (*result, bool) {
	r := &result{cols: cols, affected: -1}
	for _, e := range l {
		t, ok := e.([]any)
		if !ok {
			return nil, false
		}
		row := make(db.Row, len(cols))
		for i := range row {
			if i < len(t) {
				row[i] = cell(t[i])
			}
		}
		r.rows = append(r.rows, row)
	}
	return r, true
}

func unixTime(v any, unit time.Duration) any {
	n, err := strconv.ParseInt(str(v), 10, 64)
	if err != nil {
		return cell(v)
	}
	return time.Unix(0, 0).Add(time.Duration(n) * unit).UTC()
}

// infoRows is INFO as rows.
func infoRows(s string) *result {
	r := &result{cols: []db.Column{textCol("section"), nameCol("name"), textCol("value")}, affected: -1}
	section := ""
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimRight(l, "\r")
		if h, ok := strings.CutPrefix(l, "#"); ok {
			section = strings.TrimSpace(h)
		} else if k, v, ok := strings.Cut(l, ":"); ok {
			r.rows = append(r.rows, db.Row{section, k, v})
		}
	}
	return r
}

// clientRows is CLIENT LIST as rows.
func clientRows(s string) *result {
	var l []any
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		var kv []any
		for _, f := range strings.Fields(line) {
			k, v, _ := strings.Cut(f, "=")
			kv = append(kv, k, v)
		}
		if len(kv) > 0 {
			l = append(l, kv)
		}
	}
	r, _ := records(l)
	if r == nil {
		return rows1("client", nil)
	}
	return r
}

// shape turns a reply into rows, using what is known of the command.
func shape(name string, args []string, v any, kind db.StmtKind) *result {
	if s, ok := v.(string); ok {
		switch {
		case s == "OK" && kind != db.StmtRead && !returnsValue[name] && !(name == "set" && hasArg(args[min(3, len(args)):], "GET")):
			return &result{affected: -1, msgs: []string{s}}
		case name == "info":
			return infoRows(s)
		case name == "client|list" || name == "client|info":
			return clientRows(s)
		case name == "json.get":
			return &result{cols: []db.Column{col("value", "JSON", db.KindJSON)}, rows: []db.Row{{s}}, affected: -1}
		}
		return &result{cols: []db.Column{textCol("value")}, rows: []db.Row{{value(s)}}, affected: -1}
	}
	l, ok := v.([]any)
	if !ok {
		c := textCol("value")
		if _, isInt := v.(int64); isInt {
			c = intCol("value")
		}
		return &result{cols: []db.Column{c}, rows: []db.Row{{cell(v)}}, affected: -1}
	}
	with := func(w string) bool { return hasArg(args[1:], w) }
	switch name {
	case "hgetall", "phgetall":
		return pairs("field", "value", l)
	case "config|get":
		return pairs("parameter", "value", l)
	case "xinfo|stream", "memory|stats", "arinfo", "vinfo", "bf.info", "cf.info", "cms.info", "topk.info", "tdigest.info", "ts.info",
		"ft.info", "function|stats", "acl|getuser", "pubsub|numsub", "pubsub|shardnumsub":
		if len(l)%2 == 0 {
			return pairs("name", "value", l)
		}
	case "hmget", "mget", "json.mget":
		// next to what was asked
		names := args[1:]
		a := "key"
		if name == "hmget" {
			names, a = args[min(2, len(args)):], "field"
		}
		if len(names) >= len(l) {
			r := &result{cols: []db.Column{nameCol(a), textCol("value")}, affected: -1}
			for i, e := range l {
				r.rows = append(r.rows, db.Row{value(names[i]), cell(e)})
			}
			return r
		}
	case "hrandfield":
		if with("WITHVALUES") {
			return pairs("field", "value", l)
		}
	case "zrange", "zrevrange", "zrangebyscore", "zrevrangebyscore", "zunion", "zinter", "zdiff", "zrandmember":
		if with("WITHSCORES") {
			r := pairs("member", "score", l)
			r.cols[1].Kind = db.KindFloat
			for i := range r.rows {
				r.rows[i][1] = number(r.rows[i][1])
			}
			return r
		}
	case "zpopmin", "zpopmax":
		return pairs("member", "score", l)
	case "scan", "sscan", "hscan", "zscan":
		if len(l) == 2 {
			items, _ := l[1].([]any)
			var r *result
			switch {
			case name == "hscan" && !with("NOVALUES"):
				r = pairs("field", "value", items)
			case name == "zscan":
				r = pairs("member", "score", items)
			case name == "scan":
				r = rows1("key", items)
			default:
				r = rows1("member", items)
			}
			if c := str(l[0]); c == "0" {
				r.msgs = append(r.msgs, "The scan is complete.")
			} else {
				r.msgs = append(r.msgs, "The scan goes on from cursor "+c+".")
			}
			return r
		}
	case "keys":
		return rows1("key", l)
	case "xrange", "xrevrange":
		r := &result{affected: -1}
		entries(nil, nil, l, r, map[string]int{})
		return r
	case "xread", "xreadgroup":
		r := &result{affected: -1}
		idx := map[string]int{}
		for _, e := range l {
			if st, ok := e.([]any); ok && len(st) == 2 {
				es, _ := st[1].([]any)
				entries([]db.Column{textCol("stream")}, db.Row{cell(st[0])}, es, r, idx)
			}
		}
		if r.cols != nil {
			return r
		}
	case "xinfo|groups", "xinfo|consumers", "function|list", "module|list", "hotkeys|get":
		if r, ok := records(l); ok {
			return r
		}
	case "xpending":
		if len(args) > 3 {
			if r, ok := table([]db.Column{textCol("id"), textCol("consumer"), intCol("idle ms"), intCol("deliveries")}, l); ok {
				return r
			}
		}
	case "slowlog|get", "commandlog|get":
		if r, ok := table([]db.Column{intCol("id"), col("time", "TIMESTAMP", db.KindTimestampTZ), intCol("microseconds"), textCol("command"),
			textCol("client"), textCol("client name")}, l); ok {
			for i, e := range l {
				r.rows[i][1] = unixTime(r.rows[i][1], time.Second)
				if t := e.([]any); len(t) > 3 {
					if a, ok := t[3].([]any); ok {
						s := make([]string, len(a))
						for j := range a {
							s[j] = str(a[j])
						}
						r.rows[i][3] = command(s...)
					}
				}
			}
			return r
		}
	case "latency|latest":
		if r, ok := table([]db.Column{textCol("event"), col("time", "TIMESTAMP", db.KindTimestampTZ), intCol("latest ms"), intCol("max ms")}, l); ok {
			for i := range r.rows {
				r.rows[i][1] = unixTime(r.rows[i][1], time.Second)
			}
			return r
		}
	case "ts.range", "ts.revrange":
		if r, ok := table([]db.Column{col("time", "TIMESTAMP", db.KindTimestampTZ), textCol("value")}, l); ok {
			for i := range r.rows {
				r.rows[i][0] = unixTime(r.rows[i][0], time.Millisecond)
			}
			return r
		}
	case "geopos":
		if r, ok := table([]db.Column{textCol("longitude"), textCol("latitude")}, l); ok {
			return r
		}
	case "arscan":
		if f := flat(l); len(f)%2 == 0 {
			return pairs("index", "value", f)
		}
	case "time":
		if len(l) == 2 {
			if t, ok := unixTime(l[0], time.Second).(time.Time); ok {
				us, _ := strconv.Atoi(str(l[1]))
				return &result{cols: []db.Column{col("time", "TIMESTAMP", db.KindTimestampTZ)}, rows: []db.Row{{t.Add(time.Duration(us) * time.Microsecond)}}, affected: -1}
			}
		}
	case "ft.search":
		if r, ok := searchRows(args, l); ok {
			return r
		}
	case "ft.aggregate":
		if len(l) > 0 {
			if r, ok := records(l[1:]); ok {
				return r
			}
		}
	}
	return rows1("value", l)
}

// searchRows shows the documents found by FT.SEARCH.
func searchRows(args []string, l []any) (*result, bool) {
	if len(l) == 0 {
		return nil, false
	}
	r := &result{cols: []db.Column{textCol("key")}, affected: -1, msgs: []string{str(l[0]) + " document(s) match."}}
	if hasArg(args[1:], "WITHSCORES", "WITHPAYLOADS", "WITHSORTKEYS") {
		return nil, false
	}
	bare := hasArg(args[1:], "NOCONTENT")
	for i := 3; i+1 < len(args); i++ {
		bare = bare || strings.EqualFold(args[i], "RETURN") && args[i+1] == "0"
	}
	if bare {
		for _, k := range l[1:] {
			r.rows = append(r.rows, db.Row{cell(k)})
		}
		return r, true
	}
	if len(l)%2 != 1 {
		return nil, false
	}
	idx := map[string]int{}
	for i := 1; i+1 < len(l); i += 2 {
		row := make(db.Row, len(r.cols))
		row[0] = cell(l[i])
		kv, _ := l[i+1].([]any)
		for j := 0; j+1 < len(kv); j += 2 {
			n := str(kv[j])
			c, ok := idx[n]
			if !ok {
				c = len(r.cols)
				idx[n] = c
				r.cols = append(r.cols, textCol(n))
				row = append(row, nil)
			}
			row[c] = cell(kv[j+1])
		}
		r.rows = append(r.rows, row)
	}
	r.pad()
	return r, true
}

// flat joins a list of pairs into one list (servers and protocol versions
// answer either way).
func flat(l []any) []any {
	var out []any
	for _, e := range l {
		p, ok := e.([]any)
		if !ok {
			return l
		}
		out = append(out, p...)
	}
	return out
}

// number is a score as a float when it is one.
func number(v any) any {
	if f, err := strconv.ParseFloat(str(v), 64); err == nil {
		return f
	}
	return v
}

// execResult shows the replies of EXEC next to the queued commands.
func execResult(queued []string, v any) *result {
	l, _ := v.([]any)
	r := &result{cols: []db.Column{textCol("command"), textCol("reply")}, affected: -1}
	failed := 0
	for i, e := range l {
		var c any
		if i < len(queued) {
			c = queued[i]
		}
		if _, ok := e.(error); ok {
			failed++
		}
		r.rows = append(r.rows, db.Row{c, cell(e)})
	}
	if failed > 0 {
		r.msgs = append(r.msgs, fmt.Sprintf("%d command(s) failed; the others were applied (EXEC doesn't roll back).", failed))
	}
	return r
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
