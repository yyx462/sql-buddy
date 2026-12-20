package tools

import (
	"context"
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yyx462/sql-buddy/go/internal/config"
	"github.com/yyx462/sql-buddy/go/internal/engine"
	"github.com/yyx462/sql-buddy/go/internal/security"
)

const (
	kindDefinition   = "definition"
	kindInfo         = "info"
	kindCatalog      = "tables"
	catalogKey       = "catalog"
	findRowCap       = 5000
	fuzzyMinScore    = 0.4
	maxPartitions    = 50
	findDefaultLimit = 10
	findMaxLimit     = 200
)

var (
	nonWord      = regexp.MustCompile(`[^\w]+`)
	tokenSplit   = regexp.MustCompile(`[\W_]+`)
	timeByType   = regexp.MustCompile(`^(date|datetime|timestamp|time|year)`)
	timeByColumn = regexp.MustCompile(`^(create_time|insert_time|update_time)$`)
)

type definition struct {
	Table        string    `json:"table"`
	Connection   string    `json:"connection"`
	Type         string    `json:"type"`
	Engine       string    `json:"engine,omitempty"`
	Partition    string    `json:"partition,omitempty"`
	OrderBy      string    `json:"order_by,omitempty"`
	PrimaryKey   string    `json:"primary_key,omitempty"`
	SamplingKey  string    `json:"sampling_key,omitempty"`
	ColumnFields []string  `json:"column_fields"`
	Columns      [][]any   `json:"columns"`
	TimeColumns  []string  `json:"time_columns"`
	DDL          string    `json:"ddl,omitempty"`
	CachedAt     time.Time `json:"cached_at"`
	AgeSeconds   *int64    `json:"age_seconds,omitempty"`
	Stale        bool      `json:"stale,omitempty"`
}

type partitionInfo struct {
	Partition string `json:"partition"`
	Parts     int64  `json:"parts"`
	Rows      int64  `json:"rows"`
	Bytes     int64  `json:"bytes"`
}

type indexInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique"`
}

type tableInfo struct {
	Table       string          `json:"table"`
	Connection  string          `json:"connection"`
	Type        string          `json:"type"`
	RowCount    *int64          `json:"row_count,omitempty"`
	RowEstimate *int64          `json:"row_estimate,omitempty"`
	Bytes       int64           `json:"bytes_on_disk,omitempty"`
	Partitions  []partitionInfo `json:"partitions,omitempty"`
	Indexes     []indexInfo     `json:"indexes,omitempty"`
	CachedAt    time.Time       `json:"cached_at"`
	AgeSeconds  *int64          `json:"age_seconds,omitempty"`
	Stale       bool            `json:"stale,omitempty"`
}

type tableMatch struct {
	Connection    string  `json:"connection"`
	Database      string  `json:"database"`
	Table         string  `json:"table"`
	Engine        string  `json:"engine"`
	Score         float64 `json:"score"`
	MatchType     string  `json:"match_type"`
	QualifiedName string  `json:"qualified_name"`
}

type searchedConnection struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
	MatchCount int    `json:"match_count"`
}

type findBody struct {
	Search              string               `json:"search"`
	NormalizedSearch    string               `json:"normalized_search"`
	Matches             []tableMatch         `json:"matches"`
	TotalMatches        int                  `json:"total_matches"`
	SearchedConnections []searchedConnection `json:"searched_connections"`
}

func quoteString(value string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), "'", "''") + "'"
}

func quotedIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func quotedTable(database, table string) string {
	if database != "" {
		return quotedIdentifier(database) + "." + quotedIdentifier(table)
	}
	return quotedIdentifier(table)
}

func splitTable(name string) (database, table string) {
	name = strings.Trim(strings.TrimSpace(name), "`")
	if database, table, found := strings.Cut(name, "."); found {
		return strings.Trim(strings.TrimSpace(database), "`"), strings.Trim(strings.TrimSpace(table), "`")
	}
	return "", strings.TrimSpace(name)
}

func displayName(database, table string) string {
	if database != "" {
		return database + "." + table
	}
	return table
}

func databaseExpression(database, kind string) string {
	if database != "" {
		return quoteString(database)
	}
	if kind == config.TypeMySQL {
		return "DATABASE()"
	}
	return "currentDatabase()"
}

func missingTable(connection, table string) error {
	return &engine.Error{Kind: engine.KindMissingTable, Connection: connection, Stage: engine.StageStatement,
		Message: "table '" + table + "' was not found", Hint: "Table not found. Call find_table to locate it across all connections."}
}

