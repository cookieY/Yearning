package application

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"github.com/google/uuid"
)

var groupShardStubOnce sync.Once

type noopPGDriver struct{}

func (noopPGDriver) Open(string) (driver.Conn, error) { return noopPGConn{}, nil }

type noopPGConn struct{}

func (noopPGConn) Prepare(string) (driver.Stmt, error) { return noopPGStmt{}, nil }
func (noopPGConn) Close() error                        { return nil }
func (noopPGConn) Begin() (driver.Tx, error)           { return noopPGTx{}, nil }
func (noopPGConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (noopPGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(strings.ToLower(query), "from datasources") {
		return &datasourceTargetRows{}, nil
	}
	return noopPGRows{}, nil
}

type datasourceTargetRows struct {
	done bool
}

func (r *datasourceTargetRows) Columns() []string {
	return []string{"id", "engine", "compatibility_mode", "host", "port", "database_name", "identity_fp", "enabled"}
}
func (r *datasourceTargetRows) Close() error { return nil }
func (r *datasourceTargetRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = "ds-1"
	dest[1] = "mysql"
	dest[2] = "mysql"
	dest[3] = "db.example.com"
	dest[4] = int64(3306)
	dest[5] = "shop"
	dest[6] = "fp-1"
	dest[7] = true
	return nil
}

type noopPGTx struct{}

func (noopPGTx) Commit() error   { return nil }
func (noopPGTx) Rollback() error { return nil }

type noopPGStmt struct{}

func (noopPGStmt) Close() error  { return nil }
func (noopPGStmt) NumInput() int { return -1 }
func (noopPGStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (noopPGStmt) Query([]driver.Value) (driver.Rows, error) { return noopPGRows{}, nil }

type noopPGRows struct{}

func (noopPGRows) Columns() []string         { return nil }
func (noopPGRows) Close() error              { return nil }
func (noopPGRows) Next([]driver.Value) error { return io.EOF }

func newNoopGormDB(t *testing.T) *gorm.DB {
	t.Helper()
	groupShardStubOnce.Do(func() {
		sql.Register("noop_pg_unit_stub", noopPGDriver{})
	})
	sqlDB, err := sql.Open("noop_pg_unit_stub", "unit-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	gdb, err := gorm.Open(postgres.New(postgres.Config{
		Conn: sqlDB, PreferSimpleProtocol: true, WithoutReturning: true,
	}), &gorm.Config{DisableAutomaticPing: true, Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return gdb
}

func newTestFrozenStageSnapshot(t *testing.T, crypter *crypto.Crypter, runID string) *persistence.StageReviewSnapshotModel {
	t.Helper()
	target := frozenDatasourceTarget{
		SchemaVersion:        stageDatasourceTargetVersion,
		DatasourceID:         "ds-1",
		Engine:               "mysql",
		CompatibilityMode:    "mysql",
		Host:                 "db.example.com",
		Port:                 3306,
		DatabaseName:         "shop",
		ConfiguredIdentityFP: "fp-1",
		EngineFamily:         "mysql",
		ServerVersion:        "8.0.36",
		InstanceMarker:       "mysql:unit-ds-1",
		LowerCaseTableNames:  "0",
		ConfiguredEndpointID: "db.example.com:3306",
	}
	payload, err := withFrozenDatasourceTarget(map[string]any{"stage": 1}, target)
	if err != nil {
		t.Fatalf("withFrozenDatasourceTarget failed: %v", err)
	}
	env, err := sealStageReviewContext(crypter, runID, 1, payload)
	if err != nil {
		t.Fatalf("sealStageReviewContext failed: %v", err)
	}
	return &persistence.StageReviewSnapshotModel{
		ID:                          uuid.NewString(),
		DatasourceID:                "ds-1",
		StagePosition:               1,
		NormalizedContextCiphertext: env.Ciphertext,
		NormalizedContextNonce:      env.Nonce,
		NormalizedContextKeyID:      env.KeyID,
		NormalizedContextAlgorithm:  env.Algorithm,
	}
}

type shardingFactSource struct {
	tableMetaCalls      atomic.Int64
	indexCalls          atomic.Int64
	statsCalls          atomic.Int64
	explainCalls        atomic.Int64
	catalogCalls        atomic.Int64
	openCount           *atomic.Int64
	wideColCount        int
	catalogErr          error
	tableNames          []string
	blockAfterMetaCalls int64
}

func (f *shardingFactSource) DatasourceIdentity(context.Context) (map[string]any, error) {
	return map[string]any{"engine": "mysql", "metadata_complete": true}, nil
}
func (f *shardingFactSource) SchemaMetadata(_ context.Context, schema string) (map[string]any, error) {
	tables := []any{"orders", "items"}
	if len(f.tableNames) > 0 {
		tables = make([]any, len(f.tableNames))
		for i, n := range f.tableNames {
			tables[i] = n
		}
	}
	return map[string]any{"schema": schema, "table_count": len(tables), "tables": tables}, nil
}
func (f *shardingFactSource) TableMetadata(ctx context.Context, schema, table string) (map[string]any, error) {
	callNum := f.tableMetaCalls.Add(1)
	if f.blockAfterMetaCalls > 0 && callNum > f.blockAfterMetaCalls {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	colN := f.wideColCount
	if colN <= 0 {
		colN = 2
	}
	cols := make([]any, 0, colN)
	if colN == 2 {
		cols = append(cols,
			map[string]any{"column_name": "id", "ordinal": 1, "type_class": "integer"},
			map[string]any{"column_name": "amount", "ordinal": 2, "type_class": "integer"},
		)
	} else {
		for i := 1; i <= colN; i++ {
			cols = append(cols, map[string]any{
				"column_name": fmt.Sprintf("wide_business_attribute_column_%02d_payload_field", i),
				"ordinal":     i,
				"type_class":  "varchar",
			})
		}
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": "present",
		"column_count": len(cols), "returned_column_count": len(cols),
		"columns":           cols,
		"metadata_complete": true, "truncated": false, "estimate": false,
	}, nil
}
func (f *shardingFactSource) TableStatistics(_ context.Context, schema, table string) (map[string]any, error) {
	f.statsCalls.Add(1)
	colN := max(2, f.wideColCount)
	return map[string]any{
		"schema": schema, "table": table, "existence": "present",
		"column_count": colN, "estimated_rows": 50000, "estimate": true, "metadata_complete": true, "truncated": false,
	}, nil
}
func (f *shardingFactSource) IndexMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	f.indexCalls.Add(1)
	return map[string]any{
		"schema": schema, "table": table, "existence": "present",
		"indexes": []map[string]any{{"index_name": "PRIMARY"}}, "metadata_complete": true, "truncated": false,
	}, nil
}
func (f *shardingFactSource) SafeExplain(_ context.Context, schema, sqlStr string) (map[string]any, error) {
	f.explainCalls.Add(1)
	return map[string]any{
		"schema": schema, "statement": sqlStr, "access_method": "index_scan", "estimated_rows": 120,
		"metadata_complete": true, "truncated": false, "estimate": true,
	}, nil
}
func (f *shardingFactSource) PolicyCatalog(_ context.Context, schemas []string) (database.PolicyCatalog, error) {
	f.catalogCalls.Add(1)
	if f.catalogErr != nil {
		return database.PolicyCatalog{}, f.catalogErr
	}
	identifiers := make([]database.PolicyCatalogIdentifier, 0, len(schemas))
	for _, sc := range schemas {
		identifiers = append(identifiers, database.PolicyCatalogIdentifier{
			Kind: database.PolicyCatalogSchema, Schema: sc, Name: sc,
		})
	}
	return database.PolicyCatalog{Identifiers: identifiers, SchemaCount: len(schemas)}, nil
}

func TestStageEvidenceStorePrehydratesAllThreeFactsZeroQuotaAndCoalescesSafeExplain(t *testing.T) {
	crypter := newTestCrypterForBatchUnit(t)
	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens}

	runner := &AgentRunner{
		svc:      &Services{Crypter: crypter},
		registry: tool.NewRegistry(),
		deps: AgentDeps{
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		},
	}

	mapper := privacy.NewRunMapper()
	schemaTok, _ := mapper.Token(privacy.KindSchema, "shop")
	ordersTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	itemsTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "items")

	scope := newMetadataScope()
	scope.schemas[schemaTok] = true
	scope.objects[schemaTok] = map[string]bool{ordersTok: true, itemsTok: true}

	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}}
	snap := &persistence.StageReviewSnapshotModel{ID: "snap-1", DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}

	g1 := uuid.NewString()
	scope.groups[g1] = true

	store := newStageEvidenceStore(runner, "run-pre-1", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("prehydrate failed: %v", err)
	}
	if opens.Load() != 1 {
		t.Fatalf("expected single FactSource open during prehydrate, got %d", opens.Load())
	}
	if facts.tableMetaCalls.Load() != 2 || facts.indexCalls.Load() != 2 || facts.statsCalls.Load() != 2 {
		t.Fatalf("expected 2x each of schema/index/stats calls, got schema=%d index=%d stats=%d",
			facts.tableMetaCalls.Load(), facts.indexCalls.Load(), facts.statsCalls.Load())
	}
	if store.toolCallCount != 0 {
		t.Fatalf("prehydrate must not charge MaxToolCalls quota, got toolCallCount=%d", store.toolCallCount)
	}

	// Verify table-scoped evidence filtering isolates orders vs items.
	ordersEv, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{schemaTok, ordersTok}: true})
	itemsEv, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{schemaTok, itemsTok}: true})
	if len(ordersEv) != 3 || len(itemsEv) != 3 {
		t.Fatalf("expected 3 scoped evidence facts per table, got orders=%d items=%d", len(ordersEv), len(itemsEv))
	}

	// Concurrent safe_explain requests coalesce into 1 FactSource call and charge quota only once.
	ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
		if gid == g1 {
			return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
		}
		return "", false, nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			added, _, inc, err := store.executeToolRequests(ctx, []provider.ToolRequest{{
				ToolCallID: fmt.Sprintf("33333333-3333-4333-8333-3333333333%02d", idx),
				ToolName:   "safe_explain",
				Arguments:  map[string]any{"schema": schemaTok, "group_id": g1},
			}}, false)
			if err != nil || inc || len(added) != 1 {
				t.Errorf("concurrent safe_explain %d failed: added=%d inc=%v err=%v", idx, len(added), inc, err)
			}
		}(i)
	}
	wg.Wait()
	if facts.explainCalls.Load() != 1 || store.toolCallCount != 1 {
		t.Fatalf("expected 1 coalesced safe_explain call and quota=1, got calls=%d quota=%d",
			facts.explainCalls.Load(), store.toolCallCount)
	}
}

