package redis

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/cmdlang"
	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// language is the redis-cli command language. Most of the relation based
// methods work on key patterns (ObjKeys of the catalog, "user:*").
type language struct {
	c       *conn           // nil = not connected
	server  map[string]bool // commands of the server → readonly flag
	keyless map[string]bool
	// firstKey is the position of the first key, for the commands having
	// it at a fixed place.
	firstKey map[string]int
	names    []string

	docsOnce sync.Once
	docs     map[string]cmdDoc
}

type cmdDoc struct {
	summary, group, syntax string
	subs                   map[string]cmdDoc
}

var (
	_ db.Language     = (*language)(nil)
	_ db.ArgCompleter = (*language)(nil)
	_ db.CostlyReads  = (*language)(nil)
)

// Language returns the console language (it needs no connection).
func Language() db.Language { return &language{} }

func (*language) Name() string    { return "redis" }
func (*language) Display() string { return "Redis commands" }
func (*language) Fence() string   { return "redis" }

func (*language) LexLine(line string, st db.LexState) ([]sqlx.Token, db.LexState) {
	s, _ := st.(cmdlang.State)
	return words.LexLine(line, s)
}
func (*language) Tokens(text string) []sqlx.Token { return words.Tokens(text) }

var keywords = func() map[string]bool {
	m := map[string]bool{}
	for k := range known {
		for _, w := range strings.Split(k, "|") {
			m[strings.ToUpper(w)] = true
		}
	}
	for o := range options {
		m[o] = true
	}
	return m
}()

func (*language) Keywords() map[string]bool { return keywords }
func (*language) Functions() []string       { return nil }
func (*language) Types() []string           { return nil }
func (*language) LineComment() string       { return "#" }

func (*language) Split(script string) []sqlx.Statement { return split(script) }
func (*language) Terminate(stmt string) string         { return strings.TrimSpace(stmt) }

func (l *language) classify(args []string) db.StmtKind { return classify(args, l.server) }

func (l *language) Classify(stmt string) db.StmtKind {
	args, err := argValues(stmt)
	if err != nil {
		return db.StmtWrite // never sent, but be conservative
	}
	return l.classify(args)
}

// CostlyRead: the server does nothing else while KEYS runs.
func (*language) CostlyRead(stmt string) string {
	if args, err := argValues(stmt); err == nil && cmdName(args) == "keys" {
		return "KEYS blocks the server while it looks at every key: SCAN doesn't"
	}
	return ""
}

func (*language) CompletionContext(stmt string, caret int) db.CompletionContext {
	return db.CompletionContext{}
}
func (*language) QuoteIdent(name string) string { return quoteArg(name) }

// Browse lists the keys matching a pattern.
func (*language) Browse(ref db.ObjectRef, q db.BrowseQuery) (string, error) {
	p := ref.Name
	if f := strings.TrimSpace(q.Filter); f != "" {
		p = f
	}
	if p == "" {
		p = "*"
	}
	return command("SCAN", "0", "MATCH", p, "COUNT", "1000"), nil
}
func (*language) Count(db.ObjectRef, string) (string, error) { return "DBSIZE", nil }
func (*language) ValidateFilter(string) error                { return nil }
func (*language) EqualsFilter(string, any, db.Kind) string   { return "" }
func (*language) AndFilter(_, cond string) string            { return cond }
func (*language) FilterHint() string                         { return patternHint }
func (*language) FilterLabel() string                        { return "Match" }
func (*language) SortUnsupported() string                    { return "keys have no order" }
func (*language) DisplayName(ref db.ObjectRef) string        { return ref.Name }
func (l *language) OpenTemplate(ref db.ObjectRef) string {
	s, _ := l.Browse(ref, db.BrowseQuery{})
	return s
}
func (*language) DropStatement(db.ObjectRef, bool) (string, string, bool) { return "", "", false }
func (*language) MenuLabels() (string, string)                            { return "Scan in new console", "Command templates…" }
func (*language) Templates(db.ObjectRef, *db.TableInfo) string            { return "" }
func (*language) RenderChange(db.ObjectRef, db.Change) string             { return "" }

