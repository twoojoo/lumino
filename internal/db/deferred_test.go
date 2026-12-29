package db

import "testing"

func TestBrowseDeferred(t *testing.T) {
	d := &BaseDialect{ID: "x", QuoteL: `"`, QuoteR: `"`, Fold: FoldLower}
	d.Size = func(c TableColumn) string {
		if c.Kind == KindJSON {
			return "size(" + d.Quote(c.Name) + ")"
		}
		return ""
	}
	l := &SQLLanguage{D: d}
	ref := ObjectRef{Schema: "s", Name: "t"}
	cols := []TableColumn{{Name: "id", Kind: KindInt}, {Name: "Doc", Kind: KindJSON}}
	b, ok := l.BrowseDeferred(ref, BrowseQuery{Columns: cols, Filter: "id > 1", Sort: []SortKey{{Field: "Doc", Desc: true}, {Field: "id"}}}, []string{"id"})
	want := `SELECT id, CASE WHEN size("Doc") <= 8192 THEN "Doc" END AS "Doc", CASE WHEN size("Doc") > 8192 THEN size("Doc") END AS lumino_size_1` +
		` FROM s.t WHERE id > 1 ORDER BY s.t."Doc" DESC, id ASC`
	if !ok || b.SQL != want {
		t.Errorf("got  %s\nwant %s", b.SQL, want)
	}
	for name, pk := range map[string][]string{"no key": nil, "hidden key": {"rowid"}, "only the key is large": {"Doc"}} {
		if _, ok := l.BrowseDeferred(ref, BrowseQuery{Columns: cols}, pk); ok {
			t.Errorf("%s: values deferred", name)
		}
	}
	for typ, short := range map[string]bool{"varchar(20)": true, "nvarchar(max)": false, "text": false, "varchar(8000)": false} {
		if ShortText(typ) != short {
			t.Errorf("ShortText(%s) = %v", typ, !short)
		}
	}
}
