//go:build revieweval

package application

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/hashutil"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

type evalStubFactSource struct{}

func (evalStubFactSource) DatasourceIdentity(context.Context) (map[string]any, error) {
	return map[string]any{
		"engine": "mysql", "engine_family": "mysql", "server_version": "8.0.40",
		"compatibility_mode": "mysql", "instance_identity_status": "matched",
		"database_identity_status": "matched", "metadata_complete": true, "truncated": false,
	}, nil
}

func (evalStubFactSource) SchemaMetadata(_ context.Context, schema string) (map[string]any, error) {
	return map[string]any{
		"schema": schema, "table_count": 1, "returned_table_count": 1,
		"tables": []string{"orders"}, "metadata_complete": true, "truncated": false,
	}, nil
}

func (evalStubFactSource) TableMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	return AbsentTableMetadataFact(schema, table), nil
}

func (evalStubFactSource) TableStatistics(_ context.Context, schema, table string) (map[string]any, error) {
	return map[string]any{
		"schema": schema, "table": table, "existence": "present", "column_count": 2,
		"index_count": 1, "has_primary_key": true, "row_estimate_status": "observed",
		"estimated_rows": int64(10), "metadata_complete": true, "truncated": false, "estimate": true,
	}, nil
}

func (evalStubFactSource) IndexMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	return map[string]any{
		"schema": schema, "table": table, "existence": "present", "index_count": 1,
		"indexes":           []map[string]any{{"index_name": "PRIMARY", "non_unique": false, "primary": true, "columns": []string{"id"}}},
		"metadata_complete": true, "truncated": false,
	}, nil
}

func (evalStubFactSource) SafeExplain(_ context.Context, schema, _ string) (map[string]any, error) {
	return map[string]any{"schema": schema, "plan_type": "index", "metadata_complete": true}, nil
}

type evalFakeProvider struct {
	delay time.Duration
}

func (evalFakeProvider) ValidateConfiguration(context.Context) error { return nil }
func (evalFakeProvider) NegotiateOutputMode(context.Context) (string, error) {
	return provider.OutputModeJSONSchema, nil
}
func (evalFakeProvider) Health(context.Context) error { return nil }
func (p evalFakeProvider) ReviewStructured(ctx context.Context, req provider.Request) (provider.CallOutcome, error) {
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return provider.CallOutcome{}, ctx.Err()
		}
	}
	return provider.CallOutcome{
		Response: &provider.Response{
			SchemaVersion: 1,
			ReviewRunID:   req.ReviewRunID,
			Outcome:       "complete",
			Summary:       "ok",
			Findings:      []provider.Finding{},
			ToolRequests:  []provider.ToolRequest{},
		},
		Usage: provider.Usage{InputTokens: 42, OutputTokens: 7},
	}, nil
}

func TestNewServicesRemainsFailClosedOnNilDB(t *testing.T) {
	if _, err := NewServices(nil, nil, nil, nil); err == nil {
		t.Fatal("expected NewServices(nil, ...) to fail closed")
	}
}

func TestBudgetDayWithNilDBDefaultsToAsiaShanghai(t *testing.T) {
	svc := &Services{}
	// 2026-12-19 16:30 UTC == 2026-12-20 00:30 Asia/Shanghai.
	now := time.Date(2026, 12, 19, 16, 30, 0, 0, time.UTC)
	if got := svc.budgetDayWithDB(context.Background(), nil, now); got != "2026-12-20" {
		t.Fatalf("budgetDayWithDB(nil) = %q, want 2026-12-20", got)
	}
	l := newMemoryBudgetLedger()
	if got := l.BudgetDay(context.Background(), nil, now); got != "2026-12-20" {
		t.Fatalf("memoryBudgetLedger.BudgetDay = %q, want 2026-12-20", got)
	}
}

