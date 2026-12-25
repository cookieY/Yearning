package application

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestP0_1_StripMatrixTighteningForRegexDMLAlterAndZeroColCreate(t *testing.T) {
	t.Parallel()

	allBuiltins := make([]agent.SkillInjection, 0, len(deterministicBuiltinSpecs))
	for k := range deterministicBuiltinSpecs {
		allBuiltins = append(allBuiltins, agent.SkillInjection{
			ToolID: "id-" + k, Name: k, FindingKey: k, MaxSeverity: "critical",
		})
	}

	// ALTER TABLE must retain ddl-forbid-across-db-rename.
	alterGroup := provider.AnonymizedGroup{
		GroupID: "g-alter", RepresentativeShape: "kind=ddl op=alter where=true", MetadataContextComplete: true,
		Statistics: map[string]any{"in_value_count_max": int64(0), "max_statement_bytes": int64(128)},
	}
	remAlter, _ := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{alterGroup}, "mysql")
	if !skillKeySet(remAlter)["builtin.ddl-forbid-across-db-rename"] {
		t.Fatal("expected ALTER TABLE to retain builtin.ddl-forbid-across-db-rename")
	}

	// INSERT must retain regex-only DML rules while stripping AST-complete DML rules.
	insertGroup := provider.AnonymizedGroup{
		GroupID: "g-ins", RepresentativeShape: "kind=dml op=insert where=true", MetadataContextComplete: true,
		Statistics: map[string]any{
			"in_value_count_max": int64(0), "max_statement_bytes": int64(128), "values_row_count_max": int64(1),
		},
	}
	remInsert, strippedInsert := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{insertGroup}, "mysql")
	remInsertMap := skillKeySet(remInsert)
	strippedInsertMap := make(map[string]bool, len(strippedInsert))
	for _, k := range strippedInsert {
		strippedInsertMap[k] = true
	}
	for _, keep := range []string{
		"builtin.dml-forbid-subselect",
		"builtin.dml-insert-forbid-null",
		"builtin.dml-insert-explicit-columns",
	} {
		if !remInsertMap[keep] {
			t.Fatalf("expected INSERT batch to retain %s", keep)
		}
	}
	for _, strip := range []string{
		"builtin.dml-require-where",
		"builtin.dml-forbid-limit",
		"builtin.dml-forbid-order-by",
		"builtin.dml-insert-max-batch-rows",
	} {
		if !strippedInsertMap[strip] {
			t.Fatalf("expected INSERT batch to strip %s", strip)
		}
	}

	// UPDATE/DELETE must retain regex-only subselect and where-not-null-literal rules.
	updateGroup := provider.AnonymizedGroup{
		GroupID: "g-upd", RepresentativeShape: "kind=dml op=update where=true", MetadataContextComplete: true,
		Statistics: map[string]any{"in_value_count_max": int64(0), "max_statement_bytes": int64(128)},
	}
	remUpdate, strippedUpdate := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{updateGroup}, "mysql")
	remUpdateMap := skillKeySet(remUpdate)
	strippedUpdateMap := make(map[string]bool, len(strippedUpdate))
	for _, k := range strippedUpdate {
		strippedUpdateMap[k] = true
	}
	for _, keep := range []string{"builtin.dml-forbid-subselect", "builtin.dml-where-not-null-literal"} {
		if !remUpdateMap[keep] {
			t.Fatalf("expected UPDATE batch to retain %s", keep)
		}
	}
	for _, strip := range []string{"builtin.dml-require-where", "builtin.dml-forbid-limit", "builtin.dml-forbid-order-by"} {
		if !strippedUpdateMap[strip] {
			t.Fatalf("expected UPDATE batch to strip %s", strip)
		}
	}

	// Zero-column CREATE TABLE (e.g. LIKE / AS SELECT) must retain column-inspection rules.
	zeroColCreate := provider.AnonymizedGroup{
		GroupID: "g-ct-zero", RepresentativeShape: "kind=ddl op=create where=true", MetadataContextComplete: true,
		Statistics: map[string]any{
			"in_value_count_max": int64(0), "max_statement_bytes": int64(128), "ddl_column_count": int64(0),
		},
	}
	remZero, _ := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{zeroColCreate}, "mysql")
	remZeroMap := skillKeySet(remZero)
	for _, keep := range []string{
		"builtin.ddl-column-default-check",
		"builtin.ddl-column-nullable-check",
		"builtin.ddl-float-double-decimal",
		"builtin.ddl-special-type",
		"builtin.ddl-max-char-length",
		"builtin.ddl-require-column-comments",
	} {
		if !remZeroMap[keep] {
			t.Fatalf("expected zero-col CREATE TABLE to retain %s", keep)
		}
	}
}

