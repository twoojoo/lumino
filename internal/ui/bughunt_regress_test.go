package ui

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
)

// TestOneLineKeepsStrings: joining a formatted document must not change the
// strings in it (the text is edited and saved).
func TestOneLineKeepsStrings(t *testing.T) {
	if got, want := oneLine("{\n  a: \"two  spaces \",\n  b: {\n    c: 1\n  }\n}"), "{ a: \"two  spaces \", b: { c: 1 } }"; got != want {
		t.Errorf("%s\nwant %s", got, want)
	}
}

// TestSingleLineStaysSingle: nothing adds a second, invisible line to a filter.
func TestSingleLineStaysSingle(t *testing.T) {
	e := regressEditor("id = 1")
	e.SingleLine = true
	press(e, "D", key.ModShortcut)
	if e.Text() != "id = 1" {
		t.Errorf("duplicate line: %q", e.Text())
	}
	e.SetText("")
	e.pasteText("id = 1\r\nAND name = 'x'\r\n")
	if e.Text() != "id = 1 AND name = 'x'" {
		t.Errorf("paste: %q", e.Text())
	}
}

func TestExportJSONUniqueNames(t *testing.T) {
	cols := textCols("a", "a", "a_2")
	var b strings.Builder
	if err := writeRows(&b, "json", cols, [][]any{{"1", "2", "3"}}, nil, db.ObjectRef{}, true); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]string
	if err := json.Unmarshal([]byte(b.String()), &rows); err != nil || len(rows[0]) != 3 {
		t.Errorf("%v: %s", err, b.String())
	}
}

// fullDisk takes some bytes, then fails.
type fullDisk struct{ left int }

func (d *fullDisk) Write(b []byte) (int, error) {
	if d.left -= len(b); d.left < 0 {
		return 0, errors.New("disk full")
	}
	return len(b), nil
}

// TestExportStopsOnWriteError: an export doesn't read the rest of the table
// after a failed write.
func TestExportStopsOnWriteError(t *testing.T) {
	for _, f := range []string{"csv", "json", "insert", "markdown"} {
		rw, err := newRowWriter(&fullDisk{left: 1000}, f, textCols("a"), nil, db.ObjectRef{Name: "t"}, true)
		if err != nil {
			t.Fatal(err)
		}
		row := []any{strings.Repeat("x", 100000)}
		for i := 0; err == nil; i++ {
			if i > 10 {
				t.Fatalf("%s: the failed write was not reported", f)
			}
			err = rw.write(row)
		}
	}
}
