package tools

import (
	"bufio"
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type LogRow struct {
	At         time.Time `json:"ts"`
	Tool       string    `json:"tool"`
	Connection string    `json:"connection,omitempty"`
	MS         float64   `json:"ms"`
	Rows       int       `json:"rows,omitempty"`
	Bytes      int       `json:"bytes,omitempty"`
	Status     string    `json:"status"`
	Kind       string    `json:"kind,omitempty"`
	SQLHash    string    `json:"sql_hash,omitempty"`
	SQL        string    `json:"sql,omitempty"`
}

type ToolStat struct {
	Calls  int     `json:"calls"`
	Errors int     `json:"errors"`
	P50MS  float64 `json:"p50_ms"`
	P99MS  float64 `json:"p99_ms"`
	Rows   int     `json:"rows"`
	Bytes  int     `json:"bytes"`
}

type Report struct {
	LogRows     int                 `json:"log_rows"`
	Since       string              `json:"since"`
	Until       string              `json:"until"`
	Tools       map[string]ToolStat `json:"tools"`
	Connections map[string]int      `json:"connections"`
	ErrorKinds  map[string]int      `json:"error_kinds"`
	Slowest     []LogRow            `json:"slowest"`
}

const logDayLayout = "2006-01-02"

func logDir(dir string) string { return filepath.Join(dir, "query_log") }

func (s *Server) record(row LogRow) {
	row.At = s.now().UTC()
	if row.SQL != "" {
		row.SQLHash = statementHash(row.SQL)
	}
	if err := appendLog(s.dir, row, s.now(), LogRetentionDays, &s.prunedOn); err != nil {
		s.log.Warn("query log append failed", "tool", row.Tool)
	}
}

func AppendLog(dir string, row LogRow) error {
	if row.At.IsZero() {
		row.At = time.Now().UTC()
	}
	prunedOn := ""
	return appendLog(dir, row, row.At, LogRetentionDays, &prunedOn)
}

func appendLog(dir string, row LogRow, now time.Time, keepDays int, prunedOn *string) error {
	line, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(logDir(dir), 0o700); err != nil {
		return err
	}
	day := now.UTC().Format(logDayLayout)
	f, err := os.OpenFile(filepath.Join(logDir(dir), day+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	if *prunedOn == day {
		return nil
	}
	*prunedOn = day
	return pruneLog(logDir(dir), now, keepDays)
}

func pruneLog(dir string, now time.Time, keepDays int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	oldest := now.UTC().AddDate(0, 0, -keepDays).Format(logDayLayout)
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".jsonl")
		if len(name) == len(logDayLayout) && name < oldest {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func ReadLog(dir string, since time.Time) ([]LogRow, error) {
	entries, err := os.ReadDir(logDir(dir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	oldest := since.UTC().Format(logDayLayout)
	var rows []LogRow
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".jsonl")
		if entry.IsDir() || len(name) != len(logDayLayout) || name < oldest {
			continue
		}
		f, err := os.Open(filepath.Join(logDir(dir), entry.Name()))
		if err != nil {
			return nil, err
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var row LogRow
			if json.Unmarshal(line, &row) == nil && !row.At.Before(since) {
				rows = append(rows, row)
			}
		}
		f.Close()
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].At.Before(rows[j].At) })
	return rows, nil
}

func BuildReport(rows []LogRow) Report {
	report := Report{LogRows: len(rows), Tools: map[string]ToolStat{}, Connections: map[string]int{}, ErrorKinds: map[string]int{}, Slowest: []LogRow{}}
	if len(rows) == 0 {
		return report
	}
	report.Since, report.Until = rows[0].At.Format(time.RFC3339), rows[len(rows)-1].At.Format(time.RFC3339)
	latency := map[string][]float64{}
	for _, row := range rows {
		if row.Connection != "" {
			report.Connections[row.Connection]++
		}
		latency[row.Tool] = append(latency[row.Tool], row.MS)
		stat := report.Tools[row.Tool]
		stat.Calls++
		stat.Rows += row.Rows
		stat.Bytes += row.Bytes
		if row.Status != StatusOK {
			stat.Errors++
			if row.Kind != "" {
				report.ErrorKinds[row.Kind]++
			}
		}
		report.Tools[row.Tool] = stat
	}
	for tool, samples := range latency {
		stat := report.Tools[tool]
		stat.P50MS, stat.P99MS = percentile(samples, 0.5), percentile(samples, 0.99)
		report.Tools[tool] = stat
	}
	slowest := append([]LogRow(nil), rows...)
	sort.SliceStable(slowest, func(i, j int) bool { return slowest[i].MS > slowest[j].MS })
	if len(slowest) > 10 {
		slowest = slowest[:10]
	}
	report.Slowest = slowest
	return report
}

func percentile(samples []float64, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, idx)]
}

type cacheEnvelope struct {
	CachedAt time.Time       `json:"cached_at"`
	Value    json.RawMessage `json:"value"`
}

func cachePath(dir, kind, section string) string {
	return filepath.Join(dir, kind, strings.ReplaceAll(section, "_", "-")+".json")
}

func loadCache[T any](dir, kind, section, key string, now time.Time) (value T, cachedAt time.Time, fresh bool) {
	raw, err := os.ReadFile(cachePath(dir, kind, section))
	if err != nil {
		return
	}
	var entries map[string]cacheEnvelope
	if json.Unmarshal(raw, &entries) != nil {
		return
	}
	envelope, ok := entries[key]
	if !ok || json.Unmarshal(envelope.Value, &value) != nil {
		return
	}
	cachedAt = envelope.CachedAt
	fresh = now.Sub(cachedAt) <= CacheTTL
	return
}

func saveCache(dir, kind, section, key string, value any, now time.Time) error {
	path := cachePath(dir, kind, section)
	entries := map[string]cacheEnvelope{}
	if raw, err := os.ReadFile(path); err == nil {
		json.Unmarshal(raw, &entries)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	entries[key] = cacheEnvelope{CachedAt: now, Value: encoded}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
