package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/twoojoo/lumino/internal/db"
)

// The key browser: scans never block the server (SCAN, HSCAN… in small
// steps, never KEYS), edits check what they started from under WATCH and
// are applied by one MULTI/EXEC.

const (
	patternHint = "part of a key, or a pattern: user:*  order:?1  h[ae]llo"
	// scanBudget is how long a scan step looks for matches before giving
	// back what it has.
	scanBudget = 1200 * time.Millisecond
	// maxString is the biggest string read whole.
	maxString = 4 << 20
)

var _ db.KeyBrowser = (*conn)(nil)

func (*conn) KeySeparator() string { return ":" }
func (*conn) PatternHint() string  { return patternHint }

func (*conn) PrefixPattern(prefix string) string { return escapeGlob(prefix) + "*" }

// has reports whether the server knows a command.
func (c *conn) has(cmd string) bool {
	_, ok := c.lang.server[cmd]
	return ok
}

var typeLabels = map[string]string{
	"string": "String", "hash": "Hash", "list": "List", "set": "Set", "zset": "Sorted set", "stream": "Stream",
	"ReJSON-RL": "JSON", "TSDB-TYPE": "Time series", "array": "Array", "vectorset": "Vector set",
	"MBbloom--": "Bloom filter", "MBbloomCF": "Cuckoo filter", "CMSk-TYPE": "Count-min sketch",
	"TopK-TYPE": "Top-K", "TDIS-TYPE": "t-digest",
}

var typeShort = map[string]string{"ReJSON-RL": "JSON", "TSDB-TYPE": "TS", "vectorset": "VECTOR", "MBbloom--": "BLOOM", "MBbloomCF": "CUCKOO",
	"CMSk-TYPE": "CMS", "TopK-TYPE": "TOPK", "TDIS-TYPE": "TDIGEST"}

// infoCmds describe the probabilistic types, whose content can't be read.
var infoCmds = map[string]string{"MBbloom--": "BF.INFO", "MBbloomCF": "CF.INFO", "CMSk-TYPE": "CMS.INFO",
	"TopK-TYPE": "TOPK.INFO", "TDIS-TYPE": "TDIGEST.INFO"}

func (c *conn) KeyTypes() []db.KeyType {
	jsonCol := func(n string) db.Column { return col(n, "JSON", db.KindJSON) }
	hash := db.KeyType{Name: "hash", Columns: []db.Column{nameCol("field"), textCol("value")}, EditCols: []int{0, 1},
		Insert: true, Delete: true, Creates: true, Filter: true}
	if c.has("hpttl") {
		hash.Columns = append(hash.Columns, col("expires in", "TTL", db.KindText))
		hash.EditCols = append(hash.EditCols, 2)
		hash.Hint = "expires in: seconds, or a duration like 90s, 15m, 36h, 7d (NULL = never)"
	}
	out := []db.KeyType{
		{Name: "string", Columns: []db.Column{textCol("value")}, EditCols: []int{0}, Single: true, Creates: true},
		hash,
		{Name: "list", Columns: []db.Column{intCol("index"), textCol("value")}, EditCols: []int{1}, Insert: true, Delete: true, Creates: true,
			Hint: "New elements go to the end of the list; with index 0 they go to its head."},
		{Name: "set", Columns: []db.Column{textCol("member")}, EditCols: []int{0}, Insert: true, Delete: true, Creates: true, Filter: true},
		{Name: "zset", Columns: []db.Column{textCol("member"), col("score", "DOUBLE", db.KindFloat)}, EditCols: []int{0, 1},
			Insert: true, Delete: true, Creates: true, Filter: true},
		{Name: "stream", Columns: []db.Column{textCol("id"), jsonCol("fields")}, Insert: true, Delete: true, Creates: true, Log: true,
			Hint: `fields: a JSON object {"field": "value"}; without an id the server assigns it. Entries can't be changed.`},
	}
	if c.has("json.get") {
		out = append(out, db.KeyType{Name: "ReJSON-RL", Columns: []db.Column{jsonCol("value")}, EditCols: []int{0}, Single: true, Creates: true})
	}
	if c.has("ts.range") {
		out = append(out, db.KeyType{Name: "TSDB-TYPE", Columns: []db.Column{col("time", "TIMESTAMP", db.KindTimestampTZ), col("value", "DOUBLE", db.KindFloat)},
			EditCols: []int{1}, Insert: true, Delete: true, Creates: true})
	}
	if c.has("arscan") {
		out = append(out, db.KeyType{Name: "array", Columns: []db.Column{intCol("index"), textCol("value")}, EditCols: []int{1},
			Insert: true, Delete: true, Creates: true, Hint: "Elements keep their index when others are deleted."})
	}
	if c.has("vrange") || c.has("vrandmember") {
		out = append(out, db.KeyType{Name: "vectorset", Columns: []db.Column{textCol("element"), jsonCol("attributes")}, Delete: true})
	}
	for _, t := range sortedKeys(infoCmds) {
		if c.has(strings.ToLower(infoCmds[t])) {
			out = append(out, db.KeyType{Name: t, Columns: []db.Column{textCol("name"), textCol("value")}})
		}
	}
	for i := range out {
		t := &out[i]
		t.Label, t.Short = typeLabels[t.Name], typeShort[t.Name]
		if t.Short == "" {
			t.Short = strings.ToUpper(t.Name)
		}
		for j := range t.Columns {
			switch c := &t.Columns[j]; c.Name {
			case "expires in", "index", "id", "time": // chosen by the server
				c.Nullable = t.Name != "array"
			default:
				c.Nullable = false
			}
		}
	}
	return out
}

