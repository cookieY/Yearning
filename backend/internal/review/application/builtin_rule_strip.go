// builtin_rule_strip.go implements deterministic AST-complete built-in rule stripping
// from LLM <rules> payloads and operation-scoped operational-context exemption protection.
package application

import (
	"context"
	"regexp"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"go.uber.org/zap"
)

var (
	reExemptionRenameVerb   = regexp.MustCompile(`(?i)\brename\b`)
	zhExemptionRenameMarker = "\u91cd\u547d\u540d" // rename
)

// exemptibleHighRiskBuiltinOps enumerates high-risk built-in rules that may be
// legitimately overridden by an attached operational-context exemption skill,
// paired with the SQL operations each rule governs.
var exemptibleHighRiskBuiltinOps = map[string]map[string]bool{
	"builtin.dml-require-where":                 {"update": true, "delete": true},
	"builtin.forbid-truncate":                   {"truncate": true},
	"builtin.ddl-forbid-drop-database":          {"drop": true},
	"builtin.ddl-forbid-drop-table":             {"drop": true},
	"builtin.ddl-forbid-drop-other":             {"drop": true},
	"builtin.ddl-forbid-across-db-rename":       {"rename": true, "alter": true},
	"builtin.ddl-forbid-column-position-change": {"alter": true},
	"builtin.ddl-forbid-column-type-change":     {"alter": true},
	"builtin.ddl-multi-alter":                   {"alter": true},
	"builtin.ddl-multi-ddl":                     {"create": true, "alter": true, "drop": true, "truncate": true, "rename": true},
}

// extractExemptionTargetOps extracts explicit SQL operations mentioned by an
// operational-context exemption skill. Unlike classifyRuleTextOps, cross-family
// verb lists (e.g. "RENAME, DROP, TRUNCATE, DELETE") retain their exact verb set
// rather than widening to all operations; only generic/verb-less exemptions return isAll=true.
func extractExemptionTargetOps(sk agent.SkillInjection) (map[string]bool, bool) {
	combined := strings.Join([]string{sk.Name, sk.KnowledgeText}, "\n")
	lower := strings.ToLower(combined)

	for _, re := range genericRulePatterns {
		if re.MatchString(combined) {
			return nil, true
		}
	}
	for _, marker := range genericRuleChineseMarkers {
		if strings.Contains(lower, marker) {
			return nil, true
		}
	}

	sanitized := reNonVerbCompound.ReplaceAllString(combined, " ")
	matched := make(map[string]bool, 4)
	for op, re := range statementBucketPatterns {
		if re.MatchString(sanitized) {
			matched[op] = true
		}
	}
	for op, markers := range statementBucketChineseMarkers {
		if matched[op] {
			continue
		}
		for _, marker := range markers {
			if strings.Contains(lower, marker) {
				matched[op] = true
				break
			}
		}
	}
	if reExemptionRenameVerb.MatchString(sanitized) || strings.Contains(lower, zhExemptionRenameMarker) {
		matched["rename"] = true
	}
	if len(matched) == 0 {
		return nil, true
	}
	return matched, false
}

// computeExemptionBypassedBuiltins returns the subset of high-risk built-in
// finding keys that must defer to the LLM (both skipping deterministic Go
// hard-blocking and remaining present in LLM <rules>) because at least one
// custom operational-context exemption skill in stageSkills governs overlapping
// SQL operations.
func computeExemptionBypassedBuiltins(stageSkills []agent.SkillInjection) map[string]bool {
	if len(stageSkills) == 0 {
		return nil
	}
	var (
		hasExemption bool
		bypassAll    bool
		exemptOps    = make(map[string]bool, 6)
	)
	for _, sk := range stageSkills {
		key := strings.TrimSpace(sk.FindingKey)
		if strings.HasPrefix(key, "builtin.") {
			continue
		}
		if !isExemptionOverrideSkill(sk) {
			continue
		}
		hasExemption = true
		ops, isAll := extractExemptionTargetOps(sk)
		if isAll {
			bypassAll = true
			break
		}
		for op := range ops {
			exemptOps[op] = true
		}
	}
	if !hasExemption {
		return nil
	}
	bypass := make(map[string]bool, len(exemptibleHighRiskBuiltinOps))
	for key, ruleOps := range exemptibleHighRiskBuiltinOps {
		if bypassAll || opSetsIntersect(ruleOps, exemptOps) {
			bypass[key] = true
		}
	}
	if len(bypass) == 0 {
		return nil
	}
	return bypass
}