// InsertText writes an exported row as a command. The columns tell the type:
// the ones of the key browser (KeyTypes), or of the replies of the console.
func (*language) InsertText(ref db.ObjectRef, cols []db.Column, row db.Row) string {
	key := ref.Name
	if key == "" {
		key = "key"
	}
	name := func(i int) string { return strings.ToLower(cols[i].Name) }
	two := func(a, b string) bool {
		return len(cols) >= 2 && len(row) >= 2 && name(0) == a && name(1) == b
	}
	from := 0 // first field of an entry
	switch {
	case (two("field", "value") || two("key", "value")) && row[1] == nil:
		return "# " + quoteArg(str(row[0])) + " has no value" // it isn't there: not to be created empty
	case two("field", "value"):
		return command("HSET", key, str(row[0]), str(row[1]))
	case two("member", "score"):
		return command("ZADD", key, str(row[1]), str(row[0]))
	case two("key", "value"):
		return command("SET", str(row[0]), str(row[1]))
	case two("index", "value") && cols[0].Kind == db.KindInt && cols[0].Nullable: // a list
		return command("RPUSH", key, str(row[1]))
	case two("index", "value"):
		return command("ARSET", key, str(row[0]), str(row[1]))
	case two("element", "attributes"):
		return "" // the vector isn't shown
	case two("time", "value"):
		if at, ok := row[0].(time.Time); ok {
			return command("TS.ADD", key, strconv.FormatInt(at.UnixMilli(), 10), str(row[1]))
		}
	case two("id", "fields") && cols[1].Kind == db.KindJSON:
		kv, err := parseFields(str(row[1]))
		if err != nil {
			return ""
		}
		return command(append([]string{"XADD", key, "*"}, kv...)...)
	case two("stream", "id") && isEntryID(row[1]):
		key, from = str(row[0]), 2
	case len(cols) > 1 && len(row) > 1 && name(0) == "id" && isEntryID(row[0]):
		from = 1
	case len(cols) == 1 && len(row) == 1 && name(0) == "value" && cols[0].Kind == db.KindJSON:
		return command("JSON.SET", key, "$", str(row[0]))
	case len(cols) == 1 && len(row) == 1 && name(0) == "member":
		return command("SADD", key, str(row[0]))
	case len(cols) == 1 && len(row) == 1:
		return command("RPUSH", key, str(row[0]))
	}
	args := []string{"XADD", key, "*"}
	for i, c := range cols {
		if i >= from && i < len(row) && row[i] != nil {
			args = append(args, c.Name, str(row[i]))
		}
	}
	return command(args...)
}

// isEntryID reports whether a value is the id of a stream entry.
func isEntryID(v any) bool {
	s := str(v)
	_, err := parseStreamID(s)
	return err == nil && strings.Contains(s, "-")
}
func (*language) InsertFormat() (string, string) { return "Redis commands", "redis" }

func (*language) Explain(string) (string, error) { return "", db.ErrNotSupported }

// ColumnNames: the arguments may name sensitive keys or fields, and some
// commands show credentials.
func (*language) ColumnNames(stmt string) []string {
	args, err := argValues(stmt)
	if err != nil || len(args) == 0 {
		return nil
	}
	out := append([]string(nil), args[1:]...)
	switch n := cmdName(args); {
	case strings.HasPrefix(n, "acl|") && n != "acl|whoami" && n != "acl|cat" && n != "acl|users":
		out = append(out, "password")
	case n == "slowlog|get", n == "commandlog|get", n == "hotkeys|get":
		out = append(out, "password") // whole commands of the applications
	case strings.HasPrefix(n, "eval"), strings.HasPrefix(n, "fcall"), n == "hvals", n == "dump", n == "json.resp", n == "sort_ro", n == "sort":
		out = append(out, "password") // values without the names of their fields
	case n == "xinfo|stream", n == "ft.get", n == "ft.mget", n == "ft.hybrid", n == "ft.profile", strings.HasPrefix(n, "ft.cursor"), n == "phscan",
		n == "ft.search" && hasArg(args[1:], "WITHSCORES", "WITHPAYLOADS", "WITHSORTKEYS"), n == "ft.aggregate" && hasArg(args[1:], "WITHCURSOR"):
		out = append(out, "password") // fields and values inside nested lists
	}
	return out
}

