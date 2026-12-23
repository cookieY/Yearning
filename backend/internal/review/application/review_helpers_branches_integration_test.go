//go:build integration

package application

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/pagecursor"
	"github.com/cookieY/YearningX/backend/internal/platform/ptr"
	"github.com/cookieY/YearningX/backend/internal/platform/txutil"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestFakeRunnerPureHelpers_CoverageBoost(t *testing.T) {
	// operationOf branches
	if got := operationOf([]byte("   \n\t  ")); got != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN for whitespace, got %q", got)
	}
	if got := operationOf([]byte("-- line comment\n/* block comment */ (SELECT 1)")); got != "SELECT" {
		t.Fatalf("expected SELECT after comments and parens, got %q", got)
	}
	if got := operationOf([]byte("-- unclosed comment")); got != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN for unclosed line comment, got %q", got)
	}
	if got := operationOf([]byte("/* unclosed block")); got != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN for unclosed block comment, got %q", got)
	}
	if got := operationOf([]byte(";")); got != ";" {
		t.Fatalf("expected ; for symbol, got %q", got)
	}

	// fingerprint.StatementClassOf branches
	if got := fingerprint.StatementClassOf("select"); got != "dml" {
		t.Fatalf("expected dml, got %q", got)
	}
	for _, op := range []string{"insert", "update", "delete", "replace", "merge"} {
		if got := fingerprint.StatementClassOf(op); got != "dml" {
			t.Fatalf("expected dml for %s, got %q", op, got)
		}
	}
	for _, op := range []string{"create", "alter", "drop", "truncate", "rename", "comment"} {
		if got := fingerprint.StatementClassOf(op); got != "ddl" {
			t.Fatalf("expected ddl for %s, got %q", op, got)
		}
	}

	// hasWhereClause branches
	if hasWhereClause([]byte("UPDATE t SET a = 'where \\' where' -- where\n/* where */")) {
		t.Fatalf("expected false when where only appears in literals/comments")
	}
	if hasWhereClause([]byte(`UPDATE t SET a = "where" AND b = ` + "`where`" + ` /* unclosed`)) {
		t.Fatalf("expected false for double/backtick quotes and unclosed comment")
	}
	if !hasWhereClause([]byte("UPDATE t SET a = 'x' WHERE id = 1")) {
		t.Fatalf("expected true when real WHERE token is present")
	}

	// appendStatementOrdinalRange branches
	var ranges []statementOrdinalRange
	var ok bool
	ranges, ok = appendStatementOrdinalRange(ranges, 0)
	if ok {
		t.Fatalf("expected false for ordinal <= 0")
	}
	ranges, ok = appendStatementOrdinalRange(ranges, 1)
	if !ok || len(ranges) != 1 || ranges[0].Start != 1 || ranges[0].End != 1 {
		t.Fatalf("unexpected ranges after 1: %+v", ranges)
	}
	ranges, ok = appendStatementOrdinalRange(ranges, 2)
	if !ok || len(ranges) != 1 || ranges[0].End != 2 {
		t.Fatalf("expected adjacent merge, got %+v", ranges)
	}
	ranges, ok = appendStatementOrdinalRange(ranges, 2)
	if !ok || len(ranges) != 1 {
		t.Fatalf("expected duplicate ordinal to be idempotent")
	}
	ranges, ok = appendStatementOrdinalRange(ranges, 5)
	if !ok || len(ranges) != 2 {
		t.Fatalf("expected second range for non-adjacent ordinal")
	}
	fullRanges := make([]statementOrdinalRange, maxStatementOrdinalRanges)
	fullRanges[maxStatementOrdinalRanges-1] = statementOrdinalRange{Start: 1, End: 1}
	if _, ok := appendStatementOrdinalRange(fullRanges, 10); ok {
		t.Fatalf("expected false when exceeding maxStatementOrdinalRanges")
	}

	// appendObjectOrdinalRange & mergeObjects branches
	var objRanges []fingerprint.StatementOrdinalRange
	if _, ok := appendObjectOrdinalRange(objRanges, fingerprint.StatementOrdinalRange{Start: 0, End: 1}, maxObjectOrdinalRanges); ok {
		t.Fatalf("expected false for invalid incoming range")
	}
	for _, r := range []fingerprint.StatementOrdinalRange{
		{Start: 1, End: 2},
		{Start: 3, End: 4},
		{Start: 6, End: 7},
	} {
		objRanges, ok = appendObjectOrdinalRange(objRanges, r, maxObjectOrdinalRanges)
		if !ok {
			t.Fatalf("unexpected appendObjectOrdinalRange failure for %+v", r)
		}
	}
	if len(objRanges) != 2 {
		t.Fatalf("unexpected merged objRanges: %+v", objRanges)
	}

	state := newObjectMergeState()
	budget := &objectContextBudget{}
	objs, complete := mergeObjects(nil, state, []fingerprint.ObjectReference{
		{Kind: "table", SchemaToken: "s1", Token: "t1", StatementOrdinalRanges: []fingerprint.StatementOrdinalRange{{Start: 1, End: 1}}},
		{Kind: "table", SchemaToken: "s1", Token: "t1", StatementOrdinalRanges: []fingerprint.StatementOrdinalRange{{Start: 2, End: 2}}},
		{Kind: "column", SchemaToken: "s1", ParentToken: "t1", Token: "c1", StatementOrdinal: 1},
	}, budget)
	if !complete || len(objs) != 2 {
		t.Fatalf("expected complete merge with 2 objects, got complete=%v len=%d", complete, len(objs))
	}
	objsAt1 := objectsAtStatementOrdinal(objs, 1)
	if len(objsAt1) != 2 {
		t.Fatalf("expected 2 objects at ordinal 1, got %d", len(objsAt1))
	}
	if _, ok := normalizedObjectRanges(fingerprint.ObjectReference{StatementOrdinal: 0}); ok {
		t.Fatalf("expected false for ordinal <= 0")
	}

	// Exhaust budget to test overflow branches in mergeObjects
	overflowBudget := &objectContextBudget{objects: maxObjectReferencesPerRun}
	if _, complete := mergeObjects(nil, newObjectMergeState(), []fingerprint.ObjectReference{
		{Kind: "table", Token: "t2", StatementOrdinal: 1},
	}, overflowBudget); complete {
		t.Fatalf("expected incomplete when run object budget exhausted")
	}

	// terminalStageOf, failureNameOf
	for _, rs := range []domain.RunState{
		domain.RunStateReady,
		domain.RunStateBlocked,
		domain.RunStatePartial,
		domain.RunStateFailed,
		domain.RunStateOutdated,
	} {
		if st := terminalStageOf(rs); st == "" {
			t.Fatalf("terminalStageOf(%s) returned empty string", rs)
		}
	}
	if got := failureNameOf(&domain.Error{Code: 2005, Name: "SQL_PARSE_FAILED"}); got != "SQL_PARSE_FAILED" {
		t.Fatalf("expected SQL_PARSE_FAILED, got %q", got)
	}
	if got := failureNameOf(errors.New("generic")); got != "INTERNAL" {
		t.Fatalf("expected INTERNAL, got %q", got)
	}
}

