# ADR 0007: v2 — designed from measured use, not ported 1:1

- Status: accepted
- Date: 2026-12-20
- Amends: [ADR 0006](0006-go-rewrite-alongside-python.md) — its "Same
  contract" point and its staged plan from stage 2 on
- Decisions by: the owner, 2026-12-19. Each decision below names the
  alternative it beat.

## Context

ADR 0006 scheduled a behaviour-for-behaviour port: the same nine tools, the
same result shapes, and the same tunnel manager, in Go. Before stage 2
started, the tool's real use was measured: 16 days of MCP calls as the agent
host recorded them, 3,521 queries from the query history, the host's process
log, and the code paths those calls hit. The measurements say a 1:1 port
would copy the costs along with the behaviour.

### What the measurements showed

Every value below is an aggregate of the real system — no SQL text, no
Connection name, no credential.

| Fact | Measured value |
|---|---|
| Calls in 16 days (2026-12-03 → 2026-12-18) | 6,005: 91% `query`, 4.1% `get_table_definition`, 0 `get_history` |
| Typical query | p50 0.6–0.8 s on every Connection |
| Slowest Connection (MySQL) | p99 332 s, max 766 s; 46 of its 1,000 queries ran over 60 s |
| Where the time goes | 50 queries (1.4%) hold 59% of all query time |
| A dead tunnel | each call waits 900 s; agent steps of 1,139–1,185 s on 2026-12-18; two sessions lost 2 h 54 m |
| One waiting call | freezes the whole server — a call that only reads db.ini waited 1,179 s |
| The agent host gives up at 60 s | 31 calls cut (Jul–Oct); the server kept running every one |
| Agent errors | 11% of queries (Jul–Oct) |
| Processes | 203 starts in 20 days; 225 ms to start, 87.8 MiB peak each |
| DB connections | one per call, never reused or closed |
| Output size | 54% (query rows) and 15% (table definition) of today's size carry the same information |
| Concurrency | 7+ agent sessions on one Connection in the same second; one agent step sending 7 requests at once |
| Go floor (the stage-1 scaffold) | 1.9 ms to start, 3.6–3.8 MiB, a 2.3 MB binary |

### Four faults the measurements named

1. **The first hello waits under the query timeout.** Both Python drivers
   read the database's greeting under the long read timeout (900 s), so a
   tunnel whose local port accepts and whose far side is dead parks every
   call for 15 minutes.
2. **A sync tool blocks the server.** The Python MCP SDK runs sync tool
   functions inline on the event loop, so while one call waits nothing else
   is answered — not a cancellation, not a call that only reads a file.
3. **Nothing bounds a statement on the database.** No execution-time limit is
   sent, and the driver's read timeout never fires while progress packets
   keep arriving. The agent host's own 60 s timeout abandons the call and the
   statement keeps loading the database.
4. **The error hint sends the agent back into the wait.** A transport error
   advises `check_connection`, which is the same 900 s wait again.

## Decision / mechanism

### D1 — Go, redesigned from the measurements

Chosen over a strict 1:1 port and over fixing the Python tool in place.

- **Kept:** the Locked layer and its verdicts (ADR 0006), the tool names and
  arguments of the eight tools agents use, the auto-LIMIT rule (default 10,
  max 2000) and the `hint` field on every error.
- **Changed:** result shapes (D1a), the time model (D2), connections (D3),
  the transport (D4), the deployment (D5).
- **`get_history` leaves MCP.** It had 0 calls in 16 days and returns about
  50 KB per call when used; `sql-buddy history` (a CLI command) replaces it.

#### D1a — Compact result shapes

- `query` returns `{"columns": [...], "rows": [[...], ...], "row_count": n,
  "elapsed_ms": x}` — a column list plus value lists, no indentation, HTML
  characters unescaped. Today's rows are objects that repeat every column
  name: 739.6 KB of them fit in 401.8 KB (302 largest outputs).
- `get_table_definition` returns columns as `[name, type, comment]` lists
  plus the keys, without a second copy of the DDL text; `include_ddl=true`
  adds it back. 275.7 KB fit in 42.6 KB (62 outputs).

Both figures come from the largest outputs, so they are upper bounds; the
stage gates are set at 60% and 20%.

### D2 — One deadline per call, enforced on the database

Every call carries one budget, `timeout_s`: default 60 s, at most 900 s.
Chosen by the owner over 45/300 and 30/120.