// ---- completion ----

// loadDocs reads the command documentation of the server (Redis 7+,
// Valkey), once.
func (l *language) loadDocs(ctx context.Context) {
	l.docsOnce.Do(func() {
		if l.c == nil {
			return
		}
		// there is one attempt: typing on must not abandon it
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		v, err := l.c.client(l.c.database).Do(ctx, "command", "docs").Result()
		if err != nil {
			return
		}
		list, _ := v.([]any)
		l.docs = readDocs(list, "")
	})
}

func readDocs(list []any, parent string) map[string]cmdDoc {
	out := map[string]cmdDoc{}
	for i := 0; i+1 < len(list); i += 2 {
		name := strings.ToLower(str(list[i]))
		kv, _ := list[i+1].([]any)
		var d cmdDoc
		for j := 0; j+1 < len(kv); j += 2 {
			switch str(kv[j]) {
			case "summary":
				d.summary = str(kv[j+1])
			case "group":
				d.group = str(kv[j+1])
			case "arguments":
				a, _ := kv[j+1].([]any)
				d.syntax = syntax(a, " ")
			case "subcommands":
				a, _ := kv[j+1].([]any)
				d.subs = readDocs(a, name)
			}
		}
		out[strings.TrimPrefix(name, parent+"|")] = d
	}
	return out
}

// syntax renders the arguments of COMMAND DOCS: key [NX|XX] value [value …].
func syntax(args []any, sep string) string {
	var out []string
	for _, a := range args {
		kv, _ := a.([]any)
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[str(kv[i])] = kv[i+1]
		}
		name := str(m["display_text"])
		if name == "" {
			name = str(m["name"])
		}
		sub, _ := m["arguments"].([]any)
		token := str(m["token"])
		var s string
		switch str(m["type"]) {
		case "pure-token":
			s, token = token, ""
		case "oneof":
			s = syntax(sub, "|")
		case "block":
			s = syntax(sub, " ")
		default:
			s = name
		}
		if token != "" {
			s = token + " " + s
		}
		flags := ""
		if f, ok := m["flags"].([]any); ok {
			for _, x := range f {
				flags += str(x) + " "
			}
		}
		if strings.Contains(flags, "multiple") {
			s += " [" + s + " …]"
		}
		if strings.Contains(flags, "optional") {
			s = "[" + s + "]"
		} else if str(m["type"]) == "oneof" && sep != "|" {
			s = "<" + s + ">"
		}
		out = append(out, s)
	}
	return strings.Join(out, sep)
}

