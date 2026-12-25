// rule_batching_exec.go holds rule_batching domain helpers and operations.
package application

import (
	"context"
	"errors"
	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// maxPrehydrateTables is the reference table ceiling for full 3-kind upfront
	// prehydration (schema_metadata, index_metadata, table_statistics).
	maxPrehydrateTables = 32

	// maxPrehydrateCalls caps total upfront FactSource queries during stage
	// prehydration, prioritizing schema_metadata across tables first.
	maxPrehydrateCalls = maxPrehydrateTables * 3

	// maxPrehydrateExplainGroups caps upfront non-executing safe_explain calls
	// during SAN prehydration so large batches do not stall Turn 1.
	maxPrehydrateExplainGroups = 8

	// defaultPrehydrateExplainSubBudget bounds Phase-2 speculative safe_explain
	// latency so lock contention on the target database never exhausts the stage LLM budget.
	defaultPrehydrateExplainSubBudget = 8 * time.Second
)

var errPrehydrateExplainSubBudget = errors.New("review: prehydrate safe_explain sub-budget exhausted")

// prehydrate collects core scoped table and index metadata once on a single
// target connection before concurrent rule batches or SAN Turn 1 start.
// On SAN primary stages, it follows up with bounded non-executing safe_explain
// calls on the same FactSource connection.
func (st *stageEvidenceStore) prehydrate(ctx context.Context, deadline time.Time) error {
	if st.runner == nil || st.runner.deps.FactSourceFor == nil {
		return nil
	}
	planned := st.buildPrehydratePlan()
	if len(planned) == 0 {
		return nil
	}
	preCtx := ctx
	var cancel context.CancelFunc
	if !deadline.IsZero() {
		preCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	if preCtx.Err() != nil {
		return st.handlePrehydrateContextDone(ctx)
	}
	factSrc, closeSrc, err := st.runner.deps.FactSourceFor(preCtx, st.snap.DatasourceID, st.target, st.runID)
	if err != nil {
		if preCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return st.handlePrehydrateContextDone(ctx)
		}
		st.recordPrehydrateSourceFailure(planned, err)
		return nil
	}
	defer closeSrc()
	factSrc = bindSchemaFactSource(factSrc, st.binding)
	if err := st.runPrehydrateItems(ctx, preCtx, factSrc, planned); err != nil {
		return err
	}
	if preCtx.Err() != nil {
		return st.handlePrehydrateContextDone(ctx)
	}
	explainPlanned := st.buildPrehydrateExplainPlan()
	if len(explainPlanned) == 0 {
		return nil
	}
	return st.runPrehydrateExplainItems(ctx, preCtx, factSrc, explainPlanned)
}

func (st *stageEvidenceStore) handlePrehydrateContextDone(outerCtx context.Context) error {
	if outerCtx.Err() != nil {
		return &domain.Error{Code: domain.CodeReviewCoverageIncomp, Name: "REVIEW_COVERAGE_INCOMPLETE"}
	}
	st.mu.Lock()
	st.evidenceIncomplete = true
	st.hardEvidenceIncomplete = true
	if st.incompleteReason == "" {
		st.incompleteReason = "prehydrate_deadline_exceeded"
	}
	st.mu.Unlock()
	return nil
}

func (st *stageEvidenceStore) recordPrehydrateSourceFailure(planned []prehydratePlanItem, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.evidenceIncomplete = true
	st.hardEvidenceIncomplete = true
	if st.incompleteReason == "" {
		st.incompleteReason = factSourceFailureReason(err)
	}
	now := time.Now().UTC()
	for _, item := range planned {
		sig, serr := toolRequestSignature(provider.ToolRequest{ToolName: item.toolName, Arguments: item.tokenArgs})
		if serr != nil {
			continue
		}
		storedID := storedToolCallID(st.runID, st.snap.ID, "prehydrate:"+sig, sig)
		st.bySig[sig] = cachedEvidenceEntry{success: false, hardFailure: true}
		if !st.seenStoredCalls[storedID] {
			st.seenStoredCalls[storedID] = true
			st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
				ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
				ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: item.toolName,
				Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
			})
		}
	}
}

