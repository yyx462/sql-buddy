# ADR 0006: Go rewrite alongside the Python tool

- Status: accepted
- Date: 2026-12-18
- Supersedes: nothing (the Python tool keeps shipping as recorded in
  [ADR 0003](0003-release-via-github-actions-trusted-publishing.md),
  [ADR 0004](0004-published-as-sqlbuddy-nwi.md) and
  [ADR 0005](0005-gitea-source-of-truth-github-public-mirror.md))

## Context

SQL Buddy is a long-running MCP server that an AI agent calls many times a
day. It works, but its cost keeps landing on the runtime rather than on the
code:

- **Incident 2026-12-18.** A half-open SSH tunnel parked MCP calls for up to
  900 s. The driver's read timeout also covers the first hello, so a dead
  forward was never detected — and when the error finally surfaced, its hint
  sent the agent straight into another hanging call. The fix is a timeout
  redesign: a handshake bounded independently of the long reads a slow query
  legitimately needs.
- **Toolchain weight.** Python needs 3.11 plus uv, and a reinstall on every
  machine after every fix before it takes effect.
- **Dependency surface.** Clearing the 38 dependabot alerts took the whole
  0.4.1 release.
- **A port is owed anyway.** The Python MCP SDK still needs its 2.x port;
  `pyproject.toml` pins `mcp>=1.0.0,<2` until then.

## Decision / mechanism

1. **Rewrite in Go, in the same repo, under `go/`.** The directory is its
   own module (`github.com/yyx462/sql-buddy/go`, `go/go.mod`), so the
   Python packaging — the flat layout and `pyproject.toml`'s
   `[tool.setuptools]` module list — is untouched. Nothing outside the repo
   imports the module; the binary is built from `go/`.
2. **Keep shipping the Python tool.** Releases stay on PyPI as
   `sqlbuddy-nwi` (ADR 0004). Users switch only after a shadow run proves
   the Go tool against the Python behaviour; until then the Go build is not
   a release artifact and `release.yml` does not change.
3. **Same contract.** The Go binary reads the same `db.ini` — the per-user
   config dir, or `$SQL_BUDDY_CONFIG` — and will expose the same MCP tools
   with the same names, arguments, result shapes and hints. A Query gets the
   same verdict, and a blocked Query the same error text, from either
   implementation.
4. **Guard first.** The read-only guard and the config reader land before
   any tool exists, ported behaviour for behaviour and pinned against the
   Python code itself (see *Parity is pinned, not assumed*). Every SQL path
   in the Go tool crosses the guard: agent Queries through
   `security.CheckQuery` at the tool door, every statement — internal SQL
   included — through `security.FilterSQL` at the driver.
5. **Official Go SDK, verified before use.** The MCP server will be built on
   `github.com/modelcontextprotocol/go-sdk/mcp` (latest tag `v1.9.1` when
   this was written). The surface stage 2 needs, as read from `go doc` of
   that version: `mcp.NewServer(&mcp.Implementation{Name, Version}, *mcp.ServerOptions)`;
   the generic `mcp.AddTool(server, &mcp.Tool{Name, Description}, handler)`,
   which derives the input schema from a Go struct; `Server.AddResource`;
   `Server.Run(ctx, &mcp.StdioTransport{})`; and
   `mcp.NewStreamableHTTPHandler(getServer, opts)`, an `http.Handler` for
   the shared-server mode. Results are `*mcp.CallToolResult` holding
   `mcp.TextContent`. The dependency is added in stage 2, when it is first
   imported — `go mod tidy` would drop it from stage 1.
6. **Layout.** Small public surfaces, one package per seam:

   ```text
   go/
   ├── cmd/sql-buddy/      # entry: `version` works; everything else says "not ported yet" and exits 2
   └── internal/
       ├── config/         # db.ini reader: configparser semantics, ConnectionType, PR #36 DriverKeys
       ├── security/       # the read-only guard (Locked layer) + the db_security.py redaction
       ├── db/             # stage 2/3: drivers, Locked executor; handshake ≤ 15 s, query reads 900 s
       ├── mcp/            # stage 2: the 9 tools, the resource, run_http
       ├── pystr/          # the Python str semantics the port must reproduce (strip, upper, repr, slicing)
       └── homepath/       # `~` expansion for $SQL_BUDDY_CONFIG / $SQL_BUDDY_ENV_FILE
   ```

