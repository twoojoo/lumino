package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ChangeOp is a grid edit operation.
type ChangeOp int

const (
	OpInsert ChangeOp = iota
	OpUpdate
	OpDelete
)

func (o ChangeOp) String() string {
	switch o {
	case OpInsert:
		return "insert"
	case OpUpdate:
		return "update"
	}
	return "delete"
}

// ColValue is a column value of a change.
type ColValue struct {
	Column string
	Type   string // declared type, "" = not known
	Kind   Kind
	Value  any // nil = NULL
}

// Change is one row edit. Key identifies the row (primary key columns and
// their original values); Values are the inserted or updated columns.
type Change struct {
	Op     ChangeOp
	Key    []ColValue
	Values []ColValue
}

// Raw is a value rendered verbatim into the statement (never bound): a
// validated literal for types a driver can't bind from text.
type Raw string

// ChangeBuilder is implemented by dialects whose DML differs from the
// standard (ClickHouse mutations, Cassandra).
type ChangeBuilder interface {
	BuildChange(ref ObjectRef, ch Change, literal bool) (string, []any)
}

// ValueWrapper is implemented by dialects that convert some edited values
// on the server (e.g. text to a vector).
type ValueWrapper interface {
	WrapValue(k Kind, expr string) string
}

// BuildChange renders a change as a statement with bind parameters, or,
// with literal, as a self-contained statement for previews.
func BuildChange(d Dialect, ref ObjectRef, ch Change, literal bool) (string, []any) {
	ch = resolveSpecials(ch)
	if cb, ok := d.(ChangeBuilder); ok {
		return cb.BuildChange(ref, ch, literal)
	}
	return StandardChange(d, ref, ch, literal)
}