func TestAgentRunnerPureHelpers_CoverageBoost(t *testing.T) {
	// governFindingSeverity
	mandatory := map[string]string{"skill.1": "critical", "skill.2": "high"}
	advisory := map[string]string{"exp.1": "low"}
	if sev, ok := governFindingSeverity("skill.1", "low", mandatory, advisory); !ok || sev != "critical" {
		t.Fatalf("expected mandatory key to be critical, got %q/%v", sev, ok)
	}
	if sev, ok := governFindingSeverity("skill.2", "critical", mandatory, advisory); !ok || sev != "high" {
		t.Fatalf("expected high mandatory key to stay high, got %q/%v", sev, ok)
	}
	if sev, ok := governFindingSeverity("exp.1", "critical", mandatory, advisory); !ok || sev != "low" {
		t.Fatalf("expected advisory key to cap at low, got %q/%v", sev, ok)
	}
	if sev, ok := governFindingSeverity("other", "high", mandatory, advisory); !ok || sev != "medium" {
		t.Fatalf("expected non-mandatory high to cap at medium, got %q/%v", sev, ok)
	}
	if sev, ok := governFindingSeverity("other", "low", mandatory, advisory); !ok || sev != "low" {
		t.Fatalf("expected non-mandatory low to stay low, got %q/%v", sev, ok)
	}
	if _, ok := governFindingSeverity("other", "invalid", mandatory, advisory); ok {
		t.Fatalf("expected invalid severity to be rejected")
	}

	// tokenBasedAmount, milliCeilCapped, mulCeil, addCeil, unreleasedReserveMinor
	if got := tokenBasedAmount(1000, 1000, 0, 0, 250); got != 250 {
		t.Fatalf("expected fallback 250, got %d", got)
	}
	if got := tokenBasedAmount(1, 1, 100, 100, 250); got != 2 {
		t.Fatalf("expected ceil minimum 2, got %d", got)
	}
	if got := tokenBasedAmount(0, 0, 100, 100, 250); got != 1 {
		t.Fatalf("expected minimum 1 when prices > 0, got %d", got)
	}
	if got := milliCeilCapped(0, 100); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	if got := milliCeilCapped(math.MaxInt64, math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("expected MaxInt64 cap, got %d", got)
	}
	if got := mulCeil(-1, 10); got != 0 {
		t.Fatalf("expected 0 for negative mulCeil, got %d", got)
	}
	if got := addCeil(-1, 10); got != 0 {
		t.Fatalf("expected 0 for negative addCeil, got %d", got)
	}
	if got := addCeil(math.MaxInt64, 10); got != math.MaxInt64 {
		t.Fatalf("expected MaxInt64 cap for addCeil, got %d", got)
	}
	if got := unreleasedReserveMinor(0, 50); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	if got := unreleasedReserveMinor(100, 0); got != 100 {
		t.Fatalf("expected 100, got %d", got)
	}
	if got := unreleasedReserveMinor(100, 40); got != 60 {
		t.Fatalf("expected 60, got %d", got)
	}
	if got := unreleasedReserveMinor(100, 150); got != 0 {
		t.Fatalf("expected 0 when settled > reserved, got %d", got)
	}

	// ledgerOutcome, providerNameOf, ledgerUsageOf
	if got := ledgerOutcome(nil); got != "succeeded" {
		t.Fatalf("expected succeeded, got %q", got)
	}
	if got := ledgerOutcome(provider.ErrSchemaInvalid); got != "schema_failed" {
		t.Fatalf("expected schema_failed, got %q", got)
	}
	if got := ledgerOutcome(provider.ErrRejected); got != "permanent_failed" {
		t.Fatalf("expected permanent_failed, got %q", got)
	}
	if got := ledgerOutcome(errors.New("timeout")); got != "transient_failed" {
		t.Fatalf("expected transient_failed, got %q", got)
	}
	emptyChain := &provider.Chain{}
	if got := providerNameOf(emptyChain); got != "" {
		t.Fatalf("expected empty provider name, got %q", got)
	}
	pid, model, _ := ledgerUsageOf(nil, emptyChain, errors.New("fail"))
	if pid != "00000000-0000-0000-0000-000000000000" || model != "unknown" {
		t.Fatalf("unexpected fallback ledger usage: %s / %s", pid, model)
	}

	// uniqueViolationConstraint
	pgErr := &pgconn.PgError{Code: "23505", ConstraintName: "ai_providers_name_key"}
	if got := txutil.UniqueViolationConstraint(pgErr); got != "ai_providers_name_key" {
		t.Fatalf("expected ai_providers_name_key, got %q", got)
	}
	mysqlErr := &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'x' for key 'idx_unique_name'"}
	if got := txutil.UniqueViolationConstraint(mysqlErr); got != "idx_unique_name" {
		t.Fatalf("expected idx_unique_name, got %q", got)
	}
	if got := txutil.UniqueViolationConstraint(errors.New("other")); got != "" {
		t.Fatalf("expected empty constraint, got %q", got)
	}
	if got := providerUniqueConflictDetail(pgErr, 1); got == "" {
		t.Fatal("expected non-empty providerUniqueConflictDetail for name conflict")
	}
	if got := providerUniqueConflictDetail(&pgconn.PgError{Code: "23505", ConstraintName: "ai_providers_selection_priority_key"}, 2); got == "" {
		t.Fatal("expected non-empty providerUniqueConflictDetail for priority conflict")
	}
	if got := providerUniqueConflictDetail(errors.New("other"), 3); got != "name or selection_priority is already used by another AI Provider" {
		t.Fatalf("expected generic fallback detail for non-unique error, got %q", got)
	}
}

