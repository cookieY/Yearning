// rule_sharding.go implements deterministic exclusive rule partitioning and
// independent non-blocking advisory experience (<exp>) track planning.
package application

import (
	"context"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type ruleShardKind uint8

const (
	ruleShardLegacy ruleShardKind = iota
	ruleShardSkill
	ruleShardExp
)

// RuleShardingTelemetry records structured observability metrics for one
// exclusive rule-sharded stage execution (attached to out.summary and zap logs).
type RuleShardingTelemetry struct {
	ShardingEnabled         bool    `json:"sharding_enabled"`
	ShardingStrategy        string  `json:"sharding_strategy"`
	ShardingMinTotalRules   int     `json:"sharding_min_total_rules,omitempty"`
	StrippedBuiltinCount    int     `json:"stripped_builtin_count,omitempty"`
	SkillShardCount         int     `json:"skill_shard_count"`
	ExpShardCount           int     `json:"exp_shard_count"`
	BroadcastExemptionCount int     `json:"broadcast_exemption_count"`
	ShardRuleCounts         []int   `json:"shard_rule_counts"`
	TotalPromptTokens       int64   `json:"total_prompt_tokens"`
	TotalCompletionTokens   int64   `json:"total_completion_tokens"`
	ShardLatenciesMS        []int64 `json:"shard_latencies_ms"`
	WallClockMS             int64   `json:"wall_clock_ms"`
	DegradedExpShards       int     `json:"degraded_exp_shards"`
	AntiBleedDroppedCount   int     `json:"anti_bleed_dropped_count"`
	ExpClampedCount         int     `json:"exp_clamped_count"`
	MergedDedupCount        int     `json:"merged_dedup_count"`
}

func primaryRuleShardingConfig(chain *provider.Chain) provider.RuleShardingConfig {
	if chain == nil || len(chain.Endpoints) == 0 {
		return provider.ResolveRuleShardingConfig(nil)
	}
	return provider.ResolveRuleShardingConfig(chain.Endpoints[0].Configuration)
}

func primaryStripDeterministicBuiltinEnabled(chain *provider.Chain) bool {
	if chain == nil || len(chain.Endpoints) == 0 {
		return false
	}
	return provider.StripDeterministicBuiltinRulesEnabled(chain.Endpoints[0].Configuration)
}

func shouldTriggerExclusiveRuleSharding(cfg provider.RuleShardingConfig, skillCount, expCount int) bool {
	if !cfg.Enabled {
		return false
	}
	if cfg.MinTotalRules > 0 &&
		skillCount <= cfg.SkillShardSize &&
		expCount <= cfg.ExpShardSize &&
		(skillCount+expCount) < cfg.MinTotalRules {
		return false
	}
	return skillCount > cfg.SkillShardSize || (skillCount > 0 && expCount > 0) || expCount > cfg.ExpShardSize
}

func balancedChunkRanges(n, maxChunk int) [][2]int {
	if n <= 0 {
		return nil
	}
	if maxChunk <= 0 || n <= maxChunk {
		return [][2]int{{0, n}}
	}
	chunks := (n + maxChunk - 1) / maxChunk
	base := n / chunks
	rem := n % chunks
	out := make([][2]int, 0, chunks)
	offset := 0
	for i := 0; i < chunks; i++ {
		size := base
		if i < rem {
			size++
		}
		out = append(out, [2]int{offset, offset + size})
		offset += size
	}
	return out
}

type indexedSkillPair struct {
	raw      agent.SkillInjection
	compiled agent.SkillInjection
	hasComp  bool
}

func sortSkillsByFindingKey(raw, compiled []agent.SkillInjection) ([]agent.SkillInjection, []agent.SkillInjection) {
	if len(raw) == 0 {
		return nil, nil
	}
	pairs := make([]indexedSkillPair, len(raw))
	for i := range raw {
		pairs[i].raw = raw[i]
		if i < len(compiled) {
			pairs[i].compiled = compiled[i]
			pairs[i].hasComp = true
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		ki, kj := strings.TrimSpace(pairs[i].raw.FindingKey), strings.TrimSpace(pairs[j].raw.FindingKey)
		if ki != kj {
			return ki < kj
		}
		if pairs[i].raw.ToolID != pairs[j].raw.ToolID {
			return pairs[i].raw.ToolID < pairs[j].raw.ToolID
		}
		return pairs[i].raw.Name < pairs[j].raw.Name
	})
	outRaw := make([]agent.SkillInjection, len(pairs))
	var outComp []agent.SkillInjection
	if len(compiled) > 0 {
		outComp = make([]agent.SkillInjection, 0, len(pairs))
	}
	for i, p := range pairs {
		outRaw[i] = p.raw
		if len(compiled) > 0 && p.hasComp {
			outComp = append(outComp, p.compiled)
		}
	}
	return outRaw, outComp
}

type indexedKnowledgePair struct {
	raw      *knowledge.Entry
	compiled *knowledge.Entry
	hasComp  bool
}

func sortKnowledgeByFindingKey(raw, compiled []*knowledge.Entry) ([]*knowledge.Entry, []*knowledge.Entry) {
	if len(raw) == 0 {
		return nil, nil
	}
	pairs := make([]indexedKnowledgePair, 0, len(raw))
	for i := range raw {
		if raw[i] == nil {
			continue
		}
		var comp *knowledge.Entry
		hasComp := false
		if i < len(compiled) && compiled[i] != nil {
			comp = compiled[i]
			hasComp = true
		}
		pairs = append(pairs, indexedKnowledgePair{raw: raw[i], compiled: comp, hasComp: hasComp})
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		ki, kj := strings.TrimSpace(pairs[i].raw.FindingKey), strings.TrimSpace(pairs[j].raw.FindingKey)
		if ki != kj {
			return ki < kj
		}
		return pairs[i].raw.ID < pairs[j].raw.ID
	})
	outRaw := make([]*knowledge.Entry, len(pairs))
	var outComp []*knowledge.Entry
	if len(compiled) > 0 {
		outComp = make([]*knowledge.Entry, 0, len(pairs))
	}
	for i, p := range pairs {
		outRaw[i] = p.raw
		if len(compiled) > 0 && p.hasComp {
			outComp = append(outComp, p.compiled)
		}
	}
	return outRaw, outComp
}