func (c *conn) keyType(name string) (db.KeyType, bool) {
	for _, t := range c.KeyTypes() {
		if t.Name == name {
			return t, true
		}
	}
	return db.KeyType{}, false
}

func (*conn) DisplayKey(key string) string {
	q := quoteArg(key)
	if strings.HasPrefix(q, "'") || key == "" || !strings.HasPrefix(q, `"`) {
		if key == "" {
			return `""`
		}
		return key // spaces and quotes read fine as they are
	}
	if strings.Contains(q, `\x`) || strings.ContainsAny(key, "\n\r\t") {
		return q
	}
	return key
}

func (c *conn) ReadStatement(_, key, typ string) string {
	switch typ {
	case "string":
		return command("GET", key)
	case "hash":
		return command("HGETALL", key)
	case "list":
		return command("LRANGE", key, "0", "99")
	case "set":
		return command("SSCAN", key, "0", "COUNT", "100")
	case "zset":
		return command("ZRANGE", key, "0", "99", "WITHSCORES")
	case "stream":
		return command("XREVRANGE", key, "+", "-", "COUNT", "100")
	case "ReJSON-RL":
		return command("JSON.GET", key)
	case "TSDB-TYPE":
		return command("TS.REVRANGE", key, "-", "+", "COUNT", "100")
	case "array":
		return command("ARSCAN", key, "0", "99")
	}
	if ic := infoCmds[typ]; ic != "" {
		return command(ic, key)
	}
	return command("TYPE", key)
}

func hasGlob(s string) bool { return strings.ContainsAny(s, `*?[\`) }

func escapeGlob(s string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`).Replace(s)
}

func (c *conn) ScanKeys(ctx context.Context, schema string, q db.KeyQuery, cursor string, n int) (db.KeyPage, error) {
	return c.scanKeys(ctx, schema, q, cursor, n, true)
}

// scanKeys goes through the masters one after the other; a cursor is
// "node address|SCAN cursor".
func (c *conn) scanKeys(ctx context.Context, schema string, q db.KeyQuery, cursor string, n int, details bool) (db.KeyPage, error) {
	var page db.KeyPage
	cl, err := c.clientFor(schema)
	if err != nil {
		return page, err
	}
	nodes, err := c.masters(ctx, cl)
	if err != nil {
		return page, c.mapError(err)
	}
	if len(nodes) == 0 {
		return page, errors.New("no reachable node holds the keys")
	}
	pattern := strings.TrimSpace(q.Pattern)
	if cursor == "" && pattern != "" && !hasGlob(pattern) {
		// the exact key first: no need to wait for the scan to meet it
		infos, err := c.describe(ctx, cl, []string{pattern}, details)
		if err != nil {
			return page, err
		}
		for _, k := range infos {
			if q.Type == "" || k.Type == q.Type {
				page.Keys = append(page.Keys, k)
			}
		}
	}
	if pattern != "" && !hasGlob(pattern) {
		pattern = "*" + pattern + "*"
	}
	addr, cur := nodes[0].Options().Addr, "0"
	if cursor != "" {
		i := strings.LastIndexByte(cursor, '|')
		if i < 0 {
			return page, fmt.Errorf("invalid cursor %q", cursor)
		}
		addr, cur = cursor[:i], cursor[i+1:]
	}
	start := time.Now()
	count := max(100, min(n, 1000))
	for i, node := range nodes {
		if a := node.Options().Addr; a < addr {
			continue // done
		} else if a > addr {
			cur = "0" // the node left the cluster: go on with the next
		}
		for {
			args := []any{"scan", cur, "count", count}
			if pattern != "" && pattern != "*" {
				args = append(args, "match", pattern)
			}
			if q.Type != "" {
				args = append(args, "type", q.Type)
			}
			v, err := node.Do(ctx, args...).Slice()
			if err != nil {
				return page, c.mapError(err)
			}
			if len(v) != 2 {
				return page, errors.New("unexpected reply of SCAN")
			}
			cur = str(v[0])
			page.Scanned += int64(count)
			l, _ := v[1].([]any)
			names := make([]string, len(l))
			for j := range l {
				names[j] = str(l[j])
			}
			infos, err := c.describe(ctx, node, names, details)
			if err != nil {
				return page, err
			}
			page.Keys = append(page.Keys, infos...)
			full := len(page.Keys) >= n || time.Since(start) > scanBudget
			if cur == "0" {
				if i+1 < len(nodes) {
					addr = nodes[i+1].Options().Addr
					if full {
						page.Cursor = addr + "|0"
						return page, nil
					}
				}
				break
			}
			if full {
				page.Cursor = addr + "|" + cur
				return page, nil
			}
			if count < 5000 && len(infos) == 0 {
				count *= 2 // few matches: bigger steps
			}
		}
	}
	return page, nil
}

