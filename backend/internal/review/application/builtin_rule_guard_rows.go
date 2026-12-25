package application

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"go.uber.org/zap"
)

const maxBackfillExplainGroups = 8

func init() {
	deterministicBuiltinSpecs["builtin.ddl-max-affect-rows"] = builtinRuleSpec{
		category: "performance",
		match: func(g provider.AnonymizedGroup, params map[string]any, ctx builtinMatchCtx) bool {
			if !ctx.isDDL || (ctx.op == "create" && !isCreateIndexGroup(g)) {
				return false
			}
			return ctx.ddlTableEstRows > paramInt(params, "max_ddl_affect_rows", 1000)
		},
	}
	deterministicBuiltinSpecs["builtin.max-affect-rows"] = builtinRuleSpec{
		category: "performance",
		match: func(_ provider.AnonymizedGroup, params map[string]any, ctx builtinMatchCtx) bool {
			switch ctx.op {
			case "update", "delete", "select", "merge":
				return ctx.explainEstRows > paramInt(params, "max_affect_rows", 1000)
			default:
				return false
			}
		},
	}
}

func extractEstimatedRowsFromFact(fact map[string]any) (int64, bool) {
	if fact == nil {
		return 0, false
	}
	switch v := fact["estimated_rows"].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func recordExplainRowsMap(dst map[string]int64, groupID string, fact map[string]any) {
	if dst == nil || strings.TrimSpace(groupID) == "" {
		return
	}
	rows, ok := extractEstimatedRowsFromFact(fact)
	if !ok {
		return
	}
	if prev, exists := dst[groupID]; !exists || rows > prev {
		dst[groupID] = rows
	}
}

func buildTableEstimatedRowsIndex(evidence []provider.NormalizedEvidenceRef) (bySchemaTable, byTable map[string]int64) {
	bySchemaTable = map[string]int64{}
	byTable = map[string]int64{}
	for _, ev := range evidence {
		if ev.FactKind != "table_statistics" || ev.Fact == nil {
			continue
		}
		if ex, _ := ev.Fact["existence"].(string); ex != "" && !strings.EqualFold(ex, "present") {
			continue
		}
		if status, _ := ev.Fact["row_estimate_status"].(string); strings.EqualFold(status, "unsupported") || strings.EqualFold(status, "unknown") {
			continue
		}
		rows, ok := extractEstimatedRowsFromFact(ev.Fact)
		if !ok {
			continue
		}
		schema, _ := ev.Fact["schema"].(string)
		table, _ := ev.Fact["table"].(string)
		sk := strings.ToLower(strings.TrimSpace(schema))
		tk := strings.ToLower(strings.TrimSpace(table))
		if tk == "" {
			continue
		}
		if sk != "" {
			key := sk + "\x00" + tk
			if prev, exists := bySchemaTable[key]; !exists || rows > prev {
				bySchemaTable[key] = rows
			}
		}
		if prev, exists := byTable[tk]; !exists || rows > prev {
			byTable[tk] = rows
		}
	}
	return bySchemaTable, byTable
}

func lookupTableEstRows(obj provider.AnonymizedObjectReference, bySchemaTable, byTable map[string]int64) (int64, bool) {
	if obj.Kind != "table" || strings.TrimSpace(obj.Token) == "" {
		return 0, false
	}
	sk := strings.ToLower(strings.TrimSpace(obj.SchemaToken))
	tk := strings.ToLower(strings.TrimSpace(obj.Token))
	if sk != "" && strings.HasPrefix(tk, sk+".") {
		tk = tk[len(sk)+1:]
	} else if dot := strings.LastIndex(tk, "."); dot >= 0 {
		if sk == "" {
			sk = tk[:dot]
		}
		tk = tk[dot+1:]
	}
	if sk != "" {
		if rows, ok := bySchemaTable[sk+"\x00"+tk]; ok {
			return rows, true
		}
	}
	rows, ok := byTable[tk]
	return rows, ok
}

func groupMaxTableEstRows(g provider.AnonymizedGroup, bySchemaTable, byTable map[string]int64) int64 {
	if len(bySchemaTable) == 0 && len(byTable) == 0 {
		return 0
	}
	var maxRows int64
	for _, obj := range g.Objects {
		if rows, ok := lookupTableEstRows(obj, bySchemaTable, byTable); ok && rows > maxRows {
			maxRows = rows
		}
	}
	return maxRows
}

func groupMaxTableEstRowsKnown(g provider.AnonymizedGroup, bySchemaTable, byTable map[string]int64) (int64, bool) {
	if len(bySchemaTable) == 0 && len(byTable) == 0 {
		return 0, false
	}
	var (
		maxRows    int64
		tableCount int
	)
	for _, obj := range g.Objects {
		if obj.Kind != "table" || strings.TrimSpace(obj.Token) == "" {
			continue
		}
		tableCount++
		rows, ok := lookupTableEstRows(obj, bySchemaTable, byTable)
		if !ok {
			return 0, false
		}
		if rows > maxRows {
			maxRows = rows
		}
	}
	if tableCount == 0 {
		return 0, false
	}
	return maxRows, true
}

func resolveGroupExplainEstRowsKnown(
	g provider.AnonymizedGroup,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	explicit map[string]int64,
) (int64, bool) {
	if rows, ok := explicit[g.GroupID]; ok {
		return rows, true
	}
	if len(explicit) > 0 {
		return 0, false
	}
	dmlCount := 0
	for _, candidate := range groups {
		switch builtinGroupOp(candidate) {
		case "update", "delete", "select", "merge":
			dmlCount++
		}
	}
	if dmlCount != 1 {
		return 0, false
	}
	var (
		maxExplain int64
		found      bool
	)
	for _, ev := range evidence {
		if ev.FactKind != "safe_explain" || ev.Fact == nil {
			continue
		}
		if rows, ok := extractEstimatedRowsFromFact(ev.Fact); ok {
			if !found || rows > maxExplain {
				maxExplain = rows
			}
			found = true
		}
	}
	return maxExplain, found
}

func resolveGroupExplainEstRows(
	g provider.AnonymizedGroup,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	explicit map[string]int64,
) int64 {
	rows, _ := resolveGroupExplainEstRowsKnown(g, groups, evidence, explicit)
	return rows
}

func findActiveSkillByKey(skills []agent.SkillInjection, key string) (agent.SkillInjection, bool) {
	for _, sk := range skills {
		if strings.TrimSpace(sk.FindingKey) == key {
			return sk, true
		}
	}
	return agent.SkillInjection{}, false
}

func backfillSchemaTokenForGroup(
	g provider.AnonymizedGroup,
	binding *stageSchemaBinding,
	runMapper *privacy.RunMapper,
	objectScope metadataScope,
) string {
	for _, obj := range g.Objects {
		if obj.Kind == "table" && strings.TrimSpace(obj.SchemaToken) != "" {
			return strings.TrimSpace(obj.SchemaToken)
		}
	}
	if binding != nil && binding.defaultSchemaSet && binding.defaultSchemaName != "" && runMapper != nil {
		if tok := runMapper.Lookup(privacy.KindSchema, binding.defaultSchemaName); tok != "" {
			return tok
		}
	}
	if len(objectScope.objects) == 1 {
		for schemaTok := range objectScope.objects {
			return schemaTok
		}
	}
	return ""
}

func selectBackfillExplainCandidates(
	groups []provider.AnonymizedGroup,
	guardGroups []provider.AnonymizedGroup,
	guardEvidence []provider.NormalizedEvidenceRef,
	explainRowsByGroup map[string]int64,
	skipExplainGroups map[string]bool,
	threshold int64,
) []int {
	bySchemaTable, byTable := buildTableEstimatedRowsIndex(guardEvidence)
	if len(bySchemaTable) == 0 && len(byTable) == 0 {
		return nil
	}
	var candidates []int
	for i := range groups {
		op := builtinGroupOp(guardGroups[i])
		if (op != "update" && op != "delete") || groupMaxTableEstRows(guardGroups[i], bySchemaTable, byTable) <= threshold {
			continue
		}
		if _, hasExplain := explainRowsByGroup[groups[i].GroupID]; hasExplain || skipExplainGroups[groups[i].GroupID] {
			continue
		}
		candidates = append(candidates, i)
		if len(candidates) >= maxBackfillExplainGroups {
			break
		}
	}
	return candidates
}

func (r *AgentRunner) backfillSingleGroupExplain(
	ctx context.Context,
	factSrc tool.FactSource,
	run *persistence.ReviewRunModel,
	snap *persistence.StageReviewSnapshotModel,
	binding *stageSchemaBinding,
	runMapper *privacy.RunMapper,
	objectScope metadataScope,
	g provider.AnonymizedGroup,
	out *stageOutcome,
	existingFacts map[string]bool,
	evidenceRefs *[]provider.NormalizedEvidenceRef,
	sanEvidenceRefs *[]provider.NormalizedEvidenceRef,
	explainRowsByGroup map[string]int64,
	skipExplainGroups map[string]bool,
) {
	schemaTok := backfillSchemaTokenForGroup(g, binding, runMapper, objectScope)
	if schemaTok == "" {
		return
	}
	tokenArgs := map[string]any{"schema": schemaTok, "group_id": g.GroupID}
	if !knownToolIdentifiers(tokenArgs, runMapper) || !objectScope.allows(tokenArgs) {
		return
	}
	modelArgs := detokenizeToolArgs(tokenArgs, runMapper)
	resolved, bindingOK := resolveStageBindingToolArgs(binding, modelArgs)
	sig, serr := toolRequestSignature(provider.ToolRequest{ToolName: "safe_explain", Arguments: tokenArgs})
	if !bindingOK || serr != nil {
		return
	}
	storedID := storedToolCallID(run.ID, snap.ID, "guard-explain:"+g.GroupID, sig)
	execOut, execErr := r.executeValidatedToolCall(
		ctx, factSrc, storedID, "safe_explain", resolved, tokenArgs, modelArgs, runMapper, binding,
	)
	out.toolCalls = append(out.toolCalls, persistence.ReviewToolCallModel{
		ID: execOut.res.ToolCallID, ReviewRunID: run.ID, StageReviewID: &snap.ID,
		ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: "safe_explain",
		Success: execOut.res.Success, ErrorCode: execOut.res.ErrorCode,
		StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
	})
	if execErr != nil || !execOut.res.Success {
		if skipExplainGroups != nil && g.GroupID != "" {
			skipExplainGroups[g.GroupID] = true
		}
		return
	}
	if !existingFacts[execOut.mac] {
		existingFacts[execOut.mac] = true
		out.evidence = append(out.evidence, evidenceDraft{
			factID: execOut.factID,
			source: "tool_call/" + execOut.res.ToolCallID,
			env:    execOut.env,
			mac:    execOut.mac,
			raw:    execOut.rawFact,
		})
	}
	*evidenceRefs = append(*evidenceRefs, provider.NormalizedEvidenceRef{
		EvidenceID: execOut.factID, FactKind: "safe_explain", Fact: execOut.res.NormalizedFact,
	})
	*sanEvidenceRefs = append(*sanEvidenceRefs, provider.NormalizedEvidenceRef{
		EvidenceID: execOut.factID, FactKind: "safe_explain", Fact: execOut.sanFact,
	})
	out.evidenceUnavailable = false
	recordExplainRowsMap(explainRowsByGroup, g.GroupID, execOut.res.NormalizedFact)
}

// backfillSafeExplainForMaxAffectRows runs deterministic EXPLAIN checks after the model loop only when
// builtin.max-affect-rows is active and an UPDATE/DELETE touches a table whose table_statistics row
// estimate exceeds the configured threshold yet no safe_explain fact exists for that group.
func (r *AgentRunner) backfillSafeExplainForMaxAffectRows(
	ctx context.Context,
	out *stageOutcome,
	run *persistence.ReviewRunModel,
	snap *persistence.StageReviewSnapshotModel,
	target frozenDatasourceTarget,
	binding *stageSchemaBinding,
	runMapper *privacy.RunMapper,
	objectScope metadataScope,
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	guardGroups []provider.AnonymizedGroup,
	guardEvidence []provider.NormalizedEvidenceRef,
	evidenceRefs *[]provider.NormalizedEvidenceRef,
	sanEvidenceRefs *[]provider.NormalizedEvidenceRef,
	explainRowsByGroup map[string]int64,
	skipExplainGroups map[string]bool,
) {
	if r == nil || r.deps.FactSourceFor == nil || out == nil || out.hardEvidenceIncomplete || out.provenInvalidExecution || ctx.Err() != nil {
		return
	}
	skill, active := findActiveSkillByKey(stageSkills, "builtin.max-affect-rows")
	if !active || len(groups) == 0 || len(guardGroups) != len(groups) {
		return
	}
	candidates := selectBackfillExplainCandidates(
		groups, guardGroups, guardEvidence, explainRowsByGroup, skipExplainGroups, paramInt(skill.Parameters, "max_affect_rows", 1000),
	)
	if len(candidates) == 0 {
		return
	}
	factSrc, closeSrc, err := r.deps.FactSourceFor(ctx, snap.DatasourceID, target, run.ID)
	if err != nil {
		return
	}
	defer closeSrc()
	factSrc = bindSchemaFactSource(factSrc, binding)

	existingFacts := make(map[string]bool, len(out.evidence))
	for _, ev := range out.evidence {
		if ev.mac != "" {
			existingFacts[ev.mac] = true
		}
	}
	for _, idx := range candidates {
		r.backfillSingleGroupExplain(
			ctx, factSrc, run, snap, binding, runMapper, objectScope,
			groups[idx], out, existingFacts, evidenceRefs, sanEvidenceRefs, explainRowsByGroup, skipExplainGroups,
		)
	}
}

func resolveBuiltinGuardFindingCopy(sk agent.SkillInjection, outputLocale string) (string, string, string) {
	isEN := outputLocale == "en-US"
	primaryLocale, fallbackLocale := "zh-CN", "en-US"
	if isEN {
		primaryLocale, fallbackLocale = "en-US", "zh-CN"
	}
	primary := sk.I18n[primaryLocale]
	fallback := sk.I18n[fallbackLocale]
	title := strings.TrimSpace(primary.FindingTitle)
	msg := strings.TrimSpace(primary.FindingMessage)
	sug := strings.TrimSpace(primary.FindingSuggestion)
	if title == "" {
		title = strings.TrimSpace(fallback.FindingTitle)
	}
	if msg == "" {
		msg = strings.TrimSpace(fallback.FindingMessage)
	}
	if sug == "" {
		sug = strings.TrimSpace(fallback.FindingSuggestion)
	}
	if isEN {
		if title == "" {
			title = "Built-in review rule violation"
		}
		if msg == "" {
			msg = "SQL statement violates an enabled built-in review rule."
		}
		if sug == "" {
			sug = "Revise the SQL statement to comply with the enabled built-in review policy."
		}
		return title, msg, sug
	}
	if title == "" {
		title = "\u8fdd\u53cd\u5df2\u542f\u7528\u7684\u5185\u7f6e\u5ba1\u6838\u89c4\u5219"
	}
	if msg == "" {
		msg = "SQL \u8bed\u53e5\u4e0d\u7b26\u5408\u5df2\u542f\u7528\u7684\u5185\u7f6e\u5ba1\u6838\u89c4\u5219\u8981\u6c42\u3002"
	}
	if sug == "" {
		sug = "\u8bf7\u6309\u5df2\u542f\u7528\u7684\u5185\u7f6e\u5ba1\u6838\u89c4\u5219\u4fee\u6539 SQL \u540e\u91cd\u65b0\u63d0\u4ea4\u3002"
	}
	return title, msg, sug
}

func appendDeterministicBuiltinFindingsWithExplain(
	out *stageOutcome,
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
	outputLocale string,
	explicitExplain map[string]int64,
) int {
	if out == nil || len(stageSkills) == 0 || len(groups) == 0 {
		return 0
	}
	seen := make(map[string]bool, len(out.findings))
	for _, f := range out.findings {
		if f.cause == "policy_finding" && f.sourceKey != "" {
			seen[f.groupID+"\x00"+f.sourceKey] = true
		}
	}

	groupCtxs := buildBuiltinGroupContextsWithExplain(groups, evidence, stageEngine, explicitExplain)
	bypassKeys := computeExemptionBypassedBuiltins(stageSkills)

	added := 0
	for _, sk := range stageSkills {
		key := strings.TrimSpace(sk.FindingKey)
		if bypassKeys[key] {
			continue
		}
		spec, ok := deterministicBuiltinSpecs[key]
		if !ok {
			continue
		}
		for i, g := range groups {
			dedupKey := g.GroupID + "\x00" + key
			if seen[dedupKey] {
				continue
			}
			if !spec.match(g, sk.Parameters, groupCtxs[i]) {
				continue
			}
			seen[dedupKey] = true
			title, msg, sug := resolveBuiltinGuardFindingCopy(sk, outputLocale)
			out.findings = append(out.findings, mappedFinding{
				cause:     "policy_finding",
				sourceKey: key,
				groupID:   g.GroupID,
				category:  spec.category,
				severity:  domain.Severity(agent.EffectiveSkillSeverity(sk.MaxSeverity)),
				title:     title,
				message:   msg,
				suggest:   sug,
				evidence:  []string{},
			})
			added++
		}
	}
	return added
}

type preAIDeterministicResult struct {
	blocked             bool
	findings            []mappedFinding
	backfillEvidence    []evidenceDraft
	backfillToolCalls   []persistence.ReviewToolCallModel
	addedEvidence       []provider.NormalizedEvidenceRef
	addedSANEvidence    []provider.NormalizedEvidenceRef
	explainRows         map[string]int64
	failedExplainGroups map[string]bool
}

func preconditionBlockedSummary(locale string) string {
	if locale == "en-US" {
		return "At least one statement's object state contradicts its execution prerequisite (see findings). Submission is blocked."
	}
	return "\u5b58\u5728\u76ee\u6807\u5bf9\u8c61\u72b6\u6001\u4e0e\u8bed\u53e5\u524d\u63d0\u4e0d\u7b26\u7684\u8bed\u53e5\uff08\u8be6\u89c1\u98ce\u9669\u53d1\u73b0\uff09\uff0c\u5df2\u963b\u65ad\u63d0\u4ea4\u3002"
}

func selectGuardGroupsAndEvidence(
	groups []provider.AnonymizedGroup,
	cachedSANGroups []provider.AnonymizedGroup,
	evidenceRefs []provider.NormalizedEvidenceRef,
	sanEvidenceRefs []provider.NormalizedEvidenceRef,
) ([]provider.AnonymizedGroup, []provider.NormalizedEvidenceRef) {
	guardGroups := groups
	guardEvidence := evidenceRefs
	if len(cachedSANGroups) == len(groups) {
		guardGroups = cachedSANGroups
		if len(sanEvidenceRefs) > 0 {
			guardEvidence = sanEvidenceRefs
		}
	}
	return guardGroups, guardEvidence
}

// preAIDeterministicFailFast evaluates execution preconditions (on prehydrated evidence) and
// deterministic built-in rules before invoking the AI provider, short-circuiting immediately
// to risk_blocked when any blocking-level finding triggers.
func (r *AgentRunner) preAIDeterministicFailFast(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
	schemaBindings map[int32]*stageSchemaBinding,
	validity stageValidityFunc,
) (preAIDeterministicResult, error) {
	if pre == nil || in.out == nil {
		return preAIDeterministicResult{}, nil
	}
	guardGroups, guardEvidence := selectGuardGroupsAndEvidence(
		in.groups, pre.cachedSANGroups, pre.evidenceRefs, pre.sanEvidenceRefs,
	)
	preOut := &stageOutcome{}
	preExplainRows := map[string]int64{}
	skipExplainGroups := map[string]bool{}
	if pre.prehydratedStore != nil {
		for gid, rows := range pre.prehydratedStore.explainRowsSnapshot() {
			preExplainRows[gid] = rows
		}
		for gid, failed := range pre.prehydratedStore.failedExplainGroupsSnapshot() {
			if failed {
				skipExplainGroups[gid] = true
			}
		}
	}
	initialExplainRowsCount := len(preExplainRows)

	var (
		precondInvalid bool
		validityProof  map[string]any
	)
	if len(pre.evidenceRefs) > 0 && validity != nil {
		var binding *stageSchemaBinding
		if schemaBindings != nil {
			binding = schemaBindings[in.snap.StagePosition]
		}
		validityRes, technicalFindings, vProof, verr := validity(
			ctx, in.db, in.run, binding, in.runMapper, in.target.Engine, in.outputLocale, pre.evidenceRefs,
		)
		if verr != nil {
			return preAIDeterministicResult{}, verr
		}
		validityProof = vProof
		if validityRes.Status == ValidityInvalid && len(technicalFindings) > 0 {
			precondInvalid = true
			preOut.findings = append(preOut.findings, technicalFindings...)
		}
	}

	appendDeterministicBuiltinFindingsWithExplain(
		preOut, in.stageSkills, guardGroups, guardEvidence, in.target.Engine, in.outputLocale, preExplainRows,
	)

	backfillOut := &stageOutcome{}
	evRefs := append([]provider.NormalizedEvidenceRef(nil), pre.evidenceRefs...)
	sanEvRefs := append([]provider.NormalizedEvidenceRef(nil), pre.sanEvidenceRefs...)
	canBackfill := !stageHasBlockingFinding(preOut.findings) &&
		len(guardEvidence) > 0 &&
		!in.out.hardEvidenceIncomplete &&
		(pre.prehydratedStore == nil || !pre.prehydratedStore.hasHardIncomplete())
	if canBackfill {
		r.backfillSafeExplainForMaxAffectRows(
			ctx, backfillOut, in.run, in.snap, in.target, in.binding, in.runMapper, pre.objectScope,
			in.stageSkills, in.groups, guardGroups, guardEvidence, &evRefs, &sanEvRefs, preExplainRows, skipExplainGroups,
		)
		if len(preExplainRows) > initialExplainRowsCount {
			_, guardEvidence = selectGuardGroupsAndEvidence(in.groups, pre.cachedSANGroups, evRefs, sanEvRefs)
			appendDeterministicBuiltinFindingsWithExplain(
				preOut, in.stageSkills, guardGroups, guardEvidence, in.target.Engine, in.outputLocale, preExplainRows,
			)
		}
	}

	var addedEvRefs, addedSANEvRefs []provider.NormalizedEvidenceRef
	if len(evRefs) > len(pre.evidenceRefs) {
		addedEvRefs = append([]provider.NormalizedEvidenceRef(nil), evRefs[len(pre.evidenceRefs):]...)
	}
	if len(sanEvRefs) > len(pre.sanEvidenceRefs) {
		addedSANEvRefs = append([]provider.NormalizedEvidenceRef(nil), sanEvRefs[len(pre.sanEvidenceRefs):]...)
	}

	if !stageHasBlockingFinding(preOut.findings) || (!precondInvalid && stageHasNonBuiltinOrKnowledgeRules(in.stageSkills, in.stageKnowledge)) {
		return preAIDeterministicResult{
			blocked:             false,
			findings:            append([]mappedFinding(nil), preOut.findings...),
			backfillEvidence:    backfillOut.evidence,
			backfillToolCalls:   backfillOut.toolCalls,
			addedEvidence:       addedEvRefs,
			addedSANEvidence:    addedSANEvRefs,
			explainRows:         preExplainRows,
			failedExplainGroups: skipExplainGroups,
		}, nil
	}

	applyPreAIDeterministicBlockOutcome(in, pre, backfillOut, preOut, evRefs, precondInvalid, validityProof)
	return preAIDeterministicResult{blocked: true}, nil
}

func stageHasNonBuiltinOrKnowledgeRules(stageSkills []agent.SkillInjection, stageKnowledge []*knowledge.Entry) bool {
	if len(stageKnowledge) > 0 {
		return true
	}
	for _, sk := range stageSkills {
		if !strings.HasPrefix(strings.TrimSpace(sk.FindingKey), "builtin.") {
			return true
		}
	}
	return false
}

func applyPreAIDeterministicBlockOutcome(
	in stagePlanningInput,
	pre *stagePreplanState,
	backfillOut, preOut *stageOutcome,
	evRefs []provider.NormalizedEvidenceRef,
	precondInvalid bool,
	validityProof map[string]any,
) {
	out := in.out
	if pre.prehydratedStore != nil {
		h := pre.prehydratedStore.singleBatchHandoff()
		out.evidence = append(out.evidence, h.evidence...)
		out.toolCalls = append(out.toolCalls, h.toolCalls...)
		if h.evidenceIncomplete {
			out.evidenceIncomplete = true
		}
		if h.hardEvidenceIncomplete {
			out.hardEvidenceIncomplete = true
		}
		if h.toolExecHardIncomplete {
			out.toolExecHardIncomplete = true
		}
		if h.incompleteReason != "" {
			setIncompleteReason(out, h.incompleteReason)
		}
	}
	out.evidence = append(out.evidence, backfillOut.evidence...)
	out.toolCalls = append(out.toolCalls, backfillOut.toolCalls...)
	out.findings = append(out.findings, preOut.findings...)
	if precondInvalid && stageHasBlockingFinding(preOut.findings) {
		out.provenInvalidExecution = true
	}
	out.outcome = "complete"
	out.evidenceUnavailable = len(evRefs) == 0
	finalizeStageOutcomeConvergence(out)
	out.acceptedOutputLocale = in.outputLocale
	if precondInvalid {
		out.acceptedSummary = preconditionBlockedSummary(in.outputLocale)
	} else {
		out.acceptedSummary = deterministicGuardBlockedSummary(in.outputLocale, len(out.findings))
	}
	out.summary = map[string]any{
		"stage_position":         in.snap.StagePosition,
		"datasource_id":          in.snap.DatasourceID,
		"model_outcome":          out.outcome,
		"provider_name":          providerNameOf(in.chain),
		"model_name":             "deterministic_guard",
		"fallback_count":         0,
		"findings":               len(out.findings),
		"tool_calls":             len(out.toolCalls),
		"knowledge_entries":      len(in.stageKnowledge),
		"skills":                 len(in.stageSkills),
		"rule_batches":           0,
		"group_shards":           0,
		"work_items":             0,
		"evidence_unavailable":   out.evidenceUnavailable,
		"evidence_incomplete":    out.evidenceIncomplete,
		"stripped_builtin_count": in.strippedBuiltinCount,
		"ai_skipped":             true,
		"ai_skip_reason":         "deterministic_blocking_guard",
	}
	if validityProof != nil {
		out.summary["execution_validity"] = validityProof
	}
	zap.L().Info("review_stage_deterministic_fail_fast",
		zap.String("review_run_id", in.run.ID),
		zap.Int64("stage_position", int64(in.snap.StagePosition)),
		zap.Int("findings", len(out.findings)),
		zap.Bool("precondition_invalid", precondInvalid))
}
