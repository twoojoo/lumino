package db

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// SpecialKind is a value computed by the server when a row is saved.
type SpecialKind int

const (
	SpecialDefault SpecialKind = iota // the default of the column
	SpecialNow                        // the current date and/or time
)

func (k SpecialKind) String() string {
	if k == SpecialNow {
		return "NOW()"
	}
	return "DEFAULT"
}

// Special is a pending value the server computes: SQL is the expression
// written in the statement, already chosen for the column and the dialect
// ("" = only by leaving the column out of an insert). Values come from
// SpecialValue only: text typed by the user is never an expression.
type Special struct {
	Kind SpecialKind
	SQL  string
}

func (s Special) String() string { return s.Kind.String() }

// SpecialLanguage is implemented by languages whose edits accept special
// values. The error tells the user why column c doesn't take one.
type SpecialLanguage interface {
	SpecialValue(k SpecialKind, c TableColumn, insert bool) (any, error)
}

// SpecialValue is the value of a cell of column c set to k, in a new row
// (insert) or in an existing one.
func SpecialValue(l Language, k SpecialKind, c TableColumn, insert bool) (any, error) {
	sl, ok := l.(SpecialLanguage)
	if !ok {
		return nil, fmt.Errorf("%s has no %s value", l.Display(), k)
	}
	if Computed(c) {
		return nil, errors.New("the column is computed by the database")
	}
	return sl.SpecialValue(k, c, insert)
}

// SpecialValue implements SpecialLanguage.
func (l *SQLLanguage) SpecialValue(k SpecialKind, c TableColumn, insert bool) (any, error) {
	if k == SpecialNow {
		e := nowExpr(l.D.Name(), c)
		if e == "" {
			return nil, fmt.Errorf("NOW() needs a date or time column (this one is %s)", strings.ToLower(c.Type))
		}
		return Special{Kind: k, SQL: e}, nil
	}
	name := l.D.Name()
	switch name {
	case "cql":
		return nil, errors.New("Cassandra columns have no defaults")
	case "trino":
		return nil, errors.New("DEFAULT is not available here")
	}
	if insert {
		s := Special{Kind: k}
		if name != "sqlite" && name != "clickhouse" {
			s.SQL = "DEFAULT" // when no other column has a value
		}
		return s, nil
	}
	switch {
	case c.AutoIncr:
		return nil, errors.New("the database numbers this column only in new rows")
	case name == "clickhouse":
		return nil, errors.New("ClickHouse can't set an existing row to DEFAULT")
	case name != "sqlite":
		return Special{Kind: k, SQL: "DEFAULT"}, nil
	case c.Default != "": // no DEFAULT keyword: the declared expression
		return Special{Kind: k, SQL: "(" + c.Default + ")"}, nil
	case c.Nullable:
		return Special{Kind: k, SQL: "NULL"}, nil
	}
	return nil, errors.New("the column has no default")
}

// nowExpr is the current date/time of the server for column c ("" = not a
// date or time column).
func nowExpr(dialect string, c TableColumn) string {
	typ := strings.ToLower(c.Type)
	byKind := func(date, tm, ts, tz string) string {
		switch c.Kind {
		case KindDate:
			return date
		case KindTime:
			return tm
		case KindTimestamp:
			return ts
		case KindTimestampTZ:
			return tz
		}
		return ""
	}
	switch dialect {
	case "mysql", "mariadb", "tidb":
		return byKind("CURRENT_DATE", "CURRENT_TIME(6)", "CURRENT_TIMESTAMP(6)", "CURRENT_TIMESTAMP(6)")
	case "sqlserver":
		return byKind("CAST(SYSDATETIME() AS date)", "CAST(SYSDATETIME() AS time)", "SYSDATETIME()", "SYSDATETIMEOFFSET()")
	case "oracle":
		if typ == "date" { // date and time, shown as a timestamp
			return "SYSDATE"
		}
		return byKind("SYSDATE", "", "SYSTIMESTAMP", "SYSTIMESTAMP")
	case "sqlite": // UTC, like the usual DEFAULT CURRENT_TIMESTAMP
		return byKind("CURRENT_DATE", "CURRENT_TIME", "CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP")
	case "clickhouse":
		return byKind("today()", "", "now64(9)", "now64(9)")
	case "cql":
		if typ == "timeuuid" {
			return "now()"
		}
		return byKind("currentDate()", "currentTime()", "currentTimestamp()", "currentTimestamp()")
	case "trino":
		return ""
	}
	return byKind("CURRENT_DATE", "LOCALTIME", "LOCALTIMESTAMP", "CURRENT_TIMESTAMP")
}

