package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

type recordingExecer struct {
	stmts []string
	fail  map[string]error
}

func (r *recordingExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	r.stmts = append(r.stmts, query)
	if r.fail != nil {
		if err, ok := r.fail[query]; ok {
			return nil, err
		}
	}
	return nil, nil
}

func TestSessionDefaultsAllowlist(t *testing.T) {
	p := &PurposePool{
		engine:  "postgresql",
		purpose: PurposeQuery,
		opts:    AdapterOptions{StatementTimeoutMS: 30000},
	}
	rec := &recordingExecer{}
	if err := p.applySessionDefaults(context.Background(), rec); err != nil {
		t.Fatalf("allowlisted statement_timeout: %v", err)
	}
	if len(rec.stmts) != 1 || !strings.HasPrefix(rec.stmts[0], "SET statement_timeout") {
		t.Fatalf("unexpected stmts %v", rec.stmts)
	}
	// MySQL dialect mapping: statement_timeout -> max_execution_time(ms),
	// lock_timeout -> innodb_lock_wait_timeout(seconds, rounded up).
	mp := &PurposePool{
		engine:  "mysql",
		purpose: PurposeExecution,
		opts:    AdapterOptions{StatementTimeoutMS: 30000, LockTimeoutMS: 1500},
	}
	mrec := &recordingExecer{}
	if err := mp.applySessionDefaults(context.Background(), mrec); err != nil {
		t.Fatalf("mysql mapped session vars: %v", err)
	}
	joined := strings.Join(mrec.stmts, ";")
	if !strings.Contains(joined, "SET max_execution_time = 30000") {
		t.Fatalf("mysql statement_timeout mapping: %v", mrec.stmts)
	}
	if !strings.Contains(joined, "SET innodb_lock_wait_timeout = 2") {
		t.Fatalf("mysql lock_timeout mapping (1500ms→2s): %v", mrec.stmts)
	}
	// query purpose does not allow lock_timeout (including MySQL equivalent variables).
	p2 := &PurposePool{engine: "postgresql", purpose: PurposeQuery, opts: AdapterOptions{LockTimeoutMS: 1000}}
	rec2 := &recordingExecer{}
	if err := p2.applySessionDefaults(context.Background(), rec2); err != nil {
		t.Fatalf("lock_timeout for query skipped silently: %v", err)
	}
	if len(rec2.stmts) != 0 {
		t.Fatalf("query purpose must not set lock_timeout, got %v", rec2.stmts)
	}
	// Value allowlist rejects injection shapes.
	if !safeSessionValue("5000ms") {
		t.Fatal("5000ms should pass")
	}
	if safeSessionValue("1; DROP TABLE x") {
		t.Fatal("injection-shaped value must fail")
	}
	// OceanBase MySQL mode does not implement max_execution_time or innodb_lock_wait_timeout
	// and returns MySQL error 1193 (ER_UNKNOWN_SYSTEM_VARIABLE). applySessionDefaults must
	// tolerate 1193 while still failing closed on non-1193 errors.
	obRec := &recordingExecer{
		fail: map[string]error{
			"SET max_execution_time = 30000":   &mysql.MySQLError{Number: 1193, Message: "Unknown system variable 'max_execution_time'"},
			"SET innodb_lock_wait_timeout = 2": &mysql.MySQLError{Number: 1193, Message: "Unknown system variable 'innodb_lock_wait_timeout'"},
		},
	}
	if err := mp.applySessionDefaults(context.Background(), obRec); err != nil {
		t.Fatalf("OceanBase unknown system variable 1193 must be tolerated: %v", err)
	}
	fatalRec := &recordingExecer{
		fail: map[string]error{
			"SET max_execution_time = 30000": &mysql.MySQLError{Number: 1045, Message: "Access denied"},
		},
	}
	if err := mp.applySessionDefaults(context.Background(), fatalRec); err == nil {
		t.Fatal("non-1193 session error must fail closed")
	}
}

