package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// DeferAbove is the size in bytes above which the table view leaves a value
// on the server, reading it only when it is needed.
const DeferAbove = 8 << 10

// Deferred stands for a value left on the server because of its size. It is
// only a placeholder for display: writing it anywhere (exports, copies,
// edits) would lose the value, LoadCell reads the real one.
type Deferred struct {
	Size int64 // as reported by the server (compressed for some types)
}

func (d Deferred) String() string { return HumanBytes(d.Size) + " · not loaded" }

// SizeReader is implemented by dialects that can tell the size of a value
// without sending it to the client. SizeExpr returns the expression for
// column c, or "" when its values are always small (or can't be measured).
type SizeReader interface {
	SizeExpr(c TableColumn) string
}

// DeclaredLength is the length in a type such as varchar(20), 0 when there
// is none.
func DeclaredLength(typ string) int {
	i := strings.IndexByte(typ, '(')
	if i < 0 {
		return 0
	}
	j := strings.IndexAny(typ[i:], ",) ")
	if j < 0 {
		return 0
	}
	n, _ := strconv.Atoi(typ[i+1 : i+j])
	return n
}

// ShortText reports whether a character or binary type is declared too short
// to reach DeferAbove (at 4 bytes per character).
func ShortText(typ string) bool {
	n := DeclaredLength(typ)
	return n > 0 && n*4 <= DeferAbove
}

// DeferredBrowse is a browse query leaving the large values on the server.
type DeferredBrowse struct {
	SQL  string
	cols []TableColumn
	big  []int // columns that may be deferred: their sizes follow the columns
	// untyped: the driver tells the type of an expression from its first
	// value, not from the column it reads
	untyped bool
}

// BrowseDeferred is Browse with the values above DeferAbove replaced by
// Deferred; the statement must be read through Wrap. ok is false when it
// can't be done or is of no use: no known columns, no primary key to read
// the values with later, no column that can be large.
func (l *SQLLanguage) BrowseDeferred(ref ObjectRef, q BrowseQuery, primaryKey []string) (_ *DeferredBrowse, ok bool) {
	sr, isSR := l.D.(SizeReader)
	if !isSR || len(primaryKey) == 0 || len(q.Columns) == 0 {
		return nil, false
	}
	isKey := map[string]bool{}
	for _, k := range primaryKey {
		isKey[k] = true
	}
	cr, _ := l.D.(ColumnReader)
	b := &DeferredBrowse{cols: q.Columns}
	if u, ok := l.D.(interface{ ExprsUntyped() bool }); ok {
		b.untyped = u.ExprsUntyped()
	}
	list := make([]string, len(q.Columns))
	var sizes []string
	big := map[string]bool{}
	keys := 0
	for i, c := range q.Columns {
		name := l.D.Quote(c.Name)
		list[i] = name
		if isKey[c.Name] {
			keys++
			continue
		}
		if cr != nil {
			if e := cr.ReadExpr(c); e != "" {
				list[i] = e + " AS " + name
				continue
			}
		}
		size := sr.SizeExpr(c)
		if size == "" {
			continue
		}
		list[i] = fmt.Sprintf("CASE WHEN %s <= %d THEN %s END AS %s", size, DeferAbove, name, name)
		sizes = append(sizes, fmt.Sprintf("CASE WHEN %s > %d THEN %s END AS lumino_size_%d", size, DeferAbove, size, i))
		b.big = append(b.big, i)
		big[c.Name] = true
	}
	if keys != len(primaryKey) || len(b.big) == 0 {
		return nil, false
	}
	order := make([]string, len(q.Sort))
	for i, k := range q.Sort {
		order[i] = l.D.Quote(k.Field)
		if big[k.Field] {
			// the bare name would be the CASE of the select list
			order[i] = l.D.Qualified(ref) + "." + order[i]
		}
		if k.Desc {
			order[i] += " DESC"
		} else {
			order[i] += " ASC"
		}
	}
	rest, found := strings.CutPrefix(l.D.SelectAll(ref, q.Filter, strings.Join(order, ", ")), "SELECT * ")
	if !found {
		return nil, false
	}
	b.SQL = "SELECT " + strings.Join(append(list, sizes...), ", ") + " " + rest
	return b, true
}