// describe reads the type, expiration and size of keys; the ones that
// are gone are left out.
func (c *conn) describe(ctx context.Context, cl redis.UniversalClient, keys []string, details bool) ([]db.KeyInfo, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	type cmds struct{ typ, ttl, mem *redis.Cmd }
	cs := make([]cmds, len(keys))
	p := cl.Pipeline()
	for i, k := range keys {
		cs[i].typ = p.Do(ctx, "type", k)
		if details {
			cs[i].ttl = p.Do(ctx, "pttl", k)
			cs[i].mem = p.Do(ctx, "memory", "usage", k)
		}
	}
	if _, err := p.Exec(ctx); err != nil {
		var re redis.Error
		if !errors.As(err, &re) {
			return nil, c.mapError(err)
		}
	}
	out := make([]db.KeyInfo, 0, len(keys))
	for i, k := range keys {
		ty, err := cs[i].typ.Text()
		if err != nil && !isDenied(err) {
			return nil, c.mapError(err)
		}
		if ty == "none" {
			continue
		}
		ki := db.KeyInfo{Key: k, Type: ty, TTL: db.NoTTL, Size: -1}
		if details {
			if ms, err := cs[i].ttl.Int64(); err == nil {
				if ms == -2 {
					continue
				}
				if ms >= 0 {
					ki.TTL = time.Duration(ms) * time.Millisecond
				}
			}
			if n, err := cs[i].mem.Int64(); err == nil {
				ki.Size = n
			}
		}
		out = append(out, ki)
	}
	return out, nil
}

// keysLike lists some keys starting with prefix (completion).
func (c *conn) keysLike(ctx context.Context, schema, prefix string, n int) []string {
	cursor := ""
	var out []string
	seen := map[string]bool{}
	for len(out) < n {
		p, err := c.scanKeys(ctx, schema, db.KeyQuery{Pattern: escapeGlob(prefix) + "*"}, cursor, n, false)
		for _, k := range p.Keys {
			if !seen[k.Key] && len(out) < n {
				seen[k.Key] = true
				out = append(out, k.Key)
			}
		}
		cursor = p.Cursor
		if err != nil || cursor == "" || ctx.Err() != nil {
			break
		}
	}
	return out
}

