package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"gorm.io/gorm"
)

func makeTestSkill(idx int) agent.SkillInjection {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", idx)
	return agent.SkillInjection{
		ToolID:        id,
		FindingKey:    "skill." + id,
		Name:          fmt.Sprintf("Skill Rule %02d", idx),
		MaxSeverity:   "high",
		KnowledgeText: fmt.Sprintf("check rule %02d", idx),
	}
}

func makeTestKnowledge(idx int, maxSev string) *knowledge.Entry {
	id := fmt.Sprintf("10000000-0000-4000-8000-%012d", idx)
	return &knowledge.Entry{
		ID:         id,
		FindingKey: "exp." + id,
		Name:       fmt.Sprintf("Exp Advisory %02d", idx),
		Definition: knowledge.Definition{
			MaxSeverity:   maxSev,
			KnowledgeText: fmt.Sprintf("advisory guidance %02d", idx),
		},
	}
}

func TestRuleSharding_TriggerAndLowDensityBypass(t *testing.T) {
	disabled := provider.ResolveRuleShardingConfig(nil)
	if shouldTriggerExclusiveRuleSharding(disabled, 60, 20) {
		t.Fatal("disabled config must never trigger sharding")
	}
	enabled := provider.ResolveRuleShardingConfig(map[string]any{
		provider.ConfigKeyEnableRuleSharding: true,
	})
	if shouldTriggerExclusiveRuleSharding(enabled, 25, 0) {
		t.Fatal("25 skills with 0 exp must bypass sharding")
	}
	if shouldTriggerExclusiveRuleSharding(enabled, 0, 20) {
		t.Fatal("0 skills with 20 exp must bypass sharding")
	}
	if !shouldTriggerExclusiveRuleSharding(enabled, 26, 0) {
		t.Fatal("26 skills (>25) must trigger sharding")
	}
	if !shouldTriggerExclusiveRuleSharding(enabled, 1, 1) {
		t.Fatal("mixed skills+exp must trigger sharding to isolate <exp>")
	}
	if !shouldTriggerExclusiveRuleSharding(enabled, 0, 21) {
		t.Fatal("21 exp (>20) must trigger sharding")
	}
}

func TestRuleSharding_HighDensityDisjointDeterministicPartition(t *testing.T) {
	skills := make([]agent.SkillInjection, 0, 55)
	for i := 55; i >= 1; i-- {
		skills = append(skills, makeTestSkill(i))
	}
	exps := make([]*knowledge.Entry, 0, 12)
	for i := 12; i >= 1; i-- {
		exps = append(exps, makeTestKnowledge(i, "medium"))
	}
	cfg := provider.ResolveRuleShardingConfig(map[string]any{
		provider.ConfigKeyEnableRuleSharding: true,
		provider.ConfigKeySkillShardSize:     float64(25),
		provider.ConfigKeyExpShardSize:       float64(20),
	})

	batches1, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, skills, skills, exps, exps, nil)
	if err != nil {
		t.Fatalf("planExclusiveRuleBatches failed: %v", err)
	}
	// Reverse inputs to verify 100% deterministic ordering.
	revSkills := make([]agent.SkillInjection, len(skills))
	for i := range skills {
		revSkills[len(skills)-1-i] = skills[i]
	}
	revExps := make([]*knowledge.Entry, len(exps))
	for i := range exps {
		revExps[len(exps)-1-i] = exps[i]
	}
	batches2, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, revSkills, revSkills, revExps, revExps, nil)
	if err != nil {
		t.Fatalf("second planExclusiveRuleBatches failed: %v", err)
	}

	skillShards, expShards := 0, 0
	seenSkills := map[string]int{}
	seenExps := map[string]int{}
	for i, b := range batches1 {
		b2 := batches2[i]
		if b.shardKind != b2.shardKind || len(b.rawSkills) != len(b2.rawSkills) || len(b.rawKnowledge) != len(b2.rawKnowledge) {
			t.Fatalf("shard %d not deterministic across input order", i)
		}
		if b.shardKind == ruleShardSkill {
			skillShards++
			if len(b.rawKnowledge) != 0 || len(b.rawSkills) > 25 {
				t.Fatalf("skill shard %d invalid: skills=%d exp=%d", i, len(b.rawSkills), len(b.rawKnowledge))
			}
			for j, sk := range b.rawSkills {
				if sk.FindingKey != b2.rawSkills[j].FindingKey {
					t.Fatalf("skill key ordering mismatch at shard %d idx %d", i, j)
				}
				seenSkills[sk.FindingKey]++
			}
		} else if b.shardKind == ruleShardExp {
			expShards++
			if len(b.rawSkills) != 0 || len(b.rawKnowledge) > 20 {
				t.Fatalf("exp shard %d invalid: skills=%d exp=%d", i, len(b.rawSkills), len(b.rawKnowledge))
			}
			for j, e := range b.rawKnowledge {
				if e.FindingKey != b2.rawKnowledge[j].FindingKey {
					t.Fatalf("exp key ordering mismatch at shard %d idx %d", i, j)
				}
				seenExps[e.FindingKey]++
			}
		}
	}
	if skillShards != 3 || expShards != 1 {
		t.Fatalf("expected 3 skill shards + 1 exp shard, got %d + %d", skillShards, expShards)
	}
	if len(seenSkills) != 55 || len(seenExps) != 12 {
		t.Fatalf("incomplete partition: skills=%d exp=%d", len(seenSkills), len(seenExps))
	}
	for k, cnt := range seenSkills {
		if cnt != 1 {
			t.Fatalf("skill %s duplicated (%d times)", k, cnt)
		}
	}
	for k, cnt := range seenExps {
		if cnt != 1 {
			t.Fatalf("exp %s duplicated (%d times)", k, cnt)
		}
	}
}

