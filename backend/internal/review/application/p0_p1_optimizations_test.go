package application

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestP0_2_ShardingMinTotalRulesAndPlanHash(t *testing.T) {
	t.Parallel()

	// Default MinTotalRules=0 preserves exact legacy trigger and PlanHash.
	epBase := provider.Endpoint{
		ProviderID: "p1", Name: "san", ProviderKind: "openai_compatible",
		BaseURL: "https://example.com/v1", ModelName: "vigil-4b",
		PrivacyContractHash: provider.PrivacyContractHashSAN,
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              "k",
		Configuration: map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
		},
	}
	epZero := epBase
	epZero.Configuration = map[string]any{
		provider.ConfigKeyEnableRuleSharding:    true,
		provider.ConfigKeyShardingStrategy:      provider.ShardingStrategySemantic,
		provider.ConfigKeyShardingMinTotalRules: float64(0),
	}
	if provider.PlanHash([]provider.Endpoint{epBase}) != provider.PlanHash([]provider.Endpoint{epZero}) {
		t.Fatal("sharding_min_total_rules=0 must keep PlanHash byte-identical to omitted")
	}

	epMin30 := epBase
	epMin30.Configuration = map[string]any{
		provider.ConfigKeyEnableRuleSharding:    true,
		provider.ConfigKeyShardingStrategy:      provider.ShardingStrategySemantic,
		provider.ConfigKeyShardingMinTotalRules: float64(30),
	}
	if provider.PlanHash([]provider.Endpoint{epBase}) == provider.PlanHash([]provider.Endpoint{epMin30}) {
		t.Fatal("sharding_min_total_rules=30 must alter PlanHash")
	}

	// StripDeterministicBuiltinRules=false must preserve PlanHash; true must alter it.
	epStripFalse := epBase
	epStripFalse.Configuration = map[string]any{
		provider.ConfigKeyEnableRuleSharding:             true,
		provider.ConfigKeyShardingStrategy:               provider.ShardingStrategySemantic,
		provider.ConfigKeyStripDeterministicBuiltinRules: false,
	}
	if provider.PlanHash([]provider.Endpoint{epBase}) != provider.PlanHash([]provider.Endpoint{epStripFalse}) {
		t.Fatal("strip_deterministic_builtin_rules=false must keep PlanHash byte-identical")
	}
	epStripTrue := epBase
	epStripTrue.Configuration = map[string]any{
		provider.ConfigKeyEnableRuleSharding:             true,
		provider.ConfigKeyShardingStrategy:               provider.ShardingStrategySemantic,
		provider.ConfigKeyStripDeterministicBuiltinRules: true,
	}
	if provider.PlanHash([]provider.Endpoint{epBase}) == provider.PlanHash([]provider.Endpoint{epStripTrue}) {
		t.Fatal("strip_deterministic_builtin_rules=true must alter PlanHash")
	}

	// Trigger matrix with MinTotalRules=30, SkillShardSize=25, ExpShardSize=20.
	cfg30 := provider.ResolveRuleShardingConfig(epMin30.Configuration)
	if shouldTriggerExclusiveRuleSharding(cfg30, 12, 3) {
		t.Fatal("12 skill + 3 exp (< 30) must stay single-path when min_total=30")
	}
	if !shouldTriggerExclusiveRuleSharding(cfg30, 20, 10) {
		t.Fatal("20 skill + 10 exp (== 30) must trigger sharding when min_total=30")
	}
	if !shouldTriggerExclusiveRuleSharding(cfg30, 26, 0) {
		t.Fatal("26 skill (> skill_shard_size=25) must trigger sharding even when total < 30")
	}
	if !shouldTriggerExclusiveRuleSharding(cfg30, 0, 21) {
		t.Fatal("21 exp (> exp_shard_size=20) must trigger sharding even when total < 30")
	}

	// Provider configuration validation bounds.
	for _, good := range []map[string]any{
		{provider.ConfigKeyShardingMinTotalRules: float64(0)},
		{provider.ConfigKeyShardingMinTotalRules: float64(30)},
		{provider.ConfigKeyShardingMinTotalRules: float64(60)},
		{provider.ConfigKeyStripDeterministicBuiltinRules: true},
		{provider.ConfigKeyStripDeterministicBuiltinRules: false},
		{provider.ConfigKeyEnableStreamLoopBreaker: true},
		{provider.ConfigKeyEnableStreamLoopBreaker: false},
	} {
		if err := ValidateProviderConfiguration(good); err != nil {
			t.Fatalf("expected valid config %+v, got %v", good, err)
		}
	}
	for _, bad := range []map[string]any{
		{provider.ConfigKeyShardingMinTotalRules: float64(-1)},
		{provider.ConfigKeyShardingMinTotalRules: float64(61)},
		{provider.ConfigKeyShardingMinTotalRules: "30"},
		{provider.ConfigKeyStripDeterministicBuiltinRules: "true"},
		{provider.ConfigKeyEnableStreamLoopBreaker: 1},
	} {
		if err := ValidateProviderConfiguration(bad); err == nil {
			t.Fatalf("expected invalid config %+v to fail validation", bad)
		}
	}
}