func TestSingleBatchPrehydrateSANvsDefaultIsolationAndQuota(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	runSingleCore := func(profile, modelName string, dialFn func(provider.Endpoint) (provider.Client, error)) (*AgentRunner, *stageOutcome, *shardingFactSource, string, error) {
		runID := uuid.NewString()
		g1 := uuid.NewString()
		g2 := uuid.NewString()
		var opens atomic.Int64
		facts := &shardingFactSource{openCount: &opens}
		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 2, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		binding := &stageSchemaBinding{
			defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
		}
		groups := []provider.AnonymizedGroup{
			{
				GroupID: g1, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE table_1 SET column_1 = ? WHERE column_2 = ?;",
				MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
				StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
				Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
			},
			{
				GroupID: g2, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE table_1 SET column_1 = ? WHERE column_2 = ?;",
				MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 2,
				StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 2, End: 2}},
				Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
			},
		}
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p1", Name: "ep", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: modelName, PrivacyContractHash: provider.PrivacyContractHashForProfile(profile),
			OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": profile, "context_window": float64(32768)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		run := &persistence.ReviewRunModel{ID: runID}
		inj := &injections{
			knowledgeScopeComplete: map[string]bool{snap.ID: true},
		}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
			if gid == g2 {
				return "UPDATE shop.orders SET amount = 3 WHERE id = 2;", true, nil
			}
			return "UPDATE shop.orders SET amount = 2 WHERE id = 1;", true, nil
		})
		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, run, snap, chain, inj, BudgetSettings{Currency: "USD"}, mapper,
			map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		return runner, captured, facts, outcome, rerr
	}

	// 1. SAN end-to-end single-batch: reviewStageCore prehydrates BEFORE Turn 1 & budget check, injects 3 facts into Turn 1, redundant schema_metadata uses cache with 0 quota, and 2 safe_explain calls fit inside MaxToolCalls=2.
	t.Run("san reviewStageCore prehydrates turn1 and preserves MaxToolCalls", func(t *testing.T) {
		var turn atomic.Int64
		_, out, facts, outcome, err := runSingleCore(promptprofile.ProfileSAN, "san-4b", func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				idx := turn.Add(1)
				if idx == 1 {
					if len(req.NormalizedEvidence) != 3 {
						return nil, 500, fmt.Errorf("expected 3 prehydrated facts on SAN Turn 1, got %d", len(req.NormalizedEvidence))
					}
					raw, _ := json.Marshal(map[string]any{
						"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete", "summary": "dup check", "findings": []any{},
						"tool_requests": []map[string]any{{
							"tool_call_id": "11111111-1111-4111-8111-111111111111",
							"tool_name":    "schema_metadata",
							"arguments":    map[string]any{"schema": "shop", "table": "orders"},
						}},
					})
					return raw, 200, nil
				}
				if idx == 2 {
					g1 := req.AnonymizedStatementGroups[0].GroupID
					g2 := req.AnonymizedStatementGroups[1].GroupID
					raw, _ := json.Marshal(map[string]any{
						"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete", "summary": "explain", "findings": []any{},
						"tool_requests": []map[string]any{
							{"tool_call_id": "22222222-2222-4222-8222-222222222221", "tool_name": "safe_explain", "arguments": map[string]any{"schema": "shop", "group_id": g1}},
							{"tool_call_id": "22222222-2222-4222-8222-222222222222", "tool_name": "safe_explain", "arguments": map[string]any{"schema": "shop", "group_id": g2}},
						},
					})
					return raw, 200, nil
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete", "summary": "done", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		})
		if err != nil || outcome != "complete" || out == nil || out.evidenceIncomplete {
			t.Fatalf("expected clean complete SAN review, outcome=%q incomplete=%v err=%v", outcome, out != nil && out.evidenceIncomplete, err)
		}
		if facts.openCount.Load() != 2 {
			// 1 open for upfront prehydrate + 1 open for Turn-2 safe_explain batch (zero redundant prehydrate!)
			t.Fatalf("expected 2 FactSource opens (1 prehydrate + 1 safe_explain), got %d", facts.openCount.Load())
		}
		if facts.tableMetaCalls.Load() != 1 || facts.indexCalls.Load() != 1 || facts.statsCalls.Load() != 1 {
			t.Fatalf("expected redundant schema_metadata NOT to hit FactSource, got table=%d idx=%d stats=%d",
				facts.tableMetaCalls.Load(), facts.indexCalls.Load(), facts.statsCalls.Load())
		}
		if facts.explainCalls.Load() != 2 {
			t.Fatalf("expected 2 safe_explain calls using preserved MaxToolCalls=2, got %d", facts.explainCalls.Load())
		}
	})

	// 2. Non-SAN default endpoint: Turn-1 must start with NormalizedEvidence=[] and 0 prehydrate DB calls.
	t.Run("default reviewStageCore skips single batch prehydrate", func(t *testing.T) {
		_, _, facts, outcome, err := runSingleCore(promptprofile.ProfileDefault, "gpt-4o-mini", func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				if len(req.NormalizedEvidence) != 0 {
					return nil, 500, fmt.Errorf("default Turn 1 must start with NormalizedEvidence=[], got %d", len(req.NormalizedEvidence))
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete", "summary": "ok", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		})
		// Object scope unobserved because default endpoint made no tool calls (expected).
		if err != nil {
			t.Fatalf("unexpected error in default reviewStageCore: %v", err)
		}
		if outcome != "partial" {
			t.Fatalf("expected outcome=partial, got %q", outcome)
		}
		if facts.openCount.Load() != 0 {
			t.Fatalf("default single-batch must open FactSource 0 times without tool requests, got %d", facts.openCount.Load())
		}
	})
}

func TestReviewStageCoreSANGroupShardingWithSkillsAndContextWindow(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	runID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)

	const numGroups = 12
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tableToks := make([]string, numGroups)
	tableNames := make([]string, numGroups)
	groups := make([]provider.AnonymizedGroup, numGroups)
	sqlByGroup := make(map[string]string, numGroups)
	tableNameByTok := make(map[string]string, numGroups)

	// Each group has ~1.5KB SQL (~450-550 conservative tokens). All 12 together (~6,000 base tokens)
	// exceed 0.55 * 8192 = 4505 and leave < 0 headroom when combined with 4 skills,
	// whereas sharding splits into non-degenerate chunks (~3..6 groups/shard) without 2007 error.
	longPred := strings.Repeat(" AND audit_status_code = 'ACTIVE_PROD_VERIFY_TAG' ", 24)
	for i := 0; i < numGroups; i++ {
		tName := fmt.Sprintf("orders_shard_%02d", i)
		tableNames[i] = tName
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", tName)
		tableToks[i] = tbTok
		tableNameByTok[tbTok] = tName
		gid := uuid.NewString()
		sqlByGroup[gid] = fmt.Sprintf("UPDATE shop.%s SET amount = amount + 1 WHERE id = %d%s;", tName, i+1, longPred)
		groups[i] = provider.AnonymizedGroup{
			GroupID:                     gid,
			RepresentativeShape:         "UPDATE",
			RepresentativeAnonymizedSQL: fmt.Sprintf("UPDATE %s SET col_1 = col_1 + 1 WHERE col_2 = ?;", tbTok),
			MetadataContextComplete:     true,
			StatementCount:              1,
			StatementOrdinal:            int32(i + 1),
			StatementOrdinalRanges:      []provider.StatementOrdinalRange{{Start: int32(i + 1), End: int32(i + 1)}},
			Objects: []provider.AnonymizedObjectReference{{
				Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok,
			}},
		}
	}

	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens, tableNames: tableNames}

	var mu sync.Mutex
	var shardGroupCounts []int
	dialFn := func(ep provider.Endpoint) (provider.Client, error) {
		return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
			mu.Lock()
			shardGroupCounts = append(shardGroupCounts, len(req.AnonymizedStatementGroups))
			mu.Unlock()
			// Verify shard-scoped evidence matches only the tables in this shard's groups.
			wantTables := map[string]bool{}
			for _, g := range req.AnonymizedStatementGroups {
				for _, obj := range g.Objects {
					if phys, ok := tableNameByTok[obj.Token]; ok {
						wantTables[phys] = true
					} else {
						wantTables[obj.Token] = true
						if _, after, hasDot := strings.Cut(obj.Token, "."); hasDot {
							wantTables[after] = true
						}
					}
				}
			}
			for _, ev := range req.NormalizedEvidence {
				if tbl, ok := ev.Fact["table"].(string); ok {
					if !wantTables[tbl] {
						return nil, 500, fmt.Errorf("shard leaked evidence for foreign table %q (expected subset of %v)", tbl, wantTables)
					}
				}
			}
			raw, _ := json.Marshal(map[string]any{
				"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
				"summary": "Shard reviewed.", "findings": []any{}, "tool_requests": []any{},
			})
			return raw, 200, nil
		}), nil
	}

	svc := &Services{DB: db, Crypter: crypter}
	runner := NewAgentRunner(svc, AgentDeps{
		Dial: dialFn,
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			opens.Add(1)
			return facts, func() {}, nil
		},
	})
	chain, err := provider.NewChain([]provider.Endpoint{{
		ProviderID: "p-san", Name: "san-local", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
		ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
		APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(8192)},
	}}, dialFn)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}

	skills := makeSyntheticSkills(4, 2)
	inj := &injections{
		SkillsByStage:          map[string][]agent.SkillInjection{snap.ID: skills},
		knowledgeScopeComplete: map[string]bool{snap.ID: true},
	}
	binding := &stageSchemaBinding{
		defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
	}
	ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
		s, ok := sqlByGroup[gid]
		return s, ok, nil
	})

	var outSummary map[string]any
	outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
		func(_ context.Context, out *stageOutcome) error {
			outSummary = out.summary
			return nil
		})
	if rerr != nil {
		t.Fatalf("SAN reviewStageCore sharding with skills failed (must not hit 2007 overflow): %v", rerr)
	}
	if outcome != "complete" {
		t.Fatalf("expected complete outcome, got %q", outcome)
	}
	shardsCount, _ := outSummary["group_shards"].(int)
	if shardsCount <= 1 || shardsCount >= numGroups {
		t.Fatalf("expected non-degenerate SAN sharding (1 < group_shards < %d), got %d (per-call counts=%v)",
			numGroups, shardsCount, shardGroupCounts)
	}
	for _, cnt := range shardGroupCounts {
		if cnt <= 1 || cnt >= numGroups {
			t.Fatalf("shard degraded to single-group or stayed unsharded: cnt=%d all=%v", cnt, shardGroupCounts)
		}
	}
	if facts.tableMetaCalls.Load() != numGroups || facts.indexCalls.Load() != numGroups || facts.statsCalls.Load() != numGroups {
		t.Fatalf("expected exact 1x prehydrate per table (%d), got table=%d idx=%d stats=%d",
			numGroups, facts.tableMetaCalls.Load(), facts.indexCalls.Load(), facts.statsCalls.Load())
	}
}

