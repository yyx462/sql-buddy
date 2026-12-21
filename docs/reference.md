# Reference: tools, configuration, troubleshooting, security

> **This page is about the Python tool (v1).** If you installed with
> `npm install -g @yyx462/sqlbuddy`, start at the [README](../README.md) instead.

The [root `README.md`](../README.md) covers install → configure → run. This page
is the long-form reference: the MCP tools, environment configuration, a
troubleshooting matrix, and the full security model. For step-by-step setup see
[`setup.md`](setup.md); for Windows/Trae see [`windows-trae.md`](windows-trae.md).

---

## MCP Tools

| Tool | Description |
|------|-------------|
| `query(sql, connection)` | Execute read-only SQL. `LIMIT` auto-added if missing (default 10, max 2000); pass an explicit `LIMIT N` for more rows. Returns JSON. |
| `find_table(search, limit?)` | **Locate a table across ALL connections by name closeness** when you're unsure which connection holds it, or after a wrong-connection error. Returns `connection` + `database` + `qualified_name` to query next. |
| `get_table_definition(table_name, connection)` | Get `CREATE TABLE` with parsed columns, engine, partition. Cached 3 days. |
| `get_info(table_name, connection)` | Get row count, indexes (MySQL) / partitions (ClickHouse). Cached 3 days. |
| `list_tables(connection, database?, like?)` | List tables; always pass `like` to search server-side (fast). |
| `list_connections()` | Discover available connections from `db.ini`. |
| `check_connection(connection, timeout_s)` | **Ping one connection** (`SELECT 1` round-trip) with a 15 s budget - `timeout_s` raises it, 60 s at most. Returns `{status:'ok', latency_ms}` or `{status:'error', error, hint}`. For a Connection behind a tunnel the hint says whether the tunnel is up or down: a closed local port answers at once, a far end that never speaks inside the budget. |
| `get_history(connection, table_name?)` | Past query execution history, optionally filtered by table. |
| `explain(sql, connection)` | Run `EXPLAIN`; returns plan + cost estimates. |

All tools are **read-only**. `connection` names a `db.ini` section; `database`
(in `list_tables`) names a table namespace *inside* that server.

**Errors are agent-actionable** — every error JSON includes the `connection`
that failed (when relevant) and a `hint` with the suggested next action: unknown
connection -> `list_connections`; transport error -> check the tunnel with
`db-tunnel status <connection>` and bring it up with `db-tunnel up <connection>`
when it is down (in External tunnel mode, the tunnel the user runs may be
down); missing table -> `find_table`. Read and follow the `hint`.

---

## Configuration reference

| Variable | Default | Purpose |
|----------|---------|---------|
| `SQL_BUDDY_DEFAULT_CONNECTION` | `ck` | Connection used when a tool's `connection` arg is omitted. |
| `SQL_BUDDY_RESOURCES` | *(unset)* | Optional JSON `{connection: [table, ...]}` exposing selected table schemas as MCP resources. Advanced. |
| `DB_QUERY_HISTORY_DIR` | `./database` | Where query history + caches are stored. |

**Timeouts (per `db.ini` section, seconds).** Every tool call opens a fresh
connection, so the first hello to the database is bounded on its own; queries
keep the long read timeout.

| Key | Default | Covers |
|-----|---------|--------|
| `connect_timeout` | `10` | The TCP connect. |
| `handshake_timeout` | `15` | The first reply once TCP is up (the driver handshake). Fractions of a second are allowed. Never above the read timeout, so the hello cannot outlast a query. |
| `read_timeout` (MySQL) / `send_receive_timeout` (ClickHouse) | `900` | Waiting for query results and lock waits. |
| `write_timeout` (MySQL) | `900` | Sending a query. |

On a tunnel whose local port accepts but whose ssh connection is half-dead,
the hello never gets its reply; the call fails inside `handshake_timeout`
with a transport error instead of waiting `read_timeout` - 15 s by default,
25 s at the very worst (a TCP connect that uses all of `connect_timeout` and
then a silent hello). One limit: a reconnect inside a single call (tunnel
dying between hello and query) waits under the read timeout again.

```
.mcp.json                             # project-scope MCP client config (uv run server.py)
connections/config/db.ini          # your credentials + ssh blocks (gitignored, never commit)
connections/config/db.ini.example  # template (committed)
database/                             # caches + query history (gitignored)
server.py  cli.py  db_query.py  db_security.py  tunnel.py  init.py  _version.py
```

---

## Troubleshooting

**"SSH tunnel did not come up" / "ssh stderr: …"** -> wrong `key` path (or
unreadable key), wrong bastion `host`/`port`/`user`, the bastion host key
changed, or `local_port` already in use. Test the SSH leg manually:
`ssh -N -p <port> -i <key> <user>@<host> -L 127.0.0.1:<local_port>:<remote_host>:<remote_port>`.

**"Connection refused" / "timed out"** -> the tunnel came up but the DB target
is wrong. `remote_host`/`remote_port` must be the DB's address **as seen from
the bastion**, not your laptop.

**A tool returns a transport error after ~15 s** -> the tunnel is down or
half-open: its local port accepts but nothing answers. The error's `hint`
names the way out: `db-tunnel status <connection>`, then `db-tunnel up
<connection>` if it is down, then retry (where that CLI is not installed,
whatever runs the tunnel). Raise `handshake_timeout` only for a genuinely
slow first hop.

**"Unknown connection" / wrong connection used** -> the `connection` name must
match a `[section]` in `db.ini`. Run `list_connections()`. Check
`SQL_BUDDY_DEFAULT_CONNECTION`.

**"Write operation blocked by sql-buddy's read-only guard"** -> working as
intended. SQL Buddy cannot change data; use a different tool.

**Agent keeps querying the wrong database for a table** -> have it call
`find_table("table_name")` first.

**An `ssh -N` process lingers after SQL Buddy exited** -> a hard kill
(`SIGKILL` / power loss) can orphan it; harmless but holds the ports. Reclaim
with `pkill -af 'ssh -N'`.

**`db.ini` shows up in `git status`** -> stop, do **not** commit it. If already
tracked, remove it from history (it holds live credentials):
`git rm --cached connections/config/db.ini`.

---

## Security model

- **Read-only enforced in code**, before any SQL reaches the network. Write
  keywords (`INSERT`, `UPDATE`, `DELETE`, `DROP`, `ALTER`, `TRUNCATE`, …) are
  rejected by a guard layer wrapping every connection.
- **Credentials stay local** — in `db.ini` on your machine, never sent to any
  third party.
- **SSH tunnels bind to localhost only** (`127.0.0.1`) — forwarded DB ports
  aren't exposed on your LAN. Key-based auth; the key never leaves your machine.
- **`LIMIT` is always applied** to `SELECT`/`WITH` (default 10, hard cap 2000).
- **`db.ini` is gitignored.** Verify with `git status` before every push.
