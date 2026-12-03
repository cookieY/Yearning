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
	stageMandatoryKeys := inj.mandatoryKeysByStage[snap.ID]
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
		mapper:             runMapper,
		evidenceIncomplete: !contextComplete || !inj.knowledgeScopeComplete[snap.ID],
		incompleteReason:   incompleteReason,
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
	}
	planRes, planErr := r.planAndExecuteStageBatches(ctx, stagePlanningInput{
		singleBatchStageInput: baseInput,
		objectScope:           objectScope,
		contextComplete:       contextComplete,
		incompleteReason:      incompleteReason,
		out:                   out,
	})
	if planErr != nil {
		return "", planErr
	}

	objectScope = planRes.objectScope
	policyObjects := planRes.policyObjects
	evidenceRefs := planRes.evidenceRefs
	sanEvidenceRefs := planRes.sanEvidenceRefs
	cachedSANGroups := planRes.cachedSANGroups
	lastResult := planRes.lastResult
	lastResp := planRes.lastResp

	if planRes.runSingleBatch {
		factByHash := map[string]string{}
		seenStoredCalls := map[string]bool{}
		var prehydratedBySig map[string]cachedEvidenceEntry
		if planRes.prehydratedStore != nil {
			evidenceRefs, sanEvidenceRefs, prehydratedBySig = applySingleBatchPrehydrateHandoff(
				planRes.prehydratedStore.singleBatchHandoff(), out, factByHash, seenStoredCalls,
			)
		}
		singleState := &singleBatchStageState{
			out:              out,
			objectScope:      objectScope,
			policyObjects:    policyObjects,
			evidenceRefs:     evidenceRefs,
			sanEvidenceRefs:  sanEvidenceRefs,
			cachedSANGroups:  &cachedSANGroups,
			factByHash:       factByHash,
			executedCalls:    map[string]string{},
			seenStoredCalls:  seenStoredCalls,
			prehydratedBySig: prehydratedBySig,
		}
		baseInput.precompiled = planRes.precompiled
		baseInput.hasPrecompiled = planRes.hasPrecompiled
		if err := r.runSingleBatchStage(ctx, baseInput, singleState); err != nil {
			return "", err
		}
		objectScope = singleState.objectScope
		policyObjects = singleState.policyObjects
		evidenceRefs = singleState.evidenceRefs
		lastResult = singleState.lastResult
		lastResp = singleState.lastResp
	}

	if out.outcome == "" && lastResp != nil {
		out.outcome = lastResp.Outcome
	}
	if lastResp == nil || len(lastResp.ToolRequests) > 0 {
		out.evidenceIncomplete = true
	}
	if !objectScope.observed(evidenceRefs) || !metadataAdditionalFactsObserved(append(append([]provider.AnonymizedGroup{}, groups...), provider.AnonymizedGroup{Objects: policyObjects}), evidenceRefs) {
		out.evidenceIncomplete = true
	}
	validityRes, technicalFindings, validityProof, err := validity(ctx, db, run,
		schemaBindings[snap.StagePosition], runMapper, stageEngine, outputLocale, evidenceRefs)
	if err != nil {
		return "", err
	}
	out.findings = append(out.findings, technicalFindings...)
	if validityRes.Status == ValidityUnknown {
		out.evidenceIncomplete = true
	}
	if out.evidenceIncomplete {
		out.outcome = "partial"
	}
	// NEW-AI-03: zero Observed evidence marker (all tools failed / all bindings rejected / no tools called
	// and no tokenized facts produced) — allows submission gates and UI to recognize unavailable evidence
	// rather than silently degrading to model_only.
	out.evidenceUnavailable = len(evidenceRefs) == 0
	if lastResp == nil {
		out.summary = map[string]any{"stage_position": snap.StagePosition, "model_outcome": "partial",
			"evidence_unavailable": out.evidenceUnavailable, "execution_validity": validityProof}
		return out.outcome, commit(ctx, out)
	}
	mapGovernedStageFindings(out, lastResp.Findings, groups, evidenceRefs, stageMandatoryKeys, stageAdvisoryCaps)
	if out.evidenceIncomplete {
		out.outcome = "partial"
	}
	// Accept human text only after all runtime evidence and finding-reference
	// checks. A downgraded result must not retain a claim of completion.
	if len(lastResp.ToolRequests) == 0 && out.outcome == lastResp.Outcome {
		out.acceptedSummary = lastResp.Summary
		out.acceptedOutputLocale = outputLocale
	}
	if validityRes.Status == ValidityInvalid && out.outcome != "partial" {
		out.acceptedSummary = "\u5b58\u5728\u76ee\u6807\u5bf9\u8c61\u72b6\u6001\u4e0e\u8bed\u53e5\u524d\u63d0\u4e0d\u7b26\u7684\u8bed\u53e5\uff08\u8be6\u89c1\u98ce\u9669\u53d1\u73b0\uff09\uff0c\u5df2\u963b\u65ad\u63d0\u4ea4\u3002"
		if outputLocale == "en-US" {
			out.acceptedSummary = "At least one statement's object state contradicts its execution prerequisite (see findings). Submission is blocked."
		}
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
	return out.outcome, commit(ctx, out)
}