func TestRuleSharding_AntiBleedClampDedupAndLocalizedSummary(t *testing.T) {
	sk1 := makeTestSkill(1)
	sk2 := makeTestSkill(2)
	exp1 := makeTestKnowledge(1, "low")
	exp2 := makeTestKnowledge(2, "medium")
	evValid := "20000000-0000-4000-8000-000000000001"
	evFake := "20000000-0000-4000-8000-000000000999"
	gidA := "30000000-0000-4000-8000-00000000000a"
	gidB := "30000000-0000-4000-8000-00000000000b"

	items := []stageWorkItem{
		{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{sk1}, allowedKeys: map[string]bool{sk1.FindingKey: true}}},
		{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{sk2}, allowedKeys: map[string]bool{sk2.FindingKey: true}}},
		{batch: ruleBatch{shardKind: ruleShardExp, rawKnowledge: []*knowledge.Entry{exp1, exp2}, allowedKeys: map[string]bool{exp1.FindingKey: true, exp2.FindingKey: true}}},
	}
	results := []ruleBatchResult{
		{
			outcome: "complete", promptTokens: 100, completionTokens: 20, latencyMS: 11,
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{
					{
						FindingKey: sk1.FindingKey, Category: "performance", Severity: "high",
						Title: "Missing index on " + sk1.FindingKey, Message: "Checked safe_explain and " + gidA,
						FingerprintGroupIDs: []string{gidB, gidA}, FactBasis: "evidence", EvidenceIDs: []string{evValid, evFake},
					},
					{
						// Duplicate with reversed group IDs + higher severity + extra valid evidence.
						FindingKey: sk1.FindingKey, Category: "performance", Severity: "critical",
						Title: "Critical full scan", Message: "Full scan observed",
						FingerprintGroupIDs: []string{gidA, gidB}, FactBasis: "model_only", EvidenceIDs: []string{},
					},
					{
						// Cross-shard bleed (belongs to S2) -> must be dropped.
						FindingKey: sk2.FindingKey, Category: "correctness", Severity: "high",
						Title: "Bleed from S2", Message: "Cross shard", FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
					{
						// Undeclared unbound key -> must be dropped under strict allowlist.
						FindingKey: "model.unbound_note", Category: "operability", Severity: "low",
						Title: "Unbound note", Message: "Free observation", FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
				},
			},
		},
		{
			outcome: "complete", promptTokens: 90, completionTokens: 15, latencyMS: 9,
			lastResp: &provider.Response{Outcome: "complete", Findings: nil},
		},
		{
			outcome: "complete", promptTokens: 60, completionTokens: 12, latencyMS: 7,
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{
					{
						// Must be clamped from critical -> low (exp1 advisory cap).
						FindingKey: exp1.FindingKey, Category: "operability", Severity: "critical",
						Title: "Exp 1 critical claim", Message: "Advisory", FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
					{
						// Must be clamped from high -> medium (exp2 advisory cap).
						FindingKey: exp2.FindingKey, Category: "performance", Severity: "high",
						Title: "Exp 2 high claim", Message: "Advisory", FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
					{
						// Cross-track bleed (skill key from exp shard) -> must be dropped.
						FindingKey: sk1.FindingKey, Category: "security", Severity: "critical",
						Title: "Skill bleed in exp", Message: "Must drop", FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
				},
			},
		},
	}

	out := &stageOutcome{}
	validEv := map[string]bool{evValid: true}
	mandatory := map[string]string{sk1.FindingKey: "critical", sk2.FindingKey: "high"}
	advisory := map[string]string{exp1.FindingKey: "low", exp2.FindingKey: "medium"}

	resp, _, tel := mergeExclusiveShardedResults("run-1", "en-US", provider.ShardingStrategyLegacyUUID, out, items, results, validEv, []agent.SkillInjection{sk1, sk2}, mandatory, advisory, 25)
	if resp == nil || resp.Outcome != "partial" || !out.evidenceIncomplete {
		t.Fatalf("expected partial outcome when skill cites invalid evidence_id, got resp=%+v incomplete=%v", resp, out.evidenceIncomplete)
	}
	if tel.SkillShardCount != 2 || tel.ExpShardCount != 1 || tel.TotalPromptTokens != 250 || tel.TotalCompletionTokens != 47 {
		t.Fatalf("unexpected telemetry counts: %+v", tel)
	}
	if tel.AntiBleedDroppedCount != 3 || tel.ExpClampedCount != 2 || tel.MergedDedupCount != 1 {
		t.Fatalf("unexpected anti-bleed/clamp/dedup counts: %+v", tel)
	}
	if len(resp.Findings) != 3 {
		t.Fatalf("expected 3 merged findings, got %d: %+v", len(resp.Findings), resp.Findings)
	}
	byKey := map[string]provider.Finding{}
	for _, f := range resp.Findings {
		byKey[f.FindingKey] = f
	}
	if f := byKey[exp1.FindingKey]; f.Severity != "low" {
		t.Fatalf("exp1 must clamp to low, got %s", f.Severity)
	}
	if f := byKey[exp2.FindingKey]; f.Severity != "medium" {
		t.Fatalf("exp2 must clamp to medium, got %s", f.Severity)
	}
	// Skill evidence basis preserves both valid and invalid IDs so mapGovernedStageFindings enforces evidenceIncomplete.
	if f := byKey[sk1.FindingKey]; f.Severity != "critical" || f.FactBasis != "evidence" || len(f.EvidenceIDs) != 2 {
		t.Fatalf("sk1 merge mismatch (expected preserved valid+invalid IDs for downstream governance): %+v", f)
	}
	uuidRE := regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	for _, locale := range []string{"en-US", "zh-CN"} {
		sum := synthesizeShardedSummary(locale, "complete", 1, 2, false)
		if uuidRE.MatchString(sum) || strings.Contains(sum, "skill.") || strings.Contains(sum, "exp.") || strings.Contains(sum, "safe_explain") || strings.Contains(sum, "shard") {
			t.Fatalf("summary leaked internal token for locale %s: %q", locale, sum)
		}
		degSum := synthesizeShardedSummary(locale, "complete", 0, 0, true)
		if degSum == synthesizeShardedSummary(locale, "complete", 0, 0, false) {
			t.Fatalf("all-degraded pure-exp summary must differ from clean summary for locale %s", locale)
		}
	}
	// Verify scrubbed prose contains zero UUIDs or tool names.
	if uuidRE.MatchString(byKey[sk1.FindingKey].Message) || strings.Contains(byKey[sk1.FindingKey].Message, "safe_explain") {
		t.Fatalf("finding message leaked internal identifiers: %q", byKey[sk1.FindingKey].Message)
	}

	// Regression checks for REV-001 High #1, Medium #2, and Medium #3.
	t.Run("ungrounded_citations_and_provisional_exp_findings_are_safe", func(t *testing.T) {
		regItems := []stageWorkItem{
			{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{sk1}, allowedKeys: map[string]bool{sk1.FindingKey: true}}},
			{batch: ruleBatch{shardKind: ruleShardExp, rawKnowledge: []*knowledge.Entry{exp1, exp2}, allowedKeys: map[string]bool{exp1.FindingKey: true, exp2.FindingKey: true}}},
		}
		regResults := []ruleBatchResult{
			{
				outcome: "complete",
				lastResp: &provider.Response{
					Outcome: "complete",
					Findings: []provider.Finding{{
						// Raw low severity on a critical mandatory skill must count as blocking in summary.
						FindingKey: sk1.FindingKey, Category: "security", Severity: "low",
						Title: "Ungrounded skill", Message: "Bad cite", FingerprintGroupIDs: []string{gidA},
						FactBasis: "evidence", EvidenceIDs: []string{evFake},
					}},
				},
			},
			{
				outcome: "complete", degradedExp: true,
				lastResp: &provider.Response{
					Outcome: "complete",
					Findings: []provider.Finding{{
						// Provisional Turn-0 finding from a degraded <exp> shard must be discarded.
						FindingKey: exp1.FindingKey, Category: "operability", Severity: "low",
						Title: "Provisional exp", Message: "Should drop", FingerprintGroupIDs: []string{gidA},
						FactBasis: "model_only",
					}},
					ToolRequests: []provider.ToolRequest{{ToolName: "safe_explain"}},
				},
			},
		}
		regOut := &stageOutcome{}
		regResp, _, regTel := mergeExclusiveShardedResults("run-reg", "en-US", provider.ShardingStrategyLegacyUUID, regOut, regItems, regResults, validEv, []agent.SkillInjection{sk1}, mandatory, advisory, 10)
		if regResp.Outcome != "partial" || !regOut.evidenceIncomplete {
			t.Fatalf("expected partial+evidenceIncomplete for fabricated skill citation, got %s %v", regResp.Outcome, regOut.evidenceIncomplete)
		}
		if !strings.Contains(regResp.Summary, "1 blocking finding(s)") {
			t.Fatalf("expected governed mandatory severity blocking count in summary, got %q", regResp.Summary)
		}
		if len(regResp.Findings) != 1 || regResp.Findings[0].FindingKey != sk1.FindingKey || regResp.Findings[0].FactBasis != "evidence" {
			t.Fatalf("expected only preserved ungrounded skill finding (provisional exp dropped), got %+v", regResp.Findings)
		}
		if regTel.DegradedExpShards != 1 {
			t.Fatalf("expected degraded_exp_shards=1, got %+v", regTel)
		}

		// Ungrounded <exp> finding on an otherwise healthy <exp> shard is dropped without tainting stage evidenceIncomplete.
		expOnlyItems := []stageWorkItem{
			{batch: ruleBatch{shardKind: ruleShardExp, rawKnowledge: []*knowledge.Entry{exp1}, allowedKeys: map[string]bool{exp1.FindingKey: true}}},
		}
		expOnlyResults := []ruleBatchResult{{
			outcome: "complete",
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{{
					FindingKey: exp1.FindingKey, Category: "operability", Severity: "low",
					Title: "Fake cite exp", Message: "Drop me", FingerprintGroupIDs: []string{gidA},
					FactBasis: "evidence", EvidenceIDs: []string{evFake},
				}},
			},
		}}
		expOut := &stageOutcome{}
		expResp, _, _ := mergeExclusiveShardedResults("run-exp", "en-US", provider.ShardingStrategyLegacyUUID, expOut, expOnlyItems, expOnlyResults, validEv, nil, nil, advisory, 5)
		if len(expResp.Findings) != 0 || expOut.evidenceIncomplete || expResp.Outcome != "complete" {
			t.Fatalf("expected ungrounded exp finding dropped without tainting outcome, got findings=%+v incomplete=%v outcome=%s", expResp.Findings, expOut.evidenceIncomplete, expResp.Outcome)
		}
	})
}

