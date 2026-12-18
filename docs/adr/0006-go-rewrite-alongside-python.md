# ADR 0006: Go rewrite alongside the Python tool

- Status: accepted
- Date: 2026-12-18
- Supersedes: nothing (the Python tool keeps shipping as recorded in
  [ADR 0003](0003-release-via-github-actions-trusted-publishing.md),
  [ADR 0004](0004-published-as-sqlbuddy-nwi.md) and
  [ADR 0005](0005-gitea-source-of-truth-github-public-mirror.md))

## Context

SQL Buddy is a long-running MCP server that an AI agent calls hundreds of
times a day. The Python implementation works, but its runtime keeps costing
more than the code does:

- **Incident 2026-12-18.** A half-open SSH tunnel parked MCP calls for up to
  900 s. The driver's read timeout also covers the first hello, so a dead
  forward was never detected; the error hint that eventually surfaced then
  sent agents straight into another hanging call. The fix is a timeout
  redesign, and every such fix needs a 3.11 + uv environment and a reinstall
  on each machine before it takes effect.
- **Toolchain weight.** Python needs 3.11 plus uv, and a reinstall after every
  fix. A single static binary has none of that.
- **Dependency surface.** 38 dependabot alerts had to be cleared for 0.4.1.
- **A port is owed anyway.** The Python MCP SDK still needs a 2.x port.

## Decision / mechanism

1. **Go lives in the same repo, under `go/`, as its own module.** Module path:
   `github.com/yyx462/sql-buddy/go` (`go/go.mod`). The path is nominal —
   nothing outside the repo imports it; the binary is built from `go/`. The
   Go code follows the repo's layout conventions (`cmd/sql-buddy`,
   `internal/…`) so the config reader cannot be imported by another module.
2. **The Python tool keeps shipping.** Releases stay on PyPI as
   `sqlbuddy-nwi` (ADR 0004); nothing in the Python tree, `pyproject.toml`,
   `test.yml` or `release.yml` changes because of the rewrite.
3. **Switch only after a shadow run.** The Go binary runs beside the Python
   server against the same `db.ini`; outputs are compared before any user is
   moved. Until then the Go build is not a release artifact.
4. **Port order**, each stage a separate PR with its own tests:
   1. config (this ADR's stage, `go/internal/config`);
   2. the read-only guard (the **Locked** layer);
   3. the 9 MCP tools (`server.py:145-249`) on
      `github.com/modelcontextprotocol/go-sdk/mcp`;
   4. the tunnel manager (`tunnel.py`);
   5. the CLI (`cli.py`) and the setup wizard (`init.py`).
5. **Windows stays supported.** `go.yml` builds and tests on linux, darwin
   and windows at every stage; the config reader resolves the same per-user
   config dir as the Python tool on all three.

### Stage list

| Stage | Delivers | Done when |
|---|---|---|
| 1a — scaffold + config (this PR) | `go/go.mod`, `cmd/sql-buddy` (prints the version), `internal/config`: `db.ini` reader with the PR #36 rule — a key the driver does not accept is dropped, never forwarded — honouring `SQL_BUDDY_CONFIG`; `.github/workflows/go.yml` | `go vet ./...` and `go test ./...` green on linux/darwin/windows; Python lane unchanged and green |
| 1b — read-only guard | The **Locked** layer in Go: the Write-keyword check that every SQL path must pass, with the Python test vectors replayed | The same Query is accepted or rejected by both implementations |
| 2 — MCP tools | The 9 tools on the Go MCP SDK, same tool and parameter names, LIMIT semantics and cache model | Tool-by-tool diff against the Python server on recorded calls |
| 3 — tunnel manager | Self-managed SSH tunnels (`persistent_port`, generation bump, reconnect) without a Python runtime | The 2026-12-18 half-open scenario fails fast in Go |
| 4 — CLI + wizard | `cli.py` and `init.py` equivalents, including `sql-buddy mcp` entry | `test.yml`'s checks pass for the Go binary |
| 5 — shadow run and switch | Both servers run side by side; the switch is a separate decision | Recorded parity over a shadow period, then a follow-up ADR |

## Consequences

- **Two implementations during the shadow period.** Every `db.ini` semantic
  (section names, defaults, `SQL_BUDDY_CONFIG`) must land in both; the Go
  tests use scratch INI files with the same shapes as
  `tests/test_ini_foreign_keys.py` so the parity is pinned, not assumed.
- **The accepted-key allow-lists are frozen in Go.** Python reads them from
  the drivers' signatures at import time (pymysql 2.2.8, clickhouse-driver
  0.2.10); Go carries explicit copies in `internal/config`. A driver upgrade
  that adds a key needs a Go edit — the trade for not importing a driver to
  read a config file.
- **Go is stricter about an unknown connection type.** A section with no
  `type` and an unrecognised name prefix fails `Load`; Python only fails on
  first use. The allow-list cannot be chosen without the type, and keeping
  every key would break the PR #36 rule.
- **Encoding parity is partial.** Stage 1a reads UTF-8 and strips a BOM; the
  Python `gbk`/`mbcs` fallback for non-UTF-8 files is ported with the
  connection stage, which is when a non-ASCII value can first matter.
- **CI cost.** One new workflow, three OS cells, no Python dependency. The
  Python matrix in `test.yml` is untouched.
- **Publishing is unchanged.** Nothing in `go/` is packaged: PyPI remains the
  only artifact channel until stage 5 decides otherwise.