func validateStagePolicyParameters(
	runID string,
	stagePos int32,
	stageSkills []agent.SkillInjection,
	stageKnowledge []*knowledge.Entry,
) error {
	for _, skill := range stageSkills {
		if err := agent.ValidatePolicyParameters(skill.KnowledgeText, skill.Parameters); err != nil {
			zap.L().Error("policy_parameters_invalid",
				zap.String("review_run_id", runID),
				zap.Int64("stage_position", int64(stagePos)),
				zap.String("prompt_tool_name", skill.Name))
			return &domain.Error{Code: domain.CodeReviewCoverageIncomp, Name: "policy_parameter_invalid"}
		}
	}
	for _, entry := range stageKnowledge {
		if entry == nil || agent.ValidatePolicyParameters(entry.Definition.KnowledgeText, nil) != nil {
			entryName := ""
			if entry != nil {
				entryName = entry.Name
			}
			zap.L().Error("policy_parameters_invalid",
				zap.String("review_run_id", runID),
				zap.Int64("stage_position", int64(stagePos)),
				zap.String("knowledge_entry_name", entryName))
			return &domain.Error{Code: domain.CodeReviewCoverageIncomp, Name: "policy_parameter_invalid"}
		}
	}
	return nil
}

func applySingleBatchPrehydrateHandoff(
	h singleBatchPrehydrateHandoff,
	out *stageOutcome,
	factByHash map[string]string,
	seenStoredCalls map[string]bool,
) ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef, map[string]cachedEvidenceEntry) {
	out.evidence = append(out.evidence, h.evidence...)
	out.toolCalls = append(out.toolCalls, h.toolCalls...)
	for k, v := range h.factByHash {
		factByHash[k] = v
	}
	for k, v := range h.seenStoredCalls {
		seenStoredCalls[k] = v
	}
	if h.evidenceIncomplete {
		out.evidenceIncomplete = true
		if out.incompleteReason == "" && h.incompleteReason != "" {
			out.incompleteReason = h.incompleteReason
		}
	}
	return h.evidenceRefs, h.sanEvidenceRefs, h.bySig
}