type shardingFakeClient struct {
	mu          sync.Mutex
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	delay       time.Duration
	handler     func(ctx context.Context, req provider.Request) (provider.CallOutcome, error)
}

func (c *shardingFakeClient) ValidateConfiguration(context.Context) error { return nil }
func (c *shardingFakeClient) NegotiateOutputMode(context.Context) (string, error) {
	return provider.OutputModeJSONSchema, nil
}

func (c *shardingFakeClient) ReviewStructured(ctx context.Context, req provider.Request) (provider.CallOutcome, error) {
	cur := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		prev := c.maxInFlight.Load()
		if cur <= prev || c.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return provider.CallOutcome{}, ctx.Err()
		}
	}
	return c.handler(ctx, req)
}

func (c *shardingFakeClient) Health(context.Context) error { return nil }

type shardingNoopBudgetLedger struct{}

func (shardingNoopBudgetLedger) BudgetDay(context.Context, *gorm.DB, time.Time) string {
	return "2026-12-23"
}
func (shardingNoopBudgetLedger) LoadBudgetSettings(context.Context, *gorm.DB) (BudgetSettings, error) {
	return BudgetSettings{Currency: "USD"}, nil
}
func (shardingNoopBudgetLedger) Reserve(context.Context, *gorm.DB, string, string, BudgetSettings, int64) error {
	return nil
}
func (shardingNoopBudgetLedger) Release(context.Context, *gorm.DB, string, string, int64) error {
	return nil
}
func (shardingNoopBudgetLedger) Settle(context.Context, *gorm.DB, string, string, string, int16, int64, int64, int64, string, string, string) error {
	return nil
}
func (shardingNoopBudgetLedger) RecordCallUsage(context.Context, *gorm.DB, string, int32, int, int, provider.CallRecord) error {
	return nil
}

