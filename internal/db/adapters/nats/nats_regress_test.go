package nats

import (
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

// The configuration shown is the one saved again: texts must not change.
func TestConfigKeepsTexts(t *testing.T) {
	in := `{"description":"[ prod ] orders","metadata":{"note":"a [ b"},"subjects":["a","b"],"sources":[{"name":"S","subject_transforms":[{"src":"a [ b","dest":"c"}]}]}`
	m, err := parseConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	want := marshal(m)
	s, err := showConfig(m)
	if err != nil {
		t.Fatal(err)
	}
	again, err := readConfig(s)
	if err != nil || marshal(again) != want {
		t.Fatalf("%s\ngot  %s\nwant %s\n%v", s, marshal(again), want, err)
	}
	if !strings.Contains(s, `"subjects": ["a", "b"]`) {
		t.Error(s)
	}
}

// Sequence 0 means "from the last acknowledged message" to the server, not
// the start.
func TestSetPositionZero(t *testing.T) {
	if s, err := (*conn)(nil).LogStatement("setPosition", "S", "c", "0"); err == nil {
		t.Errorf("accepted: %s", s)
	}
	if s, err := (*conn)(nil).LogStatement("setPosition", "S", "c", "1"); err != nil || s != "consumer reset S c --seq 1" {
		t.Error(s, err)
	}
}

// Messages copied as commands keep their headers, except the ones that are
// orders to the server.
func TestInsertTextHeaders(t *testing.T) {
	row := func(h any) db.Row { return db.Row{int64(1), nil, "a.b", "-x", h} }
	for _, x := range []struct {
		h    any
		want string
	}{
		{nil, "pub -- a.b -x"},
		{headersJSON([][2]string{{"A", "1"}, {"A", "2"}, {"B", "x y"}, {"Nats-Rollup", "all"}, {"KV-Operation", "PURGE"}}), "pub -H A:1 -H A:2 -H 'B:x y' -- a.b -x"},
	} {
		got := Language().InsertText(db.ObjectRef{}, messageCols(), row(x.h))
		if got != x.want {
			t.Errorf("got %s, want %s", got, x.want)
		}
	}
}

// A long history of big values is cut from the oldest one on.
func TestCutHistory(t *testing.T) {
	var out []db.KeyRevision
	size := 0
	for _, n := range []int64{10, 10, 10, 10, 35} {
		size = cutHistory(out, size+int(n), 40)
		out = append(out, db.KeyRevision{Size: n, Value: "v"})
	}
	kept := 0
	for _, r := range out {
		if !r.Cut {
			kept += int(r.Size)
		}
	}
	if kept != 35 || size != 35 {
		t.Fatalf("%d bytes kept, %d counted: %+v", kept, size, out)
	}
}