func (s *Server) GetTableDefinition(ctx context.Context, table, connection string, forceRefresh, includeDDL bool) string {
	connection = s.name(connection)
	start := s.now()
	kind, section, err := s.kindOf(connection)
	if err != nil {
		return s.failure("get_table_definition", connection, start, "", err)
	}
	database, name := splitTable(table)
	if name == "" {
		return s.failure("get_table_definition", connection, start, "", &engine.Error{Kind: engine.KindConfig, Connection: connection,
			Message: "table_name is empty", Hint: "Pass the table name, optionally as database.table."})
	}
	key := strings.ToLower(database + "." + name)
	now := s.now()
	if !forceRefresh {
		s.mu.Lock()
		cached, cachedAt, fresh := loadCache[definition](s.dir, kindDefinition, section, key, now)
		s.mu.Unlock()
		if fresh && (!includeDDL || cached.DDL != "") {
			cached.AgeSeconds = ageSeconds(now, cachedAt)
			return s.ok("get_table_definition", connection, start, "", nil, cached)
		}
	}
	fetched, err := s.fetchDefinition(ctx, connection, kind, database, name, includeDDL)
	if err != nil {
		s.mu.Lock()
		cached, _, _ := loadCache[definition](s.dir, kindDefinition, section, key, now)
		s.mu.Unlock()
		if cached.Table != "" {
			cached.Stale = true
			return s.ok("get_table_definition", connection, start, "", nil, cached)
		}
		return s.failure("get_table_definition", connection, start, "", err)
	}
	fetched.CachedAt = now
	s.mu.Lock()
	saveErr := saveCache(s.dir, kindDefinition, section, key, fetched, now)
	s.mu.Unlock()
	if saveErr != nil {
		s.log.Warn("definition cache write failed", "connection", connection)
	}
	return s.ok("get_table_definition", connection, start, "", nil, fetched)
}

func (s *Server) fetchDefinition(ctx context.Context, connection, kind, database, table string, withDDL bool) (*definition, error) {
	dbExpr := databaseExpression(database, kind)
	var fields, columnsStatement, tableStatement string
	if kind == config.TypeClickHouse {
		fields = "name,type,comment"
		columnsStatement = "SELECT name, type, comment FROM system.columns WHERE database = " + dbExpr +
			" AND table = " + quoteString(table) + " ORDER BY position"
		tableStatement = "SELECT engine, partition_key, sorting_key, primary_key, sampling_key FROM system.tables WHERE database = " +
			dbExpr + " AND name = " + quoteString(table)
	} else {
		fields = "name,type,nullable,key,comment"
		columnsStatement = "SELECT column_name, column_type, is_nullable, column_key, column_comment FROM information_schema.columns" +
			" WHERE table_schema = " + dbExpr + " AND table_name = " + quoteString(table) + " ORDER BY ordinal_position"
		tableStatement = "SELECT engine FROM information_schema.tables WHERE table_schema = " + dbExpr +
			" AND table_name = " + quoteString(table)
	}
	columns, err := s.db.Query(ctx, connection, columnsStatement, MetadataTimeout)
	if err != nil {
		return nil, err
	}
	name := displayName(database, table)
	if len(columns.Rows) == 0 {
		return nil, missingTable(connection, name)
	}
	meta, err := s.db.Query(ctx, connection, tableStatement, MetadataTimeout)
	if err != nil {
		return nil, err
	}
	def := &definition{Table: name, Connection: connection, Type: kind, ColumnFields: strings.Split(fields, ","), Columns: columns.Rows,
		TimeColumns: timeColumns(kind, columns.Rows)}
	if len(meta.Rows) > 0 {
		if kind == config.TypeClickHouse {
			def.Engine, def.Partition, def.OrderBy, def.PrimaryKey, def.SamplingKey =
				cell(meta.Rows, 0, 0), cell(meta.Rows, 0, 1), cell(meta.Rows, 0, 2), cell(meta.Rows, 0, 3), cell(meta.Rows, 0, 4)
		} else {
			def.Engine = cell(meta.Rows, 0, 0)
			var primary []string
			for i := range columns.Rows {
				if cell(columns.Rows, i, 3) == "PRI" {
					primary = append(primary, cell(columns.Rows, i, 0))
				}
			}
			def.PrimaryKey = strings.Join(primary, ",")
		}
	}
	if withDDL {
		ddl, err := s.db.Query(ctx, connection, "SHOW CREATE TABLE "+quotedTable(database, table), MetadataTimeout)
		if err != nil {
			return nil, err
		}
		if len(ddl.Rows) > 0 {
			def.DDL = strings.TrimSpace(text(ddl.Rows[0][len(ddl.Rows[0])-1]))
		}

	}
	return def, nil
}

