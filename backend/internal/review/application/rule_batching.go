package application

import (
	"context"
	"errors"
	"fmt"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// planRuleBatches computes the unified ruleBudget from budgetEp.context_window,
// measures each rule's marginal token footprint using the format-agnostic
// buildReq callback, enforces the Fail-Closed safety floor for oversized rules,
// and returns either a single passthrough batch or deterministic slices.
func planRuleBatches(
	ctx context.Context,
	budgetEp provider.Endpoint,
	rawSkills, compiledSkills []agent.SkillInjection,
	rawKnowledge, compiledKnowledge []*knowledge.Entry,
	buildReq ruleBatchRequestBuilder,
) ([]ruleBatch, ruleBudgetPlan, error) {
	baseReq, err := buildReq(ctx, nil, nil, nil, nil)
	if err != nil {
		return nil, ruleBudgetPlan{}, err
	}
	plan := computeRuleBudget(budgetEp, baseReq)
	if len(rawSkills) == 0 && len(rawKnowledge) == 0 {
		return []ruleBatch{{}}, plan, nil
	}
	if plan.contextWindow <= 0 {
		return []ruleBatch{{
			rawSkills:         rawSkills,
			compiledSkills:    compiledSkills,
			rawKnowledge:      rawKnowledge,
			compiledKnowledge: compiledKnowledge,
		}}, plan, nil
	}
	if plan.hardMaxRuleTokens <= 0 {
		return nil, plan, newRuleExceedsContextWindowError(fmt.Sprintf(
			"base review context (~%d tokens) plus output reserve (%d tokens) exceeds provider context_window (%d); increase provider context_window or reduce SQL batch size",
			plan.baseTokens, plan.outputReserve, plan.contextWindow,
		))
	}

	baseSysTokens := estimateTextTokensConservative(baseReq.SystemPrompt)
	items := make([]measuredRuleItem, 0, len(rawSkills)+len(rawKnowledge))
	totalRuleTokens := 0

	for i := range rawSkills {
		var singleCompiled []agent.SkillInjection
		if i < len(compiledSkills) {
			singleCompiled = compiledSkills[i : i+1]
		}
		req, rerr := buildReq(ctx, rawSkills[i:i+1], singleCompiled, nil, nil)
		if rerr != nil {
			return nil, plan, rerr
		}
		delta := estimateTextTokensConservative(req.SystemPrompt) - baseSysTokens
		if delta < 1 {
			delta = 1
		}
		label := strings.TrimSpace(rawSkills[i].Name)
		if label == "" {
			label = strings.TrimSpace(rawSkills[i].FindingKey)
		}
		if delta > plan.hardMaxRuleTokens {
			return nil, plan, newRuleExceedsContextWindowError(fmt.Sprintf(
				"single rule %q requires ~%d tokens plus base context (~%d tokens) and output reserve (%d tokens), exceeding provider context_window (%d); increase provider context_window or simplify this rule",
				label, delta, plan.baseTokens, plan.outputReserve, plan.contextWindow,
			))
		}
		totalRuleTokens += delta
		items = append(items, measuredRuleItem{
			isSkill:  true,
			skillIdx: i,
			label:    label,
			tokens:   delta,
		})
	}

	for j := range rawKnowledge {
		var singleCompiled []*knowledge.Entry
		if j < len(compiledKnowledge) {
			singleCompiled = compiledKnowledge[j : j+1]
		}
		req, rerr := buildReq(ctx, nil, nil, rawKnowledge[j:j+1], singleCompiled)
		if rerr != nil {
			return nil, plan, rerr
		}
		delta := estimateTextTokensConservative(req.SystemPrompt) - baseSysTokens
		if delta < 1 {
			delta = 1
		}
		label := ""
		if rawKnowledge[j] != nil {
			label = strings.TrimSpace(rawKnowledge[j].Name)
			if label == "" {
				label = strings.TrimSpace(rawKnowledge[j].FindingKey)
			}
		}
		if delta > plan.hardMaxRuleTokens {
			return nil, plan, newRuleExceedsContextWindowError(fmt.Sprintf(
				"single experience rule %q requires ~%d tokens plus base context (~%d tokens) and output reserve (%d tokens), exceeding provider context_window (%d); increase provider context_window or simplify this rule",
				label, delta, plan.baseTokens, plan.outputReserve, plan.contextWindow,
			))
		}
		totalRuleTokens += delta
		items = append(items, measuredRuleItem{
			isSkill:      false,
			knowledgeIdx: j,
			label:        label,
			tokens:       delta,
		})
	}

	// Single-batch passthrough when all filtered rules fit within ruleBudget.
	if totalRuleTokens <= plan.ruleBudget {
		return []ruleBatch{{
			rawSkills:         rawSkills,
			compiledSkills:    compiledSkills,
			rawKnowledge:      rawKnowledge,
			compiledKnowledge: compiledKnowledge,
			estimatedTokens:   totalRuleTokens,
		}}, plan, nil
	}

	// Deterministic sequential packing into batches fitting within ruleBudget.
	// Any single item with ruleBudget < tokens <= hardMaxRuleTokens runs in its
	// own solo batch so mandatory rules are never dropped or truncated.
	batches := make([]ruleBatch, 0, (totalRuleTokens/max(plan.ruleBudget, 1))+1)
	var cur ruleBatch
	flush := func() {
		if len(cur.rawSkills) > 0 || len(cur.rawKnowledge) > 0 {
			batches = append(batches, cur)
			cur = ruleBatch{}
		}
	}
	appendItem := func(b *ruleBatch, item measuredRuleItem) {
		if item.isSkill {
			b.rawSkills = append(b.rawSkills, rawSkills[item.skillIdx])
			if item.skillIdx < len(compiledSkills) {
				b.compiledSkills = append(b.compiledSkills, compiledSkills[item.skillIdx])
			}
		} else {
			b.rawKnowledge = append(b.rawKnowledge, rawKnowledge[item.knowledgeIdx])
			if item.knowledgeIdx < len(compiledKnowledge) {
				b.compiledKnowledge = append(b.compiledKnowledge, compiledKnowledge[item.knowledgeIdx])
			}
		}
		b.estimatedTokens += item.tokens
	}

	for _, item := range items {
		if item.tokens > plan.ruleBudget {
			flush()
			var solo ruleBatch
			appendItem(&solo, item)
			batches = append(batches, solo)
			continue
		}
		if cur.estimatedTokens > 0 && cur.estimatedTokens+item.tokens > plan.ruleBudget {
			flush()
		}
		appendItem(&cur, item)
	}
	flush()

	return batches, plan, nil
}

// mergeBatchFindings deterministically merges findings produced across rule
// batches by (fingerprint_group_id, finding_key), retaining the highest
// severity and deduplicating/merging evidence_ids.
func mergeBatchFindings(batchFindings [][]provider.Finding) []provider.Finding {
	type mergeKey struct {
		groupID    string
		findingKey string
	}
	type mergedEntry struct {
		finding  provider.Finding
		evSet    map[string]bool
		hasEvRef bool
	}

	byKey := make(map[mergeKey]*mergedEntry)
	keys := make([]mergeKey, 0)

	for _, findings := range batchFindings {
		for _, f := range findings {
			for _, gid := range f.FingerprintGroupIDs {
				mk := mergeKey{groupID: gid, findingKey: f.FindingKey}
				entry, exists := byKey[mk]
				if !exists {
					evSet := make(map[string]bool, len(f.EvidenceIDs))
					hasEv := f.FactBasis == "evidence"
					if hasEv {
						for _, eid := range f.EvidenceIDs {
							evSet[eid] = true
						}
					}
					cp := f
					cp.FingerprintGroupIDs = []string{gid}
					cp.EvidenceIDs = nil
					byKey[mk] = &mergedEntry{finding: cp, evSet: evSet, hasEvRef: hasEv}
					keys = append(keys, mk)
					continue
				}
				if domain.SeverityRank(domain.Severity(f.Severity)) > domain.SeverityRank(domain.Severity(entry.finding.Severity)) {
					entry.finding.Severity = f.Severity
					entry.finding.Category = f.Category
					entry.finding.Title = f.Title
					entry.finding.Message = f.Message
					entry.finding.Suggestion = f.Suggestion
				}
				if f.FactBasis == "evidence" {
					entry.hasEvRef = true
					for _, eid := range f.EvidenceIDs {
						entry.evSet[eid] = true
					}
				}
			}
		}
	}

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].groupID != keys[j].groupID {
			return keys[i].groupID < keys[j].groupID
		}
		return keys[i].findingKey < keys[j].findingKey
	})

	out := make([]provider.Finding, 0, len(keys))
	for _, mk := range keys {
		entry := byKey[mk]
		if entry.hasEvRef {
			entry.finding.FactBasis = "evidence"
			evIDs := make([]string, 0, len(entry.evSet))
			for eid := range entry.evSet {
				evIDs = append(evIDs, eid)
			}
			sort.Strings(evIDs)
			entry.finding.EvidenceIDs = evIDs
		} else {
			entry.finding.EvidenceIDs = []string{}
		}
		out = append(out, entry.finding)
	}
	return out
}