// CompleteArg completes command names, subcommands and key names.
func (l *language) CompleteArg(ctx context.Context, schema, stmt string, caret int) ([]db.ArgItem, int) {
	caret = max(0, min(caret, len(stmt)))
	before := stmt[:caret]
	spans, err := cmdlang.ParseArgs(before)
	if err != nil {
		return nil, caret // inside a quoted argument
	}
	n, start, prefix := len(spans), caret, ""
	if n > 0 && spans[n-1].End == caret {
		n--
		start, prefix = spans[n].Start, spans[n].Val
		if spans[n].Quoted {
			return nil, caret
		}
	}
	if strings.HasPrefix(strings.TrimSpace(before), "#") {
		return nil, caret
	}
	l.loadDocs(ctx)
	var items []db.ArgItem
	if n == 0 {
		seen := map[string]bool{}
		add := func(name string) {
			if strings.Contains(name, "|") || strings.HasPrefix(name, "_") || seen[name] {
				return
			}
			seen[name] = true
			d := l.docs[name]
			items = append(items, db.ArgItem{Label: strings.ToUpper(name), Detail: d.detail(), Kind: "function"})
		}
		if len(l.names) > 0 {
			for _, c := range l.names {
				add(c)
			}
		} else {
			for c := range known {
				add(c)
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Label < items[j].Label })
		return items, start
	}
	name := strings.ToLower(spans[0].Val)
	if n == 1 && containers[name] {
		for k := range known {
			if c, sub, ok := strings.Cut(k, "|"); ok && c == name {
				items = append(items, db.ArgItem{Label: strings.ToUpper(sub), Detail: l.docs[name].subs[sub].detail(), Kind: "function"})
			}
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Label < items[j].Label })
		return items, start
	}
	// options of the command, then keys starting with what was typed
	d := l.docs[name]
	if n > 1 {
		if s, ok := d.subs[strings.ToLower(spans[1].Val)]; ok {
			d = s
		}
	}
	for _, w := range strings.FieldsFunc(d.syntax, func(r rune) bool { return strings.ContainsRune(" []<>|…", r) }) {
		if w == strings.ToUpper(w) && w != strings.ToLower(w) {
			items = append(items, db.ArgItem{Label: w, Detail: d.syntax, Kind: "keyword"})
		}
	}
	if l.c != nil && !l.keyless[name] {
		ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		defer cancel()
		for _, k := range l.c.keysLike(ctx, schema, prefix, 50) {
			items = append(items, db.ArgItem{Label: quoteArg(k), Kind: "table", Detail: "key", Insert: quoteArg(k)})
		}
	}
	return items, start
}

func (d cmdDoc) detail() string {
	if d.syntax != "" {
		return d.syntax
	}
	return d.summary
}

// ---- catalog ----

type catalog struct{ c *conn }

// OpensSchemas: a database is opened in the key browser.
func (*catalog) OpensSchemas() bool { return true }

func (*catalog) Catalogs(context.Context) ([]string, error) { return nil, db.ErrNotSupported }