func mapGovernedStageFindings(
	out *stageOutcome,
	findings []provider.Finding,
	groups []provider.AnonymizedGroup,
	evidenceRefs []provider.NormalizedEvidenceRef,
	stageMandatoryKeys map[string]bool,
	stageAdvisoryCaps map[string]string,
) {
	groupIDs := make(map[string]bool, len(groups))
	for _, g := range groups {
		groupIDs[g.GroupID] = true
	}
	evidenceIDs := make(map[string]bool, len(evidenceRefs))
	for _, e := range evidenceRefs {
		evidenceIDs[e.EvidenceID] = true
	}
	for _, f := range findings {
		severity, accepted := governFindingSeverity(f.FindingKey, f.Severity, stageMandatoryKeys, stageAdvisoryCaps)
		if !accepted {
			continue
		}
		cause, sourceKey := "agent_observation", ""
		if stageMandatoryKeys[f.FindingKey] {
			cause, sourceKey = "policy_finding", f.FindingKey
		} else if _, isAdvisory := stageAdvisoryCaps[f.FindingKey]; isAdvisory {
			cause, sourceKey = "knowledge_advisory", f.FindingKey
		}
		ev := []string{}
		if f.FactBasis == "evidence" {
			for _, eid := range f.EvidenceIDs {
				if evidenceIDs[eid] {
					ev = append(ev, eid)
				} else {
					out.evidenceIncomplete = true
				}
			}
			if len(ev) == 0 {
				out.evidenceIncomplete = true
				continue
			}
		}
		for _, gid := range f.FingerprintGroupIDs {
			if !groupIDs[gid] {
				out.evidenceIncomplete = true
				continue
			}
			out.findings = append(out.findings, mappedFinding{
				cause: cause, sourceKey: sourceKey,
				groupID: gid, category: f.Category, severity: domain.Severity(severity),
				title: f.Title, message: f.Message, suggest: f.Suggestion, evidence: ev,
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
			break
		}
		if st.modelCalls >= in.rb.MaxModelCalls {
			st.out.outcome = "partial"
			break
		}
		compiled, compileErr := r.resolveSingleBatchPolicy(ctx, in, st, turn)
		if compileErr != nil {
			return compileErr
		}
		st.objectScope = compiled.scope
		st.policyObjects = compiled.objects

		turnOut := r.invokeSingleBatchTurn(ctx, in, st, compiled, turn, localePending, schemaPending)
		if turnOut.err != nil {
			return turnOut.err
		}
		if turnOut.retry == modelTurnRetryLocale {
			localePending = true
			continue
		}
		if turnOut.retry == modelTurnRetrySchema {
			schemaPending = true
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
		liveCalls := collectSingleBatchLiveToolCalls(in, st, result)
		if len(liveCalls) > 0 {
			if err := r.executeSingleBatchLiveToolCalls(ctx, in, st, seenEvidenceIDs, seenEvidenceRefKeys, liveCalls); err != nil {
				return err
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
			st.out.outcome = "partial"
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
	localePending, schemaPending bool,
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

func collectSingleBatchLiveToolCalls(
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
			continue
		}
		storedID := storedToolCallID(in.run.ID, in.snap.ID, tr.ToolCallID, signature)
		if prior, seen := st.executedCalls[tr.ToolCallID]; seen {
			if prior != signature {
				st.out.evidenceIncomplete = true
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
			break
		}

		st.executedCalls[tr.ToolCallID] = signature
		st.seenStoredCalls[storedID] = true
		st.toolCalls++
		modelArgs, resolved, valid := validateSingleBatchCallScope(in, st, callArgs, translationOK)
		if !valid {
			st.out.evidenceIncomplete = true
			recordRejectedSingleBatchToolCall(in, st, storedID, tr.ToolName, false)
			continue
		}
		reqCopy := tr
		reqCopy.Arguments = callArgs
		liveCalls = append(liveCalls, boundSingleBatchToolCall{
			req: reqCopy, args: resolved, modelArgs: modelArgs, storedID: storedID,
		})
	}
	return liveCalls
}

func hitPrehydratedSingleBatchCall(
	st *singleBatchStageState,
	toolCallID, toolName, signature string,
	callArgs map[string]any,
	translationOK bool,
) bool {
	if !translationOK || len(st.prehydratedBySig) == 0 {
		return false
	}
	canonicalSig, err := toolRequestSignature(provider.ToolRequest{ToolName: toolName, Arguments: callArgs})
	if err != nil {
		return false
	}
	cached, ok := st.prehydratedBySig[canonicalSig]
	if !ok {
		return false
	}
	st.executedCalls[toolCallID] = signature
	if !cached.success {
		st.out.evidenceIncomplete = true
	}
	return true
}

func validateSingleBatchCallScope(
	in singleBatchStageInput,
	st *singleBatchStageState,
	callArgs map[string]any,
	translationOK bool,
) (map[string]any, map[string]any, bool) {
	if !translationOK || !knownToolIdentifiers(callArgs, in.runMapper) || !st.objectScope.allows(callArgs) {
		return nil, nil, false
	}
	modelArgs := detokenizeToolArgs(callArgs, in.runMapper)
	resolved, bindingOK := resolveStageBindingToolArgs(in.binding, modelArgs)
	return modelArgs, resolved, bindingOK
}

func recordRejectedSingleBatchToolCall(
	in singleBatchStageInput,
	st *singleBatchStageState,
	storedID, toolName string,
	checkSeen bool,
) {
	if checkSeen {
		if st.seenStoredCalls[storedID] {
			return
		}
		st.seenStoredCalls[storedID] = true
		st.toolCalls++
	}
	now := time.Now().UTC()
	st.out.toolCalls = append(st.out.toolCalls, persistence.ReviewToolCallModel{
		ID: storedID, ReviewRunID: in.run.ID, StageReviewID: &in.snap.ID,
		ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: toolName,
		Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
	})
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
			st.out.evidenceIncomplete = true
			continue
		}
		if execErr != nil {
			return execErr
		}
		if execOut.metadataIncomplete {
			st.out.evidenceIncomplete = true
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