func TestReviewStageCoreSANPrehydrateDrivesShardingBeforeBudgetPlan(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	runID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)

	// 6 groups touching 6 wide tables (40 columns each in TableMetadata):
	// Raw SQL alone (~120 tokens) is far below 0.55*4096 (2252), while prehydrated
	// metadata for all 6 wide tables pushes baseTokens > 2252 and must trigger sharding!
	const numGroups = 6
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tableNames := make([]string, numGroups)
	groups := make([]provider.AnonymizedGroup, numGroups)
	sqlByGroup := make(map[string]string, numGroups)
	for i := 0; i < numGroups; i++ {
		tName := fmt.Sprintf("wide_tbl_%02d", i)
		tableNames[i] = tName
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", tName)
		gid := uuid.NewString()
		sqlByGroup[gid] = fmt.Sprintf("UPDATE shop.%s SET c = 1 WHERE id = 1;", tName)
		groups[i] = provider.AnonymizedGroup{
			GroupID: gid, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
			MetadataContextComplete: true, StatementCount: 1,
			StatementOrdinal:       int32(i + 1),
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: int32(i + 1), End: int32(i + 1)}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}
	}

	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens, wideColCount: 40, tableNames: tableNames}
	dialFn := func(ep provider.Endpoint) (provider.Client, error) {
		return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
			raw, _ := json.Marshal(map[string]any{
				"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
				"summary": "ok", "findings": []any{}, "tool_requests": []any{},
			})
			return raw, 200, nil
		}), nil
	}

	svc := &Services{DB: db, Crypter: crypter}
	runner := NewAgentRunner(svc, AgentDeps{
		Dial: dialFn,
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			opens.Add(1)
			return facts, func() {}, nil
		},
	})
	chain, err := provider.NewChain([]provider.Endpoint{{
		ProviderID: "p-san", Name: "san-local", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
		ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
		APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(4096)},
	}}, dialFn)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}

	binding := &stageSchemaBinding{
		defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
	}
	inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
	ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
		return sqlByGroup[gid], true, nil
	})
	var outSummary map[string]any
	outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
		func(_ context.Context, out *stageOutcome) error {
			outSummary = out.summary
			return nil
		})
	if rerr != nil || outcome != "complete" {
		t.Fatalf("expected wide-table SAN sharding to succeed cleanly, outcome=%q err=%v", outcome, rerr)
	}
	if shards, _ := outSummary["group_shards"].(int); shards <= 1 {
		t.Fatalf("expected prehydrated wide-table evidence to trigger sharding (group_shards > 1), got %v", outSummary["group_shards"])
	}
	if facts.tableMetaCalls.Load() != numGroups || opens.Load() != 1 {
		t.Fatalf("expected single upfront prehydrate (opens=1, meta=%d), got opens=%d meta=%d", numGroups, opens.Load(), facts.tableMetaCalls.Load())
	}
}