func ageSeconds(now, cachedAt time.Time) *int64 {
	age := max(0, int64(now.Sub(cachedAt).Seconds()))
	return &age
}

func cell(rows [][]any, r, c int) string {
	if r >= len(rows) || c >= len(rows[r]) {
		return ""
	}
	return text(rows[r][c])
}

func timeColumns(kind string, rows [][]any) []string {
	var names []string
	for i := range rows {
		columnType := strings.ToLower(cell(rows, i, 1))
		if timeByType.MatchString(columnType) || timeByColumn.MatchString(strings.ToLower(cell(rows, i, 0))) {
			names = append(names, cell(rows, i, 0))
		}
	}
	return names
}

func (s *Server) GetInfo(ctx context.Context, table, connection string, forceRefresh bool) string {
	connection = s.name(connection)
	start := s.now()
	kind, section, err := s.kindOf(connection)
	if err != nil {
		return s.failure("get_info", connection, start, "", err)
	}
	database, name := splitTable(table)
	if name == "" {
		return s.failure("get_info", connection, start, "", &engine.Error{Kind: engine.KindConfig, Connection: connection,
			Message: "table_name is empty", Hint: "Pass the table name, optionally as database.table."})
	}
	key := strings.ToLower(database + "." + name)
	now := s.now()
	if !forceRefresh {
		s.mu.Lock()
		cached, cachedAt, fresh := loadCache[tableInfo](s.dir, kindInfo, section, key, now)
		s.mu.Unlock()
		if fresh {
			cached.AgeSeconds = ageSeconds(now, cachedAt)
			return s.ok("get_info", connection, start, "", nil, cached)
		}
	}
	info, err := s.fetchInfo(ctx, connection, kind, database, name)
	if err != nil {
		s.mu.Lock()
		cached, _, _ := loadCache[tableInfo](s.dir, kindInfo, section, key, now)
		s.mu.Unlock()
		if cached.Table != "" {
			cached.Stale = true
			return s.ok("get_info", connection, start, "", nil, cached)
		}
		return s.failure("get_info", connection, start, "", err)
	}
	info.CachedAt = now
	s.mu.Lock()
	saveErr := saveCache(s.dir, kindInfo, section, key, info, now)
	s.mu.Unlock()
	if saveErr != nil {
		s.log.Warn("info cache write failed", "connection", connection)
	}
	return s.ok("get_info", connection, start, "", nil, info)
}

func (s *Server) fetchInfo(ctx context.Context, connection, kind, database, table string) (*tableInfo, error) {
	dbExpr := databaseExpression(database, kind)
	name := displayName(database, table)
	info := &tableInfo{Table: name, Connection: connection, Type: kind}
	if kind == config.TypeClickHouse {
		totals, err := s.db.Query(ctx, connection, "SELECT total_rows, total_bytes FROM system.tables WHERE database = "+dbExpr+
			" AND name = "+quoteString(table), MetadataTimeout)
		if err != nil {
			return nil, err
		}
		if len(totals.Rows) == 0 {
			return nil, missingTable(connection, name)
		}
		rowCount, bytes := cell(totals.Rows, 0, 0), cell(totals.Rows, 0, 1)
		count, size := parseWhole(rowCount), parseWhole(bytes)
		info.RowCount, info.Bytes = &count, size
		parts, err := s.db.Query(ctx, connection, "SELECT partition, count() AS parts, sum(rows) AS rows, sum(bytes_on_disk) AS bytes"+
			" FROM system.parts WHERE database = "+dbExpr+" AND table = "+quoteString(table)+" AND active = 1"+
			" GROUP BY partition ORDER BY partition LIMIT "+strconv.Itoa(maxPartitions), MetadataTimeout)
		if err != nil {
			return nil, err
		}
		for i := range parts.Rows {
			info.Partitions = append(info.Partitions, partitionInfo{Partition: cell(parts.Rows, i, 0), Parts: parseWhole(cell(parts.Rows, i, 1)),
				Rows: parseWhole(cell(parts.Rows, i, 2)), Bytes: parseWhole(cell(parts.Rows, i, 3))})
		}
		return info, nil
	}
	totals, err := s.db.Query(ctx, connection, "SELECT table_rows, data_length, index_length FROM information_schema.tables"+
		" WHERE table_schema = "+dbExpr+" AND table_name = "+quoteString(table), MetadataTimeout)
	if err != nil {
		return nil, err
	}
	if len(totals.Rows) == 0 {
		return nil, missingTable(connection, name)
	}
	estimate := parseWhole(cell(totals.Rows, 0, 0))
	info.RowEstimate, info.Bytes = &estimate, parseWhole(cell(totals.Rows, 0, 1))+parseWhole(cell(totals.Rows, 0, 2))
	indexes, err := s.db.Query(ctx, connection, "SELECT index_name, column_name, non_unique FROM information_schema.statistics"+
		" WHERE table_schema = "+dbExpr+" AND table_name = "+quoteString(table)+" ORDER BY index_name, seq_in_index", MetadataTimeout)
	if err != nil {
		return nil, err
	}
	for i := range indexes.Rows {
		indexName := cell(indexes.Rows, i, 0)
		if n := len(info.Indexes); n == 0 || info.Indexes[n-1].Name != indexName {
			info.Indexes = append(info.Indexes, indexInfo{Name: indexName, Unique: cell(indexes.Rows, i, 2) == "0"})
		}
		last := &info.Indexes[len(info.Indexes)-1]
		last.Columns = append(last.Columns, cell(indexes.Rows, i, 1))
	}
	return info, nil
}