func skillKeySet(skills []agent.SkillInjection) map[string]bool {
	out := make(map[string]bool, len(skills))
	for _, sk := range skills {
		if k := strings.TrimSpace(sk.FindingKey); k != "" {
			out[k] = true
		}
	}
	return out
}

func knowledgeKeySet(entries []*knowledge.Entry) map[string]bool {
	out := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e != nil {
			if k := strings.TrimSpace(e.FindingKey); k != "" {
				out[k] = true
			}
		}
	}
	return out
}

// planExclusiveRuleBatches deterministically partitions skills into mutually
// exclusive shards S_1..S_m (knowledge=[]) and advisory experience entries into
// independent non-blocking shards E_1..E_k (skills=[]). When a provider context
// window is configured, each shard is further bounded via planRuleBatches
// without ever re-mixing skills and experience entries.
func planExclusiveRuleBatches(
	ctx context.Context,
	budgetEp provider.Endpoint,
	hasContextWindow bool,
	cfg provider.RuleShardingConfig,
	rawSkills, compiledSkills []agent.SkillInjection,
	rawKnowledge, compiledKnowledge []*knowledge.Entry,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	sortedRawKnowledge, sortedCompKnowledge := sortKnowledgeByFindingKey(rawKnowledge, compiledKnowledge)

	var out []ruleBatch
	var lastPlan ruleBudgetPlan

	if cfg.ShardingStrategy == provider.ShardingStrategySemantic {
		skillBatches, plan, err := planSemanticExclusiveSkillBatches(
			ctx, budgetEp, hasContextWindow, cfg.SkillShardSize,
			rawSkills, compiledSkills, buildReq,
		)
		if err != nil {
			return nil, plan, err
		}
		lastPlan = plan
		out = append(out, skillBatches...)
	} else {
		sortedRawSkills, sortedCompSkills := sortSkillsByFindingKey(rawSkills, compiledSkills)
		for _, rg := range balancedChunkRanges(len(sortedRawSkills), cfg.SkillShardSize) {
			rSkills := sortedRawSkills[rg[0]:rg[1]]
			var cSkills []agent.SkillInjection
			if rg[1] <= len(sortedCompSkills) {
				cSkills = sortedCompSkills[rg[0]:rg[1]]
			}
			sub, plan, err := packTypedShard(ctx, budgetEp, hasContextWindow, ruleShardSkill, rSkills, cSkills, nil, nil, buildReq)
			if err != nil {
				return nil, plan, err
			}
			lastPlan = plan
			out = append(out, sub...)
		}
	}

	for _, rg := range balancedChunkRanges(len(sortedRawKnowledge), cfg.ExpShardSize) {
		rKnow := sortedRawKnowledge[rg[0]:rg[1]]
		var cKnow []*knowledge.Entry
		if rg[1] <= len(sortedCompKnowledge) {
			cKnow = sortedCompKnowledge[rg[0]:rg[1]]
		}
		sub, plan, err := packTypedShard(ctx, budgetEp, hasContextWindow, ruleShardExp, nil, nil, rKnow, cKnow, buildReq)
		if err != nil {
			return nil, plan, err
		}
		lastPlan = plan
		out = append(out, sub...)
	}

	return out, lastPlan, nil
}

