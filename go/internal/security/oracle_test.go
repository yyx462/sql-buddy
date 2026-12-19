package security

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPythonOracle cross-checks every guardVector against the live Python
// tool, so the recorded table in readonly_test.go is verified, not trusted.
//
// Skipped unless SQL_BUDDY_PYTHON names an interpreter that can import the
// Python tool from the repo root. From go/:
//
//	SQL_BUDDY_PYTHON=../.venv/bin/python go test ./internal/security -run Python
//
// Run it after any change to the Python guard, then update the rows it
// reports. Nothing here reads db.ini or opens a connection: the Python
// functions under test return or raise before either.
func TestPythonOracle(t *testing.T) {
	py := os.Getenv("SQL_BUDDY_PYTHON")
	if py == "" {
		t.Skip("SQL_BUDDY_PYTHON not set: point it at a Python that can import the Python tool")
	}
	root, err := filepath.Abs(filepath.Join("..", "..", "..")) // the repo root
	if err != nil {
		t.Fatal(err)
	}
	// A relative interpreter path is taken from go/, where the documented
	// command runs (the test itself runs from its package directory).
	if !filepath.IsAbs(py) {
		if _, err := exec.LookPath(py); err != nil {
			py = filepath.Join(root, "go", py)
		}
	}

	sqls := make([]string, len(guardVectors))
	for i, v := range guardVectors {
		sqls[i] = v.sql
	}
	in, err := json.Marshal(sqls)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "-c", pythonOracle, root)
	cmd.Dir = root
	cmd.Stdin = bytes.NewReader(in)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("python recorder: %v\n%s", err, stderr.String())
	}

	var got []struct {
		Write   bool   `json:"write"`
		Allowed bool   `json:"allowed"`
		Filter  string `json:"filter"`
		Tool    string `json:"tool"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decoding the recorder's output: %v\n%s", err, out.String())
	}
	if len(got) != len(guardVectors) {
		t.Fatalf("recorder returned %d verdicts for %d vectors", len(got), len(guardVectors))
	}
	for i, v := range guardVectors {
		g := got[i]
		if g.Write != v.write {
			t.Errorf("%s: write = %v, Python says %v", v.name, v.write, g.Write)
		}
		if g.Allowed != v.allowed {
			t.Errorf("%s: allowed = %v, Python says %v", v.name, v.allowed, g.Allowed)
		}
		if g.Filter != v.filter {
			t.Errorf("%s: Locked-layer message = %q, Python says %q", v.name, v.filter, g.Filter)
		}
		if g.Tool != v.tool {
			t.Errorf("%s: tool-layer message = %q, Python says %q", v.name, v.tool, g.Tool)
		}
	}
}

// pythonOracle is the recorder: the Python guard's verdicts for a JSON list
// of Queries on stdin, as a JSON list on stdout.
const pythonOracle = `
import json, sys
sys.path.insert(0, sys.argv[1])
import connections.readonly as ro
import db_query
out = []
for sql in json.load(sys.stdin):
    is_write = ro._is_write_operation(sql)
    allowed = db_query._is_query_allowed(sql)
    fmsg = amsg = ""
    if is_write:
        try:
            ro._filter_sql(sql)
        except Exception as e:
            fmsg = str(e)
    if not allowed:
        try:
            db_query.execute_limit_query(sql, "zz-no-such-connection")
        except Exception as e:
            amsg = str(e)
    out.append({"write": is_write, "allowed": allowed, "filter": fmsg, "tool": amsg})
json.dump(out, sys.stdout)
`