func TestP0_3_FilterStageKnowledgeAndSubselectGuard(t *testing.T) {
	t.Parallel()

	entries := []*knowledge.Entry{
		{
			ID: "e1", Name: "exp_create_table_autovac", FindingKey: "exp.11111111-1111-4111-8111-111111111111",
			Definition: knowledge.Definition{KnowledgeText: "When running CREATE TABLE with >=6 columns, tune autovacuum."},
		},
		{
			ID: "e2", Name: "exp_update_state_guard", FindingKey: "exp.22222222-2222-4222-8222-222222222222",
			Definition: knowledge.Definition{KnowledgeText: "For UPDATE status transitions, guard the prior state in WHERE."},
		},
		{
			ID: "e3", Name: "exp_select_order_dir", FindingKey: "exp.33333333-3333-4333-8333-333333333333",
			Definition: knowledge.Definition{KnowledgeText: "In SELECT queries with ORDER BY, write ASC or DESC explicitly."},
		},
		{
			ID: "e4", Name: "exp_generic_rich_comment", FindingKey: "exp.44444444-4444-4444-8444-444444444444",
			Definition: knowledge.Definition{KnowledgeText: "Always document units and enums in comments for business attributes."},
		},
		{
			ID: "e5", Name: "exp_cn_create_table", FindingKey: "exp.55555555-5555-4555-8555-555555555555",
			Definition: knowledge.Definition{KnowledgeText: "\u5efa\u8868\u65f6\u5efa\u8bae\u4f7f\u7528 DECIMAL \u5b58\u50a8\u8d39\u7387\u3002"},
		},
	}

	// Pure UPDATE batch keeps e2 (update) and e4 (generic/fail-open), skips CREATE/SELECT.
	updateGroups := []provider.AnonymizedGroup{
		{GroupID: "g1", RepresentativeShape: "kind=dml op=update where=true"},
	}
	gotUpdate := filterStageKnowledge(entries, updateGroups)
	gotIDs := make(map[string]bool, len(gotUpdate))
	for _, e := range gotUpdate {
		gotIDs[e.ID] = true
	}
	if !gotIDs["e2"] || !gotIDs["e4"] || gotIDs["e1"] || gotIDs["e3"] || gotIDs["e5"] {
		t.Fatalf("unexpected filtered knowledge for pure UPDATE: %v", gotIDs)
	}

	// INSERT with embedded subselect must retain SELECT-only <exp> (e3).
	insertSubselect := []provider.AnonymizedGroup{
		{
			GroupID:             "g1",
			RepresentativeShape: "kind=dml op=insert where=true",
			Statistics:          map[string]any{"dml_has_subselect": true},
		},
	}
	gotSub := filterStageKnowledge(entries, insertSubselect)
	subIDs := make(map[string]bool, len(gotSub))
	for _, e := range gotSub {
		subIDs[e.ID] = true
	}
	if !subIDs["e3"] || !subIDs["e4"] {
		t.Fatalf("expected INSERT...SELECT to preserve SELECT-only exp e3 and generic e4, got %v", subIDs)
	}

	// Unknown operation fails open and keeps all entries.
	unknownGroups := []provider.AnonymizedGroup{
		{GroupID: "g1", RepresentativeShape: "kind=ddl op=rename where=true"},
	}
	if got := filterStageKnowledge(entries, unknownGroups); len(got) != len(entries) {
		t.Fatalf("expected fail-open keeping all %d entries on unknown op, got %d", len(entries), len(got))
	}
}