// executeToolRequests serves model tool_requests across concurrent batches using
// cached pre-hydrated facts and singleflight deduplication so target databases
// are queried at most once per canonical (tool, args) signature.
func (st *stageEvidenceStore) executeToolRequests(
	ctx context.Context,
	requests []provider.ToolRequest,
	isSAN bool,
) ([]provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef, bool, error) {
	added := make([]provider.NormalizedEvidenceRef, 0, len(requests))
	addedSAN := make([]provider.NormalizedEvidenceRef, 0, len(requests))
	incomplete := false

	for _, tr := range requests {
		callArgs := tr.Arguments
		translationOK := true
		if isSAN {
			callArgs, translationOK = translateSANToolArgsToTokens(tr.Arguments, st.mapper, st.binding)
		}
		if !translationOK {
			hardReject := !isInScopeNonTableToolReject(st.binding, st.mapper, st.scope, tr.ToolName, callArgs)
			st.mu.Lock()
			st.evidenceIncomplete = true
			if hardReject {
				st.hardEvidenceIncomplete = true
			}
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			now := time.Now().UTC()
			if rawSig, serr := toolRequestSignature(tr); serr == nil {
				storedID := storedToolCallID(st.runID, st.snap.ID, tr.ToolCallID, rawSig)
				if !st.seenStoredCalls[storedID] {
					st.seenStoredCalls[storedID] = true
					st.toolCallCount++
					st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
						ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
						ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: tr.ToolName,
						Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
					})
				}
			}
			st.mu.Unlock()
			incomplete = true
			continue
		}

		canonicalReq := provider.ToolRequest{ToolCallID: tr.ToolCallID, ToolName: tr.ToolName, Arguments: callArgs}
		sig, serr := toolRequestSignature(canonicalReq)
		if serr != nil {
			st.mu.Lock()
			st.evidenceIncomplete = true
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			st.mu.Unlock()
			incomplete = true
			continue
		}

		// Fast path: reuse already pre-hydrated or sibling-fetched evidence without
		// touching the target database.
		st.mu.Lock()
		if cached, ok := st.bySig[sig]; ok {
			if cached.success {
				st.mu.Unlock()
				added = append(added, cached.ref)
				addedSAN = append(addedSAN, cached.sanRef)
			} else {
				// Mirror hitPrehydratedSingleBatchCall so multi-batch/shard paths
				// fail closed identically when the model explicitly requests a
				// prehydrated tool call that failed speculatively.
				if cached.deferredToolCall != nil && !st.seenStoredCalls[cached.deferredToolCall.ID] {
					st.seenStoredCalls[cached.deferredToolCall.ID] = true
					st.toolCalls = append(st.toolCalls, *cached.deferredToolCall)
				}
				st.evidenceIncomplete = true
				if cached.toolExecFailure && !cached.hardFailure {
					st.toolExecHardIncomplete = true
				} else {
					st.hardEvidenceIncomplete = true
				}
				if st.incompleteReason == "" {
					st.incompleteReason = "tool_execution_failed"
				}
				st.mu.Unlock()
				incomplete = true
			}
			continue
		}
		if prior, seen := st.executedCalls[tr.ToolCallID]; seen && prior != sig {
			st.evidenceIncomplete = true
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			storedID := storedToolCallID(st.runID, st.snap.ID, tr.ToolCallID, sig)
			if !st.seenStoredCalls[storedID] {
				st.seenStoredCalls[storedID] = true
				st.toolCallCount++
				now := time.Now().UTC()
				st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
					ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
					ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: tr.ToolName,
					Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
				})
			}
			st.mu.Unlock()
			incomplete = true
			continue
		}
		if st.toolCallCount >= st.rb.MaxToolCalls {
			st.evidenceIncomplete = true
			st.hardEvidenceIncomplete = true
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			st.mu.Unlock()
			incomplete = true
			break
		}
		st.executedCalls[tr.ToolCallID] = sig
		st.mu.Unlock()

		storedID := storedToolCallID(st.runID, st.snap.ID, tr.ToolCallID, sig)
		// SEC-0041: validate token membership, stage object scope, and schema
		// binding BEFORE opening a FactSource or touching the target database.
		var reg *tool.Registry
		if st.runner != nil {
			reg = st.runner.registry
		}
		scoped := validateToolCallScope(st.binding, st.mapper, st.scope, reg, tr.ToolName, callArgs, true)
		if !scoped.valid {
			st.mu.Lock()
			st.evidenceIncomplete = true
			if scoped.hardReject {
				st.hardEvidenceIncomplete = true
			}
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			now := time.Now().UTC()
			if !st.seenStoredCalls[storedID] {
				st.seenStoredCalls[storedID] = true
				st.toolCallCount++
				st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
					ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
					ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: tr.ToolName,
					Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
				})
			}
			st.bySig[sig] = cachedEvidenceEntry{success: false, hardFailure: scoped.hardReject}
			st.mu.Unlock()
			incomplete = true
			continue
		}

		val, err, _ := st.sf.Do(sig, func() (any, error) {
			st.mu.Lock()
			if cached, ok := st.bySig[sig]; ok {
				st.mu.Unlock()
				return cached, nil
			}
			st.mu.Unlock()

			factSrc, closeSrc, ferr := st.runner.deps.FactSourceFor(ctx, st.snap.DatasourceID, st.target, st.runID)
			if ferr != nil {
				st.mu.Lock()
				st.evidenceIncomplete = true
				st.hardEvidenceIncomplete = true
				if st.incompleteReason == "" {
					st.incompleteReason = factSourceFailureReason(ferr)
				}
				now := time.Now().UTC()
				if !st.seenStoredCalls[storedID] {
					st.seenStoredCalls[storedID] = true
					st.toolCallCount++
					st.toolCalls = append(st.toolCalls, persistence.ReviewToolCallModel{
						ID: storedID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
						ToolKind: string(tool.KindBuiltinDatabaseFact), ToolName: tr.ToolName,
						Success: false, ErrorCode: factErrCodePtr(2012), StartedAt: now, FinishedAt: now,
					})
				}
				entry := cachedEvidenceEntry{success: false}
				st.bySig[sig] = entry
				st.mu.Unlock()
				return entry, nil
			}
			defer closeSrc()
			factSrc = bindSchemaFactSource(factSrc, st.binding)
			return st.executeSingleAgainstSource(ctx, factSrc, tr.ToolName, callArgs, sig, storedID, true)
		})
		if err != nil {
			return added, addedSAN, true, err
		}
		entry := val.(cachedEvidenceEntry)
		if entry.success {
			added = append(added, entry.ref)
			addedSAN = append(addedSAN, entry.sanRef)
		} else {
			incomplete = true
		}
	}
	return added, addedSAN, incomplete, nil
}

