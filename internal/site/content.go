package site

import "strconv"

// Text shared by the HTML pages and llms.txt / llms-full.txt.

const (
	name    = "Lumino"
	summary = "Lumino is a free, open-source (GPL-3.0) database IDE for Linux, Windows and macOS, written in Go " +
		"with a GPU-rendered native UI: no Electron, no JVM. It connects to PostgreSQL, MySQL, MariaDB, SQLite, " +
		"SQL Server, Oracle, ClickHouse, MongoDB, Redis, NATS, Cassandra, Trino and more with built-in pure-Go drivers."
)

type feature struct{ Title, Text string }

var features = []feature{
	{"Native and light", "One small binary with a GPU-rendered UI. No Electron, no Java runtime, no drivers to download: every database driver is built in."},
	{"SQL console", "Syntax highlighting per dialect, context-aware completion of tables, aliases and columns, find/replace, run the statement at the caret or the whole script, cancel, error positions in the editor, history and saved queries."},
	{"Scripts as they are", "Dollar quotes, DELIMITER, GO, PL/SQL \"/\" and SET TERM are understood, so scripts written for psql, mysql, sqlcmd, SQL*Plus or isql run unchanged."},
	{"Streaming results", "The grid reads rows from an open cursor while you scroll: millions of rows without loading them into memory. Multiple result sets, cell selection, copy as TSV, CSV, JSON, SQL or Markdown, export to file."},
	{"Large values on demand", "Tables with heavy JSON, BLOB or text columns open right away: values above 8 KB stay on the server, the grid shows their size, and they are read when you open, copy or export them. For tables with a primary key on PostgreSQL, CockroachDB, MySQL, MariaDB, TiDB, SQLite, SQL Server and Oracle."},
	{"Table editing", "Server-side WHERE and ORDER BY, inline insert/update/delete, a review of the generated SQL, transactional save. Structure (columns, indexes, keys, constraints, triggers) and DDL."},
	{"MongoDB, natively", "A mongosh console with JavaScript, table, tree and JSON views, document editing by path with BSON types kept, an aggregation pipeline builder with live preview, explain, index advisor and change streams."},
	{"Redis, Valkey and Dragonfly", "A key browser that scans without blocking the server, editors for every type with conflict detection, streams with consumer groups, live Pub/Sub, a redis-cli console with completion, server activity and memory analysis. Cluster and Sentinel included."},
	{"NATS and JetStream", "Messages of a stream read without consuming them, consumers with their state, key-value buckets with the history of every key, object stores, live subjects with wildcards, publish and request, a console with the syntax of the nats CLI and server activity."},
	{"Safe on production", "Read-only connections block writes. Protected connections start consoles in manual transaction mode, confirm every change that can't be rolled back and require typing to confirm destructive ones."},
	{"Secure connections", "Passwords in the OS keyring, SSH tunnels (password, key, agent) with known-hosts verification, TLS with CA verification and client certificates, connection URLs."},
	{"AI assistant", "Optional: Anthropic or any OpenAI-compatible provider, Ollama included. It reads the schema, samples rows with sensitive columns redacted, runs read-only queries and proposes SQL you insert yourself."},
}

// showcase is a feature of the home page with its own screenshot.
type showcase struct {
	Title, Text string
	Img, Alt    string // file of static/img
}

var showcases = []showcase{
	{"Read the SQL before it runs",
		"Edit rows in the grid like a spreadsheet. Lumino shows the exact statements and saves them only when you say so, in one transaction where the database supports it.",
		"review-detail.webp", "Review of the generated SQL before saving table edits"},
	{"Completion that follows aliases",
		"Type c. and get the columns of customers. It knows the dialect of the database you are connected to.",
		"completion-detail.webp", "SQL completion listing the columns of a table alias"},
	{"Production asks twice",
		"On protected connections changes wait for your commit. Destructive ones that can't be rolled back make you type the connection name.",
		"protected-detail.webp", "Typed confirmation of a DROP TABLE on a protected connection"},
}

// extra is a feature told in one sentence on the home page.
type extra struct{ Title, Text string }