- The budget covers the whole call: waiting for a pool connection, dialing,
  the first hello, the pre-use ping, the statement, and reading the result.
- The same budget is sent to the database — ClickHouse
  `max_execution_time`, the MySQL session's `max_execution_time` — so a
  statement that outlives its caller is stopped by the server, not only
  abandoned by the client.
- A cancellation (MCP `notifications/cancelled`, a closed HTTP request)
  cancels the same context. Each request runs on its own goroutine, so one
  waiting call delays nothing else.
- **A connect attempt is bounded by a 10 s hello timeout as well**, so on a
  dead tunnel a call returns after the shorter of its budget and 10 s. The
  ClickHouse driver reads the first hello under its own dial timeout, not
  under the caller's context (measured against a listener that never
  answers), so the engine wraps every connect in its own deadline.
- **A cancel must be handed to MySQL explicitly.** MySQL notices a vanished
  client late: measured, a cancelled statement was still running on the
  server 5 s later. When a caller abandons a statement the engine therefore
  sends `KILL QUERY <id>` for that line's own connection id over a second
  line; measured afterwards, nothing is running 1.1 s after the cancel.
  ClickHouse stops a statement as soon as the client disconnects (measured:
  nothing running 1.4 s after). The `KILL QUERY` is the one internal
  statement that does not cross the Locked layer — it carries only a number
  the server gave the engine, and MySQL lets an account stop only its own
  threads. Reviewers treat it as Tier-1 sensitive.
- **Known cost:** the agent host's direct-call timeout is also 60 s. At the
  same value the agent may see the host's empty timeout instead of the
  tool's hint. The host's Code Mode calls ran past 1,000 s, so the hint
  arrives there; a host timeout above 60 s, or a lower default, removes the
  race.
- **2026-12-21, measured on a slow tunnel:** a cold MySQL handshake took
  0.7–7.7 s and the ClickHouse hello 2.9 s, so the health check's 5 s
  reported a live database as down, and its hint pointed at a tunnel that
  was up. `check_connection` and `doctor --connect` now wait 15 s
  (`timeout_s`, at most 60: a check that can wait as long as a query is no
  check), and for a Connection behind a tunnel the hint tells a tunnel that
  is up (its local port accepts a connection) from one that is down, and
  whether the wait ended at the call's budget (`timeout_s` helps) or at the
  limit on one connect attempt (it does not). The engine still opens
  nothing: it looks at the port and closes at once.

### D3 — A pool per Connection: 8 lines kept, 32 at most

Chosen by the owner over 16/64 and over no cap.

- Keys in db.ini: `pool` (kept open, default 8) and `max_pool` (hard cap,
  default 32). Lines opened beyond `pool` close after 5 idle minutes.
- 8 covers the 7 concurrent sessions the measurements saw, plus one spare;
  32 absorbs bursts. Twenty-four parallel statements all run; the 33rd waits
  on its own deadline and then gets a pool-busy error.
- **Checked before use:** a pooled line is pinged with a 3 s bound; a line
  that fails is dropped and replaced once. On MySQL that ping also reads the
  line's connection id, the number a later cancel needs. On ClickHouse the
  driver health-checks every reused line itself and replaces a bad one.
  Today's tool has no cap at all — seven copies of one 107 s statement hit
  the same Connection in the same second.
- **Session state never passes between callers.** A statement that changes
  it — `USE`, a user variable — runs, then its line is closed instead of
  returned to the pool.

### D4 — The Go tool opens no ssh

Chosen by the owner over porting `tunnel.py`.

The address of a Connection is resolved from db.ini, first match wins:

| db.ini keys | The Go tool connects to |
|---|---|
| `persistent_port` | `127.0.0.1:<persistent_port>` — a tunnel another tool owns |
| `local_port` | `127.0.0.1:<local_port>` — a tunnel the Python tool opened; it works only while that process lives |
| `host`, `port` | direct; port defaults to 9000 (ClickHouse) or 3306 (MySQL) |

`[ssh:*]` blocks and the `tunnel` key are read by the Python tool only. A
section whose `persistent_port` equals its `local_port` is refused: the two
belong to different tunnel systems. When a `persistent_port` address refuses
the connection, the error's hint names the command that opens the tunnel.
With `tunnel_auto_up = true` in the section the tool runs `db-tunnel up
<connection>` itself, once, and retries; the default is the hint only.

