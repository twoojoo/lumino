<div align="center">

<!-- the suffixes follow the theme chosen on GitHub; <picture> follows the system's -->
<img src="docs/img/wordmark/lumino-on-light.svg#gh-light-mode-only" width="360" alt="Lumino logo">
<img src="docs/img/wordmark/lumino-on-dark.svg#gh-dark-mode-only" width="360" alt="Lumino logo">

# Lumino: native, open-source database IDE

A fast alternative to DBeaver and Beekeeper Studio, written in Go with a GPU-rendered
[Gio](https://gioui.org) UI. No Electron, no JVM: one small binary for Linux, Windows and macOS.

[![release](https://img.shields.io/github/v/release/twoojoo/lumino?label=download)](https://github.com/twoojoo/lumino/releases/latest)
[![license](https://img.shields.io/badge/license-GPL--3.0--or--later-blue)](LICENSE)

**[Website](https://twoojoo.github.io/lumino/)** · **[Download](https://twoojoo.github.io/lumino/download/)** · **[Databases](#databases)** · **[Features](#features)**

</div>

![Lumino: a query written with completion, a scroll through a table of a million rows, and a cell edit with its SQL review](docs/img/demo.gif)

## Databases

PostgreSQL, CockroachDB, MySQL, MariaDB, TiDB, SQLite, SQL Server, Oracle, ClickHouse, Firebird,
MongoDB, FerretDB, Redis, Valkey, Dragonfly, NATS JetStream, Cassandra / ScyllaDB and Trino — all
with built-in pure-Go drivers, all covered by automated conformance tests.

## Features

- **Connections**: saved connections with passwords in the OS keyring, SSH tunnels (password, key,
  agent; known-hosts verification), TLS (require / verify CA / verify full, client certificates),
  connection URLs, init SQL, colors, production and read-only policies.
- **Navigator**: lazy tree of catalogs, schemas, tables, views, routines and sequences, with filter,
  columns, context actions (open, DDL, generate SQL, truncate, drop).
- **SQL console**: editor with syntax highlighting per dialect, context-aware completion (tables,
  aliases, columns, keywords), find/replace, multi-statement scripts (dollar quotes, `DELIMITER`, `GO`,
  PL/SQL `/`, `SET TERM`), run statement at caret or selection, cancel, error positions, auto-commit or
  manual transactions, query history and saved queries.
- **Results**: virtualized grid streaming rows from an open cursor (fetch on scroll), multiple result
  sets, client-side sort, cell selection and copy as TSV/CSV/JSON/SQL/Markdown, value viewer (text,
  JSON, hex), export to file.
- **Large values on demand**: tables with heavy JSON, BLOB or text columns open right away. Values above
  8 KB stay on the server until you open, copy or export them (tables with a primary key on PostgreSQL,
  CockroachDB, MySQL, MariaDB, TiDB, SQLite, SQL Server and Oracle).
- **Table view**: server-side `WHERE` and `ORDER BY`, inline editing with insert/update/delete, review
  of the generated SQL, transactional save, structure (columns, indexes, keys, constraints, triggers)
  and DDL.
- **Working on rows**: follow foreign keys (`F4`), a panel with the fields of the selected rows
  (`Space`), paste cells or new rows from a spreadsheet, duplicate rows (`Ctrl+D`), set `DEFAULT` or
  `NOW()`. Consoles ask before an `UPDATE` or `DELETE` without `WHERE`.
- **MongoDB**: mongosh console with JavaScript, table/tree/JSON views, document editing that keeps BSON
  types, aggregation pipeline builder with live preview, explain, index advisor and change streams.
- **Redis, Valkey, Dragonfly**: key browser with incremental scan (tree by prefix, type, TTL, memory),
  editors for every type with conflict detection, `redis-cli` console with completion, streams with
  consumer groups, live Pub/Sub, server activity, memory analysis; Cluster, Sentinel, ACL.
- **NATS and JetStream**: stream messages read without consuming them (by sequence, date, subject),
  consumers with their state, key-value buckets with revision history, object stores with upload and
  download, live subjects with wildcards, publish and request, a console with the syntax of the `nats`
  CLI, server activity; NKey, JWT credentials, clusters, JetStream domains.
- **Assistant**: Anthropic or any OpenAI-compatible provider (Ollama included); reads the schema,
  samples rows with sensitive columns redacted, runs read-only queries, proposes SQL you insert yourself.
- Ayu themes (dark, mirage, light), desktop notifications for long queries, signed self-updates.

<table>
  <tr>
    <td width="50%" valign="top" align="center"><b>Review the SQL before saving</b><br><img src="internal/site/static/img/review.webp" width="100%" alt="Inline edits of a table and the generated SQL to review"></td>
    <td width="50%" valign="top" align="center"><b>MongoDB pipeline builder</b><br><img src="internal/site/static/img/pipeline-detail.webp" width="100%" alt="Aggregation pipeline builder with a live preview"></td>
  </tr>
  <tr>
    <td width="50%" valign="top" align="center"><b>Redis key browser</b><br><img src="internal/site/static/img/keys.webp" width="100%" alt="Keys as a tree and the fields of a hash being edited"></td>
    <td width="50%" valign="top" align="center"><b>Redis streams and consumer groups</b><br><img src="internal/site/static/img/stream.webp" width="100%" alt="Messages of a Redis stream"></td>
  </tr>
  <tr>
    <td width="50%" valign="top" align="center"><b>NATS JetStream messages</b><br><img src="internal/site/static/img/jetstream.webp" width="100%" alt="Messages of a JetStream stream with their headers and a JSON payload"></td>
    <td width="50%" valign="top" align="center"><b>NATS key-value history</b><br><img src="internal/site/static/img/kv-history.webp" width="100%" alt="Revisions of a key of a NATS key-value bucket"></td>
  </tr>
  <tr>
    <td width="50%" valign="top" align="center"><b>Table data with pending edits</b><br><img src="internal/site/static/img/table.webp" width="100%" alt="Table view with pending edits"></td>
    <td width="50%" valign="top" align="center"><b>Light theme</b><br><img src="internal/site/static/img/light.webp" width="100%" alt="SQL console in the light theme"></td>
  </tr>
</table>

## Install

One command installs the latest release, and updates it when run again
([download page](https://twoojoo.github.io/lumino/download/)):

```sh
curl -fsSL https://twoojoo.github.io/lumino/install.sh | sh     # Linux (x86_64), macOS 12+
```

```powershell
irm https://twoojoo.github.io/lumino/install.ps1 | iex          # Windows 10+ (PowerShell)
```

On Linux it installs in `~/.local` without root, or updates the `.deb`/`.rpm` if that is how Lumino was
installed. The scripts are [`install.sh`](internal/site/static/install.sh) and
[`install.ps1`](internal/site/static/install.ps1). The packages are also in
[Releases](https://github.com/twoojoo/lumino/releases/latest):

| OS | Package |
|---|---|
| Linux (x86_64) | `.AppImage` (portable), `.deb`, `.rpm`, `.tar.gz` |
| Windows 10+ (x64, ARM64) | portable `.zip` |
| macOS 12+ (Apple silicon and Intel) | `.dmg` or `.zip` |

Lumino updates itself (Preferences → Updates) and installs only releases whose checksums are signed with
the Lumino release key; for `.deb`/`.rpm` installs the system asks for the administrator password.
Third-party licenses: `THIRD_PARTY_NOTICES.txt` in every package and release.

To check a package by hand, see [Verifying a download](docs/verifying-downloads.md).

### Building from source

To build from source you need Go (version in `go.mod`) and, on Linux, the Wayland/X11/EGL development
headers listed in [`.github/workflows/ci.yml`](.github/workflows/ci.yml) (`GIO_LINUX_DEPS`):

```sh
make build      # ./lumino
```

## How it compares

| | Lumino | DBeaver CE | Beekeeper Studio CE | TablePlus | DataGrip |
|---|---|---|---|---|---|
| Runtime | native (Go, GPU UI) | JVM (Eclipse) | Electron | native | JVM |
| License | GPL-3.0 | Apache-2.0 | GPL-3.0 | proprietary | proprietary |
| Price | free | free | free | paid | paid |

## FAQ

**Is there a native DBeaver alternative without Java or Electron?**
Yes: Lumino is a single native binary with a GPU-rendered UI, and it streams large result sets from
an open cursor instead of loading them into memory.

**Which databases does it support?**
PostgreSQL, CockroachDB, MySQL, MariaDB, TiDB, SQLite, SQL Server, Oracle, ClickHouse, Firebird,
MongoDB, FerretDB, Redis, Valkey, Dragonfly, NATS JetStream, Cassandra / ScyllaDB and Trino. No
external drivers or client libraries to install.

**Can I use it safely on production databases?**
Connections can be marked read-only (writes are blocked) or protected: every write asks for
confirmation, destructive statements must be confirmed by typing, and consoles start in manual
transaction mode. These checks prevent mistakes, they are not a security boundary. On PostgreSQL, CockroachDB,
MySQL, MariaDB and SQLite the database enforces read-only sessions too; on the others, SQL Server and ClickHouse
included, only Lumino's checks block writes. For a guarantee of the server, or to run scripts you don't trust,
connect with a database user that can only read.

**Does the AI assistant send my data anywhere?**
Only if you configure it, to the provider you choose (a local Ollama model works too). Its database
tools are read-only (on SQL Server it proposes queries but doesn't run them) and columns with sensitive
names are redacted from samples. The text of the open console is sent as it is, unless you detach it.

## Development

```sh
make db-up      # disposable databases (docker compose, 127.0.0.1:55xxx)
make run        # dev build: development databases only, settings in .dev/config
make test       # unit tests
make test-int   # conformance suite of every adapter + headless UI tests (.dev/shots)
make site       # website (GitHub Pages) in dist/site; make site-shots renews its screenshots (Docker, ImageMagick)
```

See [CONTRIBUTING.md](CONTRIBUTING.md) to send changes and [SECURITY.md](SECURITY.md) to report a
vulnerability.

If Lumino is useful to you, a star helps other people find it.

## License

Lumino is free software: you can redistribute it and/or modify it under the terms of the GNU General
Public License as published by the Free Software Foundation, either version 3 of the License, or (at
your option) any later version. See [LICENSE](LICENSE). Third-party licenses are listed in
`THIRD_PARTY_NOTICES.txt`, shipped with every package.