var extras = []extra{
	{"Millions of rows, heavy columns", "The grid reads from an open cursor while you scroll. On most SQL databases, large JSON, BLOB and text values stay on the server until you need them."},
	{"Scripts run unchanged", "psql dollar quotes, mysql DELIMITER, sqlcmd GO, SQL*Plus / and isql SET TERM are understood."},
	{"MongoDB tools", "A mongosh console, tree and JSON views, a pipeline builder with live preview and an index advisor."},
	{"Redis tools", "Keys as a tree, typed editors, streams with consumer groups, live Pub/Sub and memory analysis. Valkey and Dragonfly too."},
	{"NATS tools", "JetStream messages, consumers, key-value buckets with history, object stores and live subjects, without touching what your applications read."},
	{"Private by default", "Passwords in the OS keyring, SSH tunnels that verify known hosts, TLS with client certificates."},
	{"AI, only if you want it", "Anthropic, any OpenAI-compatible provider or local Ollama, with read-only tools."},
	{"Nothing to install", "One Go binary with every driver inside. No Electron, no Java runtime."},
}

type faq struct{ Q, A string }

var homeFAQ = []faq{
	{"Is there a native DBeaver alternative without Java or Electron?",
		"Yes. Lumino is a single native binary with a GPU-rendered UI, and it streams large result sets from an open cursor instead of loading them into memory."},
	{"Which databases does Lumino support?",
		"PostgreSQL, CockroachDB, MySQL, MariaDB, TiDB, SQLite, SQL Server, Oracle, ClickHouse, Firebird, MongoDB, FerretDB, Redis, Valkey, Dragonfly, NATS JetStream, Cassandra / ScyllaDB and Trino. The drivers are built in: there are no external drivers or client libraries to install."},
	{"Is Lumino free?",
		"Yes. Lumino is free software under the GNU GPL 3.0 or later, with no paid edition."},
	{"Which operating systems does it run on?",
		"Linux (AppImage, .deb, .rpm, .tar.gz), Windows 10 and later (x64 and ARM64) and macOS 12 and later (Apple silicon and Intel)."},
	{"Can I use it safely on production databases?",
		"Connections can be marked read-only (writes are blocked) or protected: consoles start in manual transaction mode, so changes wait for your commit, and changes that can't be rolled back ask for confirmation, by typing the connection name when they are destructive."},
	{"Does the AI assistant send my data anywhere?",
		"Only if you configure it, and only to the provider you choose (a local Ollama model works too). Its database tools are read-only and columns with sensitive names are redacted from samples. The text of the open console is sent as it is, unless you detach it."},
	{"How are updates delivered?",
		"Lumino checks for new releases daily (you can turn it off), updates itself and installs only releases whose checksums are signed with the Lumino release key. For .deb and .rpm installs the system asks for your password. The install command updates it too."},
}

// install is the command of the download page for one system. The scripts are
// static/install.sh and static/install.ps1.
type install struct{ OS, Name, Command, Where, Note string }