// Schemas lists the databases: the ones with keys, and the first ones.
func (t *catalog) Schemas(ctx context.Context, _ string) ([]db.Schema, error) {
	c := t.c
	cl := c.client(c.database)
	if c.mode == "cluster" {
		var n int64
		ms, err := c.masters(ctx, cl)
		if err != nil {
			return nil, c.mapError(err)
		}
		for _, m := range ms {
			k, err := m.DBSize(ctx).Result()
			if err != nil && !isDenied(err) {
				return nil, c.mapError(err)
			}
			n += k
		}
		return []db.Schema{{Name: "db0", Current: true, Extra: keysLabel(n)}}, nil
	}
	info, err := cl.Info(ctx, "keyspace").Result()
	if err != nil && !isDenied(err) {
		return nil, c.mapError(err)
	}
	count := map[int]int64{}
	for k, v := range infoMap(info) {
		if n, err := dbIndex(k); err == nil {
			var keys int64
			fmt.Sscanf(v, "keys=%d", &keys)
			count[n] = keys
		}
	}
	total := 16
	if m, err := cl.ConfigGet(ctx, "databases").Result(); err == nil {
		var n int
		if _, err := fmt.Sscan(m["databases"], &n); err == nil && n > 0 {
			total = n
		}
	}
	count[c.database] += 0
	for i := 0; i < min(total, 16); i++ {
		count[i] += 0
	}
	nums := make([]int, 0, len(count))
	for n := range count {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var out []db.Schema
	for _, n := range nums {
		s := db.Schema{Name: dbName(n), Current: n == c.database}
		if count[n] > 0 {
			s.Extra = keysLabel(count[n])
		}
		out = append(out, s)
	}
	return out, nil
}

func keysLabel(n int64) string {
	switch {
	case n == 1:
		return "1 key"
	case n >= 10_000_000:
		return fmt.Sprintf("%dM keys", n/1_000_000)
	case n >= 100_000:
		return fmt.Sprintf("%dk keys", n/1000)
	}
	return fmt.Sprintf("%d keys", n)
}

// Objects are the groups of keys sharing a prefix in a sample: the
// assistant learns from them what a database holds.
func (t *catalog) Objects(ctx context.Context, schema db.ObjectRef, types ...db.ObjectType) ([]db.Object, error) {
	if len(types) > 0 {
		ok := false
		for _, ty := range types {
			ok = ok || ty == db.ObjKeys
		}
		if !ok {
			return nil, nil
		}
	}
	type group struct {
		n     int
		types map[string]bool
		ex    string
	}
	groups := map[string]*group{}
	cursor, seen := "", 0
	for seen < 3000 {
		p, err := t.c.scanKeys(ctx, schema.Schema, db.KeyQuery{}, cursor, 1000, false)
		if err != nil {
			return nil, err
		}
		for _, k := range p.Keys {
			name := groupOf(k.Key)
			g := groups[name]
			if g == nil {
				g = &group{types: map[string]bool{}, ex: k.Key}
				groups[name] = g
			}
			g.n++
			g.types[k.Type] = true
			seen++
		}
		if cursor = p.Cursor; cursor == "" {
			break
		}
	}
	var out []db.Object
	for _, name := range sortedKeys(groups) {
		g := groups[name]
		out = append(out, db.Object{Ref: db.ObjectRef{Schema: schema.Schema, Name: name, Type: db.ObjKeys},
			Comment: fmt.Sprintf("%s, %d key(s) in a sample of %d, e.g. %s", strings.Join(sortedKeys(g.types), "/"), g.n, seen, quoteArg(g.ex))})
	}
	return out, nil
}

// groupOf is the pattern of the keys similar to one: its parts that look
// like identifiers become *.
func groupOf(key string) string {
	parts := strings.Split(key, ":")
	for i, p := range parts {
		digits := 0
		id := strings.TrimSuffix(strings.TrimPrefix(p, "{"), "}") // {hash tag}
		for _, r := range id {
			if r >= '0' && r <= '9' {
				digits++
			}
		}
		if len(parts) > 1 && i == len(parts)-1 || digits > 0 && (digits*2 >= len(id) || len(id) >= 16) || len(p) > 40 {
			parts[i] = "*"
		} else {
			parts[i] = escapeGlob(p)
		}
	}
	return strings.Join(parts, ":")
}

// Table describes a key pattern: the fields of the hashes it matches.
func (t *catalog) Table(ctx context.Context, ref db.ObjectRef) (*db.TableInfo, error) {
	ti := &db.TableInfo{Ref: ref, RowEstimate: -1}
	p, err := t.c.scanKeys(ctx, ref.Schema, db.KeyQuery{Pattern: ref.Name}, "", 20, false)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	types := map[string]bool{}
	for _, k := range p.Keys {
		types[k.Type] = true
		if k.Type != "hash" {
			continue
		}
		kc, err := t.c.ReadKey(ctx, ref.Schema, k.Key, "", "", 50)
		if err != nil {
			continue
		}
		for _, r := range kc.Rows {
			if f := str(r[0]); !seen[f] {
				seen[f] = true
				ti.Columns = append(ti.Columns, db.TableColumn{Name: f, Type: "hash field", Kind: db.KindText, Nullable: true})
			}
		}
	}
	ti.Extra = append(ti.Extra, [2]string{"Types", strings.Join(sortedKeys(types), ", ")})
	ti.Comment = "keys of type " + strings.Join(sortedKeys(types), ", ")
	return ti, nil
}

func (*catalog) DDL(context.Context, db.ObjectRef) (string, error) {
	return "", errors.New("keys have no definition")
}
func (*catalog) Completion(context.Context, db.ObjectRef) (map[string][]string, error) {
	return map[string][]string{}, nil
}