// Wrap turns the cursor of b.SQL into one with the columns of the relation.
func (b *DeferredBrowse) Wrap(res Result) (Result, error) {
	cols := res.Columns()
	if len(cols) != len(b.cols)+len(b.big) {
		return nil, fmt.Errorf("%d columns instead of %d", len(cols), len(b.cols)+len(b.big))
	}
	r := &deferredResult{Result: res, b: b, cols: append([]Column(nil), cols[:len(b.cols)]...), text: map[int]bool{}}
	for _, i := range b.big {
		c, tc := &r.cols[i], b.cols[i]
		untyped := b.untyped && tc.Kind != KindOther
		r.text[i] = untyped && (tc.Kind == KindText || tc.Kind == KindJSON)
		if untyped || c.Kind == KindOther {
			c.Kind = tc.Kind
		}
		if untyped || c.DBType == "" {
			t, _, _ := strings.Cut(tc.Type, "(")
			c.DBType = strings.ToUpper(strings.TrimSpace(t))
		}
	}
	return r, nil
}

type deferredResult struct {
	Result
	b    *DeferredBrowse
	cols []Column
	text map[int]bool // text columns of untyped expressions
}

func (r *deferredResult) Columns() []Column { return r.cols }

func (r *deferredResult) Fetch(ctx context.Context, n int) ([]Row, bool, error) {
	rows, more, err := r.Result.Fetch(ctx, n)
	nc := len(r.cols)
	for k, row := range rows {
		for j, i := range r.b.big {
			if s := row[nc+j]; s != nil {
				// decimal text on Oracle
				f, _ := strconv.ParseFloat(FormatValue(s, KindInt), 64)
				row[i] = Deferred{Size: int64(f)}
			} else if v, ok := row[i].([]byte); ok && r.text[i] {
				row[i] = string(v)
			}
		}
		rows[k] = row[:nc:nc]
	}
	return rows, more, err
}

// errRowGone is returned for a deferred value whose row can't be found.
var errRowGone = errors.New("the row no longer exists or its key changed: reload the table")

// LoadCell reads one value of the row identified by its primary key.
func (l *SQLLanguage) LoadCell(ctx context.Context, s Session, ref ObjectRef, key []ColValue, column string) (any, error) {
	if len(key) == 0 {
		return nil, errors.New("no primary key")
	}
	// the condition that edits find the row with, dialect quirks included
	q, args := BuildChange(l.D, ref, Change{Op: OpDelete, Key: key}, false)
	where, ok := strings.CutPrefix(q, "DELETE ")
	if !ok || !strings.HasPrefix(where, "FROM ") {
		return nil, ErrNotSupported
	}
	res, err := s.Execute(ctx, "SELECT "+l.D.Quote(column)+" "+where, args...)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var rows []Row
	for more := true; more && len(rows) < 2; {
		var got []Row
		if got, more, err = res.Fetch(ctx, 2-len(rows)); err != nil {
			return nil, err
		}
		rows = append(rows, got...)
	}
	switch {
	case len(rows) == 0:
		return nil, errRowGone
	case len(rows) > 1: // NULL keys (SQLite), inherited tables (PostgreSQL)
		return nil, errors.New("several rows have this primary key")
	case len(rows[0]) != 1:
		return nil, fmt.Errorf("%d columns instead of 1", len(rows[0]))
	}
	return rows[0][0], nil
}

// DeferredLanguage is implemented by languages that can browse a relation
// leaving its large values on the server.
type DeferredLanguage interface {
	BrowseDeferred(ref ObjectRef, q BrowseQuery, primaryKey []string) (*DeferredBrowse, bool)
	LoadCell(ctx context.Context, s Session, ref ObjectRef, key []ColValue, column string) (any, error)
}

var _ DeferredLanguage = (*SQLLanguage)(nil)
