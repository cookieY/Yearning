// rule_batching_explain.go plans and executes speculative Phase-2 safe_explain prehydration for SAN.
package application

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

type prehydrateTableKey struct {
	schema string
	table  string
}

func minGroupOrdinal(g provider.AnonymizedGroup) int32 {
	var minOrd int32
	for _, rg := range g.StatementOrdinalRanges {
		if rg.Start > 0 && (minOrd == 0 || rg.Start < minOrd) {
			minOrd = rg.Start
		}
	}
	if minOrd > 0 {
		return minOrd
	}
	if g.StatementOrdinal > 0 {
		return g.StatementOrdinal
	}
	return 0
}

func representativeGroupOrdinal(g provider.AnonymizedGroup) int32 {
	if g.StatementOrdinal > 0 {
		return g.StatementOrdinal
	}
	return minGroupOrdinal(g)
}

func (st *stageEvidenceStore) buildPrehydrateExplainPlan() []prehydratePlanItem {
	if len(st.prehydrateExplainGroups) == 0 || st.mapper == nil || st.binding == nil {
		return nil
	}
	presentTables, tableEstRows, existingSigs := st.snapshotPrehydrateExplainMetadata()
	if len(presentTables) == 0 {
		return nil
	}
	earliestDDLByTable := st.earliestDDLOrdinalByTable()

	type explainCandidate struct {
		item       prehydratePlanItem
		isMutation bool
		maxEstRows int64
		order      int
	}
	seenGroups := map[string]bool{}
	candidates := make([]explainCandidate, 0, min(len(st.prehydrateExplainGroups), maxPrehydrateExplainGroups))
	for i, g := range st.prehydrateExplainGroups {
		gid := strings.TrimSpace(g.GroupID)
		if gid == "" || seenGroups[gid] || !st.scope.groups[gid] || st.scope.ddlGroups[gid] {
			continue
		}
		op := builtinGroupOp(g)
		if isDDLGroup(g, op) || (op != "update" && op != "delete" && op != "select") {
			continue
		}
		schemaTok, maxEstRows, ok := evaluatePrehydrateExplainGroup(g, presentTables, tableEstRows, earliestDDLByTable)
		if !ok {
			continue
		}
		tokenArgs, valid := st.validatePrehydrateExplainCandidate(schemaTok, gid, existingSigs)
		if !valid {
			continue
		}
		seenGroups[gid] = true
		candidates = append(candidates, explainCandidate{
			item:       prehydratePlanItem{toolName: tool.NameSafeExplain, tokenArgs: tokenArgs},
			isMutation: op == "update" || op == "delete",
			maxEstRows: maxEstRows,
			order:      i,
		})
	}
	if len(candidates) == 0 {
		return nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].isMutation != candidates[j].isMutation {
			return candidates[i].isMutation
		}
		if candidates[i].maxEstRows != candidates[j].maxEstRows {
			return candidates[i].maxEstRows > candidates[j].maxEstRows
		}
		return candidates[i].order < candidates[j].order
	})
	limit := min(len(candidates), maxPrehydrateExplainGroups)
	planned := make([]prehydratePlanItem, limit)
	for i := 0; i < limit; i++ {
		planned[i] = candidates[i].item
	}
	return planned
}

func (st *stageEvidenceStore) snapshotPrehydrateExplainMetadata() (map[prehydrateTableKey]bool, map[prehydrateTableKey]int64, map[string]bool) {
	presentTables := map[prehydrateTableKey]bool{}
	tableEstRows := map[prehydrateTableKey]int64{}
	existingSigs := map[string]bool{}
	st.mu.Lock()
	defer st.mu.Unlock()
	for sig := range st.bySig {
		existingSigs[sig] = true
	}
	for _, ref := range st.evidenceRefs {
		recordPrehydrateTableFact(ref, presentTables, tableEstRows)
	}
	return presentTables, tableEstRows, existingSigs
}