func (st *stageEvidenceStore) runPrehydrateItems(
	outerCtx, preCtx context.Context,
	factSrc tool.FactSource,
	planned []prehydratePlanItem,
) error {
	for _, item := range planned {
		if preCtx.Err() != nil {
			return st.handlePrehydrateContextDone(outerCtx)
		}
		sig, serr := toolRequestSignature(provider.ToolRequest{ToolName: item.toolName, Arguments: item.tokenArgs})
		if serr != nil {
			st.mu.Lock()
			st.evidenceIncomplete = true
			st.hardEvidenceIncomplete = true
			if st.incompleteReason == "" {
				st.incompleteReason = "coverage_incomplete"
			}
			st.mu.Unlock()
			continue
		}
		storedID := storedToolCallID(st.runID, st.snap.ID, "prehydrate:"+sig, sig)
		_, err := st.executeSingleAgainstSource(preCtx, factSrc, item.toolName, item.tokenArgs, sig, storedID, false)
		if preCtx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return st.handlePrehydrateContextDone(outerCtx)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (st *stageEvidenceStore) buildPrehydratePlan() []prehydratePlanItem {
	type tableKey struct {
		schema string
		table  string
	}
	schemaTables := make([]tableKey, 0)
	for schemaTok, tables := range st.scope.objects {
		for tableTok := range tables {
			schemaTables = append(schemaTables, tableKey{schema: schemaTok, table: tableTok})
		}
	}
	sort.Slice(schemaTables, func(i, j int) bool {
		if schemaTables[i].schema != schemaTables[j].schema {
			return schemaTables[i].schema < schemaTables[j].schema
		}
		return schemaTables[i].table < schemaTables[j].table
	})

	planned := make([]prehydratePlanItem, 0, min(len(schemaTables)*3, maxPrehydrateCalls))
	for _, toolName := range []string{"schema_metadata", "index_metadata", "table_statistics"} {
		for _, tk := range schemaTables {
			if len(planned) >= maxPrehydrateCalls {
				return planned
			}
			planned = append(planned, prehydratePlanItem{
				toolName:  toolName,
				tokenArgs: map[string]any{"schema": tk.schema, "table": tk.table},
			})
		}
	}
	return planned
}

func (st *stageEvidenceStore) recordSuccessfulToolOutcomeLocked(
	execOut validatedToolCallOutcome,
	tokenArgs map[string]any,
	sig string,
	storedID string,
	chargeQuota bool,
) cachedEvidenceEntry {
	if !st.seenStoredCalls[storedID] {
		st.seenStoredCalls[storedID] = true
		if chargeQuota {
			st.toolCallCount++
		}
		st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
			ID: execOut.res.ToolCallID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
			ToolKind: string(execOut.res.ToolKind), ToolName: execOut.res.ToolName,
			Success: execOut.res.Success, ErrorCode: execOut.res.ErrorCode,
			StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
		})
	}
	if execOut.metadataIncomplete {
		st.evidenceIncomplete = true
		st.hardEvidenceIncomplete = true
		if st.incompleteReason == "" {
			st.incompleteReason = "coverage_incomplete"
		}
	} else if execOut.rowEstimateIncomplete && st.requireRowEstimate {
		st.evidenceIncomplete = true
		st.hardEvidenceIncomplete = true
		if st.incompleteReason == "" {
			st.incompleteReason = "table_statistics_unknown"
		}
	}
	groupID := ""
	if execOut.res.ToolName == tool.NameSafeExplain {
		groupID, _ = tokenArgs["group_id"].(string)
		recordExplainRowsMap(st.explainRowsByGroup, groupID, execOut.res.NormalizedFact)
	}
	schemaTok, _ := tokenArgs["schema"].(string)
	tableTok, _ := tokenArgs["table"].(string)
	if priorFactID, ok := st.factByHash[execOut.mac]; ok {
		ref := provider.NormalizedEvidenceRef{EvidenceID: priorFactID, FactKind: execOut.res.ToolName, Fact: execOut.res.NormalizedFact}
		sanRef := provider.NormalizedEvidenceRef{EvidenceID: priorFactID, FactKind: execOut.res.ToolName, Fact: execOut.sanFact}
		st.appendScopedRefLocked(scopedEvidenceEntry{
			schemaTok: schemaTok, tableTok: tableTok, groupID: groupID, ref: ref, sanRef: sanRef,
		})
		entry := cachedEvidenceEntry{success: true, ref: ref, sanRef: sanRef}
		st.bySig[sig] = entry
		return entry
	}
	st.factByHash[execOut.mac] = execOut.factID
	st.evidence = append(st.evidence, evidenceDraft{
		factID: execOut.factID, source: "tool_call/" + execOut.res.ToolCallID, env: execOut.env, mac: execOut.mac, raw: execOut.rawFact,
	})
	ref := provider.NormalizedEvidenceRef{EvidenceID: execOut.factID, FactKind: execOut.res.ToolName, Fact: execOut.res.NormalizedFact}
	sanRef := provider.NormalizedEvidenceRef{EvidenceID: execOut.factID, FactKind: execOut.res.ToolName, Fact: execOut.sanFact}
	st.evidenceRefs = append(st.evidenceRefs, ref)
	st.sanEvidenceRefs = append(st.sanEvidenceRefs, sanRef)
	st.appendScopedRefLocked(scopedEvidenceEntry{
		schemaTok: schemaTok, tableTok: tableTok, groupID: groupID, ref: ref, sanRef: sanRef,
	})
	entry := cachedEvidenceEntry{success: true, ref: ref, sanRef: sanRef}
	st.bySig[sig] = entry
	return entry
}

