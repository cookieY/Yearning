package application

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/authorization/auditlog"
	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/hashutil"
	"github.com/cookieY/YearningX/backend/internal/platform/txutil"
	"github.com/cookieY/YearningX/backend/internal/query/domain"
	"github.com/cookieY/YearningX/backend/internal/query/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

func TestQueryApplicationUnitHelpers(t *testing.T) {
	if _, err := NewServices(nil, nil, nil); err == nil {
		t.Fatal("expected error on nil NewServices dependencies")
	}

	if txutil.IsSerializationFailure(nil) {
		t.Fatal("expected false on nil error")
	}
	if !txutil.IsSerializationFailure(&pgconn.PgError{Code: "40001"}) {
		t.Fatal("expected true on 40001")
	}
	if !txutil.IsSerializationFailure(&pgconn.PgError{Code: "40P01"}) {
		t.Fatal("expected true on 40P01")
	}

	if !txutil.IsUniqueViolation(gorm.ErrDuplicatedKey) {
		t.Fatal("expected true on gorm.ErrDuplicatedKey")
	}
	if !txutil.IsUniqueViolation(&pgconn.PgError{Code: "23505"}) {
		t.Fatal("expected true on 23505")
	}
	if txutil.IsUniqueViolation(&pgconn.PgError{Code: "23503"}) {
		t.Fatal("expected false on 23503")
	}

	if id1, id2 := newID(), newID(); id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("newID returned non-unique or empty IDs: %q, %q", id1, id2)
	}
	if h := txutil.RequestHash("a", "b", "c"); h == "" || h != txutil.RequestHash("a", "b", "c") || h == txutil.RequestHash("c", "b", "a") {
		t.Fatalf("txutil.RequestHash determinism/order check failed: %q", h)
	}
	if h := hashutil.SHA256Hex([]byte("select 1")); len(h) != 64 {
		t.Fatalf("SHA256Hex expected 64-char hex, got %q", h)
	}
	if l := txutil.ForUpdate(); l.Strength != "UPDATE" {
		t.Fatalf("txutil.ForUpdate strength = %q, want UPDATE", l.Strength)
	}
	if k := dsKey([]string{"ds-2", "ds-1"}); k != "ds-2,ds-1," {
		t.Fatalf("dsKey = %q, want ds-2,ds-1,", k)
	}
	act := auditlog.UserActor("u-1", "alice")
	if act.Kind != "user" || act.UserID != "u-1" || act.Username != "alice" {
		t.Fatalf("auditlog.UserActor mismatch: %+v", act)
	}
	in := auditInput(Actor{UserID: "u-1", Username: "alice"}, "ev", "res", "id-1", "act", "succeeded")
	if in.EventType != "ev" || in.ResourceType != "res" || *in.ResourceID != "id-1" || in.Outcome != "succeeded" {
		t.Fatalf("auditInput mismatch: %+v", in)
	}

	if got := sessionTerminalFor("user_deleted"); got != "user_deleted" {
		t.Fatalf("sessionTerminalFor(user_deleted) = %q, want user_deleted", got)
	}
	if got := sessionTerminalFor("expired"); got != "expired" {
		t.Fatalf("sessionTerminalFor(expired) = %q, want expired", got)
	}
	if got := sessionTerminalFor("other"); got != "revoked" {
		t.Fatalf("sessionTerminalFor(other) = %q, want revoked", got)
	}

	// normalizeSensitiveColumns & sameStrings
	cols, err := normalizeSensitiveColumns([]string{"  Phone ", "EMAIL", "phone"})
	if err != nil || len(cols) != 2 {
		t.Fatalf("normalizeSensitiveColumns: cols=%v err=%v", cols, err)
	}
	if !sameStrings(cols, []string{"phone", "email"}) {
		t.Fatalf("sameStrings unexpected false: %v", cols)
	}
	if sameStrings([]string{"a"}, []string{"a", "b"}) || sameStrings([]string{"a"}, []string{"b"}) {
		t.Fatal("sameStrings unexpected true")
	}
	if _, err := normalizeSensitiveColumns([]string{""}); err == nil {
		t.Fatal("expected error on empty column name")
	}
	if _, err := normalizeSensitiveColumns([]string{strings.Repeat("a", 129)}); err == nil {
		t.Fatal("expected error on oversized column name")
	}
	tooMany := make([]string, 257)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("col_%d", i)
	}
	if _, err := normalizeSensitiveColumns(tooMany); err == nil {
		t.Fatal("expected error on >256 sensitive columns")
	}
}

