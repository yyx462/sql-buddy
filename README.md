# SQL Buddy

[![npm](https://img.shields.io/npm/v/@yyx462/sqlbuddy)](https://www.npmjs.com/package/@yyx462/sqlbuddy)
[![PyPI](https://img.shields.io/pypi/v/sqlbuddy-nwi)](https://pypi.org/project/sqlbuddy-nwi/)

**Read-only database access for AI agents.** SQL Buddy is a small program on
your computer that lets an agent (Claude Code, OpenCode, Cursor and any other
MCP client) look at your **MySQL** and **ClickHouse** databases. It can look.
It can never change your data.

- **Read-only by design.** A statement that would change data is refused before
  it leaves your computer.
- **Nothing hangs.** Every call has a time limit (60 seconds), and the database
  itself stops the statement at that limit.
- **Your credentials stay with you.** Everything runs locally. Nothing is sent
  anywhere.

## Install

```bash
npm install -g @yyx462/sqlbuddy
```

This gives you the `sql-buddy` command: one ready-made program for your
platform. Nothing is downloaded or run at install time beyond that.

## What you need

| You need | In plain words |
|---|---|
| A database account that can only **read** | A login that may look at data but not change it. Ask your database administrator for one. |
| The database **address** | The machine's name or number (the host), and its door number (the port): `3306` for MySQL, `9000` for ClickHouse. |
| Whether a **jump host** sits in between | A jump host (also called a bastion) is the one machine that is allowed to reach the database from outside. If there is one, you connect through a **tunnel**: a secure tube from your computer to the database, by way of the jump host. |

## Set up

**1. Save your connections.** They go in one small file, `db.ini`:

```bash
sql-buddy init
```

It asks a few questions and writes the file so that only you can read it. Or
write it by hand:

```ini
[orders]
type     = mysql
host     = 127.0.0.1
port     = 3306
user     = your_readonly_user
password = your_password
database = shop
```

Behind a jump host, open the tunnel first and keep that command running:

```bash
ssh -N -o ExitOnForwardFailure=yes -p SSH_PORT -i ~/.ssh/THE_KEY \
    -L 127.0.0.1:13306:DB_HOST_AS_SEEN_FROM_THE_JUMP_HOST:DB_PORT USER@JUMP_HOST
```

Then use `host = 127.0.0.1` and `port = 13306` (the first number after `-L`).

**2. Check it.**

```bash
sql-buddy doctor --connect
```

It prints `ok` for each connection, or the reason it failed.

**3. Connect your agent.**

```bash
sql-buddy mcp print
```

This prints the settings block for your agent. MCP is the protocol agents use
to call tools. Add `--client claude` or `--client opencode` for those clients.
Put the block where your client keeps its MCP settings, then restart it.

> **Let your agent do all of this.** Tell it: *"Set up SQL Buddy for me."*
> The guide for that ships inside the tool (`sql-buddy agents`), and the server
> offers it as the `setup` prompt. It tells the agent what to ask you, step by
> step, even when you have no database account yet.

## What your agent can do

| Tool | It |
|---|---|
| `query` | runs one read-only statement |
| `find_table` | finds a table from part of its name, across every connection at once |
| `get_table_definition` | lists the columns of a table |
| `get_info` | shows how big a table is, without counting its rows |
| `list_tables_tool` | lists the tables of one database |
| `explain` | shows how the database plans to run a statement |
| `list_connections_tool` | lists your connection names |
| `check_connection` | shows why a connection fails |

## When something fails

Every failure comes back with a `kind` and a `hint`.

| `kind` | What it means | What to do |
|---|---|---|
| `timeout` | The statement ran longer than allowed. | Narrow it with a date filter or a `LIMIT`, or pass `timeout_s` (up to 900). |
| `transport` | Nothing answers at that address. | Is the tunnel running? Are host and port right? |
| `auth` | The user or the password is wrong. | Check them in `db.ini`. |
| `missing_table` | The table is not on that connection. | Call `find_table`. |
| `pool_busy` | Every connection is in use. | Retry in a moment. |
| `blocked` | The statement would change data. | SQL Buddy never does that. |

## Options

| Setting | Default | Meaning |
|---|---|---|
| `pool` in `db.ini` | `8` | Connections kept open for that database. |
| `max_pool` in `db.ini` | `32` | Connections at most. |
| `tunnel_auto_up` in `db.ini` | off | Run `db-tunnel up <connection>` when the tunnel port is closed. |
| `timeout_s` on `query` and `explain` | `60` | Seconds a call may take, `900` at most. |
| `SQL_BUDDY_CONFIG` | | Where `db.ini` is, if it is not in the default folder. |

Several agents at once share one server: run `sql-buddy serve` once and point
every client at `http://127.0.0.1:7801/mcp`. `sql-buddy usage` shows what was
called and how slow it was.

## The Python tool (v1)

The first version is still available: `pip install sqlbuddy-nwi`. It opens its
own ssh tunnel and has a setup wizard. Its guide is in
[`docs/setup.md`](docs/setup.md), its reference in
[`docs/reference.md`](docs/reference.md).

## For contributors

[`CONTRIBUTING.md`](CONTRIBUTING.md) has the rules, including how to keep
company information out of a public repository. [`AGENTS.md`](AGENTS.md) holds
the review rubric, [`UBIQUITOUS_LANGUAGE.md`](UBIQUITOUS_LANGUAGE.md) the terms,
and [`docs/adr/`](docs/adr/) the decisions. [MIT](LICENSE).