func TestReviewStageCoreBlockingSchemaAndDerivedSchemaBeforeSharding(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	make28Groups := func(mapper *privacy.RunMapper, schemaName string) []provider.AnonymizedGroup {
		scTok, _ := mapper.Token(privacy.KindSchema, schemaName)
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, schemaName, "orders")
		out := make([]provider.AnonymizedGroup, 28)
		for i := range out {
			out[i] = provider.AnonymizedGroup{
				GroupID:                     uuid.NewString(),
				RepresentativeShape:         "UPDATE",
				RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
				MetadataContextComplete:     true,
				StatementCount:              1,
				StatementOrdinal:            int32(i + 1),
				StatementOrdinalRanges:      []provider.StatementOrdinalRange{{Start: int32(i + 1), End: int32(i + 1)}},
				Objects: []provider.AnonymizedObjectReference{{
					Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok,
				}},
			}
		}
		return out
	}

	t.Run("28 groups without policies fails closed on sql_schema_out_of_scope before FactSource or provider", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		mapper := privacy.NewRunMapper()
		groups := make28Groups(mapper, "forbidden_schema")
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				modelCalls.Add(1)
				return nil, 500, errors.New("provider must not be called")
			}), nil
		}
		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, _ := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN},
		}}, dialFn)
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}

		_, err := runner.reviewStageCore(context.Background(), db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(context.Context, *stageOutcome) error { return nil })
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeReviewCoverageIncomp || de.Name != "sql_schema_out_of_scope" {
			t.Fatalf("expected 2007/sql_schema_out_of_scope, got %+v", err)
		}
		if opens.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatalf("SEC-0041 violated: FactSource or provider reached on blocked schema (opens=%d modelCalls=%d)", opens.Load(), modelCalls.Load())
		}
	})

	t.Run("28 groups without policies fails closed on verifySQLDerivedSchemas before prehydrate or sharding", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		mapper := privacy.NewRunMapper()
		groups := make28Groups(mapper, "shop")
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens, catalogErr: errors.New("derived schema missing")}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				modelCalls.Add(1)
				return nil, 500, errors.New("provider must not be called")
			}), nil
		}
		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, _ := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN},
		}}, dialFn)
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, hasSQLDerivedSchemas: true}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}

		_, err := runner.reviewStageCore(context.Background(), db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(context.Context, *stageOutcome) error { return nil })
		if err == nil {
			t.Fatal("expected verifySQLDerivedSchemas failure before prehydrate/sharding")
		}
		if facts.catalogCalls.Load() != 1 || facts.tableMetaCalls.Load() != 0 || modelCalls.Load() != 0 {
			t.Fatalf("expected catalog failure BEFORE prehydrate/sharding (catalog=1, meta=0, model=0), got catalog=%d meta=%d model=%d",
				facts.catalogCalls.Load(), facts.tableMetaCalls.Load(), modelCalls.Load())
		}
	})

	t.Run("single-group default stage without context_window preserves SEC-0041 2012 tool booking on sql_schema_out_of_scope", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		mapper := privacy.NewRunMapper()
		groups := make28Groups(mapper, "forbidden_schema")[:1]
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				turn := modelCalls.Add(1)
				var tools []map[string]any
				if turn == 1 {
					tools = []map[string]any{{
						"tool_call_id": "9f0b1e2c-0000-4000-8000-000000000999",
						"tool_name":    "schema_metadata",
						"arguments": map[string]any{
							"schema": req.AnonymizedStatementGroups[0].Objects[0].SchemaToken,
							"table":  req.AnonymizedStatementGroups[0].Objects[0].Token,
						},
					}}
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "Review complete.", "findings": []any{}, "tool_requests": tools,
				})
				return raw, 200, nil
			}), nil
		}
		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, _ := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-def", Name: "def", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
		}}, dialFn)
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}

		var captured *stageOutcome
		outcome, err := runner.reviewStageCore(context.Background(), db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error { captured = out; return nil })
		if err != nil {
			t.Fatalf("expected partial outcome with booked 2012 tool call, got error: %v", err)
		}
		if outcome != "partial" || captured == nil || len(captured.toolCalls) != 1 || captured.toolCalls[0].ErrorCode == nil || *captured.toolCalls[0].ErrorCode != 2012 {
			t.Fatalf("expected partial with 1 failed 2012 tool call, got outcome=%q captured=%+v", outcome, captured)
		}
		if opens.Load() != 0 {
			t.Fatalf("expected zero FactSource opens, got %d", opens.Load())
		}
	})
}