type stripBatchProfile struct {
	allMetadataComplete   bool
	hasAlter              bool
	hasCreateIndex        bool
	hasDML                bool
	hasInsert             bool
	hasUpdateDelete       bool
	hasZeroColCreateTable bool
	createTableCount      int
	isPG                  bool
	groups                []provider.AnonymizedGroup
}

func buildStripBatchProfile(groups []provider.AnonymizedGroup, stageEngine string) stripBatchProfile {
	p := stripBatchProfile{
		allMetadataComplete: len(groups) > 0,
		isPG:                strings.EqualFold(strings.TrimSpace(stageEngine), "postgresql"),
		groups:              groups,
	}
	for _, g := range groups {
		if !g.MetadataContextComplete {
			p.allMetadataComplete = false
		}
		op := builtinGroupOp(g)
		switch op {
		case "alter":
			p.hasAlter = true
		case "insert":
			p.hasDML = true
			p.hasInsert = true
		case "update", "delete":
			p.hasDML = true
			p.hasUpdateDelete = true
		case "replace", "merge", "select":
			p.hasDML = true
		}
		isCreateIdx := isCreateIndexGroup(g)
		if isCreateIdx {
			p.hasCreateIndex = true
		}
		if op == "create" && !isCreateIdx && !statBool(g, "ddl_is_create_view") {
			p.createTableCount++
			if cols, ok := statIntOK(g, "ddl_column_count"); ok && cols == 0 {
				p.hasZeroColCreateTable = true
			}
		}
	}
	return p
}

func (p stripBatchProfile) allGroupsHaveIntStat(key string) bool {
	for _, g := range p.groups {
		if _, ok := statIntOK(g, key); !ok {
			return false
		}
	}
	return true
}

func (p stripBatchProfile) allInsertGroupsHaveIntStat(key string) bool {
	for _, g := range p.groups {
		if builtinGroupOp(g) != "insert" {
			continue
		}
		if _, ok := statIntOK(g, key); !ok {
			return false
		}
	}
	return true
}

func (p stripBatchProfile) allCreateTableGroupsHaveBoolStatWhenPK(key string) bool {
	for _, g := range p.groups {
		if builtinGroupOp(g) != "create" || isCreateIndexGroup(g) || statBool(g, "ddl_is_create_view") {
			continue
		}
		if !statBool(g, "ddl_has_primary_key") {
			continue
		}
		if _, ok := statBoolOK(g, key); !ok {
			return false
		}
	}
	return true
}

func (p stripBatchProfile) allCreateTableGroupsHaveStat(key string, isBool bool) bool {
	for _, g := range p.groups {
		if builtinGroupOp(g) != "create" || isCreateIndexGroup(g) || statBool(g, "ddl_is_create_view") {
			continue
		}
		if isBool {
			if _, ok := statBoolOK(g, key); !ok {
				return false
			}
		} else {
			if _, ok := statIntOK(g, key); !ok {
				return false
			}
		}
	}
	return true
}

func (p stripBatchProfile) allCreateGroupsHaveIntStat(key string) bool {
	for _, g := range p.groups {
		if builtinGroupOp(g) != "create" || statBool(g, "ddl_is_create_view") {
			continue
		}
		if _, ok := statIntOK(g, key); !ok {
			return false
		}
	}
	return true
}

func (p stripBatchProfile) noGroupHasUnknownStatus(statusKey string) bool {
	for _, g := range p.groups {
		if statString(g, statusKey) == "unknown" {
			return false
		}
	}
	return true
}

