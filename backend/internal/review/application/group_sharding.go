package application

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const (
	// groupShardTriggerCount triggers heterogeneous group sharding when a stage
	// contains more than 25 distinct SQL fingerprint groups.
	groupShardTriggerCount = 25

	// groupShardMaxGroups bounds each group shard to at most 20 groups.
	groupShardMaxGroups = 20

	// groupShardBaseTokenRatio caps a shard's rule-less base request tokens at
	// 55% of the provider context_window before applying recursive bisection.
	groupShardBaseTokenRatio = 0.55
)

type groupShard struct {
	startIdx int
	endIdx   int
	groups   []provider.AnonymizedGroup
}

type stageWorkItem struct {
	groups             []provider.AnonymizedGroup
	sanGroups          []provider.AnonymizedGroup
	initialEvidence    []provider.NormalizedEvidenceRef
	initialSANEvidence []provider.NormalizedEvidenceRef
	hasScopedEvidence  bool
	batch              ruleBatch
}

func shouldShardGroups(groups []provider.AnonymizedGroup, contextWindow, baseTokens int) bool {
	if len(groups) <= 1 {
		return false
	}
	if len(groups) > groupShardTriggerCount {
		return true
	}
	if contextWindow > 0 {
		limit := max(1, int(math.Floor(float64(contextWindow)*groupShardBaseTokenRatio)))
		if baseTokens > limit {
			return true
		}
	}
	return false
}

func planGroupShards(
	ctx context.Context,
	groups []provider.AnonymizedGroup,
	contextWindow int,
	estimateBaseTokens func(ctx context.Context, startIdx, endIdx int, shardGroups []provider.AnonymizedGroup) (int, error),
) ([]groupShard, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	maxBaseTokens := 0
	if contextWindow > 0 && estimateBaseTokens != nil {
		maxBaseTokens = max(1, int(math.Floor(float64(contextWindow)*groupShardBaseTokenRatio)))
	}

	shards := make([]groupShard, 0, (len(groups)+groupShardMaxGroups-1)/groupShardMaxGroups)
	var appendFitting func(startIdx, endIdx int) error
	appendFitting = func(startIdx, endIdx int) error {
		sub := groups[startIdx:endIdx]
		if len(sub) > 1 && maxBaseTokens > 0 {
			toks, err := estimateBaseTokens(ctx, startIdx, endIdx, sub)
			if err != nil {
				return err
			}
			if toks > maxBaseTokens {
				mid := startIdx + len(sub)/2
				if err := appendFitting(startIdx, mid); err != nil {
					return err
				}
				return appendFitting(mid, endIdx)
			}
		}
		shards = append(shards, groupShard{
			startIdx: startIdx,
			endIdx:   endIdx,
			groups:   sub,
		})
		return nil
	}

	for i := 0; i < len(groups); i += groupShardMaxGroups {
		end := min(i+groupShardMaxGroups, len(groups))
		if err := appendFitting(i, end); err != nil {
			return nil, err
		}
	}
	return shards, nil
}

func shardGroupIDSet(groups []provider.AnonymizedGroup) map[string]bool {
	ids := make(map[string]bool, len(groups))
	for _, g := range groups {
		if gid := g.GroupID; gid != "" {
			ids[gid] = true
		}
	}
	return ids
}

func shardScopedTableKeys(
	groups []provider.AnonymizedGroup,
	policyObjects []provider.AnonymizedObjectReference,
	scope metadataScope,
) map[[2]string]bool {
	keys := make(map[[2]string]bool)
	addObj := func(obj provider.AnonymizedObjectReference) {
		var schemaTok, tableTok string
		switch obj.Kind {
		case "table", "view":
			schemaTok, tableTok = obj.SchemaToken, obj.Token
		case "column", "index":
			schemaTok, tableTok = obj.SchemaToken, obj.ParentToken
		}
		if schemaTok == "" || tableTok == "" {
			return
		}
		if scope.objects[schemaTok][tableTok] {
			keys[[2]string{schemaTok, tableTok}] = true
		}
	}
	for _, g := range groups {
		for _, obj := range g.Objects {
			addObj(obj)
		}
	}
	for _, obj := range policyObjects {
		addObj(obj)
	}
	return keys
}