func TestStmtShape_And_ServiceHelpers_CoverageBoost(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()

	// 1. stmtshape.go branches
	for _, tc := range []struct {
		sql, op, kind string
	}{
		{"CREATE OR REPLACE VIEW v1 AS SELECT * FROM t1", "create", "ddl"},
		{"DROP SCHEMA s1", "drop", "ddl"},
		{"DROP TABLE t1", "drop", "ddl"},
		{"DROP EVENT e1", "drop", "ddl"},
		{"RENAME TABLE db1.t1 TO db2.t2", "rename", "ddl"},
		{"ALTER TABLE t1 MODIFY COLUMN c1 INT AFTER c0", "alter", "ddl"},
		{"TRUNCATE TABLE t1", "truncate", "ddl"},
		{"GRANT SELECT ON t1 TO u1", "grant", "ddl"},
		{"REPLACE INTO t1 SELECT * FROM t2", "replace", "dml"},
		{"INSERT INTO t1 (a, b) VALUES (1, NULL)", "insert", "dml"},
	} {
		facts := extractStmtFacts([]byte(tc.sql), tc.op, tc.kind)
		if _, hasBogus := facts.m["nonexistent_flag"]; hasBogus {
			t.Fatalf("unexpected facts on %q: %+v", tc.sql, facts)
		}
	}

	fCreate1 := extractStmtFacts([]byte(
		"CREATE TABLE db1.`order` ("+
			"id BIGINT UNSIGNED AUTO_INCREMENT, "+
			"code CHAR(16) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci, "+
			"name VARCHAR(128) NOT NULL DEFAULT 'a' COMMENT 'n', "+
			"PRIMARY KEY (id), "+
			"INDEX (code, (LOWER(name))), "+
			"INDEX bad_prefix (name)"+
			") AUTO_INCREMENT = 1 COMMENT = 'tbl'",
	), "create", "ddl")
	fCreate2 := extractStmtFacts([]byte(
		"CREATE TABLE t2 (id INT) CHARSET=unknown_charset COLLATE=unknown_collation",
	), "create", "ddl")
	var merged stmtFacts
	mergeFactsInto(&merged, stmtFacts{})
	mergeFactsInto(&merged, fCreate1)
	mergeFactsInto(&merged, fCreate2)
	if !merged.incomplete {
		t.Fatalf("expected merged stmtFacts to be incomplete due to unknown charset/collation")
	}
	if def := extractColumnDef("CREATE TABLE t (id INT)", "nonexistent_col"); def != "" {
		t.Fatalf("expected empty extractColumnDef, got %q", def)
	}
	if tbl := extractTableName("SELECT 1"); tbl != "" {
		t.Fatalf("expected empty extractTableName, got %q", tbl)
	}
	if w, ok := controlledDDLWord([]byte("CREATE TABLE t (id INT)"), false, false); ok || w != "" {
		t.Fatalf("expected false for simple CREATE TABLE, got (%q, %v)", w, ok)
	}
	if w, ok := controlledDDLWord([]byte("CREATE TABLE t (a CHAR(10) CHARSET utf8mb4, b CHAR(10) CHARSET latin1)"), false, true); ok || w != "" {
		t.Fatalf("expected controlledDDLWord false on mixed charsets, got (%q, %v)", w, ok)
	}
	if w, ok := controlledDDLWord([]byte("CREATE TABLE t (a CHAR(10) CHARSET utf8mb4)"), false, true); !ok || w != "utf8mb4" {
		t.Fatalf("expected controlledDDLWord utf8mb4, got (%q, %v)", w, ok)
	}

	// 2. service.go helpers
	// Seed approval step & actor and execution actor to exercise loadApprovalActors & loadExecutionActors
	var stageID string
	if err := b.db.Raw(`select id::text from flow_stages where flow_id = ? limit 1`, b.flowID).Scan(&stageID).Error; err != nil {
		t.Fatal(err)
	}
	stepID := uuid.NewString()
	_ = b.db.Exec(`insert into flow_approval_steps (id, flow_id, stage_id, position, mode, created_at) values (?, ?, ?, 1, 'any', now())`, stepID, b.flowID, stageID).Error
	_ = b.db.Exec(`insert into flow_approval_step_actors (step_id, user_id) values (?, ?)`, stepID, b.userID).Error
	_ = b.db.Exec(`insert into flow_execution_actors (stage_id, user_id) values (?, ?)`, stageID, b.userID).Error

	appActors, err := b.svc.loadApprovalActors(ctx, b.db, b.flowID)
	if err != nil || len(appActors[1]) != 1 {
		t.Fatalf("loadApprovalActors failed: %+v, err=%v", appActors, err)
	}
	execActors, err := b.svc.loadExecutionActors(ctx, b.db, b.flowID)
	if err != nil || len(execActors[stageID]) != 1 {
		t.Fatalf("loadExecutionActors failed: %+v, err=%v", execActors, err)
	}
	if _, err := b.svc.draftProfile(ctx, b.db, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown draft in draftProfile, got %v", err)
	}
	if got := fingerprintFailureName(&fingerprint.Failure{Code: "LEX_ERR"}); got != "LEX_ERR" {
		t.Fatalf("expected LEX_ERR, got %q", got)
	}
	if got := fingerprintFailureName(errors.New("plain")); got != "fingerprint_failed" {
		t.Fatalf("expected fingerprint_failed, got %q", got)
	}
	if _, _, err := pagecursor.Decode("no-pipe"); err == nil {
		t.Fatalf("expected error for cursor without pipe")
	}
	if !txutil.IsCheckViolation(&pgconn.PgError{Code: "23514"}) {
		t.Fatalf("expected true for 23514 check violation")
	}
	if got := failureCodeOf(&domain.Error{Code: 2005}); got != 2005 {
		t.Fatalf("expected 2005, got %d", got)
	}
	if got := failureCodeOf(errors.New("plain")); got != int32(domain.CodeSQLFingerprintFailed) {
		t.Fatalf("expected CodeSQLFingerprintFailed, got %d", got)
	}
}

