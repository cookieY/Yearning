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

	// 1. SAN end-to-end single-batch: reviewStageCore prehydrates 3-pack + 2 safe_explain on ONE connection BEFORE Turn 1 & budget check;
	// redundant schema_metadata and safe_explain hit cache with 0 extra DB calls and 0 quota; follow-up uncached tool still fits inside MaxToolCalls=2.
	t.Run("san reviewStageCore prehydrates turn1 and preserves MaxToolCalls", func(t *testing.T) {
		var turn atomic.Int64
		_, out, facts, outcome, err := runSingleCore(promptprofile.ProfileSAN, "san-4b", func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				idx := turn.Add(1)
				if idx == 1 {
					if len(req.NormalizedEvidence) != 5 {
						return nil, 500, fmt.Errorf("expected 5 prehydrated facts (3-pack + 2 safe_explain) on SAN Turn 1, got %d", len(req.NormalizedEvidence))
					}
					explainCount := 0
					seenExplainGroups := map[string]bool{}
					for _, ev := range req.NormalizedEvidence {
						if ev.FactKind == tool.NameSafeExplain {
							explainCount++
							if gid, _ := ev.Fact["group_id"].(string); gid != "" {
								seenExplainGroups[gid] = true
							}
						}
					}
					if explainCount != 2 || len(seenExplainGroups) != 2 {
						return nil, 500, fmt.Errorf("expected 2 distinct safe_explain facts with group_id on SAN Turn 1, got count=%d groups=%v", explainCount, seenExplainGroups)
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
				if idx == 3 {
					// Uncached tool confirms prehydrated 3-pack + safe_explain consumed 0 MaxToolCalls quota.
					raw, _ := json.Marshal(map[string]any{
						"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete", "summary": "identity", "findings": []any{},
						"tool_requests": []map[string]any{
							{"tool_call_id": "33333333-3333-4333-8333-333333333331", "tool_name": "datasource_identity", "arguments": map[string]any{}},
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
			// 1 open for upfront 3-pack + safe_explain prehydrate + 1 open for Turn-3 datasource_identity (zero redundant opens!)
			t.Fatalf("expected 2 FactSource opens (1 prehydrate + 1 uncached identity), got %d", facts.openCount.Load())
		}
		if facts.tableMetaCalls.Load() != 1 || facts.indexCalls.Load() != 1 || facts.statsCalls.Load() != 1 {
			t.Fatalf("expected redundant schema_metadata NOT to hit FactSource, got table=%d idx=%d stats=%d",
				facts.tableMetaCalls.Load(), facts.indexCalls.Load(), facts.statsCalls.Load())
		}
		if facts.explainCalls.Load() != 2 {
			t.Fatalf("expected 2 prehydrated safe_explain calls with 0 duplicates, got %d", facts.explainCalls.Load())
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

type configurableExplainFactSource struct {
	mu                  sync.Mutex
	openCount           atomic.Int64
	tableExistence      map[string]string
	tableRows           map[string]int64
	rowEstimateStatus   map[string]string
	explainErrByGroup   map[string]error
	explainRowsByGroup  map[string]int64
	explainDelayByGroup map[string]time.Duration
	explainedGroups     []string
	explainCallsByGroup map[string]int
}

func newConfigurableExplainFactSource() *configurableExplainFactSource {
	return &configurableExplainFactSource{
		tableExistence:      map[string]string{},
		tableRows:           map[string]int64{},
		rowEstimateStatus:   map[string]string{},
		explainErrByGroup:   map[string]error{},
		explainRowsByGroup:  map[string]int64{},
		explainDelayByGroup: map[string]time.Duration{},
		explainCallsByGroup: map[string]int{},
	}
}

func (f *configurableExplainFactSource) DatasourceIdentity(context.Context) (map[string]any, error) {
	return map[string]any{"engine": "mysql", "metadata_complete": true}, nil
}

func (f *configurableExplainFactSource) SchemaMetadata(_ context.Context, schema string) (map[string]any, error) {
	return map[string]any{"schema": schema, "table_count": 0, "tables": []any{}, "metadata_complete": true, "truncated": false}, nil
}

func (f *configurableExplainFactSource) TableMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	f.mu.Lock()
	ex := f.tableExistence[table]
	f.mu.Unlock()
	if ex == "" {
		ex = "present"
	}
	cols := []any{}
	if ex == "present" {
		cols = []any{map[string]any{"column_name": "id", "ordinal": 1, "type_class": "integer"}}
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": ex,
		"column_count": len(cols), "returned_column_count": len(cols),
		"columns": cols, "metadata_complete": true, "truncated": false, "estimate": false,
	}, nil
}

func (f *configurableExplainFactSource) TableStatistics(_ context.Context, schema, table string) (map[string]any, error) {
	f.mu.Lock()
	ex := f.tableExistence[table]
	rows, ok := f.tableRows[table]
	status := f.rowEstimateStatus[table]
	f.mu.Unlock()
	if ex == "" {
		ex = "present"
	}
	if !ok {
		rows = 100
	}
	if status == "" {
		status = "observed"
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": ex,
		"column_count": 1, "estimated_rows": rows, "row_estimate_status": status,
		"estimate": true, "metadata_complete": true, "truncated": false,
	}, nil
}

func (f *configurableExplainFactSource) IndexMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	f.mu.Lock()
	ex := f.tableExistence[table]
	f.mu.Unlock()
	if ex == "" {
		ex = "present"
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": ex,
		"indexes": []map[string]any{{"index_name": "PRIMARY"}}, "metadata_complete": true, "truncated": false,
	}, nil
}

func (f *configurableExplainFactSource) SafeExplain(ctx context.Context, schema, groupID string) (map[string]any, error) {
	f.mu.Lock()
	delay := f.explainDelayByGroup[groupID]
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	f.explainedGroups = append(f.explainedGroups, groupID)
	f.explainCallsByGroup[groupID]++
	err := f.explainErrByGroup[groupID]
	rows, ok := f.explainRowsByGroup[groupID]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !ok {
		rows = 120
	}
	return map[string]any{
		"access_method": "index_scan", "estimated_rows": rows, "estimated_cost": 1.2,
		"index_names": []string{"PRIMARY"}, "warnings": []string{}, "estimate": true,
	}, nil
}

func (f *configurableExplainFactSource) PolicyCatalog(_ context.Context, schemas []string) (database.PolicyCatalog, error) {
	identifiers := make([]database.PolicyCatalogIdentifier, 0, len(schemas))
	for _, sc := range schemas {
		identifiers = append(identifiers, database.PolicyCatalogIdentifier{
			Kind: database.PolicyCatalogSchema, Schema: sc, Name: sc,
		})
	}
	return database.PolicyCatalog{Identifiers: identifiers, SchemaCount: len(schemas)}, nil
}

func (f *configurableExplainFactSource) explainedSet() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.explainCallsByGroup))
	for k, v := range f.explainCallsByGroup {
		out[k] = v
	}
	return out
}

func TestSANPrehydrateSafeExplainFilteringBoundsAndPriority(t *testing.T) {
	crypter := newTestCrypterForBatchUnit(t)
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	otherScTok, _ := mapper.Token(privacy.KindSchema, "other")

	tok := func(schema, table string) string {
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, schema, table)
		return tbTok
	}
	tSmallSel := tok("shop", "t_small_sel")
	tSmallUpd := tok("shop", "t_small_upd")
	tNew := tok("shop", "t_new")
	tAltered := tok("shop", "t_altered")
	tAbsent := tok("shop", "t_absent")
	tView := tok("shop", "v_orders")
	tOther := tok("other", "t_other")
	tBigNames := make([]string, 9)
	tBigToks := make([]string, 9)
	for i := range tBigNames {
		tBigNames[i] = fmt.Sprintf("t_big_%02d", i)
		tBigToks[i] = tok("shop", tBigNames[i])
	}

	facts := newConfigurableExplainFactSource()
	facts.tableExistence["t_absent"] = "absent"
	facts.tableRows["t_small_sel"] = 50000
	facts.tableRows["t_small_upd"] = 10
	for i, name := range tBigNames {
		facts.tableRows[name] = int64(1000 * (i + 1))
	}

	scope := newMetadataScope()
	scope.schemas[scTok] = true
	scope.schemas[otherScTok] = true
	scope.objects[scTok] = map[string]bool{
		tSmallSel: true, tSmallUpd: true, tNew: true, tAltered: true, tAbsent: true,
	}
	scope.objects[otherScTok] = map[string]bool{tOther: true}
	for _, tb := range tBigToks {
		scope.objects[scTok][tb] = true
	}

	mkGroup := func(ord int32, shape string, objs ...provider.AnonymizedObjectReference) provider.AnonymizedGroup {
		gid := uuid.NewString()
		scope.groups[gid] = true
		if strings.HasPrefix(shape, "kind=ddl ") {
			scope.ddlGroups[gid] = true
		}
		return provider.AnonymizedGroup{
			GroupID: gid, RepresentativeShape: shape, RepresentativeAnonymizedSQL: shape,
			MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: ord,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: ord, End: ord}},
			Objects:                objs,
		}
	}

	gPreAlterUpd := mkGroup(1, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tAltered, Kind: "table", Relation: "target", SchemaToken: scTok})
	gCreate := mkGroup(2, "kind=ddl op=create where=true", provider.AnonymizedObjectReference{Token: tNew, Kind: "table", Relation: "define", SchemaToken: scTok})
	gAfterCreate := mkGroup(3, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tNew, Kind: "table", Relation: "target", SchemaToken: scTok})
	gAlter := mkGroup(4, "kind=ddl op=alter where=true", provider.AnonymizedObjectReference{Token: tAltered, Kind: "table", Relation: "target", SchemaToken: scTok})
	gAfterAlter := mkGroup(5, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tAltered, Kind: "table", Relation: "target", SchemaToken: scTok})
	gInsert := mkGroup(6, "kind=dml op=insert where=true", provider.AnonymizedObjectReference{Token: tSmallUpd, Kind: "table", Relation: "target", SchemaToken: scTok})
	gAbsent := mkGroup(7, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tAbsent, Kind: "table", Relation: "target", SchemaToken: scTok})
	gView := mkGroup(8, "kind=dml op=select where=true", provider.AnonymizedObjectReference{Token: tView, Kind: "view", Relation: "read", SchemaToken: scTok})
	gCrossSchema := mkGroup(9, "kind=dml op=update where=true",
		provider.AnonymizedObjectReference{Token: tSmallUpd, Kind: "table", Relation: "target", SchemaToken: scTok},
		provider.AnonymizedObjectReference{Token: tOther, Kind: "table", Relation: "read", SchemaToken: otherScTok},
	)
	gOutOfScope := mkGroup(10, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tSmallUpd, Kind: "table", Relation: "target", SchemaToken: scTok})
	delete(scope.groups, gOutOfScope.GroupID)
	gSmallSel := mkGroup(11, "kind=dml op=select where=true", provider.AnonymizedObjectReference{Token: tSmallSel, Kind: "table", Relation: "read", SchemaToken: scTok})
	gSmallUpd := mkGroup(12, "kind=dml op=update where=true", provider.AnonymizedObjectReference{Token: tSmallUpd, Kind: "table", Relation: "target", SchemaToken: scTok})
	// Big mutations placed AFTER small SELECT to verify mutation + estimated_rows prioritization.
	bigGroups := make([]provider.AnonymizedGroup, len(tBigToks))
	for i, tb := range tBigToks {
		op := "update"
		if i%2 == 1 {
			op = "delete"
		}
		bigGroups[i] = mkGroup(int32(13+i), "kind=dml op="+op+" where=true", provider.AnonymizedObjectReference{Token: tb, Kind: "table", Relation: "target", SchemaToken: scTok})
	}

	allGroups := []provider.AnonymizedGroup{
		gSmallSel, gPreAlterUpd, gCreate, gAfterCreate, gAlter, gAfterAlter,
		gInsert, gAbsent, gView, gCrossSchema, gOutOfScope, gSmallUpd,
	}
	allGroups = append(allGroups, bigGroups...)

	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
	snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}
	runner := &AgentRunner{
		svc:      &Services{Crypter: crypter},
		registry: tool.NewRegistry(),
		deps: AgentDeps{
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				facts.openCount.Add(1)
				return facts, func() {}, nil
			},
		},
	}

	store := newStageEvidenceStore(runner, "run-filter-1", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	store.prehydrateExplainGroups = allGroups
	if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("prehydrate failed: %v", err)
	}
	if facts.openCount.Load() != 1 {
		t.Fatalf("expected single FactSource open, got %d", facts.openCount.Load())
	}
	seen := facts.explainedSet()
	if len(seen) != maxPrehydrateExplainGroups {
		t.Fatalf("expected exactly %d prehydrated safe_explain calls, got %d (%v)", maxPrehydrateExplainGroups, len(seen), seen)
	}
	for label, gid := range map[string]string{
		"create": gCreate.GroupID, "after_create": gAfterCreate.GroupID, "alter": gAlter.GroupID,
		"after_alter": gAfterAlter.GroupID, "insert": gInsert.GroupID, "absent": gAbsent.GroupID,
		"view": gView.GroupID, "cross_schema": gCrossSchema.GroupID, "out_of_scope": gOutOfScope.GroupID,
		"small_select_deprioritized": gSmallSel.GroupID, "small_upd_deprioritized": gSmallUpd.GroupID,
		"pre_alter_deprioritized": gPreAlterUpd.GroupID,
	} {
		if seen[gid] != 0 {
			t.Fatalf("group %s (%s) should not be prehydrated, got %d calls", label, gid, seen[gid])
		}
	}
	// Top 8 largest UPDATE/DELETE groups (indices 1..8) must be selected over index 0 (1000 rows).
	for i := 1; i < len(bigGroups); i++ {
		if seen[bigGroups[i].GroupID] != 1 {
			t.Fatalf("expected big mutation group[%d] (%s) prehydrated once, got %d", i, bigGroups[i].GroupID, seen[bigGroups[i].GroupID])
		}
	}
	if seen[bigGroups[0].GroupID] != 0 {
		t.Fatalf("expected smallest big group[0] to be outside top %d cap", maxPrehydrateExplainGroups)
	}
	// Verify pre-ALTER UPDATE IS eligible when not crowded out by larger mutations.
	store2 := newStageEvidenceStore(runner, "run-filter-2", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	store2.prehydrateExplainGroups = []provider.AnonymizedGroup{gPreAlterUpd, gAlter, gAfterAlter, gCreate, gAfterCreate, gSmallSel}
	facts2 := newConfigurableExplainFactSource()
	runner.deps.FactSourceFor = func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
		facts2.openCount.Add(1)
		return facts2, func() {}, nil
	}
	if err := store2.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("store2 prehydrate failed: %v", err)
	}
	seen2 := facts2.explainedSet()
	if seen2[gPreAlterUpd.GroupID] != 1 || seen2[gSmallSel.GroupID] != 1 || seen2[gAfterAlter.GroupID] != 0 || seen2[gAfterCreate.GroupID] != 0 {
		t.Fatalf("unexpected pre-ALTER / SELECT filtering: %v", seen2)
	}
}

