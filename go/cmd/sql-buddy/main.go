// Command sql-buddy is the Go port of the SQL Buddy MCP server (ADR 0006).
//
// Stage 1 ships the entry point, the shared db.ini reader and the read-only
// guard. The MCP tools, the tunnel manager and the CLI are not ported yet,
// so this build must never look like a working server: only `version`
// succeeds, everything else says so on stderr and exits 2. An MCP client
// that launches it fails loudly instead of waiting on a process that will
// never answer.
package main

import (
	"fmt"
	"io"
	"os"
)

// Version is the Python release this build tracks (_version.py and
// pyproject.toml), with the build marker that tells a shadow run's two
// binaries apart. Bump it with the release it tracks.
const Version = "0.4.2+go"

// run is the dispatcher: it returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-V") {
		fmt.Fprintln(stdout, Version)
		return 0
	}
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	fmt.Fprintf(stderr, "sql-buddy %s is the Go port at stage 1: it reads db.ini and enforces the read-only guard, "+
		"but `%s` is not ported yet — run the Python sql-buddy for it (ADR 0006).\n", Version, cmd)
	return 2
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
