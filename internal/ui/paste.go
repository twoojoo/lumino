package ui

import (
	"encoding/csv"
	"strings"
	"unicode/utf8"

	"github.com/twoojoo/lumino/internal/db"
)

// clipCell is a cell read from the clipboard: text, or the value itself when
// it was copied from a grid of Lumino.
type clipCell struct {
	text  string
	typed bool
	value any
	kind  db.Kind
}

// clipTable is the table read from the clipboard. header holds the column
// names when they were copied too.
type clipTable struct {
	header []string
	rows   [][]clipCell
}

func (t clipTable) width() int {
	w := 0
	for _, r := range t.rows {
		w = max(w, len(r))
	}
	return w
}

// gridClip remembers the last cells copied from a grid: the text of the
// clipboard can't tell NULL from an empty string.
type gridClip struct {
	text   string
	cols   []db.Column
	rows   [][]any
	header bool
}

func (c *gridClip) table() clipTable {
	var t clipTable
	if c.header {
		for _, x := range c.cols {
			t.header = append(t.header, x.Name)
		}
	}
	for _, row := range c.rows {
		var r []clipCell
		for i, v := range row {
			r = append(r, clipCell{typed: true, value: v, kind: c.cols[i].Kind})
		}
		t.rows = append(t.rows, r)
	}
	return t
}

// parseClipboard reads tabular text: tab-separated (spreadsheets) when it
// has a tab, comma or semicolon separated when at least two lines have the
// same number of fields, otherwise one value per line. A single line with
// commas is one value ("Rossi, Mario").
func parseClipboard(text string) clipTable {
	text = strings.TrimSuffix(normalizeNewlines(strings.TrimPrefix(text, "\ufeff")), "\n")
	if text == "" {
		return clipTable{rows: [][]clipCell{{{}}}}
	}
	recs := splitTabs(text)
	if !strings.Contains(text, "\t") {
		for _, sep := range []rune{',', ';'} {
			if r, ok := splitCSV(text, sep); ok {
				recs = r
				break
			}
		}
	}
	t := clipTable{}
	for _, rec := range recs {
		row := make([]clipCell, len(rec))
		for i, s := range rec {
			row[i].text = s
		}
		t.rows = append(t.rows, row)
	}
	return t
}

func splitCSV(text string, sep rune) ([][]string, bool) {
	r := csv.NewReader(strings.NewReader(text))
	r.Comma = sep // FieldsPerRecord 0: every line as the first one
	recs, err := r.ReadAll()
	return recs, err == nil && len(recs) > 1 && len(recs[0]) > 1
}

// splitTabs splits tab-separated text. A field is quoted only when the
// closing quote ends it: text like 5" or "a" b stays as it is.
func splitTabs(s string) [][]string {
	var rows [][]string
	var row []string
	for {
		field, rest, sep := cutField(s)
		row = append(row, field)
		if sep != '\t' {
			rows = append(rows, row)
			row = nil
		}
		if sep == 0 {
			return rows
		}
		s = rest
	}
}

// cutField returns the first field of s, what follows its separator and the
// separator (0 at the end).
func cutField(s string) (field, rest string, sep byte) {
	if strings.HasPrefix(s, `"`) {
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] != '"' {
				b.WriteByte(s[i])
				continue
			}
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			switch {
			case i+1 == len(s):
				return b.String(), "", 0
			case s[i+1] == '\t' || s[i+1] == '\n':
				return b.String(), s[i+2:], s[i+1]
			}
			break // not a quoted field
		}
	}
	i := strings.IndexAny(s, "\t\n")
	if i < 0 {
		return s, "", 0
	}
	return s[:i], s[i+1:], s[i]
}

// takeHeader moves the first row to the header when it names columns.
func (t *clipTable) takeHeader(cols []db.Column) {
	if t.header != nil || len(t.rows) < 2 {
		return
	}
	var names []string
	for _, c := range t.rows[0] {
		if c.typed || colNamed(cols, c.text) < 0 {
			return
		}
		names = append(names, c.text)
	}
	t.header, t.rows = names, t.rows[1:]
}

// colNamed is the index of a column (exact name first), -1 = none.
func colNamed(cols []db.Column, name string) int {
	for i, c := range cols {
		if c.Name == name {
			return i
		}
	}
	for i, c := range cols {
		if name != "" && strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// shorten cuts s for a status message.
func shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