func TestValidateCursorStatement(t *testing.T) {
	ok := []string{
		"SELECT id FROM t", "select 1", "WITH c AS (SELECT 1) SELECT * FROM c", "  select\n1",
		// BUG-011: semicolons inside comments and string literals are not statement separators. Raw-text
		// strings.Contains(stmt, ";") previously falsely rejected all of these as 4011.
		"select 1 -- note; here",
		"select 1 /* block; semi */",
		"select 'a;b'",
		"select 1 # note; here",
		"/* leading */ select 1",
		"select 1 -- trailing",
		"EXPLAIN SELECT * FROM demo_db.demo_table LIMIT 10",
		"EXPLAIN WITH c AS (SELECT 1) SELECT * FROM c",
	}
	for _, s := range ok {
		if err := validateCursorStatement(s, false); err != nil {
			t.Fatalf("%q should pass: %v", s, err)
		}
	}
	bad := []string{
		"INSERT INTO t VALUES (1)",
		"UPDATE t SET x = 1",
		"SELECT 1; DROP TABLE t",
		"SELECT 1; ",
		"",
		"select 1; select 2",
		"EXPLAIN ANALYZE SELECT 1",
		"EXPLAIN FORMAT=JSON SELECT 1",
		"EXPLAIN FOR CONNECTION 1",
		"EXPLAIN FOR SCHEMA db SELECT 1",
		"EXPLAIN UPDATE t SET x = 1",
		"EXPLAIN users",
		"EXPLAIN SELECT sleep(1)",
		"EXPLAIN SELECT * FROM t INTO OUTFILE '/x'",
	}
	for _, s := range bad {
		if err := validateCursorStatement(s, false); err == nil {
			t.Fatalf("%q must be rejected", s)
		}
	}
	for _, s := range []string{
		"EXPLAIN SELECT 1",
		"EXPLAIN WITH c AS (SELECT 1) SELECT * FROM c",
	} {
		if err := validateCursorStatement(s, true); err != nil {
			t.Fatalf("PostgreSQL %q should pass: %v", s, err)
		}
	}
	for _, s := range []string{
		"EXPLAIN ANALYZE SELECT 1",
		"EXPLAIN ANALYSE SELECT 1",
		"EXPLAIN (ANALYZE) SELECT 1",
		"EXPLAIN (FORMAT JSON) SELECT 1",
		"EXPLAIN VERBOSE SELECT 1",
		"EXPLAIN UPDATE t SET x = 1",
		"EXPLAIN SELECT pg_sleep(1)",
		`EXPLAIN SELECT "pg_read_file"('/etc/passwd')`,
		"EXPLAIN SELECT 1 INTO t",
	} {
		if err := validateCursorStatement(s, true); err == nil {
			t.Fatalf("PostgreSQL %q must be rejected", s)
		}
	}
}

func normalizeValue(v any, col QueryColumn) QueryValue {
	_, mode := classifyColumnType(col.DatabaseType)
	return normalizeValueWithMode(v, mode)
}

