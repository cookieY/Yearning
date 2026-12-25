// rule_sharding_merge.go implements the deterministic, zero-LLM merger for
// mutually exclusive skill shards and independent non-blocking <exp> shards.
package application

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

var reRawUUIDToken = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)

type shardedMergedEntry struct {
	finding            provider.Finding
	isExp              bool
	groupSet           map[string]bool
	validEvSet         map[string]bool
	invalidEvSet       map[string]bool
	hasEvClaim         bool
	hasModelOnlySource bool
	sawInvalidEv       bool
}

func mergeExclusiveShardedResults(
	runID, outputLocale, shardingStrategy string,
	out *stageOutcome,
	items []stageWorkItem,
	results []ruleBatchResult,
	validEvidenceIDs map[string]bool,
	stageSkills []agent.SkillInjection,
	mandatorySeverities, advisoryCaps map[string]string,
	wallClockMS int64,
) (*provider.Response, *provider.Result, RuleShardingTelemetry) {
	if shardingStrategy == "" {
		shardingStrategy = provider.ShardingStrategyLegacyUUID
	}
	telemetry := RuleShardingTelemetry{
		ShardingEnabled:  true,
		ShardingStrategy: shardingStrategy,
		ShardRuleCounts:  make([]int, 0, len(results)),
		ShardLatenciesMS: make([]int64, 0, len(results)),
		WallClockMS:      wallClockMS,
	}
	skillNamesByKey := buildSkillNamesByKey(stageSkills)
	anySkillPartial := false
	anySkillOpenTools := false
	anySkillNilResp := false
	var lastResult *provider.Result

	byKey := make(map[string]*shardedMergedEntry)
	order := make([]string, 0)

	for i, br := range results {
		item := items[i]
		telemetry.TotalPromptTokens += br.promptTokens
		telemetry.TotalCompletionTokens += br.completionTokens
		telemetry.ShardLatenciesMS = append(telemetry.ShardLatenciesMS, br.latencyMS)
		if br.lastResult != nil {
			lastResult = br.lastResult
		}

		if item.batch.shardKind == ruleShardExp {
			telemetry.ExpShardCount++
			telemetry.ShardRuleCounts = append(telemetry.ShardRuleCounts, len(item.batch.rawKnowledge))
			if br.err != nil || br.degradedExp || br.lastResp == nil || br.outcome == "partial" || len(br.lastResp.ToolRequests) > 0 {
				telemetry.DegradedExpShards++
				zap.L().Warn("review_exp_shard_degraded",
					zap.String("review_run_id", runID),
					zap.Int("shard_index", i),
					zap.Bool("had_error", br.err != nil),
					zap.String("outcome", br.outcome))
			}
			if br.lastResp != nil && !br.degradedExp && br.err == nil && len(br.lastResp.ToolRequests) == 0 {
				collectShardedFindings(br.lastResp.Findings, item.batch, validEvidenceIDs, skillNamesByKey, outputLocale,
					mandatorySeverities, advisoryCaps, byKey, &order, &telemetry)
			}
			continue
		}

		telemetry.SkillShardCount++
		telemetry.ShardRuleCounts = append(telemetry.ShardRuleCounts, len(item.batch.rawSkills))
		if item.batch.broadcastExemptionCount > telemetry.BroadcastExemptionCount {
			telemetry.BroadcastExemptionCount = item.batch.broadcastExemptionCount
		}
		p, ot, nr := propagateSkillShardOutcome(out, br)
		anySkillPartial = anySkillPartial || p
		anySkillOpenTools = anySkillOpenTools || ot
		anySkillNilResp = anySkillNilResp || nr
		if br.lastResp != nil {
			collectShardedFindings(br.lastResp.Findings, item.batch, validEvidenceIDs, skillNamesByKey, outputLocale,
				mandatorySeverities, advisoryCaps, byKey, &order, &telemetry)
		}
	}

	mergedFindings, blockingCount, advisoryCount, anySkillInvalidEv := finalizeShardedFindings(byKey, order, mandatorySeverities)
	if anySkillInvalidEv {
		out.evidenceIncomplete = true
	}
	if anySkillNilResp && len(mergedFindings) == 0 {
		return nil, lastResult, telemetry
	}

	mergedOutcome := "complete"
	if anySkillNilResp || anySkillPartial || anySkillOpenTools || out.evidenceIncomplete {
		mergedOutcome = "partial"
	}
	allExpDegraded := telemetry.SkillShardCount == 0 && telemetry.ExpShardCount > 0 && telemetry.DegradedExpShards == telemetry.ExpShardCount
	var openTools []provider.ToolRequest
	if anySkillOpenTools {
		openTools = []provider.ToolRequest{{ToolName: "unresolved_batch_tool_request"}}
	}
	resp := &provider.Response{
		SchemaVersion: 1,
		ReviewRunID:   runID,
		Outcome:       mergedOutcome,
		Summary:       synthesizeShardedSummary(outputLocale, mergedOutcome, blockingCount, advisoryCount, allExpDegraded),
		Findings:      mergedFindings,
		ToolRequests:  openTools,
	}
	out.outcome = mergedOutcome
	return resp, lastResult, telemetry
}

