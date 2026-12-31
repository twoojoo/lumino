package db

import (
	"slices"
	"strings"

	"github.com/twoojoo/lumino/internal/db/sqlx"
)

// StmtKind classifies a statement for safety policies.
type StmtKind int

const (
	StmtRead        StmtKind = iota // SELECT, SHOW, EXPLAIN…
	StmtSession                     // SET, USE: session settings only
	StmtTx                          // BEGIN, COMMIT, ROLLBACK, SAVEPOINT
	StmtWrite                       // INSERT, UPDATE … WHERE, CALL…
	StmtDDL                         // CREATE, ALTER, GRANT…
	StmtDestructive                 // DROP, TRUNCATE, DELETE/UPDATE without WHERE
)

func (k StmtKind) String() string {
	switch k {
	case StmtRead:
		return "read"
	case StmtSession:
		return "session"
	case StmtTx:
		return "transaction"
	case StmtWrite:
		return "write"
	case StmtDDL:
		return "DDL"
	}
	return "destructive"
}

// Modifies reports whether the statement can change data or schema.
func (k StmtKind) Modifies() bool { return k >= StmtWrite }

// Classify inspects a statement for the safety policies. It is
// deliberately conservative: unknown statements count as writes, and a
// read statement using a data-changing verb anywhere (SQL Server runs
// "SELECT 1 DELETE FROM t" as two statements) is a write. Words used as
// names (t.update, AS load, a column "lock" in a select list) are not verbs.
func Classify(stmt string, o *sqlx.Options) StmtKind {
	k, _ := classify(stmt, o)
	return k
}

// Unfiltered reports whether running stmt updates or deletes every row of a
// table: an UPDATE or DELETE without its own WHERE, wherever it is (CTEs,
// batches, EXPLAIN ANALYZE). DROP and TRUNCATE don't count: they say it.
func Unfiltered(stmt string, o *sqlx.Options) bool {
	_, all := classify(stmt, o)
	return all
}

// UnfilteredWriter is implemented by languages that can tell the statements
// changing a whole table.
type UnfilteredWriter interface {
	Unfiltered(stmt string) bool
}

// IsUnfiltered reports whether stmt updates or deletes every row (document)
// of a table (collection) because it has no condition.
func IsUnfiltered(l Language, stmt string) bool {
	u, ok := l.(UnfilteredWriter)
	return ok && u.Unfiltered(stmt)
}

// unfilteredDML looks for an UPDATE or DELETE without a WHERE at its own
// depth before it ends (";", the parenthesis around it, the next statement
// of a batch without separators).
func unfilteredDML(toks []ctok) bool {
	word := func(i int) string {
		if i < 0 || i >= len(toks) || toks[i].kind != sqlx.TWord {
			return ""
		}
		return toks[i].text
	}
	// verb: the word starts a statement
	verb := func(i int) bool {
		w := cword{text: toks[i].text}
		if i+1 < len(toks) {
			w.next, w.nextKind = toks[i+1].text, toks[i+1].kind
		}
		if i > 0 && toks[i-1].text == "." || w.next == "." {
			return false
		}
		return w.text == "SELECT" || w.verbLike()
	}
	merge := slices.ContainsFunc(toks, func(t ctok) bool { return t.kind == sqlx.TWord && t.text == "MERGE" })
	for i := range toks {
		if w := word(i); w != "UPDATE" && w != "DELETE" {
			continue
		}
		switch prev := word(i - 1); {
		case prev == "AS" || prev == "FOR" || prev == "KEY":
			continue // an alias, row locks, ON DUPLICATE KEY UPDATE
		case prev == "ON" && fkActions[word(i+1)]:
			continue // a foreign key; SET NOCOUNT ON DELETE … is a statement
		case prev == "DO" && word(i+1) == "SET" || prev == "THEN" && merge:
			continue // ON CONFLICT DO UPDATE, MERGE: only the rows matched
		}
		if i > 0 && !verb(i) || word(i+1) == "STATISTICS" {
			continue
		}
		depth, where := toks[i].depth, false
	scan:
		for j := i + 1; j < len(toks); j++ {
			t := toks[j]
			switch {
			case t.depth < depth || t.text == ";" && t.depth == depth:
				break scan
			case t.depth > depth || t.kind != sqlx.TWord:
				continue
			case t.text == "WHERE":
				where = true
				break scan
			}
			switch t.text {
			case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "EXEC", "EXECUTE", "DROP", "TRUNCATE":
				if verb(j) && word(j-1) != "AS" {
					break scan
				}
			}
		}
		if !where {
			return true
		}
	}
	return false
}