func TestGroupShardingPlanAndExecution(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	// 1. 45 groups -> [20, 20, 5] shards cleanly without losing ordering or coverage.
	groups45 := make([]provider.AnonymizedGroup, 45)
	for i := range groups45 {
		groups45[i] = provider.AnonymizedGroup{GroupID: fmt.Sprintf("g-%02d", i)}
	}
	shards45, err := planGroupShards(context.Background(), groups45, 0, nil)
	if err != nil {
		t.Fatalf("planGroupShards 45 failed: %v", err)
	}
	if len(shards45) != 3 || len(shards45[0].groups) != 20 || len(shards45[1].groups) != 20 || len(shards45[2].groups) != 5 {
		t.Fatalf("unexpected 45-group shards: %+v", shards45)
	}

	// 2. 10 groups exceeding 0.55 * context_window -> recursive bisection keeps each shard <= 55% window.
	groups10 := make([]provider.AnonymizedGroup, 10)
	for i := range groups10 {
		groups10[i] = provider.AnonymizedGroup{
			GroupID:                     fmt.Sprintf("big-%02d", i),
			RepresentativeAnonymizedSQL: strings.Repeat("SELECT col_x FROM shop.orders WHERE id = 1; ", 30),
		}
	}
	if !shouldShardGroups(groups10, 4096, 2500) {
		t.Fatal("expected shouldShardGroups=true when baseTokens (2500) > 0.55 * 4096 (2252)")
	}
	shards10, err := planGroupShards(context.Background(), groups10, 4096, func(_ context.Context, _, _ int, sub []provider.AnonymizedGroup) (int, error) {
		return len(sub) * 600, nil
	})
	if err != nil {
		t.Fatalf("planGroupShards 10 token-budget split failed: %v", err)
	}
	if len(shards10) < 4 {
		t.Fatalf("expected bisected shards (len*600 <= 2252 -> <= 3 groups/shard), got %d shards", len(shards10))
	}
	covered := 0
	for _, sh := range shards10 {
		covered += len(sh.groups)
		if len(sh.groups)*600 > 2252 && len(sh.groups) > 1 {
			t.Fatalf("shard exceeded 0.55*contextWindow cap: len=%d", len(sh.groups))
		}
	}
	if covered != 10 {
		t.Fatalf("expected all 10 groups preserved, got %d", covered)
	}

	// 3. End-to-end concurrent executeStageWorkItems: scoped evidence isolation + factByHash dedup + fail-closed partial merge.
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens}
	var calls atomic.Int64

	dialFn := func(ep provider.Endpoint) (provider.Client, error) {
		return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
			calls.Add(1)
			gid := req.AnonymizedStatementGroups[0].GroupID
			evID := req.NormalizedEvidence[0].EvidenceID
			outcome := "complete"
			sev := "low"
			if strings.Contains(req.ReviewRunID, "partial") && len(req.AnonymizedStatementGroups) == 1 {
				outcome = "partial"
				sev = "high"
			}
			raw, _ := json.Marshal(map[string]any{
				"schema_version": 1,
				"review_run_id":  req.ReviewRunID,
				"outcome":        outcome,
				"summary":        "Shard done " + gid,
				"findings": []map[string]any{{
					"finding_key":           "obs.shard-overlap",
					"category":              "performance",
					"severity":              sev,
					"title":                 "Title " + sev,
					"message":               "msg",
					"suggestion":            "sug",
					"fingerprint_group_ids": []string{gid},
					"evidence_ids":          []string{evID},
					"fact_basis":            "evidence",
				}},
				"tool_requests": []any{},
			})
			return raw, 200, nil
		}), nil
	}

	svc := &Services{DB: db, Crypter: crypter}
	runner := NewAgentRunner(svc, AgentDeps{
		Dial: dialFn,
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			opens.Add(1)
			return facts, func() {}, nil
		},
	})

	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	t1Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	t2Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "items")
	scope := newMetadataScope()
	scope.schemas[scTok] = true
	scope.objects[scTok] = map[string]bool{t1Tok: true, t2Tok: true}
	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}}

	snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql", ServerVersion: "8.0.36"}
	store := newStageEvidenceStore(runner, "run-shard-partial", snap, target, binding, mapper, scope, runner.runtimeBudgetOf())
	if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("prehydrate failed: %v", err)
	}
	if opens.Load() != 1 || facts.tableMetaCalls.Load() != 2 {
		t.Fatalf("expected 1 DB open and 2 TableMetadata calls across shared prehydrate, got opens=%d meta=%d", opens.Load(), facts.tableMetaCalls.Load())
	}

	gShared := uuid.NewString()
	shard1Groups := []provider.AnonymizedGroup{
		{GroupID: gShared, Objects: []provider.AnonymizedObjectReference{{Token: t1Tok, Kind: "table", SchemaToken: scTok}}},
		{GroupID: uuid.NewString(), Objects: []provider.AnonymizedObjectReference{{Token: t1Tok, Kind: "table", SchemaToken: scTok}}},
	}
	shard2Groups := []provider.AnonymizedGroup{
		{GroupID: gShared, Objects: []provider.AnonymizedObjectReference{{Token: t1Tok, Kind: "table", SchemaToken: scTok}}},
	}

	ev1, sanEv1 := store.evidenceSnapshotForTables(shardScopedTableKeys(shard1Groups, nil, scope))
	ev2, sanEv2 := store.evidenceSnapshotForTables(shardScopedTableKeys(shard2Groups, nil, scope))
	if len(ev1) != 3 || len(ev2) != 3 {
		t.Fatalf("expected strictly table_1 scoped evidence (3 facts) without table_2 leakage, got ev1=%d ev2=%d", len(ev1), len(ev2))
	}

	chain, _ := provider.NewChain([]provider.Endpoint{{
		ProviderID: "p1", Name: "ep", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
		ModelName: "gpt-4o-mini", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "k",
	}}, dialFn)

	results, err := runner.executeStageWorkItems(context.Background(), stageBatchExecInput{
		db: db, run: &persistence.ReviewRunModel{ID: "run-shard-partial"}, snap: snap, chain: chain, target: target,
		groups: append(shard1Groups, shard2Groups...), objectScope: scope, runMapper: mapper, binding: binding,
		outputLocale: "en-US", rb: runner.runtimeBudgetOf(), deadline: time.Now().Add(20 * time.Second), store: store,
	}, []stageWorkItem{
		{groups: shard1Groups, initialEvidence: ev1, initialSANEvidence: sanEv1, hasScopedEvidence: true, batch: ruleBatch{}},
		{groups: shard2Groups, initialEvidence: ev2, initialSANEvidence: sanEv2, hasScopedEvidence: true, batch: ruleBatch{}},
	})
	if err != nil {
		t.Fatalf("executeStageWorkItems failed: %v", err)
	}
	out := &stageOutcome{}
	resp, _ := mergeStageBatchResults("run-shard-partial", out, results)
	if out.outcome != "partial" || resp.Outcome != "partial" {
		t.Fatalf("expected fail-closed partial outcome when shard 2 is partial, got out=%q resp=%q", out.outcome, resp.Outcome)
	}
	if len(resp.Findings) != 1 || resp.Findings[0].Severity != "high" {
		t.Fatalf("expected merged gShared finding with highest severity=high, got %+v", resp.Findings)
	}
}