// osIcons are the SVG paths of the system logos (Apple and Linux: Simple Icons, CC0).
var osIcons = map[string]string{
	"linux":   "M12.504 0c-.155 0-.315.008-.48.021-4.226.333-3.105 4.807-3.17 6.298-.076 1.092-.3 1.953-1.05 3.02-.885 1.051-2.127 2.75-2.716 4.521-.278.832-.41 1.684-.287 2.489a.424.424 0 00-.11.135c-.26.268-.45.6-.663.839-.199.199-.485.267-.797.4-.313.136-.658.269-.864.68-.09.189-.136.394-.132.602 0 .199.027.4.055.536.058.399.116.728.04.97-.249.68-.28 1.145-.106 1.484.174.334.535.47.94.601.81.2 1.91.135 2.774.6.926.466 1.866.67 2.616.47.526-.116.97-.464 1.208-.946.587-.003 1.23-.269 2.26-.334.699-.058 1.574.267 2.577.2.025.134.063.198.114.333l.003.003c.391.778 1.113 1.132 1.884 1.071.771-.06 1.592-.536 2.257-1.306.631-.765 1.683-1.084 2.378-1.503.348-.199.629-.469.649-.853.023-.4-.2-.811-.714-1.376v-.097l-.003-.003c-.17-.2-.25-.535-.338-.926-.085-.401-.182-.786-.492-1.046h-.003c-.059-.054-.123-.067-.188-.135a.357.357 0 00-.19-.064c.431-1.278.264-2.55-.173-3.694-.533-1.41-1.465-2.638-2.175-3.483-.796-1.005-1.576-1.957-1.56-3.368.026-2.152.236-6.133-3.544-6.139zm.529 3.405h.013c.213 0 .396.062.584.198.19.135.33.332.438.533.105.259.158.459.166.724 0-.02.006-.04.006-.06v.105a.086.086 0 01-.004-.021l-.004-.024a1.807 1.807 0 01-.15.706.953.953 0 01-.213.335.71.71 0 00-.088-.042c-.104-.045-.198-.064-.284-.133a1.312 1.312 0 00-.22-.066c.05-.06.146-.133.183-.198.053-.128.082-.264.088-.402v-.02a1.21 1.21 0 00-.061-.4c-.045-.134-.101-.2-.183-.333-.084-.066-.167-.132-.267-.132h-.016c-.093 0-.176.03-.262.132a.8.8 0 00-.205.334 1.18 1.18 0 00-.09.4v.019c.002.089.008.179.02.267-.193-.067-.438-.135-.607-.202a1.635 1.635 0 01-.018-.2v-.02a1.772 1.772 0 01.15-.768c.082-.22.232-.406.43-.533a.985.985 0 01.594-.2zm-2.962.059h.036c.142 0 .27.048.399.135.146.129.264.288.344.465.09.199.14.4.153.667v.004c.007.134.006.2-.002.266v.08c-.03.007-.056.018-.083.024-.152.055-.274.135-.393.2.012-.09.013-.18.003-.267v-.015c-.012-.133-.04-.2-.082-.333a.613.613 0 00-.166-.267.248.248 0 00-.183-.064h-.021c-.071.006-.13.04-.186.132a.552.552 0 00-.12.27.944.944 0 00-.023.33v.015c.012.135.037.2.08.334.046.134.098.2.166.268.01.009.02.018.034.024-.07.057-.117.07-.176.136a.304.304 0 01-.131.068 2.62 2.62 0 01-.275-.402 1.772 1.772 0 01-.155-.667 1.759 1.759 0 01.08-.668 1.43 1.43 0 01.283-.535c.128-.133.26-.2.418-.2zm1.37 1.706c.332 0 .733.065 1.216.399.293.2.523.269 1.052.468h.003c.255.136.405.266.478.399v-.131a.571.571 0 01.016.47c-.123.31-.516.643-1.063.842v.002c-.268.135-.501.333-.775.465-.276.135-.588.292-1.012.267a1.139 1.139 0 01-.448-.067 3.566 3.566 0 01-.322-.198c-.195-.135-.363-.332-.612-.465v-.005h-.005c-.4-.246-.616-.512-.686-.71-.07-.268-.005-.47.193-.6.224-.135.38-.271.483-.336.104-.074.143-.102.176-.131h.002v-.003c.169-.202.436-.47.839-.601.139-.036.294-.065.466-.065zm2.8 2.142c.358 1.417 1.196 3.475 1.735 4.473.286.534.855 1.659 1.102 3.024.156-.005.33.018.513.064.646-1.671-.546-3.467-1.089-3.966-.22-.2-.232-.335-.123-.335.59.534 1.365 1.572 1.646 2.757.13.535.16 1.104.021 1.67.067.028.135.06.205.067 1.032.534 1.413.938 1.23 1.537v-.043c-.06-.003-.12 0-.18 0h-.016c.151-.467-.182-.825-1.065-1.224-.915-.4-1.646-.336-1.77.465-.008.043-.013.066-.018.135-.068.023-.139.053-.209.064-.43.268-.662.669-.793 1.187-.13.533-.17 1.156-.205 1.869v.003c-.02.334-.17.838-.319 1.35-1.5 1.072-3.58 1.538-5.348.334a2.645 2.645 0 00-.402-.533 1.45 1.45 0 00-.275-.333c.182 0 .338-.03.465-.067a.615.615 0 00.314-.334c.108-.267 0-.697-.345-1.163-.345-.467-.931-.995-1.788-1.521-.63-.4-.986-.87-1.15-1.396-.165-.534-.143-1.085-.015-1.645.245-1.07.873-2.11 1.274-2.763.107-.065.037.135-.408.974-.396.751-1.14 2.497-.122 3.854a8.123 8.123 0 01.647-2.876c.564-1.278 1.743-3.504 1.836-5.268.048.036.217.135.289.202.218.133.38.333.59.465.21.201.477.335.876.335.039.003.075.006.11.006.412 0 .73-.134.997-.268.29-.134.52-.334.74-.4h.005c.467-.135.835-.402 1.044-.7zm2.185 8.958c.037.6.343 1.245.882 1.377.588.134 1.434-.333 1.791-.765l.211-.01c.315-.007.577.01.847.268l.003.003c.208.199.305.53.391.876.085.4.154.78.409 1.066.486.527.645.906.636 1.14l.003-.007v.018l-.003-.012c-.015.262-.185.396-.498.595-.63.401-1.746.712-2.457 1.57-.618.737-1.37 1.14-2.036 1.191-.664.053-1.237-.2-1.574-.898l-.005-.003c-.21-.4-.12-1.025.056-1.69.176-.668.428-1.344.463-1.897.037-.714.076-1.335.195-1.814.12-.465.308-.797.641-.984l.045-.022zm-10.814.049h.01c.053 0 .105.005.157.014.376.055.706.333 1.023.752l.91 1.664.003.003c.243.533.754 1.064 1.189 1.637.434.598.77 1.131.729 1.57v.006c-.057.744-.48 1.148-1.125 1.294-.645.135-1.52.002-2.395-.464-.968-.536-2.118-.469-2.857-.602-.369-.066-.61-.2-.723-.4-.11-.2-.113-.602.123-1.23v-.004l.002-.003c.117-.334.03-.752-.027-1.118-.055-.401-.083-.71.043-.94.16-.334.396-.4.69-.533.294-.135.64-.202.915-.47h.002v-.002c.256-.268.445-.601.668-.838.19-.201.38-.336.663-.336zm7.159-9.074c-.435.201-.945.535-1.488.535-.542 0-.97-.267-1.28-.466-.154-.134-.28-.268-.373-.335-.164-.134-.144-.333-.074-.333.109.016.129.134.199.2.096.066.215.2.36.333.292.2.68.467 1.167.467.485 0 1.053-.267 1.398-.466.195-.135.445-.334.648-.467.156-.136.149-.267.279-.267.128.016.034.134-.147.332a8.097 8.097 0 01-.69.468zm-1.082-1.583V5.64c-.006-.02.013-.042.029-.05.074-.043.18-.027.26.004.063 0 .16.067.15.135-.006.049-.085.066-.135.066-.055 0-.092-.043-.141-.068-.052-.018-.146-.008-.163-.065zm-.551 0c-.02.058-.113.049-.166.066-.047.025-.086.068-.14.068-.05 0-.13-.02-.136-.068-.01-.066.088-.133.15-.133.08-.031.184-.047.259-.005.019.009.036.03.03.05v.02h.003z",
	"macos":   "M12.152 6.896c-.948 0-2.415-1.078-3.96-1.04-2.04.027-3.91 1.183-4.961 3.014-2.117 3.675-.546 9.103 1.519 12.09 1.013 1.454 2.208 3.09 3.792 3.039 1.52-.065 2.09-.987 3.935-.987 1.831 0 2.35.987 3.96.948 1.637-.026 2.676-1.48 3.676-2.948 1.156-1.688 1.636-3.325 1.662-3.415-.039-.013-3.182-1.221-3.22-4.857-.026-3.04 2.48-4.494 2.597-4.559-1.429-2.09-3.623-2.324-4.39-2.376-2-.156-3.675 1.09-4.61 1.09zM15.53 3.83c.843-1.012 1.4-2.427 1.245-3.83-1.207.052-2.662.805-3.532 1.818-.78.896-1.454 2.338-1.273 3.714 1.338.104 2.715-.688 3.559-1.701",
	"windows": "M1 1h10.4v10.4H1zM12.6 1H23v10.4H12.6zM1 12.6h10.4V23H1zM12.6 12.6H23V23H12.6z",
}