// resolveSpecials turns the special values of a change into expressions; a
// DEFAULT leaves its column out of an insert, unless nothing else is left
// (not every database can insert a row without columns).
func resolveSpecials(ch Change) Change {
	has := false
	for _, v := range ch.Values {
		if _, ok := v.Value.(Special); ok {
			has = true
		}
	}
	if !has {
		return ch
	}
	var out, dropped []ColValue
	for _, v := range ch.Values {
		s, ok := v.Value.(Special)
		if !ok {
			out = append(out, v)
			continue
		}
		v.Value = Raw(s.SQL)
		if ch.Op == OpInsert && s.Kind == SpecialDefault {
			if s.SQL != "" {
				dropped = append(dropped, v)
			}
			continue
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		out = dropped
	}
	ch.Values = out
	return ch
}

// Computed reports whether column c only takes values from the database:
// generated columns and the row versions of SQL Server.
func Computed(c TableColumn) bool {
	t := strings.ToLower(c.Type)
	return c.Generated != "" || c.Kind == KindBytes && (t == "timestamp" || t == "rowversion")
}

// ServerAssigned reports whether the database gives new rows their value of
// column c: computed and auto-increment columns.
func ServerAssigned(c TableColumn) bool { return Computed(c) || c.AutoIncr }

// EditValue converts a fetched value (of kind from) to the value an edit
// writes in a column of kind to, as if its text had been typed there.
func EditValue(v any, from, to Kind) (any, error) { return editValue(v, from, to, ParseValue) }

// EditTyped is EditValue with the text read by ParseTyped.
func EditTyped(l Language, v any, from, to Kind) (any, error) {
	return editValue(v, from, to, func(s string, k Kind) (any, error) { return ParseTyped(l, s, k) })
}

// ParseTyped is ParseValue with what the dialect of l knows about times: the
// zone they are shown in, the ones that are no days (infinity, zero dates).
func ParseTyped(l Language, s string, k Kind) (any, error) {
	if k == KindDate || k == KindTimestamp || k == KindTimestampTZ {
		if d, ok := SQLDialect(l); ok {
			if p, ok := d.(interface {
				ParseSpecialTime(string, Kind) (string, bool)
			}); ok {
				if v, ok := p.ParseSpecialTime(strings.TrimSpace(s), k); ok {
					return v, nil
				}
			}
		}
	}
	return ParseValueIn(s, k, TypedZone(l))
}

func editValue(v any, from, to Kind, parse func(string, Kind) (any, error)) (any, error) {
	switch v.(type) {
	case nil:
		return nil, nil
	case Deferred, Special:
		return nil, errors.New("not a value")
	case int64, uint64, float64:
		if from == to || to == KindOther { // SQLite columns without a type keep the one of the value
			return v, nil
		}
	case string, bool, time.Time:
		if from == to {
			return v, nil
		}
	case []byte:
		if from == to && to == KindBytes || to == KindOther {
			return v, nil
		}
		if from == KindBytes && to == KindVector { // MariaDB: reported as VARBINARY
			if s, ok := VectorFromFloat32LE(v.([]byte)); ok {
				return s, nil
			}
		}
	}
	return parse(FormatValue(v, from), to)
}