type workItemTurnState struct {
	groups                   []provider.AnonymizedGroup
	localSANGroups           []provider.AnonymizedGroup
	batch                    ruleBatch
	batchEvidence            []provider.NormalizedEvidenceRef
	batchSANEvidence         []provider.NormalizedEvidenceRef
	seenEvidence             map[string]bool
	res                      ruleBatchResult
	batchCalls               int
	localeFailures           int
	localePending            bool
	schemaRetries            int
	schemaPending            bool
	repetitionRetries        int
	consecutiveNoOpToolTurns int
	expNoToolsRetried        bool
}

func newWorkItemTurnState(in stageBatchExecInput, item stageWorkItem) *workItemTurnState {
	groups := in.groups
	if item.groups != nil {
		groups = item.groups
	}
	var batchEvidence, batchSANEvidence []provider.NormalizedEvidenceRef
	if item.hasScopedEvidence {
		batchEvidence = append([]provider.NormalizedEvidenceRef(nil), item.initialEvidence...)
		batchSANEvidence = append([]provider.NormalizedEvidenceRef(nil), item.initialSANEvidence...)
	} else {
		batchEvidence, batchSANEvidence = in.store.initialEvidenceSnapshot()
	}
	seenEvidence := make(map[string]bool, len(batchEvidence))
	for _, ref := range batchEvidence {
		seenEvidence[ref.EvidenceID] = true
	}
	localSANGroups := in.sanGroups
	if item.sanGroups != nil {
		localSANGroups = item.sanGroups
	}
	// Decouple independent advisory <exp> shards from top-level evidence_incomplete
	// so partial-state prompt priors never suppress <exp> findings.
	baseIncomplete := in.baseIncomplete
	if item.batch.shardKind == ruleShardExp {
		baseIncomplete = false
	}
	return &workItemTurnState{
		groups:           groups,
		localSANGroups:   localSANGroups,
		batch:            item.batch,
		batchEvidence:    batchEvidence,
		batchSANEvidence: batchSANEvidence,
		seenEvidence:     seenEvidence,
		res:              ruleBatchResult{evidenceIncomplete: baseIncomplete},
	}
}

