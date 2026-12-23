// agentrunner.go production review Runner: Provider chain + bounded model loop + read-only
// tool evidence collection + deterministic injection (skills + internal knowledge) + budget reservation/ledger.
package application

import (
	"context"
	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"time"
)

func (r *AgentRunner) reviewStageCore(ctx context.Context, db *gorm.DB, run *persistence.ReviewRunModel,
	snap *persistence.StageReviewSnapshotModel, chain *provider.Chain, inj *injections,
	budgetSettings BudgetSettings, runMapper *privacy.RunMapper,
	schemaBindings map[int32]*stageSchemaBinding, outputLocale string,
	validity stageValidityFunc, groupsOf stageGroupsFunc, commit stageCommitFunc) (string, error) {
	s := r.svc
	target, err := frozenDatasourceTargetFromContext(s.Crypter, run.ID, snap.StagePosition, crypto.Envelope{
		Ciphertext: snap.NormalizedContextCiphertext,
		Nonce:      snap.NormalizedContextNonce,
		KeyID:      snap.NormalizedContextKeyID,
		Algorithm:  snap.NormalizedContextAlgorithm,
	})
	if err != nil {
		return "", errFrozenDatasourceTarget
	}
	if err := s.verifyFrozenDatasourceConfig(ctx, db, target); err != nil {
		return "", err
	}
	// Anonymized statement groups for this stage (lexical facts: skills make judgments based on these statistics).
	groups, err := groupsOf(snap.DatasourceID)
	if err != nil {
		return "", err
	}
	groups, objectScope, contextComplete, incompleteReason := bindGroupMetadataWithReason(groups, schemaBindings[snap.StagePosition], runMapper)
	// Stage engine is read from the encrypted frozen target; configuration drift must not alter skill or protocol selection.
	stageEngine := target.Engine
	var stageSkills []agent.SkillInjection
	if inj.SkillsByStage != nil {
		if prefiltered, ok := inj.SkillsByStage[snap.ID]; ok {
			stageSkills = append([]agent.SkillInjection(nil), prefiltered...)
		}
	}
	if stageSkills == nil && len(inj.Skills) > 0 {
		engineSkills := make([]agent.SkillInjection, 0, len(inj.Skills))
		for _, sk := range inj.Skills {
			if sk.MatchesEngine(stageEngine, target.CompatibilityMode) {
				engineSkills = append(engineSkills, sk)
			}
		}
		stageSkills = sortSkillsByDeterminism(filterStageSkills(engineSkills, groups))
	}
	stageKnowledge := append([]*knowledge.Entry(nil), inj.KnowledgeByStage[snap.ID]...)
	knowledge.SortByDeterminism(stageKnowledge)
	if err := validateStagePolicyParameters(run.ID, snap.StagePosition, stageSkills, stageKnowledge); err != nil {
		return "", err
	}
	stageMandatorySeverities := inj.mandatorySeveritiesByStage[snap.ID]
	stageAdvisoryCaps := inj.advisoryKnowledgeCapsByStage[snap.ID]
	// NEW-AI-03: pre-tokenize a controlled anonymous legend (schemas + tables touched by statements)
	// from the stage's frozen Schema binding set — allowing the model to invoke tools using legend tokens
	// on turn 1 and eliminating the circular dependency where tokens only exist after a tool returns.
	stageLegend := buildTokenLegend(runMapper, schemaBindings[snap.StagePosition], nil)
	stageLegend = metadataTokenLegend(stageLegend, groups)
	rb := r.runtimeBudgetOf()
	targetContext, err := providerTargetContext(target)
	if err != nil {
		return "", err
	}
	out := &stageOutcome{
		mapper:                 runMapper,
		evidenceIncomplete:     !contextComplete || !inj.knowledgeScopeComplete[snap.ID],
		hardEvidenceIncomplete: !contextComplete || !inj.knowledgeScopeComplete[snap.ID],
		incompleteReason:       incompleteReason,
	}
	deadline := time.Now().Add(time.Duration(rb.MaxDurationSec) * time.Second)
	binding := schemaBindings[snap.StagePosition]

	baseInput := singleBatchStageInput{
		db:             db,
		run:            run,
		snap:           snap,
		chain:          chain,
		target:         target,
		targetContext:  targetContext,
		groups:         groups,
		stageSkills:    stageSkills,
		stageKnowledge: stageKnowledge,
		stageLegend:    stageLegend,
		budgetSettings: budgetSettings,
		runMapper:      runMapper,
		binding:        binding,
		outputLocale:   outputLocale,
		rb:             rb,
		deadline:       deadline,
		validity:       validity,
	}
	planInput := stagePlanningInput{
		singleBatchStageInput: baseInput,
		objectScope:           objectScope,
		contextComplete:       contextComplete,
		incompleteReason:      incompleteReason,
		out:                   out,
		mandatorySeverities:   stageMandatorySeverities,
		advisoryCaps:          stageAdvisoryCaps,
	}
	pre, preErr := r.prepareStagePolicyAndPrehydrate(ctx, planInput)
	if preErr != nil {
		return "", preErr
	}
	preRes, ffErr := r.preAIDeterministicFailFast(ctx, planInput, &pre, schemaBindings, validity)
	if ffErr != nil {
		return "", ffErr
	}
	if preRes.blocked {
		return out.outcome, commit(ctx, out)
	}
	planRes, planErr := r.planAndExecuteStageBatchesWithPreplan(ctx, planInput, &pre)
	if planErr != nil {
		return "", planErr
	}
	out.evidence = append(out.evidence, preRes.backfillEvidence...)
	out.toolCalls = append(out.toolCalls, preRes.backfillToolCalls...)

	objectScope = planRes.objectScope
	policyObjects := planRes.policyObjects
	evidenceRefs := planRes.evidenceRefs
	sanEvidenceRefs := planRes.sanEvidenceRefs
	cachedSANGroups := planRes.cachedSANGroups
	explainRowsByGroup := planRes.explainRowsByGroup
	if explainRowsByGroup == nil {
		explainRowsByGroup = map[string]int64{}
	}
	for gid, rows := range preRes.explainRows {
		if prev, exists := explainRowsByGroup[gid]; !exists || rows > prev {
			explainRowsByGroup[gid] = rows
		}
	}
	failedExplainGroups := planRes.failedExplainGroups
	if failedExplainGroups == nil {
		failedExplainGroups = map[string]bool{}
	}
	for gid, failed := range preRes.failedExplainGroups {
		if failed {
			failedExplainGroups[gid] = true
		}
	}
	lastResult := planRes.lastResult
	lastResp := planRes.lastResp
	provenInvalidShortCircuit := false

	if planRes.runSingleBatch {
		factByHash := map[string]string{}
		seenStoredCalls := map[string]bool{}
		var prehydratedBySig map[string]cachedEvidenceEntry
		if planRes.prehydratedStore != nil {
			evidenceRefs, sanEvidenceRefs, prehydratedBySig = applySingleBatchPrehydrateHandoff(
				planRes.prehydratedStore.singleBatchHandoff(), out, factByHash, seenStoredCalls, explainRowsByGroup, failedExplainGroups,
			)
		}
		evidenceRefs = append(evidenceRefs, preRes.addedEvidence...)
		sanEvidenceRefs = append(sanEvidenceRefs, preRes.addedSANEvidence...)
		singleState := &singleBatchStageState{
			out:                 out,
			objectScope:         objectScope,
			policyObjects:       policyObjects,
			evidenceRefs:        evidenceRefs,
			sanEvidenceRefs:     sanEvidenceRefs,
			cachedSANGroups:     &cachedSANGroups,
			explainRowsByGroup:  explainRowsByGroup,
			failedExplainGroups: failedExplainGroups,
			factByHash:          factByHash,
			executedCalls:       map[string]string{},
			seenStoredCalls:     seenStoredCalls,
			prehydratedBySig:    prehydratedBySig,
		}
		baseInput.precompiled = planRes.precompiled
		baseInput.hasPrecompiled = planRes.hasPrecompiled
		if err := r.runSingleBatchStage(ctx, baseInput, singleState); err != nil {
			return "", err
		}
		objectScope = singleState.objectScope
		policyObjects = singleState.policyObjects
		evidenceRefs = singleState.evidenceRefs
		sanEvidenceRefs = singleState.sanEvidenceRefs
		explainRowsByGroup = singleState.explainRowsByGroup
		lastResult = singleState.lastResult
		lastResp = singleState.lastResp
		provenInvalidShortCircuit = singleState.provenInvalidShortCircuit
	} else {
		evidenceRefs = append(evidenceRefs, preRes.addedEvidence...)
		sanEvidenceRefs = append(sanEvidenceRefs, preRes.addedSANEvidence...)
	}

	if out.outcome == "" && lastResp != nil {
		out.outcome = lastResp.Outcome
	}
	if !provenInvalidShortCircuit && (lastResp == nil || len(lastResp.ToolRequests) > 0) {
		out.evidenceIncomplete = true
		out.hardEvidenceIncomplete = true
		setIncompleteReason(out, "model_turn_limit_reached")
	}
	if !objectScope.observed(evidenceRefs) || !metadataAdditionalFactsObserved(append(append([]provider.AnonymizedGroup{}, groups...), provider.AnonymizedGroup{Objects: policyObjects}), evidenceRefs) {
		out.evidenceIncomplete = true
		out.hardEvidenceIncomplete = true
		setIncompleteReason(out, "coverage_incomplete")
	}
	validityRes, technicalFindings, validityProof, err := validity(ctx, db, run,
		schemaBindings[snap.StagePosition], runMapper, stageEngine, outputLocale, evidenceRefs)
	if err != nil {
		return "", err
	}
	out.findings = append(out.findings, technicalFindings...)
	if validityRes.Status == ValidityInvalid && stageHasBlockingFinding(technicalFindings) {
		out.provenInvalidExecution = true
	}
	if validityRes.Status == ValidityUnknown {
		out.evidenceIncomplete = true
		out.hardEvidenceIncomplete = true
		setIncompleteReason(out, "coverage_incomplete")
	}
	if out.evidenceIncomplete {
		out.outcome = "partial"
	}
	// NEW-AI-03: zero Observed evidence marker (all tools failed / all bindings rejected / no tools called
	// and no tokenized facts produced) — allows submission gates and UI to recognize unavailable evidence
	// rather than silently degrading to model_only.
	out.evidenceUnavailable = len(evidenceRefs) == 0
	if lastResp == nil {
		setIncompleteReason(out, "model_turn_limit_reached")
		if out.provenInvalidExecution {
			finalizeStageOutcomeConvergence(out)
			if out.outcome != "partial" {
				out.acceptedSummary = preconditionBlockedSummary(outputLocale)
				out.acceptedOutputLocale = outputLocale
			}
		}
		out.summary = map[string]any{"stage_position": snap.StagePosition, "model_outcome": out.outcome,
			"evidence_unavailable": out.evidenceUnavailable, "execution_validity": validityProof}
		attachRuleShardingSummary(out, run.ID, snap.StagePosition, planRes.shardingTelemetry)
		return out.outcome, commit(ctx, out)
	}
	mapGovernedStageFindings(out, lastResp.Findings, groups, evidenceRefs, stageMandatorySeverities, stageAdvisoryCaps, stageSkills, outputLocale)
	hadBlockingBefore := false
	for _, f := range out.findings {
		if domain.SeverityRank(f.severity) >= domain.SeverityRank(domain.BlockSeverityThreshold) {
			hadBlockingBefore = true
			break
		}
	}
	guardGroups, guardEvidence := selectGuardGroupsAndEvidence(groups, cachedSANGroups, evidenceRefs, sanEvidenceRefs)
	r.backfillSafeExplainForMaxAffectRows(
		ctx, out, run, snap, target, binding, runMapper, objectScope,
		stageSkills, groups, guardGroups, guardEvidence,
		&evidenceRefs, &sanEvidenceRefs, explainRowsByGroup, failedExplainGroups,
	)
	_, guardEvidence = selectGuardGroupsAndEvidence(groups, cachedSANGroups, evidenceRefs, sanEvidenceRefs)
	pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(out, stageSkills, guardGroups, guardEvidence, stageEngine, explainRowsByGroup)
	supplemented := appendDeterministicBuiltinFindingsWithExplain(out, stageSkills, guardGroups, guardEvidence, stageEngine, outputLocale, explainRowsByGroup)
	finalizeStageOutcomeConvergence(out)
	// Accept human text only after all runtime evidence and finding-reference
	// checks. A downgraded result must not retain a claim of completion.
	if len(lastResp.ToolRequests) == 0 && out.outcome == lastResp.Outcome {
		out.acceptedSummary = scrubInternalProseIdentifiers(lastResp.Summary, buildSkillNamesByKey(stageSkills), outputLocale)
		out.acceptedOutputLocale = outputLocale
	}
	if validityRes.Status == ValidityInvalid && out.outcome != "partial" {
		out.acceptedSummary = preconditionBlockedSummary(outputLocale)
		out.acceptedOutputLocale = outputLocale
	} else if supplemented > 0 && !hadBlockingBefore && out.outcome != "partial" {
		out.acceptedSummary = deterministicGuardBlockedSummary(outputLocale, supplemented)
		out.acceptedOutputLocale = outputLocale
	} else if pruned > 0 && len(out.findings) == 0 && out.outcome != "partial" {
		out.acceptedSummary = deterministicGuardPassedSummary(outputLocale)
		out.acceptedOutputLocale = outputLocale
	} else if tel := planRes.shardingTelemetry; tel != nil {
		// Re-synthesize from final post-guard governed findings so summary counts always match enforced severities.
		blockingCount, advisoryCount := 0, 0
		for _, f := range out.findings {
			if domain.SeverityRank(f.severity) >= domain.SeverityRank(domain.BlockSeverityThreshold) {
				blockingCount++
			} else {
				advisoryCount++
			}
		}
		allExpDegraded := tel.SkillShardCount == 0 && tel.ExpShardCount > 0 && tel.DegradedExpShards == tel.ExpShardCount
		out.acceptedSummary = synthesizeShardedSummary(outputLocale, out.outcome, blockingCount, advisoryCount, allExpDegraded)
		out.acceptedOutputLocale = outputLocale
	}
	providerName, modelName, fallbackCount := providerNameOf(chain), "unknown", 0
	if lastResult != nil {
		providerName, modelName, fallbackCount = lastResult.ProviderName, lastResult.ModelName, lastResult.FallbackCount
	}
	out.summary = map[string]any{
		"stage_position":       snap.StagePosition,
		"datasource_id":        snap.DatasourceID,
		"model_outcome":        out.outcome,
		"provider_name":        providerName,
		"model_name":           modelName,
		"fallback_count":       fallbackCount,
		"findings":             len(out.findings),
		"tool_calls":           len(out.toolCalls),
		"knowledge_entries":    len(stageKnowledge),
		"skills":               len(stageSkills),
		"rule_batches":         planRes.ruleBatchCount,
		"group_shards":         planRes.groupShardCount,
		"work_items":           planRes.workItemCount,
		"evidence_unavailable": out.evidenceUnavailable,
		"evidence_incomplete":  out.evidenceIncomplete,
		"execution_validity":   validityProof,
	}
	attachRuleShardingSummary(out, run.ID, snap.StagePosition, planRes.shardingTelemetry)
	return out.outcome, commit(ctx, out)
}