func (st *stageEvidenceStore) executeSingleAgainstSource(
	ctx context.Context,
	factSrc tool.FactSource,
	toolName string,
	tokenArgs map[string]any,
	sig string,
	storedID string,
	chargeQuota bool,
) (cachedEvidenceEntry, error) {
	modelArgs := detokenizeToolArgs(tokenArgs, st.mapper)
	resolved, bindingOK := resolveStageBindingToolArgs(st.binding, modelArgs)
	if !knownToolIdentifiers(tokenArgs, st.mapper) || !st.scope.allows(tokenArgs) || !bindingOK {
		st.mu.Lock()
		st.evidenceIncomplete = true
		st.hardEvidenceIncomplete = true
		if st.incompleteReason == "" {
			st.incompleteReason = "tool_execution_failed"
		}
		now := time.Now().UTC()
		if !st.seenStoredCalls[storedID] {
			st.seenStoredCalls[storedID] = true
			if chargeQuota {
				st.toolCallCount++
			}
			st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
				ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
				ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: toolName,
				Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
			})
		}
		entry := cachedEvidenceEntry{success: false, hardFailure: true}
		st.bySig[sig] = entry
		st.mu.Unlock()
		return entry, nil
	}

	execOut, execErr := st.runner.executeValidatedToolCall(
		ctx, factSrc, storedID, toolName, resolved, tokenArgs, modelArgs, st.mapper, st.binding,
	)

	st.mu.Lock()
	defer st.mu.Unlock()

	if !execOut.res.Success {
		if toolName == tool.NameSafeExplain {
			if groupID, _ := tokenArgs["group_id"].(string); groupID != "" {
				st.failedExplainGroups[groupID] = true
			}
		}
		if !st.seenStoredCalls[storedID] {
			st.seenStoredCalls[storedID] = true
			if chargeQuota {
				st.toolCallCount++
			}
			st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
				ID: execOut.res.ToolCallID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
				ToolKind: string(execOut.res.ToolKind), ToolName: execOut.res.ToolName,
				Success: execOut.res.Success, ErrorCode: execOut.res.ErrorCode,
				StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
			})
		}
		st.evidenceIncomplete = true
		st.toolExecHardIncomplete = true
		if st.incompleteReason == "" && ctx.Err() == nil {
			st.incompleteReason = "tool_execution_failed"
		}
		entry := cachedEvidenceEntry{success: false, toolExecFailure: true}
		st.bySig[sig] = entry
		return entry, nil
	}
	if execErr != nil {
		if !st.seenStoredCalls[storedID] {
			st.seenStoredCalls[storedID] = true
			if chargeQuota {
				st.toolCallCount++
			}
			st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
				ID: execOut.res.ToolCallID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
				ToolKind: string(execOut.res.ToolKind), ToolName: execOut.res.ToolName,
				Success: execOut.res.Success, ErrorCode: execOut.res.ErrorCode,
				StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
			})
		}
		return cachedEvidenceEntry{}, execErr
	}
	return st.recordSuccessfulToolOutcomeLocked(execOut, tokenArgs, sig, storedID, chargeQuota), nil
}

func (st *stageEvidenceStore) appendScopedRefLocked(cand scopedEvidenceEntry) {
	for _, existing := range st.scopedRefs {
		if existing.schemaTok == cand.schemaTok &&
			existing.tableTok == cand.tableTok &&
			existing.groupID == cand.groupID &&
			existing.ref.EvidenceID == cand.ref.EvidenceID &&
			existing.ref.FactKind == cand.ref.FactKind {
			return
		}
	}
	st.scopedRefs = append(st.scopedRefs, cand)
}

func (st *stageEvidenceStore) initialEvidenceSnapshot() ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ev := append([]provider.NormalizedEvidenceRef(nil), st.evidenceRefs...)
	sanEv := append([]provider.NormalizedEvidenceRef(nil), st.sanEvidenceRefs...)
	return ev, sanEv
}

