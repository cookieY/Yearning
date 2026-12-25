package application

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func makeNamedTestSkill(idx int, key, name, text string) agent.SkillInjection {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", idx)
	if key == "" {
		key = "skill." + id
	}
	return agent.SkillInjection{
		ToolID:        id,
		FindingKey:    key,
		Name:          name,
		MaxSeverity:   "high",
		KnowledgeText: text,
	}
}

func TestRuleShardingSemantic_GroupingDeterminismAndOversizedBucketSplit(t *testing.T) {
	// Interleave UUIDs across distinct semantic domains so legacy UUID sort would scatter them.
	skills := []agent.SkillInjection{
		makeNamedTestSkill(1, "", "dml_check_01", "UPDATE statement must include a selective WHERE clause."),
		makeNamedTestSkill(2, "", "ddl_col_01", "CREATE TABLE columns must declare explicit DEFAULT values."),
		makeNamedTestSkill(3, "", "idx_rule_01", "CREATE INDEX must use CONCURRENTLY on large tables."),
		makeNamedTestSkill(4, "", "priv_rule_01", "Forbid GRANT ALL PRIVILEGES to application roles."),
		makeNamedTestSkill(5, "", "name_rule_01", "Table name length must not exceed 64 characters; reserved keyword forbidden."),
		makeNamedTestSkill(6, "", "query_rule_01", "SELECT DISTINCT * is forbidden to prevent full table scan."),
		makeNamedTestSkill(7, "", "dml_check_02", "DELETE statement batch size must not exceed 250 affected rows."),
		makeNamedTestSkill(8, "", "ddl_col_02", "ALTER TABLE column type must not use FLOAT or DOUBLE."),
		makeNamedTestSkill(9, "", "idx_rule_02", "Add UNIQUE KEY or PRIMARY KEY constraint carefully."),
		makeNamedTestSkill(10, "", "priv_rule_02", "Forbid hardcoded password or credential literals."),
		makeNamedTestSkill(11, "", "name_rule_02", "Single-char column names are forbidden."),
		makeNamedTestSkill(12, "", "query_rule_02", "Avoid leading wildcard LIKE causing full table scan."),
	}
	// Pad to 36 skills across extra DDL + DML rules so shardSize=20 forces 2+ shards.
	for i := 13; i <= 24; i++ {
		skills = append(skills, makeNamedTestSkill(i, "", fmt.Sprintf("ddl_pad_%02d", i), "CREATE TABLE must specify table comment and utf8mb4 charset."))
	}
	for i := 25; i <= 36; i++ {
		skills = append(skills, makeNamedTestSkill(i, "", fmt.Sprintf("dml_pad_%02d", i), "INSERT VALUES batch rows must not exceed 50 rows."))
	}

	cfg := provider.ResolveRuleShardingConfig(map[string]any{
		provider.ConfigKeyEnableRuleSharding: true,
		provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
		provider.ConfigKeySkillShardSize:     float64(20),
		provider.ConfigKeyExpShardSize:       float64(20),
	})
	exps := []*knowledge.Entry{makeTestKnowledge(1, "low")}

	b1, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, skills, skills, exps, exps, nil)
	if err != nil {
		t.Fatalf("planExclusiveRuleBatches semantic failed: %v", err)
	}
	// Reverse input order to verify 100% determinism.
	rev := make([]agent.SkillInjection, len(skills))
	for i := range skills {
		rev[len(skills)-1-i] = skills[i]
	}
	b2, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, rev, rev, exps, exps, nil)
	if err != nil {
		t.Fatalf("second planExclusiveRuleBatches semantic failed: %v", err)
	}
	if len(b1) != len(b2) {
		t.Fatalf("non-deterministic shard count: %d vs %d", len(b1), len(b2))
	}

	bucketShard := map[semanticRuleBucket]map[int]bool{}
	seen := map[string]int{}
	skillShards := 0
	for i := range b1 {
		if b1[i].shardKind != b2[i].shardKind || len(b1[i].rawSkills) != len(b2[i].rawSkills) {
			t.Fatalf("shard %d not deterministic across input order", i)
		}
		if b1[i].shardKind == ruleShardExp {
			if len(b1[i].rawSkills) != 0 {
				t.Fatalf("exp shard %d must never receive skills", i)
			}
			continue
		}
		skillShards++
		if len(b1[i].rawSkills) > 20 || len(b1[i].rawKnowledge) != 0 {
			t.Fatalf("skill shard %d invalid size: skills=%d exp=%d", i, len(b1[i].rawSkills), len(b1[i].rawKnowledge))
		}
		for j, sk := range b1[i].rawSkills {
			if sk.FindingKey != b2[i].rawSkills[j].FindingKey {
				t.Fatalf("skill order mismatch shard=%d idx=%d", i, j)
			}
			seen[sk.FindingKey]++
			bk := classifySemanticBucket(sk)
			if bucketShard[bk] == nil {
				bucketShard[bk] = map[int]bool{}
			}
			bucketShard[bk][i] = true
		}
	}
	if skillShards < 2 {
		t.Fatalf("expected >= 2 skill shards, got %d", skillShards)
	}
	if len(seen) != len(skills) {
		t.Fatalf("expected %d unique skills, got %d", len(skills), len(seen))
	}
	for k, cnt := range seen {
		if cnt != 1 {
			t.Fatalf("non-exemption skill %s appeared %d times", k, cnt)
		}
	}
	// Each small semantic bucket must stay completely intact inside a single shard.
	for _, bk := range []semanticRuleBucket{
		semanticBucketIndexConstraint,
		semanticBucketPrivilegeSecurity,
		semanticBucketNamingStyle,
		semanticBucketQueryPerfScan,
	} {
		if len(bucketShard[bk]) != 1 {
			t.Fatalf("expected bucket %q intact in 1 shard, got shards %v", bk, bucketShard[bk])
		}
	}

	// Oversized single bucket: 30 ddl_table_column rules with skill_shard_size=20 -> 2 balanced shards of 15.
	ddlOnly := make([]agent.SkillInjection, 0, 30)
	for i := 1; i <= 30; i++ {
		ddlOnly = append(ddlOnly, makeNamedTestSkill(i, "", fmt.Sprintf("ddl_only_%02d", i), "CREATE TABLE must declare explicit DEFAULT values for columns."))
	}
	groups, bcast := planSemanticSkillShards(ddlOnly, ddlOnly, 20)
	if bcast != 0 || len(groups) != 2 || len(groups[0].rawSkills) != 15 || len(groups[1].rawSkills) != 15 {
		t.Fatalf("expected 2 balanced shards of 15 with 0 broadcast, got bcast=%d lens=[%d,%d]", bcast, len(groups[0].rawSkills), len(groups[1].rawSkills))
	}
}