func (c *conn) ReadKey(ctx context.Context, schema, key, filter, cursor string, n int) (*db.KeyContent, error) {
	cl, err := c.clientFor(schema)
	if err != nil {
		return nil, err
	}
	infos, err := c.describe(ctx, cl, []string{key}, true)
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return nil, db.ErrKeyNotFound
	}
	kc := &db.KeyContent{Info: infos[0], Total: -1}
	do := func(args ...any) (any, error) {
		v, err := cl.Do(ctx, args...).Result()
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return v, c.mapError(err)
	}
	list := func(args ...any) ([]any, error) {
		v, err := do(args...)
		l, _ := v.([]any)
		return l, err
	}
	length := func(cmd string) error {
		v, err := do(cmd, key)
		if x, ok := v.(int64); ok {
			kc.Total = x
		}
		return err
	}
	if enc, err := do("object", "encoding", key); err == nil && enc != nil {
		kc.Details = append(kc.Details, [2]string{"Encoding", str(enc)})
	}
	t, ok := c.keyType(kc.Info.Type)
	if !ok {
		return kc, nil
	}
	kc.Columns = t.Columns
	match := func(args []any) []any {
		if f := strings.TrimSpace(filter); f != "" {
			if !hasGlob(f) {
				f = "*" + f + "*"
			}
			args = append(args, "match", f)
		}
		return args
	}
	off, _ := strconv.ParseInt(cursor, 10, 64)
	if cursor == "" {
		cursor = "0"
	}
	next := func(last int64) {
		if last < kc.Total {
			kc.Cursor = strconv.FormatInt(last, 10)
		}
	}
	scanned := func(v []any) []any {
		if len(v) != 2 {
			return nil
		}
		if s := str(v[0]); s != "0" {
			kc.Cursor = s
		}
		l, _ := v[1].([]any)
		return l
	}
	switch kc.Info.Type {
	case "string":
		if err := length("strlen"); err != nil {
			return nil, err
		}
		var v any
		if kc.Total > maxString {
			kc.Partial = true
			v, err = do("getrange", key, 0, 1<<20-1)
		} else {
			v, err = do("get", key)
		}
		if err != nil {
			return nil, err
		}
		kc.Rows = []db.Row{{value(str(v))}}
	case "hash":
		if err := length("hlen"); err != nil {
			return nil, err
		}
		v, err := list(match([]any{"hscan", key, cursor, "count", n})...)
		if err != nil {
			return nil, err
		}
		l := scanned(v)
		for i := 0; i+1 < len(l); i += 2 {
			kc.Rows = append(kc.Rows, db.Row{value(str(l[i])), value(str(l[i+1]))})
		}
		if len(t.Columns) == 3 && len(kc.Rows) > 0 {
			args := []any{"hpttl", key, "fields", len(kc.Rows)}
			for _, r := range kc.Rows {
				args = append(args, str(r[0]))
			}
			ttls, _ := list(args...)
			for i := range kc.Rows {
				var ttl any
				if i < len(ttls) {
					if ms, ok := ttls[i].(int64); ok && ms >= 0 {
						ttl = db.FormatTTL(time.Duration(ms) * time.Millisecond)
					}
				}
				kc.Rows[i] = append(kc.Rows[i], ttl)
			}
		}
	case "list":
		if err := length("llen"); err != nil {
			return nil, err
		}
		l, err := list("lrange", key, off, off+int64(n)-1)
		if err != nil {
			return nil, err
		}
		for i, v := range l {
			kc.Rows = append(kc.Rows, db.Row{off + int64(i), value(str(v))})
		}
		next(off + int64(n))
	case "set":
		if err := length("scard"); err != nil {
			return nil, err
		}
		v, err := list(match([]any{"sscan", key, cursor, "count", n})...)
		if err != nil {
			return nil, err
		}
		for _, m := range scanned(v) {
			kc.Rows = append(kc.Rows, db.Row{value(str(m))})
		}
	case "zset":
		if err := length("zcard"); err != nil {
			return nil, err
		}
		var l []any
		if strings.TrimSpace(filter) != "" {
			v, err := list(match([]any{"zscan", key, cursor, "count", n})...)
			if err != nil {
				return nil, err
			}
			l = scanned(v)
		} else {
			if l, err = list("zrange", key, off, off+int64(n)-1, "withscores"); err != nil {
				return nil, err
			}
			next(off + int64(n))
		}
		for i := 0; i+1 < len(l); i += 2 {
			kc.Rows = append(kc.Rows, db.Row{value(str(l[i])), number(str(l[i+1]))})
		}
	case "stream":
		if err := length("xlen"); err != nil {
			return nil, err
		}
		end := "+"
		if cursor != "0" {
			last, err := parseStreamID(cursor)
			if err != nil {
				return nil, err
			}
			end = last.before().String() // "(id" needs Redis 6.2
		}
		l, err := list("xrevrange", key, end, "-", "count", n)
		if err != nil {
			return nil, err
		}
		for _, e := range l {
			if kv, ok := e.([]any); ok && len(kv) == 2 {
				f, _ := kv[1].([]any)
				kc.Rows = append(kc.Rows, db.Row{str(kv[0]), fieldsJSON(f)})
			}
		}
		if len(l) == n {
			kc.Cursor = str(kc.Rows[len(kc.Rows)-1][0])
		}
	case "ReJSON-RL":
		v, err := do("json.get", key)
		if err != nil {
			return nil, err
		}
		kc.Rows, kc.Total = []db.Row{{str(v)}}, 1
	case "TSDB-TYPE":
		to := "+"
		if cursor != "0" {
			to = strconv.FormatInt(off-1, 10)
		}
		if v, err := list("ts.info", key); err == nil {
			for i := 0; i+1 < len(v); i += 2 {
				if str(v[i]) == "totalSamples" {
					kc.Total, _ = v[i+1].(int64)
				}
			}
		}
		l, err := list("ts.revrange", key, "-", to, "count", n)
		if err != nil {
			return nil, err
		}
		for _, e := range l {
			if kv, ok := e.([]any); ok && len(kv) == 2 {
				kc.Rows = append(kc.Rows, db.Row{unixTime(kv[0], time.Millisecond), number(str(kv[1]))})
				if len(kc.Rows) == n {
					kc.Cursor = str(kv[0])
				}
			}
		}
	case "array":
		if err := length("arcount"); err != nil {
			return nil, err
		}
		end, err := do("arlen", key)
		if err != nil {
			return nil, err
		}
		last, _ := end.(int64)
		if off < last {
			l, err := list("arscan", key, off, last-1, "limit", n)
			if err != nil {
				return nil, err
			}
			l = flat(l)
			for i := 0; i+1 < len(l); i += 2 {
				ix, _ := strconv.ParseInt(str(l[i]), 10, 64)
				kc.Rows = append(kc.Rows, db.Row{ix, value(str(l[i+1]))})
			}
			if len(kc.Rows) == n {
				kc.Cursor = strconv.FormatInt(kc.Rows[n-1][0].(int64)+1, 10)
			}
		}
	case "vectorset":
		if err := length("vcard"); err != nil {
			return nil, err
		}
		var l []any
		if c.has("vrange") {
			from := "-"
			if cursor != "0" {
				from = "(" + cursor
			}
			l, err = list("vrange", key, from, "+", n)
		} else {
			l, err = list("vrandmember", key, n)
		}
		if err != nil {
			return nil, err
		}
		for _, e := range l {
			a, _ := do("vgetattr", key, str(e))
			kc.Rows = append(kc.Rows, db.Row{value(str(e)), cell(a)})
		}
		if c.has("vrange") && len(l) == n {
			kc.Cursor = str(l[n-1])
		}
		if v, err := do("vdim", key); err == nil {
			kc.Details = append(kc.Details, [2]string{"Dimensions", str(v)})
		}
	default:
		l, err := list(strings.ToLower(infoCmds[kc.Info.Type]), key)
		if err != nil {
			return nil, err
		}
		for i := 0; i+1 < len(l); i += 2 {
			kc.Rows = append(kc.Rows, db.Row{cell(l[i]), str(cell(l[i+1]))})
		}
	}
	return kc, nil
}