// fkActions start the action of ON DELETE and ON UPDATE.
var fkActions = map[string]bool{"CASCADE": true, "RESTRICT": true, "NO": true, "SET": true}

// classify is Classify, also telling whether the statement updates or
// deletes every row of a table.
func classify(stmt string, o *sqlx.Options) (_ StmtKind, unfiltered bool) {
	return classifyToks(classifyTokens(stmt, o, 0), stmt, o)
}

func classifyToks(toks []ctok, stmt string, o *sqlx.Options) (_ StmtKind, unfiltered bool) {
	var ws []cword
	for i, t := range toks {
		if t.kind != sqlx.TWord {
			continue
		}
		w := cword{text: t.text, depth: t.depth}
		if i > 0 {
			w.prev = toks[i-1].text
		}
		if i+1 < len(toks) {
			w.next, w.nextKind = toks[i+1].text, toks[i+1].kind
		}
		ws = append(ws, w)
	}
	if len(ws) == 0 && !slices.ContainsFunc(toks, func(t ctok) bool { return t.text != ";" }) {
		return StmtRead, false // comments only
	}
	// a statement starts with a keyword: anything else is text the lexer
	// doesn't understand ([proc] 'arg' is a call on SQL Server)
	for _, t := range toks {
		if t.kind == sqlx.TWord {
			break
		}
		if t.text != ";" && t.text != "(" {
			return StmtWrite, false
		}
	}
	if len(ws) == 0 {
		return StmtWrite, false
	}
	words := make([]string, len(ws))
	for i, w := range ws {
		words[i] = w.text
	}
	k := classifyFirst(words, ws, stmt)
	reports := words[0] == "SHOW" || words[0] == "LIST" || words[0] == "HELP" // SHOW CREATE TABLE … only reports
	if words[0] == "EXPLAIN" || words[0] == "DESCRIBE" || words[0] == "DESC" {
		// a plain plan doesn't run the statement
		reports = !slices.Contains(words, "ANALYZE") && !slices.Contains(words, "ANALYSE")
	}
	if reports {
		for i, t := range toks {
			if t.text == ";" && t.kind == sqlx.TPunct {
				next, all := classifyToks(toks[i+1:], stmt, o)
				return max(k, next), all
			}
		}
		return k, false
	}
	if words[0] == "SET" || words[0] == "RESET" {
		// variables with a quoted name: SET "default_transaction_read_only"
		for _, t := range toks {
			if t.kind == sqlx.TQuotedIdent && liftReadOnly[strings.ToUpper(UnquoteIdent(t.text))] {
				k = StmtWrite
			}
		}
	}
	for i, t := range toks {
		// SELECT pg_catalog.pg_terminate_backend(…), "setval"(…)
		if (t.kind == sqlx.TWord || t.kind == sqlx.TQuotedIdent) && i+1 < len(toks) && toks[i+1].text == "(" &&
			sideEffectFuncs[strings.ToUpper(UnquoteIdent(t.text))] {
			k = max(k, StmtWrite)
		}
	}
	definer := words[0] == "CREATE" || words[0] == "ALTER" || words[0] == "GRANT" || words[0] == "REVOKE" || words[0] == "DENY"
	// any further verb raises the class (batches without separators,
	// verbs hidden in subqueries or CTEs)
	for _, w := range ws[1:] {
		switch {
		case w.prev == "." || w.next == "." || w.prev == "AS":
			continue // a qualified name or an alias
		case w.text == "UPDATE" && w.prev == "FOR":
			k = max(k, StmtWrite) // SELECT … FOR UPDATE takes row locks
		case o != nil && o.GoBatches && (w.text == "EXEC" || w.text == "EXECUTE"):
			k = max(k, StmtWrite) // reserved in T-SQL: EXEC('…'), EXEC @p
		case !w.verbLike():
		case w.text == "DROP" || w.text == "TRUNCATE":
			if !definer {
				k = max(k, StmtDestructive)
			}
		case dmlVerbs[w.text]:
			if !definer {
				k = max(k, StmtWrite)
			}
		case ddlVerbs[w.text]:
			k = max(k, StmtWrite)
		}
	}
	if !definer && unfilteredDML(toks) {
		return StmtDestructive, true
	}
	return k, false
}