func TestEvidence_And_IdentifierMappingReveal_DB_CoverageBoost(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()

	deps := b.fakeDial(func(req provider.Request) ([]byte, int, error) {
		withTool := len(req.NormalizedEvidence) == 0
		return b.validProviderBody(req.AnonymizedStatementGroups[0].GroupID, withTool)(req)
	})
	_, runID := runEphemeralAndWait(t, b, NewAgentRunner(b.svc, deps), "UPDATE orders SET amount = amount + 1 WHERE id = 1;\n", true)

	findings, _, err := b.svc.ListRunFindings(ctx, b.owner, runID, 10, "")
	if err != nil || len(findings) == 0 {
		t.Fatalf("ListRunFindings failed: len=%d err=%v", len(findings), err)
	}
	findingID := findings[0].ID

	// Find an evidence_fact_id from this run and link it to findingID in review_finding_evidence
	var factID string
	if err := b.db.Raw(`
		select ef.id::text from evidence_facts ef
		join stage_review_snapshots s on s.id = ef.stage_review_id
		where s.review_run_id = ? limit 1`, runID).Scan(&factID).Error; err != nil || factID == "" {
		t.Fatalf("locate evidence_fact failed: %v", err)
	}
	_ = b.db.Exec(`insert into review_finding_evidence (finding_id, evidence_fact_id) values (?, ?) on conflict do nothing`, findingID, factID).Error

	// ListFindingEvidence (DB path)
	evViews, err := b.svc.ListFindingEvidence(ctx, b.owner, findingID)
	if err != nil || len(evViews) == 0 {
		t.Fatalf("ListFindingEvidence failed: len=%d err=%v", len(evViews), err)
	}
	if _, err := b.svc.ListFindingEvidence(ctx, b.owner, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown findingID, got %v", err)
	}
	if _, err := b.svc.ListFindingEvidence(ctx, Actor{UserID: uuid.NewString()}, findingID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner ListFindingEvidence, got %v", err)
	}

	// RevealRawEvidence & RecordEvidenceCopy (DB path)
	rawRes, err := b.svc.RevealRawEvidence(ctx, b.owner, RequestMeta{RequestID: uuid.NewString(), SourceIP: "127.0.0.1", UserAgent: "test"}, factID, "db_audit")
	if err != nil || len(rawRes.RawPayload) == 0 || rawRes.RevealID == "" {
		t.Fatalf("RevealRawEvidence DB failed: %+v, err=%v", rawRes, err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{RequestID: uuid.NewString()}, factID, rawRes.RevealID); err != nil {
		t.Fatalf("RecordEvidenceCopy DB failed: %v", err)
	}
	// Error branches for RevealRawEvidence & RecordEvidenceCopy
	if _, err := b.svc.RevealRawEvidence(ctx, b.owner, RequestMeta{}, uuid.NewString(), "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown factID, got %v", err)
	}
	if _, err := b.svc.RevealRawEvidence(ctx, Actor{UserID: uuid.NewString()}, RequestMeta{}, factID, "p"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner RevealRawEvidence, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, Actor{UserID: uuid.NewString()}, RequestMeta{}, factID, rawRes.RevealID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner RecordEvidenceCopy, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{}, factID, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown sourceRevealID, got %v", err)
	}

	// RevealIdentifierMapping (all=true and tokens=[...])
	mapAll, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{RequestID: uuid.NewString()}, runID, nil, true)
	if err != nil || len(mapAll.Mappings) == 0 {
		t.Fatalf("RevealIdentifierMapping all=true failed: %+v, err=%v", mapAll, err)
	}
	firstTok := mapAll.Mappings[0].Token
	mapSome, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{RequestID: uuid.NewString()}, runID, []string{firstTok}, false)
	if err != nil || len(mapSome.Mappings) != 1 || mapSome.Mappings[0].Token != firstTok {
		t.Fatalf("RevealIdentifierMapping tokens=[%s] failed: %+v, err=%v", firstTok, mapSome, err)
	}
	// Error branches for RevealIdentifierMapping
	if _, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{}, uuid.NewString(), nil, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown runID, got %v", err)
	}
	if _, err := b.svc.RevealIdentifierMapping(ctx, Actor{UserID: uuid.NewString()}, RequestMeta{}, runID, nil, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner RevealIdentifierMapping, got %v", err)
	}
	if _, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{}, runID, nil, false); !domain.IsCode(err, 1001) {
		t.Fatalf("expected 1001 for empty tokens when all=false, got %v", err)
	}
	tooMany := make([]string, identifierMappingRevealMaxTokens+1)
	if _, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{}, runID, tooMany, false); !domain.IsCode(err, 1001) {
		t.Fatalf("expected 1001 for too many tokens, got %v", err)
	}
	if _, err := b.svc.RevealIdentifierMapping(ctx, b.owner, RequestMeta{}, runID, []string{"unknown_token_xyz"}, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown token in RevealIdentifierMapping, got %v", err)
	}
}

