package application

import (
	"regexp"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type builtinMatchCtx struct {
	engine                string
	op                    string
	isDDL                 bool
	totalAlter            int64
	totalDDL              int64
	hasPGTableComment     bool
	pgColCommentCount     int64
	whereImplicitTypeConv bool
	dmlUnindexedWhere     indexCheckResult
	ddlDuplicateIndex     indexCheckResult
	ddlTableEstRows       int64
	explainEstRows        int64
}

var (
	rePGTableCommentStmt  = regexp.MustCompile(`(?is)^comment\s+on\s+table\b`)
	rePGColumnCommentStmt = regexp.MustCompile(`(?is)^comment\s+on\s+column\b`)
	rePGSerialType        = regexp.MustCompile(`(?i)\b(smallserial|serial|bigserial)\b`)
	rePGIdentityCol       = regexp.MustCompile(`(?i)\b(?:generated\s+(?:always|by\s+default)\s+as\s+)?identity\b`)
	rePGAnonIdentity      = regexp.MustCompile(`(?i)\bident_\d+\s+(?:ident_\d+|by\s+default)\s+as\s+ident_\d+\b`)
	reNotNullOrAnon       = regexp.MustCompile(`(?i)\bnot\s+:?null\b`)
	reMySQLNoDefaultType  = regexp.MustCompile(`(?i)\b(tinytext|mediumtext|longtext|text|tinyblob|mediumblob|longblob|blob|json|geometry|point)\b`)
	rePGSpecialColType    = regexp.MustCompile("(?i)\\b[a-z_\"`][a-z0-9_\"`]*\\s+(bytea|xml|jsonb|json|enum|geometry|point)\\b(?:\\s*[(,)\\s]|$)")
)

func buildBuiltinGroupContextsWithExplain(
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
	explicitExplain map[string]int64,
) []builtinMatchCtx {
	engine := strings.ToLower(strings.TrimSpace(stageEngine))
	colTypes := buildWhereColumnTypeIndex(evidence)
	idxMeta := buildIndexMetadataIndex(evidence)
	bySchemaTable, byTable := buildTableEstimatedRowsIndex(evidence)
	var totalAlter, totalDDL, pgColComments int64
	hasPGTableComment := false

	ctxs := make([]builtinMatchCtx, len(groups))
	for i, g := range groups {
		op := builtinGroupOp(g)
		sql := g.RepresentativeAnonymizedSQL
		isPGComment := op == "comment" || rePGTableCommentStmt.MatchString(sql) || rePGColumnCommentStmt.MatchString(sql)
		if rePGTableCommentStmt.MatchString(sql) {
			hasPGTableComment = true
		}
		if rePGColumnCommentStmt.MatchString(sql) {
			pgColComments += g.StatementCount
		}
		isDDL := !isPGComment && isDDLGroup(g, op)
		whereViol, _ := analyzeWhereImplicitTypeConversion(g, colTypes, engine)
		ctxs[i] = builtinMatchCtx{
			engine:                engine,
			op:                    op,
			isDDL:                 isDDL,
			whereImplicitTypeConv: whereViol,
			dmlUnindexedWhere:     analyzeDMLIndexedWhere(g, op, idxMeta),
			ddlDuplicateIndex:     analyzeDDLDuplicateIndex(g, op, engine, idxMeta),
			ddlTableEstRows:       groupMaxTableEstRows(g, bySchemaTable, byTable),
			explainEstRows:        resolveGroupExplainEstRows(g, groups, evidence, explicitExplain),
		}
		if op == "alter" {
			totalAlter += g.StatementCount
		}
		if isDDL {
			totalDDL += g.StatementCount
		}
	}
	for i := range ctxs {
		ctxs[i].totalAlter = totalAlter
		ctxs[i].totalDDL = totalDDL
		ctxs[i].hasPGTableComment = hasPGTableComment
		ctxs[i].pgColCommentCount = pgColComments
	}
	return ctxs
}

func isCreateIndexGroup(g provider.AnonymizedGroup) bool {
	if reCreateIndex.MatchString(g.RepresentativeAnonymizedSQL) {
		return true
	}
	if statBool(g, "ddl_is_create_view") || statBool(g, "ddl_has_primary_key") {
		return false
	}
	cols, okCol := statIntOK(g, "ddl_column_count")
	idxs, okIdx := statIntOK(g, "ddl_index_count")
	return okCol && okIdx && cols == 0 && idxs > 0
}

func hasPGSpecialType(sql string) bool {
	if special, ok := hasPGSpecialTypeAST(sql); ok {
		return special
	}
	body := createTableBody(sql)
	for _, m := range rePGSpecialColType.FindAllStringSubmatch(body, -1) {
		if len(m) >= 2 && !strings.EqualFold(m[1], "jsonb") {
			return true
		}
	}
	return false
}

func countDefaultExemptColumns(g provider.AnonymizedGroup, engine string) int64 {
	if exempt, ok := countDefaultExemptColumnsAST(g.RepresentativeAnonymizedSQL, engine); ok {
		return exempt
	}
	body := createTableBody(g.RepresentativeAnonymizedSQL)
	if body == "" {
		return 0
	}
	var exempt int64
	sawAutoInc := false
	for _, item := range splitTopLevelCommaItems(body) {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		head := strings.Trim(strings.ToLower(fields[0]), "`\"")
		switch head {
		case "", "constraint", "primary", "unique", "key", "index", "foreign", "check", "exclude", "like":
			continue
		}
		if engine == "postgresql" && (rePGIdentityCol.MatchString(trimmed) || rePGAnonIdentity.MatchString(trimmed)) {
			exempt++
			continue
		}
		// Columns that already include DEFAULT are counted in ddl_default_count
		// and must not be subtracted twice.
		if reDefault.MatchString(trimmed) {
			continue
		}
		if reAutoIncrement.MatchString(trimmed) {
			sawAutoInc = true
			exempt++
			continue
		}
		if engine == "postgresql" {
			if rePGSerialType.MatchString(trimmed) {
				exempt++
			}
			continue
		}
		if reMySQLNoDefaultType.MatchString(trimmed) {
			exempt++
		}
	}
	if !sawAutoInc && statBool(g, "ddl_has_auto_increment") {
		exempt++
	}
	return exempt
}

func countNotNullExemptColumns(g provider.AnonymizedGroup) int64 {
	if exempt, ok := countNotNullExemptColumnsAST(g.RepresentativeAnonymizedSQL); ok {
		return exempt
	}
	body := createTableBody(g.RepresentativeAnonymizedSQL)
	if body == "" {
		return 0
	}
	var exempt int64
	for _, item := range splitTopLevelCommaItems(body) {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 2 {
			continue
		}
		head := strings.Trim(strings.ToLower(fields[0]), "`\"")
		switch head {
		case "", "constraint", "primary", "unique", "key", "index", "foreign", "check", "exclude", "like":
			continue
		}
		if reNotNullOrAnon.MatchString(trimmed) {
			continue
		}
		if rePrimaryKey.MatchString(trimmed) {
			exempt++
		}
	}
	return exempt
}

type provenRuleCompliance struct {
	byGroup           map[string]bool
	unprovenCandidate map[string]bool
	hasCandidate      bool
	allCompliant      bool
	stageWideBlocked  bool
}

func newProvenRuleCompliance(capHint int) *provenRuleCompliance {
	return &provenRuleCompliance{
		byGroup:           make(map[string]bool, capHint),
		unprovenCandidate: make(map[string]bool, capHint),
		allCompliant:      true,
	}
}

func (p *provenRuleCompliance) record(groupID string, ok bool) {
	p.hasCandidate = true
	if ok {
		if groupID != "" {
			p.byGroup[groupID] = true
		}
		return
	}
	p.allCompliant = false
}

func (p *provenRuleCompliance) markUnprovenCandidate(groupID string) {
	p.stageWideBlocked = true
	if groupID != "" {
		p.unprovenCandidate[groupID] = true
	}
}

func (p *provenRuleCompliance) proven(groupID string, allowStageWide bool) bool {
	if p == nil {
		return false
	}
	if p.byGroup[groupID] {
		return true
	}
	return allowStageWide && p.hasCandidate && p.allCompliant && !p.stageWideBlocked && !p.unprovenCandidate[groupID]
}

var maxStatComplianceRules = []struct {
	key             string
	createTableOnly bool
	allowCreateIdx  bool
}{
	{key: "builtin.ddl-max-index-count", createTableOnly: true},
	{key: "builtin.ddl-max-index-key-parts", createTableOnly: true, allowCreateIdx: true},
	{key: "builtin.dml-insert-max-batch-rows"},
	{key: "builtin.max-in-value-count"},
	{key: "builtin.max-statement-size"},
}

func resolveMaxStatComplianceThresholds(stageSkills []agent.SkillInjection) map[string]int64 {
	maxThresholds := make(map[string]int64, len(maxStatComplianceRules))
	for _, r := range maxStatComplianceRules {
		spec := deterministicBuiltinSpecs[r.key]
		limit := spec.maxFallback
		if sk, ok := findActiveSkillByKey(stageSkills, r.key); ok {
			limit = paramInt(sk.Parameters, spec.maxParamKey, spec.maxFallback)
		}
		maxThresholds[r.key] = limit
	}
	return maxThresholds
}

func recordGroupMaxStatCompliance(
	byRule map[string]*provenRuleCompliance,
	maxThresholds map[string]int64,
	g provider.AnonymizedGroup,
	op string,
	isCreateTable bool,
	isCreateIdx bool,
) {
	for _, r := range maxStatComplianceRules {
		spec := deterministicBuiltinSpecs[r.key]
		if r.createTableOnly {
			if op == "alter" || (isCreateIdx && !r.allowCreateIdx) {
				byRule[r.key].markUnprovenCandidate(g.GroupID)
				continue
			}
			if !isCreateTable && !(isCreateIdx && r.allowCreateIdx) {
				continue
			}
			cnt, ok := statIntOK(g, spec.maxStatKey)
			byRule[r.key].record(g.GroupID, ok && cnt <= maxThresholds[r.key])
			continue
		}
		cnt, ok := statIntOK(g, spec.maxStatKey)
		if !ok {
			if r.key == "builtin.dml-insert-max-batch-rows" && op == "insert" {
				byRule[r.key].markUnprovenCandidate(g.GroupID)
			}
			continue
		}
		byRule[r.key].record(g.GroupID, cnt <= maxThresholds[r.key])
	}
}

func recordGroupCreateTableCompliance(
	byRule map[string]*provenRuleCompliance,
	g provider.AnonymizedGroup,
	op string,
	isCreateTable bool,
	stageEngine string,
) {
	if op == "alter" {
		byRule["builtin.ddl-column-default-check"].markUnprovenCandidate(g.GroupID)
		byRule["builtin.ddl-require-table-comment"].markUnprovenCandidate(g.GroupID)
		byRule["builtin.ddl-require-column-comments"].markUnprovenCandidate(g.GroupID)
		return
	}
	if !isCreateTable {
		return
	}
	cols, okCols := statIntOK(g, "ddl_column_count")
	defs, okDefs := statIntOK(g, "ddl_default_count")
	byRule["builtin.ddl-column-default-check"].record(g.GroupID, okCols && okDefs && cols > 0 && defs >= cols-countDefaultExemptColumns(g, stageEngine))
	byRule["builtin.ddl-require-table-comment"].record(g.GroupID, statBool(g, "ddl_table_comment_present"))
	cmts, okCmts := statIntOK(g, "ddl_column_comment_count")
	byRule["builtin.ddl-require-column-comments"].record(g.GroupID, okCols && cols > 0 && okCmts && cmts >= cols)
}

func recordGroupAffectRowsCompliance(
	byRule map[string]*provenRuleCompliance,
	g provider.AnonymizedGroup,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	explicitExplain map[string]int64,
	bySchemaTable, byTable map[string]int64,
	op string,
	isDDL, isCreateTable, isCreateIdx bool,
	maxAffectLimit, maxDDLAffectLimit int64,
) {
	switch op {
	case "update", "delete", "select", "merge":
		if rows, known := resolveGroupExplainEstRowsKnown(g, groups, evidence, explicitExplain); known {
			byRule["builtin.max-affect-rows"].record(g.GroupID, rows <= maxAffectLimit)
		} else if rows, known := groupMaxTableEstRowsKnown(g, bySchemaTable, byTable); known && rows <= maxAffectLimit {
			byRule["builtin.max-affect-rows"].record(g.GroupID, true)
		} else {
			byRule["builtin.max-affect-rows"].markUnprovenCandidate(g.GroupID)
		}
	}
	if isDDL && !(isCreateTable && !isCreateIdx) {
		if rows, known := groupMaxTableEstRowsKnown(g, bySchemaTable, byTable); known {
			byRule["builtin.ddl-max-affect-rows"].record(g.GroupID, rows <= maxDDLAffectLimit)
		} else {
			byRule["builtin.ddl-max-affect-rows"].markUnprovenCandidate(g.GroupID)
		}
	}
}

func buildDeterministicComplianceIndex(
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
) map[string]*provenRuleCompliance {
	return buildDeterministicComplianceIndexWithExplain(stageSkills, groups, evidence, stageEngine, nil)
}

func buildDeterministicComplianceIndexWithExplain(
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
	explicitExplain map[string]int64,
) map[string]*provenRuleCompliance {
	n := len(groups)
	byRule := map[string]*provenRuleCompliance{
		"builtin.ddl-implicit-type-conversion": newProvenRuleCompliance(n),
		"builtin.dml-require-indexed-where":    newProvenRuleCompliance(n),
		"builtin.ddl-forbid-duplicate-index":   newProvenRuleCompliance(n),
		"builtin.ddl-require-table-comment":    newProvenRuleCompliance(n),
		"builtin.ddl-require-column-comments":  newProvenRuleCompliance(n),
		"builtin.ddl-column-default-check":     newProvenRuleCompliance(n),
		"builtin.max-affect-rows":              newProvenRuleCompliance(n),
		"builtin.ddl-max-affect-rows":          newProvenRuleCompliance(n),
	}
	for _, r := range maxStatComplianceRules {
		byRule[r.key] = newProvenRuleCompliance(n)
	}
	maxThresholds := resolveMaxStatComplianceThresholds(stageSkills)
	maxAffectLimit := int64(1000)
	if sk, ok := findActiveSkillByKey(stageSkills, "builtin.max-affect-rows"); ok {
		maxAffectLimit = paramInt(sk.Parameters, "max_affect_rows", 1000)
	}
	maxDDLAffectLimit := int64(1000)
	if sk, ok := findActiveSkillByKey(stageSkills, "builtin.ddl-max-affect-rows"); ok {
		maxDDLAffectLimit = paramInt(sk.Parameters, "max_ddl_affect_rows", 1000)
	}

	isPG := strings.EqualFold(strings.TrimSpace(stageEngine), "postgresql")
	var colTypes whereColumnTypeIndex
	if isPG {
		colTypes = buildWhereColumnTypeIndex(evidence)
	}
	idxMeta := buildIndexMetadataIndex(evidence)
	bySchemaTable, byTable := buildTableEstimatedRowsIndex(evidence)

	for _, g := range groups {
		if isPG && !colTypes.empty() {
			if _, pgUnknownOnly := analyzeWhereImplicitTypeConversion(g, colTypes, "postgresql"); pgUnknownOnly {
				byRule["builtin.ddl-implicit-type-conversion"].record(g.GroupID, true)
			}
		}
		op := builtinGroupOp(g)
		sql := g.RepresentativeAnonymizedSQL
		isPGComment := op == "comment" || rePGTableCommentStmt.MatchString(sql) || rePGColumnCommentStmt.MatchString(sql)
		isCreateIdx := isCreateIndexGroup(g)
		isCreateTable := op == "create" && !isCreateIdx && !statBool(g, "ddl_is_create_view")
		isDDL := !isPGComment && isDDLGroup(g, op)
		recordGroupIndexCompliance(byRule, g, op, stageEngine, isCreateIdx, idxMeta)
		recordGroupMaxStatCompliance(byRule, maxThresholds, g, op, isCreateTable, isCreateIdx)
		recordGroupCreateTableCompliance(byRule, g, op, isCreateTable, stageEngine)
		recordGroupAffectRowsCompliance(
			byRule, g, groups, evidence, explicitExplain, bySchemaTable, byTable,
			op, isDDL, isCreateTable, isCreateIdx, maxAffectLimit, maxDDLAffectLimit,
		)
	}
	return byRule
}

func pruneDeterministicBuiltinFalsePositives(
	out *stageOutcome,
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
) int {
	return pruneDeterministicBuiltinFalsePositivesWithExplain(out, stageSkills, groups, evidence, stageEngine, nil)
}

func pruneDeterministicBuiltinFalsePositivesWithExplain(
	out *stageOutcome,
	stageSkills []agent.SkillInjection,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
	explicitExplain map[string]int64,
) int {
	if out == nil || len(out.findings) == 0 {
		return 0
	}
	byRule := buildDeterministicComplianceIndexWithExplain(stageSkills, groups, evidence, stageEngine, explicitExplain)
	kept := out.findings[:0]
	pruned := 0
	for _, f := range out.findings {
		if f.cause == "policy_finding" && byRule[f.sourceKey].proven(f.groupID, f.sourceKey != "builtin.ddl-implicit-type-conversion") {
			pruned++
			continue
		}
		kept = append(kept, f)
	}
	out.findings = kept
	return pruned
}