// verbLike reports whether a word is used as a statement verb: followed by
// a name or keyword that continues a statement, not by a comma, an
// operator or a clause keyword (SELECT lock, load FROM t).
func (w cword) verbLike() bool {
	if w.nextKind == sqlx.TQuotedIdent || w.nextKind == sqlx.TString && w.text == "COPY" {
		return true
	}
	if w.nextKind != sqlx.TWord {
		return false
	}
	switch w.next {
	case "FROM":
		return w.text == "DELETE" // DELETE FROM t
	case "AS", "WHERE", "AND", "OR", "ORDER", "GROUP", "LIMIT", "IS", "IN", "NOT", "LIKE", "BETWEEN", "THEN",
		"ELSE", "END", "WHEN", "ON", "JOIN", "UNION", "HAVING", "DESC", "ASC", "NULLS", "OFFSET", "FETCH",
		"LEFT", "RIGHT", "INNER", "OUTER", "CROSS", "FULL", "USING", "INTERSECT", "EXCEPT", "WINDOW", "OVER":
		return false
	}
	return true
}

// dmlVerbs change data wherever they appear in a statement.
var dmlVerbs = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "UPSERT": true,
	"CALL": true, "EXEC": true, "EXECUTE": true, "COPY": true, "LOAD": true, "HANDLER": true, "LOCK": true}

// ddlVerbs found after the first word of a read statement.
var ddlVerbs = map[string]bool{"CREATE": true, "ALTER": true, "GRANT": true, "REVOKE": true, "RENAME": true}

// sideEffectFuncs are functions with effects outside the query, callable
// from a plain SELECT.
var sideEffectFuncs = map[string]bool{
	"PG_TERMINATE_BACKEND": true, "PG_CANCEL_BACKEND": true, "PG_RELOAD_CONF": true, "PG_ROTATE_LOGFILE": true,
	"PG_PROMOTE": true, "PG_SWITCH_WAL": true, "PG_CREATE_RESTORE_POINT": true, "PG_ADVISORY_LOCK": true,
	"PG_ADVISORY_XACT_LOCK": true, "PG_TRY_ADVISORY_LOCK": true, "PG_FILE_WRITE": true, "PG_FILE_UNLINK": true,
	"PG_FILE_RENAME": true, "LO_IMPORT": true, "LO_EXPORT": true, "LO_UNLINK": true, "LO_CREATE": true,
	"DBLINK_EXEC": true, "DBLINK": true, "SET_CONFIG": true, "NEXTVAL": true, "SETVAL": true,
	"PG_CREATE_LOGICAL_REPLICATION_SLOT": true, "PG_CREATE_PHYSICAL_REPLICATION_SLOT": true, "PG_DROP_REPLICATION_SLOT": true,
	"GET_LOCK": true, "SYS_EXEC": true, "SYS_EVAL": true, "XP_CMDSHELL": true, "OPENROWSET": true, "OPENQUERY": true,
	"LOAD_EXTENSION": true, "WRITEFILE": true, "PG_NOTIFY": true, "PG_LOGICAL_EMIT_MESSAGE": true,
	"PG_ADVISORY_LOCK_SHARED": true, "PG_ADVISORY_XACT_LOCK_SHARED": true, "PG_TRY_ADVISORY_LOCK_SHARED": true,
	"PG_TRY_ADVISORY_XACT_LOCK": true, "PG_TRY_ADVISORY_XACT_LOCK_SHARED": true,
	"PG_STAT_RESET": true, "PG_STAT_RESET_SHARED": true, "PG_STAT_RESET_SINGLE_TABLE_COUNTERS": true, "PG_STAT_STATEMENTS_RESET": true,
	"PG_LOGICAL_SLOT_GET_CHANGES": true, "PG_LOGICAL_SLOT_GET_BINARY_CHANGES": true, "PG_REPLICATION_SLOT_ADVANCE": true,
	"DBLINK_CONNECT": true, "DBLINK_SEND_QUERY": true, "DBLINK_OPEN": true,
}