// ---- edits ----

// check is a read whose reply must still be the expected one.
type check struct {
	args []string
	want func(v any) bool
	fail error // instead of ErrKeyConflict
	// refuse, when set, decides instead of want and fail.
	refuse func(v any) error
}

// step is a command of an edit. One with an argument that is only known
// under WATCH (a remaining time to live) reads it with from: bind returns
// the arguments to send, nil when the command isn't needed.
type step struct {
	args []string
	from []string
	bind func(v any) []string
}

// keepTTL is the PEXPIRE or HPEXPIRE command giving back the time to live
// that another command of the edit removes: read is the one reading it, i
// the position of the milliseconds in args.
func keepTTL(args []string, i int, read ...string) step {
	return step{args: args, from: read, bind: func(v any) []string {
		if l, ok := v.([]any); ok && len(l) == 1 {
			v = l[0]
		}
		ms, ok := v.(int64)
		if !ok || ms < 0 {
			return nil // it doesn't expire (any more)
		}
		out := slices.Clone(args)
		out[i] = strconv.FormatInt(max(ms, 1), 10)
		return out
	}}
}

func same(want string) func(any) bool {
	return func(v any) bool { return v != nil && str(v) == want }
}

func sameNumber(want float64) func(any) bool {
	return func(v any) bool {
		f, err := strconv.ParseFloat(str(v), 64)
		return v != nil && err == nil && f == want
	}
}

func zero(v any) bool { return v == nil || str(v) == "0" }

func score(v any) (string, float64, error) {
	s := strings.TrimSpace(str(v))
	f, err := strconv.ParseFloat(s, 64)
	if v == nil || err != nil || math.IsNaN(f) {
		return "", 0, fmt.Errorf("%q is not a number", s)
	}
	return s, f, nil
}

// tombstone replaces the list elements to delete before LREM removes them:
// lists have no deletion by index.
var tombstone = fmt.Sprintf("__lumino_deleted_%08x__", rand.Uint32())

func at(r db.Row, i int) any {
	if i < len(r) {
		return r[i]
	}
	return nil
}

