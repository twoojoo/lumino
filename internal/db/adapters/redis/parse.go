package redis

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// The console language is the one of redis-cli: a command per line,
// arguments separated by spaces, "…" with \n \t \xHH escapes and '…' with
// \' only. Additions: lines starting with # are comments, and a quoted
// argument can span lines (Lua scripts).

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

var errQuotes = errors.New(`unbalanced quotes: close the quote, with a space after it (write a literal quote as "\"" or '\'')`)

// argSpan is an argument with its offsets in the statement.
type argSpan struct {
	val        string
	start, end int
	quoted     bool
}

// parseArgs splits a command into its arguments.
func parseArgs(s string) ([]argSpan, error) {
	var out []argSpan
	i := 0
	for {
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			return out, nil
		}
		start := i
		var b strings.Builder
		quoted := false
		for i < len(s) && !isSpace(s[i]) {
			c := s[i]
			if c != '"' && c != '\'' {
				b.WriteByte(c)
				i++
				continue
			}
			quoted = true
			end := closing(s, i)
			if end < 0 || end+1 < len(s) && !isSpace(s[end+1]) {
				return out, errQuotes
			}
			unescape(&b, s[i+1:end], c)
			i = end + 1
		}
		out = append(out, argSpan{b.String(), start, i, quoted})
	}
}

// closing returns the offset of the quote closing the one at i, or -1.
func closing(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch {
		case s[j] == q:
			return j
		case s[j] == '\\' && (q == '"' || j+1 < len(s) && s[j+1] == '\''):
			j++
		}
	}
	return -1
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func unescape(b *strings.Builder, s string, q byte) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		if q == '\'' {
			if s[i+1] == '\'' {
				i++
			}
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == 'x' && i+3 < len(s) {
			h, ok1 := hexVal(s[i+2])
			l, ok2 := hexVal(s[i+3])
			if ok1 && ok2 {
				b.WriteByte(h<<4 | l)
				i += 3
				continue
			}
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'a':
			b.WriteByte('\a')
		default:
			b.WriteByte(s[i])
		}
	}
}

// argValues parses a statement (comment lines dropped).
func argValues(stmt string) ([]string, error) {
	spans, err := parseArgs(stripComments(stmt))
	if err != nil {
		return nil, err
	}
	out := make([]string, len(spans))
	for i, a := range spans {
		out[i] = a.val
	}
	return out, nil
}

// stripComments drops the comment lines before a command.
func stripComments(s string) string {
	for {
		t := strings.TrimLeft(s, " \t\r\n\v\f")
		if !strings.HasPrefix(t, "#") {
			return s
		}
		i := strings.IndexByte(t, '\n')
		if i < 0 {
			return ""
		}
		s = t[i+1:]
	}
}

