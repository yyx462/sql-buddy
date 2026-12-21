package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/engine"
)

func TestToolsLiveGate(t *testing.T) {
	names := liveNames()
	if len(names) == 0 {
		t.Skipf("set %s=name1,name2 to run the live gate against real databases", "SQL_BUDDY_LIVE_CONNECTIONS")
	}
	eng := engine.New("", engine.Options{})
	t.Cleanup(eng.Close)
	dir := filepath.Join(t.TempDir(), "v2")
	s := New(eng, dir, nil)
	connections := decode(t, s.ListConnections(context.Background()))
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			found := false
			for _, entry := range connections["connections"].([]any) {
				if entry.(map[string]any)["name"] == name {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s is not listed: %v", name, connections)
			}
			if out := decode(t, s.CheckConnection(context.Background(), name, 0)); out["status"] != "ok" {
				t.Fatalf("check = %v", out)
			}
			found2 := decode(t, s.FindTable(context.Background(), "t", 50))
			table, database := "", ""
			for _, match := range found2["matches"].([]any) {
				if m := match.(map[string]any); m["connection"] == name {
					table, database = m["qualified_name"].(string), m["database"].(string)
					break
				}
			}
			if table == "" {
				t.Fatalf("find_table found no table on %s: %v", name, found2)
			}
			coldStart := time.Now()
			cold := decode(t, s.ListTables(context.Background(), name, "", ""))
			t.Logf("list_tables on %s: %d names in %s", name, int(cold["count"].(float64)), time.Since(coldStart).Round(time.Millisecond))
			start := time.Now()
			def := s.GetTableDefinition(context.Background(), table, name, false, false)
			defObj := decode(t, def)
			if defObj["error"] != nil {
				t.Fatalf("get_table_definition(%s) = %s", table, def)
			}
			t.Logf("get_table_definition(%s): %d bytes in %s, %d columns", table, len(def), time.Since(start).Round(time.Millisecond), len(defObj["columns"].([]any)))
			start = time.Now()
			cached := decode(t, s.GetTableDefinition(context.Background(), table, name, false, false))
			t.Logf("same definition from the cache: %s", time.Since(start).Round(time.Millisecond))
			if cached["age_seconds"] != float64(0) {
				t.Fatalf("cache miss: %v", cached)
			}
			ddl := decode(t, s.GetTableDefinition(context.Background(), table, name, false, true))
			if ddl["ddl"] == "" {
				t.Fatalf("include_ddl = %v", ddl)
			}
			info := decode(t, s.GetInfo(context.Background(), table, name, false))
			if info["row_count"] == nil && info["row_estimate"] == nil {
				t.Fatalf("get_info = %v", info)
			}
			t.Logf("get_info(%s): %s", table, mustJSON(info))
			listed := decode(t, s.ListTables(context.Background(), name, database, ""))
			if listed["count"].(float64) < 1 {
				t.Fatalf("list_tables = %v", listed)
			}
			plan := decode(t, s.Explain(context.Background(), "SELECT 1", name, 0))
			if plan["error"] != nil {
				t.Fatalf("explain = %v", plan)
			}
			one := decode(t, s.Query(context.Background(), "SELECT 1 AS one", name, 0))
			if one["row_count"] != float64(1) || one["auto_limit"] != float64(10) {
				t.Fatalf("query = %v", one)
			}
			missing := decode(t, s.GetTableDefinition(context.Background(), "no_such_table_zz", name, false, false))
			if missing["kind"] != "missing_table" {
				t.Fatalf("missing table = %v", missing)
			}
			rows, err := ReadLog(dir, time.Now().Add(-time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			report := BuildReport(rows)
			encoded, _ := engine.MarshalCompact(report)
			t.Logf("usage report after %d calls: %s", len(rows), encoded)
			if report.Tools["get_table_definition"].Errors != 0 && missing == nil {
				t.Fatal("unexpected errors")
			}
		})
	}
}

func liveNames() []string {
	var names []string
	for _, name := range strings.Split(os.Getenv("SQL_BUDDY_LIVE_CONNECTIONS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func mustJSON(v any) string {
	encoded, _ := engine.MarshalCompact(v)
	return string(encoded)
}