func TestStandaloneEvalRunnerZeroDBAndZeroRecorder(t *testing.T) {
	dbName := "demo"
	fp := hashutil.SHA256Hex([]byte("eval-ds-fp"))
	ruleHash := hashutil.SHA256Hex([]byte("rules-v1"))
	flowSnap := flowSnapshot{
		FlowID:      "00000000-0000-4000-8000-000000000010",
		FlowVersion: 1,
		Stages: []flowStageSummary{{
			Position: 1, DatasourceID: "00000000-0000-4000-8000-000000000020",
			DatasourceEngine: "mysql", DatasourceMode: "mysql",
			DatasourceHost: "127.0.0.1", DatasourcePort: 3306,
			DatasourceDatabaseName: dbName, DatasourceIdentityFP: fp,
		}},
	}
	policy := &FrozenReviewPolicy{
		SchemaVersion: reviewPolicySnapshotSchemaVersion,
		Flow:          flowSnap,
		RuleSet: FrozenReviewRuleSet{
			ID: "00000000-0000-4000-8000-000000000030", ConfigHash: ruleHash, Enabled: true,
		},
		PromptTools:      []FrozenPromptTool{},
		KnowledgeEntries: []FrozenKnowledgeEntry{},
	}
	_, flowHash, rHash, toolHash, err := policyIdentityParts(*policy)
	if err != nil {
		t.Fatalf("policyIdentityParts: %v", err)
	}
	canonHash, _, err := canonicalReviewPolicyIdentity(*policy)
	if err != nil {
		t.Fatalf("canonicalReviewPolicyIdentity: %v", err)
	}
	fm := &RecordedFlowMetadata{
		FlowID: flowSnap.FlowID, FlowName: "eval-my", FlowType: "change", FlowStatus: "active",
		RuleSetID: &policy.RuleSet.ID, FlowVersion: 1,
		Policy: policy, PolicyCanonicalHash: canonHash,
		FlowHash: flowHash, RuleHash: rHash, ToolHash: toolHash,
		Profile: "mysql/mysql",
		Stages: []RecordedStage{{
			ID: "00000000-0000-4000-8000-000000000040", Position: 1,
			DatasourceID: "00000000-0000-4000-8000-000000000020",
			Engine:       "mysql", CompatibilityMode: "mysql",
			Host: "127.0.0.1", Port: 3306, DatabaseName: &dbName, IdentityFP: &fp, Enabled: true,
		}},
	}

	ep := provider.Endpoint{
		ProviderID: "p-eval", Name: "eval-stub", ProviderKind: "openai_compatible",
		BaseURL: "https://eval.example.com/v1", ModelName: "stub", SelectionPriority: 1,
		PrivacyContractHash: provider.PrivacyContractHashForProfile("san"),
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              "eval-key",
		Configuration:       map[string]any{"system_prompt_profile": "san"},
	}

	runner, err := NewStandaloneEvalRunner(StandaloneEvalConfig{
		Flows:     map[string]*RecordedFlowMetadata{"eval-my": fm},
		Endpoints: []provider.Endpoint{ep},
		Dial: func(provider.Endpoint) (provider.Client, error) {
			return evalFakeProvider{}, nil
		},
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			return evalStubFactSource{}, func() {}, nil
		},
		DatasourceIdentityProbe: func(context.Context, string, DatasourceTargetInfo) (database.ServerIdentity, error) {
			return database.ServerIdentity{
				EngineFamily: "mysql", ServerVersion: "8.0.40", InstanceMarker: "eval-inst",
				DatabaseName: dbName, LowerCaseTableNames: "0", ConfiguredEndpointID: "127.0.0.1:3306",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewStandaloneEvalRunner: %v", err)
	}
	if runner.svc.DB != nil || runner.svc.Recorder != nil {
		t.Fatal("StandaloneEvalRunner must keep DB and Recorder nil")
	}

	t.Run("happy_path_in_memory_usage_no_runUsageOf", func(t *testing.T) {
		res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
			FlowKey: "eval-my", SQL: []byte("UPDATE orders SET status = 1 WHERE id = 1;"),
		})
		if err != nil {
			t.Fatalf("RunCase: %v", err)
		}
		if res.State != "ready" && res.State != "partial" {
			t.Fatalf("unexpected state=%q err=%d reason=%q", res.State, res.ErrCode, res.FailureReason)
		}
		if res.Usage.InputTokens != 42 || res.Usage.OutputTokens != 7 || res.Usage.Turns != 1 {
			t.Fatalf("unexpected usage: %+v", res.Usage)
		}
	})

	t.Run("invalid_target_database_rejected_at_entry", func(t *testing.T) {
		res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
			FlowKey: "eval-my", SQL: []byte("SELECT 1;"), TargetDatabase: "bad;name",
		})
		if err != nil {
			t.Fatalf("RunCase: %v", err)
		}
		if res.ErrCode != 1001 {
			t.Fatalf("expected errCode=1001, got %d (%s)", res.ErrCode, res.FailureReason)
		}
	})

	t.Run("syntax_error_rejected_synchronously_2003", func(t *testing.T) {
		res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
			FlowKey: "eval-my", SQL: []byte("SELEC BROKEN SYNTAX ???;"),
		})
		if err != nil {
			t.Fatalf("RunCase: %v", err)
		}
		if res.ErrCode != 2003 {
			t.Fatalf("expected errCode=2003, got %d (%s)", res.ErrCode, res.FailureReason)
		}
	})

	t.Run("mixed_ddl_dml_rejected_synchronously_1001_zero_ai_calls", func(t *testing.T) {
		res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
			FlowKey: "eval-my", SQL: []byte("CREATE TABLE t (id INT PRIMARY KEY); INSERT INTO t VALUES (1);"),
		})
		if err != nil {
			t.Fatalf("RunCase: %v", err)
		}
		if res.ErrCode != 1001 || res.Usage.Turns != 0 {
			t.Fatalf("expected errCode=1001 and 0 AI turns, got err=%d turns=%d reason=%q", res.ErrCode, res.Usage.Turns, res.FailureReason)
		}
	})

	t.Run("multi_group_san_prompt_no_nil_db_panic", func(t *testing.T) {
		var sb strings.Builder
		for i := 0; i < 6; i++ {
			sb.WriteString("UPDATE orders SET status = 1 WHERE id = 1;\n")
		}
		res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
			FlowKey: "eval-my", SQL: []byte(sb.String()),
		})
		if err != nil {
			t.Fatalf("RunCase: %v", err)
		}
		if res.StatementCount != 6 {
			t.Fatalf("expected 6 statements, got %d", res.StatementCount)
		}
	})
}

