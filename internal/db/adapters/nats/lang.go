package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/cmdlang"
	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// language is the command language of the console (commands.go).
type language struct{ c *conn } // c nil = not connected

var (
	_ db.Language     = (*language)(nil)
	_ db.ArgCompleter = (*language)(nil)
	_ db.CostlyReads  = (*language)(nil)
	_ db.ArgLanguage  = (*language)(nil)
)

// Language returns the console language (it needs no connection).
func Language() db.Language { return &language{} }

func (*language) Name() string    { return "nats" }
func (*language) Display() string { return "NATS commands" }
func (*language) Fence() string   { return "nats" }

var words = &cmdlang.Words{
	Container: func(n int, w string) bool {
		w = strings.ToLower(w)
		if g, ok := groups[w]; ok {
			w = g
		}
		// "nats" and "server request" are followed by a command too
		return n == 0 && (w == "nats" || containers[w]) || n == 1 && (containers[w] || w == "request")
	},
	Option: func(_ int, w string) bool { return len(w) > 1 && w[0] == '-' },
}

func (*language) LexLine(line string, st db.LexState) ([]sqlx.Token, db.LexState) {
	s, _ := st.(cmdlang.State)
	return words.LexLine(line, s)
}
func (*language) Tokens(text string) []sqlx.Token { return words.Tokens(text) }

func (*language) Keywords() map[string]bool {
	m := map[string]bool{}
	for w := range vocabulary {
		m[strings.ToUpper(w)] = true
	}
	for _, c := range commands {
		for _, f := range c.flags {
			for _, n := range f.names() {
				m[strings.ToUpper(n)] = true
			}
		}
	}
	return m
}
func (*language) Functions() []string { return nil }
func (*language) Types() []string     { return nil }
func (*language) LineComment() string { return "#" }

func (*language) Args(stmt string) ([]string, error) { return argValues(stmt) }
func (*language) Join(args []string) string          { return command(args...) }

func (*language) Split(script string) []sqlx.Statement { return cmdlang.Split(script) }
func (*language) Terminate(stmt string) string         { return strings.TrimSpace(stmt) }

func (*language) Classify(stmt string) db.StmtKind {
	args, err := argValues(stmt)
	if err != nil {
		return db.StmtWrite // never sent, but be conservative
	}
	return classify(args)
}

// CostlyRead: a subscription waits for messages, and counts as a listener
// for whoever publishes.
func (*language) CostlyRead(stmt string) string {
	if args, err := argValues(stmt); err == nil {
		if c, _ := find(args); c != nil && c.path == "sub" {
			return "sub receives the live messages of the applications, and publishers see a listener while it runs"
		}
	}
	return ""
}

func (*language) CompletionContext(string, int) db.CompletionContext { return db.CompletionContext{} }
func (*language) QuoteIdent(name string) string                      { return cmdlang.Quote(name) }

// Browse reads what an object holds.
func (*language) Browse(ref db.ObjectRef, q db.BrowseQuery) (string, error) {
	f := strings.TrimSpace(q.Filter)
	switch ref.Type {
	case db.ObjBucket:
		if f != "" {
			return command("kv", "ls", ref.Name, f), nil
		}
		return command("kv", "ls", ref.Name), nil
	case db.ObjBlobStore:
		return command("object", "ls", ref.Name), nil
	}
	args := []string{"stream", "view", ref.Name, "100", "--last"}
	if f != "" {
		args = append(args, "--subject", f)
	}
	return command(args...), nil
}

func (*language) Count(ref db.ObjectRef, _ string) (string, error) {
	switch ref.Type {
	case db.ObjBucket:
		return command("kv", "info", ref.Name), nil
	case db.ObjBlobStore:
		return command("object", "info", ref.Name), nil
	}
	return command("stream", "info", ref.Name), nil
}
func (*language) ValidateFilter(string) error              { return nil }
func (*language) EqualsFilter(string, any, db.Kind) string { return "" }
func (*language) AndFilter(_, cond string) string          { return cond }
func (*language) FilterHint() string                       { return "subject: orders.* events.>" }
func (*language) FilterLabel() string                      { return "Subject" }
func (*language) SortUnsupported() string                  { return "messages are in the order they were stored" }
func (*language) DisplayName(ref db.ObjectRef) string      { return ref.Name }
func (l *language) OpenTemplate(ref db.ObjectRef) string {
	s, _ := l.Browse(ref, db.BrowseQuery{})
	return s
}

func (*language) DropStatement(ref db.ObjectRef, truncate bool) (string, string, bool) {
	switch {
	case ref.Type == db.ObjStream && truncate:
		return command("stream", "purge", ref.Name), "Purge", true
	case truncate:
		return "", "", false
	case ref.Type == db.ObjStream:
		return command("stream", "rm", ref.Name), "Delete", true
	case ref.Type == db.ObjBucket:
		return command("kv", "del", ref.Name), "Delete", true
	case ref.Type == db.ObjBlobStore:
		return command("object", "del", ref.Name), "Delete", true
	}
	return "", "", false
}