func TestSANPrehydrateSafeExplainGroupIDAndAliasPrivacy(t *testing.T) {
	crypter := newTestCrypterForBatchUnit(t)
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	// Register single-letter SQL aliases that match hex segments in UUIDs below.
	_, _ = mapper.ScopedToken(privacy.KindAlias, "alias:exact", "a")
	_, _ = mapper.ScopedToken(privacy.KindAlias, "alias:exact", "b")
	_, _ = mapper.ScopedToken(privacy.KindAlias, "alias:exact", "c")

	g1 := "1111110a-2222-40b0-8ccc-00000000000a"
	g2 := "2222220b-3333-40c0-8ddd-00000000000b"
	scope := newMetadataScope()
	scope.schemas[scTok] = true
	scope.objects[scTok] = map[string]bool{tbTok: true}
	scope.groups[g1] = true
	scope.groups[g2] = true

	facts := newConfigurableExplainFactSource()
	// Both groups return identical plan metrics; group_id must prevent factByHash collapse.
	facts.explainRowsByGroup[g1] = 42
	facts.explainRowsByGroup[g2] = 42

	runner := &AgentRunner{
		svc:      &Services{Crypter: crypter},
		registry: tool.NewRegistry(),
		deps: AgentDeps{
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				facts.openCount.Add(1)
				return facts, func() {}, nil
			},
		},
	}
	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
	snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}
	store := newStageEvidenceStore(runner, "run-gid-alias", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	store.prehydrateExplainGroups = []provider.AnonymizedGroup{
		{
			GroupID: g1, RepresentativeShape: "kind=dml op=update where=true", StatementOrdinal: 1,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		},
		{
			GroupID: g2, RepresentativeShape: "kind=dml op=update where=true", StatementOrdinal: 2,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 2, End: 2}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		},
	}
	if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("prehydrate failed: %v", err)
	}
	if store.evidenceIncomplete {
		t.Fatalf("expected zero 2012 false positives with SQL aliases a/b/c and hex UUID group_ids, got reason=%q", store.incompleteReason)
	}
	ev, sanEv := store.initialEvidenceSnapshot()
	var gotEvIDs, gotSanIDs []string
	gotGroups := map[string]bool{}
	for _, r := range ev {
		if r.FactKind == tool.NameSafeExplain {
			gotEvIDs = append(gotEvIDs, r.EvidenceID)
			gid, _ := r.Fact["group_id"].(string)
			gotGroups[gid] = true
		}
	}
	for _, r := range sanEv {
		if r.FactKind == tool.NameSafeExplain {
			gotSanIDs = append(gotSanIDs, r.EvidenceID)
			if gid, _ := r.Fact["group_id"].(string); gid != g1 && gid != g2 {
				t.Fatalf("unexpected sanFact group_id %q", gid)
			}
		}
	}
	if len(gotEvIDs) != 2 || len(gotSanIDs) != 2 || !gotGroups[g1] || !gotGroups[g2] || gotEvIDs[0] == gotEvIDs[1] {
		t.Fatalf("expected 2 distinct safe_explain facts with group_ids, got ev=%v san=%v groups=%v", gotEvIDs, gotSanIDs, gotGroups)
	}
	// Shard isolation: table-only snapshot excludes safe_explain; shard snapshot includes only allowed group's safe_explain.
	tblEv, _ := store.evidenceSnapshotForTables(map[[2]string]bool{{scTok, tbTok}: true})
	for _, r := range tblEv {
		if r.FactKind == tool.NameSafeExplain {
			t.Fatalf("evidenceSnapshotForTables must exclude safe_explain, got %+v", r)
		}
	}
	sh1Ev, _ := store.evidenceSnapshotForShard(map[[2]string]bool{{scTok, tbTok}: true}, map[string]bool{g1: true})
	sh1Explains := 0
	for _, r := range sh1Ev {
		if r.FactKind == tool.NameSafeExplain {
			sh1Explains++
			if r.Fact["group_id"] != g1 {
				t.Fatalf("shard 1 leaked foreign safe_explain group_id %v", r.Fact["group_id"])
			}
		}
	}
	if sh1Explains != 1 {
		t.Fatalf("expected exactly 1 safe_explain in shard 1, got %d", sh1Explains)
	}
}