func mergeStageBatchResults(runID string, out *stageOutcome, batchResults []ruleBatchResult) (*provider.Response, *provider.Result) {
	allBatchFindings := make([][]provider.Finding, 0, len(batchResults))
	anyPartial := false
	anyOpenTools := false
	anyNilResp := false
	var lastResult *provider.Result

	for _, br := range batchResults {
		if br.lastResult != nil {
			lastResult = br.lastResult
		}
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
			anyPartial = true
		}
		if br.incompleteReason != "" {
			setIncompleteReason(out, br.incompleteReason)
		}
		if br.lastResp == nil {
			anyNilResp = true
			out.evidenceIncomplete = true
			out.hardEvidenceIncomplete = true
			continue
		}
		if len(br.lastResp.ToolRequests) > 0 {
			anyOpenTools = true
			out.evidenceIncomplete = true
			out.hardEvidenceIncomplete = true
		}
		allBatchFindings = append(allBatchFindings, br.lastResp.Findings)
	}

	var lastResp *provider.Response
	if len(allBatchFindings) > 0 || !anyNilResp {
		mergedOutcome := "complete"
		if anyNilResp || anyPartial || anyOpenTools || out.evidenceIncomplete {
			mergedOutcome = "partial"
		}
		var openTools []provider.ToolRequest
		if anyOpenTools {
			openTools = []provider.ToolRequest{{ToolName: "unresolved_batch_tool_request"}}
		}
		summaryText := ""
		if !anyNilResp {
			summaryText = mergeBatchSummaries(batchResults)
		}
		lastResp = &provider.Response{
			SchemaVersion: 1,
			ReviewRunID:   runID,
			Outcome:       mergedOutcome,
			Summary:       summaryText,
			Findings:      mergeBatchFindings(allBatchFindings),
			ToolRequests:  openTools,
		}
		out.outcome = mergedOutcome
	}
	return lastResp, lastResult
}

type stagePlanningInput struct {
	singleBatchStageInput
	objectScope         metadataScope
	contextComplete     bool
	incompleteReason    string
	out                 *stageOutcome
	mandatorySeverities map[string]string
	advisoryCaps        map[string]string
}

type stagePlanningResult struct {
	runSingleBatch      bool
	precompiled         compiledPolicy
	hasPrecompiled      bool
	objectScope         metadataScope
	policyObjects       []provider.AnonymizedObjectReference
	prehydratedStore    *stageEvidenceStore
	evidenceRefs        []provider.NormalizedEvidenceRef
	sanEvidenceRefs     []provider.NormalizedEvidenceRef
	cachedSANGroups     []provider.AnonymizedGroup
	explainRowsByGroup  map[string]int64
	failedExplainGroups map[string]bool
	groupShardCount     int
	ruleBatchCount      int
	workItemCount       int
	shardingTelemetry   *RuleShardingTelemetry
	lastResp            *provider.Response
	lastResult          *provider.Result
}

type stagePreplanState struct {
	budgetEp               provider.Endpoint
	hasContextWindow       bool
	hasPolicies            bool
	isSANChain             bool
	isSANPrimary           bool
	needGroupCheck         bool
	shardingCfg            provider.RuleShardingConfig
	useExclusiveSharding   bool
	disableRepetitionRetry bool
	precompiled            compiledPolicy
	stageCatalog           database.PolicyCatalog
	hasPrecompiled         bool
	objectScope            metadataScope
	policyObjects          []provider.AnonymizedObjectReference
	prehydratedStore       *stageEvidenceStore
	evidenceRefs           []provider.NormalizedEvidenceRef
	sanEvidenceRefs        []provider.NormalizedEvidenceRef
	cachedSANGroups        []provider.AnonymizedGroup
}

func logAndWrapRuleBudgetError(runID string, stagePos int32, plan ruleBudgetPlan, err error) error {
	if errors.Is(err, ErrRuleExceedsContextWindow) {
		zap.L().Error("rule_exceeds_context_window",
			zap.String("review_run_id", runID),
			zap.Int64("stage_position", int64(stagePos)),
			zap.Int("context_window", plan.contextWindow),
			zap.Int("base_tokens", plan.baseTokens),
			zap.Int("output_reserve", plan.outputReserve),
			zap.String("error", err.Error()))
		return err
	}
	return domain.ErrCoverageIncomplete
}