func (i install) Icon() string { return osIcons[i.OS] }

func installs(base string) []install {
	sh := "curl -fsSL " + base + "install.sh | sh"
	return []install{
		{"linux", "Linux", sh, "Paste it in a terminal.",
			"x86_64, glibc 2.34 or later (Ubuntu 22.04, Debian 12, Fedora 35). Installs in ~/.local without root; if you installed the .deb or .rpm, it updates that package and asks for your password."},
		{"macos", "macOS", sh, "Paste it in Terminal.",
			"macOS 12 or later, Apple silicon and Intel. Installs Lumino.app in Applications."},
		{"windows", "Windows", "irm " + base + "install.ps1 | iex", "Paste it in PowerShell.",
			"Windows 10 or later, x64 and ARM64. Installs for your user, with a Start menu entry; no administrator rights needed."},
	}
}

// shot is a screenshot shipped in static/img (made by `make site-shots`),
// listed in the structured data.
type shot struct{ File, Alt string }

var shots = []shot{
	{"console.webp", "Lumino SQL console with a query and its results in the data grid"},
	{"table.webp", "Table view with inline edits waiting to be saved"},
	{"review.webp", "Review of the generated SQL before saving table edits"},
	{"pipeline-detail.webp", "MongoDB aggregation pipeline builder with a live preview"},
	{"keys.webp", "Redis key browser: keys as a tree and the fields of a hash being edited"},
	{"jetstream.webp", "NATS JetStream messages with their headers and a JSON payload"},
	{"light.webp", "Lumino with the Ayu light theme"},
}