func TestValidateRequestedUntil(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	if err := validateRequestedUntil(now, now, 43200); err == nil {
		t.Fatal("expected validation error for requested_until == now")
	} else {
		derr, ok := err.(*domain.Error)
		if !ok || derr.Code != domain.CodeValidationFailed || derr.BizMeta()["detail"] != "requested_until_in_past" {
			t.Fatalf("unexpected error for past requested_until: %#v", err)
		}
	}

	tooFar := now.Add(43201 * time.Minute)
	if err := validateRequestedUntil(now, tooFar, 43200); err == nil {
		t.Fatal("expected validation error when requested_until exceeds max duration")
	} else {
		derr, ok := err.(*domain.Error)
		if !ok || derr.Code != domain.CodeValidationFailed || derr.BizMeta()["detail"] != "requested_until_exceeds_max_minutes:43200" {
			t.Fatalf("unexpected error for exceeding max duration: %#v", err)
		}
	}

	within := now.Add(43200 * time.Minute)
	if err := validateRequestedUntil(now, within, 43200); err != nil {
		t.Fatalf("expected nil for valid requested_until, got %v", err)
	}
}

func TestSessionEligibleForGrantRebind(t *testing.T) {
	baseExp := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	laterExp := baseExp.Add(24 * time.Hour)
	earlierExp := baseExp.Add(-2 * time.Hour)
	covered := map[string]persistence.QueryAccessRequestDatasourceModel{
		"ds-1": {DatasourceID: "ds-1", CanQuery: true, CanExport: true},
		"ds-2": {DatasourceID: "ds-2", CanQuery: true, CanExport: false},
	}

	if !sessionEligibleForGrantRebind(baseExp, string(domain.GrantActive), laterExp, []string{"ds-1"}, covered) {
		t.Fatal("expected active session with covered datasources and later grant expiry to be eligible")
	}
	if sessionEligibleForGrantRebind(baseExp, string(domain.GrantActive), earlierExp, []string{"ds-1"}, covered) {
		t.Fatal("expected active grant with longer remaining expiry not to be shortened by earlier grant")
	}
	if !sessionEligibleForGrantRebind(baseExp, string(domain.GrantExpired), earlierExp, []string{"ds-1"}, covered) {
		t.Fatal("expected expired old grant session to be eligible when new grant covers its datasources")
	}
	if sessionEligibleForGrantRebind(baseExp, string(domain.GrantActive), laterExp, []string{"ds-1", "ds-3"}, covered) {
		t.Fatal("expected session with uncovered datasource not to be eligible")
	}
	noQuery := map[string]persistence.QueryAccessRequestDatasourceModel{
		"ds-1": {DatasourceID: "ds-1", CanQuery: false, CanExport: false},
	}
	if sessionEligibleForGrantRebind(baseExp, string(domain.GrantActive), laterExp, []string{"ds-1"}, noQuery) {
		t.Fatal("expected session whose datasource lacks CanQuery in new grant not to be eligible")
	}
	if sessionEligibleForGrantRebind(baseExp, string(domain.GrantActive), laterExp, nil, covered) {
		t.Fatal("expected empty session datasource list not to be eligible")
	}
}

func TestResolveColumnTypesAndMaskRowsJSON(t *testing.T) {
	cols := []database.QueryColumn{
		{Name: "code", Ordinal: 1, Type: "string", DatabaseType: "VARCHAR"},
		{Name: "big_id", Ordinal: 2, Type: "number", DatabaseType: "BIGINT"},
		{Name: "amount", Ordinal: 3, Type: "number", DatabaseType: "DECIMAL"},
		{Name: "count", Ordinal: 4, Type: "number", DatabaseType: "INT"},
		{Name: "ratio", Ordinal: 5, Type: "number", DatabaseType: "DOUBLE"},
		{Name: "flag", Ordinal: 6, Type: "boolean", DatabaseType: "BOOL"},
		{Name: "inferred", Ordinal: 7},
	}

	// Empty result set still preserves authoritative DB column types.
	emptyTypes := resolveColumnTypes(cols, nil)
	wantTypes := []string{"string", "number", "number", "number", "number", "boolean", "string"}
	if len(emptyTypes) != len(wantTypes) {
		t.Fatalf("len(emptyTypes) = %d, want %d", len(emptyTypes), len(wantTypes))
	}
	for i, w := range wantTypes {
		if emptyTypes[i] != w {
			t.Fatalf("emptyTypes[%d] = %q, want %q", i, emptyTypes[i], w)
		}
	}

	// Fallback column skips NULL in row 0 and picks the first non-null kind.
	rows := [][]database.QueryValue{
		{
			{Kind: "string", Text: "9007199254740993"},
			{Kind: "string", Text: "9007199254740994"},
			{Kind: "string", Text: "10.00"},
			{Kind: "int", Text: "42"},
			{Kind: "float", Text: "1.5"},
			{Kind: "bool", Text: "true"},
			{Kind: "null", Text: ""},
		},
		{
			{Kind: "string", Text: "nan"},
			{Kind: "string", Text: "0012345678"},
			{Kind: "string", Text: "1e3"},
			{Kind: "int", Text: "7"},
			{Kind: "string", Text: "NaN"},
			{Kind: "bool", Text: "false"},
			{Kind: "int", Text: "9"},
		},
	}
	gotTypes := resolveColumnTypes(cols, rows)
	if gotTypes[0] != "string" || gotTypes[1] != "number" || gotTypes[2] != "number" || gotTypes[6] != "number" {
		t.Fatalf("unexpected resolved types: %v", gotTypes)
	}

	masked := maskRows(rows, make([]bool, len(cols)))
	raw, err := json.Marshal(masked)
	if err != nil {
		t.Fatalf("json.Marshal(maskRows) failed: %v", err)
	}
	wantJSON := `[["9007199254740993","9007199254740994","10.00",42,1.5,true,null],["nan","0012345678","1e3",7,"NaN",false,9]]`
	if string(raw) != wantJSON {
		t.Fatalf("marshaled JSON mismatch:\ngot:  %s\nwant: %s", string(raw), wantJSON)
	}
}

