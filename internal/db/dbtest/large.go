package dbtest

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/twoojoo/lumino/internal/db"
)

// largeValues checks that browsing without the large values returns the same
// rows as the plain query, and that the values left out can be read.
func largeValues(t *testing.T, ctx context.Context, conn db.Conn, tg *Target) {
	lang, ok := conn.Language().(db.DeferredLanguage)
	if !ok {
		t.Skip("not a SQL database")
	}
	ref := tg.ref("all_types")
	info, err := conn.Catalog().Table(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	id := tg.id("id")
	q := db.BrowseQuery{Columns: info.Columns, Sort: []db.SortKey{{Field: id}}}
	b, ok := lang.BrowseDeferred(ref, q, info.PrimaryKey)
	if !ok {
		t.Skip("large values are not left on the server")
	}
	s := session(t, conn)
	plain, err := conn.Language().Browse(ref, q)
	if err != nil {
		t.Fatal(err)
	}
	browse := func(b *db.DeferredBrowse) ([]db.Column, []db.Row) {
		t.Helper()
		res, err := s.Execute(ctx, b.SQL)
		if err != nil {
			t.Fatalf("%v\n%s", err, b.SQL)
		}
		defer res.Close()
		if res, err = b.Wrap(res); err != nil {
			t.Fatal(err)
		}
		rows, _, err := res.Fetch(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return res.Columns(), rows
	}
	wantCols, want, err := Query(ctx, s, plain)
	if err != nil {
		t.Fatal(err)
	}
	cols, rows := browse(b)
	if len(want) == 0 || !reflect.DeepEqual(rows, want) {
		t.Errorf("rows differ from the plain query:\n%v\n%v", rows, want)
	}
	for i, c := range cols {
		if w := wantCols[i]; c.Name != w.Name || c.Kind != w.Kind {
			t.Errorf("column %d: %s %v, want %s %v", i, c.Name, c.Kind, w.Name, w.Kind)
		}
	}

	big := strings.Repeat("0123456789 àè ", 3000) // fits a MySQL TEXT
	for i, c := range info.Columns {
		if c.Name != tg.id("c_text") && c.Name != tg.id("c_json") && c.Name != tg.id("c_bytes") {
			continue
		}
		if _, ok := lang.BrowseDeferred(ref, db.BrowseQuery{Columns: []db.TableColumn{info.Columns[0], c}}, info.PrimaryKey); !ok {
			continue // always small
		}
		var v any = big
		switch c.Kind {
		case db.KindJSON:
			// random enough not to be compressed below the limit
			var sb strings.Builder
			sb.WriteString(`{"a": [0`)
			for n := uint32(1); sb.Len() < 200000; {
				n = n*1664525 + 1013904223
				sb.WriteString(", " + db.FormatValue(int64(n), db.KindInt))
			}
			v = sb.String() + "]}"
		case db.KindBytes:
			v = []byte(big)
		}
		key := []db.ColValue{{Column: id, Kind: db.KindInt, Value: want[0][0]}}
		set := func(v any) {
			t.Helper()
			ch := db.Change{Op: db.OpUpdate, Key: key, Values: []db.ColValue{{Column: c.Name, Kind: c.Kind, Value: v}}}
			if _, err := db.Apply(ctx, s, conn, ref, []db.Change{ch}); err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
		}
		set(v)
		sorted := q
		if c.Kind == db.KindText && conn.Info().ID != "oracle" { // no ORDER BY on LOBs
			sorted.Sort = []db.SortKey{{Field: c.Name}, {Field: id}}
		}
		b, _ := lang.BrowseDeferred(ref, sorted, info.PrimaryKey)
		_, rows := browse(b)
		found := false
		for _, r := range rows {
			if !reflect.DeepEqual(r[0], want[0][0]) {
				continue
			}
			found = true
			d, ok := r[i].(db.Deferred)
			if !ok || d.Size <= db.DeferAbove {
				t.Errorf("%s: %T %.50v instead of a deferred value", c.Name, r[i], r[i])
			}
		}
		if !found {
			t.Errorf("%s: row not found", c.Name)
		}
		got, err := lang.LoadCell(ctx, s, ref, key, c.Name)
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
		} else if c.Kind != db.KindJSON && !reflect.DeepEqual(got, v) || len(db.FormatValue(got, c.Kind)) < 40000 {
			t.Errorf("%s: loaded %T of %d characters", c.Name, got, len(db.FormatValue(got, c.Kind)))
		}
		set(want[0][i])
	}
	if _, err := lang.LoadCell(ctx, s, ref, []db.ColValue{{Column: id, Kind: db.KindInt, Value: int64(-12345)}}, tg.id("c_text")); err == nil {
		t.Error("value of a missing row loaded")
	}
}