7. **Windows stays supported** at every stage: `go.yml` builds and tests on
   linux, darwin and windows, and the config reader resolves the same
   per-user config dir as the Python tool on all three.

### Staged plan

Each stage is its own PR with its own tests. Line numbers are where each
piece lives in the Python tree at the time of this ADR.

| Stage | Ports | Done when |
|---|---|---|
| **1 — decision, scaffold, config, guard** (this PR) | `docs/adr/0006`; `go/go.mod`; `cmd/sql-buddy`; `internal/config` (`connections/config_util.py` + the config half of `connections/manager.py`: `read_config`, `config_path`, `resolve_env`, `connection_type`, the PR #36 key filter); `internal/security` (`connections/readonly.py`, the tool-layer rule in `db_query.py`, and `db_security.py`); `.github/workflows/go.yml` | `go vet ./...` and `go test ./...` green on linux/darwin/windows; the Python oracle tests agree on every vector; the Python lane is unchanged and green |
| **2 — drivers and the MCP tools** | `internal/db`: the drivers behind a Locked executor with the handshake bounded by a context deadline (15 s default) and query reads at 900 s — the incident's fix; `internal/mcp`: `query` (`server.py:145`), `check_connection` (:157), `get_table_definition` (:173), `get_info` (:183), `get_history` (:193), `list_connections_tool` (:203), `list_tables_tool` (:212), `find_table` (:228), `explain` (:249), the configured-tables resource (:124) and `run_http` (:266), with `db_query.py` behind them — the auto-LIMIT (default 10, max 2000), the query history and the 3-day caches, `clean_db_error`, and `_hint_for` keyed on the typed errors | Tool-by-tool diff against recorded calls to the Python server: same names, arguments, result shapes and hints |
| **3 — tunnel manager** | `tunnel.py` (360 lines, Auto mode): `[ssh:*]` blocks, one supervised `ssh -N` per bastion, port-forward readiness, generation bump and client rebuild on restart, the bounded stderr tail; the tunneled-Connection glue of `manager.py` (connect to `localhost:local_port`, the WSL host override) | The 2026-12-18 half-open scenario fails fast in Go, under the fake-ssh lifecycle tests ported from `tests/test_tunnel.py` |
| **4 — CLI and setup wizard** | `cli.py` (1189 lines): `doctor`, `mcp print` / `mcp add` (MCP client registration), `version`, `update-check`; `init.py` (528 lines): the setup wizard, including `--non-interactive --json-stdin` | `test.yml`'s checks pass for the Go binary; the wizard writes a `db.ini` both tools read identically |
| **5 — Windows hardening, shadow run, switch** | The Windows specifics (`docs/windows-trae.md`): GUI-spawned process flags, console encoding, the `mbcs` rung of the encoding ladder; then both servers side by side on the same `db.ini` | Recorded parity over a shadow period, then a follow-up ADR decides the switch |

## Consequences

- **Two implementations during the shadow period.** Every `db.ini` semantic
  and every guard rule must land in both. Parity is enforced in one
  direction by tests: the Go test tables hold verdicts *recorded* from the
  Python code, and two env-gated tests re-run the Python implementation over
  the same inputs whenever a Python interpreter is available:

  ```bash
  cd go && SQL_BUDDY_PYTHON=../.venv/bin/python go test ./... -run Python
  ```

  Run that after any change to the Python guard or reader, then update the
  rows it reports.

- **The accepted-key vocabulary is the Go drivers'.** Python reads its
  allow-lists from the Python drivers' signatures at import time. The Go
  tool talks to different driver libraries, so `internal/config` enforces a
  vocabulary it does not define: the driver layer passes its key set to
  `Section.DriverKeys` and logs the dropped names, never their values.

- **Known gaps carried over, to close in both tools before the switch.** The
  port is behaviour for behaviour, so the Python guard's gaps are Go's too.
  They are pinned by tests so a fix is a deliberate, visible change:
  - A `WITH`-prefixed `UPDATE`/`DELETE` passes both layers (the prefix
    short-circuits the keyword scan; MySQL 8 accepts CTE-prefixed DML). A
    read-only DB user is the only backstop. **Tier-1 finding against the
    Python tool.**
  - Stacked statements (`SELECT 1; DROP TABLE t`) pass both layers; the
    drivers' no-multi-statement defaults are the backstop. Stage 2 must keep
    `multiStatements=false` for MySQL and verify the ClickHouse driver.
  - The Write-keyword list is not a complete DDL/DML list (`RENAME`,
    `OPTIMIZE`, `SYSTEM`, `ATTACH`, a non-global `SET` are absent); only the
    tool layer's leading-keyword rule stops them. Internal SQL must stay
    tool-authored and still cross `FilterSQL`.
  - Python's parse errors quote the malformed line, which can carry a
    password into the error JSON an agent sees. Go withholds it (below).

### Behaviours not ported 1:1

| # | Python behaviour | Go behaviour | Why |
|---|---|---|---|
| 1 | A malformed `db.ini` fails with the offending line quoted (`ParsingError`, `MissingSectionHeaderError`). | Same error class, line numbers and wording (`Source contains parsing errors: '<string>'` … `[line  N]:`), with the line's content withheld. | A line missing its `=` is often a password; Tier-1 says it never reaches a response. Worth fixing in Python too. |
| 2 | Driver key sets are read from the Python drivers' signatures. | `internal/config` defines none; the Go drivers declare theirs in stage 2. | The Go drivers are different libraries with different keywords. |
| 3 | Driver defaults (ports 9000/3306, `connect_timeout` 10, read timeouts 900) are injected by `manager.py`'s client factories. | Belong to `internal/db` (stage 2), where the handshake default is 15 s by design. | They are driver policy, not file semantics; the handshake bound is the point of the rewrite. |
| 4 | `config_path()` also looks checkout-relative (`connections/config/db.ini`), located from the Python source file. | `$SQL_BUDDY_CONFIG` or the per-user dir only. | A compiled binary has no source file; the shadow run points both tools at one file with the override ADR 0002 already defines. |
| 5 | `db_security.install()` also picks up `.env`/`.env.local` next to the Python source. | Only `$SQL_BUDDY_ENV_FILE` is loaded. | No source dir; scanning the cwd would let any directory an MCP client launches from inject environment. |
| 6 | `sys.excepthook` / `threading.excepthook` and a root-logger `SensitiveValueFilter` sanitize whatever reaches stderr. | No interpreter-level hooks exist: `SanitizeText` runs at the points that write (history, tool results), `RedactingWriter` wraps the log sink. | Go has no excepthook; a recovered panic is sanitized explicitly in stage 2. |
| 7 | The encoding ladder's Windows `mbcs` rung (the system ANSI code page). | Not ported; `gbk` is, and the UTF-8-with-replacement last resort covers the rest. | Needs the Win32 ANSI code page; revisit in stage 5. |
| 8 | `cache_dir_path()` (history and cache dirs) and `config_write_path()` / `is_checkout()` (the wizard's write target). | Not in stage 1. | They belong to the tools (stage 2) and the wizard (stage 4). |
| 9 | `str.upper()`'s Greek and Armenian full case mappings. | `pystr.Upper` reproduces the ones that spell ASCII letters (`ß` → `SS`, the Latin ligatures). | The others never spell a keyword; they can only alter the `Got:` excerpt of such a Query. |
| 10 | `_SENSITIVE_VARS`, the set of sensitive variable *names*, is collected but never read. | Only the values are kept. | Dead state. |

- **CI cost.** One new workflow, three OS cells, no Python dependency. The
  Python matrix in `test.yml` and the release workflow are untouched.
- **Publishing is unchanged.** Nothing in `go/` is packaged: PyPI remains
  the only artifact channel until stage 5 decides otherwise.