func TestP0_1_BuiltinStrippingMatrixAndExemptionScoping(t *testing.T) {
	t.Parallel()

	allBuiltins := make([]agent.SkillInjection, 0, len(deterministicBuiltinSpecs))
	for k := range deterministicBuiltinSpecs {
		allBuiltins = append(allBuiltins, agent.SkillInjection{
			ToolID: "id-" + k, Name: k, FindingKey: k, MaxSeverity: "critical",
		})
	}

	createGroup := provider.AnonymizedGroup{
		GroupID:                 "g-create",
		RepresentativeShape:     "kind=ddl op=create where=true",
		MetadataContextComplete: true,
		Statistics: map[string]any{
			"in_value_count_max":               int64(0),
			"max_statement_bytes":              int64(256),
			"ddl_has_primary_key":              true,
			"ddl_pk_is_integer":                true,
			"ddl_pk_named_id":                  true,
			"ddl_table_name_length":            int64(8),
			"ddl_table_identifier_not_keyword": true,
			"ddl_index_unnamed_count":          int64(0),
		},
	}

	// 1. Clean single CREATE TABLE (MySQL): all 45 Tier A + Tier B rules strip, exactly 5 Tier C remain.
	rem, stripped := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{createGroup}, "mysql")
	if len(stripped) != 45 || len(rem) != 5 {
		t.Fatalf("expected 45 stripped and 5 Tier-C remaining on clean CREATE TABLE, got stripped=%d rem=%d", len(stripped), len(rem))
	}
	tierC := map[string]bool{
		"builtin.ddl-forbid-duplicate-index":   true,
		"builtin.dml-require-indexed-where":    true,
		"builtin.ddl-implicit-type-conversion": true,
		"builtin.max-affect-rows":              true,
		"builtin.ddl-max-affect-rows":          true,
	}
	for _, sk := range rem {
		if !tierC[sk.FindingKey] {
			t.Fatalf("unexpected non-Tier-C rule remaining: %s", sk.FindingKey)
		}
	}

	// 2. ALTER TABLE batch must retain all 12 Tier B rules + CREATE-only Tier A rules.
	alterGroup := provider.AnonymizedGroup{
		GroupID:                 "g-alter",
		RepresentativeShape:     "kind=ddl op=alter where=true",
		MetadataContextComplete: true,
		Statistics: map[string]any{
			"in_value_count_max":  int64(0),
			"max_statement_bytes": int64(128),
		},
	}
	remAlter, _ := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{alterGroup}, "mysql")
	remAlterMap := skillKeySet(remAlter)
	for _, mustKeep := range []string{
		"builtin.ddl-column-default-check",
		"builtin.ddl-column-nullable-check",
		"builtin.ddl-float-double-decimal",
		"builtin.ddl-max-index-count",
		"builtin.ddl-forbid-unnamed-index",
		"builtin.ddl-forbid-duplicate-index",
	} {
		if !remAlterMap[mustKeep] {
			t.Fatalf("expected %s retained on ALTER TABLE batch", mustKeep)
		}
	}

	// 3. PG multi-CREATE TABLE must retain table/column comment rules due to stage-wide PG comment counting.
	remPGMulti, _ := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{createGroup, createGroup}, "postgresql")
	remPGMap := skillKeySet(remPGMulti)
	if !remPGMap["builtin.ddl-require-table-comment"] || !remPGMap["builtin.ddl-require-column-comments"] {
		t.Fatal("expected PG multi-CREATE TABLE to retain table/column comment rules")
	}

	// 4. Incomplete metadataContextComplete fails open and strips zero rules.
	incompleteGroup := createGroup
	incompleteGroup.MetadataContextComplete = false
	remInc, strippedInc := partitionDeterministicStrippedSkills(allBuiltins, []provider.AnonymizedGroup{incompleteGroup}, "mysql")
	if len(strippedInc) != 0 || len(remInc) != len(allBuiltins) {
		t.Fatalf("expected 0 stripped when metadata_context_complete=false, got stripped=%d", len(strippedInc))
	}

	// 5. Operation-scoped exemption protection:
	// CONCURRENTLY index exemption must NOT disable DROP DATABASE or DML require-where guards!
	concurExempt := agent.SkillInjection{
		ToolID: "ex-idx", Name: "opx_pg_concur_idx", FindingKey: "skill.ex-idx", MaxSeverity: "critical",
		KnowledgeText: "Operational context exemption: CREATE INDEX may omit CONCURRENTLY when approved in maintenance window.",
	}
	bypassIdx := computeExemptionBypassedBuiltins(append(append([]agent.SkillInjection(nil), allBuiltins...), concurExempt))
	if bypassIdx["builtin.ddl-forbid-drop-database"] || bypassIdx["builtin.dml-require-where"] || bypassIdx["builtin.forbid-truncate"] {
		t.Fatalf("CREATE INDEX exemption must not bypass DROP/TRUNCATE/DML guards: %v", bypassIdx)
	}
	if !bypassIdx["builtin.ddl-multi-ddl"] {
		t.Fatalf("expected CREATE INDEX exemption to bypass ddl-multi-ddl: %v", bypassIdx)
	}

	// Cold archive exemption (RENAME, DROP, TRUNCATE, DELETE) must bypass DROP TABLE in BOTH stripping and deterministic guard.
	coldExempt := agent.SkillInjection{
		ToolID: "ex-cold", Name: "opx_cold_arc", FindingKey: "skill.ex-cold", MaxSeverity: "critical",
		KnowledgeText: "Operational context exemption: allow DROP TABLE, TRUNCATE, RENAME, DELETE on _archived tables during maintenance window.",
	}
	skillsWithCold := append(append([]agent.SkillInjection(nil), allBuiltins...), coldExempt)
	dropGroup := provider.AnonymizedGroup{
		GroupID:                 "g-drop",
		RepresentativeShape:     "kind=ddl op=drop where=true",
		MetadataContextComplete: true,
		Statistics: map[string]any{
			"in_value_count_max":  int64(0),
			"max_statement_bytes": int64(48),
			"ddl_drop_target":     "table",
		},
	}
	remCold, _ := partitionDeterministicStrippedSkills(skillsWithCold, []provider.AnonymizedGroup{dropGroup}, "mysql")
	if !skillKeySet(remCold)["builtin.ddl-forbid-drop-table"] {
		t.Fatal("expected builtin.ddl-forbid-drop-table retained in LLM rules when cold-archive DROP exemption is active")
	}
	outGuard := &stageOutcome{}
	added := appendDeterministicBuiltinFindingsWithExplain(outGuard, skillsWithCold, []provider.AnonymizedGroup{dropGroup}, nil, "mysql", "en-US", nil)
	if added != 0 {
		t.Fatalf("expected deterministic guard to defer bypassed DROP TABLE to LLM, got %d findings: %+v", added, outGuard.findings)
	}
}