func (s *Server) ListTables(ctx context.Context, connection, database, like string) string {
	connection = s.name(connection)
	start := s.now()
	kind, _, err := s.kindOf(connection)
	if err != nil {
		return s.failure("list_tables_tool", connection, start, "", err)
	}
	dbExpr := databaseExpression(database, kind)
	nameColumn, statement := "name", ""
	if kind == config.TypeClickHouse {
		statement = "SELECT name, engine FROM system.tables WHERE database = " + dbExpr
	} else {
		nameColumn = "table_name"
		statement = "SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = " + dbExpr
	}
	if like != "" {
		statement += " AND " + nameColumn + " LIKE " + quoteString(like)
	}
	res, err := s.db.Query(ctx, connection, statement+" ORDER BY "+nameColumn+" LIMIT "+strconv.Itoa(MaxTableNames+1), MetadataTimeout)
	if err != nil {
		return s.failure("list_tables_tool", connection, start, statement, err)
	}
	names := make([]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		names = append(names, text(row[0]))
	}
	truncated := len(names) > MaxTableNames
	names = names[:min(len(names), MaxTableNames)]
	return s.ok("list_tables_tool", connection, start, statement, res, struct {
		Tables    []string `json:"tables"`
		Count     int      `json:"count"`
		Truncated bool     `json:"truncated,omitempty"`
	}{names, len(names), truncated})
}

type tableLocation struct {
	Matches []tableMatch
	Status  searchedConnection
}

func (s *Server) FindTable(ctx context.Context, search string, limit int) string {
	start := s.now()
	term := nonWord.ReplaceAllString(search, "")
	if term == "" {
		return s.failure("find_table", "", start, "", &engine.Error{Kind: engine.KindConfig, Message: "search must contain letters or digits",
			Hint: "Pass a table name or part of one."})
	}
	names, kinds, err := s.queryable()
	if err != nil {
		return s.failure("find_table", "", start, "", err)
	}
	if limit <= 0 {
		limit = findDefaultLimit
	}
	limit = min(limit, findMaxLimit)
	results := make([]tableLocation, len(names))
	var wg sync.WaitGroup
	for i, section := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = s.findOn(ctx, section, kinds[section], term)
		}()
	}
	wg.Wait()
	body := findBody{Search: search, NormalizedSearch: term, Matches: []tableMatch{}, SearchedConnections: []searchedConnection{}}
	for _, result := range results {
		body.Matches = append(body.Matches, result.Matches...)
		body.SearchedConnections = append(body.SearchedConnections, result.Status)
	}
	sort.SliceStable(body.Matches, func(i, j int) bool {
		if body.Matches[i].Score != body.Matches[j].Score {
			return body.Matches[i].Score > body.Matches[j].Score
		}
		return body.Matches[i].QualifiedName < body.Matches[j].QualifiedName
	})
	body.TotalMatches = len(body.Matches)
	body.Matches = body.Matches[:min(len(body.Matches), limit)]
	return s.ok("find_table", "", start, "", nil, body)
}