// liftReadOnly are the settings of the read-only mode of a session or of
// the server.
var liftReadOnly = map[string]bool{"QUERY_ONLY": true, "DEFAULT_TRANSACTION_READ_ONLY": true, "TRANSACTION_READ_ONLY": true,
	"TX_READ_ONLY": true, "READ_ONLY": true, "SUPER_READ_ONLY": true}

// readPragmas take an argument but only report.
var readPragmas = map[string]bool{"TABLE_INFO": true, "TABLE_XINFO": true, "INDEX_LIST": true, "INDEX_INFO": true,
	"INDEX_XINFO": true, "FOREIGN_KEY_LIST": true, "FOREIGN_KEY_CHECK": true, "INTEGRITY_CHECK": true,
	"QUICK_CHECK": true, "TABLE_LIST": true}

type cword struct {
	text       string
	depth      int    // parenthesis depth
	prev, next string // neighbor tokens (words upper-cased)
	nextKind   sqlx.TokKind
}

// ctok is a significant token (no spaces or comments).
type ctok struct {
	text  string
	kind  sqlx.TokKind
	depth int
}

// classifyTokens returns the significant tokens of stmt, words
// upper-cased, with their parenthesis depth. MySQL executable comments
// (/*! … */, /*M! … */) are code there: their content is included.
func classifyTokens(stmt string, o *sqlx.Options, level int) []ctok {
	var out []ctok
	depth := 0
	for _, t := range sqlx.Tokens(stmt, o) {
		txt := stmt[t.Start:t.End]
		switch t.Kind {
		case sqlx.TSpace:
			continue
		case sqlx.TWord:
			out = append(out, ctok{strings.ToUpper(txt), t.Kind, depth})
			continue
		case sqlx.TPunct:
			switch txt {
			case "(":
				depth++
			case ")":
				depth = max(0, depth-1)
			}
		case sqlx.TComment:
			if inner, ok := sqlx.ExecutableComment(txt, o); ok && level < 4 {
				for _, x := range classifyTokens(inner, o, level+1) {
					x.depth += depth
					out = append(out, x)
				}
			}
			continue
		case sqlx.TParam:
			// MySQL system variables: @@global.x
			if u := strings.ToUpper(txt); strings.HasPrefix(u, "@@GLOBAL") || strings.HasPrefix(u, "@@PERSIST") {
				out = append(out, ctok{"GLOBAL", sqlx.TWord, depth})
				continue
			} else if name, ok := strings.CutPrefix(u, "@@"); ok && name != "" {
				out = append(out, ctok{name, sqlx.TWord, depth}) // @@read_only
				continue
			}
		}
		out = append(out, ctok{txt, t.Kind, depth})
	}
	return out
}