func recordPrehydrateTableFact(
	ref provider.NormalizedEvidenceRef,
	presentTables map[prehydrateTableKey]bool,
	tableEstRows map[prehydrateTableKey]int64,
) {
	if ref.Fact == nil {
		return
	}
	sc, _ := ref.Fact["schema"].(string)
	tb, _ := ref.Fact["table"].(string)
	sc, tb = strings.TrimSpace(sc), strings.TrimSpace(tb)
	if sc == "" || tb == "" {
		return
	}
	key := prehydrateTableKey{schema: sc, table: tb}
	ex, _ := ref.Fact["existence"].(string)
	switch ref.FactKind {
	case tool.NameSchemaMetadata:
		if ref.Fact["metadata_complete"] == true &&
			metadataFactCompleteWithOptions(ref.Fact, false) &&
			strings.EqualFold(ex, "present") &&
			metadataCollectionPresent(ref.Fact["columns"]) {
			presentTables[key] = true
		}
	case tool.NameTableStatistics:
		if ex != "" && !strings.EqualFold(ex, "present") {
			return
		}
		status, _ := ref.Fact["row_estimate_status"].(string)
		if strings.EqualFold(status, "unsupported") || strings.EqualFold(status, "unknown") {
			return
		}
		if rows, ok := extractEstimatedRowsFromFact(ref.Fact); ok {
			if prev, exists := tableEstRows[key]; !exists || rows > prev {
				tableEstRows[key] = rows
			}
		}
	}
}

func (st *stageEvidenceStore) earliestDDLOrdinalByTable() map[prehydrateTableKey]int32 {
	earliestDDLByTable := map[prehydrateTableKey]int32{}
	for _, g := range st.prehydrateExplainGroups {
		op := builtinGroupOp(g)
		if !isDDLGroup(g, op) && !st.scope.ddlGroups[g.GroupID] {
			continue
		}
		recordGroupDDLOrdinals(g, earliestDDLByTable)
	}
	return earliestDDLByTable
}

func recordGroupDDLOrdinals(g provider.AnonymizedGroup, earliest map[prehydrateTableKey]int32) {
	ddlOrd := minGroupOrdinal(g)
	for _, obj := range g.Objects {
		if (obj.Kind != "table" && obj.Kind != "view") || obj.Relation == "read" || obj.Relation == "reference" {
			continue
		}
		sc, tb := strings.TrimSpace(obj.SchemaToken), strings.TrimSpace(obj.Token)
		if sc == "" || tb == "" {
			continue
		}
		key := prehydrateTableKey{schema: sc, table: tb}
		if prev, exists := earliest[key]; !exists || (ddlOrd > 0 && (prev <= 0 || ddlOrd < prev)) {
			earliest[key] = ddlOrd
		}
	}
}

func evaluatePrehydrateExplainGroup(
	g provider.AnonymizedGroup,
	presentTables map[prehydrateTableKey]bool,
	tableEstRows map[prehydrateTableKey]int64,
	earliestDDLByTable map[prehydrateTableKey]int32,
) (string, int64, bool) {
	repOrd := representativeGroupOrdinal(g)
	var schemaTok string
	tableCount := 0
	var maxEstRows int64
	for _, obj := range g.Objects {
		if obj.Kind == "view" {
			return "", 0, false
		}
		if obj.Kind != "table" {
			continue
		}
		sc, tb := strings.TrimSpace(obj.SchemaToken), strings.TrimSpace(obj.Token)
		if sc == "" || tb == "" || (schemaTok != "" && schemaTok != sc) {
			return "", 0, false
		}
		schemaTok = sc
		tableCount++
		key := prehydrateTableKey{schema: sc, table: tb}
		if !presentTables[key] {
			return "", 0, false
		}
		if ddlOrd, mutated := earliestDDLByTable[key]; mutated && (ddlOrd <= 0 || repOrd <= 0 || ddlOrd < repOrd) {
			return "", 0, false
		}
		if rows := tableEstRows[key]; rows > maxEstRows {
			maxEstRows = rows
		}
	}
	if tableCount == 0 || schemaTok == "" {
		return "", 0, false
	}
	return schemaTok, maxEstRows, true
}

func (st *stageEvidenceStore) validatePrehydrateExplainCandidate(
	schemaTok, gid string,
	existingSigs map[string]bool,
) (map[string]any, bool) {
	tokenArgs := map[string]any{"schema": schemaTok, "group_id": gid}
	if !knownToolIdentifiers(tokenArgs, st.mapper) || !st.scope.allows(tokenArgs) {
		return nil, false
	}
	modelArgs := detokenizeToolArgs(tokenArgs, st.mapper)
	if _, bindingOK := resolveStageBindingToolArgs(st.binding, modelArgs); !bindingOK {
		return nil, false
	}
	if st.runner != nil && st.runner.registry != nil && st.runner.registry.ValidateArguments(tool.NameSafeExplain, tokenArgs) != nil {
		return nil, false
	}
	sig, serr := toolRequestSignature(provider.ToolRequest{ToolName: tool.NameSafeExplain, Arguments: tokenArgs})
	if serr != nil || existingSigs[sig] {
		return nil, false
	}
	return tokenArgs, true
}