func TestP1_1_WireUUIDProjection_BijectiveAndDeterministic(t *testing.T) {
	t.Parallel()

	g1 := provider.AnonymizedGroup{
		GroupID:                     uuid.NewString(),
		RepresentativeShape:         "kind=dml op=update where=true",
		RepresentativeAnonymizedSQL: "UPDATE orders SET status = 'done' WHERE id = 1",
		StatementOrdinal:            1,
		StatementOrdinalRanges:      []provider.StatementOrdinalRange{{Start: 1, End: 1}},
	}
	g2 := provider.AnonymizedGroup{
		GroupID:                     uuid.NewString(),
		RepresentativeShape:         "kind=dml op=update where=true",
		RepresentativeAnonymizedSQL: "UPDATE orders SET status = 'done' WHERE id = 1",
		StatementOrdinal:            1,
		StatementOrdinalRanges:      []provider.StatementOrdinalRange{{Start: 1, End: 1}},
	}
	ev1 := provider.NormalizedEvidenceRef{
		EvidenceID: uuid.NewString(),
		FactKind:   "safe_explain",
		Fact:       map[string]any{"group_id": g1.GroupID, "estimated_rows": float64(42)},
	}

	// Run 1 with random internal UUIDs.
	p1 := newWireUUIDProjector("")
	req1 := p1.ProjectRequest(provider.Request{
		RequestSchemaVersion:      1,
		ReviewRunID:               uuid.NewString(),
		EngineProfile:             "mysql/mysql",
		AnonymizedStatementGroups: []provider.AnonymizedGroup{g1, g2},
		NormalizedEvidence:        []provider.NormalizedEvidenceRef{ev1},
	})

	// Run 2 with completely different random internal UUIDs for the exact same SQL & evidence.
	g1b := g1
	g1b.GroupID = uuid.NewString()
	g2b := g2
	g2b.GroupID = uuid.NewString()
	ev1b := ev1
	ev1b.EvidenceID = uuid.NewString()
	ev1b.Fact = map[string]any{"group_id": g1b.GroupID, "estimated_rows": float64(42)}

	p2 := newWireUUIDProjector("")
	req2 := p2.ProjectRequest(provider.Request{
		RequestSchemaVersion:      1,
		ReviewRunID:               uuid.NewString(),
		EngineProfile:             "mysql/mysql",
		AnonymizedStatementGroups: []provider.AnonymizedGroup{g1b, g2b},
		NormalizedEvidence:        []provider.NormalizedEvidenceRef{ev1b},
	})

	// Wire IDs must be valid RFC 4122 UUIDv4, deterministic across runs, and bijective (g1 != g2 via salt).
	for _, id := range []string{req1.ReviewRunID, req1.AnonymizedStatementGroups[0].GroupID, req1.AnonymizedStatementGroups[1].GroupID, req1.NormalizedEvidence[0].EvidenceID} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
			t.Fatalf("expected valid RFC 4122 UUIDv4, got %q (err=%v ver=%v var=%v)", id, err, parsed.Version(), parsed.Variant())
		}
	}
	if req1.ReviewRunID != req2.ReviewRunID ||
		req1.AnonymizedStatementGroups[0].GroupID != req2.AnonymizedStatementGroups[0].GroupID ||
		req1.AnonymizedStatementGroups[1].GroupID != req2.AnonymizedStatementGroups[1].GroupID ||
		req1.NormalizedEvidence[0].EvidenceID != req2.NormalizedEvidence[0].EvidenceID {
		t.Fatalf("expected byte-identical projected wire UUIDs across independent runs:\nrun1=%+v\nrun2=%+v", req1, req2)
	}
	if req1.AnonymizedStatementGroups[0].GroupID == req1.AnonymizedStatementGroups[1].GroupID {
		t.Fatal("expected collision salt to keep duplicate-content groups strictly bijective")
	}
	// Embedded safe_explain fact["group_id"] must match projected group_id.
	if gotFGID, _ := req1.NormalizedEvidence[0].Fact["group_id"].(string); gotFGID != req1.AnonymizedStatementGroups[0].GroupID {
		t.Fatalf("safe_explain fact[group_id]=%q != projected group_id=%q", gotFGID, req1.AnonymizedStatementGroups[0].GroupID)
	}

	// RestoreResponse must map wire UUIDs back to internal UUIDs and leave fabricated UUIDs untouched.
	fabricated := "99999999-9999-4999-8999-999999999999"
	resp := &provider.Response{
		SchemaVersion: 1,
		ReviewRunID:   req1.ReviewRunID,
		Outcome:       "complete",
		Findings: []provider.Finding{{
			FindingKey:          "skill.test",
			FingerprintGroupIDs: []string{req1.AnonymizedStatementGroups[0].GroupID, fabricated},
			EvidenceIDs:         []string{req1.NormalizedEvidence[0].EvidenceID, fabricated},
			FactBasis:           "evidence",
		}},
		ToolRequests: []provider.ToolRequest{{
			ToolCallID: uuid.NewString(),
			ToolName:   "safe_explain",
			Arguments:  map[string]any{"group_id": req1.AnonymizedStatementGroups[1].GroupID},
		}},
	}
	p1.RestoreResponse(resp)
	if resp.ReviewRunID != p1.origRunID {
		t.Fatalf("expected restored ReviewRunID %q, got %q", p1.origRunID, resp.ReviewRunID)
	}
	if resp.Findings[0].FingerprintGroupIDs[0] != g1.GroupID || resp.Findings[0].FingerprintGroupIDs[1] != fabricated {
		t.Fatalf("unexpected restored FingerprintGroupIDs: %v", resp.Findings[0].FingerprintGroupIDs)
	}
	if resp.Findings[0].EvidenceIDs[0] != ev1.EvidenceID || resp.Findings[0].EvidenceIDs[1] != fabricated {
		t.Fatalf("unexpected restored EvidenceIDs: %v", resp.Findings[0].EvidenceIDs)
	}
	if resp.ToolRequests[0].Arguments["group_id"] != g2.GroupID {
		t.Fatalf("expected restored tool request group_id %q, got %v", g2.GroupID, resp.ToolRequests[0].Arguments["group_id"])
	}
}