func (st *stageEvidenceStore) evidenceSnapshotForTables(allowedTables map[[2]string]bool) ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef) {
	return st.evidenceSnapshotForShard(allowedTables, nil)
}

func (st *stageEvidenceStore) evidenceSnapshotForShard(allowedTables map[[2]string]bool, allowedGroups map[string]bool) ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef) {
	if allowedTables == nil && allowedGroups == nil {
		return st.initialEvidenceSnapshot()
	}
	allowedSchemas := make(map[string]bool)
	for pair := range allowedTables {
		if pair[0] != "" {
			allowedSchemas[pair[0]] = true
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ev := make([]provider.NormalizedEvidenceRef, 0, len(st.scopedRefs))
	sanEv := make([]provider.NormalizedEvidenceRef, 0, len(st.scopedRefs))
	seen := make(map[string]bool, len(st.scopedRefs))
	for _, entry := range st.scopedRefs {
		if entry.groupID != "" {
			if allowedGroups == nil || !allowedGroups[entry.groupID] {
				continue
			}
		} else if entry.tableTok == "" {
			if entry.schemaTok != "" && !allowedSchemas[entry.schemaTok] {
				continue
			}
		} else if !allowedTables[[2]string{entry.schemaTok, entry.tableTok}] {
			continue
		}
		key := entry.ref.EvidenceID + "\x00" + entry.ref.FactKind
		if seen[key] {
			continue
		}
		seen[key] = true
		ev = append(ev, entry.ref)
		sanEv = append(sanEv, entry.sanRef)
	}
	return ev, sanEv
}

func (st *stageEvidenceStore) singleBatchHandoff() singleBatchPrehydrateHandoff {
	st.mu.Lock()
	defer st.mu.Unlock()
	factByHash := make(map[string]string, len(st.factByHash))
	for k, v := range st.factByHash {
		factByHash[k] = v
	}
	seenStored := make(map[string]bool, len(st.seenStoredCalls))
	for k, v := range st.seenStoredCalls {
		seenStored[k] = v
	}
	bySig := make(map[string]cachedEvidenceEntry, len(st.bySig))
	for k, v := range st.bySig {
		bySig[k] = v
	}
	var explainRows map[string]int64
	if len(st.explainRowsByGroup) > 0 {
		explainRows = make(map[string]int64, len(st.explainRowsByGroup))
		for k, v := range st.explainRowsByGroup {
			explainRows[k] = v
		}
	}
	var failedExplain map[string]bool
	if len(st.failedExplainGroups) > 0 {
		failedExplain = make(map[string]bool, len(st.failedExplainGroups))
		for k, v := range st.failedExplainGroups {
			failedExplain[k] = v
		}
	}
	return singleBatchPrehydrateHandoff{
		evidence:               append([]evidenceDraft(nil), st.evidence...),
		toolCalls:              append([]persistence.ReviewToolCallModel(nil), st.toolCalls...),
		evidenceRefs:           append([]provider.NormalizedEvidenceRef(nil), st.evidenceRefs...),
		sanEvidenceRefs:        append([]provider.NormalizedEvidenceRef(nil), st.sanEvidenceRefs...),
		factByHash:             factByHash,
		seenStoredCalls:        seenStored,
		bySig:                  bySig,
		explainRowsByGroup:     explainRows,
		failedExplainGroups:    failedExplain,
		evidenceIncomplete:     st.evidenceIncomplete,
		hardEvidenceIncomplete: st.hardEvidenceIncomplete,
		toolExecHardIncomplete: st.toolExecHardIncomplete,
		incompleteReason:       st.incompleteReason,
	}
}

func (st *stageEvidenceStore) explainRowsSnapshot() map[string]int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.explainRowsByGroup) == 0 {
		return nil
	}
	out := make(map[string]int64, len(st.explainRowsByGroup))
	for k, v := range st.explainRowsByGroup {
		out[k] = v
	}
	return out
}

func (st *stageEvidenceStore) failedExplainGroupsSnapshot() map[string]bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.failedExplainGroups) == 0 {
		return nil
	}
	out := make(map[string]bool, len(st.failedExplainGroups))
	for k, v := range st.failedExplainGroups {
		out[k] = v
	}
	return out
}

func (st *stageEvidenceStore) hasHardIncomplete() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.hardEvidenceIncomplete
}

func (st *stageEvidenceStore) hasToolExecHardIncomplete() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.toolExecHardIncomplete
}

