package main

import (
	"strings"
	"testing"
)

func TestRunPrintsTheVersion(t *testing.T) {
	var out strings.Builder
	code := run(&out)
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if got, want := out.String(), "sql-buddy "+Version+"\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}