func logPolicyCompileFailure(runID string, stagePos int32, skillsCount, knowledgeCount int, err error) error {
	zap.L().Error("policy_compile_failed",
		zap.String("review_run_id", runID),
		zap.Int64("stage_position", int64(stagePos)),
		zap.Int("skills", skillsCount),
		zap.Int("knowledge_entries", knowledgeCount),
		zap.String("reason", failureNameOf(err)),
		zap.String("error", err.Error()))
	return coverageFailureOf(err)
}

func advanceNoOpToolTurnCount(prevCount int, addedNewEvidence, incompleteChanged bool) (int, bool) {
	if addedNewEvidence || incompleteChanged {
		return 0, false
	}
	next := prevCount + 1
	return next, next >= 3
}

func newBaseStagePromptRequest(
	db *gorm.DB,
	run *persistence.ReviewRunModel,
	target frozenDatasourceTarget,
	targetContext string,
	groups []provider.AnonymizedGroup,
	policyObjects []provider.AnonymizedObjectReference,
	runMapper *privacy.RunMapper,
	stageLegend []agent.TokenLegendEntry,
	outputLocale string,
	evidenceIncomplete bool,
	cachedSANGroups *[]provider.AnonymizedGroup,
) stagePromptRequest {
	return stagePromptRequest{
		db:                 db,
		runID:              run.ID,
		ruleConfigHash:     []byte(run.RuleConfigHash),
		target:             target,
		targetContext:      targetContext,
		groups:             groups,
		policyObjects:      policyObjects,
		runMapper:          runMapper,
		stageLegend:        stageLegend,
		outputLocale:       outputLocale,
		evidenceIncomplete: evidenceIncomplete,
		cachedSANGroups:    cachedSANGroups,
	}
}

func (r *AgentRunner) buildStageBudgetRequestFactory(
	in stagePlanningInput,
	policyObjects []provider.AnonymizedObjectReference,
	budgetEp provider.Endpoint,
) func(
	reqGroups []provider.AnonymizedGroup,
	reqSANGroups *[]provider.AnonymizedGroup,
	ev, sanEv []provider.NormalizedEvidenceRef,
) ruleBatchRequestBuilder {
	return func(
		reqGroups []provider.AnonymizedGroup,
		reqSANGroups *[]provider.AnonymizedGroup,
		ev, sanEv []provider.NormalizedEvidenceRef,
	) ruleBatchRequestBuilder {
		return func(reqCtx context.Context, rawSk, compSk []agent.SkillInjection, rawKb, compKb []*knowledge.Entry) (provider.Request, error) {
			req := newBaseStagePromptRequest(
				in.db, in.run, in.target, in.targetContext, reqGroups, policyObjects,
				in.runMapper, in.stageLegend, in.outputLocale, in.out.evidenceIncomplete, reqSANGroups,
			)
			req.rawSkills = rawSk
			req.compiledSkills = compSk
			req.rawKnowledge = rawKb
			req.compiledKnowledge = compKb
			req.evidence = ev
			req.sanEvidence = sanEv
			return r.buildStageEndpointRequest(reqCtx, req, budgetEp)
		}
	}
}

