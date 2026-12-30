package ui

import (
	"reflect"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

func TestParseClipboard(t *testing.T) {
	for _, c := range []struct {
		in   string
		want [][]string
	}{
		{"a", [][]string{{"a"}}},
		{"", [][]string{{""}}},
		{"a\tb\r\nc\td\r\n", [][]string{{"a", "b"}, {"c", "d"}}},
		{"a\t\nb\tc", [][]string{{"a", ""}, {"b", "c"}}},
		{"\"x\ny\"\t\"q \"\"z\"\"\"\n1\t2", [][]string{{"x\ny", `q "z"`}, {"1", "2"}}},
		{"5\"\t\"a\" b\t\"open", [][]string{{`5"`, `"a" b`, `"open`}}},
		{"a,b\nc,d", [][]string{{"a", "b"}, {"c", "d"}}},
		{"a;\"b;c\"\nd;e", [][]string{{"a", "b;c"}, {"d", "e"}}},
		{"Rossi, Mario", [][]string{{"Rossi, Mario"}}},
		{"one, two\nthree", [][]string{{"one, two"}, {"three"}}},
		{"1\n2\n3", [][]string{{"1"}, {"2"}, {"3"}}},
		{"a,b\t1\nc,d\t2", [][]string{{"a,b", "1"}, {"c,d", "2"}}},
	} {
		var got [][]string
		for _, r := range parseClipboard(c.in).rows {
			var row []string
			for _, x := range r {
				row = append(row, x.text)
			}
			got = append(got, row)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q", c.in, got)
		}
	}
}

func TestClipboardHeader(t *testing.T) {
	cols := []db.Column{{Name: "id"}, {Name: "Name"}}
	x := parseClipboard("name\tID\nann\t1")
	x.takeHeader(cols)
	if len(x.header) != 2 || len(x.rows) != 1 {
		t.Errorf("%+v", x)
	}
	for _, s := range []string{"name\tother\nann\t1", "name\tid"} {
		x := parseClipboard(s)
		x.takeHeader(cols)
		if x.header != nil {
			t.Errorf("%q: header %q", s, x.header)
		}
	}
}