func (s *Server) findOn(ctx context.Context, section, kind, term string) tableLocation {
	status := searchedConnection{Name: section, Type: kind, Status: StatusOK}
	res, err := s.db.Query(ctx, section, catalogQuery(kind, term), FindTimeout)
	if err != nil {
		status.Status, status.Error = StatusError, s.errorText(err)
		return tableLocation{Status: status}
	}
	rows := catalogRows(res)
	if len(rows) == 0 {
		rows, err = s.fullCatalog(ctx, section, kind)
		if err != nil {
			status.Status, status.Error = StatusError, s.errorText(err)
			return tableLocation{Status: status}
		}
	}
	var matches []tableMatch
	for _, row := range rows {
		score, matchType := scoreTable(term, row[1])
		if score < fuzzyMinScore {
			continue
		}
		matches = append(matches, tableMatch{Connection: section, Database: row[0], Table: row[1], Engine: row[2],
			Score: math.Round(score*1000) / 1000, MatchType: matchType, QualifiedName: qualifiedName(row[0], row[1])})
	}
	status.MatchCount = len(matches)
	return tableLocation{Matches: matches, Status: status}
}

func (s *Server) errorText(err error) string {
	var fail *engine.Error
	if errors.As(err, &fail) {
		return fail.Message
	}
	return security.SanitizeText(err.Error())
}

func catalogQuery(kind, term string) string {
	if kind == config.TypeClickHouse {
		return "SELECT database AS db_name, name AS tbl_name, engine FROM system.tables WHERE positionCaseInsensitive(name, " +
			quoteString(term) + ") > 0 AND database NOT IN ('system','INFORMATION_SCHEMA','information_schema') LIMIT " + strconv.Itoa(findRowCap)
	}
	return "SELECT table_schema AS db_name, table_name AS tbl_name, engine FROM information_schema.tables WHERE LOWER(table_name) LIKE " +
		quoteString("%"+term+"%") + " AND table_schema NOT IN ('information_schema','mysql','performance_schema','sys') LIMIT " + strconv.Itoa(findRowCap)
}

func catalogRows(res *engine.Result) [][3]string {
	rows := make([][3]string, 0, len(res.Rows))
	for _, row := range res.Rows {
		rows = append(rows, [3]string{text(row[0]), text(row[1]), text(row[2])})
	}
	return rows
}

type catalog struct {
	Tables   [][3]string `json:"tables"`
	CachedAt time.Time   `json:"cached_at"`
}

func (s *Server) fullCatalog(ctx context.Context, section, kind string) ([][3]string, error) {
	now := s.now()
	s.mu.Lock()
	cached, _, fresh := loadCache[catalog](s.dir, kindCatalog, section, catalogKey, now)
	s.mu.Unlock()
	if fresh {
		return cached.Tables, nil
	}
	statement := "SELECT database AS db_name, name AS tbl_name, engine FROM system.tables WHERE database NOT IN" +
		" ('system','INFORMATION_SCHEMA','information_schema')"
	if kind == config.TypeMySQL {
		statement = "SELECT table_schema AS db_name, table_name AS tbl_name, engine FROM information_schema.tables" +
			" WHERE table_schema NOT IN ('information_schema','mysql','performance_schema','sys')"
	}
	res, err := s.db.Query(ctx, section, statement, MetadataTimeout)
	if err != nil {
		return nil, err
	}
	fetched := catalog{Tables: catalogRows(res), CachedAt: now}
	s.mu.Lock()
	saveErr := saveCache(s.dir, kindCatalog, section, catalogKey, fetched, now)
	s.mu.Unlock()
	if saveErr != nil {
		s.log.Warn("catalog cache write failed", "connection", section)
	}
	return fetched.Tables, nil
}

func parseWhole(text string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	return n
}

func qualifiedName(database, table string) string {
	if database == "" {
		return table
	}
	return database + "." + table
}

func scoreTable(search, candidate string) (float64, string) {
	a, b := strings.ToLower(search), strings.ToLower(candidate)
	switch {
	case a == b:
		return 1.0, "exact"
	case strings.Contains(b, a):
		return 0.9, "substring"
	case strings.Contains(a, b):
		return 0.8, "superstring"
	}
	if overlap := tokenOverlap(a, b); overlap > 0 {
		return math.Min(0.89, 0.7+0.1*float64(overlap)+0.1*similarity(a, b)), "token"
	}
	return similarity(a, b), "fuzzy"
}

func tokenOverlap(a, b string) int {
	var tokens = map[string]bool{}
	for _, token := range tokenSplit.Split(a, -1) {
		if token != "" {
			tokens[token] = true
		}
	}
	overlap := 0
	for _, token := range tokenSplit.Split(b, -1) {
		if token != "" && tokens[token] {
			overlap++
			delete(tokens, token)
		}
	}
	return overlap
}

func similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	if a == "" || b == "" {
		return 0
	}
	return 2 * float64(max(len(a), len(b))-editDistance(a, b)) / float64(len(a)+len(b))
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(min(curr[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