func TestNormalizeValueKinds(t *testing.T) {
	varcharCol := QueryColumn{Name: "code", Ordinal: 1, DatabaseType: "VARCHAR"}
	charCol := QueryColumn{Name: "tag", Ordinal: 2, DatabaseType: "CHAR(16)"}
	textCol := QueryColumn{Name: "note", Ordinal: 3, DatabaseType: "TEXT"}
	intCol := QueryColumn{Name: "id", Ordinal: 4, DatabaseType: "INT"}
	int4Col := QueryColumn{Name: "id4", Ordinal: 5, DatabaseType: "INT4"}
	uintCol := QueryColumn{Name: "uid", Ordinal: 6, DatabaseType: "INT UNSIGNED"}
	mysqlUIntCol := QueryColumn{Name: "muid", Ordinal: 6, DatabaseType: "UNSIGNED INT"}
	bigintCol := QueryColumn{Name: "big", Ordinal: 7, DatabaseType: "BIGINT"}
	ubigintCol := QueryColumn{Name: "ubig", Ordinal: 8, DatabaseType: "BIGINT UNSIGNED"}
	mysqlUBigintCol := QueryColumn{Name: "mubig", Ordinal: 8, DatabaseType: "UNSIGNED BIGINT"}
	int8Col := QueryColumn{Name: "pg_big", Ordinal: 9, DatabaseType: "INT8"}
	decCol := QueryColumn{Name: "amt", Ordinal: 10, DatabaseType: "DECIMAL"}
	newDecCol := QueryColumn{Name: "new_amt", Ordinal: 11, DatabaseType: "NEWDECIMAL"}
	numCol := QueryColumn{Name: "pg_amt", Ordinal: 12, DatabaseType: "NUMERIC"}
	floatCol := QueryColumn{Name: "ratio", Ordinal: 13, DatabaseType: "DOUBLE"}
	boolCol := QueryColumn{Name: "flag", Ordinal: 14, DatabaseType: "BOOL"}
	emptyCol := QueryColumn{Name: "expr", Ordinal: 15}

	if v := normalizeValue(nil, intCol); v.Kind != "null" {
		t.Fatal("null kind")
	}

	// VARCHAR / CHAR / TEXT must never undergo numeric coercion.
	for _, tc := range []struct {
		col QueryColumn
		raw string
	}{
		{varcharCol, "9007199254740993"},
		{varcharCol, "0012345678"},
		{varcharCol, "1e3"},
		{varcharCol, "nan"},
		{varcharCol, "inf"},
		{varcharCol, "-inf"},
		{charCol, "42"},
		{textCol, "1.5"},
	} {
		v := normalizeValue([]byte(tc.raw), tc.col)
		if v.Kind != "string" || v.Text != tc.raw {
			t.Fatalf("%s(%q) = %+v, want string %q", tc.col.DatabaseType, tc.raw, v, tc.raw)
		}
	}

	// Safe integer types stay JSON numbers.
	for _, col := range []QueryColumn{intCol, int4Col, uintCol, mysqlUIntCol} {
		if v := normalizeValue([]byte("42"), col); v.Kind != "int" || v.Text != "42" {
			t.Fatalf("%s bytes int got %+v", col.DatabaseType, v)
		}
		if v := normalizeValue(int64(42), col); v.Kind != "int" || v.Text != "42" {
			t.Fatalf("%s int64 got %+v", col.DatabaseType, v)
		}
	}

	// PostgreSQL array / JSONB / BYTEA / NULL types stay strings without numeric coercion.
	for _, dbType := range []string{"_INT4", "JSONB", "BYTEA", "NULL"} {
		sem, _ := classifyColumnType(dbType)
		if sem != "string" {
			t.Fatalf("classifyColumnType(%q) = %q, want string", dbType, sem)
		}
		if v := normalizeValue("001234", QueryColumn{DatabaseType: dbType}); v.Kind != "string" || v.Text != "001234" {
			t.Fatalf("%s string coerced: %+v", dbType, v)
		}
	}

	// BIGINT / UNSIGNED BIGINT / DECIMAL / NUMERIC keep exact string values while retaining semantic type "number".
	for _, tc := range []struct {
		col  QueryColumn
		val  any
		want string
	}{
		{bigintCol, []byte("9007199254740993"), "9007199254740993"},
		{bigintCol, int64(9007199254740993), "9007199254740993"},
		{ubigintCol, []byte("18446744073709551615"), "18446744073709551615"},
		{mysqlUBigintCol, []byte("18446744073709551615"), "18446744073709551615"},
		{int8Col, int64(-9007199254740993), "-9007199254740993"},
		{decCol, []byte("10.00"), "10.00"},
		{newDecCol, []byte("12345678901234567890.12345"), "12345678901234567890.12345"},
		{numCol, []byte("0.0010"), "0.0010"},
	} {
		sem, _ := classifyColumnType(tc.col.DatabaseType)
		if sem != "number" {
			t.Fatalf("classifyColumnType(%q) = %q, want number", tc.col.DatabaseType, sem)
		}
		v := normalizeValue(tc.val, tc.col)
		if v.Kind != "string" || v.Text != tc.want {
			t.Fatalf("%s(%v) = %+v, want string %q", tc.col.DatabaseType, tc.val, v, tc.want)
		}
	}

	// Finite floats stay float (float32 keeps 32-bit shortest representation); NaN/Inf fall back to string.
	if v := normalizeValue([]byte("1.5"), floatCol); v.Kind != "float" || v.Text != "1.5" {
		t.Fatalf("finite float got %+v", v)
	}
	if v := normalizeValue(float32(0.1), floatCol); v.Kind != "float" || v.Text != "0.1" {
		t.Fatalf("float32(0.1) got %+v, want 0.1", v)
	}
	for _, nf := range []any{math.NaN(), math.Inf(1), math.Inf(-1), []byte("NaN"), []byte("Infinity"), []byte("-inf")} {
		if v := normalizeValue(nf, floatCol); v.Kind != "string" {
			t.Fatalf("non-finite float %v must normalize to string, got %+v", nf, v)
		}
	}

	// Booleans.
	if v := normalizeValue(true, boolCol); v.Kind != "bool" || v.Text != "true" {
		t.Fatalf("bool true got %+v", v)
	}
	if v := normalizeValue(int64(1), boolCol); v.Kind != "bool" || v.Text != "true" {
		t.Fatalf("bool int64(1) got %+v", v)
	}
	if v := normalizeValue(int64(0), boolCol); v.Kind != "bool" || v.Text != "false" {
		t.Fatalf("bool int64(0) got %+v", v)
	}
	if v := normalizeValue([]byte("t"), boolCol); v.Kind != "bool" || v.Text != "true" {
		t.Fatalf("bool text got %+v", v)
	}
	if v := normalizeValue([]byte("f"), boolCol); v.Kind != "bool" || v.Text != "false" {
		t.Fatalf("bool text false got %+v", v)
	}

	// Fallback (no DB type metadata): never coerce text to numbers; guard unsafe int64.
	if v := normalizeValue([]byte("001234"), emptyCol); v.Kind != "string" || v.Text != "001234" {
		t.Fatalf("fallback bytes must stay string, got %+v", v)
	}
	if v := normalizeValue(int64(9007199254740993), emptyCol); v.Kind != "string" || v.Text != "9007199254740993" {
		t.Fatalf("fallback unsafe int64 must become string, got %+v", v)
	}
	if v := normalizeValue(int64(42), emptyCol); v.Kind != "int" || v.Text != "42" {
		t.Fatalf("fallback safe int64 got %+v", v)
	}

	big := make([]byte, maxCellBytes+1)
	for i := range big {
		big[i] = 'a'
	}
	if v := normalizeValue(big, varcharCol); v.Kind != "bytes_placeholder" || v.Text != cellPlaceholder {
		t.Fatal("oversize cell must be placeholder")
	}
	if v := normalizeValue([]byte{0xff, 0xfe}, varcharCol); v.Kind != "bytes_placeholder" {
		t.Fatal("non-utf8 cell must be placeholder")
	}
}