func TestP0_1_PreAIFailFastDefersToLLMWhenCustomOrExpPresent(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	runScenario := func(t *testing.T, skills []agent.SkillInjection, entries []*knowledge.Entry, extraFindingKey, extraSeverity string) (*stageOutcome, int64) {
		t.Helper()
		runID := uuid.NewString()
		sqlText := "TRUNCATE TABLE shop.orders;"
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		binding := &stageSchemaBinding{
			defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
		}
		groups := analyzeGroupsForGuardTest(t, "mysql", sqlText)
		for i := range groups {
			groups[i].MetadataContextComplete = true
			groups[i].Objects = []provider.AnonymizedObjectReference{{
				Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok,
			}}
		}
		var calls atomic.Int64
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				calls.Add(1)
				findings := []map[string]any{}
				if extraFindingKey != "" && len(req.AnonymizedStatementGroups) > 0 {
					findings = append(findings, map[string]any{
						"finding_key": extraFindingKey, "category": "governance", "severity": extraSeverity,
						"title": "Extra rule finding", "message": "Triggered extra rule.", "suggestion": "Review.",
						"fingerprint_group_ids": []string{req.AnonymizedStatementGroups[0].GroupID},
						"evidence_ids":          []string{}, "fact_basis": "model_only",
					})
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "Review done.", "findings": findings, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}
		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &shardingFactSource{}, func() {}, nil
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(32768)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		mandatory := map[string]string{}
		for _, sk := range skills {
			mandatory[sk.FindingKey] = agent.EffectiveSkillSeverity(sk.MaxSeverity)
		}
		advisory := map[string]string{}
		for _, e := range entries {
			advisory[e.FindingKey] = e.Definition.EffectiveAdvisorySeverity()
		}
		inj := &injections{
			SkillsByStage:                map[string][]agent.SkillInjection{snap.ID: skills},
			KnowledgeByStage:             map[string][]*knowledge.Entry{snap.ID: entries},
			mandatorySeveritiesByStage:   map[string]map[string]string{snap.ID: mandatory},
			advisoryKnowledgeCapsByStage: map[string]map[string]string{snap.ID: advisory},
			knowledgeScopeComplete:       map[string]bool{snap.ID: true},
		}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
			return sqlText, true, nil
		})
		var captured *stageOutcome
		_, rerr := runner.reviewStageCore(
			ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj, BudgetSettings{Currency: "USD"}, mapper,
			map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			},
		)
		if rerr != nil {
			t.Fatalf("reviewStageCore: %v", rerr)
		}
		return captured, calls.Load()
	}

	truncSkill := agent.SkillInjection{
		ToolID: "t-trunc", Name: "builtin.forbid-truncate", Engine: "all", FindingKey: "builtin.forbid-truncate", MaxSeverity: "critical",
	}

	t.Run("blocking builtin plus custom skill invokes LLM and merges both findings", func(t *testing.T) {
		customKey := "skill.11111111-1111-4111-8111-111111111111"
		customSkill := agent.SkillInjection{
			ToolID: "t-custom", Name: "custom_audit_rule", Engine: "all", FindingKey: customKey, MaxSeverity: "high",
			KnowledgeText: "Always require change ticket tag for truncate.",
		}
		out, calls := runScenario(t, []agent.SkillInjection{truncSkill, customSkill}, nil, customKey, "high")
		if calls != 1 {
			t.Fatalf("expected 1 LLM call when custom skill present, got %d", calls)
		}
		if out.summary["ai_skipped"] == true {
			t.Fatalf("must not mark ai_skipped=true when LLM ran: %+v", out.summary)
		}
		gotKeys := map[string]bool{}
		for _, f := range out.findings {
			gotKeys[f.sourceKey] = true
		}
		if !gotKeys["builtin.forbid-truncate"] || !gotKeys[customKey] {
			t.Fatalf("expected both builtin and custom findings, got %+v", out.findings)
		}
	})

	t.Run("blocking builtin plus knowledge entry invokes LLM and merges both findings", func(t *testing.T) {
		expKey := "exp.22222222-2222-4222-8222-222222222222"
		entry := &knowledge.Entry{
			ID: "e-1", Name: "ops_note", FindingKey: expKey,
			Definition: knowledge.Definition{KnowledgeText: "Notify downstream before truncation.", MaxSeverity: "low"},
		}
		out, calls := runScenario(t, []agent.SkillInjection{truncSkill}, []*knowledge.Entry{entry}, expKey, "low")
		if calls != 1 {
			t.Fatalf("expected 1 LLM call when knowledge entry present, got %d", calls)
		}
		gotKeys := map[string]bool{}
		for _, f := range out.findings {
			gotKeys[f.sourceKey] = true
		}
		if !gotKeys["builtin.forbid-truncate"] || !gotKeys[expKey] {
			t.Fatalf("expected both builtin and exp findings, got %+v", out.findings)
		}
	})

	t.Run("pure builtin blocking still short-circuits with deterministic_blocking_guard", func(t *testing.T) {
		out, calls := runScenario(t, []agent.SkillInjection{truncSkill}, nil, "", "")
		if calls != 0 || out.summary["ai_skip_reason"] != "deterministic_blocking_guard" {
			t.Fatalf("expected 0 calls and deterministic_blocking_guard, got calls=%d summary=%+v", calls, out.summary)
		}
	})
}