func (st *stageEvidenceStore) finalSnapshot() (
	evidence []evidenceDraft,
	toolCalls []persistence.ReviewToolCallModel,
	evidenceRefs []provider.NormalizedEvidenceRef,
	incomplete bool,
	incompleteReason string,
) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]evidenceDraft(nil), st.evidence...),
		append([]persistence.ReviewToolCallModel(nil), st.toolCalls...),
		append([]provider.NormalizedEvidenceRef(nil), st.evidenceRefs...),
		st.evidenceIncomplete,
		st.incompleteReason
}

type ruleBatchResult struct {
	outcome                string
	lastResp               *provider.Response
	lastResult             *provider.Result
	evidenceIncomplete     bool
	hardEvidenceIncomplete bool
	toolExecHardIncomplete bool
	incompleteReason       string
	degradedExp            bool
	latencyMS              int64
	promptTokens           int64
	completionTokens       int64
	err                    error
}

type stageBatchExecInput struct {
	db                     *gorm.DB
	run                    *persistence.ReviewRunModel
	snap                   *persistence.StageReviewSnapshotModel
	chain                  *provider.Chain
	target                 frozenDatasourceTarget
	targetContext          string
	groups                 []provider.AnonymizedGroup
	sanGroups              []provider.AnonymizedGroup
	policyObjects          []provider.AnonymizedObjectReference
	stageCatalog           database.PolicyCatalog
	objectScope            metadataScope
	stageLegend            []agent.TokenLegendEntry
	budgetSettings         BudgetSettings
	runMapper              *privacy.RunMapper
	binding                *stageSchemaBinding
	outputLocale           string
	rb                     agent.RuntimeBudget
	deadline               time.Time
	store                  *stageEvidenceStore
	baseIncomplete         bool
	maxConcurrency         int
	disableRepetitionRetry bool
}

// executeRuleBatches executes partitioned rule batches with bounded concurrency,
// reusing pre-hydrated NormalizedEvidence and recording usage/audit entries
// consistently across all chunks.
func (r *AgentRunner) executeRuleBatches(
	ctx context.Context,
	in stageBatchExecInput,
	batches []ruleBatch,
) ([]ruleBatchResult, error) {
	items := make([]stageWorkItem, len(batches))
	for i := range batches {
		items[i] = stageWorkItem{batch: batches[i]}
	}
	return r.executeStageWorkItems(ctx, in, items)
}

func (r *AgentRunner) executeStageWorkItems(
	ctx context.Context,
	in stageBatchExecInput,
	items []stageWorkItem,
) ([]ruleBatchResult, error) {
	results := make([]ruleBatchResult, len(items))
	eg, batchCtx := errgroup.WithContext(ctx)

	var modelCallSeq atomic.Int64
	limit := in.maxConcurrency
	if limit <= 0 {
		limit = maxConcurrentRuleBatches
	}
	if limit > provider.MaxMaxShardConcurrency {
		limit = provider.MaxMaxShardConcurrency
	}
	concurrency := min(len(items), limit)
	if concurrency < 1 {
		concurrency = 1
	}
	eg.SetLimit(concurrency)

	for idx := range items {
		itemIdx := idx
		item := items[idx]
		eg.Go(func() error {
			res := r.executeSingleWorkItem(batchCtx, in, item, &modelCallSeq)
			results[itemIdx] = res
			if res.err != nil {
				// Independent <exp> shards degrade gracefully without cancelling <skill> siblings.
				if item.batch.shardKind == ruleShardExp {
					results[itemIdx].degradedExp = true
					return nil
				}
				return res.err
			}
			return nil
		})
	}
	_ = eg.Wait()

	// Check fatal non-<exp> errors in deterministic item order, preferring root cause over canceled siblings.
	var firstErr error
	for i, res := range results {
		if res.err == nil || items[i].batch.shardKind == ruleShardExp {
			continue
		}
		if firstErr == nil {
			firstErr = res.err
		}
		if !errors.Is(res.err, context.Canceled) {
			return results, res.err
		}
	}
	if firstErr != nil {
		if ctx.Err() != nil {
			return results, &domain.Error{Code: 2007, Name: "REVIEW_COVERAGE_INCOMPLETE"}
		}
		return results, firstErr
	}
	return results, nil
}

func mergeBatchSummaries(results []ruleBatchResult) string {
	seen := make(map[string]bool, len(results))
	parts := make([]string, 0, len(results))
	for _, res := range results {
		if res.lastResp == nil {
			continue
		}
		text := strings.TrimSpace(res.lastResp.Summary)
		if text == "" || seen[text] {
			continue
		}
		seen[text] = true
		parts = append(parts, text)
	}
	return strings.Join(parts, " ")
}