func (r *AgentRunner) runAndMergeStageWorkItems(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
	store *stageEvidenceStore,
	workItems []stageWorkItem,
) ([]provider.NormalizedEvidenceRef, *provider.Response, *provider.Result, *RuleShardingTelemetry, error) {
	wallStart := time.Now()
	maxConc := 0
	if pre.useExclusiveSharding {
		maxConc = pre.shardingCfg.MaxShardConcurrency
	}
	batchResults, batchErr := r.executeStageWorkItems(ctx, stageBatchExecInput{
		db: in.db, run: in.run, snap: in.snap, chain: in.chain, target: in.target,
		targetContext: in.targetContext, groups: in.groups, sanGroups: pre.cachedSANGroups,
		policyObjects: pre.policyObjects, stageCatalog: pre.stageCatalog, objectScope: pre.objectScope,
		stageLegend: in.stageLegend, budgetSettings: in.budgetSettings, runMapper: in.runMapper,
		binding: in.binding, outputLocale: in.outputLocale, rb: in.rb, deadline: in.deadline,
		store: store, baseIncomplete: in.out.evidenceIncomplete, maxConcurrency: maxConc,
		disableRepetitionRetry: pre.disableRepetitionRetry,
	}, workItems)
	if batchErr != nil {
		return nil, nil, nil, nil, batchErr
	}
	wallClockMS := time.Since(wallStart).Milliseconds()
	evDrafts, storeCalls, storeRefs, storeIncomplete, storeReason := store.finalSnapshot()
	in.out.evidence = append(in.out.evidence, evDrafts...)
	in.out.toolCalls = append(in.out.toolCalls, storeCalls...)
	if storeIncomplete {
		in.out.evidenceIncomplete = true
		if store.hasHardIncomplete() {
			in.out.hardEvidenceIncomplete = true
		}
		if store.hasToolExecHardIncomplete() {
			in.out.toolExecHardIncomplete = true
		}
		if in.out.incompleteReason == "" && storeReason != "" {
			in.out.incompleteReason = storeReason
		}
	}
	if pre.useExclusiveSharding {
		validEv := make(map[string]bool, len(storeRefs))
		for _, ref := range storeRefs {
			validEv[ref.EvidenceID] = true
		}
		lastResp, lastResult, tel := mergeExclusiveShardedResults(
			in.run.ID, in.outputLocale, pre.shardingCfg.ShardingStrategy, in.out, workItems, batchResults, validEv,
			in.stageSkills, in.mandatorySeverities, in.advisoryCaps, wallClockMS,
		)
		tel.ShardingMinTotalRules = pre.shardingCfg.MinTotalRules
		tel.StrippedBuiltinCount = in.strippedBuiltinCount
		return storeRefs, lastResp, lastResult, &tel, nil
	}
	lastResp, lastResult := mergeStageBatchResults(in.run.ID, in.out, batchResults)
	return storeRefs, lastResp, lastResult, nil, nil
}

func checkStagePreplanSchemaGuard(
	in stagePlanningInput,
	needGroupCheck, isSANPrimary, hasContextWindow, hasPolicies bool,
) error {
	if in.contextComplete {
		return nil
	}
	isBlocking := isBlockingSchemaFailureReason(in.incompleteReason)
	if in.incompleteReason == "datasource_database_required" || (isBlocking && (in.binding == nil || !in.binding.defensible)) {
		return &domain.Error{Code: domain.CodeReviewCoverageIncomp, Name: in.incompleteReason}
	}
	if isBlocking && (needGroupCheck || isSANPrimary || (hasContextWindow && hasPolicies)) {
		return &domain.Error{Code: domain.CodeReviewCoverageIncomp, Name: in.incompleteReason}
	}
	return nil
}

func (in stagePlanningInput) activeLLMSkills() []agent.SkillInjection {
	if in.llmSkills != nil || in.strippedBuiltinCount > 0 {
		return in.llmSkills
	}
	return in.stageSkills
}