func (*language) MenuLabels() (string, string) { return "Read in new console", "Command templates…" }

func (*language) Templates(ref db.ObjectRef, _ *db.TableInfo) string {
	n := cmdlang.Quote(ref.Name)
	switch ref.Type {
	case db.ObjBucket:
		return fmt.Sprintf(`kv info %[1]s
kv ls %[1]s
kv get %[1]s key
kv history %[1]s key
# kv put %[1]s key value
# kv create %[1]s key value
# kv del %[1]s key
# kv purge %[1]s key
`, n)
	case db.ObjBlobStore:
		return fmt.Sprintf("object info %[1]s\nobject ls %[1]s\nobject info %[1]s name\n# object del %[1]s name\n", n)
	}
	return fmt.Sprintf(`stream info %[1]s
stream subjects %[1]s
stream view %[1]s 100 --last
stream view %[1]s --since 1h --subject '>'
stream get %[1]s 1
consumer ls %[1]s
# pub subject 'body' -H name:value --jetstream
# consumer add %[1]s name --deliver new
# stream purge %[1]s --keep 1000
`, n)
}

func (*language) RenderChange(db.ObjectRef, db.Change) string { return "" }

// InsertText writes an exported row as a command: messages are published,
// keys are put.
func (*language) InsertText(ref db.ObjectRef, cols []db.Column, row db.Row) string {
	at := map[string]any{}
	for i, c := range cols {
		if i < len(row) {
			at[strings.ToLower(c.Name)] = row[i]
		}
	}
	bucket := ref.Name
	if bucket == "" {
		bucket = "BUCKET"
	}
	if k, ok := at["key"]; ok {
		if v, ok := at["value"]; ok && v != nil && printable(v) {
			return putStatement("put", bucket, str(k), v, nil)
		}
		return ""
	}
	s, ok1 := at["subject"]
	v, ok2 := at["payload"]
	if !ok1 || !ok2 || !printable(v) {
		return ""
	}
	hs, ok := headersOf(at["headers"])
	if !ok {
		return ""
	}
	if len(hs) == 0 {
		return (*conn)(nil).PublishStatement(str(s), str(v))
	}
	st, err := (*conn)(nil).MessageStatement(db.Message{Subject: str(s), Payload: v, Headers: hs}, false)
	if err != nil {
		return ""
	}
	return st
}

// headersOf reads what headersJSON wrote, without the headers that are
// orders to the server (LogTraits.Control).
func headersOf(v any) ([][2]string, bool) {
	if v == nil {
		return nil, true
	}
	var m map[string]any
	if json.Unmarshal([]byte(str(v)), &m) != nil {
		return nil, false
	}
	control := (*conn)(nil).LogTraits().Control
	var out [][2]string
	for _, k := range sortedKeys(m) {
		if slices.ContainsFunc(control, func(p string) bool { return strings.HasPrefix(k, p) }) {
			continue
		}
		l, many := m[k].([]any)
		if !many {
			l = []any{m[k]}
		}
		for _, x := range l {
			s, ok := x.(string)
			if !ok {
				return nil, false
			}
			out = append(out, [2]string{k, s})
		}
	}
	return out, true
}
func (*language) InsertFormat() (string, string) { return "NATS commands", "nats" }

func (*language) Explain(string) (string, error) { return "", db.ErrNotSupported }

// ColumnNames: the arguments may name sensitive keys and subjects.
func (*language) ColumnNames(stmt string) []string {
	args, err := argValues(stmt)
	if err != nil {
		return nil
	}
	c, n := find(args)
	if c == nil {
		return nil
	}
	return args[n:]
}

// ---- completion ----

func (l *language) CompleteArg(ctx context.Context, _, stmt string, caret int) ([]db.ArgItem, int) {
	caret = max(0, min(caret, len(stmt)))
	before := stmt[:caret]
	spans, err := cmdlang.ParseArgs(before)
	if err != nil || strings.HasPrefix(strings.TrimSpace(before), "#") {
		return nil, caret
	}
	n, start, prefix := len(spans), caret, ""
	if n > 0 && spans[n-1].End == caret {
		n--
		if start, prefix = spans[n].Start, spans[n].Val; spans[n].Quoted {
			return nil, caret
		}
	}
	args := make([]string, n)
	for i := range args {
		args[i] = spans[i].Val
	}
	c, used := find(args)
	if c == nil {
		return completeCommand(args), start
	}
	rest := args[used:]
	var pos []string
	var open *flag // waiting for its value
	for i, w := range rest {
		if len(w) > 1 && w[0] == '-' {
			if f := c.flag(w); f != nil && f.value != "" {
				if i == len(rest)-1 {
					open = f
				}
			}
			continue
		}
		if i > 0 {
			if f := c.flag(rest[i-1]); f != nil && f.value != "" {
				continue
			}
		}
		pos = append(pos, w)
	}
	var items []db.ArgItem
	if open != nil {
		switch {
		case strings.Contains(open.value, "|"):
			for _, v := range strings.Split(open.value, "|") {
				items = append(items, db.ArgItem{Label: v, Kind: "keyword"})
			}
		case strings.HasPrefix(open.value, "SUBJECT") && len(pos) > 0 && l.c != nil:
			items = l.names(ctx, "SUBJECT", pos, prefix)
		}
		return items, start
	}
	usage := strings.Fields(c.usage)
	if i := len(pos); !strings.HasPrefix(prefix, "-") && len(usage) > 0 {
		w := usage[min(i, len(usage)-1)]
		if i < len(usage) || strings.HasSuffix(w, "…") {
			items = l.names(ctx, strings.Trim(w, "[]…"), pos, prefix)
		}
	}
	for _, f := range c.flags {
		if f.name == force.name {
			continue
		}
		ns := f.names()
		d := f.help
		if f.value != "" {
			d = strings.TrimSpace(f.value + "  " + d)
		}
		items = append(items, db.ArgItem{Label: ns[len(ns)-1], Detail: d, Kind: "keyword"})
	}
	return items, start
}