func TestMixedChainDefaultPrimarySkipsPrehydrateBeforeTurn1(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	runID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)

	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens}
	var primaryCalls, sanCalls atomic.Int64

	dialFn := func(ep provider.Endpoint) (provider.Client, error) {
		return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
			if endpointIsSAN(ep) {
				sanCalls.Add(1)
				return nil, 500, errors.New("secondary SAN endpoint must not be called when primary default succeeds")
			}
			primaryCalls.Add(1)
			if opens.Load() != 0 {
				return nil, 500, fmt.Errorf("expected 0 FactSource opens before Turn 1 on default-primary chain, got %d", opens.Load())
			}
			if len(req.NormalizedEvidence) != 0 {
				return nil, 500, fmt.Errorf("expected NormalizedEvidence=[] on default-primary Turn 1, got %d", len(req.NormalizedEvidence))
			}
			raw, _ := json.Marshal(map[string]any{
				"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
				"summary": "Primary default succeeded.", "findings": []any{}, "tool_requests": []any{},
			})
			return raw, 200, nil
		}), nil
	}

	runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
		Dial: dialFn,
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			opens.Add(1)
			return facts, func() {}, nil
		},
	})

	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	gid := uuid.NewString()
	groups := []provider.AnonymizedGroup{{
		GroupID: gid, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
		MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
		StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
		Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
	}}
	chain, err := provider.NewChain([]provider.Endpoint{
		{
			ProviderID: "p1-default", Name: "default-primary", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o-mini", SelectionPriority: 1, PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk-1", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileDefault, "context_window": float64(32768)},
		},
		{
			ProviderID: "p2-san", Name: "san-fallback", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8001/v1",
			ModelName: "san-4b", SelectionPriority: 2, PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk-2", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(16384)},
		},
	}, dialFn)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}
	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
	inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
	ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
		return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
	})

	outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
		func(context.Context, *stageOutcome) error { return nil })
	if rerr != nil {
		t.Fatalf("unexpected error on mixed default-primary chain: %v", rerr)
	}
	if outcome != "partial" {
		t.Fatalf("expected partial outcome (default made no tool calls), got %q", outcome)
	}
	if opens.Load() != 0 || primaryCalls.Load() != 1 || sanCalls.Load() != 0 {
		t.Fatalf("expected 0 DB opens, 1 primary call, 0 SAN calls; got opens=%d primary=%d san=%d", opens.Load(), primaryCalls.Load(), sanCalls.Load())
	}
}

func TestRepeatedCachedToolRequestsBreakSpinLoop(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	t.Run("single-batch SAN stops after 2 guided retries on repeated prehydrated schema_metadata", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens}

		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				seq := modelCalls.Add(1)
				hasHint := strings.Contains(req.SystemPrompt, "flag: retry_no_tools")
				if seq == 1 && hasHint {
					t.Errorf("turn 1 must not include retry_no_tools hint")
				}
				if seq >= 2 && !hasHint {
					t.Errorf("retry turn %d must include retry_no_tools hint", seq)
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "repeating cached tool request", "findings": []any{},
					"tool_requests": []map[string]any{{
						"tool_call_id": fmt.Sprintf("44444444-4444-4444-8444-4444444444%02d", seq),
						"tool_name":    "schema_metadata",
						"arguments":    map[string]any{"schema": "shop", "table": "orders"},
					}},
				})
				return raw, 200, nil
			}), nil
		}

		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})

		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		gid := uuid.NewString()
		groups := []provider.AnonymizedGroup{{
			GroupID: gid, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
			MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}}
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(32768)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
			return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
		})

		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("unexpected error: %v", rerr)
		}
		if outcome != "partial" || captured == nil || !captured.evidenceIncomplete {
			t.Fatalf("expected partial/incomplete outcome on repeated no-op spin loop, got outcome=%q incomplete=%v", outcome, captured != nil && captured.evidenceIncomplete)
		}
		if modelCalls.Load() != 3 {
			t.Fatalf("expected spin-loop guard to stop at modelCalls=3 (< MaxModelTurns=6), got %d", modelCalls.Load())
		}
		if opens.Load() != 1 {
			t.Fatalf("expected FactSource opens=1 (prehydrate only), got %d", opens.Load())
		}
	})

	t.Run("single-batch SAN recovers when retry_no_tools stops duplicate tool call on turn 2", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens}

		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				seq := modelCalls.Add(1)
				if seq == 1 {
					raw, _ := json.Marshal(map[string]any{
						"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
						"summary": "first turn cached tool", "findings": []any{},
						"tool_requests": []map[string]any{{
							"tool_call_id": "44444444-4444-4444-8444-444444444401",
							"tool_name":    "schema_metadata",
							"arguments":    map[string]any{"schema": "shop", "table": "orders"},
						}},
					})
					return raw, 200, nil
				}
				if !strings.Contains(req.SystemPrompt, "flag: retry_no_tools") {
					t.Errorf("turn 2 expected flag: retry_no_tools in prompt")
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "clean after retry_no_tools", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}

		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		groups := []provider.AnonymizedGroup{{
			GroupID: uuid.NewString(), RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
			MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}}
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(32768)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
			return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
		})
		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("unexpected error: %v", rerr)
		}
		if outcome != "complete" || captured == nil || captured.evidenceIncomplete || modelCalls.Load() != 2 || opens.Load() != 1 {
			t.Fatalf("expected complete recovery with modelCalls=2 opens=1, got outcome=%q inc=%v calls=%d opens=%d",
				outcome, captured != nil && captured.evidenceIncomplete, modelCalls.Load(), opens.Load())
		}
	})

	t.Run("work-item executeSingleWorkItem stops after 2 guided retries on repeated cached tool turn", func(t *testing.T) {
		var opens, modelCalls atomic.Int64
		facts := &shardingFactSource{openCount: &opens}
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")

		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				seq := modelCalls.Add(1)
				hasHint := strings.Contains(req.SystemPrompt, "Do not emit duplicate tool_requests")
				if seq == 1 && hasHint {
					t.Errorf("turn 1 must not include duplicate-tool hint")
				}
				if seq >= 2 && !hasHint {
					t.Errorf("retry turn %d must include duplicate-tool hint", seq)
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "work item spin", "findings": []any{},
					"tool_requests": []map[string]any{{
						"tool_call_id": fmt.Sprintf("55555555-5555-4555-8555-5555555555%02d", seq),
						"tool_name":    "schema_metadata",
						"arguments":    map[string]any{"schema": scTok, "table": tbTok},
					}},
				})
				return raw, 200, nil
			}), nil
		}

		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})
		scope := newMetadataScope()
		scope.schemas[scTok] = true
		scope.objects[scTok] = map[string]bool{tbTok: true}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}}
		snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
		target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql", ServerVersion: "8.0.36"}
		rb := runner.runtimeBudgetOf()
		store := newStageEvidenceStore(runner, "run-workitem-spin", snap, target, binding, mapper, scope, rb)
		if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
			t.Fatalf("prehydrate failed: %v", err)
		}
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p1", Name: "ep", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o-mini", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "k",
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		groups := []provider.AnonymizedGroup{{
			GroupID: uuid.NewString(), Objects: []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", SchemaToken: scTok}},
		}}
		var seq atomic.Int64
		res := runner.executeSingleWorkItem(context.Background(), stageBatchExecInput{
			db: db, run: &persistence.ReviewRunModel{ID: "run-workitem-spin"}, snap: snap, chain: chain, target: target,
			groups: groups, objectScope: scope, runMapper: mapper, binding: binding, outputLocale: "en-US",
			rb: rb, deadline: time.Now().Add(20 * time.Second), store: store,
		}, stageWorkItem{}, &seq)
		if res.err != nil {
			t.Fatalf("unexpected work item error: %v", res.err)
		}
		if res.outcome != "partial" || !res.evidenceIncomplete || modelCalls.Load() != 3 || opens.Load() != 1 {
			t.Fatalf("expected partial/incomplete with modelCalls=3 and opens=1, got outcome=%q inc=%v calls=%d opens=%d",
				res.outcome, res.evidenceIncomplete, modelCalls.Load(), opens.Load())
		}
	})
}

