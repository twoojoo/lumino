package redis

import (
	"strings"

	"github.com/twoojoo/lumino/internal/db"
)

func set(lists ...string) map[string]bool {
	m := map[string]bool{}
	for _, l := range lists {
		for _, w := range strings.Fields(l) {
			m[w] = true
		}
	}
	return m
}

var (
	// reads without the readonly flag: they report on the server or the
	// session.
	reads = set(readOnlyCmds, `acl|cat acl|dryrun acl|genpass acl|getuser acl|getrole acl|roles acl|help acl|list acl|log acl|users
		acl|whoami client|getname client|getredir client|help client|id client|info client|list client|trackinginfo
		cluster|count-failure-reports cluster|countkeysinslot cluster|getkeysinslot cluster|getslotmigrations cluster|help
		cluster|info cluster|keyslot cluster|links cluster|myid cluster|myshardid cluster|nodes cluster|replicas cluster|shards
		cluster|slaves cluster|slot-stats cluster|slots command command|count command|docs command|getkeys
		command|getkeysandflags command|help command|info command|list commandlog|get commandlog|help commandlog|len
		config|get config|help config|info echo function|dump function|help function|list function|stats hotkeys|get hotkeys|help
		info lastsave latency|doctor latency|graph latency|help latency|histogram latency|history latency|latest
		memory|doctor memory|help memory|malloc-stats memory|stats module|help module|list object|help ping
		pubsub|channels pubsub|help pubsub|numpat pubsub|numsub pubsub|shardchannels pubsub|shardnumsub role
		script|exists script|help script|show slowlog|get slowlog|help slowlog|len time wait waitaof xgroup|help xinfo|help
		bless|get bless|scan backup|help backup|list backup|status`)

	sessions = set(`select readonly readwrite asking client|setname client|no-evict client|no-touch client|setinfo
		client|caching client|tracking client|capa client|import-source`)

	txs = set(`multi exec discard watch unwatch`)

	ddls = set(`config|set config|rewrite acl|setuser acl|setrole acl|load acl|save module|load module|loadex function|load
		function|restore ft.create ft.alter ft.aliasadd ft.aliasupdate ft.aliasdel ts.create ts.alter ts.createrule
		ts.deleterule timeseries.clusterset timeseries.refreshcluster search.clusterset search.clusterrefresh`)

	// destructives lose a whole database, an index, a user, the role of a
	// server…
	destructives = set(`flushall flushdb shutdown swapdb failover replicaof slaveof debug migrate trimslots
		function|flush acl|deluser acl|delrole cluster|reset cluster|flushslots cluster|flushslot cluster|forget
		cluster|failover cluster|delslots cluster|delslotsrange cluster|setslot cluster|replicate module|unload
		ft.dropindex ft.drop ft._dropindexifx ft._dropifx xgroup|destroy`)

	// refused in a console: they turn the connection into a stream or
	// change its identity or protocol.
	refused = map[string]string{
		"monitor":      "MONITOR streams every command and slows the server down: use the server activity view",
		"subscribe":    "use the live messages view to subscribe to channels",
		"psubscribe":   "use the live messages view to subscribe to patterns",
		"ssubscribe":   "use the live messages view to subscribe to channels",
		"unsubscribe":  "there is no subscription in a console",
		"punsubscribe": "there is no subscription in a console",
		"sunsubscribe": "there is no subscription in a console",
		"sync":         "replication commands can't run in a console",
		"psync":        "replication commands can't run in a console",
		"replconf":     "replication commands can't run in a console",
		"auth":         "the user of a console is the one of the connection: edit the connection to change it",
		"hello":        "the protocol of a console can't be changed",
		"reset":        "close and reopen the console to reset its session",
		"quit":         "close the console instead",
		"client|reply": "a console needs the replies of its commands",
	}

	// containers are the commands with subcommands.
	containers = func() map[string]bool {
		m := map[string]bool{}
		for k := range set(readOnlyCmds, writeCmds, otherCmds) {
			if c, _, ok := strings.Cut(k, "|"); ok {
				m[c] = true
			}
		}
		return m
	}()
)

// cmdName is the name of a command in the tables: "get", "config|set".
func cmdName(args []string) string {
	if len(args) == 0 {
		return ""
	}
	n := strings.ToLower(args[0])
	if containers[n] && len(args) > 1 {
		return n + "|" + strings.ToLower(args[1])
	}
	return n
}

func hasArg(args []string, words ...string) bool {
	for _, a := range args {
		for _, w := range words {
			if strings.EqualFold(a, w) {
				return true
			}
		}
	}
	return false
}

// classify is the policy kind of a command. Unknown commands are writes,
// unless the server says otherwise (server: readonly commands of modules
// that the tables don't have).
func classify(args []string, server map[string]bool) db.StmtKind {
	n := cmdName(args)
	switch {
	case n == "":
		return db.StmtRead
	case n == "acl|log" && len(args) > 2 && hasArg(args[2:], "RESET"):
		return db.StmtWrite
	case (n == "sort" || n == "georadius" || n == "georadiusbymember") && !hasArg(args[1:], "STORE", "STOREDIST"):
		return db.StmtRead
	case n == "function|restore" && hasArg(args[1:], "FLUSH"):
		return db.StmtDestructive
	case destructives[n], destructives[strings.ToLower(args[0])]:
		return db.StmtDestructive
	case reads[n]:
		return db.StmtRead
	case sessions[n]:
		return db.StmtSession
	case txs[n]:
		return db.StmtTx
	case ddls[n]:
		return db.StmtDDL
	case server[n] && !strings.Contains(n, "debug") && !strings.Contains(n, "cluster") && !strings.HasPrefix(n, "_") && !known[n]:
		// modules flag as readonly the commands changing their cluster too
		return db.StmtRead
	}
	return db.StmtWrite
}

// returnsValue are the commands that aren't reads and reply with stored or
// computed values, which can be the text "OK".
var returnsValue = set(`getdel getex getset lpop rpop spop lmove blmove rpoplpush brpoplpush json.arrpop eval evalsha fcall hget
	json.numincrby json.nummultby`)

// known are the commands of the tables.
var known = set(readOnlyCmds, writeCmds, otherCmds)