// StandardChange renders INSERT/UPDATE/DELETE in standard SQL.
func StandardChange(d Dialect, ref ObjectRef, ch Change, literal bool) (string, []any) {
	var args []any
	wrap := func(k Kind, expr string) string { return expr }
	if w, ok := d.(ValueWrapper); ok {
		wrap = w.WrapValue
	}
	val := func(cv ColValue) string {
		if r, ok := cv.Value.(Raw); ok {
			return string(r)
		}
		if cv.Value == nil {
			return "NULL"
		}
		if literal {
			return wrap(cv.Kind, d.Literal(cv.Value, cv.Kind))
		}
		args = append(args, bindValue(cv))
		return wrap(cv.Kind, d.Placeholder(len(args)))
	}
	var b strings.Builder
	table := d.Qualified(ref)
	switch ch.Op {
	case OpInsert:
		cols := make([]string, len(ch.Values))
		vals := make([]string, len(ch.Values))
		for i, cv := range ch.Values {
			cols[i] = d.Quote(cv.Column)
			vals[i] = val(cv)
		}
		if len(cols) == 0 {
			fmt.Fprintf(&b, "INSERT INTO %s DEFAULT VALUES", table)
		} else {
			fmt.Fprintf(&b, "INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(cols, ", "), strings.Join(vals, ", "))
		}
		return b.String(), args
	case OpUpdate:
		sets := make([]string, len(ch.Values))
		for i, cv := range ch.Values {
			sets[i] = d.Quote(cv.Column) + " = " + val(cv)
		}
		fmt.Fprintf(&b, "UPDATE %s SET %s WHERE %s", table, strings.Join(sets, ", "), KeyWhere(d, ch.Key, val))
	case OpDelete:
		fmt.Fprintf(&b, "DELETE FROM %s WHERE %s", table, KeyWhere(d, ch.Key, val))
	}
	return b.String(), args
}

// bindValue is the value bound for cv. A time typed with an offset in a
// column without time zone is written as reviewed, without the offset: a
// driver converting to its own zone (MySQL) must find nothing to convert.
func bindValue(cv ColValue) any {
	t, ok := cv.Value.(time.Time)
	if !ok || cv.Kind != KindDate && cv.Kind != KindTimestamp || t.Location() == time.UTC || t.Location().String() != "" {
		return cv.Value
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// KeyWhere renders the row identification predicate.
func KeyWhere(d Dialect, key []ColValue, val func(ColValue) string) string {
	conds := make([]string, len(key))
	for i, cv := range key {
		if cv.Value == nil {
			conds[i] = d.Quote(cv.Column) + " IS NULL"
		} else {
			conds[i] = equals(d, cv, val(cv))
		}
	}
	return strings.Join(conds, " AND ")
}

// equals compares the column of cv with val, the expression of its value.
func equals(d Dialect, cv ColValue, val string) string {
	col := d.Quote(cv.Column)
	if e, ok := d.(interface {
		Equals(col, val string, cv ColValue) string
	}); ok {
		if s := e.Equals(col, val, cv); s != "" {
			return s
		}
	}
	return col + " = " + val
}

// ApplyResult reports one applied change.
type ApplyResult struct {
	Change   int // index in the batch
	Affected int64
	SQL      string
}

// ApplyChanges executes a batch of changes on a session in a transaction
// (unless the session already has one open, in which case the caller owns
// commit/rollback). Updates and deletes must touch exactly one row,
// otherwise everything is rolled back. Databases without transactions
// apply changes one by one and stop at the first failure, returning the
// ones applied with the error.
func ApplyChanges(ctx context.Context, s Session, caps Capabilities, d Dialect, ref ObjectRef, changes []Change) ([]ApplyResult, error) {
	var out []ApplyResult
	own, sp := false, false
	if caps.Transactions && !s.TxActive() {
		if err := s.Begin(ctx); err != nil {
			return nil, err
		}
		own = true
	} else if caps.Transactions {
		// the caller's transaction: a savepoint undoes this batch alone
		if r, err := s.Execute(ctx, savepointSQL(d, "save")); err == nil {
			r.Close()
			sp = true
		}
	}
	fail := func(err error) ([]ApplyResult, error) {
		ctx := context.WithoutCancel(ctx) // undone also when cancelled
		switch {
		case own:
			_ = s.Rollback(ctx)
		case caps.Transactions && !s.TxActive():
			// the database ended the transaction: the error says it
		case sp:
			if r, e := s.Execute(ctx, savepointSQL(d, "rollback")); e == nil {
				r.Close()
			} else {
				err = fmt.Errorf("%w (and rolling back to the savepoint failed: %v; earlier rows of this batch are still in your open transaction)", err, e)
			}
		case caps.Transactions:
			err = fmt.Errorf("%w (earlier rows of this batch are still in your open transaction)", err)
		default:
			// no transactions: the changes before the failure stay applied
			return out, err
		}
		return nil, err
	}
	for i, ch := range changes {
		q, args := BuildChange(d, ref, ch, false)
		res, err := s.Execute(ctx, q, args...)
		if err != nil {
			return fail(fmt.Errorf("%s row %d: %w", ch.Op, i+1, err))
		}
		n := res.RowsAffected()
		res.Close()
		if ch.Op != OpInsert && n >= 0 && n != 1 && caps.Transactions {
			if n == 0 {
				return fail(fmt.Errorf("%s row %d: no row matched (it was changed or deleted by someone else); nothing was saved", ch.Op, i+1))
			}
			return fail(fmt.Errorf("%s row %d: %d rows matched the key; nothing was saved", ch.Op, i+1, n))
		}
		out = append(out, ApplyResult{Change: i, Affected: n, SQL: q})
	}
	if own {
		if err := s.Commit(ctx); err != nil {
			return nil, err
		}
	}
	if sp {
		if q := savepointSQL(d, "release"); q != "" {
			if r, err := s.Execute(ctx, q); err == nil {
				r.Close()
			}
		}
	}
	return out, nil
}

// Apply applies grid edits on a session of c: natively when the session
// implements ChangeApplier, otherwise as SQL statements (ApplyChanges).
func Apply(ctx context.Context, s Session, c Conn, ref ObjectRef, changes []Change) ([]ApplyResult, error) {
	if ca, ok := s.(ChangeApplier); ok {
		return ca.ApplyChanges(ctx, ref, changes)
	}
	d := DialectOf(c)
	if d == nil {
		return nil, fmt.Errorf("%s: %w", c.Info().Name, ErrNotSupported)
	}
	return ApplyChanges(ctx, s, c.Caps(), d, ref, changes)
}

// savepointSQL returns the statement for a savepoint step (save, rollback,
// release; "" when the dialect has no release).
func savepointSQL(d Dialect, step string) string {
	const name = "lumino_apply"
	if d.Name() == "sqlserver" {
		switch step {
		case "save":
			return "SAVE TRANSACTION " + name
		case "rollback":
			return "ROLLBACK TRANSACTION " + name
		}
		return ""
	}
	switch step {
	case "save":
		return "SAVEPOINT " + name
	case "rollback":
		return "ROLLBACK TO SAVEPOINT " + name
	}
	if d.Name() == "oracle" {
		return ""
	}
	return "RELEASE SAVEPOINT " + name
}