// plan turns an edit into commands and the checks made under WATCH.
func (c *conn) plan(e db.KeyEdit) (cmds []step, checks []check, err error) {
	run := func(args ...string) { cmds = append(cmds, step{args: args}) }
	// removals run after the additions: a key left empty in between would
	// be deleted, and created again without its expiration
	var removals []step
	remove := func(args ...string) { removals = append(removals, step{args: args}) }
	k := e.Key
	if k == "" && e.Create {
		return nil, nil, errors.New("type the name of the key")
	}
	if e.Delete {
		run("UNLINK", k)
		return cmds, nil, nil
	}
	if e.Create {
		checks = append(checks, check{args: []string{"EXISTS", k}, want: zero, fail: fmt.Errorf("the key %s already exists", c.DisplayKey(k))})
		if len(e.Ops) == 0 {
			return nil, nil, errors.New("a key needs a value or at least one element")
		}
	} else if len(e.Ops) > 0 {
		checks = append(checks, check{args: []string{"TYPE", k}, want: same(e.Type)})
	}
	t, known := c.keyType(e.Type)
	if len(e.Ops) > 0 && !known {
		return nil, nil, fmt.Errorf("keys of type %q can't be edited", e.Type)
	}
	taken := func(what string, v any) error {
		return fmt.Errorf("the %s %s is already there", what, quoteArg(str(v)))
	}
	// two changes ending in the same place would overwrite each other
	targets := map[string]bool{}
	target := func(what, v string) error {
		if targets[v] {
			return fmt.Errorf("two changes write the %s %s", what, quoteArg(v))
		}
		targets[v] = true
		return nil
	}
	dels := 0
	var pushes []step
	var auto []step // stream entries with an id given by the server
	var last streamID
	for _, op := range e.Ops {
		o, w := op.Old, op.New
		if o == nil && w == nil {
			continue
		}
		if o == nil && !t.Insert && !e.Create || w == nil && !t.Delete || o != nil && w != nil && len(t.EditCols) == 0 {
			return nil, nil, fmt.Errorf("not possible on a %s", strings.ToLower(t.Label))
		}
		switch e.Type {
		case "string":
			args := []string{"SET", k, str(at(w, 0))}
			if o != nil {
				checks = append(checks, check{args: []string{"GET", k}, want: same(str(at(o, 0)))})
				args = append(args, "KEEPTTL")
			}
			run(args...)
		case "ReJSON-RL":
			v := str(at(w, 0))
			if !json.Valid([]byte(v)) {
				return nil, nil, errors.New("the value is not valid JSON")
			}
			if o != nil {
				checks = append(checks, check{args: []string{"JSON.GET", k}, want: same(str(at(o, 0)))})
			}
			run("JSON.SET", k, "$", v)
			if o != nil && e.TTL == nil && c.product == "Dragonfly" { // it removes the expiration
				cmds = append(cmds, keepTTL([]string{"PEXPIRE", k, "<remaining milliseconds>"}, 2, "PTTL", k))
			}
		case "hash":
			nf := str(at(w, 0))
			if o != nil {
				f := str(at(o, 0))
				checks = append(checks, check{args: []string{"HGET", k, f}, want: same(str(at(o, 1)))})
				if w == nil {
					remove("HDEL", k, f)
					continue
				}
				if nf != f {
					remove("HDEL", k, f)
				}
			}
			if at(w, 0) == nil {
				return nil, nil, errors.New("type the name of the field")
			}
			if err := target("field", nf); err != nil {
				return nil, nil, err
			}
			if o == nil || nf != str(at(o, 0)) {
				checks = append(checks, check{args: []string{"HEXISTS", k, nf}, want: zero, fail: taken("field", nf)})
			}
			valueChanged := o == nil || nf != str(at(o, 0)) || str(at(w, 1)) != str(at(o, 1))
			if valueChanged {
				run("HSET", k, nf, str(at(w, 1)))
			}
			expire := func(d time.Duration) []string {
				return []string{"HPEXPIRE", k, strconv.FormatInt(d.Milliseconds(), 10), "FIELDS", "1", nf}
			}
			ttl := str(at(w, 2))
			switch {
			case o != nil && at(o, 2) != nil && ttl == str(at(o, 2)):
				// HSET removes the expiration of a field: give it back as it
				// is now, not as it was read
				if valueChanged {
					d, err := db.ParseTTL(ttl)
					if err != nil {
						d = time.Millisecond // "0ms"
					}
					cmds = append(cmds, keepTTL(expire(d), 2, "HPTTL", k, "FIELDS", "1", str(at(o, 0))))
				}
			default:
				d, err := db.ParseTTL(ttl)
				if err != nil {
					return nil, nil, err
				}
				if d != db.NoTTL {
					run(expire(d)...)
				} else if at(o, 2) != nil && !valueChanged {
					run("HPERSIST", k, "FIELDS", "1", nf)
				} else if len(o) > 2 && at(o, 2) == nil && valueChanged && c.has("hpttl") {
					// writing the value would remove an expiration set meanwhile
					checks = append(checks, check{args: []string{"HPTTL", k, "FIELDS", "1", str(at(o, 0))}, want: func(v any) bool {
						l, _ := v.([]any)
						return len(l) == 1 && l[0] == int64(-1)
					}})
				}
			}
		case "list":
			if o == nil {
				if ix := at(w, 0); ix != nil && str(ix) == "0" {
					pushes = append(pushes, step{args: []string{"LPUSH", k, str(at(w, 1))}})
				} else {
					pushes = append(pushes, step{args: []string{"RPUSH", k, str(at(w, 1))}})
				}
				continue
			}
			ix := str(at(o, 0))
			checks = append(checks, check{args: []string{"LINDEX", k, ix}, want: same(str(at(o, 1)))})
			if w == nil {
				run("LSET", k, ix, tombstone)
				dels++
			} else {
				run("LSET", k, ix, str(at(w, 1)))
			}
		case "set":
			if o != nil {
				m := str(at(o, 0))
				checks = append(checks, check{args: []string{"SISMEMBER", k, m}, want: same("1")})
				if w != nil && str(at(w, 0)) == m {
					continue
				}
				remove("SREM", k, m)
			}
			if w != nil {
				m := str(at(w, 0))
				if err := target("member", m); err != nil {
					return nil, nil, err
				}
				checks = append(checks, check{args: []string{"SISMEMBER", k, m}, want: zero, fail: taken("member", m)})
				run("SADD", k, m)
			}
		case "zset":
			if o != nil {
				_, f, err := score(at(o, 1))
				if err != nil {
					return nil, nil, err
				}
				m := str(at(o, 0))
				checks = append(checks, check{args: []string{"ZSCORE", k, m}, want: sameNumber(f)})
				if w == nil || str(at(w, 0)) != m {
					remove("ZREM", k, m)
				}
			}
			if w != nil {
				s, _, err := score(at(w, 1))
				if err != nil {
					return nil, nil, fmt.Errorf("score: %w", err)
				}
				m := str(at(w, 0))
				if err := target("member", m); err != nil {
					return nil, nil, err
				}
				if o == nil || m != str(at(o, 0)) {
					checks = append(checks, check{args: []string{"ZSCORE", k, m}, want: func(v any) bool { return v == nil }, fail: taken("member", m)})
				}
				run("ZADD", k, s, m)
			}
		case "stream":
			if w == nil {
				run("XDEL", k, str(at(o, 0)))
				continue
			}
			kv, err := parseFields(str(at(w, 1)))
			if err != nil {
				return nil, nil, err
			}
			id := strings.TrimSpace(str(at(w, 0)))
			if id == "" || id == "*" {
				// after the ones with an id, which must be in order
				auto = append(auto, step{args: append([]string{"XADD", k, "*"}, kv...)})
				continue
			}
			n, err := parseStreamID(id)
			if err != nil {
				return nil, nil, err
			}
			if !n.after(last) {
				return nil, nil, fmt.Errorf("the id %s must be greater than %s, the one before it", id, last)
			}
			if last == (streamID{}) && !e.Create {
				checks = append(checks, check{args: []string{"XINFO", "STREAM", k}, refuse: func(v any) error {
					l, _ := v.([]any)
					for i := 0; i+1 < len(l); i += 2 {
						if str(l[i]) != "last-generated-id" {
							continue
						}
						if cur, err := parseStreamID(str(l[i+1])); err == nil && !n.after(cur) {
							return fmt.Errorf("the id %s must be greater than %s, the last one of the stream", id, cur)
						}
					}
					return nil
				}})
			}
			last = n
			run(append([]string{"XADD", k, id}, kv...)...)
		case "TSDB-TYPE":
			ms := func(v any) (string, error) {
				if v == nil {
					return "*", nil
				}
				if t, ok := v.(time.Time); ok {
					return strconv.FormatInt(t.UnixMilli(), 10), nil
				}
				return "", errors.New("time: a date is needed")
			}
			row := w
			if w == nil {
				row = o
			}
			ts, err := ms(at(row, 0))
			if err != nil {
				return nil, nil, err
			}
			if o != nil {
				_, f, err := score(at(o, 1))
				if err != nil {
					return nil, nil, err
				}
				checks = append(checks, check{args: []string{"TS.RANGE", k, ts, ts}, want: func(v any) bool {
					l, _ := v.([]any)
					if len(l) != 1 {
						return false
					}
					p, _ := l[0].([]any)
					return len(p) == 2 && sameNumber(f)(p[1])
				}})
			}
			if w == nil {
				run("TS.DEL", k, ts, ts)
				continue
			}
			s, _, err := score(at(w, 1))
			if err != nil {
				return nil, nil, fmt.Errorf("value: %w", err)
			}
			if ts == "*" && targets[ts] {
				return nil, nil, errors.New("type the time of the samples: only one can have the current time")
			}
			if err := target("sample at", ts); err != nil {
				return nil, nil, err
			}
			if o == nil && !e.Create && ts != "*" {
				checks = append(checks, check{args: []string{"TS.RANGE", k, ts, ts}, want: func(v any) bool {
					l, _ := v.([]any)
					return len(l) == 0
				}, fail: taken("sample at", at(w, 0))})
			}
			if o != nil {
				run("TS.ADD", k, ts, s, "ON_DUPLICATE", "LAST")
			} else {
				run("TS.ADD", k, ts, s)
			}
		case "array":
			ixv := at(w, 0)
			if o != nil {
				ixv = at(o, 0)
				checks = append(checks, check{args: []string{"ARGET", k, str(ixv)}, want: same(str(at(o, 1)))})
			}
			ix, err := strconv.ParseInt(str(ixv), 10, 64)
			if err != nil || ix < 0 {
				return nil, nil, errors.New("type the index of the element")
			}
			if w == nil {
				remove("ARDEL", k, str(ixv))
				continue
			}
			if err := target("index", strconv.FormatInt(ix, 10)); err != nil {
				return nil, nil, err
			}
			if o == nil && !e.Create {
				checks = append(checks, check{args: []string{"ARGET", k, str(ixv)}, want: func(v any) bool { return v == nil }, fail: taken("index", str(ixv))})
			}
			run("ARSET", k, str(ixv), str(at(w, 1)))
		case "vectorset":
			run("VREM", k, str(at(o, 0)))
		default:
			return nil, nil, fmt.Errorf("keys of type %q can't be edited", e.Type)
		}
	}
	cmds = append(append(cmds, pushes...), auto...)
	if dels > 0 {
		run("LREM", k, "0", tombstone)
	}
	cmds = append(cmds, removals...)
	if e.TTL != nil {
		switch {
		case *e.TTL == db.NoTTL:
			if !e.Create {
				run("PERSIST", k)
			}
		case *e.TTL <= 0:
			return nil, nil, errors.New("the expiration must be in the future")
		default:
			run("PEXPIRE", k, strconv.FormatInt(e.TTL.Milliseconds(), 10))
		}
	}
	if e.Rename != "" && e.Rename != k {
		checks = append(checks, check{args: []string{"EXISTS", e.Rename}, want: zero, fail: fmt.Errorf("a key named %s already exists", c.DisplayKey(e.Rename))})
		run("RENAMENX", k, e.Rename)
	}
	if len(cmds) == 0 {
		return nil, nil, errors.New("nothing to change")
	}
	return cmds, checks, nil
}

