package config

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// TestPythonOracle cross-checks the reader against the live Python
// read_config (connections/config_util.py), so the expectations in
// config_test.go are verified, not trusted.
//
// Skipped unless SQL_BUDDY_PYTHON names an interpreter. From go/:
//
//	SQL_BUDDY_PYTHON=../.venv/bin/python go test ./internal/config -run Python
//
// Every input is a scratch file with fake values written by this test; the
// real db.ini is never read. Python's parse errors quote the offending line,
// the Go ones withhold it, so for those the oracle checks that both fail and
// compares the exact text only where no line content is involved (the two
// duplicate errors).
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

	gbk, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("[ck]\ntype = clickhouse\npassword = 假密码\n"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		body []byte
	}{
		{"oracle", []byte(oracleINI)},
		{"bom", append([]byte("\xef\xbb\xbf"), oracleINI...)},
		{"crlf", []byte("[a]\r\nk = v\r\n\tm = w\r\n")},
		{"gbk", gbk},
		{"undecodable", []byte("[ck]\nk = \xff\x80\n")},
		{"dup option", []byte("[a]\nk = 1\nk = 2\n")},
		{"dup section", []byte("[a]\nk = 1\n[a]\n")},
		{"no header", []byte("k = 1\n")},
		{"no value", []byte("[a]\nx\n")},
		{"empty key", []byte("[a]\n= v\n")},
		{"bastion layout", []byte("[ssh:prod]\nhost = bastion.example.com\n[ck]\ntype = clickhouse\ntunnel = ssh:prod\n")},
	}
	paths := make([]string, len(cases))
	for i, c := range cases {
		paths[i] = writeBytes(t, c.body)
	}
	encoded, err := json.Marshal(paths)
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(py, "-c", pythonOracle, root, string(encoded))
	cmd.Dir = root // a relative SQL_BUDDY_PYTHON resolves from the repo root
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("python recorder: %v\n%s", err, stderr.String())
	}
	var want []pythonRead
	if err := json.Unmarshal(out.Bytes(), &want); err != nil {
		t.Fatalf("decoding the recorder's output: %v\n%s", err, out.String())
	}
	if len(want) != len(cases) {
		t.Fatalf("recorder returned %d results for %d files", len(want), len(cases))
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := want[i]
			f, err := LoadFile(paths[i])
			if w.Error != "" {
				if err == nil {
					t.Fatalf("LoadFile accepted a file Python rejects with %s: %s", w.Error, w.Msg)
				}
				// Duplicate errors quote names only: the texts must agree.
				if w.Error == "DuplicateOptionError" || w.Error == "DuplicateSectionError" {
					if err.Error() != w.Msg {
						t.Errorf("message = %q, Python says %q", err.Error(), w.Msg)
					}
				}
				if strings.Contains(err.Error(), "S3CRET") {
					t.Errorf("error carries a value: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadFile: %v (Python reads it)", err)
			}
			got := describe(f)
			// Round-trip both through JSON so nil and empty compare alike.
			if !reflect.DeepEqual(throughJSON(got), throughJSON(w)) {
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(w)
				t.Errorf("read = %s\nPython reads = %s", gotJSON, wantJSON)
			}
		})
	}
}

func throughJSON(r pythonRead) pythonRead {
	b, _ := json.Marshal(r)
	var out pythonRead
	_ = json.Unmarshal(b, &out)
	return out
}

// pythonRead is the recorder's JSON shape for one file.
type pythonRead struct {
	Error    string                 `json:"error"`
	Msg      string                 `json:"msg"`
	Sections []string               `json:"sections"`
	Data     map[string][][2]string `json:"data"`
	Defaults [][2]string            `json:"defaults"`
}

func describe(f *File) pythonRead {
	// Non-nil empties, the way the recorder emits an empty file.
	r := pythonRead{Sections: []string{}, Data: map[string][][2]string{}, Defaults: [][2]string{}}
	r.Sections = append(r.Sections, f.Sections()...)
	for _, name := range r.Sections {
		s, err := f.Section(name)
		if err != nil {
			continue
		}
		var kvs [][2]string
		for _, p := range s.Keys() {
			kvs = append(kvs, [2]string{p.Key, p.Value})
		}
		r.Data[name] = kvs
	}
	if s, err := f.Section(defaultSection); err == nil {
		for _, p := range s.Keys() {
			r.Defaults = append(r.Defaults, [2]string{p.Key, p.Value})
		}
	}
	return r
}

// pythonOracle is the recorder: Python's read_config over a JSON list of
// paths (argv), as a JSON list on stdout.
const pythonOracle = `
import importlib.util, json, sys
root, paths = sys.argv[1], json.loads(sys.argv[2])
spec = importlib.util.spec_from_file_location("sqlbuddy_config_util", root + "/connections/config_util.py")
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
out = []
for p in paths:
    try:
        cfg = mod.read_config(p)
    except Exception as e:
        out.append({"error": type(e).__name__, "msg": str(e)})
        continue
    out.append({"sections": cfg.sections(),
                "data": {s: [[k, v] for k, v in cfg[s].items()] for s in cfg.sections()},
                "defaults": [[k, v] for k, v in cfg.defaults().items()]})
json.dump(out, sys.stdout)
`