func attachRuleShardingSummary(out *stageOutcome, runID string, stagePos int32, tel *RuleShardingTelemetry) {
	out.summary["sharding_enabled"] = tel != nil && tel.ShardingEnabled
	if tel == nil {
		return
	}
	out.summary["rule_sharding"] = tel
	zap.L().Info("review_rule_sharding_completed",
		zap.String("review_run_id", runID),
		zap.Int32("stage_position", stagePos),
		zap.Bool("sharding_enabled", tel.ShardingEnabled),
		zap.Int("skill_shard_count", tel.SkillShardCount),
		zap.Int("exp_shard_count", tel.ExpShardCount),
		zap.Int64("total_prompt_tokens", tel.TotalPromptTokens),
		zap.Int64("total_completion_tokens", tel.TotalCompletionTokens),
		zap.Int64s("shard_latencies_ms", tel.ShardLatenciesMS),
		zap.Int64("wall_clock_ms", tel.WallClockMS),
		zap.Int("degraded_exp_shards", tel.DegradedExpShards),
		zap.Int("anti_bleed_dropped_count", tel.AntiBleedDroppedCount),
		zap.Int("exp_clamped_count", tel.ExpClampedCount),
		zap.Int("merged_dedup_count", tel.MergedDedupCount))
}

func mapGovernedStageFindings(
	out *stageOutcome,
	findings []provider.Finding,
	groups []provider.AnonymizedGroup,
	evidenceRefs []provider.NormalizedEvidenceRef,
	stageMandatorySeverities map[string]string,
	stageAdvisoryCaps map[string]string,
	stageSkills []agent.SkillInjection,
	outputLocale string,
) {
	groupIDs := make(map[string]bool, len(groups))
	for _, g := range groups {
		groupIDs[g.GroupID] = true
	}
	evidenceIDs := make(map[string]bool, len(evidenceRefs))
	for _, e := range evidenceRefs {
		evidenceIDs[e.EvidenceID] = true
	}
	skillNamesByKey := buildSkillNamesByKey(stageSkills)
	for _, f := range findings {
		normKey, keyReason := normalizeFindingKey(f.FindingKey, stageSkills, stageMandatorySeverities, stageAdvisoryCaps)
		if keyReason != "" {
			zap.L().Warn("review_finding_key_normalized",
				zap.String("raw_key", f.FindingKey),
				zap.String("normalized_key", normKey),
				zap.String("reason", keyReason))
		}
		severity, accepted := governFindingSeverity(normKey, f.Severity, stageMandatorySeverities, stageAdvisoryCaps)
		if !accepted {
			continue
		}
		cause, sourceKey := "agent_observation", ""
		if _, isMandatory := stageMandatorySeverities[normKey]; isMandatory {
			cause, sourceKey = "policy_finding", normKey
		} else if _, isAdvisory := stageAdvisoryCaps[normKey]; isAdvisory {
			cause, sourceKey = "knowledge_advisory", normKey
		}
		ev := []string{}
		if f.FactBasis == "evidence" {
			seenEv := make(map[string]bool, len(f.EvidenceIDs))
			for _, eid := range f.EvidenceIDs {
				normEID, healed := normalizeUUIDRef(eid, evidenceIDs)
				if healed {
					zap.L().Warn("review_finding_ref_normalized",
						zap.String("ref_kind", "evidence_id"),
						zap.String("raw_ref", eid),
						zap.String("normalized_ref", normEID))
				}
				if evidenceIDs[normEID] {
					if !seenEv[normEID] {
						seenEv[normEID] = true
						ev = append(ev, normEID)
					}
				} else {
					out.evidenceIncomplete = true
				}
			}
			if len(ev) == 0 {
				out.evidenceIncomplete = true
				continue
			}
		}
		title := scrubInternalProseIdentifiers(f.Title, skillNamesByKey, outputLocale)
		message := scrubInternalProseIdentifiers(f.Message, skillNamesByKey, outputLocale)
		suggest := scrubInternalProseIdentifiers(f.Suggestion, skillNamesByKey, outputLocale)
		seenGID := make(map[string]bool, len(f.FingerprintGroupIDs))
		for _, gid := range f.FingerprintGroupIDs {
			normGID, healed := normalizeUUIDRef(gid, groupIDs)
			if healed {
				zap.L().Warn("review_finding_ref_normalized",
					zap.String("ref_kind", "group_id"),
					zap.String("raw_ref", gid),
					zap.String("normalized_ref", normGID))
			}
			if !groupIDs[normGID] {
				out.evidenceIncomplete = true
				continue
			}
			if seenGID[normGID] {
				continue
			}
			seenGID[normGID] = true
			out.findings = append(out.findings, mappedFinding{
				cause: cause, sourceKey: sourceKey,
				groupID: normGID, category: f.Category, severity: domain.Severity(severity),
				title: title, message: message, suggest: suggest, evidence: ev,
			})
		}
	}
}