func TestRuleSharding_AsymmetricFaultsPartialAndConcurrencyCap(t *testing.T) {
	sk := []agent.SkillInjection{makeTestSkill(1), makeTestSkill(2), makeTestSkill(3), makeTestSkill(4)}
	exp := []*knowledge.Entry{makeTestKnowledge(1, "medium"), makeTestKnowledge(2, "low")}

	newRunner := func(fc *shardingFakeClient) *AgentRunner {
		return NewAgentRunner(&Services{budgetLedger: shardingNoopBudgetLedger{}}, AgentDeps{
			Dial: func(provider.Endpoint) (provider.Client, error) { return fc, nil },
		})
	}
	makeChain := func(fc *shardingFakeClient) *provider.Chain {
		c, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p1", Name: "vigil", ProviderKind: "openai_compatible",
			BaseURL: "https://local.example/v1", ModelName: "vigil-4b", APIKey: "k",
			PrivacyContractHash: provider.PrivacyContractHashForProfile("san"),
			OutputSchemaHash:    provider.OutputSchemaHash,
			Configuration: map[string]any{
				"system_prompt_profile":               "san",
				provider.ConfigKeyEnableRuleSharding:  true,
				provider.ConfigKeyMaxShardConcurrency: float64(4),
			},
		}}, func(provider.Endpoint) (provider.Client, error) { return fc, nil })
		if err != nil {
			t.Fatalf("NewChain: %v", err)
		}
		return c
	}
	makeBaseIn := func(fc *shardingFakeClient) stageBatchExecInput {
		return stageBatchExecInput{
			run:            &persistence.ReviewRunModel{ID: "run-1"},
			snap:           &persistence.StageReviewSnapshotModel{ID: "snap-1", StagePosition: 1},
			chain:          makeChain(fc),
			target:         frozenDatasourceTarget{Engine: "mysql", CompatibilityMode: "mysql", DatabaseName: "demo"},
			runMapper:      privacy.NewRunMapper(),
			binding:        &stageSchemaBinding{defensible: true, schemas: map[string]bool{"demo": true}, defaultSchemaName: "demo", defaultSchemaSet: true},
			stageCatalog:   database.PolicyCatalog{SchemaCount: 1, Identifiers: []database.PolicyCatalogIdentifier{{Kind: database.PolicyCatalogSchema, Schema: "demo", Name: "demo"}}},
			outputLocale:   "en-US",
			rb:             agent.DefaultRuntimeBudget(),
			deadline:       time.Now().Add(10 * time.Second),
			baseIncomplete: true, // Ensures <exp> ignores top-level evidence_incomplete.
			maxConcurrency: 4,
			store:          &stageEvidenceStore{bySig: map[string]cachedEvidenceEntry{}},
		}
	}

	t.Run("exp_failure_degrades_gracefully_and_decouples_incomplete", func(t *testing.T) {
		var sawExpPromptIncomplete, sawSkillPromptIncomplete atomic.Bool
		fc := &shardingFakeClient{
			delay: 5 * time.Millisecond,
			handler: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				if strings.Contains(req.SystemPrompt, exp[0].FindingKey) {
					if strings.Contains(req.SystemPrompt, "evidence_incomplete") {
						sawExpPromptIncomplete.Store(true)
					}
					return provider.CallOutcome{}, errors.New("exp timeout")
				}
				if strings.Contains(req.SystemPrompt, "evidence_incomplete") {
					sawSkillPromptIncomplete.Store(true)
				}
				return provider.CallOutcome{
					Response: &provider.Response{SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete", Summary: "ok"},
					Usage:    provider.Usage{InputTokens: 10, OutputTokens: 5},
				}, nil
			}}
		items := []stageWorkItem{
			{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: sk[:2], compiledSkills: sk[:2], allowedKeys: skillKeySet(sk[:2])}},
			{batch: ruleBatch{shardKind: ruleShardExp, rawKnowledge: exp, compiledKnowledge: exp, allowedKeys: knowledgeKeySet(exp)}},
		}
		results, err := newRunner(fc).executeStageWorkItems(context.Background(), makeBaseIn(fc), items)
		if err != nil {
			t.Fatalf("exp shard error must not abort stage: %v", err)
		}
		if !results[1].degradedExp {
			t.Fatal("expected exp shard degradedExp=true")
		}
		if sawExpPromptIncomplete.Load() {
			t.Fatal("exp shard must not receive evidence_incomplete prompt")
		}
		if !sawSkillPromptIncomplete.Load() {
			t.Fatal("expected skill shard to receive evidence_incomplete prompt when baseIncomplete=true")
		}
		out := &stageOutcome{}
		resp, _, tel := mergeExclusiveShardedResults("run-1", "en-US", provider.ShardingStrategyLegacyUUID, out, items, results, nil, sk[:2], nil, nil, 15)
		if resp.Outcome != "partial" || tel.DegradedExpShards != 1 {
			t.Fatalf("expected partial outcome (from baseIncomplete skill shard) with degraded_exp_shards=1, got outcome=%s tel=%+v", resp.Outcome, tel)
		}
		if len(tel.ShardLatenciesMS) != 2 || tel.ShardLatenciesMS[0] <= 0 || tel.ShardLatenciesMS[1] <= 0 {
			t.Fatalf("expected positive shard_latencies_ms for both shards (including degraded error path), got %v", tel.ShardLatenciesMS)
		}
		// When baseIncomplete=false, exp shard failure must leave the complete skill verdict intact.
		cleanIn := makeBaseIn(fc)
		cleanIn.baseIncomplete = false
		cleanResults, err := newRunner(fc).executeStageWorkItems(context.Background(), cleanIn, items)
		if err != nil {
			t.Fatalf("exp shard error must not abort clean stage: %v", err)
		}
		cleanResp, _, cleanTel := mergeExclusiveShardedResults("run-1", "en-US", provider.ShardingStrategyLegacyUUID, &stageOutcome{}, items, cleanResults, nil, sk[:2], nil, nil, 15)
		if cleanResp.Outcome != "complete" || cleanTel.DegradedExpShards != 1 {
			t.Fatalf("expected complete outcome when only exp shard fails, got outcome=%s tel=%+v", cleanResp.Outcome, cleanTel)
		}
	})

	t.Run("skill_partial_does_not_cancel_siblings_while_skill_error_fails_closed", func(t *testing.T) {
		var completed atomic.Int32
		fcPartial := &shardingFakeClient{
			delay: 15 * time.Millisecond,
			handler: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				n := completed.Add(1)
				outcome := "complete"
				if n == 1 {
					outcome = "partial"
				}
				return provider.CallOutcome{
					Response: &provider.Response{SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: outcome, Summary: "ok"},
				}, nil
			},
		}
		items := []stageWorkItem{
			{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: sk[:2], compiledSkills: sk[:2], allowedKeys: skillKeySet(sk[:2])}},
			{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: sk[2:], compiledSkills: sk[2:], allowedKeys: skillKeySet(sk[2:])}},
		}
		results, err := newRunner(fcPartial).executeStageWorkItems(context.Background(), makeBaseIn(fcPartial), items)
		if err != nil {
			t.Fatalf("valid partial skill shard must not cancel siblings: %v", err)
		}
		if completed.Load() != 2 {
			t.Fatalf("expected both skill shards to complete, got %d", completed.Load())
		}
		out := &stageOutcome{}
		resp, _, tel := mergeExclusiveShardedResults("run-1", "en-US", provider.ShardingStrategyLegacyUUID, out, items, results, nil, sk, nil, nil, 20)
		if resp.Outcome != "partial" {
			t.Fatalf("expected merged outcome=partial, got %s", resp.Outcome)
		}
		if len(tel.ShardLatenciesMS) != 2 || tel.ShardLatenciesMS[0] < 10 || tel.ShardLatenciesMS[1] < 10 {
			t.Fatalf("expected shard_latencies_ms >= 10ms for both shards, got %v", tel.ShardLatenciesMS)
		}

		fcFail := &shardingFakeClient{handler: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
			if strings.Contains(req.SystemPrompt, sk[2].FindingKey) {
				return provider.CallOutcome{}, errors.New("skill fatal error")
			}
			return provider.CallOutcome{
				Response: &provider.Response{SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete", Summary: "ok"},
			}, nil
		}}
		if _, err := newRunner(fcFail).executeStageWorkItems(context.Background(), makeBaseIn(fcFail), items); err == nil {
			t.Fatal("fatal skill shard error must fail closed")
		}
	})

	t.Run("concurrency_capped_at_4", func(t *testing.T) {
		fc := &shardingFakeClient{
			delay: 25 * time.Millisecond,
			handler: func(_ context.Context, req provider.Request) (provider.CallOutcome, error) {
				return provider.CallOutcome{
					Response: &provider.Response{SchemaVersion: 1, ReviewRunID: req.ReviewRunID, Outcome: "complete", Summary: "ok"},
				}, nil
			},
		}
		items := make([]stageWorkItem, 6)
		for i := range items {
			s := makeTestSkill(i + 1)
			items[i] = stageWorkItem{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{s}, compiledSkills: []agent.SkillInjection{s}, allowedKeys: skillKeySet([]agent.SkillInjection{s})}}
		}
		results, err := newRunner(fc).executeStageWorkItems(context.Background(), makeBaseIn(fc), items)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(results) != 6 {
			t.Fatalf("expected 6 shard results, got %d", len(results))
		}
		for i, br := range results {
			if br.latencyMS < 15 {
				t.Fatalf("shard %d latencyMS = %d, want >= 15", i, br.latencyMS)
			}
		}
		if got := fc.maxInFlight.Load(); got > 4 || got < 2 {
			t.Fatalf("max in-flight concurrency = %d, want in [2, 4]", got)
		}
	})

	t.Run("telemetry_json_fields_present", func(t *testing.T) {
		raw, err := json.Marshal(RuleShardingTelemetry{
			ShardingEnabled:         true,
			ShardingStrategy:        provider.ShardingStrategySemantic,
			BroadcastExemptionCount: 2,
			ShardRuleCounts:         []int{25, 22, 10},
			ShardLatenciesMS:        []int64{10, 12, 8},
		})
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{
			"sharding_enabled", "sharding_strategy", "skill_shard_count", "exp_shard_count",
			"broadcast_exemption_count", "shard_rule_counts",
			"total_prompt_tokens", "total_completion_tokens", "shard_latencies_ms",
			"wall_clock_ms", "degraded_exp_shards", "anti_bleed_dropped_count",
			"exp_clamped_count", "merged_dedup_count",
		} {
			if _, ok := m[k]; !ok {
				t.Fatalf("missing telemetry key %q in %s", k, raw)
			}
		}
	})
}
