# @yyx462/sqlbuddy

Read-only access to MySQL and ClickHouse for AI agents, over MCP.

```bash
npm install -g @yyx462/sqlbuddy
sql-buddy init              # answer a few questions
sql-buddy doctor --connect  # shows OK for each database
sql-buddy mcp print         # the block that connects your agent
```

Agents: `sql-buddy agents` prints the guide that shows how to set this up for
someone (what to ask, how to write the settings, how to check it). The same
guide ships in this package as `AGENTS.md`.

This package installs one small program for your platform; nothing is
downloaded or run at install time beyond that.

Full documentation: https://github.com/yyx462/sql-buddy