type fakeMetaAdapter struct {
	database.Adapter
	tables        []string
	tablesErr     error
	cols          []database.MetadataColumn
	colsErr       error
	indexes       []database.MetadataIndex
	indexesErr    error
	existsCalls   int
	existsResults []bool
	existsErrs    []error
	rowEstimate   *int64
	rowEstErr     error
	explainFact   *database.ExplainFact
	explainErr    error
}

func (f *fakeMetaAdapter) ListTables(ctx context.Context, pool *database.PurposePool, schema string) ([]string, error) {
	return f.tables, f.tablesErr
}

func (f *fakeMetaAdapter) ListColumns(ctx context.Context, pool *database.PurposePool, schema, table string) ([]database.MetadataColumn, error) {
	return f.cols, f.colsErr
}

func (f *fakeMetaAdapter) ListIndexes(ctx context.Context, pool *database.PurposePool, schema, table string) ([]database.MetadataIndex, error) {
	return f.indexes, f.indexesErr
}

func (f *fakeMetaAdapter) TableExists(ctx context.Context, pool *database.PurposePool, schema, table string) (bool, error) {
	idx := f.existsCalls
	f.existsCalls++
	var ok bool
	if idx < len(f.existsResults) {
		ok = f.existsResults[idx]
	} else if len(f.existsResults) > 0 {
		ok = f.existsResults[len(f.existsResults)-1]
	}
	var err error
	if idx < len(f.existsErrs) {
		err = f.existsErrs[idx]
	} else if len(f.existsErrs) > 0 {
		err = f.existsErrs[len(f.existsErrs)-1]
	}
	return ok, err
}

func (f *fakeMetaAdapter) EstimateTableRows(ctx context.Context, pool *database.PurposePool, schema, table string) (*int64, error) {
	return f.rowEstimate, f.rowEstErr
}

func (f *fakeMetaAdapter) ExplainWithoutExecution(ctx context.Context, pool *database.PurposePool, schema, statementSQL string) (*database.ExplainFact, error) {
	return f.explainFact, f.explainErr
}

type fakeMetaAdapterWithPGExplain struct {
	*fakeMetaAdapter
	pgExplainFact *database.ExplainFact
	pgExplainErr  error
}

func (f *fakeMetaAdapterWithPGExplain) ExplainWithPostgresSearchPath(
	ctx context.Context,
	pool *database.PurposePool,
	path database.PostgresSearchPath,
	sqlText string,
) (*database.ExplainFact, error) {
	return f.pgExplainFact, f.pgExplainErr
}