func TestPrehydrateDeadlineGracefulStopAndTableCeiling(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	t.Run("expired and tight stage deadline stops prehydrate gracefully as partial", func(t *testing.T) {
		var expiredOpens atomic.Int64
		expiredFacts := &shardingFactSource{openCount: &expiredOpens}
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		t1Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		t2Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "items")
		scope := newMetadataScope()
		scope.schemas[scTok] = true
		scope.objects[scTok] = map[string]bool{t1Tok: true, t2Tok: true}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
		target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}

		runnerExpired := &AgentRunner{
			svc:      &Services{Crypter: crypter},
			registry: tool.NewRegistry(),
			deps: AgentDeps{
				FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
					expiredOpens.Add(1)
					return expiredFacts, func() {}, nil
				},
			},
		}
		storeExpired := newStageEvidenceStore(runnerExpired, "run-expired", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
		if err := storeExpired.prehydrate(context.Background(), time.Now().Add(-time.Millisecond)); err != nil {
			t.Fatalf("expected nil error on expired prehydrate deadline, got %v", err)
		}
		if expiredOpens.Load() != 0 || !storeExpired.evidenceIncomplete || storeExpired.incompleteReason != "prehydrate_deadline_exceeded" {
			t.Fatalf("expected 0 opens and prehydrate_deadline_exceeded, got opens=%d inc=%v reason=%q",
				expiredOpens.Load(), storeExpired.evidenceIncomplete, storeExpired.incompleteReason)
		}

		// End-to-end reviewStageCore with 1s stage deadline expiring mid-prehydrate.
		runID := uuid.NewString()
		stageSnap := newTestFrozenStageSnapshot(t, crypter, runID)
		var midOpens atomic.Int64
		midFacts := &shardingFactSource{openCount: &midOpens, blockAfterMetaCalls: 1}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "done", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}
		runnerMid := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				midOpens.Add(1)
				return midFacts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 4, MaxModelCalls: 4, MaxToolCalls: 4, MaxDurationSec: 1, PerModelTimeout: 5, PerToolTimeout: 5,
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		g1, g2 := uuid.NewString(), uuid.NewString()
		groups := []provider.AnonymizedGroup{
			{
				GroupID: g1, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + t1Tok + " SET col_1 = ?;",
				MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
				StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
				Objects:                []provider.AnonymizedObjectReference{{Token: t1Tok, Kind: "table", Relation: "target", SchemaToken: scTok}},
			},
			{
				GroupID: g2, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + t2Tok + " SET col_1 = ?;",
				MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 2,
				StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 2, End: 2}},
				Objects:                []provider.AnonymizedObjectReference{{Token: t2Tok, Kind: "table", Relation: "target", SchemaToken: scTok}},
			},
		}
		inj := &injections{knowledgeScopeComplete: map[string]bool{stageSnap.ID: true}}
		var captured *stageOutcome
		outcome, rerr := runnerMid.reviewStageCore(context.Background(), db, &persistence.ReviewRunModel{ID: runID}, stageSnap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("expected graceful partial stage when prehydrate hits stage deadline, got err=%v", rerr)
		}
		if outcome != "partial" || captured == nil || !captured.evidenceIncomplete || captured.incompleteReason != "prehydrate_deadline_exceeded" {
			t.Fatalf("expected outcome=partial incomplete=true reason=prehydrate_deadline_exceeded, got outcome=%q inc=%v reason=%q",
				outcome, captured != nil && captured.evidenceIncomplete, func() string {
					if captured == nil {
						return ""
					}
					return captured.incompleteReason
				}())
		}
	})

	t.Run("more than maxPrehydrateTables caps upfront DB calls and prioritizes schema_metadata", func(t *testing.T) {
		const totalTables = 40
		var opens atomic.Int64
		tableNames := make([]string, totalTables)
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		scope := newMetadataScope()
		scope.schemas[scTok] = true
		scope.objects[scTok] = make(map[string]bool, totalTables)
		for i := 0; i < totalTables; i++ {
			tName := fmt.Sprintf("tbl_%03d", i)
			tableNames[i] = tName
			tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", tName)
			scope.objects[scTok][tbTok] = true
		}

		facts := &shardingFactSource{openCount: &opens, tableNames: tableNames}
		runner := &AgentRunner{
			svc:      &Services{Crypter: crypter},
			registry: tool.NewRegistry(),
			deps: AgentDeps{
				FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
					opens.Add(1)
					return facts, func() {}, nil
				},
			},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}}
		snap := &persistence.StageReviewSnapshotModel{ID: "snap-cap", DatasourceID: "ds-1", StagePosition: 1}
		target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}
		store := newStageEvidenceStore(runner, "run-cap", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
		if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
			t.Fatalf("prehydrate failed: %v", err)
		}
		metaCalls := facts.tableMetaCalls.Load()
		idxCalls := facts.indexCalls.Load()
		stCalls := facts.statsCalls.Load()
		totalCalls := metaCalls + idxCalls + stCalls
		if totalCalls != maxPrehydrateCalls {
			t.Fatalf("expected total prehydrate calls capped at %d, got %d (meta=%d idx=%d stats=%d)",
				maxPrehydrateCalls, totalCalls, metaCalls, idxCalls, stCalls)
		}
		if metaCalls != totalTables || idxCalls != totalTables || stCalls != maxPrehydrateCalls-2*totalTables {
			t.Fatalf("expected schema_metadata prioritized across all %d tables first, got meta=%d idx=%d stats=%d",
				totalTables, metaCalls, idxCalls, stCalls)
		}
	})
}

