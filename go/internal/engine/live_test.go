package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/config"
)

const (
	liveConnectionsEnv = "SQL_BUDDY_LIVE_CONNECTIONS"
	gateMarker         = "sql_buddy_live_gate"
	gateLines          = 32
)

func liveNames() []string {
	var names []string
	for _, name := range strings.Split(os.Getenv(liveConnectionsEnv), ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func liveEngine(t *testing.T) *Engine {
	t.Helper()
	e := New("", Options{})
	t.Cleanup(e.Close)
	return e
}

func liveKind(t *testing.T, e *Engine, name string) string {
	t.Helper()
	cfg, err := e.File()
	if err != nil {
		t.Fatal(err)
	}
	section, err := cfg.Connection(name)
	if err != nil {
		t.Fatal(err)
	}
	kind, err := cfg.ConnectionType(section.Name)
	if err != nil {
		t.Fatal(err)
	}
	return kind
}

func liveRunning(t *testing.T, e *Engine, name, kind, marker string) int {
	t.Helper()
	var statement string
	if kind == config.TypeMySQL {
		statement = "SELECT COUNT(*) FROM information_schema.processlist WHERE info LIKE '%" + marker + "%' AND info NOT LIKE '%processlist%'"
	} else {
		statement = "SELECT count() FROM system.processes WHERE query LIKE '%" + marker + "%' AND query NOT LIKE '%system.processes%'"
	}
	res, err := e.Query(context.Background(), name, statement, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.ParseInt(fmt.Sprint(res.Rows[0][0]), 10, 64)
	return int(n)
}

func liveGone(t *testing.T, e *Engine, name, kind, marker string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		n := liveRunning(t, e, name, kind, marker)
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d statements marked %q are still running on the database", n, marker)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func liveRoundTrip(t *testing.T, e *Engine, name string, rounds int) (time.Duration, time.Duration) {
	t.Helper()
	var samples []time.Duration
	for range rounds {
		d, err := e.Ping(context.Background(), name, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		samples = append(samples, d)
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[rounds/2], samples[0]
}

func TestLiveGate(t *testing.T) {
	names := liveNames()
	if len(names) == 0 {
		t.Skipf("set %s=name1,name2 to run the live gate against real databases", liveConnectionsEnv)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			e := liveEngine(t)
			kind := liveKind(t, e, name)

			t.Run("select one", func(t *testing.T) {
				start := time.Now()
				res, err := e.Query(context.Background(), name, "SELECT 1", 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("first SELECT 1 (tunnel + hello + query): %s, rows=%v", time.Since(start).Round(time.Millisecond), res.Rows)
				if len(res.Rows) != 1 || res.Rows[0][0] != int64(1) {
					t.Fatalf("rows = %v", res.Rows)
				}
			})

			t.Run("time limit and read-only mode travel with the statement", func(t *testing.T) {
				if kind == config.TypeMySQL {
					res, err := e.Query(context.Background(), name, "SELECT @@max_execution_time AS ms, @@transaction_read_only AS ro", 0)
					if err != nil {
						t.Fatal(err)
					}
					ms, ro := res.Rows[0][0], res.Rows[0][1]
					t.Logf("default budget on a pooled line: max_execution_time=%v (%T), transaction_read_only=%v", ms, ms, ro)
					if fmt.Sprint(ms) != "60000" || fmt.Sprint(ro) != "1" {
						t.Fatalf("rows = %v", res.Rows)
					}
					res, err = e.Query(context.Background(), name, "SELECT @@max_execution_time AS ms", 3*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					leftMs, _ := strconv.ParseInt(fmt.Sprint(res.Rows[0][0]), 10, 64)
					t.Logf("a 3 s call leaves %d ms for the statement once the line is in hand", leftMs)
					if leftMs < 2000 || leftMs > 3000 {
						t.Fatalf("a 3 s budget did not reach the line: %v", res.Rows)
					}
					return
				}
				res, err := e.Query(context.Background(), name,
					"SELECT name, value FROM system.settings WHERE name IN ('max_execution_time', 'readonly')", 7*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				settings := map[string]string{}
				for _, row := range res.Rows {
					settings[fmt.Sprint(row[0])] = fmt.Sprint(row[1])
				}
				t.Logf("with a 7 s budget: %v", settings)
				if settings["max_execution_time"] != "7" || settings["readonly"] != "1" {
					t.Fatalf("settings = %v; want max_execution_time 7 beside readonly 1", settings)
				}
			})

			t.Run("a slow statement is stopped on the database", func(t *testing.T) {
				marker := gateMarker + "_slow"
				start := time.Now()
				_, err := e.Query(context.Background(), name, liveSleep(kind, 20, marker), 2*time.Second)
				elapsed := time.Since(start)
				var fail *Error
				if !errors.As(err, &fail) || fail.Kind != KindTimeout {
					t.Fatalf("got %v, want a timeout", err)
				}
				t.Logf("20 s of sleep with a 2 s budget: returned after %s as %q (code %d)", elapsed.Round(time.Millisecond), fail.Message, fail.Code)
				if elapsed > 6*time.Second {
					t.Fatalf("returned after %s", elapsed)
				}
				liveGone(t, e, name, kind, marker)
			})

			t.Run("a cancelled statement is stopped too", func(t *testing.T) {
				marker := gateMarker + "_cancel"
				ctx, cancel := context.WithCancel(context.Background())
				go func() {
					time.Sleep(500 * time.Millisecond)
					cancel()
				}()
				start := time.Now()
				_, err := e.Query(ctx, name, liveSleep(kind, 15, marker), 0)
				elapsed := time.Since(start)
				var fail *Error
				if !errors.As(err, &fail) || fail.Kind != KindCancelled {
					t.Fatalf("got %v, want cancelled", err)
				}
				t.Logf("15 s of sleep, cancelled after 0.5 s: returned after %s", elapsed.Round(time.Millisecond))
				if elapsed > 4*time.Second {
					t.Fatalf("returned after %s", elapsed)
				}
				liveGone(t, e, name, kind, marker)
				t.Logf("the caller got its answer after %s; nothing marked is running %s after the cancel", elapsed.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
			})

			t.Run("values come back in their JSON shapes", func(t *testing.T) {
				var statement string
				if kind == config.TypeMySQL {
					statement = "SELECT 1 AS i, -1 AS neg, 1.5 AS f, 'text' AS s, NULL AS n, DATE('2026-12-18') AS day, " +
						"CAST('2026-12-18 16:56:00' AS DATETIME) AS ts, CAST(12.50 AS DECIMAL(10,2)) AS price, " +
						"CAST(123456789012345678.90 AS DECIMAL(30,2)) AS big, CAST(18446744073709551615 AS UNSIGNED) AS u"
				} else {
					statement = "SELECT 1 AS i, -1 AS neg, 1.5 AS f, 'text' AS s, NULL AS n, toDate('2026-12-18') AS day, " +
						"toDateTime('2026-12-18 16:56:00') AS ts, toDecimal64(12.50, 2) AS price, " +
						"toDecimal128('123456789012345678.90', 2) AS big, CAST(0/0 AS Float64) AS nan"
				}
				res, err := e.Query(context.Background(), name, statement, 0)
				if err != nil {
					t.Fatal(err)
				}
				encoded, _ := MarshalCompact(res)
				t.Logf("%s", encoded)
				byName := map[string]any{}
				for i, col := range res.Columns {
					byName[col] = res.Rows[0][i]
				}
				if price, ok := byName["price"].(float64); !ok || price != 12.5 {
					t.Errorf("price = %#v (%T), want the number 12.5", byName["price"], byName["price"])
				}
				if big := fmt.Sprint(byName["big"]); big != "123456789012345678.9" {
					t.Errorf("big decimal = %q (%T), want the exact digits as text", big, byName["big"])
				}
				if day := byName["day"]; day != "2026-12-18" {
					t.Errorf("day = %#v (%T), want 2026-12-18", day, day)
				}
				if ts := fmt.Sprint(byName["ts"]); !strings.HasPrefix(ts, "2026-12-18 16:56:00") {
					t.Errorf("ts = %q", ts)
				}
				if byName["n"] != nil || byName["neg"] != int64(-1) {
					t.Errorf("null = %#v, negative = %#v", byName["n"], byName["neg"])
				}
				if nan, ok := byName["nan"]; ok && nan != "nan" {
					t.Errorf("nan = %#v", nan)
				}
				if u, ok := byName["u"]; ok && fmt.Sprint(u) != "18446744073709551615" {
					t.Errorf("unsigned big = %#v", u)
				}
			})

			t.Run("the server itself refuses stacked statements", func(t *testing.T) {
				p, err := e.poolFor(name)
				if err != nil {
					t.Fatal(err)
				}
				c, err := p.db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				rows, err := c.QueryContext(context.Background(), "SELECT 1; SELECT 2")
				if err == nil {
					rows.Close()
					t.Fatal("the server accepted two statements in one packet")
				}
				t.Logf("stacked statements: %q", cleanMessage(err))
			})

			t.Run("a pooled round trip", func(t *testing.T) {
				p50, best := liveRoundTrip(t, e, name, 20)
				t.Logf("SELECT 1 on a pooled line over the tunnel: p50 %s, best %s (20 rounds)", p50.Round(time.Millisecond), best.Round(time.Millisecond))
			})

			t.Run("thirty-two run and the thirty-third waits", func(t *testing.T) {
				if !liveHeadroom(t, e, name, kind) {
					t.Skip("fewer than 48 free slots on this database; not opening 32 lines")
				}
				marker := gateMarker + "_pool"
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				errs := make(chan error, gateLines)
				for range gateLines {
					go func() {
						_, err := e.Query(ctx, name, liveSleep(kind, 6, marker), 10*time.Second)
						errs <- err
					}()
				}
				observer := liveEngine(t)
				waitFor(t, "32 statements running on the server", func() bool {
					return liveRunning(t, observer, name, kind, marker) == gateLines
				})
				start := time.Now()
				_, err := e.Query(context.Background(), name, "SELECT 1", 2500*time.Millisecond)
				waited := time.Since(start)
				var fail *Error
				if !errors.As(err, &fail) || fail.Kind != KindPoolBusy {
					t.Fatalf("33rd call: got %v, want pool busy", err)
				}
				if waited < 2400*time.Millisecond || waited > 3200*time.Millisecond {
					t.Fatalf("33rd call waited %s, want about 2.5 s", waited)
				}
				for range gateLines {
					if err := <-errs; err != nil {
						t.Fatalf("one of the 32 lines failed: %v", err)
					}
				}
				total := time.Since(start)
				t.Logf("32 statements of 6 s each all ran in parallel: %s; the 33rd was refused after %s (max_pool %d)", total.Round(time.Millisecond), waited.Round(time.Millisecond), fail.MaxPool)
				if total > 6*time.Second {
					t.Fatalf("the 32 statements took %s; they did not all run at once", total)
				}
				cancel()
			})
		})
	}
}

func liveSleep(kind string, seconds int, alias string) string {
	if kind != config.TypeMySQL {
		return fmt.Sprintf("SELECT sleepEachRow(1) AS %s FROM system.numbers LIMIT %d SETTINGS max_block_size = 1", alias, max(1, seconds))
	}
	var parts []string
	for i := range (seconds + 1) / 2 {
		parts = append(parts, fmt.Sprintf("sleep(%d) AS %s_p%d", min(2, seconds-2*i), alias, i))
	}
	return "SELECT " + strings.Join(append(parts, "'gate' AS "+alias), ", ")
}

func liveHeadroom(t *testing.T, e *Engine, name, kind string) bool {
	t.Helper()
	if kind == config.TypeMySQL {
		res, err := e.Query(context.Background(), name,
			"SELECT @@max_connections, @@max_user_connections", 0)
		if err != nil {
			t.Fatal(err)
		}
		maxOpen, _ := res.Rows[0][0].(int64)
		perUser, _ := res.Rows[0][1].(int64)
		used, err := e.Query(context.Background(), name, "SHOW STATUS LIKE 'Threads_connected'", 0)
		if err != nil {
			t.Fatal(err)
		}
		open, _ := strconv.ParseInt(fmt.Sprint(used.Rows[0][1]), 10, 64)
		free := maxOpen - open
		if perUser > 0 {
			free = min(free, perUser-int64(gateLines+8))
		}
		t.Logf("MySQL connections: max %d, per user %d, open %d, free %d", maxOpen, perUser, open, free)
		return free >= gateLines+16
	}
	res, err := e.Query(context.Background(), name,
		"SELECT value FROM system.settings WHERE name = 'max_concurrent_queries_for_user'", 0)
	if err != nil {
		t.Logf("could not read the ClickHouse concurrency limit: %v", err)
		return true
	}
	if len(res.Rows) == 0 {
		return true
	}
	limit, err := strconv.ParseFloat(fmt.Sprint(res.Rows[0][0]), 64)
	if err != nil || limit == 0 {
		return true
	}
	t.Logf("ClickHouse max_concurrent_queries_for_user = %v", limit)
	return limit >= gateLines+8 || math.IsInf(limit, 1)
}
