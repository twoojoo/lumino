package site

import (
	"html/template"
	"strings"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// highlight renders an example script as HTML with the token classes of
// style.css. The examples write SQL keywords in upper case, so no dialect
// (which needs an open connection) is involved.
func highlight(driver, text string) template.HTML {
	o := &sqlx.Options{}
	switch driver {
	case "postgres", "cockroachdb":
		o.DollarQuotes, o.NestedComments = true, true
	case "mysql", "mariadb", "tidb":
		o.Backticks, o.HashComments, o.BackslashEscape = true, true, true
	case "clickhouse":
		o.Backticks = true
	case "sqlserver":
		o.Brackets = true
	case "cassandra":
		o.SlashComments = true
	case "mongodb":
		o.SlashComments, o.DoubleQuoteStrings = true, true
	}
	toks := sqlx.Tokens(text, o)
	var b strings.Builder
	pos := 0
	for i, t := range toks {
		b.WriteString(template.HTMLEscapeString(text[pos:t.Start]))
		pos = t.End
		s := template.HTMLEscapeString(text[t.Start:t.End])
		class := ""
		switch t.Kind {
		case sqlx.TComment:
			class = "c"
		case sqlx.TString:
			class = "s"
		case sqlx.TNumber:
			class = "n"
		case sqlx.TParam:
			class = "p"
		case sqlx.TWord:
			w := text[t.Start:t.End]
			switch {
			case driver != "mongodb" && len(w) > 1 && w == strings.ToUpper(w):
				class = "k"
			case i+1 < len(toks) && text[toks[i+1].Start] == '(':
				class = "f"
			}
		}
		if class == "" {
			b.WriteString(s)
		} else {
			b.WriteString(`<i class="` + class + `">` + s + `</i>`)
		}
	}
	b.WriteString(template.HTMLEscapeString(text[pos:]))
	return template.HTML(b.String())
}