type funcProviderClient struct {
	fn func(context.Context, provider.Request) (provider.CallOutcome, error)
}

func (f funcProviderClient) ValidateConfiguration(context.Context) error { return nil }
func (f funcProviderClient) NegotiateOutputMode(context.Context) (string, error) {
	return provider.OutputModeJSONSchema, nil
}
func (f funcProviderClient) Health(context.Context) error { return nil }
func (f funcProviderClient) ReviewStructured(ctx context.Context, req provider.Request) (provider.CallOutcome, error) {
	return f.fn(ctx, req)
}

func TestP1_2_OrchestratorSingleBatchRepetitionFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	runID := uuid.NewString()
	groupID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)
	snapID := snap.ID

	var calls atomic.Int32
	ep := provider.Endpoint{
		ProviderID: "p-fb", Name: "san", ProviderKind: "openai_compatible",
		BaseURL: "https://example.com/v1", ModelName: "vigil-4b",
		PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
		APIKey:        "k",
		Configuration: map[string]any{"system_prompt_profile": "san"},
	}
	chain, err := provider.NewChain([]provider.Endpoint{ep}, func(provider.Endpoint) (provider.Client, error) {
		return funcProviderClient{
			fn: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				n := calls.Add(1)
				if n == 1 {
					return provider.CallOutcome{}, provider.ErrRepetitionLoopAborted
				}
				return provider.CallOutcome{
					Response: &provider.Response{
						SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete",
						Summary: "ok after fallback", Findings: []provider.Finding{}, ToolRequests: []provider.ToolRequest{},
					},
					Usage: provider.Usage{InputTokens: 100, OutputTokens: 20},
				}, nil
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &Services{DB: db, Crypter: crypter}
	runner := NewAgentRunner(svc, AgentDeps{
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			return &shardingFactSource{}, func() {}, nil
		},
	})

	mapper := privacy.NewRunMapper()
	schemaTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tableTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	group := provider.AnonymizedGroup{
		GroupID: groupID, RepresentativeShape: "kind=dml op=update where=true",
		RepresentativeAnonymizedSQL: "UPDATE orders SET state = 'paid' WHERE id = 1",
		MetadataContextComplete:     true, StatementCount: 1, StatementOrdinal: 1,
		StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
		Objects: []provider.AnonymizedObjectReference{
			{Kind: "table", Token: tableTok, SchemaToken: schemaTok, Relation: "target", StatementOrdinal: 1, StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}}},
		},
	}
	binding := &stageSchemaBinding{
		defensible: true, defaultSchemaSet: true, defaultSchemaName: "shop",
		schemas: map[string]bool{"shop": true},
	}
	stageCtx := withRepresentativeSQLResolver(ctx, func(rid, gid string) (string, bool, error) {
		return "UPDATE orders SET state = 'paid' WHERE id = 1", true, nil
	})
	skills := []agent.SkillInjection{
		{ToolID: "t1", Name: "custom.r1", FindingKey: "skill.r1", Engine: "all", MaxSeverity: "high", KnowledgeText: "Check rule 1 on UPDATE"},
		{ToolID: "t2", Name: "custom.r2", FindingKey: "skill.r2", Engine: "all", MaxSeverity: "high", KnowledgeText: "Check rule 2 on UPDATE"},
	}
	inj := &injections{
		SkillsByStage:                map[string][]agent.SkillInjection{snapID: skills},
		KnowledgeByStage:             map[string][]*knowledge.Entry{},
		mandatorySeveritiesByStage:   map[string]map[string]string{snapID: {"skill.r1": "high", "skill.r2": "high"}},
		advisoryKnowledgeCapsByStage: map[string]map[string]string{snapID: {}},
		knowledgeScopeComplete:       map[string]bool{snapID: true},
	}
	var committed *stageOutcome
	outcome, err := runner.reviewStageCore(
		stageCtx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, nil, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return []provider.AnonymizedGroup{group}, nil },
		func(_ context.Context, out *stageOutcome) error {
			committed = out
			return nil
		},
	)
	if err != nil {
		t.Fatalf("expected repetition fallback to recover stage, got err=%v", err)
	}
	if outcome != "partial" && outcome != "complete" {
		t.Fatalf("unexpected outcome %q", outcome)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 1 aborted single-batch + 2 split shards (3 calls), got %d calls", calls.Load())
	}
	if committed == nil || committed.summary["repetition_loop_aborted"] != true || committed.summary["repetition_loop_fallback_used"] != true {
		t.Fatalf("expected repetition fallback telemetry in summary, got %+v", committed)
	}
	if tel, ok := committed.summary["rule_sharding"].(*RuleShardingTelemetry); !ok || tel == nil || tel.SkillShardCount != 2 {
		t.Fatalf("expected 2 skill shards in fallback telemetry, got %+v", committed.summary["rule_sharding"])
	}

	// Default (non-SAN) endpoint without context_window: fallback must compile policy and must not stack a 2nd shard retry.
	var defaultCalls atomic.Int32
	var sawCompiledSkills atomic.Int32
	epDefault := provider.Endpoint{
		ProviderID: "p-fb-def", Name: "default-ep", ProviderKind: "openai_compatible",
		BaseURL: "https://example.com/v1", ModelName: "gpt-test",
		PrivacyContractHash: provider.PrivacyContractHash, OutputSchemaHash: provider.OutputSchemaHash,
		APIKey: "k",
		Configuration: map[string]any{
			provider.ConfigKeyEnableStreamLoopBreaker: true,
		},
	}
	chainDefault, err := provider.NewChain([]provider.Endpoint{epDefault}, func(provider.Endpoint) (provider.Client, error) {
		return funcProviderClient{
			fn: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				n := defaultCalls.Add(1)
				if n == 1 {
					return provider.CallOutcome{}, provider.ErrRepetitionLoopAborted
				}
				if strings.Contains(req.SystemPrompt, "skill.r1") || strings.Contains(req.SystemPrompt, "skill.r2") {
					sawCompiledSkills.Add(1)
				}
				return provider.CallOutcome{
					Response: &provider.Response{
						SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete",
						Summary: "default ok", Findings: []provider.Finding{}, ToolRequests: []provider.ToolRequest{},
					},
					Usage: provider.Usage{InputTokens: 50, OutputTokens: 10},
				}, nil
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.reviewStageCore(
		stageCtx, db, &persistence.ReviewRunModel{ID: runID}, snap, chainDefault, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, nil, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return []provider.AnonymizedGroup{group}, nil },
		func(_ context.Context, _ *stageOutcome) error { return nil },
	); err != nil {
		t.Fatalf("expected default-profile fallback to compile policy and succeed, got %v", err)
	}
	if defaultCalls.Load() != 3 || sawCompiledSkills.Load() != 2 {
		t.Fatalf("expected default fallback to run 2 compiled shards (3 total calls), got calls=%d compiled=%d", defaultCalls.Load(), sawCompiledSkills.Load())
	}

	// Verify disableRepetitionRetry prevents retry stacking when fallback shards also abort.
	var abortCalls atomic.Int32
	chainAlwaysAbort, err := provider.NewChain([]provider.Endpoint{ep}, func(provider.Endpoint) (provider.Client, error) {
		return funcProviderClient{
			fn: func(_ context.Context, _ provider.Request) (provider.CallOutcome, error) {
				abortCalls.Add(1)
				return provider.CallOutcome{}, provider.ErrRepetitionLoopAborted
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.reviewStageCore(
		stageCtx, db, &persistence.ReviewRunModel{ID: runID}, snap, chainAlwaysAbort, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, nil, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return []provider.AnonymizedGroup{group}, nil },
		func(_ context.Context, _ *stageOutcome) error { return nil },
	); err == nil {
		t.Fatal("expected persistent repetition abort to fail cleanly")
	}
	if abortCalls.Load() > 3 {
		t.Fatalf("expected no retry stacking inside fallback shards (<=3 calls total), got %d calls", abortCalls.Load())
	}
}

func TestP0_1_EmptyRulesDeterministicPassShortCircuit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)
	runID := uuid.NewString()
	groupID := uuid.NewString()
	snap := newTestFrozenStageSnapshot(t, crypter, runID)
	snapID := snap.ID

	var llmCalls atomic.Int32
	ep := provider.Endpoint{
		ProviderID: "p-strip-pass", Name: "san", ProviderKind: "openai_compatible",
		BaseURL: "https://example.com/v1", ModelName: "vigil-4b",
		PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash,
		APIKey: "k",
		Configuration: map[string]any{
			"system_prompt_profile":                          "san",
			provider.ConfigKeyStripDeterministicBuiltinRules: true,
		},
	}
	chain, err := provider.NewChain([]provider.Endpoint{ep}, func(provider.Endpoint) (provider.Client, error) {
		return funcProviderClient{
			fn: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				llmCalls.Add(1)
				return provider.CallOutcome{
					Response: &provider.Response{
						SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete",
						Summary: "llm ran", Findings: []provider.Finding{}, ToolRequests: []provider.ToolRequest{},
					},
					Usage: provider.Usage{InputTokens: 10, OutputTokens: 5},
				}, nil
			},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	mapper := privacy.NewRunMapper()
	schemaTok, _ := mapper.Token(privacy.KindSchema, "shop")
	tableTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
	group := provider.AnonymizedGroup{
		GroupID: groupID, RepresentativeShape: "kind=dml op=update where=true",
		RepresentativeAnonymizedSQL: "UPDATE orders SET state = 'paid' WHERE id = 1",
		MetadataContextComplete:     true, StatementCount: 1, StatementOrdinal: 1,
		StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
		Objects: []provider.AnonymizedObjectReference{
			{Kind: "table", Token: tableTok, SchemaToken: schemaTok, Relation: "target", StatementOrdinal: 1, StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}}},
		},
		Statistics: map[string]any{
			"in_value_count_max":  int64(0),
			"max_statement_bytes": int64(48),
			"unbounded_mutation":  false,
			"dml_has_limit":       false,
			"dml_has_order_by":    false,
			"dml_has_subselect":   false,
			"where_literal_null":  false,
		},
	}
	binding := &stageSchemaBinding{
		defensible: true, defaultSchemaSet: true, defaultSchemaName: "shop",
		schemas: map[string]bool{"shop": true},
	}
	stageCtx := withRepresentativeSQLResolver(ctx, func(rid, gid string) (string, bool, error) {
		return "UPDATE orders SET state = 'paid' WHERE id = 1", true, nil
	})
	skills := []agent.SkillInjection{
		{ToolID: "t1", Name: "builtin.dml-require-where", FindingKey: "builtin.dml-require-where", Engine: "all", MaxSeverity: "critical"},
		{ToolID: "t2", Name: "builtin.dml-forbid-limit", FindingKey: "builtin.dml-forbid-limit", Engine: "mysql", MaxSeverity: "critical"},
	}
	inj := &injections{
		SkillsByStage:                map[string][]agent.SkillInjection{snapID: skills},
		KnowledgeByStage:             map[string][]*knowledge.Entry{},
		mandatorySeveritiesByStage:   map[string]map[string]string{snapID: {"builtin.dml-require-where": "critical", "builtin.dml-forbid-limit": "critical"}},
		advisoryKnowledgeCapsByStage: map[string]map[string]string{snapID: {}},
		knowledgeScopeComplete:       map[string]bool{snapID: true},
	}

	// Positive: all stripped + prehydrated observed + ValidityValid => 0 LLM calls, deterministic pass.
	svc := &Services{DB: db, Crypter: crypter}
	runner := NewAgentRunner(svc, AgentDeps{
		FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
			return &shardingFactSource{}, func() {}, nil
		},
	})
	var committed *stageOutcome
	outcome, err := runner.reviewStageCore(
		stageCtx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": "valid"}, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return []provider.AnonymizedGroup{group}, nil },
		func(_ context.Context, out *stageOutcome) error {
			committed = out
			return nil
		},
	)
	if err != nil {
		t.Fatalf("expected deterministic pass short-circuit to succeed, got %v", err)
	}
	if outcome != "complete" || llmCalls.Load() != 0 {
		t.Fatalf("expected complete with 0 LLM calls, got outcome=%q calls=%d", outcome, llmCalls.Load())
	}
	if committed == nil || committed.summary["ai_skip_reason"] != "deterministic_rules_only_passed" || committed.summary["stripped_builtin_count"] != 2 {
		t.Fatalf("unexpected short-circuit summary: %+v", committed)
	}

	// Negative: ValidityUnknown must NOT skip LLM.
	llmCalls.Store(0)
	_, err = runner.reviewStageCore(
		stageCtx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
		BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityUnknown}, nil, nil, nil
		},
		func(string) ([]provider.AnonymizedGroup, error) { return []provider.AnonymizedGroup{group}, nil },
		func(_ context.Context, _ *stageOutcome) error { return nil },
	)
	if err != nil {
		t.Fatalf("unexpected error on ValidityUnknown fallback: %v", err)
	}
	if llmCalls.Load() == 0 {
		t.Fatal("expected ValidityUnknown to prevent deterministic pass short-circuit and invoke LLM")
	}

	// Regression for Finding #1: preRes.findings (non-blocking) must be preserved, and soft prehydration evidenceIncomplete must block short-circuit.
	softStore := newStageEvidenceStore(runner, runID, snap, FrozenDatasourceTarget{}, binding, mapper, metadataScope{}, agent.DefaultRuntimeBudget())
	softStore.evidenceIncomplete = true
	softPre := &stagePreplanState{prehydratedStore: softStore, objectScope: metadataScope{}}
	softIn := stagePlanningInput{
		singleBatchStageInput: singleBatchStageInput{
			run: &persistence.ReviewRunModel{ID: runID}, snap: snap, chain: chain,
			groups: []provider.AnonymizedGroup{group}, stageSkills: skills, strippedBuiltinCount: 2,
			outputLocale: "en-US",
		},
		out: &stageOutcome{},
	}
	if ok, err := runner.tryPreAIDeterministicPassShortCircuit(
		stageCtx, softIn, softPre, preAIDeterministicResult{}, nil,
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, nil, nil
		},
	); err != nil || ok {
		t.Fatalf("expected soft prehydration evidenceIncomplete to block short-circuit, got ok=%v err=%v", ok, err)
	}

	nonBlockingIn := softIn
	nonBlockingIn.out = &stageOutcome{}
	cleanPre := &stagePreplanState{objectScope: metadataScope{}}
	nbFinding := mappedFinding{cause: "policy_finding", sourceKey: "builtin.ddl-require-table-comment", groupID: groupID, severity: "medium", title: "comment"}
	if ok, err := runner.tryPreAIDeterministicPassShortCircuit(
		stageCtx, nonBlockingIn, cleanPre, preAIDeterministicResult{findings: []mappedFinding{nbFinding}}, nil,
		func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": "valid"}, nil
		},
	); err != nil || !ok {
		t.Fatalf("expected short-circuit preserving non-blocking finding, got ok=%v err=%v", ok, err)
	}
	if len(nonBlockingIn.out.findings) != 1 || nonBlockingIn.out.findings[0].sourceKey != nbFinding.sourceKey {
		t.Fatalf("expected non-blocking deterministic finding preserved on short-circuit, got %+v", nonBlockingIn.out.findings)
	}
	if strings.Contains(nonBlockingIn.out.acceptedSummary, "no violations found") {
		t.Fatalf("must not emit zero-violation summary when non-blocking finding is present: %q", nonBlockingIn.out.acceptedSummary)
	}
}