func (st *stageEvidenceStore) runPrehydrateExplainItems(
	outerCtx, preCtx context.Context,
	factSrc tool.FactSource,
	planned []prehydratePlanItem,
) error {
	subBudget := st.explainSubBudget
	if subBudget <= 0 {
		subBudget = defaultPrehydrateExplainSubBudget
	}
	explainCtx, cancel := context.WithTimeout(preCtx, subBudget)
	defer cancel()
	for _, item := range planned {
		if preCtx.Err() != nil {
			return st.handlePrehydrateContextDone(outerCtx)
		}
		if explainCtx.Err() != nil {
			return nil
		}
		sig, serr := toolRequestSignature(provider.ToolRequest{ToolName: item.toolName, Arguments: item.tokenArgs})
		if serr != nil {
			continue
		}
		storedID := storedToolCallID(st.runID, st.snap.ID, "prehydrate:"+sig, sig)
		err := st.executePrehydrateExplainAgainstSource(preCtx, explainCtx, factSrc, item.tokenArgs, sig, storedID)
		if errors.Is(err, errPrehydrateExplainSubBudget) {
			return nil
		}
		if preCtx.Err() != nil {
			return st.handlePrehydrateContextDone(outerCtx)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (st *stageEvidenceStore) executePrehydrateExplainAgainstSource(
	preCtx, explainCtx context.Context,
	factSrc tool.FactSource,
	tokenArgs map[string]any,
	sig string,
	storedID string,
) error {
	modelArgs := detokenizeToolArgs(tokenArgs, st.mapper)
	resolved, bindingOK := resolveStageBindingToolArgs(st.binding, modelArgs)
	if !knownToolIdentifiers(tokenArgs, st.mapper) || !st.scope.allows(tokenArgs) || !bindingOK {
		return nil
	}
	execOut, execErr := st.runner.executeValidatedToolCall(
		explainCtx, factSrc, storedID, tool.NameSafeExplain, resolved, tokenArgs, modelArgs, st.mapper, st.binding,
	)
	if execErr != nil {
		if preCtx.Err() != nil {
			return context.DeadlineExceeded
		}
		return execErr
	}
	if preCtx.Err() != nil {
		return context.DeadlineExceeded
	}
	if !execOut.res.Success && explainCtx.Err() != nil {
		// Sub-budget cancelled an in-flight speculative EXPLAIN; leave cache and
		// stage flags clean so the model or backfill can retry with normal timeout.
		return errPrehydrateExplainSubBudget
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if !execOut.res.Success {
		groupID, _ := tokenArgs["group_id"].(string)
		if groupID != "" {
			st.failedExplainGroups[groupID] = true
		}
		tc := persistence.ReviewToolCallModel{
			ID: execOut.res.ToolCallID, ReviewRunID: st.runID, StageReviewID: &st.snap.ID,
			ToolKind: string(execOut.res.ToolKind), ToolName: execOut.res.ToolName,
			Success: false, ErrorCode: execOut.res.ErrorCode,
			StartedAt: execOut.res.StartedAt, FinishedAt: execOut.res.FinishedAt,
		}
		if st.requireExplain {
			if !st.seenStoredCalls[storedID] {
				st.seenStoredCalls[storedID] = true
				st.toolCalls = append(st.toolCalls, tc)
			}
			st.evidenceIncomplete = true
			st.toolExecHardIncomplete = true
			if st.incompleteReason == "" {
				st.incompleteReason = "tool_execution_failed"
			}
			st.bySig[sig] = cachedEvidenceEntry{success: false, toolExecFailure: true}
		} else {
			tcCopy := tc
			st.bySig[sig] = cachedEvidenceEntry{
				success:          false,
				toolExecFailure:  true,
				deferredToolCall: &tcCopy,
			}
		}
		return nil
	}
	st.recordSuccessfulToolOutcomeLocked(execOut, tokenArgs, sig, storedID, false)
	return nil
}