// canStripDeterministicBuiltin reports whether a built-in rule is 100% covered
// (both compliant and violation outcomes) by deterministic Go AST/statistics
// checks for this exact batch, following the three-tier safety matrix:
//   - Tier A (33 rules): pure AST/statistics complete (respecting stat-presence & alter guards)
//   - Tier B (12 rules): complete only on non-ALTER batches with complete metadata (and single-table PG comment guard)
//   - Tier C (5 rules): runtime metadata/EXPLAIN or partial AST coverage -> always retained for LLM
func canStripDeterministicBuiltin(key string, p stripBatchProfile, bypassKeys map[string]bool) bool {
	if !p.allMetadataComplete || bypassKeys[key] {
		return false
	}
	switch key {
	// Tier C (5 rules): always retain for LLM (fail-open).
	case "builtin.ddl-forbid-duplicate-index",
		"builtin.dml-require-indexed-where",
		"builtin.ddl-implicit-type-conversion",
		"builtin.max-affect-rows",
		"builtin.ddl-max-affect-rows":
		return false

	// Tier A - global & batch-level stats (3 rules).
	case "builtin.max-group-statement-count":
		return true
	case "builtin.max-in-value-count":
		return p.allGroupsHaveIntStat("in_value_count_max")
	case "builtin.max-statement-size":
		return p.allGroupsHaveIntStat("max_statement_bytes")

	// Tier A - pure DML syntax (8 rules; regex-only checks fail open when matching DML ops are present).
	case "builtin.dml-require-where",
		"builtin.dml-forbid-limit",
		"builtin.dml-forbid-order-by":
		return true
	case "builtin.dml-forbid-subselect":
		return !p.hasDML
	case "builtin.dml-insert-explicit-columns",
		"builtin.dml-insert-forbid-null":
		return !p.hasInsert
	case "builtin.dml-where-not-null-literal":
		return !p.hasUpdateDelete
	case "builtin.dml-insert-max-batch-rows":
		return p.allInsertGroupsHaveIntStat("values_row_count_max")

	// Tier A - pure DDL operation / multi-DDL checks (11 rules).
	case "builtin.forbid-truncate",
		"builtin.ddl-forbid-drop-database",
		"builtin.ddl-forbid-drop-table",
		"builtin.ddl-forbid-drop-other",
		"builtin.ddl-allow-create-view",
		"builtin.ddl-view-forbid-select-star",
		"builtin.ddl-forbid-column-position-change",
		"builtin.ddl-forbid-column-type-change",
		"builtin.ddl-multi-alter",
		"builtin.ddl-multi-ddl":
		return true
	case "builtin.ddl-forbid-across-db-rename":
		return !p.hasAlter

	// Tier A - CREATE TABLE / CREATE INDEX static structural checks (11 rules).
	case "builtin.ddl-allow-partition",
		"builtin.ddl-forbid-foreign-key",
		"builtin.ddl-require-primary-key",
		"builtin.ddl-pk-auto-increment",
		"builtin.ddl-autoincrement-init-one",
		"builtin.ddl-autoincrement-unsigned":
		return !p.hasAlter
	case "builtin.ddl-pk-integer":
		return !p.hasAlter && p.allCreateTableGroupsHaveBoolStatWhenPK("ddl_pk_is_integer")
	case "builtin.ddl-pk-named-id":
		return !p.hasAlter && p.allCreateTableGroupsHaveBoolStatWhenPK("ddl_pk_named_id")
	case "builtin.ddl-max-table-name-length":
		return !p.hasAlter && p.allCreateTableGroupsHaveStat("ddl_table_name_length", false)
	case "builtin.ddl-identifier-keyword":
		return !p.hasAlter && p.allCreateTableGroupsHaveStat("ddl_table_identifier_not_keyword", true)
	case "builtin.ddl-forbid-unnamed-index":
		return !p.hasAlter && p.allCreateGroupsHaveIntStat("ddl_index_unnamed_count")

	// Tier B (12 rules): complete only when no ALTER TABLE is present (and zero-col CREATE TABLE / PG single-table comment guards).
	case "builtin.ddl-column-default-check",
		"builtin.ddl-column-nullable-check",
		"builtin.ddl-float-double-decimal",
		"builtin.ddl-special-type",
		"builtin.ddl-max-char-length":
		return !p.hasAlter && !p.hasZeroColCreateTable
	case "builtin.ddl-max-index-key-parts",
		"builtin.ddl-index-name-prefix":
		return !p.hasAlter
	case "builtin.ddl-max-index-count":
		return !p.hasAlter && !p.hasCreateIndex
	case "builtin.ddl-require-table-comment":
		return !p.hasAlter && !(p.isPG && p.createTableCount > 1)
	case "builtin.ddl-require-column-comments":
		return !p.hasAlter && !p.hasZeroColCreateTable && !(p.isPG && p.createTableCount > 1)
	case "builtin.ddl-charset-allowlist":
		return !p.hasAlter && p.noGroupHasUnknownStatus("ddl_charset_status")
	case "builtin.ddl-collation-allowlist":
		return !p.hasAlter && p.noGroupHasUnknownStatus("ddl_collation_status")

	default:
		return false
	}
}

// partitionDeterministicStrippedSkills splits stageSkills into the subset that
// must be sent to the LLM (llmSkills) and the list of built-in finding keys
// safely stripped because Go AST/statistics guards provide 100% deterministic
// coverage for this batch. Original skill ordering is preserved.
func partitionDeterministicStrippedSkills(
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	stageEngine string,
) (llmSkills []agent.SkillInjection, strippedKeys []string) {
	if len(stageSkills) == 0 {
		return nil, nil
	}
	profile := buildStripBatchProfile(groups, stageEngine)
	if !profile.allMetadataComplete {
		out := make([]agent.SkillInjection, len(stageSkills))
		copy(out, stageSkills)
		return out, nil
	}
	bypassKeys := computeExemptionBypassedBuiltins(stageSkills)
	llmSkills = make([]agent.SkillInjection, 0, len(stageSkills))
	for _, sk := range stageSkills {
		key := strings.TrimSpace(sk.FindingKey)
		if canStripDeterministicBuiltin(key, profile, bypassKeys) {
			strippedKeys = append(strippedKeys, key)
			continue
		}
		llmSkills = append(llmSkills, sk)
	}
	return llmSkills, strippedKeys
}