func (r *AgentRunner) prepareStagePolicyAndPrehydrate(
	ctx context.Context,
	in stagePlanningInput,
) (stagePreplanState, error) {
	budgetEp, hasContextWindow := selectBudgetEndpoint(in.chain)
	activeSkills := in.activeLLMSkills()
	hasPolicies := len(activeSkills) > 0 || len(in.stageKnowledge) > 0
	isSANChain := chainHasSAN(in.chain)
	isSANPrimary := primaryEndpointIsSAN(in.chain)
	shardingCfg := primaryRuleShardingConfig(in.chain)
	useExclusiveSharding := shouldTriggerExclusiveRuleSharding(shardingCfg, len(activeSkills), len(in.stageKnowledge))
	needGroupCheck := len(in.groups) > groupShardTriggerCount || (hasContextWindow && len(in.groups) > 1)
	if err := checkStagePreplanSchemaGuard(in, needGroupCheck, isSANPrimary, hasContextWindow, hasPolicies); err != nil {
		return stagePreplanState{}, err
	}

	st := stagePreplanState{
		budgetEp: budgetEp, hasContextWindow: hasContextWindow, hasPolicies: hasPolicies,
		isSANChain: isSANChain, isSANPrimary: isSANPrimary, needGroupCheck: needGroupCheck,
		shardingCfg: shardingCfg, useExclusiveSharding: useExclusiveSharding, objectScope: in.objectScope,
		evidenceRefs: []provider.NormalizedEvidenceRef{}, sanEvidenceRefs: []provider.NormalizedEvidenceRef{},
	}

	if hasPolicies && (hasContextWindow || needGroupCheck || isSANPrimary || useExclusiveSharding) {
		precompiled, stageCatalog, compileErr := r.compileStagePolicyWithCatalog(
			ctx, in.snap, in.target, in.run.ID, activeSkills, in.stageKnowledge,
			in.runMapper, in.binding, in.objectScope,
		)
		if compileErr != nil {
			return stagePreplanState{}, logPolicyCompileFailure(in.run.ID, in.snap.StagePosition, len(activeSkills), len(in.stageKnowledge), compileErr)
		}
		st.precompiled = precompiled
		st.stageCatalog = stageCatalog
		st.hasPrecompiled = true
		st.objectScope = precompiled.scope
		st.policyObjects = precompiled.objects
	} else {
		st.precompiled = compiledPolicy{scope: in.objectScope}
	}

	if !st.hasPrecompiled && in.contextComplete && in.binding != nil && in.binding.defensible && in.binding.hasSQLDerivedSchemas {
		if verifyErr := r.verifySQLDerivedSchemas(ctx, in.snap, in.target, in.run.ID, in.binding); verifyErr != nil {
			return stagePreplanState{}, coverageFailureOf(verifyErr)
		}
	}

	if isSANPrimary {
		st.prehydratedStore = newStageEvidenceStore(r, in.run.ID, in.snap, in.target, in.binding, in.runMapper, st.objectScope, in.rb)
		st.prehydratedStore.requireRowEstimate = stageRequiresTableRowEstimate(in.stageSkills, in.stageKnowledge)
		st.prehydratedStore.requireExplain = stageRequiresExplain(in.stageSkills, in.stageKnowledge)
		st.prehydratedStore.prehydrateExplainGroups = in.groups
		if preErr := st.prehydratedStore.prehydrate(ctx, in.deadline); preErr != nil {
			return stagePreplanState{}, preErr
		}
		st.evidenceRefs, st.sanEvidenceRefs = st.prehydratedStore.initialEvidenceSnapshot()
		if hasContextWindow || needGroupCheck || useExclusiveSharding {
			if _, gerr := prepareSANGroups(ctx, in.db, r.svc.Crypter, in.run.ID, in.target.Engine+"/"+in.target.CompatibilityMode, in.groups, in.runMapper, &st.cachedSANGroups); gerr != nil {
				return stagePreplanState{}, domain.ErrCoverageIncomplete
			}
		}
	}
	return st, nil
}