func (r *AgentRunner) buildWorkItemTurnInput(
	in stageBatchExecInput,
	st *workItemTurnState,
	turn int,
	modelCallSeq *atomic.Int64,
) stageModelTurnInput {
	buildReqForEndpoint := func(reqCtx context.Context, ep provider.Endpoint) (provider.Request, error) {
		req := newBaseStagePromptRequest(
			in.db, in.run, in.target, in.targetContext, st.groups, in.policyObjects,
			in.runMapper, in.stageLegend, in.outputLocale, st.res.evidenceIncomplete, &st.localSANGroups,
		)
		req.rawSkills = st.batch.rawSkills
		req.compiledSkills = st.batch.compiledSkills
		req.rawKnowledge = st.batch.rawKnowledge
		req.compiledKnowledge = st.batch.compiledKnowledge
		req.evidence = st.batchEvidence
		req.sanEvidence = st.batchSANEvidence
		req.localePending = st.localePending
		req.schemaPending = st.schemaPending
		req.duplicateToolRetry = st.consecutiveNoOpToolTurns > 0
		return r.buildStageEndpointRequest(reqCtx, req, ep)
	}

	canRetry := turn+1 < in.rb.MaxModelTurns && st.batchCalls+1 < in.rb.MaxModelCalls && time.Now().Before(in.deadline)
	return stageModelTurnInput{
		db:               in.db,
		runID:            in.run.ID,
		stagePosition:    in.snap.StagePosition,
		chain:            in.chain,
		budgetSettings:   in.budgetSettings,
		perModelTimeout:  in.rb.PerModelTimeout,
		deadline:         in.deadline,
		outputLocale:     in.outputLocale,
		canRetry:         canRetry,
		localeFailures:   &st.localeFailures,
		schemaRetries:    &st.schemaRetries,
		preserveCanceled: true,
		nextCallSeq: func() int {
			st.batchCalls++
			return int(modelCallSeq.Add(1))
		},
		buildReq: buildReqForEndpoint,
		sendGuard: func(context.Context) error {
			if len(st.batch.rawSkills) == 0 && len(st.batch.rawKnowledge) == 0 {
				return nil
			}
			_, err := compilePolicy(st.batch.rawSkills, st.batch.rawKnowledge, in.runMapper, in.binding, in.stageCatalog, in.target.DatabaseName, in.objectScope)
			return err
		},
	}
}