func TestFactByHashCollisionPreservesScopedEvidenceAcrossTables(t *testing.T) {
	crypter := newTestCrypterForBatchUnit(t)
	var opens atomic.Int64
	facts := &shardingFactSource{openCount: &opens}
	runner := &AgentRunner{
		svc:      &Services{Crypter: crypter},
		registry: tool.NewRegistry(),
		deps: AgentDeps{
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		},
	}

	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	t1Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	t2Tok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "items")

	scope := newMetadataScope()
	scope.schemas[scTok] = true
	scope.objects[scTok] = map[string]bool{t1Tok: true, t2Tok: true}
	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}}
	snap := &persistence.StageReviewSnapshotModel{ID: "snap-hash", DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}

	ctx := context.Background()
	boundSrc := bindSchemaFactSource(facts, binding)

	args1 := map[string]any{"schema": scTok, "table": t1Tok}
	sig1, err := toolRequestSignature(provider.ToolRequest{ToolName: "index_metadata", Arguments: args1})
	if err != nil {
		t.Fatalf("sig1 error: %v", err)
	}
	args2 := map[string]any{"schema": scTok, "table": t2Tok}
	sig2, err := toolRequestSignature(provider.ToolRequest{ToolName: "index_metadata", Arguments: args2})
	if err != nil {
		t.Fatalf("sig2 error: %v", err)
	}

	// Obtain the exact deterministic MAC for table_2's normalized index_metadata payload,
	// then seed factByHash so table_2 hits the priorFactID deduplication branch directly.
	probeStore := newStageEvidenceStore(runner, "run-hash-probe", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	if _, err := probeStore.executeSingleAgainstSource(ctx, boundSrc, "index_metadata", args2, sig2, "probe-2", false); err != nil {
		t.Fatalf("probe executeSingleAgainstSource failed: %v", err)
	}
	var table2MAC string
	for macKey := range probeStore.factByHash {
		table2MAC = macKey
	}
	if table2MAC == "" {
		t.Fatal("expected probeStore to record table_2 fact MAC")
	}

	store := newStageEvidenceStore(runner, "run-hash-collision", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	entry1, err := store.executeSingleAgainstSource(ctx, boundSrc, "index_metadata", args1, sig1, "call-1", false)
	if err != nil || !entry1.success {
		t.Fatalf("first executeSingleAgainstSource failed: entry=%+v err=%v", entry1, err)
	}
	store.factByHash[table2MAC] = entry1.ref.EvidenceID

	entry2, err := store.executeSingleAgainstSource(ctx, boundSrc, "index_metadata", args2, sig2, "call-2", false)
	if err != nil || !entry2.success {
		t.Fatalf("second executeSingleAgainstSource failed: entry=%+v err=%v", entry2, err)
	}
	if entry1.ref.EvidenceID != entry2.ref.EvidenceID {
		t.Fatalf("expected factByHash hit to reuse priorFactID, got %q vs %q",
			entry1.ref.EvidenceID, entry2.ref.EvidenceID)
	}
	// Repeat to verify appendScopedRefLocked deduplicates (schemaTok, tableTok, EvidenceID, FactKind).
	if _, err := store.executeSingleAgainstSource(ctx, boundSrc, "index_metadata", args2, sig2+":dup", "call-3", false); err != nil {
		t.Fatalf("duplicate executeSingleAgainstSource failed: %v", err)
	}
	if len(store.scopedRefs) != 2 {
		t.Fatalf("expected exact 2 deduplicated scopedRefs (one per table), got %d", len(store.scopedRefs))
	}

	ev1, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{scTok, t1Tok}: true})
	ev2, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{scTok, t2Tok}: true})
	evBoth, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{scTok, t1Tok}: true, {scTok, t2Tok}: true})
	if len(ev1) != 1 || len(ev2) != 1 {
		t.Fatalf("expected both table_1 and table_2 scoped snapshots to retain shared fact, got ev1=%d ev2=%d", len(ev1), len(ev2))
	}
	if len(evBoth) != 1 {
		t.Fatalf("expected combined snapshot to deduplicate shared (EvidenceID, FactKind), got %d", len(evBoth))
	}
}

func TestNonSANPostPrehydrateBudgetOverflowFallsBackToGroupSharding(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	const numGroups = 6
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tableNames := make([]string, numGroups)
	groups := make([]provider.AnonymizedGroup, numGroups)
	sqlByGroup := make(map[string]string, numGroups)
	for i := 0; i < numGroups; i++ {
		tName := fmt.Sprintf("post_pre_tbl_%02d", i)
		tableNames[i] = tName
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", tName)
		gid := uuid.NewString()
		sqlByGroup[gid] = fmt.Sprintf("UPDATE shop.%s SET c = 1 WHERE id = 1;", tName)
		groups[i] = provider.AnonymizedGroup{
			GroupID: gid, RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
			MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: int32(i + 1),
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: int32(i + 1), End: int32(i + 1)}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}
	}

	t.Run("default multi-batch stage shards instead of failing when prehydrated evidence overflows full-stage rule budget", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		var opens atomic.Int64
		facts := &shardingFactSource{openCount: &opens, wideColCount: 20, tableNames: tableNames}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				if len(req.AnonymizedStatementGroups) >= numGroups {
					return nil, 500, fmt.Errorf("expected sharded groups (< %d), got %d", numGroups, len(req.AnonymizedStatementGroups))
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "Sharded non-SAN batch ok.", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}

		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-def", Name: "default-8k", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o-mini", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileDefault, "context_window": float64(8192)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}

		skills := makeSyntheticSkills(2, 75)
		inj := &injections{
			SkillsByStage:          map[string][]agent.SkillInjection{snap.ID: skills},
			knowledgeScopeComplete: map[string]bool{snap.ID: true},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
			return sqlByGroup[gid], true, nil
		})

		var outSummary map[string]any
		outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				outSummary = out.summary
				return nil
			})
		if rerr != nil {
			t.Fatalf("expected post-prehydrate sharding fallback to succeed without 2007 overflow, got %v", rerr)
		}
		if outcome != "complete" {
			t.Fatalf("expected complete outcome, got %q", outcome)
		}
		shardsCount, _ := outSummary["group_shards"].(int)
		ruleBatches, _ := outSummary["rule_batches"].(int)
		workItems, _ := outSummary["work_items"].(int)
		if shardsCount <= 1 {
			t.Fatalf("expected group_shards > 1 after post-prehydrate fallback, got %d", shardsCount)
		}
		if ruleBatches != 2 {
			t.Fatalf("expected rule_batches=2 (max batches per shard, not shards*batches), got %d", ruleBatches)
		}
		if workItems != shardsCount*ruleBatches {
			t.Fatalf("expected work_items=%d (shards*batches), got %d", shardsCount*ruleBatches, workItems)
		}
		if facts.tableMetaCalls.Load() != numGroups {
			t.Fatalf("expected prehydrate to run once across %d tables without re-prehydrating on fallback, got %d",
				numGroups, facts.tableMetaCalls.Load())
		}
	})

	t.Run("fails closed with ErrRuleExceedsContextWindow when even a single-group shard overflows", func(t *testing.T) {
		runID := uuid.NewString()
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		var opens atomic.Int64
		facts := &shardingFactSource{openCount: &opens, wideColCount: 45, tableNames: tableNames}
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				return nil, 500, errors.New("provider must not be called when rule exceeds context window")
			}), nil
		}
		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-def", Name: "default-4k", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o-mini", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash,
			APIKey: "sk", Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileDefault, "context_window": float64(4096)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		hugeSkills := makeSyntheticSkills(1, 250)
		inj := &injections{
			SkillsByStage:          map[string][]agent.SkillInjection{snap.ID: hugeSkills},
			knowledgeScopeComplete: map[string]bool{snap.ID: true},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		_, rerr := runner.reviewStageCore(context.Background(), db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(context.Context, *stageOutcome) error { return nil })
		if !errors.Is(rerr, ErrRuleExceedsContextWindow) {
			t.Fatalf("expected ErrRuleExceedsContextWindow when single rule overflows 1-group shard, got %v", rerr)
		}
	})
}