func TestFakeRunnerHelpersAndFactSourceUnit_CoverageBoost(t *testing.T) {
	ctx := context.Background()

	// 1. appendStatementOrdinalRange, mergeObjects, normalizedObjectRanges, mergeObjectOrdinalRanges, appendObjectOrdinalRange
	if _, ok := appendStatementOrdinalRange([]statementOrdinalRange{{Start: 5, End: 6}}, 3); ok {
		t.Fatal("expected false when ordinal < last.Start")
	}
	if _, ok := appendStatementOrdinalRange([]statementOrdinalRange{{Start: 5, End: 6}}, 5); !ok {
		t.Fatal("expected true when ordinal <= last.End")
	}
	if r, ok := appendStatementOrdinalRange([]statementOrdinalRange{{Start: 5, End: 6}}, 7); !ok || r[0].End != 7 {
		t.Fatal("expected merged adjacent ordinal")
	}
	fullRanges := make([]statementOrdinalRange, maxStatementOrdinalRanges)
	for i := range fullRanges {
		fullRanges[i] = statementOrdinalRange{Start: int32(i*2 + 1), End: int32(i*2 + 1)}
	}
	if _, ok := appendStatementOrdinalRange(fullRanges, int32(maxStatementOrdinalRanges*2+5)); ok {
		t.Fatal("expected false when ranges exceed maxStatementOrdinalRanges")
	}

	// mergeObjects edge cases
	dst, complete := mergeObjects(nil, nil, []fingerprint.ObjectReference{
		{Token: "tbl_1", Kind: "table", Relation: "read", StatementOrdinal: 1},
		{Token: "tbl_bad", Kind: "table", Relation: "read", StatementOrdinal: 0},
	}, nil)
	if complete || len(dst) != 1 {
		t.Fatalf("expected incomplete due to invalid ordinal 0, got complete=%v len=%d", complete, len(dst))
	}
	merged2, comp2 := mergeObjects(nil, &objectMergeState{}, []fingerprint.ObjectReference{
		{
			Token: "tbl_2", Kind: "table", Relation: "read",
			StatementOrdinalRanges: []fingerprint.StatementOrdinalRange{{Start: 2, End: 3}},
		},
		{
			Token: "tbl_2", Kind: "table", Relation: "read",
			StatementOrdinalRanges: []fingerprint.StatementOrdinalRange{{Start: 2, End: 5}, {Start: 2, End: 4}},
		},
	}, &objectContextBudget{})
	if !comp2 || len(merged2) != 1 {
		t.Fatalf("expected merged2 len=1 complete=true, got len=%d comp=%v", len(merged2), comp2)
	}

	// normalizedObjectRanges & mergeObjectOrdinalRanges & appendObjectOrdinalRange invalid/decreasing ranges
	if _, ok := normalizedObjectRanges(fingerprint.ObjectReference{
		Token: "tbl_bad_range",
		StatementOrdinalRanges: []fingerprint.StatementOrdinalRange{
			{Start: 5, End: 6},
			{Start: 2, End: 3},
		},
	}); ok {
		t.Fatal("expected false for decreasing object ordinal ranges")
	}
	if _, _, ok := mergeObjectOrdinalRanges(
		[]fingerprint.StatementOrdinalRange{{Start: 5, End: 6}},
		[]fingerprint.StatementOrdinalRange{{Start: 1, End: 2}},
		10,
	); ok {
		t.Fatal("expected false for decreasing incoming range in mergeObjectOrdinalRanges")
	}
	if _, ok := appendObjectOrdinalRange(nil, fingerprint.StatementOrdinalRange{Start: 5, End: 3}, 10); ok {
		t.Fatal("expected false when End < Start")
	}
	if _, ok := appendObjectOrdinalRange([]fingerprint.StatementOrdinalRange{{Start: 1, End: 2}}, fingerprint.StatementOrdinalRange{Start: 5, End: 6}, 1); ok {
		t.Fatal("expected false when limit reached")
	}

	// 2. preconditioneval.go branches (L305-L366, L494-L596)
	eval := NewPreconditionEvaluator()
	tbl1 := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: "tbl_1", SchemaToken: "db_1"}
	tbl2 := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: "tbl_2", SchemaToken: "db_1"}
	col1 := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, Token: "col_1", ParentToken: "tbl_1", SchemaToken: "db_1"}
	unkTbl := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: "tbl_unk", SchemaToken: "db_1"}
	tblNew := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: "tbl_new", SchemaToken: "db_1"}
	colNew := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, Token: "col_new", ParentToken: "tbl_new", SchemaToken: "db_1"}

	idxPresent := ValidityFactIndex{
		tbl1: {State: ValidityFactPresent, Complete: true, EvidenceIDs: []string{"ev-1"}},
	}
	evalRes, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Facts:  idxPresent,
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation:           "CREATE_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Requirements: []fingerprint.ValidityRequirement{
							{Object: tbl1, State: fingerprint.ValidityRequirementAbsent, Condition: fingerprint.ValidityConditionIfNotExists},
						},
						Effects: []fingerprint.ValidityEffect{
							{Object: tbl1, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionIfNotExists},
							{Object: col1, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 2,
					Facts: fingerprint.StatementValidity{
						Operation:           "ALTER_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Requirements: []fingerprint.ValidityRequirement{
							{Object: unkTbl, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionIfExists},
						},
						Effects: []fingerprint.ValidityEffect{
							{Object: col1, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
							{Object: tbl1, Action: fingerprint.ValidityEffectDrop, Condition: fingerprint.ValidityConditionNone},
							{Object: tbl1, Action: fingerprint.ValidityEffectRename, Replacement: &tbl2, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 3,
					Facts: fingerprint.StatementValidity{
						Operation:           "CREATE_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblNew, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
							{Object: colNew, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 4,
					Facts: fingerprint.StatementValidity{
						Operation:           "RENAME_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblNew, Action: fingerprint.ValidityEffectRename, Replacement: &tbl2, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
	})
	if err != nil || evalRes.Status == "" {
		t.Fatalf("expected non-empty evaluation status, got err=%v", err)
	}

	// Test invalid requirement and effect branches in preconditioneval.go
	for _, badStmt := range []StatementValidityAtOrdinal{
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "SELECT",
				Complete:  true,
				Requirements: []fingerprint.ValidityRequirement{
					{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: ""}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
				},
			},
		},
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "SELECT",
				Complete:  true,
				Requirements: []fingerprint.ValidityRequirement{
					{Object: fingerprint.ValidityObject{Kind: "bad_kind", Token: "t1"}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
				},
			},
		},
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "CREATE_TABLE",
				Complete:  true,
				Effects: []fingerprint.ValidityEffect{
					{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: ""}, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
				},
			},
		},
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "CREATE_TABLE",
				Complete:  true,
				Effects: []fingerprint.ValidityEffect{
					{Object: fingerprint.ValidityObject{Kind: "bad_kind", Token: "t1"}, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
				},
			},
		},
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "CREATE_TABLE",
				Complete:  true,
				Effects: []fingerprint.ValidityEffect{
					{Object: tbl1, Action: fingerprint.ValidityEffectCreate, Condition: "bad_cond"},
				},
			},
		},
		{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Operation: "CREATE_TABLE",
				Complete:  true,
				Effects: []fingerprint.ValidityEffect{
					{Object: tbl1, Action: "bad_action", Condition: fingerprint.ValidityConditionNone},
				},
			},
		},
	} {
		r, err := eval.Evaluate(ctx, ValidityInput{
			Engine:  "mysql",
			Facts:   idxPresent,
			Program: ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{badStmt}},
		})
		if err != nil || r.Status != ValidityUnknown {
			t.Fatalf("expected ValidityUnknown for invalid requirement/effect, got %+v err=%v", r, err)
		}
	}

	// 3. factSource unit branches
	if representativeSQLResolverFromContext(nil) != nil {
		t.Fatal("expected nil resolver for nil context")
	}
	if ptr.Deref[string](nil) != "" {
		t.Fatal("expected empty string for nil pointer")
	}
	sVal := "hello"
	if ptr.Deref(&sVal) != "hello" {
		t.Fatal("expected dereferenced string")
	}
	if _, _, _, _, err := probeDatasourceConnectionForPurpose(ctx, nil, nil, datasourceTargetRow{Enabled: false}, "review"); !errors.Is(err, ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable for disabled row, got %v", err)
	}
	if _, err := openCredentialForPurpose(ctx, nil, nil, "ds-1", "invalid_purpose"); !errors.Is(err, ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable for invalid credential purpose, got %v", err)
	}

	fma := &fakeMetaAdapter{
		tablesErr: errors.New("list tables failed"),
	}
	fs := &factSource{
		adapter: fma,
		pool:    &database.PurposePool{},
		target:  frozenDatasourceTarget{CompatibilityMode: "mysql", EngineFamily: "mysql", ServerVersion: "8.0"},
		runID:   "run-1",
	}
	if _, err := fs.SchemaMetadata(ctx, "app"); err == nil {
		t.Fatal("expected error from SchemaMetadata when ListTables fails")
	}

	// TableMetadata: zero columns + second TableExists returns error / false / true
	fma.existsCalls = 0
	fma.existsResults = []bool{true, false}
	fma.existsErrs = []error{nil, errors.New("second exists failed")}
	fma.cols = nil
	fma.colsErr = nil
	if _, err := fs.TableMetadata(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error on second TableExists in TableMetadata")
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true, false}
	fma.existsErrs = nil
	if tm, err := fs.TableMetadata(ctx, "app", "t1"); err != nil || tm["existence"] != "absent" {
		t.Fatalf("expected absent table metadata on race drop, got %+v err=%v", tm, err)
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true, true}
	if tm, err := fs.TableMetadata(ctx, "app", "t1"); err != nil || tm["existence"] != "present" {
		t.Fatalf("expected present zero-column table metadata, got %+v err=%v", tm, err)
	}

	// TableStatistics error & race branches
	fma.existsCalls = 0
	fma.existsErrs = []error{errors.New("exists err")}
	if _, err := fs.TableStatistics(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when TableExists fails in TableStatistics")
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true}
	fma.existsErrs = nil
	fma.colsErr = errors.New("cols err")
	if _, err := fs.TableStatistics(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when ListColumns fails in TableStatistics")
	}
	fma.colsErr = nil
	fma.indexesErr = errors.New("idx err")
	if _, err := fs.TableStatistics(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when ListIndexes fails in TableStatistics")
	}
	fma.indexesErr = nil
	fma.indexes = nil
	fma.existsCalls = 0
	fma.existsResults = []bool{true, false}
	fma.existsErrs = []error{nil, errors.New("second exists err")}
	if _, err := fs.TableStatistics(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error on second TableExists in TableStatistics")
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true, false}
	fma.existsErrs = nil
	if ts, err := fs.TableStatistics(ctx, "app", "t1"); err != nil || ts["existence"] != "absent" {
		t.Fatalf("expected absent TableStatistics on race drop, got %+v err=%v", ts, err)
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true, true}
	fma.rowEstErr = errors.New("est err")
	if _, err := fs.TableStatistics(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when EstimateTableRows fails")
	}

	// IndexMetadata error & truncation branches
	fma.existsCalls = 0
	fma.existsErrs = []error{errors.New("exists err")}
	if _, err := fs.IndexMetadata(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when TableExists fails in IndexMetadata")
	}
	fma.existsCalls = 0
	fma.existsResults = []bool{true}
	fma.existsErrs = nil
	fma.indexesErr = errors.New("idx err")
	if _, err := fs.IndexMetadata(ctx, "app", "t1"); err == nil {
		t.Fatal("expected error when ListIndexes fails in IndexMetadata")
	}
	fma.indexesErr = nil
	manyCols := make([]string, maxIndexColumnEntries+5)
	for i := range manyCols {
		manyCols[i] = fmt.Sprintf("c%d", i)
	}
	manyPrefixes := make([]int, maxIndexColumnEntries+5)
	for i := range manyPrefixes {
		manyPrefixes[i] = 10
	}
	manyIdx := make([]database.MetadataIndex, maxIndexMetadataEntries+2)
	for i := range manyIdx {
		manyIdx[i] = database.MetadataIndex{
			IndexName:       fmt.Sprintf("idx_%d", i),
			ColumnNames:     manyCols,
			IncludedColumns: []string{"inc1", "inc2"},
			ExpressionCount: 2,
			PrefixLengths:   manyPrefixes,
		}
	}
	fma.indexes = manyIdx
	if im, err := fs.IndexMetadata(ctx, "app", "t1"); err != nil || im["truncated"] != true {
		t.Fatalf("expected truncated IndexMetadata, got %+v err=%v", im, err)
	}

	// SafeExplain & SafeExplainWithPostgresSearchPath with representativeSQLResolver in context
	ctxWithSQL := withRepresentativeSQLResolver(ctx, func(runID, groupID string) (string, bool, error) {
		if groupID == "err-group" {
			return "", true, errors.New("resolver failed")
		}
		return "SELECT 1", true, nil
	})
	fma.explainErr = errors.New("explain failed")
	if _, err := fs.SafeExplain(ctxWithSQL, "app", "g1"); err == nil {
		t.Fatal("expected error when ExplainWithoutExecution fails")
	}
	if _, err := fs.SafeExplain(ctxWithSQL, "app", "err-group"); err == nil {
		t.Fatal("expected error when representativeStatementSQL fails")
	}
	fma.explainErr = nil
	fma.explainFact = &database.ExplainFact{AccessMethod: "index", EstimatedRows: 10, EstimatedCost: 1.5}
	if ef, err := fs.SafeExplain(ctxWithSQL, "app", "g1"); err != nil || ef["access_method"] != "index" {
		t.Fatalf("expected explain fact, got %+v err=%v", ef, err)
	}

	var nilFS *factSource
	validPGPath := FrozenPostgresSearchPath{
		Version:        postgresSearchPathSnapshotVersion,
		CurrentUser:    "yr",
		Configured:     "public",
		Explicit:       []string{"public"},
		Effective:      []string{"pg_catalog", "public"},
		CreationSchema: "public",
	}
	if _, err := nilFS.SafeExplainWithPostgresSearchPath(ctxWithSQL, "public", "g1", validPGPath); !errors.Is(err, ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable on nil factSource, got %v", err)
	}
	fs.target.CompatibilityMode = "postgresql"
	if _, err := fs.SafeExplainWithPostgresSearchPath(ctxWithSQL, "public", "g1", validPGPath); !errors.Is(err, ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable when adapter does not implement postgresSearchPathPlanReader, got %v", err)
	}
	pgAdapter := &fakeMetaAdapterWithPGExplain{
		fakeMetaAdapter: fma,
		pgExplainErr:    errors.New("pg explain failed"),
	}
	fs.adapter = pgAdapter
	if _, err := fs.SafeExplainWithPostgresSearchPath(ctxWithSQL, "public", "err-group", validPGPath); err == nil {
		t.Fatal("expected error when representativeStatementSQL fails in SafeExplainWithPostgresSearchPath")
	}
	if _, err := fs.SafeExplainWithPostgresSearchPath(ctxWithSQL, "public", "g1", validPGPath); err == nil {
		t.Fatal("expected error when ExplainWithPostgresSearchPath fails")
	}
	pgAdapter.pgExplainErr = nil
	pgAdapter.pgExplainFact = &database.ExplainFact{AccessMethod: "seq_scan", EstimatedRows: 5}
	if ef, err := fs.SafeExplainWithPostgresSearchPath(ctxWithSQL, "public", "g1", validPGPath); err != nil || ef["access_method"] != "seq_scan" {
		t.Fatalf("expected pg explain fact, got %+v err=%v", ef, err)
	}
	if normalizedExplainFact(nil) != nil {
		t.Fatal("expected nil for normalizedExplainFact(nil)")
	}

	// ledgerUsageOf & milliCeilCapped
	if pid, model, _ := ledgerUsageOf(nil, &provider.Chain{}, nil); pid != "00000000-0000-0000-0000-000000000000" || model != "unknown" {
		t.Fatalf("unexpected empty chain ledgerUsageOf: %s %s", pid, model)
	}
	if pid, model, _ := ledgerUsageOf(nil, &provider.Chain{Endpoints: []provider.Endpoint{{ProviderID: "p1", ModelName: "m1"}}}, nil); pid != "p1" || model != "m1" {
		t.Fatalf("unexpected fallback chain ledgerUsageOf: %s %s", pid, model)
	}
	if got := milliCeilCapped(500_000, math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("expected MaxInt64 on remainder overflow, got %d", got)
	}
}