// Lumino vs DBeaver. Keep it factual: what each has, no benchmarks.
type compareRow struct{ Topic, Lumino, Other string }

var dbeaverRows = []compareRow{
	{"Runtime", "Native Go binary, GPU-rendered UI", "Java (Eclipse RCP), bundled JRE"},
	{"License", "GPL-3.0-or-later, single free edition", "Community Edition under Apache-2.0; commercial PRO editions"},
	{"Database drivers", "Built in, pure Go: nothing to download, works offline", "JDBC drivers, downloaded on first connection"},
	{"Supported databases", strconv.Itoa(len(databases)) + " (relational, analytical, MongoDB, Redis, NATS, Cassandra/ScyllaDB, Trino)", "Many more: anything with a JDBC driver"},
	{"Large results", "Streamed from an open cursor while scrolling", "Fetched in pages (\"fetch next page\")"},
	{"Scripts", "Dollar quotes, DELIMITER, GO, PL/SQL /, SET TERM", "Script execution with configurable delimiters"},
	{"Production safety", "Read-only and protected connections, typed confirmation of destructive statements", "Connection types (e.g. production) with confirmation and manual commit"},
	{"SSH and TLS", "SSH tunnels with known-hosts check, TLS with client certificates", "SSH tunnels, TLS, proxies"},
	{"AI assistant", "Optional, any OpenAI-compatible provider or Anthropic, read-only tools", "Available, depending on edition and provider"},
	{"Data import", "Document databases only (JSON, CSV, BSON)", "Available"},
	{"ER diagrams, data migration", "Not available", "Available"},
	{"Updates", "Built-in, signed (ed25519) self-update", "Built-in update check"},
}

var dbeaverFAQ = []faq{
	{"Is Lumino a drop-in replacement for DBeaver?",
		"For everyday work on the supported databases (browse, query, edit rows, read DDL) yes. If you need ER diagrams, data migration between databases or a database Lumino doesn't support, DBeaver is still the better tool."},
	{"Why choose a native database client over DBeaver?",
		"Lumino starts as a single native process without a Java runtime and needs no JDBC driver downloads, which also makes it usable on machines without internet access to driver repositories."},
	{"Does Lumino support Cassandra like DBeaver?",
		"Yes, Cassandra and ScyllaDB are supported in the free edition with a native CQL session. In DBeaver, NoSQL databases such as Cassandra are part of the commercial editions."},
	{"Can I import my DBeaver connections?",
		"Not yet. Lumino accepts connection URLs (postgres://, mysql://, sqlserver://…), so a connection can be created by pasting its URL."},
}