// quoteArg writes an argument so that it parses back to the same bytes.
func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	plain := s[0] != '#' && utf8.ValidString(s)
	if plain {
		for _, r := range s {
			if r == '"' || r == '\'' || r == '\\' || unicode.IsSpace(r) || !unicode.IsPrint(r) {
				plain = false
				break
			}
		}
	}
	if plain {
		return s
	}
	// JSON and the like read better in single quotes
	if utf8.ValidString(s) && !strings.ContainsAny(s, `'\`) && strings.IndexFunc(s, func(r rune) bool { return r != ' ' && !unicode.IsPrint(r) }) < 0 {
		return "'" + s + "'"
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteByte(s[i])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == utf8.RuneError && w == 1 || r != ' ' && !unicode.IsPrint(r):
			for _, c := range []byte(s[i : i+w]) {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
		default:
			b.WriteString(s[i : i+w])
		}
		i += w
	}
	b.WriteByte('"')
	return b.String()
}

// command renders a command line.
func command(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = quoteArg(a)
	}
	return strings.Join(q, " ")
}

// scan walks a script reporting its commands and comments.
func scan(s string, stmt, comment func(start, end int)) {
	i := 0
	dead := map[byte]bool{} // quotes that are not closed in the rest of the text
	for i < len(s) {
		if isSpace(s[i]) {
			i++
			continue
		}
		start := i
		if s[i] == '#' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			if comment != nil {
				comment(start, i)
			}
			continue
		}
		for i < len(s) && s[i] != '\n' {
			c := s[i]
			if (c == '"' || c == '\'') && !dead[c] {
				end := closing(s, i)
				if end < 0 {
					dead[c] = true
				} else if end+1 == len(s) || isSpace(s[end+1]) || !strings.Contains(s[i:end], "\n") {
					i = end
				}
			}
			i++
		}
		end := i
		for end > start && isSpace(s[end-1]) {
			end--
		}
		if stmt != nil {
			stmt(start, end)
		}
	}
}

func split(script string) []sqlx.Statement {
	var out []sqlx.Statement
	scan(script, func(a, z int) { out = append(out, sqlx.Statement{Text: script[a:z], Start: a, End: z}) }, nil)
	return out
}

// lexState is the state at the end of a line: the quote still open.
type lexState struct{ quote byte }

func isNumber(s string) bool {
	digits := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits = true
		case c == '.' || (c == '-' || c == '+') && i == 0:
		default:
			return false
		}
	}
	return digits
}

// lexLine tokenizes a line: the command (and the subcommand) are words,
// the arguments strings, numbers or plain text.
func lexLine(line string, st lexState) ([]sqlx.Token, lexState) {
	var out []sqlx.Token
	add := func(k sqlx.TokKind, a, z int) {
		if z > a {
			out = append(out, sqlx.Token{Kind: k, Start: a, End: z})
		}
	}
	i, n := 0, 0 // offset, argument number
	container := false
	if st.quote != 0 {
		j := closeFrom(line, 0, st.quote)
		if j < 0 {
			add(sqlx.TString, 0, len(line))
			return out, st
		}
		add(sqlx.TString, 0, j+1)
		i, n = j+1, 2
	}
	for i < len(line) {
		start := i
		if isSpace(line[i]) {
			for i < len(line) && isSpace(line[i]) {
				i++
			}
			add(sqlx.TSpace, start, i)
			continue
		}
		if n == 0 && line[i] == '#' {
			add(sqlx.TComment, i, len(line))
			return out, lexState{}
		}
		quoted := false
		for i < len(line) && !isSpace(line[i]) {
			if c := line[i]; c == '"' || c == '\'' {
				quoted = true
				j := closeFrom(line, i+1, c)
				if j < 0 {
					add(sqlx.TString, start, len(line))
					return out, lexState{c}
				}
				i = j
			}
			i++
		}
		w := line[start:i]
		switch {
		case quoted && n > 0:
			add(sqlx.TString, start, i)
		case n == 0 || n == 1 && container:
			container = n == 0 && containers[strings.ToLower(w)]
			add(sqlx.TWord, start, i)
		case isNumber(w):
			add(sqlx.TNumber, start, i)
		case n > 1 && options[w]:
			add(sqlx.TWord, start, i)
		default:
			add(sqlx.TQuotedIdent, start, i)
		}
		n++
	}
	return out, lexState{}
}

func closeFrom(s string, i int, q byte) int {
	for ; i < len(s); i++ {
		switch {
		case s[i] == q:
			return i
		case s[i] == '\\' && (q == '"' || i+1 < len(s) && s[i+1] == '\''):
			i++
		}
	}
	return -1
}

// options are argument keywords (highlighted when upper case).
var options = set(`AGGREGATE ALPHA ANY ASC ASYNC BEFORE AFTER BLOCK BY BYLEX BYSCORE CH COUNT DESC EX EXAT FIELDS FNX FXX
	FULL FREQ GET GROUP GROUPBY GT IDLE IDLETIME INCR INDENT JUSTID KEEPTTL KEYS LEFT LEN LIMIT LT MATCH MAX MAXLEN MIN
	MINID MKSTREAM NOACK NOCONTENT NOMKSTREAM NX ON PERSIST PREFIX PX PXAT REDUCE REPLACE RETURN REV RIGHT SCHEMA SORTBY STORE
	STREAMS SUM SYNC TIME TYPE USAGE VALUES WEIGHTS WITHSCORE WITHSCORES WITHVALUES WITHCOORD WITHDIST XX NUMERIC TEXT TAG
	SORTABLE VECTOR PARAMS DIALECT LOAD APPLY FILTER AS`)

func tokens(text string) []sqlx.Token {
	var out []sqlx.Token
	st := lexState{}
	off := 0
	for {
		line, rest, more := strings.Cut(text[off:], "\n")
		var ts []sqlx.Token
		ts, st = lexLine(line, st)
		for _, t := range ts {
			out = append(out, sqlx.Token{Kind: t.Kind, Start: t.Start + off, End: t.End + off})
		}
		if !more {
			return out
		}
		off = len(text) - len(rest)
		out = append(out, sqlx.Token{Kind: sqlx.TSpace, Start: off - 1, End: off})
	}
}