func TestOpenPoolRejectsUnknownEngine(t *testing.T) {
	_, err := openPool(context.Background(), "oracle", Endpoint{Host: "x", Port: 1, CompatibilityMod: "oracle"},
		PurposeQuery, Credential{}, nil, AdapterOptions{})
	if !errors.Is(err, ErrUnsupportedTarget) {
		t.Fatalf("unknown engine must fail closed, got %v", err)
	}
	_, err = openPool(context.Background(), "mysql", Endpoint{Host: "x", Port: 1, CompatibilityMod: "mysql"},
		"bogus", Credential{}, nil, AdapterOptions{})
	if err == nil {
		t.Fatal("invalid purpose must fail")
	}
}

func TestReadOnlyPurposeGuards(t *testing.T) {
	if !ReadOnlyPurpose(PurposeReview) || !ReadOnlyPurpose(PurposeQuery) {
		t.Fatal("review/query read-only")
	}
	if ReadOnlyPurpose(PurposeExecution) {
		t.Fatal("execution writable")
	}
}

func TestStatementFailureClassification(t *testing.T) {
	// Deterministic rejection -> failed (transaction is not sealed; caller may roll back).
	dupErr := &mysql.MySQLError{Number: 1062}
	res := statementFailure("mysql", time.Now().UTC(), dupErr)
	if res.Outcome != OutcomeFailed || res.SanitizedFailureName != FailUniqueViolation {
		t.Fatalf("deterministic failure: %+v", res)
	}
	// Unknown driver error -> result_unknown (caller must seal and release resources).
	res = statementFailure("mysql", time.Now().UTC(), errors.New("connection reset by peer"))
	if res.Outcome != OutcomeResultUnknown || res.SendBoundary != SendBoundarySent {
		t.Fatalf("ambiguous failure: %+v", res)
	}
	// Cancellation -> cancelled.
	res = statementFailure("postgresql", time.Now().UTC(), context.Canceled)
	if res.Outcome != OutcomeCancelled {
		t.Fatalf("cancelled: %+v", res)
	}
}