func (r *AgentRunner) appendPlannedShardWorkItems(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
	store *stageEvidenceStore,
	buildForGroupAndBudget func([]provider.AnonymizedGroup, *[]provider.AnonymizedGroup, []provider.NormalizedEvidenceRef, []provider.NormalizedEvidenceRef) ruleBatchRequestBuilder,
	sh groupShard,
	workItems *[]stageWorkItem,
) (shardCount int, maxBatchesPerShard int, err error) {
	shEv, shSANEv := store.evidenceSnapshotForShard(shardScopedTableKeys(sh.groups, pre.policyObjects, pre.objectScope), shardGroupIDSet(sh.groups))
	var shSAN []provider.AnonymizedGroup
	var shSANPtr *[]provider.AnonymizedGroup
	if pre.isSANChain && len(pre.cachedSANGroups) >= sh.endIdx {
		shSAN = pre.cachedSANGroups[sh.startIdx:sh.endIdx]
		shSANPtr = &shSAN
	}
	activeSkills := in.activeLLMSkills()
	if !pre.useExclusiveSharding && (!pre.hasContextWindow || !pre.hasPolicies) {
		*workItems = append(*workItems, stageWorkItem{
			groups:             sh.groups,
			sanGroups:          shSAN,
			initialEvidence:    shEv,
			initialSANEvidence: shSANEv,
			hasScopedEvidence:  true,
			batch: ruleBatch{
				rawSkills:         activeSkills,
				compiledSkills:    pre.precompiled.skills,
				rawKnowledge:      in.stageKnowledge,
				compiledKnowledge: pre.precompiled.knowledge,
			},
		})
		return 1, 1, nil
	}

	batches, plan, planErr := planStageRuleBatches(
		ctx, pre,
		activeSkills, pre.precompiled.skills,
		in.stageKnowledge, pre.precompiled.knowledge,
		buildForGroupAndBudget(sh.groups, shSANPtr, shEv, shSANEv),
	)
	if planErr != nil {
		if errors.Is(planErr, ErrRuleExceedsContextWindow) && len(sh.groups) > 1 {
			mid := sh.startIdx + len(sh.groups)/2
			leftShards, leftMax, lerr := r.appendPlannedShardWorkItems(ctx, in, pre, store, buildForGroupAndBudget, groupShard{
				startIdx: sh.startIdx, endIdx: mid, groups: in.groups[sh.startIdx:mid],
			}, workItems)
			if lerr != nil {
				return 0, 0, lerr
			}
			rightShards, rightMax, rerr := r.appendPlannedShardWorkItems(ctx, in, pre, store, buildForGroupAndBudget, groupShard{
				startIdx: mid, endIdx: sh.endIdx, groups: in.groups[mid:sh.endIdx],
			}, workItems)
			if rerr != nil {
				return 0, 0, rerr
			}
			return leftShards + rightShards, max(leftMax, rightMax), nil
		}
		return 0, 0, logAndWrapRuleBudgetError(in.run.ID, in.snap.StagePosition, plan, planErr)
	}

	for _, b := range batches {
		*workItems = append(*workItems, stageWorkItem{
			groups:             sh.groups,
			sanGroups:          shSAN,
			initialEvidence:    shEv,
			initialSANEvidence: shSANEv,
			hasScopedEvidence:  true,
			batch:              b,
		})
	}
	return 1, max(1, len(batches)), nil
}

func (r *AgentRunner) planAndExecuteGroupShards(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
	store *stageEvidenceStore,
) (stagePlanningResult, error) {
	if store == nil {
		store = newStageEvidenceStore(r, in.run.ID, in.snap, in.target, in.binding, in.runMapper, pre.objectScope, in.rb)
		store.requireRowEstimate = stageRequiresTableRowEstimate(in.stageSkills, in.stageKnowledge)
		if preErr := store.prehydrate(ctx, in.deadline); preErr != nil {
			return stagePlanningResult{}, preErr
		}
	}
	if pre.isSANChain && len(pre.cachedSANGroups) == 0 {
		if _, gerr := prepareSANGroups(ctx, in.db, r.svc.Crypter, in.run.ID, in.target.Engine+"/"+in.target.CompatibilityMode, in.groups, in.runMapper, &pre.cachedSANGroups); gerr != nil {
			return stagePlanningResult{}, domain.ErrCoverageIncomplete
		}
	}

	buildForGroupAndBudget := r.buildStageBudgetRequestFactory(in, pre.policyObjects, pre.budgetEp)
	cw := 0
	var estimateBaseFn func(context.Context, int, int, []provider.AnonymizedGroup) (int, error)
	if pre.hasContextWindow {
		cw = provider.ConfigPositiveInt(pre.budgetEp.Configuration, "context_window")
		estimateBaseFn = func(reqCtx context.Context, startIdx, endIdx int, shardGroups []provider.AnonymizedGroup) (int, error) {
			shEv, shSANEv := store.evidenceSnapshotForShard(shardScopedTableKeys(shardGroups, pre.policyObjects, pre.objectScope), shardGroupIDSet(shardGroups))
			var shSANPtr *[]provider.AnonymizedGroup
			if pre.isSANChain && len(pre.cachedSANGroups) >= endIdx {
				shSAN := pre.cachedSANGroups[startIdx:endIdx]
				shSANPtr = &shSAN
			}
			baseReq, berr := buildForGroupAndBudget(shardGroups, shSANPtr, shEv, shSANEv)(reqCtx, nil, nil, nil, nil)
			if berr != nil {
				return 0, berr
			}
			return computeRuleBudget(pre.budgetEp, baseReq).baseTokens, nil
		}
	}

	shards, shardErr := planGroupShards(ctx, in.groups, cw, estimateBaseFn)
	if shardErr != nil {
		return stagePlanningResult{}, domain.ErrCoverageIncomplete
	}

	workItems := make([]stageWorkItem, 0, len(shards))
	totalShards := 0
	maxRuleBatches := 1
	for _, sh := range shards {
		sc, mb, err := r.appendPlannedShardWorkItems(ctx, in, pre, store, buildForGroupAndBudget, sh, &workItems)
		if err != nil {
			return stagePlanningResult{}, err
		}
		totalShards += sc
		if mb > maxRuleBatches {
			maxRuleBatches = mb
		}
	}

	storeRefs, lastResp, lastResult, tel, execErr := r.runAndMergeStageWorkItems(ctx, in, pre, store, workItems)
	if execErr != nil {
		return stagePlanningResult{}, execErr
	}
	res := executedStagePlanningResult(pre, storeRefs, store.explainRowsSnapshot(), store.failedExplainGroupsSnapshot(), max(1, totalShards), maxRuleBatches, len(workItems), lastResp, lastResult)
	res.shardingTelemetry = tel
	return res, nil
}