func TestRuleShardingSemantic_ExemptionBroadcastCapAndPrecision(t *testing.T) {
	// Generic positive exemptions (Chinese + English, zero benchmark prefixes).
	positives := []agent.SkillInjection{
		makeNamedTestSkill(1, "", "ops_override_01", "\u4ec5\u5f53\u8fd0\u7ef4\u4e0a\u4e0b\u6587\u6ee1\u8db3\u6761\u4ef6\u65f6\u7279\u6279\u653e\u884c\u3002"),
		makeNamedTestSkill(2, "", "ops_override_02", "Allow bypass during an approved maintenance window with waiver policy."),
		makeNamedTestSkill(3, "", "ops_override_03", "Emergency exception rule: allow override when approved."),
		makeNamedTestSkill(4, "", "ops_override_04", "\u8c41\u514d\u6761\u6b3e\uff1a\u7ef4\u62a4\u7a97\u53e3\u5185\u53ef\u8c41\u514d\u6b64\u9879\u3002"),
		makeNamedTestSkill(5, "", "ops_override_05", "Explicit exemption clause for automated backfill."),
		makeNamedTestSkill(6, "", "ops_override_06", "\u4f8b\u5916\u653e\u884c\uff1a\u767d\u540d\u5355\u8c41\u514d\u68c0\u67e5\u3002"),
		makeNamedTestSkill(7, "", "ops_override_07", "\u8df3\u8fc7\u68c0\u67e5\uff1a\u53d8\u66f4\u7a97\u53e3\u5185\u4e88\u4ee5\u8c41\u514d\u3002"),
	}
	for _, sk := range positives {
		if !isExemptionOverrideSkill(sk) {
			t.Fatalf("expected %s (%q) to be classified as exemption", sk.Name, sk.KnowledgeText)
		}
	}

	// Negative fixtures: common mandatory rules, negations, and warn-only wording.
	negatives := []agent.SkillInjection{
		makeNamedTestSkill(101, "builtin.ddl-charset-allowlist", "builtin.ddl-charset-allowlist", "MySQL\u5b57\u7b26\u96c6\u5fc5\u987b\u5728\u5141\u8bb8\u5217\u8868\u5185"),
		makeNamedTestSkill(102, "builtin.ddl-collation-allowlist", "builtin.ddl-collation-allowlist", "MySQL\u6392\u5e8f\u89c4\u5219\u5fc5\u987b\u5728\u5141\u8bb8\u5217\u8868\u5185"),
		makeNamedTestSkill(103, "builtin.ddl-allow-create-view", "builtin.ddl-allow-create-view", "CREATE VIEW must be reviewed"),
		makeNamedTestSkill(104, "builtin.ddl-column-nullable-check", "builtin.ddl-column-nullable-check", "\u4e3b\u952e\u5217\u9690\u542bNOT NULL\u9ed8\u8ba4\u8c41\u514d"),
		makeNamedTestSkill(105, "builtin.ddl-multi-ddl", "builtin.ddl-multi-ddl", "\u5355\u4e2a\u5de5\u5355\u4ec5\u5141\u8bb8\u4e00\u6761DDL"),
		makeNamedTestSkill(106, "", "strict_no_exc", "No exceptions allowed for production DROP statements."),
		makeNamedTestSkill(107, "", "strict_without_exc", "Apply this lock rule without exception."),
		makeNamedTestSkill(108, "", "forbid_rls_bypass", "Forbid SQL that bypasses RLS or audit logging."),
		makeNamedTestSkill(109, "", "forbid_sql_mode_override", "Do not override sql_mode inside user migrations."),
		makeNamedTestSkill(110, "", "whitelist_engine", "Only whitelisted engines (InnoDB) are allowed."),
		makeNamedTestSkill(111, "", "plpgsql_exc_block", "Audit PL/pgSQL EXCEPTION block swallowing errors."),
		makeNamedTestSkill(112, "", "warn_only_zh", "\u672c\u89c4\u5219\u4ec5\u544a\u8b66\u4e0d\u963b\u65ad\u3002"),
	}
	for _, sk := range negatives {
		if isExemptionOverrideSkill(sk) {
			t.Fatalf("negative fixture %s must NOT be classified as exemption", sk.FindingKey)
		}
	}

	// 7 exemptions + 25 regular rules with shardSize=20 -> 5 broadcast, 2 overflow kept in regular packing, 0 dropped.
	all := make([]agent.SkillInjection, 0, 32)
	all = append(all, positives...)
	for i := 200; i < 225; i++ {
		all = append(all, makeNamedTestSkill(i, "", fmt.Sprintf("ddl_reg_%d", i), "CREATE TABLE must define table comment."))
	}
	cfg := provider.ResolveRuleShardingConfig(map[string]any{
		provider.ConfigKeyEnableRuleSharding: true,
		provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
		provider.ConfigKeySkillShardSize:     float64(20),
		provider.ConfigKeyExpShardSize:       float64(20),
	})
	exps := []*knowledge.Entry{makeTestKnowledge(1, "medium")}
	batches, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, all, all, exps, exps, nil)
	if err != nil {
		t.Fatalf("planExclusiveRuleBatches failed: %v", err)
	}

	skillBatches := make([]ruleBatch, 0)
	for _, b := range batches {
		if b.shardKind == ruleShardExp {
			if len(b.rawSkills) != 0 || b.broadcastExemptionCount != 0 {
				t.Fatalf("exp shard must not receive broadcast exemptions: %+v", b)
			}
			continue
		}
		skillBatches = append(skillBatches, b)
	}
	if len(skillBatches) < 2 {
		t.Fatalf("expected >= 2 skill shards, got %d", len(skillBatches))
	}

	broadcastKeys := map[string]bool{}
	for i := 0; i < maxBroadcastExemptions; i++ {
		broadcastKeys[positives[i].FindingKey] = true
	}
	seenAcross := map[string]int{}
	for si, sb := range skillBatches {
		if sb.broadcastExemptionCount != maxBroadcastExemptions {
			t.Fatalf("shard %d broadcastExemptionCount=%d, want %d", si, sb.broadcastExemptionCount, maxBroadcastExemptions)
		}
		if len(sb.rawSkills) > 20 {
			t.Fatalf("shard %d exceeded skill_shard_size=20: got %d", si, len(sb.rawSkills))
		}
		intra := map[string]int{}
		for _, sk := range sb.rawSkills {
			intra[sk.FindingKey]++
			if intra[sk.FindingKey] > 1 {
				t.Fatalf("shard %d contains duplicate key %s", si, sk.FindingKey)
			}
			seenAcross[sk.FindingKey]++
		}
		for bk := range broadcastKeys {
			if intra[bk] != 1 {
				t.Fatalf("shard %d missing broadcast exemption %s", si, bk)
			}
			if !sb.allowedKeys[bk] {
				t.Fatalf("shard %d allowedKeys missing broadcast exemption %s", si, bk)
			}
		}
	}
	if len(seenAcross) != len(all) {
		t.Fatalf("expected all %d unique keys covered, got %d", len(all), len(seenAcross))
	}
	// Overflow exemptions (indices 5 and 6) must each appear exactly once.
	for i := maxBroadcastExemptions; i < len(positives); i++ {
		if cnt := seenAcross[positives[i].FindingKey]; cnt != 1 {
			t.Fatalf("overflow exemption %s appeared %d times, want 1", positives[i].FindingKey, cnt)
		}
	}

	// Single-skill-shard bypass (even when <exp> triggers sharding): zero duplication & broadcast_count=0.
	small := all[:15]
	singleBatches, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, small, small, exps, exps, nil)
	if err != nil {
		t.Fatalf("small planExclusiveRuleBatches failed: %v", err)
	}
	skillCount := 0
	for _, b := range singleBatches {
		if b.shardKind == ruleShardSkill {
			skillCount++
			if b.broadcastExemptionCount != 0 || len(b.rawSkills) != len(small) {
				t.Fatalf("single skill shard must not broadcast/duplicate: count=%d bcast=%d", len(b.rawSkills), b.broadcastExemptionCount)
			}
		}
	}
	if skillCount != 1 {
		t.Fatalf("expected 1 skill shard, got %d", skillCount)
	}
}