func propagateSkillShardOutcome(out *stageOutcome, br ruleBatchResult) (partial, openTools, nilResp bool) {
	if br.evidenceIncomplete {
		out.evidenceIncomplete = true
	}
	if br.hardEvidenceIncomplete {
		out.hardEvidenceIncomplete = true
	}
	if br.toolExecHardIncomplete {
		out.toolExecHardIncomplete = true
	}
	if br.outcome == "partial" {
		partial = true
	}
	if br.incompleteReason != "" {
		setIncompleteReason(out, br.incompleteReason)
	}
	if br.lastResp == nil {
		out.evidenceIncomplete = true
		out.hardEvidenceIncomplete = true
		return partial, openTools, true
	}
	if len(br.lastResp.ToolRequests) > 0 {
		out.evidenceIncomplete = true
		out.hardEvidenceIncomplete = true
		openTools = true
	}
	return partial, openTools, false
}

func collectShardedFindings(
	findings []provider.Finding,
	batch ruleBatch,
	validEvidenceIDs map[string]bool,
	skillNamesByKey map[string]string,
	outputLocale string,
	mandatorySeverities, advisoryCaps map[string]string,
	byKey map[string]*shardedMergedEntry,
	order *[]string,
	telemetry *RuleShardingTelemetry,
) {
	isExp := batch.shardKind == ruleShardExp

	for _, f := range findings {
		// Pass full-stage maps so fuzzy UUID normalization never rewrites a foreign shard's exact or close key onto this shard.
		normKey, _ := normalizeFindingKey(f.FindingKey, batch.rawSkills, mandatorySeverities, advisoryCaps)
		if !batch.allowedKeys[normKey] {
			telemetry.AntiBleedDroppedCount++
			continue
		}
		f.FindingKey = normKey
		if isExp {
			capSev := (knowledge.Definition{MaxSeverity: advisoryCaps[normKey]}).EffectiveAdvisorySeverity()
			if domain.SeverityRank(domain.Severity(f.Severity)) > domain.SeverityRank(domain.Severity(capSev)) {
				f.Severity = capSev
				telemetry.ExpClampedCount++
			}
		}
		f.Title = scrubShardedProse(f.Title, skillNamesByKey, outputLocale)
		f.Message = scrubShardedProse(f.Message, skillNamesByKey, outputLocale)
		f.Suggestion = scrubShardedProse(f.Suggestion, skillNamesByKey, outputLocale)
		f.FingerprintGroupIDs = sortedUniqueStrings(f.FingerprintGroupIDs)
		validEv, invalidEv := splitEvidenceIDs(f.FactBasis, f.EvidenceIDs, validEvidenceIDs)
		if isExp && f.FactBasis == "evidence" && len(validEv) == 0 {
			// Drop ungrounded <exp> citations without promoting to model_only or tainting stage evidence_incomplete.
			continue
		}
		sawInvalidEv := false
		if !isExp && f.FactBasis == "evidence" {
			sawInvalidEv = len(invalidEv) > 0 || len(validEv) == 0
		}
		// Deduplicate strictly by finding_key so broadcast/cross-shard hits never violate SAN uniqueness.
		dedupKey := f.FindingKey
		upsertShardedFinding(dedupKey, f, isExp, validEv, invalidEv, sawInvalidEv, byKey, order, telemetry)
	}
}