// parseFields reads a JSON object as field, value arguments, in order.
func parseFields(s string) ([]string, error) {
	bad := errors.New(`fields: write a JSON object, like {"field": "value"}`)
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, bad
	}
	var out []string
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, bad
		}
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return nil, bad
		}
		v := string(raw)
		if strings.HasPrefix(v, `"`) {
			var x string
			if json.Unmarshal(raw, &x) != nil {
				return nil, bad
			}
			v = x
		}
		out = append(out, k.(string), v)
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') || d.More() || len(out) == 0 {
		return nil, bad
	}
	return out, nil
}

func (c *conn) KeyStatements(e db.KeyEdit) ([]string, error) {
	cmds, _, err := c.plan(e)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(cmds))
	for i, a := range cmds {
		out[i] = command(a.args...)
	}
	return out, nil
}

func (c *conn) ApplyKeyEdit(ctx context.Context, e db.KeyEdit) error {
	if c.cfg.ReadOnly {
		return errors.New("the connection is read-only")
	}
	cmds, checks, err := c.plan(e)
	if err != nil {
		return err
	}
	cl, err := c.clientFor(e.DB)
	if err != nil {
		return err
	}
	keys := []string{e.Key}
	if e.Rename != "" && e.Rename != e.Key {
		keys = append(keys, e.Rename)
	}
	change := func(tx *redis.Tx) error {
		if !e.Create {
			n, err := tx.Exists(ctx, e.Key).Result()
			if err != nil {
				return err
			}
			if n == 0 {
				return db.ErrKeyNotFound
			}
		}
		read := func(args []string) (any, error) {
			v, err := tx.Do(ctx, anys(args)...).Result()
			if errors.Is(err, redis.Nil) {
				return nil, nil
			}
			return v, err
		}
		for _, ch := range checks {
			v, err := read(ch.args)
			if err != nil {
				return err
			}
			if ch.refuse != nil {
				if err := ch.refuse(v); err != nil {
					return err
				}
				continue
			}
			if !ch.want(v) {
				if ch.fail != nil {
					return ch.fail
				}
				return db.ErrKeyConflict
			}
		}
		var send [][]string
		for _, s := range cmds {
			args := s.args
			if s.bind != nil {
				v, err := read(s.from)
				if err != nil {
					return err
				}
				if args = s.bind(v); args == nil {
					continue
				}
			}
			send = append(send, args)
		}
		done, err := tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			for _, a := range send {
				p.Do(ctx, anys(a)...)
			}
			return nil
		})
		return partial(send, done, err)
	}
	if cc, ok := cl.(*redis.ClusterClient); ok {
		err = c.routed(ctx, cc, e.Key, func(n *redis.Client, _ bool) error { return n.Watch(ctx, change, keys...) })
	} else {
		err = cl.Watch(ctx, change, keys...)
	}
	if errors.Is(err, redis.TxFailedErr) {
		return db.ErrKeyConflict
	}
	if err != nil && strings.HasPrefix(err.Error(), "CROSSSLOT") {
		return &db.Error{Msg: err.Error(), Err: err, Hint: "In a cluster a key can only be renamed inside its slot: keep a common {hash tag}."}
	}
	if errors.Is(err, db.ErrKeyConflict) || errors.Is(err, db.ErrKeyNotFound) || errors.Is(err, db.ErrKeyPartial) {
		return err
	}
	return c.mapError(err)
}