Users who need the tool to open its own ssh keep the Python tool.

### D5 — One shared daemon; stdio stays as a fallback

- `sql-buddy serve` runs the server over streamable HTTP on loopback and is
  the mode every agent connects to: one process, one pool per Connection.
  A launchd unit template ships with it.
- `sql-buddy mcp` runs the same server over stdio in its own process, for a
  client that cannot connect to a daemon.
- **Cost:** shared fate — if the daemon dies every agent loses database
  access until launchd restarts it.

### D6 — Plain files with a single writer

The daemon is the only writer, so one file per fact is enough: the
definition and info caches are JSON written by rename, and the query log is
append-only JSONL, one line per call. No SQLite: the cgo binding breaks the
single-binary goal and the pure-Go engine is a large dependency tree. The
tool writes under its own directory so a shadow run never touches the Python
tool's caches.

### D7 — The Locked layer unchanged, plus a third lock

The stage-1 guard stands as ported. On top of it the engine asks the
database for its read-only mode, and the live gate proves a statement still
runs with `max_execution_time` beside it on both engines:

- **MySQL:** every new line sets `transaction_read_only = ON`.
- **ClickHouse:** every statement is sent with `readonly=1` — except one
  that carries a `SETTINGS` clause of its own. The server rejects such a
  clause on a read-only line (measured: "Cannot modify 'max_block_size'
  setting in readonly mode"), and 315 of the 2,145 recorded ClickHouse
  queries (15%) carry one, `max_execution_time` most often. For those the
  Locked layer and the read-only database user remain the backstop, exactly
  as in ADR 0006. A server without either variable still connects; the
  engine stops asking for it.

The read-only database user remains the backstop everywhere.

### D8 — The tool measures itself

One structured line per call, with no SQL text and no credential: time,
Connection, tool, latency, rows, bytes, status and error kind. The query
log adds the statement's hash and its redacted text. `sql-buddy usage`
prints the census this ADR needed a 4 GB session store to produce;
`sql-buddy history` replaces `get_history`.

## Staged plan

Replaces ADR 0006 stages 2–5. Each stage is its own PR with its own tests.

| Stage | Delivers | Done when |
|---|---|---|
| **v2-1 engine** | `internal/engine`: the pool, the deadline, the server-side time limit, cancellation, the pre-use ping, compact rows and typed errors with hints; the drivers' key vocabulary | Unit tests green against in-process fakes — a listener that never answers, a driver stub. Live gate: a slow statement is stopped on the database; the time limit is accepted beside read-only; 24 parallel statements all run and the 33rd is refused; a listener that never answers returns inside the budget |
| **v2-2 tools and server** | `internal/mcp` and `cmd`: the eight tools, `serve`, `mcp`, the definition and info caches, the query log, `usage`, `history` | Parity vectors against the Python tool for names, arguments, the LIMIT rule and hints; output at 60% (query) and 20% (definition) of today's size or less on a recorded corpus |
| **v2-3 transport and daemon** | The db-tunnel client, the launchd template, the docs | A refused tunnel returns its hint in under 1 s; eight concurrent sessions reach one process |
| **v2-4 shadow and switch** | Both tools on one db.ini; the guard gaps ADR 0006 lists closed in both | Parity over a shadow period, then a follow-up ADR |

## Consequences

- **Shadow comparisons are semantic.** Result shapes differ from stage v2-2,
  so a shadow run parses both outputs and compares values, never bytes.
- **The Python tool keeps shipping** (ADR 0006). Its nine tools, its tunnel
  manager and its wizard are unchanged here.
- **Costs kept on screen:** shared fate (D5); the 60 s race (D2); a long
  statement holds a pool line for up to 900 s (D2, D3); no result cache —
  the owner's choice — so identical heavy statements still run once per
  session; one extra round trip per call for the pre-use ping (D3), measured
  at the live gate.
- **The stage-1 packages are unchanged.** The engine redacts each
  Connection's password out of every error itself.
- **The module now needs Go 1.26:** the official ClickHouse driver requires
  it.
- **A broken edit of db.ini never takes the daemon down.** It keeps the last
  good copy and logs the parse error by line number; a tool started with no
  good copy reports it.
- **ADR 0006's known guard gaps stay open until v2-4:** a `WITH`-prefixed
  DML, stacked statements, and the incomplete Write-keyword list. The
  read-only database user is the backstop meanwhile.