func executedStagePlanningResult(
	pre *stagePreplanState,
	storeRefs []provider.NormalizedEvidenceRef,
	explainRowsByGroup map[string]int64,
	failedExplainGroups map[string]bool,
	groupShardCount, ruleBatchCount, workItemCount int,
	lastResp *provider.Response,
	lastResult *provider.Result,
) stagePlanningResult {
	return stagePlanningResult{
		runSingleBatch:      false,
		precompiled:         pre.precompiled,
		hasPrecompiled:      pre.hasPrecompiled,
		objectScope:         pre.objectScope,
		policyObjects:       pre.policyObjects,
		evidenceRefs:        storeRefs,
		sanEvidenceRefs:     pre.sanEvidenceRefs,
		cachedSANGroups:     pre.cachedSANGroups,
		explainRowsByGroup:  explainRowsByGroup,
		failedExplainGroups: failedExplainGroups,
		groupShardCount:     groupShardCount,
		ruleBatchCount:      ruleBatchCount,
		workItemCount:       workItemCount,
		lastResp:            lastResp,
		lastResult:          lastResult,
	}
}

func singleBatchPlanningResult(pre *stagePreplanState) stagePlanningResult {
	var explainRows map[string]int64
	var failedExplain map[string]bool
	if pre.prehydratedStore != nil {
		explainRows = pre.prehydratedStore.explainRowsSnapshot()
		failedExplain = pre.prehydratedStore.failedExplainGroupsSnapshot()
	}
	res := executedStagePlanningResult(pre, pre.evidenceRefs, explainRows, failedExplain, 1, 1, 1, nil, nil)
	res.runSingleBatch = true
	res.prehydratedStore = pre.prehydratedStore
	return res
}