// TestAdapterSuiteFixturePathResolves Proves in CI that the unified Suite fixture path resolves
// (Copilot questioned this relative path twice; this assertion runs even without the integration build tag).
func TestAdapterSuiteFixturePathResolves(t *testing.T) {
	candidates := []string{
		"../../../testdata/sql/adapter-suite-fixtures.json",
		"../../testdata/sql/adapter-suite-fixtures.json",
	}
	found := false
	for _, rel := range candidates {
		if _, err := os.Stat(rel); err == nil {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("adapter suite fixtures not resolvable from package directory")
	}
}

// TestValidateCursorStatementDangerousCalls SEC-0008 adapter-layer second line of defense:
// the pre-execution cursor guard equally rejects side-effecting function calls in quoted identifier
// form (bare word / quoted / schema-qualified / case variants) without false positives on non-function positions.
func TestValidateCursorStatementDangerousCalls(t *testing.T) {
	bad := []struct {
		stmt     string
		postgres bool
	}{
		{`select "pg_read_file"('/etc/passwd')`, true},
		{`select pg_catalog."pg_sleep"(10)`, true},
		{`select "PG_SLEEP"(1)`, true},
		{`select "pg_catalog"."pg_read_file"('/x')`, true},
		{"select `sleep`(1)", false},
		{"select `SLEEP`(2)", false},
		{"select mysql.`get_lock`('k',1)", false},
		{`select pg_sleep(1)`, true},
		{"select sleep(1)", false},
	}
	for _, c := range bad {
		if err := validateCursorStatement(c.stmt, c.postgres); err == nil {
			t.Errorf("validateCursorStatement(%q) accepted; want reject", c.stmt)
		}
	}
	ok := []struct {
		stmt     string
		postgres bool
	}{
		{`select "pg_sleep" from t`, true},
		{`select x as "pg_read_file" from t`, true},
		{"select `sleep` from t", false},
		{"select 1", false},
		{"select now()", true},
	}
	for _, c := range ok {
		if err := validateCursorStatement(c.stmt, c.postgres); err != nil {
			t.Errorf("validateCursorStatement(%q) = %v; want accept", c.stmt, err)
		}
	}
	// Lexical failure fails closed (unterminated string literal).
	if err := validateCursorStatement("select 'unterminated", false); err == nil {
		t.Error("unparsable statement accepted")
	}
}

type failingExecConnector struct {
	err error
}

func (c *failingExecConnector) Connect(context.Context) (driver.Conn, error) {
	return &failingExecConn{err: c.err}, nil
}
func (c *failingExecConnector) Driver() driver.Driver { return ctxStreamDriver{} }

type failingExecConn struct {
	err error
}

func (c *failingExecConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused prepare")
}
func (c *failingExecConn) Close() error              { return nil }
func (c *failingExecConn) Begin() (driver.Tx, error) { return noopTx{}, nil }
func (c *failingExecConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, c.err
}
func (c *failingExecConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, errors.New("query must not run when schema/search_path setup fails")
}

func TestInspectTableRollbackMetadataFailsClosedOnSchemaErrors(t *testing.T) {
	setupErr := errors.New("simulated schema apply failure")
	openFakePool := func(engine string) *PurposePool {
		sqlDB := sql.OpenDB(&failingExecConnector{err: setupErr})
		t.Cleanup(func() { _ = sqlDB.Close() })
		return &PurposePool{engine: engine, purpose: PurposeExecution, db: sqlDB}
	}

	pgPool := openFakePool("postgresql")
	if _, err := InspectTableRollbackMetadata(context.Background(), pgPool, nil, "bad;schema", "orders"); err == nil {
		t.Fatal("expected PostgreSQL invalid schema identifier error")
	}
	if _, err := InspectTableRollbackMetadata(WithRollbackSearchPath(context.Background(), []string{"app"}), pgPool, nil, "app", "orders"); err == nil {
		t.Fatal("expected PostgreSQL search_path apply error to fail closed")
	}
	if _, err := InspectTableRollbackMetadata(context.Background(), pgPool, nil, "app", "orders"); err == nil {
		t.Fatal("expected PostgreSQL schema apply error to fail closed")
	}

	mysqlPool := openFakePool("mysql")
	if _, err := InspectTableRollbackMetadata(context.Background(), mysqlPool, nil, "bad;schema", "orders"); err == nil {
		t.Fatal("expected MySQL invalid schema identifier error")
	}
	if _, err := InspectTableRollbackMetadata(context.Background(), mysqlPool, nil, "app_db", "orders"); err == nil {
		t.Fatal("expected MySQL USE schema failure to fail closed")
	}
}

type fakeTypedConnector struct {
	cols    []string
	dbTypes []string
	rows    [][]driver.Value
}

func (c *fakeTypedConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeTypedConn{connector: c}, nil
}
func (c *fakeTypedConnector) Driver() driver.Driver { return nil }

type fakeTypedConn struct{ connector *fakeTypedConnector }

func (c *fakeTypedConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeTypedConn) Close() error                        { return nil }
func (c *fakeTypedConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *fakeTypedConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, nil
}
func (c *fakeTypedConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &fakeTypedRows{
		cols:    c.connector.cols,
		dbTypes: c.connector.dbTypes,
		rows:    c.connector.rows,
	}, nil
}

type fakeTypedRows struct {
	cols    []string
	dbTypes []string
	rows    [][]driver.Value
	idx     int
}

func (r *fakeTypedRows) Columns() []string                       { return r.cols }
func (r *fakeTypedRows) Close() error                            { return nil }
func (r *fakeTypedRows) ColumnTypeDatabaseTypeName(i int) string { return r.dbTypes[i] }
func (r *fakeTypedRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestOpenSelectCursorUsesColumnTypes(t *testing.T) {
	sqlDB := sql.OpenDB(&fakeTypedConnector{
		cols:    []string{"code", "uid", "big_id", "amount", "ratio", "flag"},
		dbTypes: []string{"VARCHAR", "UNSIGNED INT", "UNSIGNED BIGINT", "DECIMAL", "DOUBLE", "BOOL"},
		rows: [][]driver.Value{
			{[]byte("0012345678"), []byte("42"), []byte("9007199254740993"), []byte("10.00"), []byte("1.5"), true},
		},
	})
	t.Cleanup(func() { _ = sqlDB.Close() })

	pool := &PurposePool{engine: "mysql", purpose: PurposeQuery, db: sqlDB, cursors: map[string]*liveCursor{}}
	adapter := &baseAdapter{}
	cur, err := adapter.OpenSelectCursor(context.Background(), pool, OpenCursorOptions{
		StatementSQL: "SELECT code, uid, big_id, amount, ratio, flag FROM t",
		SchemaName:   "app_db",
		PageSize:     10,
	})
	if err != nil {
		t.Fatalf("OpenSelectCursor: %v", err)
	}
	page, err := adapter.FetchCursorPage(context.Background(), pool, cur, 10)
	if err != nil {
		t.Fatalf("FetchCursorPage: %v", err)
	}

	wantCols := []QueryColumn{
		{Name: "code", Ordinal: 1, Type: "string", DatabaseType: "VARCHAR"},
		{Name: "uid", Ordinal: 2, Type: "number", DatabaseType: "UNSIGNED INT"},
		{Name: "big_id", Ordinal: 3, Type: "number", DatabaseType: "UNSIGNED BIGINT"},
		{Name: "amount", Ordinal: 4, Type: "number", DatabaseType: "DECIMAL"},
		{Name: "ratio", Ordinal: 5, Type: "number", DatabaseType: "DOUBLE"},
		{Name: "flag", Ordinal: 6, Type: "boolean", DatabaseType: "BOOL"},
	}
	if len(page.Columns) != len(wantCols) {
		t.Fatalf("columns len = %d, want %d", len(page.Columns), len(wantCols))
	}
	for i, w := range wantCols {
		if page.Columns[i] != w {
			t.Fatalf("column[%d] = %+v, want %+v", i, page.Columns[i], w)
		}
	}

	wantRow := []QueryValue{
		{Kind: "string", Text: "0012345678"},
		{Kind: "int", Text: "42"},
		{Kind: "string", Text: "9007199254740993"},
		{Kind: "string", Text: "10.00"},
		{Kind: "float", Text: "1.5"},
		{Kind: "bool", Text: "true"},
	}
	if len(page.Rows) != 1 || len(page.Rows[0]) != len(wantRow) {
		t.Fatalf("unexpected rows shape: %+v", page.Rows)
	}
	for i, w := range wantRow {
		if page.Rows[0][i] != w {
			t.Fatalf("row[0][%d] = %+v, want %+v", i, page.Rows[0][i], w)
		}
	}
}

func TestNormalizeDateColumnFormatsYYYYMMDD(t *testing.T) {
	sem, mode := classifyColumnType("DATE")
	if sem != "string" || mode != colModeDate {
		t.Fatalf("classifyColumnType(DATE) = (%q, %v), want (string, colModeDate)", sem, mode)
	}
	got := normalizeValueWithMode(time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC), mode)
	want := QueryValue{Kind: "string", Text: "2026-12-29"}
	if got != want {
		t.Fatalf("normalizeValueWithMode(DATE) = %+v, want %+v", got, want)
	}
	if s := normalizeValueWithMode("2026-12-29", mode); s != want {
		t.Fatalf("normalizeValueWithMode(DATE string) = %+v, want %+v", s, want)
	}
}
