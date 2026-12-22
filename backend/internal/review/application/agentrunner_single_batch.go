// agentrunner_single_batch.go holds single-batch stage state and prehydration handoff helpers.
package application

import (
	"time"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"gorm.io/gorm"
)

type singleBatchStageInput struct {
	db             *gorm.DB
	run            *persistence.ReviewRunModel
	snap           *persistence.StageReviewSnapshotModel
	chain          *provider.Chain
	target         frozenDatasourceTarget
	targetContext  string
	groups         []provider.AnonymizedGroup
	stageSkills    []agent.SkillInjection
	stageKnowledge []*knowledge.Entry
	stageLegend    []agent.TokenLegendEntry
	budgetSettings BudgetSettings
	runMapper      *privacy.RunMapper
	binding        *stageSchemaBinding
	outputLocale   string
	rb             agent.RuntimeBudget
	deadline       time.Time
	precompiled    compiledPolicy
	hasPrecompiled bool
	validity       stageValidityFunc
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
