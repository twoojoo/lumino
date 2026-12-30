package dbtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
)

// specialValues checks DEFAULT and NOW() in new and existing rows: what
// SpecialValue accepts must be a statement the server runs, the rest must
// be refused before reaching it.
func specialValues(t *testing.T, ctx context.Context, conn db.Conn, tg *Target) {
	caps, d, lang := conn.Caps(), db.DialectOf(conn), conn.Language()
	if !caps.Insert || d == nil {
		t.Skip("needs SQL inserts")
	}
	s := session(t, conn)
	table := func(name string) *db.TableInfo {
		info, err := conn.Catalog().Table(ctx, tg.ref(name))
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	column := func(info *db.TableInfo, name string) db.TableColumn {
		for _, c := range info.Columns {
			if strings.EqualFold(c.Name, name) {
				return c
			}
		}
		t.Fatalf("no column %s", name)
		return db.TableColumn{}
	}
	apply := func(name string, ch db.Change) {
		t.Helper()
		if _, err := db.Apply(ctx, s, conn, tg.ref(name), []db.Change{ch}); err != nil {
			q, _ := db.BuildChange(d, tg.ref(name), ch, true)
			t.Fatalf("%s: %v", q, err)
		}
		waitEventual(tg)
	}
	key := func(id int64) []db.ColValue {
		return []db.ColValue{{Column: tg.id("id"), Kind: db.KindInt, Value: id}}
	}
	cell := func(name, col string, id int64) any {
		t.Helper()
		cols, row := readRow(t, ctx, s, d, tg, name, fmt.Sprintf("%s = %d", d.Quote(tg.id("id")), id))
		return row[colIndex(cols, col)]
	}
	recent := func(what string, c db.TableColumn, v any) {
		t.Helper()
		got, ok := v.(time.Time)
		if !ok {
			var err error
			if got, err = db.ParseTime(db.FormatValue(v, c.Kind), c.Kind); err != nil {
				t.Errorf("%s: %s (%s) is %#v", what, c.Name, c.Type, v)
				return
			}
		}
		if c.Kind == db.KindTime {
			return // any time of the day
		}
		// wall clocks may be in another time zone, dates start at midnight
		if d := time.Since(got); d < -15*time.Hour || d > 39*time.Hour {
			t.Errorf("%s: %s (%s) is %v, not the current time", what, c.Name, c.Type, got)
		}
	}
	// what an existing row accepts depends on the database; a refusal needs
	// a reason
	special := func(k db.SpecialKind, c db.TableColumn, insert bool) (any, bool) {
		t.Helper()
		v, err := db.SpecialValue(lang, k, c, insert)
		if err != nil && err.Error() == "" {
			t.Errorf("%s on %s refused without a reason", k, c.Name)
		}
		return v, err == nil
	}

	// a text column takes no date
	cust := table("customers")
	if _, ok := special(db.SpecialNow, column(cust, "name"), true); ok {
		t.Error("NOW() accepted in a text column")
	}

	created := column(cust, "created_at")
	newRow := func(id int64, v any) {
		t.Helper()
		apply("customers", db.Change{Op: db.OpInsert, Values: append(key(id),
			db.ColValue{Column: tg.id("name"), Kind: db.KindText, Value: "special"},
			db.ColValue{Column: tg.id("email"), Kind: db.KindText, Value: fmt.Sprintf("special%d@example.com", id)},
			db.ColValue{Column: created.Name, Kind: created.Kind, Value: v})})
	}
	ids := []int64{}
	if v, ok := special(db.SpecialNow, created, true); ok {
		ids = append(ids, 9200)
		newRow(9200, v)
		recent("new row, NOW()", created, cell("customers", created.Name, 9200))
	} else if d.Name() != "trino" {
		t.Error("NOW() refused in a new row")
	}
	if v, ok := special(db.SpecialDefault, created, true); ok {
		ids = append(ids, 9201)
		newRow(9201, v)
		if got := cell("customers", created.Name, 9201); created.Default != "" {
			recent("new row, DEFAULT", created, got)
		} else if got != nil {
			t.Errorf("new row without default: %#v", got)
		}
	}
	if caps.Update && len(ids) > 0 {
		old, err := db.ParseValue("2001-02-03 04:05:06", created.Kind)
		if err != nil {
			t.Fatal(err)
		}
		set := func(v any) {
			t.Helper()
			apply("customers", db.Change{Op: db.OpUpdate, Key: key(9200), Values: []db.ColValue{{Column: created.Name, Kind: created.Kind, Value: v}}})
		}
		for _, k := range []db.SpecialKind{db.SpecialNow, db.SpecialDefault} {
			v, ok := special(k, created, false)
			if !ok || k == db.SpecialDefault && created.Default == "" {
				continue
			}
			set(old)
			set(v)
			recent("existing row, "+k.String(), created, cell("customers", created.Name, 9200))
		}
	}
	if caps.Delete {
		for _, id := range ids {
			apply("customers", db.Change{Op: db.OpDelete, Key: key(id)})
		}
	}

	// constant defaults: order_items.qty is 1
	qty := column(table("order_items"), "qty")
	if v, ok := special(db.SpecialDefault, qty, true); ok && qty.Default != "" {
		ik := []db.ColValue{{Column: tg.id("order_id"), Kind: db.KindInt, Value: int64(1)}, {Column: tg.id("line_no"), Kind: db.KindInt, Value: int64(98)}}
		check := func(what string) {
			t.Helper()
			cols, row := readRow(t, ctx, s, d, tg, "order_items", d.Quote(tg.id("order_id"))+" = 1 AND "+d.Quote(tg.id("line_no"))+" = 98")
			if got := db.FormatValue(row[colIndex(cols, qty.Name)], db.KindInt); got != "1" {
				t.Errorf("%s: qty %q, want 1", what, got)
			}
		}
		apply("order_items", db.Change{Op: db.OpInsert, Values: append(append([]db.ColValue{}, ik...),
			db.ColValue{Column: tg.id("sku"), Kind: db.KindText, Value: "S"}, db.ColValue{Column: qty.Name, Kind: qty.Kind, Value: v})})
		check("new row, DEFAULT")
		if v, ok := special(db.SpecialDefault, qty, false); ok && caps.Update {
			for _, v := range []any{int64(5), v} {
				apply("order_items", db.Change{Op: db.OpUpdate, Key: ik, Values: []db.ColValue{{Column: qty.Name, Kind: qty.Kind, Value: v}}})
			}
			check("existing row, DEFAULT")
		}
		if caps.Delete {
			apply("order_items", db.Change{Op: db.OpDelete, Key: ik})
		}
	}

	// NOW() in every date and time type
	if !caps.Update {
		return
	}
	for _, c := range table("all_types").Columns {
		v, ok := special(db.SpecialNow, c, false)
		if !ok || c.PrimaryKeyNo > 0 {
			continue
		}
		set := func(v any) {
			apply("all_types", db.Change{Op: db.OpUpdate, Key: key(1), Values: []db.ColValue{{Column: c.Name, Kind: c.Kind, Value: v}}})
		}
		set(v)
		recent("NOW()", c, cell("all_types", c.Name, 1))
		if c.Nullable {
			set(nil)
		}
	}
}

// duplicateRow writes every sample of all_types in a row, copies it to a new
// one the way the grid does (values as read from the server) and compares.
func duplicateRow(t *testing.T, ctx context.Context, conn db.Conn, tg *Target) {
	caps, d := conn.Caps(), db.DialectOf(conn)
	if !caps.Insert || !caps.Update || d == nil {
		t.Skip("needs SQL updates")
	}
	s := session(t, conn)
	ref := tg.ref("all_types")
	info, err := conn.Catalog().Table(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	idc := tg.id("id")
	key := func(id int64) []db.ColValue { return []db.ColValue{{Column: idc, Kind: db.KindInt, Value: id}} }
	apply := func(ch db.Change) {
		t.Helper()
		if _, err := db.Apply(ctx, s, conn, ref, []db.Change{ch}); err != nil {
			q, _ := db.BuildChange(d, ref, ch, true)
			t.Fatalf("%s: %v", q, err)
		}
		waitEventual(tg)
	}
	up := db.Change{Op: db.OpUpdate, Key: key(1)}
	for _, c := range info.Columns {
		lc := strings.ToLower(c.Name)
		sample, ok := tg.Samples[lc]
		if !ok {
			sample = defaultSamples[lc]
		}
		if sample == "" || sample == "-" || c.PrimaryKeyNo > 0 {
			continue
		}
		v, err := db.ParseValue(sample, c.Kind)
		if err != nil {
			t.Fatal(err)
		}
		up.Values = append(up.Values, db.ColValue{Column: c.Name, Kind: c.Kind, Value: v})
	}
	apply(up)
	cols, row := readRow(t, ctx, s, d, tg, "all_types", d.Quote(idc)+" = 1")
	ins := db.Change{Op: db.OpInsert, Values: key(9300)}
	for _, c := range info.Columns {
		if c.PrimaryKeyNo > 0 || db.ServerAssigned(c) {
			continue
		}
		i := colIndex(cols, c.Name)
		v, err := db.EditValue(row[i], cols[i].Kind, c.Kind)
		if err != nil {
			t.Errorf("%s (%s, kind %s/%s): %#v can't be copied: %v", c.Name, c.Type, c.Kind, cols[i].Kind, row[i], err)
			continue
		}
		ins.Values = append(ins.Values, db.ColValue{Column: c.Name, Kind: c.Kind, Value: v})
	}
	apply(ins)
	_, dup := readRow(t, ctx, s, d, tg, "all_types", d.Quote(idc)+" = 9300")
	for i, c := range cols {
		if strings.EqualFold(c.Name, idc) {
			continue
		}
		if tc := info.Columns; i < len(tc) && db.ServerAssigned(tc[i]) {
			continue
		}
		if a, b := db.FormatValue(row[i], c.Kind), db.FormatValue(dup[i], c.Kind); a != b || (row[i] == nil) != (dup[i] == nil) {
			t.Errorf("%s (%s): %q copied as %q", c.Name, c.DBType, a, b)
		}
	}
	if caps.Delete {
		apply(db.Change{Op: db.OpDelete, Key: key(9300)})
	}
}

// followForeignKeys filters the referenced table by the values of a row, as
// the grid does to follow a foreign key.
func followForeignKeys(t *testing.T, ctx context.Context, conn db.Conn, tg *Target) {
	d, lang := db.DialectOf(conn), conn.Language()
	if d == nil {
		t.Skip("needs SQL")
	}
	info, err := conn.Catalog().Table(ctx, tg.ref("orders"))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.ForeignKeys) == 0 {
		t.Skip("no foreign keys")
	}
	s := session(t, conn)
	cols, row := readRow(t, ctx, s, d, tg, "orders", d.Quote(tg.id("id"))+" = 1")
	for _, fk := range info.ForeignKeys {
		cond := ""
		for i, c := range fk.Columns {
			j := colIndex(cols, c)
			cond = lang.AndFilter(cond, lang.EqualsFilter(fk.RefColumns[i], row[j], cols[j].Kind))
		}
		q, err := lang.Browse(fk.RefTable, db.BrowseQuery{Filter: cond})
		if err != nil {
			t.Fatal(err)
		}
		if _, rows, err := Query(ctx, s, q); err != nil || len(rows) != 1 {
			t.Errorf("%s: %d rows, want 1 (%v)", q, len(rows), err)
		}
	}
}
