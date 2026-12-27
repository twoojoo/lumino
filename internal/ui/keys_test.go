package ui

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/twoojoo/lumino/internal/db"
)

func TestNatLess(t *testing.T) {
	in := []string{"user:10", "user:9", "a", "user:1:x", "user:1", "user:01", "b2", "b10", ""}
	slices.SortFunc(in, func(a, b string) int {
		switch {
		case natLess(a, b):
			return -1
		case natLess(b, a):
			return 1
		}
		return 0
	})
	if got := strings.Join(in, " "); got != " a b2 b10 user:01 user:1 user:1:x user:9 user:10" {
		t.Fatalf("%q", got)
	}
}

func TestDecodeValue(t *testing.T) {
	const text = `{"a": [1, 2]}`
	var gz, zl bytes.Buffer
	g := gzip.NewWriter(&gz)
	_, _ = g.Write([]byte(text))
	g.Close()
	z := zlib.NewWriter(&zl)
	_, _ = z.Write([]byte(text))
	z.Close()
	enc, _ := zstd.NewWriter(nil)
	for _, x := range []struct {
		name string
		v    any
		want string
	}{
		{"gzip", gz.Bytes(), `"a"`},
		{"zlib", zl.Bytes(), `"a"`},
		{"zstd", enc.EncodeAll([]byte(text), nil), `"a"`},
		{"MessagePack", []byte("\x82\xa4name\xa3Ada\xa3age\x24"), `"Ada"`},
	} {
		name, got, ok := decodeValue(x.v)
		if !ok || !strings.EqualFold(name, x.name) || !strings.Contains(got, x.want) {
			t.Errorf("%s: %q %q %v", x.name, name, got, ok)
		}
	}
	// ordinary values are not decoded, truncated ones neither
	for _, v := range []any{"hello", text, nil, int64(5), []byte{0, 1, 2}, []byte("x"), gz.Bytes()[:12], []byte{}, "\x1f\x8b"} {
		if name, got, ok := decodeValue(v); ok {
			t.Errorf("%v decoded as %s: %q", v, name, got)
		}
	}
	// a small value that expands beyond the limit stops there
	var bomb bytes.Buffer
	b := gzip.NewWriter(&bomb)
	zeros := make([]byte, 1<<20)
	for range 64 {
		_, _ = b.Write(zeros)
	}
	b.Close()
	if _, got, _ := decodeValue(bomb.Bytes()); len(got) > 32<<20 {
		t.Fatalf("%d bytes", len(got))
	}
}

func TestParsePayload(t *testing.T) {
	names, vals := parsePayload(`{"z": "1", "a": {"b": 2}, "n": 5, "z": "2"}`)
	if strings.Join(names, "") != "zan" || vals["z"] != "2" || vals["a"] != `{"b": 2}` || vals["n"] != "5" {
		t.Fatalf("%v %v", names, vals)
	}
	for _, s := range []string{"", "[1]", "x", `"s"`} {
		if n, _ := parsePayload(s); n != nil {
			t.Fatalf("%q: %v", s, n)
		}
	}
	if !looksJSON(`{"a":1}`) || !looksJSON(" [1] ") || looksJSON("{a}") || looksJSON("12") || looksJSON([]byte("{}")) {
		t.Fatal("looksJSON")
	}
}

// TestMessageList: rows stay on their message while others arrive, are
// dropped or filtered.
func TestMessageList(t *testing.T) {
	m := newMsgList(&App{}, true, textCols("id"), func(m *db.Message) []any { return []any{m.ID} })
	msg := func(id, p string) db.Message { return db.Message{ID: id, Payload: p} }
	m.set([]db.Message{msg("1", `{"a":"x"}`), msg("2", `{"b":"y"}`)})
	if m.Rows() != 2 || m.Value(0, 0) != "2" || m.Value(0, 1) != nil || m.Value(0, 2) != "y" || m.Value(1, 1) != "x" {
		t.Fatalf("%v %v", m.cols, m.shown)
	}
	m.grid.SelectCell(1, 0)
	m.add([]db.Message{msg("3", `{"c":"z"}`)})
	if s := m.selected(); len(s) != 1 || s[0].ID != "1" {
		t.Fatalf("selection moved: %v", s)
	}
	m.filter.SetText("Y")
	m.refilter()
	if m.Rows() != 1 || m.Value(0, 0) != "2" {
		t.Fatal("filter")
	}
	m.add([]db.Message{msg("4", `{"b":"yy"}`), msg("5", `{"b":"n"}`)})
	if m.Rows() != 2 {
		t.Fatal("filter on new messages")
	}
	m.filter.SetText("")
	m.refilter()
	many := make([]db.Message, maxMessages)
	for i := range many {
		many[i] = msg("m", "{}")
	}
	m.add(many)
	if len(m.msgs) != maxMessages || m.Rows() != maxMessages || len(m.parsed) != maxMessages || m.dropped != 5 {
		t.Fatalf("%d %d %d %d", len(m.msgs), m.Rows(), len(m.parsed), m.dropped)
	}
	m.newest = false
	if m.Value(0, 0) != "m" {
		t.Fatal("oldest first")
	}
}