type boundSingleBatchToolCall struct {
	req       provider.ToolRequest
	args      map[string]any
	modelArgs map[string]any
	storedID  string
}

// runSingleBatchStage executes the iterative model-and-tool loop for stages whose rules fit in one batch.
func (r *AgentRunner) runSingleBatchStage(
	ctx context.Context,
	in singleBatchStageInput,
	st *singleBatchStageState,
) error {
	localePending := false
	schemaPending := false
	consecutiveNoOpToolTurns := 0
	seenEvidenceIDs := make(map[string]bool, len(st.evidenceRefs))
	seenEvidenceRefKeys := make(map[string]bool, len(st.evidenceRefs))
	for _, ref := range st.evidenceRefs {
		seenEvidenceIDs[ref.EvidenceID] = true
		seenEvidenceRefKeys[ref.EvidenceID+"\x00"+ref.FactKind] = true
	}

	for turn := 0; turn < in.rb.MaxModelTurns; turn++ {
		if ctx.Err() != nil {
			return &domain.Error{Code: 2007, Name: "REVIEW_COVERAGE_INCOMPLETE"}
		}
		if time.Now().After(in.deadline) {
			if localePending {
				return &domain.Error{Code: 2009, Name: "REVIEW_SCHEMA_INVALID"}
			}
			st.out.outcome = "partial"
			st.out.hardEvidenceIncomplete = true
			setIncompleteReason(st.out, "timed_out")
			break
		}
		if st.modelCalls >= in.rb.MaxModelCalls {
			st.out.outcome = "partial"
			st.out.hardEvidenceIncomplete = true
			setIncompleteReason(st.out, "model_turn_limit_reached")
			break
		}
		compiled, compileErr := r.resolveSingleBatchPolicy(ctx, in, st, turn)
		if compileErr != nil {
			return compileErr
		}
		st.objectScope = compiled.scope
		st.policyObjects = compiled.objects

		turnOut := r.invokeSingleBatchTurn(ctx, in, st, compiled, turn, localePending, schemaPending, consecutiveNoOpToolTurns > 0)
		if turnOut.err != nil {
			return turnOut.err
		}
		if turnOut.retry == modelTurnRetryLocale {
			localePending = true
			schemaPending = false
			continue
		}
		if turnOut.retry == modelTurnRetrySchema {
			schemaPending = true
			localePending = false
			continue
		}

		result := turnOut.result
		st.lastResp = result.Response
		st.lastResult = result
		localePending = false
		schemaPending = false
		if len(result.Response.ToolRequests) == 0 {
			break
		}

		prevUniqueIDs := len(seenEvidenceIDs)
		prevIncomplete := st.out.evidenceIncomplete
		liveCalls := r.collectSingleBatchLiveToolCalls(in, st, result)
		if len(liveCalls) > 0 {
			if err := r.executeSingleBatchLiveToolCalls(ctx, in, st, seenEvidenceIDs, seenEvidenceRefKeys, liveCalls); err != nil {
				return err
			}
		}
		if st.out.provenInvalidExecution || (len(seenEvidenceIDs) > prevUniqueIDs && stageExecutionProvenInvalid(ctx, in, st.evidenceRefs)) {
			st.out.provenInvalidExecution = true
			if st.objectScope.observed(st.evidenceRefs) &&
				metadataAdditionalFactsObserved(append(append([]provider.AnonymizedGroup{}, in.groups...), provider.AnonymizedGroup{Objects: st.policyObjects}), st.evidenceRefs) {
				st.provenInvalidShortCircuit = true
				break
			}
		}

		var abortSpin bool
		consecutiveNoOpToolTurns, abortSpin = advanceNoOpToolTurnCount(
			consecutiveNoOpToolTurns,
			len(seenEvidenceIDs) > prevUniqueIDs,
			st.out.evidenceIncomplete != prevIncomplete,
		)
		if abortSpin {
			st.out.evidenceIncomplete = true
			st.out.hardEvidenceIncomplete = true
			st.out.outcome = "partial"
			setIncompleteReason(st.out, "tool_loop_stalled")
			break
		}
	}
	return nil
}