// partial tells the errors of a transaction that ran in part: a command
// failing in EXEC doesn't undo the others.
func partial(send [][]string, done []redis.Cmder, err error) error {
	var re redis.Error
	if err == nil || !errors.As(err, &re) || errors.Is(err, redis.TxFailedErr) || redis.IsExecAbortError(err) {
		return err
	}
	applied, failed := 0, ""
	for i, d := range done {
		if x, ok := d.(*redis.Cmd); ok && x.Err() == nil && x.Val() != nil {
			applied++
		} else if failed == "" && d.Err() != nil && i < len(send) {
			failed = command(send[i]...) + ": " + d.Err().Error()
		}
	}
	if applied == 0 {
		return err
	}
	return fmt.Errorf("%w: %d of %d commands were applied. %s", db.ErrKeyPartial, applied, len(done), failed)
}

// streamID is the id of a stream entry; auto = the sequence is given by
// the server (1700000000000-*).
type streamID struct {
	ms, seq uint64
	auto    bool
}

func (i streamID) String() string { return fmt.Sprintf("%d-%d", i.ms, i.seq) }

// before is the id preceding i.
func (i streamID) before() streamID {
	if i.seq > 0 {
		return streamID{ms: i.ms, seq: i.seq - 1}
	}
	return streamID{ms: i.ms - 1, seq: math.MaxUint64}
}

func (i streamID) after(o streamID) bool {
	if i.auto {
		return i.ms >= o.ms
	}
	return i.ms > o.ms || i.ms == o.ms && !o.auto && i.seq > o.seq
}

func parseStreamID(s string) (streamID, error) {
	a, b, two := strings.Cut(s, "-")
	var id streamID
	ms, err := strconv.ParseUint(a, 10, 64)
	if id.ms = ms; err == nil && b == "*" {
		id.auto = true
	} else if err == nil && two {
		id.seq, err = strconv.ParseUint(b, 10, 64)
	}
	if err != nil {
		return id, fmt.Errorf("%q is not an id: write milliseconds-sequence, or leave it empty", s)
	}
	return id, nil
}

func (c *conn) DeleteKeys(ctx context.Context, schema string, keys []string, progress func(int64)) (int64, error) {
	if c.cfg.ReadOnly {
		return 0, errors.New("the connection is read-only")
	}
	cl, err := c.clientFor(schema)
	if err != nil {
		return 0, err
	}
	var done int64
	for len(keys) > 0 {
		n := min(len(keys), 500)
		p := cl.Pipeline()
		cs := make([]*redis.IntCmd, n)
		for i, k := range keys[:n] {
			cs[i] = p.Unlink(ctx, k)
		}
		_, err := p.Exec(ctx)
		for _, x := range cs {
			done += x.Val()
		}
		if err != nil {
			return done, c.mapError(err)
		}
		if progress != nil {
			progress(done)
		}
		keys = keys[n:]
	}
	return done, nil
}
