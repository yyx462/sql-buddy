package main

import (
	"strings"
	"testing"
)

// TestVersionPrintsTheTrackedRelease: the three spellings cli.py dispatches
// to `version`, each printing the version line and exiting 0.
func TestVersionPrintsTheTrackedRelease(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-V"} {
		var out, errOut strings.Builder
		if code := run([]string{arg}, &out, &errOut); code != 0 {
			t.Errorf("%s: exit code = %d, want 0", arg, code)
		}
		if got, want := out.String(), Version+"\n"; got != want {
			t.Errorf("%s: output = %q, want %q", arg, got, want)
		}
		if errOut.Len() != 0 {
			t.Errorf("%s: unexpected stderr %q", arg, errOut.String())
		}
	}
}

// TestEverythingElseRefusesInsteadOfPretending: an MCP client launches the
// server with no arguments. Until the tools are ported that must fail at
// once on stderr with a non-zero code — never exit 0 looking like a server.
func TestEverythingElseRefusesInsteadOfPretending(t *testing.T) {
	for _, args := range [][]string{nil, {"serve"}, {"mcp"}, {"doctor"}, {"http"}, {"version", "extra"}} {
		var out, errOut strings.Builder
		code := run(args, &out, &errOut)
		if code != 2 {
			t.Errorf("%q: exit code = %d, want 2", args, code)
		}
		if out.Len() != 0 {
			t.Errorf("%q: wrote to stdout %q, want nothing", args, out.String())
		}
		if msg := errOut.String(); !strings.Contains(msg, "not ported yet") {
			t.Errorf("%q: stderr = %q, want it to say the command is not ported yet", args, msg)
		}
	}
}