// completeCommand offers the words that can follow.
func completeCommand(args []string) []db.ArgItem {
	if len(args) > 0 && strings.EqualFold(args[0], "nats") {
		args = args[1:]
	}
	path := strings.ToLower(strings.Join(args, " "))
	if g, ok := groups[path]; ok {
		path = g
	}
	var items []db.ArgItem
	seen := map[string]bool{}
	for _, c := range commands {
		rest := c.path
		if path != "" {
			var ok bool
			if rest, ok = strings.CutPrefix(c.path, path+" "); !ok {
				continue
			}
		}
		w, more, _ := strings.Cut(rest, " ")
		if seen[w] {
			continue
		}
		seen[w] = true
		d := strings.TrimSpace(c.usage + "  " + c.help)
		if more != "" {
			d = map[string]string{"stream": "streams and their messages", "consumer": "consumers of a stream", "kv": "key-value buckets", "object": "object stores",
				"server": "servers and connections", "account": "the account of the user"}[w]
		}
		items = append(items, db.ArgItem{Label: w, Detail: d, Kind: "function"})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Label < items[j].Label })
	return items
}

// names are the objects an argument can be; pos are the ones before it.
func (l *language) names(ctx context.Context, what string, pos []string, prefix string) []db.ArgItem {
	if l.c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var items []db.ArgItem
	add := func(name, detail string) {
		if name != "" && len(items) < 200 {
			q := cmdlang.Quote(name)
			items = append(items, db.ArgItem{Label: q, Detail: detail, Kind: "table", Insert: q})
		}
	}
	at := func(i int) string {
		if i < len(pos) {
			return pos[i]
		}
		return ""
	}
	switch what {
	case "STREAM", "BUCKET", "STORE":
		ss, _ := l.c.streams(ctx)
		for _, s := range ss {
			n := s.Config.Name
			switch {
			case what == "STREAM":
				add(n, strings.Join(s.Config.Subjects, " "))
			case what == "BUCKET" && isBucket(n):
				add(strings.TrimPrefix(n, kvStream), "bucket")
			case what == "STORE" && isStore(n):
				add(strings.TrimPrefix(n, objStream), "object store")
			}
		}
	case "CONSUMER":
		cs, _ := l.c.consumers(ctx, at(0))
		for _, c := range cs {
			add(c.Name, strings.Join(c.filters(), " "))
		}
	case "KEY", "KEYS":
		q := db.KeyQuery{}
		if prefix != "" {
			q.Pattern = prefix + "*"
		}
		p, _ := l.c.ScanKeys(ctx, at(0), q, "", 50)
		if rest, ok := strings.CutPrefix(p.Cursor, "c|"); ok {
			name, _, _ := strings.Cut(rest, "|")
			l.c.endScan(name)
		}
		for _, k := range p.Keys {
			add(k.Key, "key")
		}
	case "OBJECT":
		_ = l.c.ListBlobs(ctx, at(0), func(bs []db.Blob) error {
			for _, b := range bs {
				add(b.Name, db.HumanBytes(b.Size))
			}
			if len(items) >= 200 {
				return errors.New("enough")
			}
			return nil
		})
	case "SUBJECT":
		if len(pos) > 0 {
			ss, _ := l.c.stream(ctx, at(0))
			if ss != nil {
				for _, s := range ss.Config.Subjects {
					add(s, at(0))
				}
			}
			return items
		}
		ss, _ := l.c.streams(ctx)
		for _, s := range ss {
			if !isBucket(s.Config.Name) && !isStore(s.Config.Name) {
				for _, x := range s.Config.Subjects {
					add(x, "stream "+s.Config.Name)
				}
			}
		}
	case "REPORT":
		for _, r := range []string{"servers", "accounts", "jetstream", "replicas", "routes", "connections"} {
			add(r, "")
		}
	}
	return items
}
