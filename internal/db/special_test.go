package db

import (
	"strings"
	"testing"
)

func special(t *testing.T, l Language, k SpecialKind, c TableColumn, insert bool) any {
	t.Helper()
	v, err := SpecialValue(l, k, c, insert)
	if err != nil {
		t.Fatalf("%s of %s: %v", k, c.Name, err)
	}
	return v
}

func TestSpecialValues(t *testing.T) {
	ref := ObjectRef{Name: "t"}
	key := []ColValue{{Column: "id", Kind: KindInt, Value: int64(1)}}
	ts := TableColumn{Name: "at", Type: "timestamp", Kind: KindTimestamp, Nullable: true, Default: "now()"}
	lang := func(id string) *SQLLanguage {
		return NewSQLLanguage(&BaseDialect{ID: id, QuoteL: `"`, QuoteR: `"`, Params: ParamQuestion})
	}
	for _, c := range []struct {
		dialect string
		kind    SpecialKind
		insert  bool
		want    string
	}{
		{"postgres", SpecialDefault, false, "UPDATE t SET at = DEFAULT WHERE id = 1"},
		{"postgres", SpecialNow, false, "UPDATE t SET at = LOCALTIMESTAMP WHERE id = 1"},
		{"mysql", SpecialNow, true, "INSERT INTO t (a, at) VALUES (5, CURRENT_TIMESTAMP(6))"},
		{"mysql", SpecialDefault, true, "INSERT INTO t (a) VALUES (5)"},
		{"sqlite", SpecialDefault, false, "UPDATE t SET at = (now()) WHERE id = 1"},
		{"sqlserver", SpecialNow, false, "UPDATE t SET at = SYSDATETIME() WHERE id = 1"},
	} {
		l := lang(c.dialect)
		v := ColValue{Column: "at", Kind: ts.Kind, Value: special(t, l, c.kind, ts, c.insert)}
		ch := Change{Op: OpUpdate, Key: key, Values: []ColValue{v}}
		if c.insert {
			ch = Change{Op: OpInsert, Values: []ColValue{{Column: "a", Kind: KindInt, Value: int64(5)}, v}}
		}
		if got := l.RenderChange(ref, ch); got != c.want {
			t.Errorf("%s: %s", c.dialect, got)
		}
		// never bound, never quoted as text
		if q, args := BuildChange(l.D, ref, ch, false); strings.Contains(q, "'") || len(args) != strings.Count(q, "?") {
			t.Errorf("%s: %s %v", c.dialect, q, args)
		}
	}
	// a row of defaults only
	all := Change{Op: OpInsert, Values: []ColValue{{Column: "at", Value: special(t, lang("mysql"), SpecialDefault, ts, true)}}}
	if got := lang("mysql").RenderChange(ref, all); got != "INSERT INTO t (at) VALUES (DEFAULT)" {
		t.Error(got)
	}
	all.Values[0].Value = special(t, lang("sqlite"), SpecialDefault, ts, true)
	if got := lang("sqlite").RenderChange(ref, all); got != "INSERT INTO t DEFAULT VALUES" {
		t.Error(got)
	}
	// refused with a reason
	for _, c := range []struct {
		dialect string
		kind    SpecialKind
		col     TableColumn
		insert  bool
	}{
		{"postgres", SpecialNow, TableColumn{Kind: KindText, Type: "text"}, false},
		{"postgres", SpecialDefault, TableColumn{Generated: "a + 1"}, true},
		{"mysql", SpecialDefault, TableColumn{AutoIncr: true}, false},
		{"sqlite", SpecialDefault, TableColumn{}, false},
		{"clickhouse", SpecialDefault, ts, false},
		{"cql", SpecialDefault, ts, true},
	} {
		if v, err := SpecialValue(lang(c.dialect), c.kind, c.col, c.insert); err == nil {
			t.Errorf("%s %s: %v accepted", c.dialect, c.kind, v)
		}
	}
}

func TestEditValueVector(t *testing.T) {
	// MariaDB reads vectors as VARBINARY
	b := []byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0x3f}
	if v, err := EditValue(b, KindBytes, KindVector); err != nil || v != "[1,0.5]" {
		t.Errorf("%#v %v", v, err)
	}
	if v, err := EditValue(b[:3], KindBytes, KindVector); err == nil {
		t.Errorf("not a vector: %#v", v)
	}
}
