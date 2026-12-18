// Command sql-buddy is the Go port of the SQL Buddy MCP server (ADR 0006).
// Stage 1a: it reports its version and exits 0; the tools follow in later
// stages.
package main

import (
	"fmt"
	"io"
	"os"
)

// Version tracks the Python tool's release (_version.py) so a shadow run
// can tell which pair it compared.
const Version = "0.4.2"

// run prints the version and returns the process exit code.
func run(out io.Writer) int {
	fmt.Fprintf(out, "sql-buddy %s\n", Version)
	return 0
}

func main() {
	os.Exit(run(os.Stdout))
}