func TestRuleSharding_StrictFindingKeyDedupAndFactBasisBranches(t *testing.T) {
	ex := makeNamedTestSkill(1, "", "exempt_shared", "Operational context override rule.")
	skA := makeNamedTestSkill(2, "", "skill_a", "CREATE TABLE rule.")
	skB := makeNamedTestSkill(3, "", "skill_b", "UPDATE rule.")
	skC := makeNamedTestSkill(4, "", "skill_c", "DELETE rule.")
	exp1 := makeTestKnowledge(1, "low")

	ev1 := "20000000-0000-4000-8000-000000000001"
	ev2 := "20000000-0000-4000-8000-000000000002"
	evBad := "20000000-0000-4000-8000-000000000999"
	gidA := "30000000-0000-4000-8000-00000000000a"
	gidB := "30000000-0000-4000-8000-00000000000b"
	gidC := "30000000-0000-4000-8000-00000000000c"

	items := []stageWorkItem{
		{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{ex, skA, skB}, allowedKeys: skillKeySet([]agent.SkillInjection{ex, skA, skB}), broadcastExemptionCount: 1}},
		{batch: ruleBatch{shardKind: ruleShardSkill, rawSkills: []agent.SkillInjection{ex, skC}, allowedKeys: skillKeySet([]agent.SkillInjection{ex, skC}), broadcastExemptionCount: 1}},
		{batch: ruleBatch{shardKind: ruleShardExp, rawKnowledge: []*knowledge.Entry{exp1}, allowedKeys: knowledgeKeySet([]*knowledge.Entry{exp1})}},
	}
	results := []ruleBatchResult{
		{
			outcome: "complete", latencyMS: 12,
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{
					// Broadcast exemption hit on shard 1 with gidA, high, valid ev1, empty suggestion.
					{
						FindingKey: ex.FindingKey, Category: "operability", Severity: "high",
						Title: "", Message: "Shard 1 hit", Suggestion: "",
						FingerprintGroupIDs: []string{gidA}, FactBasis: "evidence", EvidenceIDs: []string{ev1},
					},
					// skA: valid evidence on shard 1 (combined with model_only below -> keeps evidence).
					{
						FindingKey: skA.FindingKey, Category: "correctness", Severity: "high",
						Title: "A", Message: "M1", FingerprintGroupIDs: []string{gidA},
						FactBasis: "evidence", EvidenceIDs: []string{ev1},
					},
					// skB: invalid evidence on shard 1 + model_only on shard 2 -> downgrades to model_only.
					{
						FindingKey: skB.FindingKey, Category: "correctness", Severity: "high",
						Title: "B", Message: "Bad cite", FingerprintGroupIDs: []string{gidA},
						FactBasis: "evidence", EvidenceIDs: []string{evBad},
					},
				},
			},
		},
		{
			outcome: "complete", latencyMS: 15,
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{
					// Same broadcast exemption key on shard 2 with DIFFERENT group IDs, higher severity, BLANK category (must preserve "operability"), ev2, title+suggestion backfill.
					{
						FindingKey: ex.FindingKey, Category: "", Severity: "critical",
						Title: "Backfilled Title", Message: "Shard 2 hit", Suggestion: "Add approval ticket",
						FingerprintGroupIDs: []string{gidC, gidB}, FactBasis: "evidence", EvidenceIDs: []string{ev2},
					},
					// Non-mounted key on shard 2 -> anti-bleed drops it.
					{
						FindingKey: "skill.99999999-0000-4000-8000-000000000099", Category: "security", Severity: "critical",
						Title: "Bleed", Message: "Must drop", FingerprintGroupIDs: []string{gidB}, FactBasis: "model_only",
					},
				},
			},
		},
		{
			outcome: "complete", latencyMS: 8,
			lastResp: &provider.Response{
				Outcome: "complete",
				Findings: []provider.Finding{
					{
						FindingKey: exp1.FindingKey, Category: "", Severity: "info",
						Title: "", Message: "Low note", Suggestion: "Tune",
						FingerprintGroupIDs: []string{gidA}, FactBasis: "model_only",
					},
					{
						// Duplicate <exp> finding with critical -> clamped to low (same rank => else branch must backfill empty Category).
						FindingKey: exp1.FindingKey, Category: "performance", Severity: "critical",
						Title: "Exp Title", Message: "High note", Suggestion: "",
						FingerprintGroupIDs: []string{gidB}, FactBasis: "model_only",
					},
				},
			},
		},
	}

	// Put skA (model_only) and skB (model_only) on shard 1 as duplicates to exercise mixed fact_basis branches cleanly.
	results[0].lastResp.Findings = append(results[0].lastResp.Findings,
		provider.Finding{
			FindingKey: skA.FindingKey, Category: "correctness", Severity: "high",
			Title: "A2", Message: "M2", FingerprintGroupIDs: []string{gidB}, FactBasis: "model_only",
		},
		provider.Finding{
			FindingKey: skB.FindingKey, Category: "correctness", Severity: "high",
			Title: "B2", Message: "Model note", FingerprintGroupIDs: []string{gidC}, FactBasis: "model_only",
		},
	)

	out := &stageOutcome{}
	validEv := map[string]bool{ev1: true, ev2: true}
	mandatory := map[string]string{ex.FindingKey: "critical", skA.FindingKey: "high", skB.FindingKey: "high", skC.FindingKey: "high"}
	advisory := map[string]string{exp1.FindingKey: "low"}

	resp, _, tel := mergeExclusiveShardedResults(
		"run-dedup", "en-US", provider.ShardingStrategySemantic,
		out, items, results, validEv, []agent.SkillInjection{ex, skA, skB, skC}, mandatory, advisory, 20,
	)
	if tel.ShardingStrategy != provider.ShardingStrategySemantic || tel.BroadcastExemptionCount != 1 {
		t.Fatalf("unexpected telemetry strategy/broadcast: %+v", tel)
	}
	if !reflect.DeepEqual(tel.ShardRuleCounts, []int{3, 2, 1}) {
		t.Fatalf("unexpected shard_rule_counts: %v", tel.ShardRuleCounts)
	}
	if tel.AntiBleedDroppedCount != 1 || tel.ExpClampedCount != 1 || tel.MergedDedupCount != 4 {
		t.Fatalf("unexpected anti-bleed/clamp/dedup counts: %+v", tel)
	}
	if !out.evidenceIncomplete || resp.Outcome != "partial" {
		t.Fatalf("expected evidenceIncomplete=true and partial from skB invalid cite, got %v %s", out.evidenceIncomplete, resp.Outcome)
	}

	byKey := map[string]provider.Finding{}
	for _, f := range resp.Findings {
		if _, dup := byKey[f.FindingKey]; dup {
			t.Fatalf("duplicate finding_key emitted by merger: %s", f.FindingKey)
		}
		byKey[f.FindingKey] = f
	}
	if len(byKey) != 4 {
		t.Fatalf("expected 4 unique merged findings, got %d: %+v", len(byKey), resp.Findings)
	}
	gotEx := byKey[ex.FindingKey]
	if gotEx.Severity != "critical" || gotEx.Category != "operability" || gotEx.Title != "Backfilled Title" || gotEx.Suggestion != "Add approval ticket" {
		t.Fatalf("ex merge fields wrong (blank higher-sev Category must not erase existing): %+v", gotEx)
	}
	if !reflect.DeepEqual(gotEx.FingerprintGroupIDs, []string{gidA, gidB, gidC}) {
		t.Fatalf("ex group union wrong: %v", gotEx.FingerprintGroupIDs)
	}
	if gotEx.FactBasis != "evidence" || !reflect.DeepEqual(gotEx.EvidenceIDs, []string{ev1, ev2}) {
		t.Fatalf("ex evidence union wrong: %+v", gotEx)
	}
	gotA := byKey[skA.FindingKey]
	if gotA.FactBasis != "evidence" || !reflect.DeepEqual(gotA.EvidenceIDs, []string{ev1}) || !reflect.DeepEqual(gotA.FingerprintGroupIDs, []string{gidA, gidB}) {
		t.Fatalf("skA mixed valid evidence + model_only wrong: %+v", gotA)
	}
	gotB := byKey[skB.FindingKey]
	if gotB.FactBasis != "model_only" || len(gotB.EvidenceIDs) != 0 || !reflect.DeepEqual(gotB.FingerprintGroupIDs, []string{gidA, gidC}) {
		t.Fatalf("skB mixed invalid evidence + model_only must downgrade to model_only: %+v", gotB)
	}
	gotExp := byKey[exp1.FindingKey]
	if gotExp.Severity != "low" || gotExp.Category != "performance" || gotExp.Title != "Exp Title" || gotExp.Suggestion != "Tune" || !reflect.DeepEqual(gotExp.FingerprintGroupIDs, []string{gidA, gidB}) {
		t.Fatalf("exp1 clamped dedup / category backfill wrong: %+v", gotExp)
	}
}