func TestSANPrehydrateSafeExplainDegradationSubBudgetAndMultiBatchCache(t *testing.T) {
	crypter := newTestCrypterForBatchUnit(t)
	newFixture := func(requireExplain, requireRows bool) (*stageEvidenceStore, *configurableExplainFactSource, string, string, string, *privacy.RunMapper) {
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		gid := uuid.NewString()
		scope := newMetadataScope()
		scope.schemas[scTok] = true
		scope.objects[scTok] = map[string]bool{tbTok: true}
		scope.groups[gid] = true
		facts := newConfigurableExplainFactSource()
		runner := &AgentRunner{
			svc:      &Services{Crypter: crypter},
			registry: tool.NewRegistry(),
			deps: AgentDeps{
				FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
					facts.openCount.Add(1)
					return facts, func() {}, nil
				},
			},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
		target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}
		store := newStageEvidenceStore(runner, "run-deg", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
		store.requireExplain = requireExplain
		store.requireRowEstimate = requireRows
		store.prehydrateExplainGroups = []provider.AnonymizedGroup{{
			GroupID: gid, RepresentativeShape: "kind=dml op=update where=true", StatementOrdinal: 1,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}}
		return store, facts, scTok, tbTok, gid, mapper
	}

	t.Run("speculative failure defers audit and upgrades fail-closed on explicit cache hit in both single-batch and multi-batch", func(t *testing.T) {
		store, facts, scTok, _, gid, _ := newFixture(false, false)
		facts.explainErrByGroup[gid] = errors.New("explain unsupported")
		if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
			t.Fatalf("prehydrate failed: %v", err)
		}
		if store.evidenceIncomplete || store.toolExecHardIncomplete || len(store.toolCalls) != 3 {
			t.Fatalf("speculative failure must not mark incomplete or persist 2012 row (want 3 3-pack rows), got inc=%v hard=%v calls=%d",
				store.evidenceIncomplete, store.toolExecHardIncomplete, len(store.toolCalls))
		}
		if !store.failedExplainGroupsSnapshot()[gid] {
			t.Fatalf("expected failed explain group recorded")
		}

		// Multi-batch path cache hit must upgrade toolExecHardIncomplete + append deferred audit row once.
		added, _, inc, err := store.executeToolRequests(context.Background(), []provider.ToolRequest{{
			ToolCallID: uuid.NewString(), ToolName: tool.NameSafeExplain,
			Arguments: map[string]any{"schema": scTok, "group_id": gid},
		}}, false)
		if err != nil || !inc || len(added) != 0 || !store.evidenceIncomplete || !store.toolExecHardIncomplete || store.incompleteReason != "tool_execution_failed" {
			t.Fatalf("multi-batch cache hit must fail closed: inc=%v err=%v storeInc=%v toolHard=%v reason=%q",
				inc, err, store.evidenceIncomplete, store.toolExecHardIncomplete, store.incompleteReason)
		}
		if facts.openCount.Load() != 1 || store.toolCallCount != 0 || len(store.toolCalls) != 4 {
			t.Fatalf("expected 0 extra DB opens, 0 quota, 1 deferred audit row appended, got opens=%d quota=%d calls=%d",
				facts.openCount.Load(), store.toolCallCount, len(store.toolCalls))
		}
		// Convergence must stay partial even with a blocking finding when toolExecHardIncomplete is true.
		out := &stageOutcome{
			outcome: "complete", evidenceIncomplete: true, toolExecHardIncomplete: true, incompleteReason: "tool_execution_failed",
			findings: []mappedFinding{{cause: "policy_finding", severity: domain.SeverityCritical}},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" {
			t.Fatalf("expected partial outcome after multi-batch toolExecHardIncomplete, got %q", out.outcome)
		}

		// Single-batch path cache hit must behave identically without charging st.toolCalls quota.
		store2, facts2, scTok2, _, gid2, _ := newFixture(false, false)
		facts2.explainErrByGroup[gid2] = errors.New("explain unsupported")
		if err := store2.prehydrate(context.Background(), time.Time{}); err != nil {
			t.Fatalf("store2 prehydrate failed: %v", err)
		}
		h := store2.singleBatchHandoff()
		sbOut := &stageOutcome{}
		seen := map[string]bool{}
		_, _, bySig := applySingleBatchPrehydrateHandoff(h, sbOut, map[string]string{}, seen, map[string]int64{}, map[string]bool{})
		sbState := &singleBatchStageState{
			out: sbOut, executedCalls: map[string]string{}, seenStoredCalls: seen, prehydratedBySig: bySig,
		}
		baseAudit := len(sbOut.toolCalls)
		if !hitPrehydratedSingleBatchCall(sbState, uuid.NewString(), tool.NameSafeExplain, "sig-1", map[string]any{"schema": scTok2, "group_id": gid2}, true) {
			t.Fatalf("expected single-batch cache hit")
		}
		if !sbOut.evidenceIncomplete || !sbOut.toolExecHardIncomplete || sbState.toolCalls != 0 || len(sbOut.toolCalls) != baseAudit+1 {
			t.Fatalf("single-batch cache hit mismatch: inc=%v toolHard=%v quota=%d calls=%d/%d",
				sbOut.evidenceIncomplete, sbOut.toolExecHardIncomplete, sbState.toolCalls, len(sbOut.toolCalls), baseAudit+1)
		}
	})

	t.Run("requireExplain preserves table_statistics_unknown and fails closed on explain error", func(t *testing.T) {
		store, facts, _, _, gid, _ := newFixture(true, true)
		facts.rowEstimateStatus["orders"] = "unknown"
		facts.explainErrByGroup[gid] = errors.New("explain failed")
		if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
			t.Fatalf("prehydrate failed: %v", err)
		}
		if !store.evidenceIncomplete || !store.hardEvidenceIncomplete || !store.toolExecHardIncomplete || store.incompleteReason != "table_statistics_unknown" {
			t.Fatalf("expected table_statistics_unknown preserved with hard+tool incomplete, got inc=%v hard=%v toolHard=%v reason=%q",
				store.evidenceIncomplete, store.hardEvidenceIncomplete, store.toolExecHardIncomplete, store.incompleteReason)
		}
		if _, exists := store.explainRowsSnapshot()[gid]; exists {
			t.Fatalf("failed explain must never record 0 estimated_rows")
		}
	})

	t.Run("Phase-2 sub-budget timeout leaves cache and stage clean for later retry", func(t *testing.T) {
		store, facts, scTok, _, gid, _ := newFixture(true, true)
		store.explainSubBudget = 30 * time.Millisecond
		facts.explainDelayByGroup[gid] = 250 * time.Millisecond
		if err := store.prehydrate(context.Background(), time.Now().Add(5*time.Second)); err != nil {
			t.Fatalf("expected graceful sub-budget stop, got err=%v", err)
		}
		if store.evidenceIncomplete || store.hardEvidenceIncomplete || store.toolExecHardIncomplete || store.incompleteReason != "" {
			t.Fatalf("sub-budget timeout must not poison stage flags, got inc=%v hard=%v toolHard=%v reason=%q",
				store.evidenceIncomplete, store.hardEvidenceIncomplete, store.toolExecHardIncomplete, store.incompleteReason)
		}
		if store.failedExplainGroupsSnapshot()[gid] {
			t.Fatalf("sub-budget timeout must not mark group as permanently failed")
		}
		// Remove delay and verify subsequent live tool call succeeds cleanly.
		facts.mu.Lock()
		delete(facts.explainDelayByGroup, gid)
		facts.mu.Unlock()
		added, _, inc, err := store.executeToolRequests(context.Background(), []provider.ToolRequest{{
			ToolCallID: uuid.NewString(), ToolName: tool.NameSafeExplain,
			Arguments: map[string]any{"schema": scTok, "group_id": gid},
		}}, false)
		if err != nil || inc || len(added) != 1 {
			t.Fatalf("expected subsequent retry to succeed cleanly, added=%d inc=%v err=%v", len(added), inc, err)
		}
	})

	t.Run("stage deadline expiration during Phase-2 marks prehydrate_deadline_exceeded", func(t *testing.T) {
		store, facts, _, _, gid, _ := newFixture(true, true)
		facts.explainDelayByGroup[gid] = 500 * time.Millisecond
		if err := store.prehydrate(context.Background(), time.Now().Add(40*time.Millisecond)); err != nil {
			t.Fatalf("expected nil error on stage deadline during Phase-2, got %v", err)
		}
		if !store.evidenceIncomplete || !store.hardEvidenceIncomplete || store.incompleteReason != "prehydrate_deadline_exceeded" {
			t.Fatalf("expected prehydrate_deadline_exceeded, got inc=%v hard=%v reason=%q",
				store.evidenceIncomplete, store.hardEvidenceIncomplete, store.incompleteReason)
		}
	})

	t.Run("stageRequiresExplain allowlist skips builtin index-only rules", func(t *testing.T) {
		indexRule := agent.SkillInjection{
			Name: "builtin.dml-where-index-required", FindingKey: "builtin.dml-where-index-required",
			KnowledgeText: "Call index_metadata to prevent full table scan (\u5168\u8868\u626b\u63cf).",
		}
		if stageRequiresExplain([]agent.SkillInjection{indexRule}, nil) {
			t.Fatalf("builtin.dml-where-index-required must NOT require safe_explain")
		}
		emptyKeyIndexRule := agent.SkillInjection{
			Name:          "builtin.dml-where-index-required",
			KnowledgeText: "Call index_metadata to prevent full table scan (\u5168\u8868\u626b\u63cf).",
		}
		if stageRequiresExplain([]agent.SkillInjection{emptyKeyIndexRule}, nil) {
			t.Fatalf("builtin.* skill with empty FindingKey must NOT require safe_explain")
		}
		ddlRowsRule := agent.SkillInjection{
			Name: "builtin.ddl-max-affect-rows", FindingKey: "builtin.ddl-max-affect-rows",
		}
		if stageRequiresExplain([]agent.SkillInjection{ddlRowsRule}, nil) {
			t.Fatalf("builtin.ddl-max-affect-rows must NOT require safe_explain")
		}
		maxRowsRule := agent.SkillInjection{
			Name: "builtin.max-affect-rows", FindingKey: "builtin.max-affect-rows",
		}
		if !stageRequiresExplain([]agent.SkillInjection{maxRowsRule}, nil) {
			t.Fatalf("builtin.max-affect-rows MUST require safe_explain")
		}
		customExplain := agent.SkillInjection{
			Name: "custom.no-filesort", FindingKey: "skill.custom-1",
			KnowledgeText: "Check execution plan for filesort.",
		}
		if !stageRequiresExplain([]agent.SkillInjection{customExplain}, nil) {
			t.Fatalf("custom explain skill MUST require safe_explain")
		}
		customExplainCJK := agent.SkillInjection{
			Name: "custom.no-full-scan", FindingKey: "skill.custom-2",
			KnowledgeText: "\u7981\u6b62\u5168\u8868\u626b\u63cf",
		}
		if !stageRequiresExplain([]agent.SkillInjection{customExplainCJK}, nil) {
			t.Fatalf("custom CJK explain skill MUST require safe_explain")
		}
	})
}