func classifyFirst(words []string, ws []cword, stmt string) StmtKind {
	has := func(w string) bool {
		for _, x := range words {
			if x == w {
				return true
			}
		}
		return false
	}
	topWhere := func() bool {
		for _, w := range ws {
			if w.text == "WHERE" && w.depth == 0 {
				return true
			}
		}
		return false
	}
	analyze := has("ANALYZE") || has("ANALYSE")
	switch words[0] {
	case "SELECT", "WITH", "VALUES", "TABLE":
		if has("INTO") {
			return StmtWrite // SELECT … INTO new_table / OUTFILE / variables
		}
		return StmtRead
	case "SHOW", "LIST", "HELP":
		return StmtRead
	case "EXPLAIN", "DESCRIBE", "DESC":
		if analyze && (has("EXECUTE") || has("EXEC")) {
			return StmtWrite
		}
		return StmtRead // the verbs of an analyzed statement raise it in Classify
	case "PRAGMA":
		name := ""
		if len(words) > 1 {
			name = words[len(words)-1]
			if len(words) > 2 && words[1] != "" {
				name = words[1]
				if strings.Contains(stmt, ".") && len(words) > 2 {
					name = words[2] // PRAGMA schema.name
				}
			}
		}
		switch {
		case strings.Contains(stmt, "="):
			return StmtWrite
		case strings.Contains(stmt, "("):
			if readPragmas[name] {
				return StmtRead
			}
			return StmtWrite
		case name == "OPTIMIZE" || name == "WAL_CHECKPOINT" || name == "INCREMENTAL_VACUUM" || name == "SHRINK_MEMORY":
			return StmtWrite
		}
		return StmtRead
	case "SET", "USE", "RESET":
		for i, w := range words {
			if liftReadOnly[w] {
				return StmtWrite
			}
			switch w {
			case "GLOBAL", "PERSIST", "PERSIST_ONLY", "PASSWORD", "AUTHORIZATION", "IDENTITY_INSERT":
				return StmtWrite // server-wide settings
			case "READ":
				if i+1 < len(words) && words[i+1] == "WRITE" {
					return StmtWrite
				}
			}
		}
		if len(words) > 1 && words[0] == "RESET" {
			switch words[1] {
			case "MASTER", "BINARY", "REPLICA", "SLAVE": // MySQL: binary logs, replication
				return StmtDestructive
			case "QUERY", "CLUSTER": // MariaDB's query cache, CockroachDB's cluster settings
				return StmtWrite
			}
		}
		if len(words) == 2 && words[0] == "RESET" && words[1] == "ALL" {
			return StmtWrite // the read-only mode too
		}
		if len(words) > 1 && (words[1] == "TRANSACTION" || words[1] == "SESSION" && has("CHARACTERISTICS")) {
			return StmtTx
		}
		return StmtSession
	case "START":
		if len(words) > 1 && words[1] == "TRANSACTION" && !(has("READ") && has("WRITE")) {
			return StmtTx
		}
		return StmtWrite // START REPLICA, START SLAVE…
	case "BEGIN":
		if len(words) == 1 {
			return StmtTx
		}
		switch words[1] {
		case "TRANSACTION", "WORK", "TRAN", "DEFERRED", "IMMEDIATE", "EXCLUSIVE", "ISOLATION", "READ", "NOT", "DISTRIBUTED":
			if has("READ") && has("WRITE") {
				return StmtWrite
			}
			return StmtTx
		}
		return StmtWrite // anonymous PL/SQL block
	case "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ABORT":
		return StmtTx
	case "DROP", "TRUNCATE":
		return StmtDestructive
	case "DELETE", "UPDATE":
		if !topWhere() {
			return StmtDestructive
		}
		return StmtWrite
	case "ALTER":
		if has("DROP") {
			return StmtDestructive
		}
		return StmtDDL
	case "CREATE", "RENAME", "COMMENT", "GRANT", "REVOKE", "DENY", "REFRESH", "ANALYZE", "ANALYSE", "VACUUM", "REINDEX", "CLUSTER", "REPACK", "OPTIMIZE":
		return StmtDDL
	}
	return StmtWrite
}
