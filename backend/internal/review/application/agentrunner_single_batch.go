// agentrunner_single_batch.go holds single-batch stage state and prehydration handoff helpers.
package application

import (
	"context"
	"errors"
	"time"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type singleBatchStageInput struct {
	db                   *gorm.DB
	run                  *persistence.ReviewRunModel
	snap                 *persistence.StageReviewSnapshotModel
	chain                *provider.Chain
	target               frozenDatasourceTarget
	targetContext        string
	groups               []provider.AnonymizedGroup
	stageSkills          []agent.SkillInjection
	llmSkills            []agent.SkillInjection
	strippedBuiltinCount int
	stageKnowledge       []*knowledge.Entry
	stageLegend          []agent.TokenLegendEntry
	budgetSettings       BudgetSettings
	runMapper            *privacy.RunMapper
	binding              *stageSchemaBinding
	outputLocale         string
	rb                   agent.RuntimeBudget
	deadline             time.Time
	precompiled          compiledPolicy
	hasPrecompiled       bool
	validity             stageValidityFunc
}

type singleBatchStageState struct {
	out                       *stageOutcome
	objectScope               metadataScope
	policyObjects             []provider.AnonymizedObjectReference
	evidenceRefs              []provider.NormalizedEvidenceRef
	sanEvidenceRefs           []provider.NormalizedEvidenceRef
	cachedSANGroups           *[]provider.AnonymizedGroup
	explainRowsByGroup        map[string]int64
	failedExplainGroups       map[string]bool
	factByHash                map[string]string
	executedCalls             map[string]string
	seenStoredCalls           map[string]bool
	prehydratedBySig          map[string]cachedEvidenceEntry
	toolCalls                 int
	modelCalls                int
	localeFailures            int
	schemaRetries             int
	lastResult                *provider.Result
	lastResp                  *provider.Response
	provenInvalidShortCircuit bool
}

func applySingleBatchPrehydrateHandoff(
	h singleBatchPrehydrateHandoff,
	out *stageOutcome,
	factByHash map[string]string,
	seenStoredCalls map[string]bool,
	explainRowsByGroup map[string]int64,
	failedExplainGroups map[string]bool,
) ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef, map[string]cachedEvidenceEntry) {
	out.evidence = append(out.evidence, h.evidence...)
	out.toolCalls = append(out.toolCalls, h.toolCalls...)
	for k, v := range h.factByHash {
		factByHash[k] = v
	}
	for k, v := range h.seenStoredCalls {
		seenStoredCalls[k] = v
	}
	if explainRowsByGroup != nil {
		for gid, rows := range h.explainRowsByGroup {
			if prev, exists := explainRowsByGroup[gid]; !exists || rows > prev {
				explainRowsByGroup[gid] = rows
			}
		}
	}
	if failedExplainGroups != nil {
		for gid, failed := range h.failedExplainGroups {
			if failed {
				failedExplainGroups[gid] = true
			}
		}
	}
	if h.evidenceIncomplete {
		out.evidenceIncomplete = true
		if h.hardEvidenceIncomplete {
			out.hardEvidenceIncomplete = true
		}
		if h.toolExecHardIncomplete {
			out.toolExecHardIncomplete = true
		}
		if out.incompleteReason == "" && h.incompleteReason != "" {
			out.incompleteReason = h.incompleteReason
		}
	}
	return h.evidenceRefs, h.sanEvidenceRefs, h.bySig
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
		// Record deferred speculative audit row without charging st.toolCalls quota.
		if cached.deferredToolCall != nil && !st.seenStoredCalls[cached.deferredToolCall.ID] {
			st.seenStoredCalls[cached.deferredToolCall.ID] = true
			st.out.toolCalls = append(st.out.toolCalls, *cached.deferredToolCall)
		}
		st.out.evidenceIncomplete = true
		if cached.toolExecFailure && !cached.hardFailure {
			st.out.toolExecHardIncomplete = true
		} else {
			st.out.hardEvidenceIncomplete = true
		}
		setIncompleteReason(st.out, "tool_execution_failed")
	}
	return true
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

type singleBatchFallbackOutcome struct {
	usedSharding bool
	planRes      stagePlanningResult
}

func mergeExplainRowMaps(
	dstRows map[string]int64,
	dstFailed map[string]bool,
	srcRows map[string]int64,
	srcFailed map[string]bool,
) {
	for gid, rows := range srcRows {
		if prev, exists := dstRows[gid]; !exists || rows > prev {
			dstRows[gid] = rows
		}
	}
	for gid, failed := range srcFailed {
		if failed {
			dstFailed[gid] = true
		}
	}
}

