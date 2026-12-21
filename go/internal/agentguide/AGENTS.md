# SQL Buddy: the guide for agents

You are setting up SQL Buddy for a person. It lets you run read-only queries on
their MySQL or ClickHouse databases. This guide says what to ask, how to write
the settings, and how to check that it works.

## The short path

```bash
npx @yyx462/sqlbuddy@latest version      # or: sql-buddy version once it is installed
sql-buddy init --json-stdin      # writes the settings; details below
sql-buddy doctor --connect        # shows OK or the reason for each connection
sql-buddy mcp print               # the block that connects an MCP client
```

## What you need from the person

Ask one question at a time, in plain words. Never guess a value.

1. **Which database: MySQL or ClickHouse?**
   If they do not know: MySQL is the common company database; ClickHouse is used
   for very large click and sales tables.
2. **A database account that can only read.**
   "Read-only" means the account can look at data but cannot change it.
   SQL Buddy refuses to change data anyway, and a read-only account is the
   second lock.
   If they have no account, ask their database administrator for one, or give
   the administrator these two lines to run (replace the words in capitals):

   ```sql
   -- MySQL 8
   CREATE USER READ_ONLY_USER IDENTIFIED BY 'A_PASSWORD';
   GRANT SELECT ON THE_DATABASE.* TO READ_ONLY_USER;
   -- ClickHouse
   CREATE USER READ_ONLY_USER IDENTIFIED WITH sha256_password BY 'A_PASSWORD';
   GRANT SELECT ON THE_DATABASE.* TO READ_ONLY_USER;
   ```

3. **The address of the database as seen from this computer**: a host (the
   name or number of the machine, for example `db.internal` or `10.8.0.5`) and
   a port (a door number on that machine: `3306` for MySQL, `9000` for
   ClickHouse).
4. **Is there a jump host in between?** A jump host (also called a bastion) is
   the one machine that is allowed to reach the database from outside; people
   connect to it first, and it forwards them.
   - **No jump host:** use the address from step 3 as it is.
   - **A jump host:** the database is not reachable directly. Ask for the SSH
     login of the jump host (`user@host`, its SSH port, and the key file) and
     for the database address **as seen from the jump host**. Then open a
     tunnel, which is a secure tube from this computer to the database through
     the jump host:

     ```bash
     ssh -N -o ExitOnForwardFailure=yes -p SSH_PORT -i ~/.ssh/THE_KEY \
         -L 127.0.0.1:13306:DB_HOST_AS_SEEN_FROM_THE_JUMP_HOST:DB_PORT USER@JUMP_HOST
     ```

     Keep that command running. In the settings, the host is then `127.0.0.1`
     (this computer) and the port is the first number after `-L`, here
     `13306`. If the company has its own tunnel tool that listens on a local
     port, use that port the same way.
5. **User name, password, and the default database** (the one to search first;
   optional).

## Write the settings

The settings live in one small text file named `db.ini`. It holds the password,
so write it with the tool and never print it.

**As an agent, send the values on standard input**, not on the command line,
so the password never appears in a process list or a shell history:

```bash
sql-buddy init --json-stdin <<'EOF'
[{"type": "mysql", "name": "orders", "host": "127.0.0.1", "port": 13306,
  "user": "READ_ONLY_USER", "password": "A_PASSWORD", "database": "shop"}]
EOF
```

- `name` is one word you choose; the person and you will use it to name the connection.
- `port` is optional when it is the default (`3306` or `9000`).
- To replace a connection that already exists, add `"replace": true`.
- The tool creates the file with owner-only permissions and prints where it
  put it. It never prints the password back.

Without an agent, the person can run `sql-buddy init` with no options and
answer the questions.

## Check it

```bash
sql-buddy doctor --connect
```

| the line says | what it means | what to do |
|---|---|---|
| `ok in 40ms` | the connection works | go on |
| `FAIL … [transport]` | nothing answers at that address | is the tunnel running? are host and port right? |
| `FAIL … [auth]` | the user or the password is wrong | ask the person to check them |
| `FAIL … [timeout]` | the database did not answer within 15 s | read the line: if the tunnel is down, open it with `db-tunnel up NAME`; if the tunnel is up, the link or the database is slow: retry |
| `tunnel: db-tunnel is not on PATH` | there is no tunnel tool installed | fine when the database is reachable directly |

## Connect yourself

`sql-buddy mcp print` prints the settings block for an MCP client. MCP is the
protocol you use to call tools.

- **Claude Code:** the `claude` form of the block goes into `.mcp.json` in the
  project or into `~/.claude.json`.
- **OpenCode:** the `opencode` form goes into the `mcp` object of
  `opencode.jsonc`.
- **Other clients:** their MCP settings take the same block.
- **Several agents at once:** run `sql-buddy serve` once and let every client
  connect to `http://127.0.0.1:7801/mcp`. With one client, `sql-buddy` with no
  command is enough.

Then ask the person to restart their client.

## Use the tools well

| tool | use it to |
|---|---|
| `list_connections_tool` | see the connection names |
| `find_table` | find a table when you only know part of its name |
| `get_table_definition` | see the columns of a table before you write SQL |
| `get_info` | see how big a table is (it does not count rows, so it is fast) |
| `query` | run one read-only statement |
| `explain` | see how the database will run a statement |
| `list_tables_tool` | list the tables of one database |
| `check_connection` | find out why a connection fails |

A call that fails returns `error`, `kind` and `hint`. Follow the hint:

- `timeout`: the statement ran longer than allowed (60 seconds unless you pass
  `timeout_s`, at most 900). Narrow it with a date filter or a `LIMIT`.
- `pool_busy`: every connection is in use. Retry in a moment.
- `transport`: the address does not answer, usually because a tunnel is down.
- `missing_table`: call `find_table`.
- `unknown_column`: call `get_table_definition`.
- `blocked`: the statement would change data. SQL Buddy never does that.

Name tables as `database.table`. `query` adds `LIMIT 10` when a statement has
no limit.