func TestRuleShardingSemantic_BucketPriorityAllExemptAndContextWindowSplit(t *testing.T) {
	// Finding #5: bucket priority collision checks (opaque keys/names so prose rules run).
	collisionCases := []struct {
		name string
		text string
		want semanticRuleBucket
	}{
		{
			name: "rule_q1",
			text: "Predicate causes index degradation and full table scan.",
			want: semanticBucketQueryPerfScan,
		},
		{
			name: "rule_dml1",
			text: "INSERT IGNORE silently swallows primary key conflicts.",
			want: semanticBucketDMLWriteSafety,
		},
		{
			name: "rule_ddl1",
			text: "ALTER TABLE blocks concurrent writes during table rebuild.",
			want: semanticBucketDDLTableColumn,
		},
		{
			name: "rule_ddl_pwd",
			text: "CREATE TABLE column for user password hash must use VARCHAR(255).",
			want: semanticBucketDDLTableColumn,
		},
	}
	for i, tc := range collisionCases {
		sk := makeNamedTestSkill(500+i, "", tc.name, tc.text)
		if got := classifySemanticBucket(sk); got != tc.want {
			t.Fatalf("case %s (%q) bucket=%s, want %s", tc.name, tc.text, got, tc.want)
		}
	}

	// Finding #6: all-exemption input > shardSize must split evenly with broadcast=0 and zero duplication.
	allExempt := make([]agent.SkillInjection, 0, 25)
	for i := 1; i <= 25; i++ {
		allExempt = append(allExempt, makeNamedTestSkill(i, "", fmt.Sprintf("ex_only_%02d", i), "Exemption clause for maintenance window."))
	}
	groups, bcast := planSemanticSkillShards(allExempt, allExempt, 20)
	if bcast != 0 || len(groups) != 2 || len(groups[0].rawSkills) != 13 || len(groups[1].rawSkills) != 12 {
		t.Fatalf("expected 2 balanced all-exemption shards [13,12] with bcast=0, got bcast=%d n=%d lens=[%d,%d]",
			bcast, len(groups), len(groups[0].rawSkills), len(groups[1].rawSkills))
	}
	seenAll := map[string]int{}
	for _, g := range groups {
		for _, sk := range g.rawSkills {
			seenAll[sk.FindingKey]++
		}
	}
	if len(seenAll) != 25 {
		t.Fatalf("expected 25 unique exemptions, got %d", len(seenAll))
	}
	for k, c := range seenAll {
		if c != 1 {
			t.Fatalf("all-exemption rule %s duplicated (%d times)", k, c)
		}
	}

	// Finding #2: hasContextWindow sub-splitting preserves broadcast exemptions across EVERY sub-batch.
	makeBuildReq := func() ruleBatchRequestBuilder {
		return func(_ context.Context, rawSk, _ []agent.SkillInjection, _ []*knowledge.Entry, _ []*knowledge.Entry) (provider.Request, error) {
			var b strings.Builder
			b.WriteString("BASE")
			for _, sk := range rawSk {
				b.WriteString("\n")
				b.WriteString(sk.FindingKey)
				b.WriteString(": ")
				b.WriteString(sk.KnowledgeText)
			}
			return provider.Request{SystemPrompt: b.String()}, nil
		}
	}

	t.Run("subsplit_large_semantic_shards", func(t *testing.T) {
		skills := make([]agent.SkillInjection, 0, 26)
		ex := makeNamedTestSkill(1, "", "ops_ex_1", "Operational context exemption clause.")
		skills = append(skills, ex)
		pad := strings.Repeat("x", 900)
		for i := 2; i <= 26; i++ {
			skills = append(skills, makeNamedTestSkill(i, "", fmt.Sprintf("ddl_big_%02d", i), "CREATE TABLE rule "+pad))
		}
		ep := provider.Endpoint{Configuration: map[string]any{"context_window": float64(5000), "max_tokens": float64(512)}}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), ep, true, cfg, skills, skills, nil, nil, makeBuildReq())
		if err != nil {
			t.Fatalf("planExclusiveRuleBatches context-window failed: %v", err)
		}
		if len(batches) < 3 {
			t.Fatalf("expected tight context_window to sub-split into >= 3 skill batches, got %d", len(batches))
		}
		for i, b := range batches {
			if b.broadcastExemptionCount != 1 {
				t.Fatalf("batch %d broadcastExemptionCount=%d, want 1", i, b.broadcastExemptionCount)
			}
			if !b.allowedKeys[ex.FindingKey] {
				t.Fatalf("batch %d missing broadcast exemption %s in allowedKeys", i, ex.FindingKey)
			}
			found := 0
			for _, sk := range b.rawSkills {
				if sk.FindingKey == ex.FindingKey {
					found++
				}
			}
			if found != 1 {
				t.Fatalf("batch %d contains broadcast exemption %d times, want 1", i, found)
			}
		}
	})

	t.Run("subsplit_small_skill_set_under_shard_size", func(t *testing.T) {
		skills := make([]agent.SkillInjection, 0, 8)
		ex := makeNamedTestSkill(1, "", "ops_ex_small", "Approved maintenance window bypass check.")
		skills = append(skills, ex)
		pad := strings.Repeat("y", 1100)
		for i := 2; i <= 8; i++ {
			skills = append(skills, makeNamedTestSkill(i, "", fmt.Sprintf("ddl_small_%02d", i), "CREATE TABLE rule "+pad))
		}
		ep := provider.Endpoint{Configuration: map[string]any{"context_window": float64(5000), "max_tokens": float64(512)}}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), ep, true, cfg, skills, skills, nil, nil, makeBuildReq())
		if err != nil {
			t.Fatalf("small context-window subsplit failed: %v", err)
		}
		if len(batches) < 2 {
			t.Fatalf("expected tight context_window to split <= shardSize set into >= 2 batches, got %d", len(batches))
		}
		for i, b := range batches {
			if b.broadcastExemptionCount != 1 || !b.allowedKeys[ex.FindingKey] {
				t.Fatalf("batch %d missing broadcast exemption metadata: count=%d allowed=%v", i, b.broadcastExemptionCount, b.allowedKeys[ex.FindingKey])
			}
		}
	})
}