func applyWorkItemToolTurn(
	ctx context.Context,
	in stageBatchExecInput,
	st *workItemTurnState,
	result *provider.Result,
) (bool, error) {
	prevUniqueIDs := len(st.seenEvidence)
	prevIncomplete := st.res.evidenceIncomplete
	added, addedSAN, inc, toolErr := in.store.executeToolRequests(ctx, result.Response.ToolRequests, resultEndpointIsSAN(in.chain, result))
	if toolErr != nil {
		return true, toolErr
	}
	if inc {
		st.res.evidenceIncomplete = true
		if in.store.hasHardIncomplete() {
			st.res.hardEvidenceIncomplete = true
		}
		if in.store.hasToolExecHardIncomplete() {
			st.res.toolExecHardIncomplete = true
		}
	}
	for i := range added {
		if st.seenEvidence[added[i].EvidenceID] {
			continue
		}
		st.seenEvidence[added[i].EvidenceID] = true
		st.batchEvidence = append(st.batchEvidence, added[i])
		if i < len(addedSAN) {
			st.batchSANEvidence = append(st.batchSANEvidence, addedSAN[i])
		}
	}
	var abortSpin bool
	st.consecutiveNoOpToolTurns, abortSpin = advanceNoOpToolTurnCount(
		st.consecutiveNoOpToolTurns,
		len(st.seenEvidence) > prevUniqueIDs,
		st.res.evidenceIncomplete != prevIncomplete,
	)
	if abortSpin {
		st.res.evidenceIncomplete = true
		st.res.hardEvidenceIncomplete = true
		st.res.outcome = "partial"
		if st.res.incompleteReason == "" {
			st.res.incompleteReason = "tool_loop_stalled"
		}
		return true, nil
	}
	return false, nil
}