func upsertShardedFinding(
	dedupKey string,
	f provider.Finding,
	isExp bool,
	validEv, invalidEv []string,
	sawInvalidEv bool,
	byKey map[string]*shardedMergedEntry,
	order *[]string,
	telemetry *RuleShardingTelemetry,
) {
	entry, exists := byKey[dedupKey]
	if !exists {
		groupSet := make(map[string]bool, len(f.FingerprintGroupIDs))
		for _, gid := range f.FingerprintGroupIDs {
			groupSet[gid] = true
		}
		validSet := make(map[string]bool, len(validEv))
		invalidSet := make(map[string]bool, len(invalidEv))
		hasEvClaim := f.FactBasis == "evidence"
		if hasEvClaim {
			for _, eid := range validEv {
				validSet[eid] = true
			}
			for _, eid := range invalidEv {
				invalidSet[eid] = true
			}
		}
		cp := f
		cp.FingerprintGroupIDs = nil
		cp.EvidenceIDs = nil
		byKey[dedupKey] = &shardedMergedEntry{
			finding:            cp,
			isExp:              isExp,
			groupSet:           groupSet,
			validEvSet:         validSet,
			invalidEvSet:       invalidSet,
			hasEvClaim:         hasEvClaim,
			hasModelOnlySource: !hasEvClaim,
			sawInvalidEv:       sawInvalidEv,
		}
		*order = append(*order, dedupKey)
		return
	}
	telemetry.MergedDedupCount++
	for _, gid := range f.FingerprintGroupIDs {
		entry.groupSet[gid] = true
	}
	if domain.SeverityRank(domain.Severity(f.Severity)) > domain.SeverityRank(domain.Severity(entry.finding.Severity)) {
		entry.finding.Severity = f.Severity
		if strings.TrimSpace(f.Category) != "" {
			entry.finding.Category = f.Category
		}
		if strings.TrimSpace(f.Title) != "" {
			entry.finding.Title = f.Title
		}
		if strings.TrimSpace(f.Message) != "" {
			entry.finding.Message = f.Message
		}
		if strings.TrimSpace(f.Suggestion) != "" {
			entry.finding.Suggestion = f.Suggestion
		}
	} else {
		if strings.TrimSpace(entry.finding.Category) == "" && strings.TrimSpace(f.Category) != "" {
			entry.finding.Category = f.Category
		}
		if strings.TrimSpace(entry.finding.Title) == "" && strings.TrimSpace(f.Title) != "" {
			entry.finding.Title = f.Title
		}
		if strings.TrimSpace(entry.finding.Message) == "" && strings.TrimSpace(f.Message) != "" {
			entry.finding.Message = f.Message
		}
		if strings.TrimSpace(entry.finding.Suggestion) == "" && strings.TrimSpace(f.Suggestion) != "" {
			entry.finding.Suggestion = f.Suggestion
		}
	}
	if f.FactBasis == "evidence" {
		entry.hasEvClaim = true
		for _, eid := range validEv {
			entry.validEvSet[eid] = true
		}
		for _, eid := range invalidEv {
			entry.invalidEvSet[eid] = true
		}
	} else {
		entry.hasModelOnlySource = true
	}
	if sawInvalidEv {
		entry.sawInvalidEv = true
	}
}

func finalizeShardedFindings(
	byKey map[string]*shardedMergedEntry,
	order []string,
	mandatorySeverities map[string]string,
) ([]provider.Finding, int, int, bool) {
	sort.Strings(order)
	out := make([]provider.Finding, 0, len(order))
	blockingCount := 0
	advisoryCount := 0
	anySkillInvalidEv := false
	for _, k := range order {
		entry := byKey[k]
		gids := make([]string, 0, len(entry.groupSet))
		for gid := range entry.groupSet {
			gids = append(gids, gid)
		}
		sort.Strings(gids)
		entry.finding.FingerprintGroupIDs = gids

		switch {
		case len(entry.validEvSet) > 0:
			entry.finding.FactBasis = "evidence"
			evIDs := make([]string, 0, len(entry.validEvSet)+len(entry.invalidEvSet))
			for eid := range entry.validEvSet {
				evIDs = append(evIDs, eid)
			}
			if !entry.isExp {
				// Retain invalid IDs on <skill> so downstream governance preserves evidenceIncomplete awareness.
				for eid := range entry.invalidEvSet {
					if !entry.validEvSet[eid] {
						evIDs = append(evIDs, eid)
					}
				}
			}
			sort.Strings(evIDs)
			entry.finding.EvidenceIDs = evIDs
		case !entry.isExp && entry.sawInvalidEv && !entry.hasModelOnlySource:
			// Preserve fabricated-citation <skill> findings as evidence-basis so mapGovernedStageFindings drops and flags incomplete.
			entry.finding.FactBasis = "evidence"
			evIDs := make([]string, 0, len(entry.invalidEvSet))
			for eid := range entry.invalidEvSet {
				evIDs = append(evIDs, eid)
			}
			sort.Strings(evIDs)
			entry.finding.EvidenceIDs = evIDs
		default:
			entry.finding.FactBasis = "model_only"
			entry.finding.EvidenceIDs = []string{}
		}
		if !entry.isExp && entry.sawInvalidEv {
			anySkillInvalidEv = true
		}
		effSev := domain.Severity(entry.finding.Severity)
		if !entry.isExp {
			if configured, ok := mandatorySeverities[entry.finding.FindingKey]; ok {
				effSev = domain.Severity(agent.EffectiveSkillSeverity(configured))
			}
		}
		if !entry.isExp && domain.SeverityRank(effSev) >= domain.SeverityRank(domain.BlockSeverityThreshold) {
			blockingCount++
		} else {
			advisoryCount++
		}
		out = append(out, entry.finding)
	}
	return out, blockingCount, advisoryCount, anySkillInvalidEv
}