func (r *AgentRunner) planAndExecuteMultiRuleBatches(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
) (stagePlanningResult, error) {
	activeSkills := in.activeLLMSkills()
	buildForGroupAndBudget := r.buildStageBudgetRequestFactory(in, pre.policyObjects, pre.budgetEp)
	initialBatches, plan, planErr := planStageRuleBatches(
		ctx, pre,
		activeSkills, pre.precompiled.skills,
		in.stageKnowledge, pre.precompiled.knowledge,
		buildForGroupAndBudget(in.groups, &pre.cachedSANGroups, pre.evidenceRefs, pre.sanEvidenceRefs),
	)
	if planErr != nil {
		if errors.Is(planErr, ErrRuleExceedsContextWindow) && len(in.groups) > 1 {
			return r.planAndExecuteGroupShards(ctx, in, pre, pre.prehydratedStore)
		}
		return stagePlanningResult{}, logAndWrapRuleBudgetError(in.run.ID, in.snap.StagePosition, plan, planErr)
	}
	if !pre.useExclusiveSharding && len(initialBatches) <= 1 {
		return singleBatchPlanningResult(pre), nil
	}

	store := pre.prehydratedStore
	batches := initialBatches
	if store == nil {
		store = newStageEvidenceStore(r, in.run.ID, in.snap, in.target, in.binding, in.runMapper, pre.objectScope, in.rb)
		store.requireRowEstimate = stageRequiresTableRowEstimate(in.stageSkills, in.stageKnowledge)
		if preErr := store.prehydrate(ctx, in.deadline); preErr != nil {
			return stagePlanningResult{}, preErr
		}
		preEv, preSANEv := store.initialEvidenceSnapshot()
		var finalPlan ruleBudgetPlan
		var finalPlanErr error
		batches, finalPlan, finalPlanErr = planStageRuleBatches(
			ctx, pre,
			activeSkills, pre.precompiled.skills,
			in.stageKnowledge, pre.precompiled.knowledge,
			buildForGroupAndBudget(in.groups, &pre.cachedSANGroups, preEv, preSANEv),
		)
		if finalPlanErr != nil {
			if errors.Is(finalPlanErr, ErrRuleExceedsContextWindow) && len(in.groups) > 1 {
				return r.planAndExecuteGroupShards(ctx, in, pre, store)
			}
			return stagePlanningResult{}, logAndWrapRuleBudgetError(in.run.ID, in.snap.StagePosition, finalPlan, finalPlanErr)
		}
	}

	if pre.isSANChain && len(pre.cachedSANGroups) == 0 {
		if _, gerr := prepareSANGroups(ctx, in.db, r.svc.Crypter, in.run.ID, in.target.Engine+"/"+in.target.CompatibilityMode, in.groups, in.runMapper, &pre.cachedSANGroups); gerr != nil {
			return stagePlanningResult{}, domain.ErrCoverageIncomplete
		}
	}

	items := make([]stageWorkItem, len(batches))
	for i := range batches {
		items[i] = stageWorkItem{batch: batches[i]}
	}
	storeRefs, lastResp, lastResult, tel, execErr := r.runAndMergeStageWorkItems(ctx, in, pre, store, items)
	if execErr != nil {
		return stagePlanningResult{}, execErr
	}
	res := executedStagePlanningResult(pre, storeRefs, store.explainRowsSnapshot(), store.failedExplainGroupsSnapshot(), 1, len(batches), len(items), lastResp, lastResult)
	res.shardingTelemetry = tel
	return res, nil
}

func (r *AgentRunner) planAndExecuteStageBatches(
	ctx context.Context,
	in stagePlanningInput,
) (stagePlanningResult, error) {
	pre, err := r.prepareStagePolicyAndPrehydrate(ctx, in)
	if err != nil {
		return stagePlanningResult{}, err
	}
	return r.planAndExecuteStageBatchesWithPreplan(ctx, in, &pre)
}

func (r *AgentRunner) planAndExecuteStageBatchesWithPreplan(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
) (stagePlanningResult, error) {
	if !pre.useExclusiveSharding && !pre.hasContextWindow && !pre.needGroupCheck {
		return singleBatchPlanningResult(pre), nil
	}

	needGroupSharding := len(in.groups) > groupShardTriggerCount
	if !needGroupSharding && pre.hasContextWindow && len(in.groups) > 1 {
		buildForGroupAndBudget := r.buildStageBudgetRequestFactory(in, pre.policyObjects, pre.budgetEp)
		baseReq, baseErr := buildForGroupAndBudget(in.groups, &pre.cachedSANGroups, pre.evidenceRefs, pre.sanEvidenceRefs)(ctx, nil, nil, nil, nil)
		if baseErr != nil {
			return stagePlanningResult{}, domain.ErrCoverageIncomplete
		}
		basePlan := computeRuleBudget(pre.budgetEp, baseReq)
		needGroupSharding = shouldShardGroups(in.groups, basePlan.contextWindow, basePlan.baseTokens)
	}
	if needGroupSharding {
		return r.planAndExecuteGroupShards(ctx, in, pre, pre.prehydratedStore)
	}
	if !pre.useExclusiveSharding && (!pre.hasContextWindow || !pre.hasPolicies) {
		return singleBatchPlanningResult(pre), nil
	}
	return r.planAndExecuteMultiRuleBatches(ctx, in, pre)
}