type evalCatalogStubFactSource struct {
	evalStubFactSource
}

func (evalCatalogStubFactSource) PolicyCatalog(_ context.Context, schemas []string) (database.PolicyCatalog, error) {
	ids := make([]database.PolicyCatalogIdentifier, 0, len(schemas)*2)
	for _, s := range schemas {
		ids = append(ids,
			database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogSchema, Schema: s, Name: s},
			database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: s, Name: "orders"},
		)
	}
	return database.PolicyCatalog{Identifiers: ids, SchemaCount: len(schemas)}, nil
}

func TestStandaloneEvalRunnerRuleShardingTelemetry(t *testing.T) {
	dbName := "demo"
	fp := hashutil.SHA256Hex([]byte("eval-ds-fp-shard"))
	ruleHash := hashutil.SHA256Hex([]byte("rules-v1-shard"))
	skillID := "00000000-0000-4000-8000-000000000051"
	expID := "10000000-0000-4000-8000-000000000051"
	flowSnap := flowSnapshot{
		FlowID:      "00000000-0000-4000-8000-000000000110",
		FlowVersion: 1,
		Stages: []flowStageSummary{{
			Position: 1, DatasourceID: "00000000-0000-4000-8000-000000000120",
			DatasourceEngine: "mysql", DatasourceMode: "mysql",
			DatasourceHost: "127.0.0.1", DatasourcePort: 3306,
			DatasourceDatabaseName: dbName, DatasourceIdentityFP: fp,
		}},
	}
	policy := &FrozenReviewPolicy{
		SchemaVersion: reviewPolicySnapshotSchemaVersion,
		Flow:          flowSnap,
		RuleSet: FrozenReviewRuleSet{
			ID: "00000000-0000-4000-8000-000000000130", ConfigHash: ruleHash, Enabled: true,
		},
		PromptTools: []FrozenPromptTool{{
			ID: skillID, Name: "check_where_clause", Engine: "mysql",
			Definition: PromptToolDefinition{
				KnowledgeText: "Ensure every mutation includes a selective predicate.",
				MaxSeverity:   "high", Version: 1,
			},
			ConfigHash: hashutil.SHA256Hex([]byte("skill-hash-1")),
			FindingKey: "skill." + skillID,
			Version:    1,
		}},
		KnowledgeEntries: []FrozenKnowledgeEntry{{
			ID: expID, Name: "advisory_hint", Purpose: "experience",
			ScopeType:    knowledge.ScopeDatasource,
			DatasourceID: "00000000-0000-4000-8000-000000000120",
			DatabaseName: dbName,
			Definition: knowledge.Definition{
				KnowledgeText: "Prefer narrow projections on high-traffic lookups.",
				MaxSeverity:   "low", Version: 1,
			},
			ConfigHash: hashutil.SHA256Hex([]byte("exp-hash-1")),
			FindingKey: "exp." + expID,
			Version:    1,
		}},
	}
	_, flowHash, rHash, toolHash, err := policyIdentityParts(*policy)
	if err != nil {
		t.Fatalf("policyIdentityParts: %v", err)
	}
	canonHash, _, err := canonicalReviewPolicyIdentity(*policy)
	if err != nil {
		t.Fatalf("canonicalReviewPolicyIdentity: %v", err)
	}
	fm := &RecordedFlowMetadata{
		FlowID: flowSnap.FlowID, FlowName: "eval-shard", FlowType: "change", FlowStatus: "active",
		RuleSetID: &policy.RuleSet.ID, FlowVersion: 1,
		Policy: policy, PolicyCanonicalHash: canonHash,
		FlowHash: flowHash, RuleHash: rHash, ToolHash: toolHash,
		Profile: "mysql/mysql",
		Stages: []RecordedStage{{
			ID: "00000000-0000-4000-8000-000000000140", Position: 1,
			DatasourceID: "00000000-0000-4000-8000-000000000120",
			Engine:       "mysql", CompatibilityMode: "mysql",
			Host: "127.0.0.1", Port: 3306, DatabaseName: &dbName, IdentityFP: &fp, Enabled: true,
		}},
	}
	ep := provider.Endpoint{
		ProviderID: "p-eval", Name: "eval-stub", ProviderKind: "openai_compatible",
		BaseURL: "https://eval.example.com/v1", ModelName: "stub", SelectionPriority: 1,
		PrivacyContractHash: provider.PrivacyContractHashForProfile("san"),
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              "eval-key",
		Configuration: map[string]any{
			"system_prompt_profile":              "san",
			provider.ConfigKeyEnableRuleSharding: true,
		},
	}
	runner, err := NewStandaloneEvalRunner(StandaloneEvalConfig{
		Flows:     map[string]*RecordedFlowMetadata{"eval-shard": fm},
		Endpoints: []provider.Endpoint{ep},
		Dial: func(provider.Endpoint) (provider.Client, error) {
			return evalFakeProvider{delay: 5 * time.Millisecond}, nil
		},
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			return evalCatalogStubFactSource{}, func() {}, nil
		},
		DatasourceIdentityProbe: func(context.Context, string, DatasourceTargetInfo) (database.ServerIdentity, error) {
			return database.ServerIdentity{
				EngineFamily: "mysql", ServerVersion: "8.0.40", InstanceMarker: "eval-inst",
				DatabaseName: dbName, LowerCaseTableNames: "0", ConfiguredEndpointID: "127.0.0.1:3306",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewStandaloneEvalRunner: %v", err)
	}
	res, err := runner.RunCase(context.Background(), StandaloneEvalCaseInput{
		FlowKey: "eval-shard", SQL: []byte("UPDATE orders SET status = 1 WHERE id = 1;"),
	})
	if err != nil {
		t.Fatalf("RunCase: %v", err)
	}
	if res.ShardingTelemetry == nil || !res.ShardingTelemetry.ShardingEnabled {
		t.Fatalf("expected enabled ShardingTelemetry, got %+v (state=%s err=%d reason=%s usage=%+v summary=%+v tools=%d ev=%d)", res.ShardingTelemetry, res.State, res.ErrCode, res.FailureReason, res.Usage, res.Summary, len(res.ToolCalls), len(res.Evidence))
	}
	if res.ShardingTelemetry.SkillShardCount != 1 || res.ShardingTelemetry.ExpShardCount != 1 {
		t.Fatalf("unexpected shard counts: %+v", res.ShardingTelemetry)
	}
	if len(res.ShardingTelemetry.ShardLatenciesMS) != 2 || res.ShardingTelemetry.ShardLatenciesMS[0] <= 0 || res.ShardingTelemetry.ShardLatenciesMS[1] <= 0 {
		t.Fatalf("expected positive shard_latencies_ms for both shards, got %v", res.ShardingTelemetry.ShardLatenciesMS)
	}
	if res.Usage.Turns != 2 {
		t.Fatalf("expected 2 model turns (1 skill + 1 exp shard), got %d", res.Usage.Turns)
	}
}