func splitEvidenceIDs(factBasis string, rawIDs []string, validEvidenceIDs map[string]bool) (valid, invalid []string) {
	if factBasis != "evidence" || len(rawIDs) == 0 {
		return nil, nil
	}
	seenValid := make(map[string]bool, len(rawIDs))
	seenInvalid := make(map[string]bool)
	for _, eid := range rawIDs {
		norm, _ := normalizeUUIDRef(eid, validEvidenceIDs)
		if len(validEvidenceIDs) > 0 && validEvidenceIDs[norm] {
			if !seenValid[norm] {
				seenValid[norm] = true
				valid = append(valid, norm)
			}
			continue
		}
		trimmed := strings.TrimSpace(eid)
		if trimmed != "" && !seenInvalid[trimmed] {
			seenInvalid[trimmed] = true
			invalid = append(invalid, trimmed)
		}
	}
	return valid, invalid
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	cp := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		cp = append(cp, t)
	}
	sort.Strings(cp)
	return cp
}

func scrubShardedProse(text string, skillNamesByKey map[string]string, outputLocale string) string {
	out := scrubInternalProseIdentifiers(text, skillNamesByKey, outputLocale)
	if out == "" {
		return out
	}
	repl := "\u5185\u90e8\u6807\u8bc6"
	if outputLocale == "en-US" {
		repl = "internal reference"
	}
	return reRawUUIDToken.ReplaceAllString(out, repl)
}

func synthesizeShardedSummary(outputLocale, mergedOutcome string, blockingCount, advisoryCount int, allExpDegraded bool) string {
	if allExpDegraded {
		if outputLocale == "en-US" {
			return "Review completed: advisory experience checks were temporarily unavailable."
		}
		return "\u5ba1\u6838\u5b8c\u6210\uff1a\u7ecf\u9a8c\u5efa\u8bae\u68c0\u67e5\u6682\u65f6\u4e0d\u53ef\u7528\u3002"
	}
	if outputLocale == "en-US" {
		if mergedOutcome == "partial" {
			return fmt.Sprintf("Review partially completed: %d blocking finding(s) and %d advisory suggestion(s) identified. Please inspect incomplete checks before submitting.", blockingCount, advisoryCount)
		}
		if blockingCount == 0 && advisoryCount == 0 {
			return "Review completed: no blocking findings or advisory suggestions identified."
		}
		return fmt.Sprintf("Review completed: %d blocking finding(s) and %d advisory suggestion(s) identified.", blockingCount, advisoryCount)
	}
	if mergedOutcome == "partial" {
		return fmt.Sprintf("\u5ba1\u6838\u90e8\u5206\u5b8c\u6210\uff1a\u53d1\u73b0 %d \u9879\u963b\u65ad\u95ee\u9898\u3001%d \u9879\u5efa\u8bae\u9879\uff0c\u8bf7\u6838\u67e5\u672a\u5b8c\u6210\u7684\u68c0\u67e5\u540e\u518d\u63d0\u4ea4\u3002", blockingCount, advisoryCount)
	}
	if blockingCount == 0 && advisoryCount == 0 {
		return "\u5ba1\u6838\u5b8c\u6210\uff1a\u672a\u53d1\u73b0\u963b\u65ad\u95ee\u9898\u6216\u5efa\u8bae\u9879\u3002"
	}
	return fmt.Sprintf("\u5ba1\u6838\u5b8c\u6210\uff1a\u53d1\u73b0 %d \u9879\u963b\u65ad\u95ee\u9898\u3001%d \u9879\u5efa\u8bae\u9879\u3002", blockingCount, advisoryCount)
}