func (r *AgentRunner) executeSingleBatchRepetitionFallback(
	ctx context.Context,
	planInput stagePlanningInput,
	baseInput singleBatchStageInput,
	pre *stagePreplanState,
	_ preAIDeterministicResult,
	singleState *singleBatchStageState,
	baseEvLen int,
	baseToolLen int,
) (singleBatchFallbackOutcome, error) {
	activeSkills := planInput.activeLLMSkills()
	zap.L().Warn("review_stage_repetition_loop_fallback",
		zap.String("review_run_id", planInput.run.ID),
		zap.Int64("stage_position", int64(planInput.snap.StagePosition)),
		zap.Int("llm_skills", len(activeSkills)),
		zap.Int("knowledge_entries", len(planInput.stageKnowledge)))
	if len(activeSkills) > 1 || len(planInput.stageKnowledge) > 0 {
		// Rewind prehydrated evidence/toolCalls before reusing pre.prehydratedStore in sharded fallback.
		planInput.out.evidence = planInput.out.evidence[:baseEvLen]
		planInput.out.toolCalls = planInput.out.toolCalls[:baseToolLen]
		fallbackPre := *pre
		if !fallbackPre.hasPrecompiled && fallbackPre.hasPolicies {
			precompiled, stageCatalog, compileErr := r.compileStagePolicyWithCatalog(
				ctx, planInput.snap, planInput.target, planInput.run.ID, activeSkills, planInput.stageKnowledge,
				planInput.runMapper, planInput.binding, fallbackPre.objectScope,
			)
			if compileErr != nil {
				return singleBatchFallbackOutcome{}, logPolicyCompileFailure(planInput.run.ID, planInput.snap.StagePosition, len(activeSkills), len(planInput.stageKnowledge), compileErr)
			}
			fallbackPre.precompiled = precompiled
			fallbackPre.stageCatalog = stageCatalog
			fallbackPre.hasPrecompiled = true
			fallbackPre.objectScope = precompiled.scope
			fallbackPre.policyObjects = precompiled.objects
		}
		fallbackPre.shardingCfg.Enabled = true
		fallbackPre.shardingCfg.ShardingStrategy = provider.ShardingStrategySemantic
		fallbackPre.shardingCfg.MinTotalRules = 0
		if len(activeSkills) > 1 {
			fallbackPre.shardingCfg.SkillShardSize = max(1, min(provider.DefaultSkillShardSize, (len(activeSkills)+1)/2))
		}
		fallbackPre.useExclusiveSharding = true
		fallbackPre.disableRepetitionRetry = true
		fbRes, fbErr := r.planAndExecuteMultiRuleBatches(ctx, planInput, &fallbackPre)
		if fbErr != nil {
			if errors.Is(fbErr, provider.ErrRepetitionLoopAborted) {
				return singleBatchFallbackOutcome{}, &domain.Error{Code: 2011, Name: "AI_PROVIDER_FAILED"}
			}
			return singleBatchFallbackOutcome{}, fbErr
		}
		return singleBatchFallbackOutcome{usedSharding: true, planRes: fbRes}, nil
	}
	// Minimal rule set: perform at most one controlled lightweight retry.
	if retryErr := r.runSingleBatchStage(ctx, baseInput, singleState); retryErr != nil {
		if errors.Is(retryErr, provider.ErrRepetitionLoopAborted) {
			return singleBatchFallbackOutcome{}, &domain.Error{Code: 2011, Name: "AI_PROVIDER_FAILED"}
		}
		return singleBatchFallbackOutcome{}, retryErr
	}
	return singleBatchFallbackOutcome{usedSharding: false}, nil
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
		if err := r.executeOneSingleBatchLiveToolCall(ctx, factSrc, in, st, seenEvidenceIDs, seenEvidenceRefKeys, bc); err != nil {
			return err
		}
	}
	return nil
}

func (r *AgentRunner) executeOneSingleBatchLiveToolCall(
	ctx context.Context,
	factSrc tool.FactSource,
	in singleBatchStageInput,
	st *singleBatchStageState,
	seenEvidenceIDs map[string]bool,
	seenEvidenceRefKeys map[string]bool,
	bc boundSingleBatchToolCall,
) error {
	// Short-circuit diagnostics (e.g. safe_explain) once object-existence facts
	// already prove execution is invalid, preventing missing-object tool errors.
	if bc.req.ToolName == tool.NameSafeExplain && (st.out.provenInvalidExecution || stageExecutionProvenInvalid(ctx, in, st.evidenceRefs)) {
		st.out.provenInvalidExecution = true
		return nil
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
		return nil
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
	return nil
}