type queryStubFingerprintSigner struct{}

func (queryStubFingerprintSigner) KeyID() string { return "test-fp-key" }
func (queryStubFingerprintSigner) HMACSHA256(data []byte) ([]byte, error) {
	return []byte(hashutil.SHA256Hex(data)), nil
}

func TestFingerprintAnalyzeExplainSelect(t *testing.T) {
	engine, err := fingerprint.NewEngine(queryStubFingerprintSigner{}, fingerprint.Options{})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	profiles := []fingerprint.Profile{
		{Engine: "mysql", Mode: "mysql"},
		{Engine: "postgresql", Mode: "postgresql"},
	}
	for _, profile := range profiles {
		for _, sql := range []string{
			"EXPLAIN SELECT * FROM demo_db.demo_table LIMIT 10",
			"EXPLAIN WITH cte AS (SELECT id FROM demo_db.orders) SELECT * FROM cte",
			"EXPLAIN /* check */ SELECT * FROM demo_db.demo_table WHERE note = 'explain' AND status = 'paid' LIMIT 10",
		} {
			res, aerr := engine.Analyze(profile, []byte(sql), nil)
			if aerr != nil {
				t.Fatalf("Analyze(%s, %q) failed: %v", profile.Engine, sql, aerr)
			}
			if res.CanonicalFingerprintHMAC == "" {
				t.Fatalf("Analyze(%s, %q) returned empty CanonicalFingerprintHMAC", profile.Engine, sql)
			}
		}
	}
}

func TestIsRejectedNonTabularExplain(t *testing.T) {
	mysqlExplain := domain.MaskPlan{PlainExplain: true, PlainExplainPostgres: false}
	pgExplain := domain.MaskPlan{PlainExplain: true, PlainExplainPostgres: true}
	if !isRejectedNonTabularExplain(mysqlExplain, []string{"EXPLAIN"}) {
		t.Fatal("expected MySQL single-column EXPLAIN to be rejected")
	}
	if !isRejectedNonTabularExplain(mysqlExplain, []string{" explain "}) {
		t.Fatal("expected trimmed case-insensitive MySQL single-column EXPLAIN to be rejected")
	}
	if isRejectedNonTabularExplain(mysqlExplain, []string{"id", "select_type", "table", "partitions", "type", "possible_keys", "key", "key_len", "ref", "rows", "filtered", "Extra"}) {
		t.Fatal("12-column MySQL tabular EXPLAIN must not be rejected")
	}
	if isRejectedNonTabularExplain(mysqlExplain, []string{"id", "estRows", "task", "access object", "operator info"}) {
		t.Fatal("5-column TiDB tabular EXPLAIN must not be rejected")
	}
	if isRejectedNonTabularExplain(pgExplain, []string{"QUERY PLAN"}) {
		t.Fatal("PostgreSQL single-column QUERY PLAN must not be rejected")
	}
	if isRejectedNonTabularExplain(pgExplain, []string{"EXPLAIN"}) {
		t.Fatal("PostgreSQL explain must not hit MySQL single-column EXPLAIN rejection")
	}
	if isRejectedNonTabularExplain(domain.MaskPlan{PlainExplain: false}, []string{"EXPLAIN"}) {
		t.Fatal("normal SELECT returning a column named explain must not be rejected")
	}
}