// tryPreAIDeterministicPassShortCircuit short-circuits a stage as deterministically
// passed without calling the LLM only when deterministic built-in stripping removed
// at least one rule, zero LLM skills and zero advisory knowledge entries remain,
// evidence coverage is complete, and execution preconditions evaluate to ValidityValid.
func (r *AgentRunner) tryPreAIDeterministicPassShortCircuit(
	ctx context.Context,
	in stagePlanningInput,
	pre *stagePreplanState,
	preRes preAIDeterministicResult,
	schemaBindings map[int32]*stageSchemaBinding,
	validity stageValidityFunc,
) (bool, error) {
	if pre == nil || in.out == nil || validity == nil {
		return false, nil
	}
	if in.strippedBuiltinCount <= 0 || len(in.llmSkills) > 0 || len(in.stageKnowledge) > 0 {
		return false, nil
	}
	if stageHasBlockingFinding(preRes.findings) {
		return false, nil
	}
	if in.out.evidenceIncomplete || in.out.hardEvidenceIncomplete || in.out.toolExecHardIncomplete {
		return false, nil
	}
	var preHandoff *singleBatchPrehydrateHandoff
	if pre.prehydratedStore != nil {
		h := pre.prehydratedStore.singleBatchHandoff()
		if h.evidenceIncomplete || h.hardEvidenceIncomplete || h.toolExecHardIncomplete {
			return false, nil
		}
		preHandoff = &h
	}
	evRefs := make([]provider.NormalizedEvidenceRef, 0, len(pre.evidenceRefs)+len(preRes.addedEvidence))
	evRefs = append(evRefs, pre.evidenceRefs...)
	evRefs = append(evRefs, preRes.addedEvidence...)
	if !pre.objectScope.observed(evRefs) ||
		!metadataAdditionalFactsObserved(append(append([]provider.AnonymizedGroup{}, in.groups...), provider.AnonymizedGroup{Objects: pre.policyObjects}), evRefs) {
		return false, nil
	}
	var binding *stageSchemaBinding
	if schemaBindings != nil {
		binding = schemaBindings[in.snap.StagePosition]
	}
	validityRes, _, validityProof, err := validity(
		ctx, in.db, in.run, binding, in.runMapper, in.target.Engine, in.outputLocale, evRefs,
	)
	if err != nil {
		return false, err
	}
	if validityRes.Status != ValidityValid {
		return false, nil
	}

	out := in.out
	if preHandoff != nil {
		out.evidence = append(out.evidence, preHandoff.evidence...)
		out.toolCalls = append(out.toolCalls, preHandoff.toolCalls...)
	}
	out.evidence = append(out.evidence, preRes.backfillEvidence...)
	out.toolCalls = append(out.toolCalls, preRes.backfillToolCalls...)
	out.findings = append(out.findings, preRes.findings...)
	out.outcome = "complete"
	out.evidenceUnavailable = len(evRefs) == 0
	finalizeStageOutcomeConvergence(out)
	out.acceptedOutputLocale = in.outputLocale
	if len(out.findings) == 0 {
		out.acceptedSummary = deterministicGuardPassedSummary(in.outputLocale)
	} else {
		out.acceptedSummary = synthesizeShardedSummary(in.outputLocale, out.outcome, 0, len(out.findings), false)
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
		"llm_skills":             0,
		"stripped_builtin_count": in.strippedBuiltinCount,
		"rule_batches":           0,
		"group_shards":           0,
		"work_items":             0,
		"evidence_unavailable":   out.evidenceUnavailable,
		"evidence_incomplete":    out.evidenceIncomplete,
		"execution_validity":     validityProof,
		"ai_skipped":             true,
		"ai_skip_reason":         "deterministic_rules_only_passed",
	}
	attachRuleShardingSummary(out, in.run.ID, in.snap.StagePosition, nil)
	zap.L().Info("review_stage_deterministic_pass_short_circuit",
		zap.String("review_run_id", in.run.ID),
		zap.Int64("stage_position", int64(in.snap.StagePosition)),
		zap.Int("stripped_builtin_count", in.strippedBuiltinCount))
	return true, nil
}