func TestRuleShardingSemantic_SingleSkillShardPreservesOriginalOrder(t *testing.T) {
	// Deliberately scrambled (non-UUID-sorted, mixed-domain) order with matching compiled markers.
	rawSkills := []agent.SkillInjection{
		makeNamedTestSkill(90, "skill.z-dml-90", "dml_last", "UPDATE statement requires WHERE clause."),
		makeNamedTestSkill(10, "builtin.ddl-require-primary-key", "ddl_pk", "CREATE TABLE requires PRIMARY KEY."),
		makeNamedTestSkill(50, "skill.m-exempt-50", "ops_exempt", "Operational context exemption clause."),
		makeNamedTestSkill(30, "skill.c-query-30", "query_scan", "SELECT DISTINCT * causes full table scan."),
		makeNamedTestSkill(70, "skill.a-ddl-70", "ddl_comment", "CREATE TABLE must define table comment."),
	}
	compiledSkills := make([]agent.SkillInjection, len(rawSkills))
	for i, sk := range rawSkills {
		cp := sk
		cp.KnowledgeText = fmt.Sprintf("[compiled-idx-%d] %s", i, sk.KnowledgeText)
		compiledSkills[i] = cp
	}
	exps := []*knowledge.Entry{makeTestKnowledge(1, "low")}

	wantOrder := func(t *testing.T, gotRaw, gotComp []agent.SkillInjection, wantCompLen int) {
		t.Helper()
		if len(gotRaw) != len(rawSkills) {
			t.Fatalf("raw len=%d, want %d", len(gotRaw), len(rawSkills))
		}
		if len(gotComp) != wantCompLen {
			t.Fatalf("compiled len=%d, want %d", len(gotComp), wantCompLen)
		}
		for i := range rawSkills {
			if gotRaw[i].FindingKey != rawSkills[i].FindingKey || gotRaw[i].ToolID != rawSkills[i].ToolID {
				t.Fatalf("raw[%d]=%s, want original %s", i, gotRaw[i].FindingKey, rawSkills[i].FindingKey)
			}
			if i < wantCompLen && (gotComp[i].FindingKey != compiledSkills[i].FindingKey || gotComp[i].KnowledgeText != compiledSkills[i].KnowledgeText) {
				t.Fatalf("compiled[%d]=%s (%q), want original %s (%q)", i, gotComp[i].FindingKey, gotComp[i].KnowledgeText, compiledSkills[i].FindingKey, compiledSkills[i].KnowledgeText)
			}
		}
	}

	t.Run("preserve_helper_alignment_and_defensive_copy", func(t *testing.T) {
		full := preserveOriginalSkillShardGroup(rawSkills, compiledSkills)
		wantOrder(t, full.rawSkills, full.compiledSkills, len(compiledSkills))
		full.rawSkills[0].Name = "mutated"
		full.compiledSkills[0].Name = "mutated"
		if rawSkills[0].Name == "mutated" || compiledSkills[0].Name == "mutated" {
			t.Fatal("preserveOriginalSkillShardGroup must not alias caller slices")
		}
		shorter := preserveOriginalSkillShardGroup(rawSkills, compiledSkills[:2])
		wantOrder(t, shorter.rawSkills, shorter.compiledSkills, 2)
		nilComp := preserveOriginalSkillShardGroup(rawSkills, nil)
		wantOrder(t, nilComp.rawSkills, nilComp.compiledSkills, 0)
	})

	t.Run("no_context_window_single_shard_and_zero_shard_size", func(t *testing.T) {
		for _, sz := range []int{0, len(rawSkills), 25} {
			groups, bcast := planSemanticSkillShards(rawSkills, compiledSkills, sz)
			if bcast != 0 || len(groups) != 1 {
				t.Fatalf("shardSize=%d expected 1 shard with bcast=0, got %d bcast=%d", sz, len(groups), bcast)
			}
			wantOrder(t, groups[0].rawSkills, groups[0].compiledSkills, len(compiledSkills))
		}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, rawSkills, compiledSkills, exps, exps, nil)
		if err != nil {
			t.Fatalf("planExclusiveRuleBatches failed: %v", err)
		}
		if len(batches) != 2 || batches[0].shardKind != ruleShardSkill || batches[1].shardKind != ruleShardExp {
			t.Fatalf("expected [skill, exp] shards, got len=%d", len(batches))
		}
		if batches[0].broadcastExemptionCount != 0 {
			t.Fatalf("expected broadcastExemptionCount=0, got %d", batches[0].broadcastExemptionCount)
		}
		wantOrder(t, batches[0].rawSkills, batches[0].compiledSkills, len(compiledSkills))
	})

	makeBuildReq := func() ruleBatchRequestBuilder {
		return func(_ context.Context, rawSk, _ []agent.SkillInjection, _ []*knowledge.Entry, _ []*knowledge.Entry) (provider.Request, error) {
			var b strings.Builder
			b.WriteString("BASE")
			for _, sk := range rawSk {
				b.WriteString("\n")
				b.WriteString(sk.FindingKey)
				b.WriteString(": ")
				b.WriteString(sk.KnowledgeText)
			}
			return provider.Request{SystemPrompt: b.String()}, nil
		}
	}

	t.Run("context_window_single_shard_preserves_order", func(t *testing.T) {
		ep := provider.Endpoint{Configuration: map[string]any{"context_window": float64(32768), "max_tokens": float64(512)}}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), ep, true, cfg, rawSkills, compiledSkills, exps, exps, makeBuildReq())
		if err != nil {
			t.Fatalf("planExclusiveRuleBatches with generous context_window failed: %v", err)
		}
		if len(batches) != 2 || batches[0].shardKind != ruleShardSkill || batches[1].shardKind != ruleShardExp {
			t.Fatalf("expected [skill, exp] shards, got len=%d", len(batches))
		}
		if batches[0].broadcastExemptionCount != 0 {
			t.Fatalf("expected broadcastExemptionCount=0, got %d", batches[0].broadcastExemptionCount)
		}
		wantOrder(t, batches[0].rawSkills, batches[0].compiledSkills, len(compiledSkills))
		if len(batches[0].allowedKeys) != len(rawSkills) {
			t.Fatalf("allowedKeys len=%d, want %d", len(batches[0].allowedKeys), len(rawSkills))
		}
	})

	t.Run("context_window_forced_subsplit_broadcasts_and_aligns_compiled", func(t *testing.T) {
		pad := strings.Repeat("z", 1100)
		paddedRaw := make([]agent.SkillInjection, len(rawSkills))
		paddedComp := make([]agent.SkillInjection, len(rawSkills))
		for i, sk := range rawSkills {
			paddedRaw[i] = sk
			if sk.Name != "ops_exempt" {
				paddedRaw[i].KnowledgeText = sk.KnowledgeText + " " + pad
			}
			paddedComp[i] = paddedRaw[i]
			paddedComp[i].KnowledgeText = fmt.Sprintf("[compiled-idx-%d] %s", i, paddedRaw[i].KnowledgeText)
		}
		ep := provider.Endpoint{Configuration: map[string]any{"context_window": float64(3200), "max_tokens": float64(256)}}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), ep, true, cfg, paddedRaw, paddedComp, nil, nil, makeBuildReq())
		if err != nil {
			t.Fatalf("forced subsplit failed: %v", err)
		}
		if len(batches) < 2 {
			t.Fatalf("expected >= 2 sub-batches under tight context_window, got %d", len(batches))
		}
		exemptKey := rawSkills[2].FindingKey
		for bi, b := range batches {
			if b.broadcastExemptionCount != 1 || !b.allowedKeys[exemptKey] {
				t.Fatalf("batch %d missing broadcast exemption metadata: count=%d allowed=%v", bi, b.broadcastExemptionCount, b.allowedKeys[exemptKey])
			}
			if len(b.rawSkills) != len(b.compiledSkills) {
				t.Fatalf("batch %d raw/compiled len mismatch: %d vs %d", bi, len(b.rawSkills), len(b.compiledSkills))
			}
			for i := range b.rawSkills {
				if b.rawSkills[i].FindingKey != b.compiledSkills[i].FindingKey {
					t.Fatalf("batch %d idx %d misaligned: raw=%s comp=%s", bi, i, b.rawSkills[i].FindingKey, b.compiledSkills[i].FindingKey)
				}
			}
		}
	})

	t.Run("context_window_broadcast_recollapse_preserves_order", func(t *testing.T) {
		paddedRaw := make([]agent.SkillInjection, len(rawSkills))
		paddedComp := make([]agent.SkillInjection, len(rawSkills))
		for i, sk := range rawSkills {
			paddedRaw[i] = sk
			if sk.Name == "ops_exempt" {
				paddedRaw[i].KnowledgeText = sk.KnowledgeText + " " + strings.Repeat("e", 2000)
			} else {
				paddedRaw[i].KnowledgeText = sk.KnowledgeText + " " + strings.Repeat("r", 1700)
			}
			paddedComp[i] = paddedRaw[i]
			paddedComp[i].KnowledgeText = fmt.Sprintf("[compiled-idx-%d] %s", i, paddedRaw[i].KnowledgeText)
		}
		ep := provider.Endpoint{Configuration: map[string]any{"context_window": float64(6000), "max_tokens": float64(256)}}
		directSub, _, err := planRuleBatches(context.Background(), ep, paddedRaw, paddedComp, nil, nil, makeBuildReq())
		if err != nil {
			t.Fatalf("direct planRuleBatches failed: %v", err)
		}
		if len(directSub) < 2 {
			t.Fatalf("expected direct planRuleBatches to split into >= 2 batches, got %d", len(directSub))
		}
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategySemantic,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), ep, true, cfg, paddedRaw, paddedComp, nil, nil, makeBuildReq())
		if err != nil {
			t.Fatalf("recollapse planExclusiveRuleBatches failed: %v", err)
		}
		if len(batches) != 1 {
			t.Fatalf("expected 1 emitted skill shard after broadcast re-collapse, got %d", len(batches))
		}
		if batches[0].shardKind != ruleShardSkill {
			t.Fatalf("expected shardKind=%v, got %v", ruleShardSkill, batches[0].shardKind)
		}
		if batches[0].broadcastExemptionCount != 0 {
			t.Fatalf("expected broadcastExemptionCount=0, got %d", batches[0].broadcastExemptionCount)
		}
		if len(batches[0].allowedKeys) != len(paddedRaw) {
			t.Fatalf("allowedKeys len=%d, want %d", len(batches[0].allowedKeys), len(paddedRaw))
		}
		if len(batches[0].rawSkills) != len(paddedRaw) || len(batches[0].compiledSkills) != len(paddedComp) {
			t.Fatalf("raw/compiled len=%d/%d, want %d/%d", len(batches[0].rawSkills), len(batches[0].compiledSkills), len(paddedRaw), len(paddedComp))
		}
		for i := range paddedRaw {
			if batches[0].rawSkills[i].FindingKey != paddedRaw[i].FindingKey ||
				batches[0].rawSkills[i].ToolID != paddedRaw[i].ToolID ||
				batches[0].rawSkills[i].KnowledgeText != paddedRaw[i].KnowledgeText {
				t.Fatalf("raw[%d]=%s mismatch vs original %s", i, batches[0].rawSkills[i].FindingKey, paddedRaw[i].FindingKey)
			}
			if batches[0].compiledSkills[i].FindingKey != paddedComp[i].FindingKey ||
				batches[0].compiledSkills[i].ToolID != paddedComp[i].ToolID ||
				batches[0].compiledSkills[i].KnowledgeText != paddedComp[i].KnowledgeText {
				t.Fatalf("compiled[%d]=%s mismatch vs original %s", i, batches[0].compiledSkills[i].FindingKey, paddedComp[i].FindingKey)
			}
		}
	})

	t.Run("legacy_uuid_still_sorts_by_finding_key", func(t *testing.T) {
		cfg := provider.ResolveRuleShardingConfig(map[string]any{
			provider.ConfigKeyEnableRuleSharding: true,
			provider.ConfigKeyShardingStrategy:   provider.ShardingStrategyLegacyUUID,
			provider.ConfigKeySkillShardSize:     float64(25),
		})
		batches, _, err := planExclusiveRuleBatches(context.Background(), provider.Endpoint{}, false, cfg, rawSkills, compiledSkills, exps, exps, nil)
		if err != nil {
			t.Fatalf("legacy_uuid planExclusiveRuleBatches failed: %v", err)
		}
		if len(batches) != 2 || batches[0].shardKind != ruleShardSkill {
			t.Fatalf("expected [skill, exp] shards, got len=%d", len(batches))
		}
		for i := 1; i < len(batches[0].rawSkills); i++ {
			if batches[0].rawSkills[i-1].FindingKey > batches[0].rawSkills[i].FindingKey {
				t.Fatalf("legacy_uuid must remain sorted by finding_key ascending at idx %d", i)
			}
		}
		for i := range batches[0].rawSkills {
			if batches[0].rawSkills[i].FindingKey != batches[0].compiledSkills[i].FindingKey {
				t.Fatalf("legacy_uuid raw/compiled misaligned at idx %d", i)
			}
		}
	})
}