func TestP0_1_PassShortCircuitRejectsBlockingFindings(t *testing.T) {
	t.Parallel()
	crypter := newTestCrypterForBatchUnit(t)
	runner := NewAgentRunner(&Services{Crypter: crypter}, AgentDeps{})
	runID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)
	in := stagePlanningInput{
		singleBatchStageInput: singleBatchStageInput{
			run: &persistence.ReviewRunModel{ID: runID}, snap: snap,
			strippedBuiltinCount: 2, outputLocale: "en-US",
		},
		out: &stageOutcome{},
	}
	pre := &stagePreplanState{objectScope: metadataScope{}}
	blk := preAIDeterministicResult{
		findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.forbid-truncate", severity: domain.SeverityCritical}},
	}
	ok, err := runner.tryPreAIDeterministicPassShortCircuit(
		context.Background(), in, pre, blk, nil,
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
		},
	)
	if err != nil || ok {
		t.Fatalf("expected pass short-circuit to refuse blocking findings, got ok=%v err=%v", ok, err)
	}
}

type failingExplainFactSource struct {
	shardingFactSource
}

func (f *failingExplainFactSource) SafeExplain(context.Context, string, string) (map[string]any, error) {
	return nil, errors.New("explain denied")
}

func TestPrehydrateExplainFailureConvergesToPartialNotFailed(t *testing.T) {
	t.Parallel()
	crypter := newTestCrypterForBatchUnit(t)
	mapper := privacy.NewRunMapper()
	scTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	scope := newMetadataScope()
	scope.schemas[scTok] = true
	scope.objects[scTok] = map[string]bool{tbTok: true}
	scope.groups["g-upd"] = true
	var opens atomic.Int64
	facts := &failingExplainFactSource{shardingFactSource: shardingFactSource{openCount: &opens}}
	runner := NewAgentRunner(&Services{Crypter: crypter}, AgentDeps{
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			return facts, func() {}, nil
		},
	})
	binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
	snap := &persistence.StageReviewSnapshotModel{ID: uuid.NewString(), DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql"}
	store := newStageEvidenceStore(runner, "run-exp-fail", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())
	store.requireExplain = true
	store.prehydrateExplainGroups = []provider.AnonymizedGroup{{
		GroupID: "g-upd", RepresentativeShape: "kind=dml op=update where=true", StatementOrdinal: 1,
		StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
		Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
	}}
	if err := store.prehydrate(context.Background(), time.Time{}); err != nil {
		t.Fatalf("prehydrate safe_explain failure must not abort stage with hard error: %v", err)
	}
	h := store.singleBatchHandoff()
	out := &stageOutcome{outcome: "complete"}
	applySingleBatchPrehydrateHandoff(h, out, map[string]string{}, map[string]bool{}, map[string]int64{}, map[string]bool{})
	finalizeStageOutcomeConvergence(out)
	if out.outcome != "partial" || !out.evidenceIncomplete || out.incompleteReason != "tool_execution_failed" {
		t.Fatalf("expected partial/tool_execution_failed convergence, got outcome=%q inc=%v reason=%q", out.outcome, out.evidenceIncomplete, out.incompleteReason)
	}
}