func (r *AgentRunner) resolveSingleBatchPolicy(
	ctx context.Context,
	in singleBatchStageInput,
	st *singleBatchStageState,
	turn int,
) (compiledPolicy, error) {
	if turn == 0 && in.hasPrecompiled {
		return in.precompiled, nil
	}
	compiled, compileErr := r.compileStagePolicy(ctx, in.snap, in.target, in.run.ID, in.stageSkills, in.stageKnowledge,
		in.runMapper, in.binding, st.objectScope)
	if compileErr != nil {
		return compiledPolicy{}, logPolicyCompileFailure(in.run.ID, in.snap.StagePosition, len(in.stageSkills), len(in.stageKnowledge), compileErr)
	}
	return compiled, nil
}

func (r *AgentRunner) invokeSingleBatchTurn(
	ctx context.Context,
	in singleBatchStageInput,
	st *singleBatchStageState,
	compiled compiledPolicy,
	turn int,
	localePending, schemaPending, duplicateToolRetry bool,
) stageModelTurnOutcome {
	buildReqForEndpoint := func(reqCtx context.Context, ep provider.Endpoint) (provider.Request, error) {
		req := newBaseStagePromptRequest(
			in.db, in.run, in.target, in.targetContext, in.groups, compiled.objects,
			in.runMapper, in.stageLegend, in.outputLocale, st.out.evidenceIncomplete, st.cachedSANGroups,
		)
		req.rawSkills = in.stageSkills
		req.compiledSkills = compiled.skills
		req.rawKnowledge = in.stageKnowledge
		req.compiledKnowledge = compiled.knowledge
		req.evidence = st.evidenceRefs
		req.sanEvidence = st.sanEvidenceRefs
		req.localePending = localePending
		req.schemaPending = schemaPending
		req.duplicateToolRetry = duplicateToolRetry
		return r.buildStageEndpointRequest(reqCtx, req, ep)
	}
	canRetry := turn+1 < in.rb.MaxModelTurns && st.modelCalls+1 < in.rb.MaxModelCalls && time.Now().Before(in.deadline)
	return r.invokeStageModelTurn(ctx, stageModelTurnInput{
		db:              in.db,
		runID:           in.run.ID,
		stagePosition:   in.snap.StagePosition,
		chain:           in.chain,
		budgetSettings:  in.budgetSettings,
		perModelTimeout: in.rb.PerModelTimeout,
		deadline:        in.deadline,
		outputLocale:    in.outputLocale,
		canRetry:        canRetry,
		localeFailures:  &st.localeFailures,
		schemaRetries:   &st.schemaRetries,
		nextCallSeq: func() int {
			st.modelCalls++
			return st.modelCalls
		},
		buildReq: buildReqForEndpoint,
		sendGuard: func(sendCtx context.Context) error {
			_, err := r.compileStagePolicy(sendCtx, in.snap, in.target, in.run.ID, in.stageSkills, in.stageKnowledge, in.runMapper, in.binding, st.objectScope)
			return err
		},
	})
}