func mergeSkillSlices(prefix, rest []agent.SkillInjection) []agent.SkillInjection {
	if len(prefix) == 0 && len(rest) == 0 {
		return nil
	}
	out := make([]agent.SkillInjection, 0, len(prefix)+len(rest))
	out = append(out, prefix...)
	out = append(out, rest...)
	return out
}

func planSemanticSkillNoWindow(rawSkills, compiledSkills []agent.SkillInjection, shardSize int) []ruleBatch {
	groups, broadcastCount := planSemanticSkillShards(rawSkills, compiledSkills, shardSize)
	out := make([]ruleBatch, 0, len(groups))
	for _, grp := range groups {
		out = append(out, ruleBatch{
			rawSkills:               grp.rawSkills,
			compiledSkills:          grp.compiledSkills,
			shardKind:               ruleShardSkill,
			allowedKeys:             skillKeySet(grp.rawSkills),
			broadcastExemptionCount: broadcastCount,
		})
	}
	return out
}

func planSemanticAllExemptWithWindow(
	ctx context.Context,
	budgetEp provider.Endpoint,
	pairs []indexedSkillPair,
	hasCompiled bool,
	effectiveCap int,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	var out []ruleBatch
	var lastPlan ruleBudgetPlan
	for _, rg := range balancedChunkRanges(len(pairs), effectiveCap) {
		grp := materializeSkillShardGroup(pairs[rg[0]:rg[1]], hasCompiled)
		sub, plan, err := packTypedShard(ctx, budgetEp, true, ruleShardSkill, grp.rawSkills, grp.compiledSkills, nil, nil, buildReq)
		if err != nil {
			return nil, plan, err
		}
		lastPlan = plan
		out = append(out, sub...)
	}
	return out, lastPlan, nil
}

func planSemanticBroadcastBatches(
	ctx context.Context,
	budgetEp provider.Endpoint,
	bcastGrp skillShardGroup,
	regularGroups [][]indexedSkillPair,
	hasCompiled bool,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	wrappedBuildReq := buildReq
	if len(bcastGrp.rawSkills) > 0 {
		wrappedBuildReq = func(reqCtx context.Context, rawSk, compSk []agent.SkillInjection, rawKb, compKb []*knowledge.Entry) (provider.Request, error) {
			return buildReq(
				reqCtx,
				mergeSkillSlices(bcastGrp.rawSkills, rawSk),
				mergeSkillSlices(bcastGrp.compiledSkills, compSk),
				rawKb, compKb,
			)
		}
	}
	var regularSub []ruleBatch
	var lastPlan ruleBudgetPlan
	for _, rg := range regularGroups {
		grp := materializeSkillShardGroup(rg, hasCompiled)
		sub, plan, err := planRuleBatches(ctx, budgetEp, grp.rawSkills, grp.compiledSkills, nil, nil, wrappedBuildReq)
		if err != nil {
			return nil, plan, err
		}
		lastPlan = plan
		regularSub = append(regularSub, sub...)
	}
	broadcastCount := 0
	if len(regularSub) >= 2 {
		broadcastCount = len(bcastGrp.rawSkills)
	}
	out := make([]ruleBatch, 0, len(regularSub))
	for _, sb := range regularSub {
		mergedRaw := mergeSkillSlices(bcastGrp.rawSkills, sb.rawSkills)
		out = append(out, ruleBatch{
			rawSkills:               mergedRaw,
			compiledSkills:          mergeSkillSlices(bcastGrp.compiledSkills, sb.compiledSkills),
			estimatedTokens:         sb.estimatedTokens,
			shardKind:               ruleShardSkill,
			allowedKeys:             skillKeySet(mergedRaw),
			broadcastExemptionCount: broadcastCount,
		})
	}
	return out, lastPlan, nil
}

