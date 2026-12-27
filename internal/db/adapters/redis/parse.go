package redis

import (
	"strings"

	"github.com/twoojoo/lumino/internal/db/cmdlang"
)

// The console language is the one of redis-cli (see cmdlang).

var (
	argValues = cmdlang.Values
	quoteArg  = cmdlang.Quote
	command   = cmdlang.Command
	split     = cmdlang.Split
)

// words highlights the commands, their subcommands and the options.
var words = &cmdlang.Words{
	Container: func(n int, w string) bool { return n == 0 && containers[strings.ToLower(w)] },
	Option:    func(n int, w string) bool { return n > 1 && options[w] },
}

// options are argument keywords (highlighted when upper case).
var options = set(`AGGREGATE ALPHA ANY ASC ASYNC BEFORE AFTER BLOCK BY BYLEX BYSCORE CH COUNT DESC EX EXAT FIELDS FNX FXX
	FULL FREQ GET GROUP GROUPBY GT IDLE IDLETIME INCR INDENT JUSTID KEEPTTL KEYS LEFT LEN LIMIT LT MATCH MAX MAXLEN MIN
	MINID MKSTREAM NOACK NOCONTENT NOMKSTREAM NX ON PERSIST PREFIX PX PXAT REDUCE REPLACE RETURN REV RIGHT SCHEMA SORTBY STORE
	STREAMS SUM SYNC TIME TYPE USAGE VALUES WEIGHTS WITHSCORE WITHSCORES WITHVALUES WITHCOORD WITHDIST XX NUMERIC TEXT TAG
	SORTABLE VECTOR PARAMS DIALECT LOAD APPLY FILTER AS`)