func (r *AgentRunner) collectSingleBatchLiveToolCalls(
	in singleBatchStageInput,
	st *singleBatchStageState,
	result *provider.Result,
) []boundSingleBatchToolCall {
	isSAN := resultEndpointIsSAN(in.chain, result)
	liveCalls := make([]boundSingleBatchToolCall, 0, len(result.Response.ToolRequests))
	for _, tr := range result.Response.ToolRequests {
		signature, err := toolRequestSignature(tr)
		if err != nil {
			st.out.evidenceIncomplete = true
			setIncompleteReason(st.out, "tool_execution_failed")
			continue
		}
		storedID := storedToolCallID(in.run.ID, in.snap.ID, tr.ToolCallID, signature)
		if prior, seen := st.executedCalls[tr.ToolCallID]; seen {
			if prior != signature {
				st.out.evidenceIncomplete = true
				setIncompleteReason(st.out, "tool_execution_failed")
				recordRejectedSingleBatchToolCall(in, st, storedID, tr.ToolName, true)
			}
			continue
		}

		callArgs := tr.Arguments
		translationOK := true
		if isSAN {
			callArgs, translationOK = translateSANToolArgsToTokens(tr.Arguments, in.runMapper, in.binding)
		}
		if hitPrehydratedSingleBatchCall(st, tr.ToolCallID, tr.ToolName, signature, callArgs, translationOK) {
			continue
		}
		if st.toolCalls >= in.rb.MaxToolCalls {
			st.out.evidenceIncomplete = true
			st.out.hardEvidenceIncomplete = true
			setIncompleteReason(st.out, "tool_execution_failed")
			break
		}

		st.executedCalls[tr.ToolCallID] = signature
		st.seenStoredCalls[storedID] = true
		st.toolCalls++
		scoped := validateToolCallScope(in.binding, in.runMapper, st.objectScope, r.registry, tr.ToolName, callArgs, translationOK)
		if !scoped.valid {
			st.out.evidenceIncomplete = true
			if scoped.hardReject {
				st.out.hardEvidenceIncomplete = true
			}
			setIncompleteReason(st.out, "tool_execution_failed")
			recordRejectedSingleBatchToolCall(in, st, storedID, tr.ToolName, false)
			continue
		}
		reqCopy := tr
		reqCopy.Arguments = callArgs
		liveCalls = append(liveCalls, boundSingleBatchToolCall{
			req: reqCopy, args: scoped.resolved, modelArgs: scoped.modelArgs, storedID: storedID,
		})
	}
	return liveCalls
}