func finalizeWorkItemResult(st *workItemTurnState) ruleBatchResult {
	if st.res.outcome == "" && st.res.lastResp != nil {
		st.res.outcome = st.res.lastResp.Outcome
	}
	if st.batch.shardKind == ruleShardExp {
		if st.res.lastResp == nil || len(st.res.lastResp.ToolRequests) > 0 {
			st.res.degradedExp = true
		}
		return st.res
	}
	if st.res.lastResp == nil || len(st.res.lastResp.ToolRequests) > 0 {
		st.res.evidenceIncomplete = true
		st.res.hardEvidenceIncomplete = true
		st.res.outcome = "partial"
		if st.res.incompleteReason == "" {
			st.res.incompleteReason = "model_turn_limit_reached"
		}
	}
	return st.res
}

func (r *AgentRunner) executeSingleWorkItem(
	ctx context.Context,
	in stageBatchExecInput,
	item stageWorkItem,
	modelCallSeq *atomic.Int64,
) (res ruleBatchResult) {
	started := time.Now()
	st := newWorkItemTurnState(in, item)
	defer func() {
		res.latencyMS = time.Since(started).Milliseconds()
	}()
	for turn := 0; turn < in.rb.MaxModelTurns; turn++ {
		if ctx.Err() != nil {
			st.res.err = ctx.Err()
			return st.res
		}
		if time.Now().After(in.deadline) {
			if st.localePending {
				st.res.err = &domain.Error{Code: 2009, Name: "REVIEW_SCHEMA_INVALID"}
				return st.res
			}
			if st.batch.shardKind == ruleShardExp {
				st.res.degradedExp = true
				break
			}
			st.res.outcome = "partial"
			st.res.hardEvidenceIncomplete = true
			if st.res.incompleteReason == "" {
				st.res.incompleteReason = "timed_out"
			}
			break
		}
		if st.batchCalls >= in.rb.MaxModelCalls {
			if st.batch.shardKind == ruleShardExp {
				st.res.degradedExp = true
				break
			}
			st.res.outcome = "partial"
			st.res.hardEvidenceIncomplete = true
			if st.res.incompleteReason == "" {
				st.res.incompleteReason = "model_turn_limit_reached"
			}
			break
		}
		turnOut := r.invokeStageModelTurn(ctx, r.buildWorkItemTurnInput(in, st, turn, modelCallSeq))
		if turnOut.result != nil {
			st.res.promptTokens += int64(turnOut.result.Usage.InputTokens)
			st.res.completionTokens += int64(turnOut.result.Usage.OutputTokens)
		}
		if turnOut.err != nil {
			if errors.Is(turnOut.err, provider.ErrRepetitionLoopAborted) {
				if !in.disableRepetitionRetry && st.repetitionRetries < 1 && turn+1 < in.rb.MaxModelTurns && st.batchCalls < in.rb.MaxModelCalls && time.Now().Before(in.deadline) {
					st.repetitionRetries++
					continue
				}
				st.res.err = &domain.Error{Code: 2011, Name: "AI_PROVIDER_FAILED"}
				return st.res
			}
			st.res.err = turnOut.err
			return st.res
		}
		if turnOut.retry == modelTurnRetryLocale {
			st.localePending = true
			st.schemaPending = false
			continue
		}
		if turnOut.retry == modelTurnRetrySchema {
			st.schemaPending = true
			st.localePending = false
			continue
		}
		st.res.lastResp = turnOut.result.Response
		st.res.lastResult = turnOut.result
		st.localePending = false
		st.schemaPending = false
		if len(turnOut.result.Response.ToolRequests) == 0 {
			break
		}
		if st.batch.shardKind == ruleShardExp {
			if !st.expNoToolsRetried && turn+1 < in.rb.MaxModelTurns && st.batchCalls < in.rb.MaxModelCalls && time.Now().Before(in.deadline) {
				st.expNoToolsRetried = true
				st.consecutiveNoOpToolTurns = 1
				continue
			}
			st.res.degradedExp = true
			break
		}
		stop, toolErr := applyWorkItemToolTurn(ctx, in, st, turnOut.result)
		if toolErr != nil {
			st.res.err = toolErr
			return st.res
		}
		if stop {
			break
		}
	}
	return finalizeWorkItemResult(st)
}