// planSemanticExclusiveSkillBatches plans semantically grouped skill shards while
// ensuring broadcast exemptions are preserved (and accurately counted) even when
// provider context_window further splits a group into multiple sub-batches.
func planSemanticExclusiveSkillBatches(
	ctx context.Context,
	budgetEp provider.Endpoint,
	hasContextWindow bool,
	shardSize int,
	rawSkills, compiledSkills []agent.SkillInjection,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	if len(rawSkills) == 0 {
		return nil, ruleBudgetPlan{}, nil
	}
	if !hasContextWindow || buildReq == nil {
		return planSemanticSkillNoWindow(rawSkills, compiledSkills, shardSize), ruleBudgetPlan{}, nil
	}
	// Single-shard fast path preserves original request stream order without sorting.
	if shardSize <= 0 || len(rawSkills) <= shardSize {
		origGrp := preserveOriginalSkillShardGroup(rawSkills, compiledSkills)
		sub, plan, err := planRuleBatches(ctx, budgetEp, origGrp.rawSkills, origGrp.compiledSkills, nil, nil, buildReq)
		if err != nil {
			return nil, plan, err
		}
		if len(sub) <= 1 {
			for i := range sub {
				sub[i].shardKind = ruleShardSkill
				sub[i].allowedKeys = skillKeySet(sub[i].rawSkills)
				sub[i].broadcastExemptionCount = 0
			}
			return sub, plan, nil
		}
	}
	hasCompiled := len(compiledSkills) > 0
	pairs := sortSkillPairsByFindingKey(rawSkills, compiledSkills)
	effectiveCap := shardSize
	if effectiveCap <= 0 {
		effectiveCap = len(pairs)
	}
	broadcastPairs, regularGroups, allExempt := splitSemanticExemptionsAndRegularGroups(pairs, effectiveCap)
	var (
		out  []ruleBatch
		plan ruleBudgetPlan
		err  error
	)
	if allExempt {
		out, plan, err = planSemanticAllExemptWithWindow(ctx, budgetEp, pairs, hasCompiled, effectiveCap, buildReq)
	} else {
		out, plan, err = planSemanticBroadcastBatches(ctx, budgetEp, materializeSkillShardGroup(broadcastPairs, hasCompiled), regularGroups, hasCompiled, buildReq)
	}
	if err != nil {
		return nil, plan, err
	}
	if len(out) == 1 {
		origGrp := preserveOriginalSkillShardGroup(rawSkills, compiledSkills)
		out[0].rawSkills = origGrp.rawSkills
		out[0].compiledSkills = origGrp.compiledSkills
		out[0].allowedKeys = skillKeySet(origGrp.rawSkills)
		out[0].broadcastExemptionCount = 0
	}
	return out, plan, nil
}

func planStageRuleBatches(
	ctx context.Context,
	pre *stagePreplanState,
	rawSkills, compiledSkills []agent.SkillInjection,
	rawKnowledge, compiledKnowledge []*knowledge.Entry,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	if pre.useExclusiveSharding {
		return planExclusiveRuleBatches(ctx, pre.budgetEp, pre.hasContextWindow, pre.shardingCfg,
			rawSkills, compiledSkills, rawKnowledge, compiledKnowledge, buildReq)
	}
	return planRuleBatches(ctx, pre.budgetEp, rawSkills, compiledSkills, rawKnowledge, compiledKnowledge, buildReq)
}

func packTypedShard(
	ctx context.Context,
	budgetEp provider.Endpoint,
	hasContextWindow bool,
	kind ruleShardKind,
	rawSkills, compiledSkills []agent.SkillInjection,
	rawKnowledge, compiledKnowledge []*knowledge.Entry,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	if !hasContextWindow || buildReq == nil {
		b := ruleBatch{
			rawSkills:         rawSkills,
			compiledSkills:    compiledSkills,
			rawKnowledge:      rawKnowledge,
			compiledKnowledge: compiledKnowledge,
			shardKind:         kind,
		}
		if kind == ruleShardSkill {
			b.allowedKeys = skillKeySet(rawSkills)
		} else {
			b.allowedKeys = knowledgeKeySet(rawKnowledge)
		}
		return []ruleBatch{b}, ruleBudgetPlan{}, nil
	}
	sub, plan, err := planRuleBatches(ctx, budgetEp, rawSkills, compiledSkills, rawKnowledge, compiledKnowledge, buildReq)
	if err != nil {
		return nil, plan, err
	}
	for i := range sub {
		sub[i].shardKind = kind
		if kind == ruleShardSkill {
			sub[i].allowedKeys = skillKeySet(sub[i].rawSkills)
		} else {
			sub[i].allowedKeys = knowledgeKeySet(sub[i].rawKnowledge)
		}
	}
	return sub, plan, nil
}