func (r *AgentRunner) executeSingleBatchLiveToolCalls(
	ctx context.Context,
	in singleBatchStageInput,
	st *singleBatchStageState,
	seenEvidenceIDs map[string]bool,
	seenEvidenceRefKeys map[string]bool,
	liveCalls []boundSingleBatchToolCall,
) error {
	factSrc, closeSrc, ferr := r.deps.FactSourceFor(ctx, in.snap.DatasourceID, in.target, in.run.ID)
	if ferr != nil {
		st.out.evidenceIncomplete = true
		st.out.hardEvidenceIncomplete = true
		if st.out.incompleteReason == "" {
			st.out.incompleteReason = factSourceFailureReason(ferr)
		}
		for _, bc := range liveCalls {
			recordRejectedSingleBatchToolCall(in, st, bc.storedID, bc.req.ToolName, false)
		}
		return nil
	}
	defer closeSrc()
	factSrc = bindSchemaFactSource(factSrc, in.binding)
	for _, bc := range liveCalls {
		// Short-circuit diagnostics (e.g. safe_explain) once object-existence facts
		// already prove execution is invalid, preventing missing-object tool errors.
		if bc.req.ToolName == tool.NameSafeExplain && (st.out.provenInvalidExecution || stageExecutionProvenInvalid(ctx, in, st.evidenceRefs)) {
			st.out.provenInvalidExecution = true
			continue
		}
		execOut, execErr := r.executeValidatedToolCall(
			ctx, factSrc, bc.storedID, bc.req.ToolName, bc.args, bc.req.Arguments, bc.modelArgs, in.runMapper, in.binding,
		)
		st.out.toolCalls = append(st.out.toolCalls, persistence.ReviewToolCallModel{
			ID: execOut.res.ToolCallID, ReviewRunID: in.run.ID, StageReviewID: &in.snap.ID,
			ToolKind: string(execOut.res.ToolKind), ToolName: execOut.res.ToolName,
			Success: execOut.res.Success, ErrorCode: execOut.res.ErrorCode,
			StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
		})
		if !execOut.res.Success {
			if bc.req.ToolName == tool.NameSafeExplain && st.failedExplainGroups != nil {
				if groupID, _ := bc.req.Arguments["group_id"].(string); groupID != "" {
					st.failedExplainGroups[groupID] = true
				}
			}
			st.out.evidenceIncomplete = true
			st.out.toolExecHardIncomplete = true
			setIncompleteReason(st.out, "tool_execution_failed")
			continue
		}
		if execErr != nil {
			return execErr
		}
		if execOut.metadataIncomplete {
			st.out.evidenceIncomplete = true
			st.out.hardEvidenceIncomplete = true
			setIncompleteReason(st.out, "coverage_incomplete")
		} else if execOut.rowEstimateIncomplete && stageRequiresTableRowEstimate(in.stageSkills, in.stageKnowledge) {
			st.out.evidenceIncomplete = true
			st.out.hardEvidenceIncomplete = true
			setIncompleteReason(st.out, "table_statistics_unknown")
		}
		if bc.req.ToolName == "safe_explain" {
			groupID, _ := bc.req.Arguments["group_id"].(string)
			recordExplainRowsMap(st.explainRowsByGroup, groupID, execOut.res.NormalizedFact)
		}
		factID := execOut.factID
		if priorFactID, ok := st.factByHash[execOut.mac]; ok {
			factID = priorFactID
		} else {
			st.factByHash[execOut.mac] = factID
			st.out.evidence = append(st.out.evidence, evidenceDraft{
				factID: factID, source: "tool_call/" + execOut.res.ToolCallID, env: execOut.env, mac: execOut.mac, raw: execOut.rawFact,
			})
		}
		seenEvidenceIDs[factID] = true
		refKey := factID + "\x00" + execOut.res.ToolName
		if !seenEvidenceRefKeys[refKey] {
			seenEvidenceRefKeys[refKey] = true
			st.evidenceRefs = append(st.evidenceRefs, provider.NormalizedEvidenceRef{
				EvidenceID: factID, FactKind: execOut.res.ToolName, Fact: execOut.res.NormalizedFact})
			st.sanEvidenceRefs = append(st.sanEvidenceRefs, provider.NormalizedEvidenceRef{
				EvidenceID: factID, FactKind: execOut.res.ToolName, Fact: execOut.sanFact})
		}
	}
	return nil
}
