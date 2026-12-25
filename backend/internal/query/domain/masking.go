// masking.go implements static sensitive-column masking analysis (algorithm ruled in RCP-20260828-FLOW-MASKING).
//
// Goal: close legacy alias-escape bypasses that matched only result column names -- when the vocabulary
// contains A, `A as B`, `concat(A,...) as C`, outer references after CTE renaming `WITH x AS (SELECT A AS C)`,
// and `SELECT *` over renamed FROM subqueries must all continue to be masked.
//
// Decision rules (fail-closed toward over-masking, never under-masking):
//  1. CTE chain propagation: if a CTE output column name matches the vocabulary or its expression references
//     a masked name (including names propagated via upstream CTE renames), mark that column as masked;
//     explicit column lists `WITH x(a,b)` map by position; `WITH RECURSIVE` runs a second propagation pass.
//  2. Each top-level SELECT output item: masked if its output name (alias or column name) hits the union of
//     the vocabulary and marked CTE column names, or if a masked column reference appears within its expression token span.
//     Column reference = bare word or word after a dot, excluding function call names (followed by "("),
//     SQL keywords, qualifier positions (A in A.B), and string/number tokens.
//  3. Star outputs (`*`/`t.*`): SELECT list items do not map 1:1 to runtime result columns when stars expand,
//     so runtime evaluation matches by column name: star expansion does not rename columns (the result name is
//     the underlying column or CTE output name), which is completely covered by MaskedNames.
//  4. UNION/INTERSECT/EXCEPT combine branches via positional OR across SELECT list items.
//
// Evaluation timing: analyzed once per Query Run execution and sealed into the encrypted cursor state,
// then reused across subsequent pages (matching query.timeout's "applies only to new Query Runs" semantics).
package domain

import (
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"golang.org/x/text/cases"
)

// MaskPlan is the output column masking plan for a single Query Run (AEAD-sealed into cursor state;
// contains only booleans and normalized names without raw SQL or vocabulary text).
type MaskPlan struct {
	// ItemCount: number of SELECT list items (equals result column count when no star expansion occurs, enabling direct positional mapping).
	ItemCount int `json:"item_count"`
	// ItemMasked: per-item static masking decision (used on the standard non-star path).
	ItemMasked []bool `json:"item_masked"`
	// Stars: whether each item is a star output (`*`/`t.*`).
	Stars []bool `json:"stars"`
	// ItemNames: output name of each item (empty string for complex unnamed expressions).
	ItemNames []string `json:"item_names"`
	// MaskedNames: runtime name-based masking set = vocabulary U marked CTE output names U output names
	// of marked ordinary items (covering star-expanded columns and duplicate column names).
	MaskedNames []string `json:"masked_names"`
	// UnnamedMasked: true if there is any unnamed expression item marked as masked (fails closed by masking
	// all unmapped columns when star expansion shifts positional alignment).
	UnnamedMasked bool `json:"unnamed_masked"`
	// MaskAll: true when static analysis cannot align star expansion safely across set operations
	// (fails closed by masking every result column when a non-empty vocabulary is configured).
	MaskAll bool `json:"mask_all,omitempty"`
	// PlainExplain is true when the statement is a validated plain EXPLAIN SELECT /
	// EXPLAIN WITH ... SELECT. ColumnMask only leaves columns unmasked when runtime headers
	// strictly match a known non-executing EXPLAIN schema (MySQL/MariaDB/PolarDB/TiDB tabular
	// headers or PostgreSQL single-column "QUERY PLAN"); unexpected outputs fail closed when
	// PlainExplainHasVocab is true.
	PlainExplain         bool `json:"plain_explain,omitempty"`
	PlainExplainPostgres bool `json:"plain_explain_postgres,omitempty"`
	PlainExplainHasVocab bool `json:"plain_explain_has_vocab,omitempty"`
}

// keywordSkip lists SQL keywords excluded from masked column reference matching (prevents false positives
// when a vocabulary entry shares a name with a SQL keyword that cannot act as a column reference).
var keywordSkip = map[string]bool{
	"select": true, "from": true, "where": true, "group": true, "order": true,
	"by": true, "having": true, "limit": true, "offset": true, "as": true,
	"and": true, "or": true, "not": true, "in": true, "is": true, "null": true,
	"like": true, "ilike": true, "between": true, "join": true, "on": true,
	"case": true, "when": true, "then": true, "else": true, "end": true,
	"distinct": true, "all": true, "union": true, "intersect": true,
	"except": true, "asc": true, "desc": true, "for": true, "with": true,
	"recursive": true, "cross": true, "inner": true, "left": true,
	"right": true, "outer": true, "full": true, "using": true, "cast": true,
	"interval": true, "exists": true, "any": true, "some": true,
	"true": true, "false": true, "window": true, "filter": true,
	"over": true, "partition": true, "rows": true, "range": true,
	"groups": true, "preceding": true, "following": true, "current": true,
	"unbounded": true, "lateral": true, "materialized": true,
}

// clauseHeads lists top-level clause keywords that terminate a SELECT list.
var clauseHeads = map[string]bool{
	"from": true, "where": true, "group": true, "having": true,
	"order": true, "limit": true, "offset": true, "window": true,
	"for": true, "union": true, "intersect": true, "except": true,
}

// aliasStopWords lists keywords that terminate an optional table/subquery alias slot in a FROM clause.
var aliasStopWords = map[string]bool{
	"on": true, "using": true, "where": true, "group": true, "having": true,
	"order": true, "limit": true, "offset": true, "fetch": true, "for": true,
	"union": true, "intersect": true, "except": true, "join": true,
	"inner": true, "left": true, "right": true, "full": true, "cross": true,
	"natural": true, "straight_join": true, "window": true, "set": true,
	"values": true, "into": true, "lateral": true, "only": true,
	"tablesample": true,
}

// cteInfo holds propagatable masking facts for a single CTE.
type cteInfo struct {
	name                     string
	outputs                  []string // Output column names (empty string when unknown, e.g. star or unparseable item)
	explicit                 bool     // True when declared with an explicit column list `WITH x(a, b)`
	masked                   []bool   // Same length as outputs
	body                     []fingerprint.Token
	unionWithStar            bool
	firstBranchStarOrUnnamed bool
}

// subqueryInfo holds propagatable masking facts for a FROM/JOIN derived table.
type subqueryInfo struct {
	explicitCols             []string
	outputs                  []string
	masked                   []bool
	body                     []fingerprint.Token
	unionWithStar            bool
	firstBranchStarOrUnnamed bool
}

// AnalyzeMasking computes the MaskPlan for a statement that has already passed CheckSingleSelect.
// vocab is the set of sensitive column names (normalized to lowercase by this analyzer).
func AnalyzeMasking(sql string, postgres bool, vocab []string) (MaskPlan, *Error) {
	profile := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	if postgres {
		profile = fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	}
	lex, err := fingerprint.Tokenize([]byte(sql), profile.Flags())
	if err != nil || len(lex.Tokens) == 0 {
		return MaskPlan{}, ErrOnlySingleSelect()
	}
	toks := lex.Tokens
	// Normalize vocabulary entries to lowercase/case-fold (per RCP security impact: case-insensitive matching;
	// callers need not pre-normalize as normalization is an invariant responsibility of the analyzer).
	base := toSet(normalizeVocab(vocab))
	hasVocab := len(base) > 0
	// Plain EXPLAIN SELECT / EXPLAIN WITH returns optimizer plan metadata rather than table row data.
	// Defer the unmasked decision until ColumnMask inspects runtime headers so MySQL global
	// explain_format=JSON|TREE, OceanBase Query Plan, and unexpected headers fail closed.
	if _, ok := unwrapPlainExplainSelectTokens(toks); ok {
		return MaskPlan{PlainExplain: true, PlainExplainPostgres: postgres, PlainExplainHasVocab: hasVocab}, nil
	}

	// Collect CTEs and derived tables (including nested derived tables and scalar subqueries in SELECT lists),
	// then run a bounded fixed-point loop so renames propagate across arbitrary CTE/derived-table chains
	// before top-level SELECT analysis.
	ctes := collectCTEs(toks)
	derived := collectDerivedTables(toks, ctes)
	effective := base
	maxPasses := len(ctes) + len(derived) + 2
	if maxPasses > 16 {
		maxPasses = 16
	}
	converged := len(ctes) == 0 && len(derived) == 0
	for pass := 0; pass < maxPasses; pass++ {
		prevSize := len(effective)
		ctePass(ctes, effective, postgres, hasVocab)
		mergeKeys(effective, cteMaskedNames(ctes))
		derivedPass(derived, effective, postgres, hasVocab)
		mergeKeys(effective, derivedMaskedNames(derived))
		if pass > 0 && len(effective) == prevSize {
			converged = true
			break
		}
	}

	// Combine top-level UNION/INTERSECT/EXCEPT branches via positional OR.
	plan := MaskPlan{MaskedNames: normalizeVocab(vocab)}
	for n := range cteMaskedNames(ctes) {
		plan.MaskedNames = append(plan.MaskedNames, n)
	}
	for n := range derivedMaskedNames(derived) {
		plan.MaskedNames = append(plan.MaskedNames, n)
	}
	blocks := flattenSelectBlocks(toks)
	topHasStar := false
	topHasUnknownBranch := false
	for _, b := range blocks {
		if selectListSpan(b) == nil {
			topHasUnknownBranch = true
		}
		blk := analyzeBlock(b, effective, postgres, hasVocab)
		for _, s := range blk.stars {
			if s {
				topHasStar = true
				break
			}
		}
		if blk.hasTaintedAnonSRF {
			plan.MaskAll = true
		}
		plan = mergeItemPlan(plan, blk)
	}
	if hasVocab {
		if !converged {
			plan.MaskAll = true
		}
		if len(blocks) > 1 && (topHasStar || topHasUnknownBranch) {
			plan.MaskAll = true
		}
		for _, c := range ctes {
			if c.unionWithStar && !c.explicit && c.firstBranchStarOrUnnamed {
				plan.MaskAll = true
				break
			}
		}
		for _, d := range derived {
			if d.unionWithStar && len(d.explicitCols) == 0 && d.firstBranchStarOrUnnamed {
				plan.MaskAll = true
				break
			}
		}
	}
	// Merge output names of marked ordinary items into MaskedNames: when star expansion shifts positional
	// alignment, ` z ` in `select *, concat(a,'x') as z` is still masked by name.
	for i, m := range plan.ItemMasked {
		if m && i < len(plan.ItemNames) && plan.ItemNames[i] != "" {
			plan.MaskedNames = append(plan.MaskedNames, plan.ItemNames[i])
		}
	}
	return plan, nil
}

// ColumnMask computes at runtime whether each actual result column must be masked.
// Uses direct positional mapping when no star expansion occurred (len(columns) == ItemCount); otherwise
// evaluates against MaskedNames, failing closed by masking all unmapped columns if UnnamedMasked is set.
func (p MaskPlan) ColumnMask(columnNames []string) []bool {
	out := make([]bool, len(columnNames))
	if p.MaskAll {
		for i := range out {
			out[i] = true
		}
		return out
	}
	if p.PlainExplain {
		if IsSafePlainExplainColumns(columnNames, p.PlainExplainPostgres) {
			return out
		}
		if p.PlainExplainHasVocab {
			for i := range out {
				out[i] = true
			}
		}
		return out
	}
	nameSet := toSet(p.MaskedNames)
	itemNames := map[string]bool{}
	for _, n := range p.ItemNames {
		if n != "" {
			itemNames[FoldIdentifier(n)] = true
		}
	}
	for j, col := range columnNames {
		lower := col
		if m := lookupLower(col); m != "" {
			lower = m
		}
		if nameSet[lower] {
			out[j] = true
			continue
		}
		switch {
		case len(columnNames) == p.ItemCount:
			out[j] = j < len(p.ItemMasked) && p.ItemMasked[j]
		case p.UnnamedMasked && !itemNames[FoldIdentifier(col)]:
			out[j] = true
		}
	}
	return out
}

var identifierCaseFolder = cases.Fold()

// FoldIdentifier maps an identifier to a stable key using Unicode default full case folding;
// covers non-ASCII equivalence classes such as Σ/σ/ς, K/k/K, and ß/ss.
func FoldIdentifier(s string) string {
	return identifierCaseFolder.String(s)
}

// lookupLower provides internal analyzer compatibility by delegating uniformly to full Unicode case folding.
func lookupLower(s string) string {
	return FoldIdentifier(s)
}

// mergeItemPlan ORs a single branch's item-level plan into the aggregate plan (the first branch establishes the shape).
func mergeItemPlan(plan MaskPlan, blk itemPlan) MaskPlan {
	if plan.ItemCount == 0 {
		plan.ItemCount = len(blk.masked)
		plan.ItemMasked = blk.masked
		plan.Stars = blk.stars
		plan.ItemNames = blk.names
		plan.UnnamedMasked = blk.unnamedMasked
		return plan
	}
	n := plan.ItemCount
	if len(blk.masked) > n {
		n = len(blk.masked)
	}
	grow := func(b []bool) []bool {
		out := make([]bool, n)
		copy(out, b)
		return out
	}
	im := grow(plan.ItemMasked)
	st := grow(plan.Stars)
	nm := make([]string, n)
	copy(nm, plan.ItemNames)
	for i := 0; i < n && i < len(blk.masked); i++ {
		im[i] = im[i] || blk.masked[i]
		st[i] = st[i] || blk.stars[i]
		if nm[i] == "" {
			nm[i] = blk.names[i]
		}
	}
	plan.ItemCount, plan.ItemMasked, plan.Stars, plan.ItemNames = n, im, st, nm
	plan.UnnamedMasked = plan.UnnamedMasked || blk.unnamedMasked
	return plan
}

// itemPlan holds the item-level analysis result for a single SELECT block.
type itemPlan struct {
	masked            []bool
	stars             []bool
	names             []string
	unnamedMasked     bool
	hasTaintedAnonSRF bool
}

// ---- CTE collection and propagation ----

// collectCTEs scans all WITH chains and extracts CTE definitions (name + body token slice).
func collectCTEs(toks []fingerprint.Token) []*cteInfo {
	var out []*cteInfo
	for i, t := range toks {
		if t.Kind != fingerprint.TokWord || t.Text != "with" {
			continue
		}
		pos := i + 1
		if tokenWord(toks, pos) == "recursive" {
			pos++
		}
		for {
			name := tokenWord(toks, pos)
			if name == "" {
				break
			}
			pos++
			var explicit []string
			if pos < len(toks) && toks[pos].IsPunct("(") {
				end, ok := matchParen(toks, pos)
				if !ok {
					break
				}
				explicit = parenWords(toks, pos+1, end)
				pos = end + 1
			}
			if tokenWord(toks, pos) != "as" {
				break
			}
			pos++
			if tokenWord(toks, pos) == "not" {
				pos++
			}
			if tokenWord(toks, pos) == "materialized" {
				pos++
			}
			if pos >= len(toks) || !toks[pos].IsPunct("(") {
				break
			}
			end, ok := matchParen(toks, pos)
			if !ok {
				break
			}
			out = append(out, &cteInfo{
				name: name, outputs: explicit, explicit: len(explicit) > 0, body: toks[pos+1 : end],
			})
			pos = end + 1
			if pos < len(toks) && toks[pos].IsPunct(",") {
				pos++
				continue
			}
			break
		}
	}
	return out
}

// ctePass computes output masks for each CTE against the current effective vocabulary (visible in declaration
// order; repeated passes propagate recursive and cross-CTE/derived-table references).
func ctePass(ctes []*cteInfo, base map[string]bool, postgres, hasVocab bool) {
	effective := union(base, nil)
	for _, c := range ctes {
		names, masked, firstStarIdx, unionWithStar, firstStarOrUnnamed := analyzeOutputsMulti(c.body, effective, postgres, hasVocab)
		c.unionWithStar = unionWithStar
		c.firstBranchStarOrUnnamed = firstStarOrUnnamed
		if c.explicit {
			c.masked = mapExplicitOutputs(len(c.outputs), masked, firstStarIdx, unionWithStar, hasVocab)
		} else {
			c.outputs, c.masked = names, masked
		}
		for i, n := range c.outputs {
			if n != "" && i < len(c.masked) && c.masked[i] {
				effective[FoldIdentifier(n)] = true
			}
		}
	}
}

// derivedPass computes output masks for each derived table in reverse (inner-to-outer) order so nested
// chains propagate upward in minimal passes.
func derivedPass(derived []*subqueryInfo, base map[string]bool, postgres, hasVocab bool) {
	effective := union(base, nil)
	for idx := len(derived) - 1; idx >= 0; idx-- {
		d := derived[idx]
		names, masked, firstStarIdx, unionWithStar, firstStarOrUnnamed := analyzeOutputsMulti(d.body, effective, postgres, hasVocab)
		d.unionWithStar = unionWithStar
		d.firstBranchStarOrUnnamed = firstStarOrUnnamed
		if len(d.explicitCols) > 0 {
			d.outputs = d.explicitCols
			d.masked = mapExplicitOutputs(len(d.explicitCols), masked, firstStarIdx, unionWithStar, hasVocab)
		} else {
			d.outputs, d.masked = names, masked
		}
		for i, n := range d.outputs {
			if n != "" && i < len(d.masked) && d.masked[i] {
				effective[FoldIdentifier(n)] = true
			}
		}
	}
}

func mapExplicitOutputs(colCount int, masked []bool, firstStarIdx int, unionWithStar, hasVocab bool) []bool {
	exp := make([]bool, colCount)
	for i := range exp {
		if i < len(masked) && masked[i] {
			exp[i] = true
		}
		if hasVocab && (unionWithStar || (firstStarIdx >= 0 && i >= firstStarIdx)) {
			exp[i] = true
		}
	}
	return exp
}

// cteMaskedNames returns the set of CTE output column names marked as masked.
func cteMaskedNames(ctes []*cteInfo) map[string]bool {
	out := map[string]bool{}
	for _, c := range ctes {
		for i, n := range c.outputs {
			if n != "" && i < len(c.masked) && c.masked[i] {
				out[FoldIdentifier(n)] = true
			}
		}
	}
	return out
}

// derivedMaskedNames returns the set of derived-table output column names marked as masked.
func derivedMaskedNames(derived []*subqueryInfo) map[string]bool {
	out := map[string]bool{}
	for _, d := range derived {
		for i, n := range d.outputs {
			if n != "" && i < len(d.masked) && d.masked[i] {
				out[FoldIdentifier(n)] = true
			}
		}
	}
	return out
}

// ---- Block and SELECT list analysis ----

func isQueryTrailingClause(word string) bool {
	switch word {
	case "order", "limit", "offset", "fetch", "for":
		return true
	default:
		return false
	}
}

// stripOuterParens removes redundant parentheses wrapping a full query or a query followed by trailing
// query-level clauses (ORDER/LIMIT/OFFSET/FETCH/FOR), preserving `(SELECT ...) UNION (SELECT ...)`.
func stripOuterParens(toks []fingerprint.Token) []fingerprint.Token {
	for len(toks) >= 2 && toks[0].IsPunct("(") {
		end, ok := matchParen(toks, 0)
		if !ok {
			break
		}
		if end == len(toks)-1 {
			toks = toks[1:end]
			continue
		}
		if end+1 < len(toks) && toks[end+1].Kind == fingerprint.TokWord && isQueryTrailingClause(toks[end+1].Text) {
			toks = toks[1:end]
			continue
		}
		break
	}
	return toks
}

// isQueryExpr reports whether toks (parenthesized interior) represents a SELECT/WITH/TABLE/VALUES
// query or a parenthesized set operation such as `(SELECT ...) UNION (SELECT ...)`.
func isQueryExpr(toks []fingerprint.Token) bool {
	stripped := stripOuterParens(toks)
	if len(stripped) == 0 {
		return false
	}
	if w := tokenWord(stripped, 0); w == "select" || w == "with" || w == "table" || w == "values" {
		return true
	}
	return len(splitBlocks(stripped)) > 1
}

// flattenSelectBlocks recursively strips outer parentheses, skips WITH prefixes, and splits all
// UNION/INTERSECT/EXCEPT branches into leaf SELECT blocks.
func flattenSelectBlocks(toks []fingerprint.Token) [][]fingerprint.Token {
	toks = stripOuterParens(toks)
	if len(toks) == 0 {
		return nil
	}
	if tokenWord(toks, 0) == "with" {
		pos := skipWITHPrefix(toks)
		if pos >= len(toks) {
			return nil
		}
		return flattenSelectBlocks(toks[pos:])
	}
	parts := splitBlocks(toks)
	if len(parts) > 1 {
		var out [][]fingerprint.Token
		for _, p := range parts {
			out = append(out, flattenSelectBlocks(p)...)
		}
		return out
	}
	return [][]fingerprint.Token{toks}
}

// splitBlocks splits tokens by top-level UNION/INTERSECT/EXCEPT (ignoring parenthesized subqueries
// and consuming ALL in UNION ALL so it does not leak into the next block).
func splitBlocks(toks []fingerprint.Token) [][]fingerprint.Token {
	blocks := [][]fingerprint.Token{}
	start := 0
	depth := 0
	for i, t := range toks {
		if t.IsPunct("(") {
			depth++
		} else if t.IsPunct(")") {
			depth--
		} else if depth == 0 && t.Kind == fingerprint.TokWord {
			switch t.Text {
			case "union", "intersect", "except":
				blocks = append(blocks, toks[start:i])
				start = i + 1
				if start < len(toks) && (toks[start].IsWord("all") || toks[start].IsWord("distinct")) {
					start++
				}
			}
		}
	}
	blocks = append(blocks, toks[start:])
	return blocks
}

// selectListSpan locates the top-level SELECT list token span within a block (stripping wrapping
// parentheses, skipping any WITH prefix and DISTINCT/ALL modifiers).
func selectListSpan(toks []fingerprint.Token) []fingerprint.Token {
	toks = stripOuterParens(toks)
	pos := 0
	if tokenWord(toks, 0) == "with" {
		pos = skipWITHPrefix(toks)
	}
	if tokenWord(toks, pos) != "select" {
		return nil
	}
	pos++
	if w := tokenWord(toks, pos); w == "distinct" || w == "all" {
		pos++
		if w == "distinct" && tokenWord(toks, pos) == "on" && pos+1 < len(toks) && toks[pos+1].IsPunct("(") {
			if end, ok := matchParen(toks, pos+1); ok {
				pos = end + 1
			}
		}
	}
	listEnd := len(toks)
	depth := 0
	for i := pos; i < len(toks); i++ {
		t := toks[i]
		if t.IsPunct("(") {
			depth++
		} else if t.IsPunct(")") {
			depth--
		} else if depth == 0 && t.Kind == fingerprint.TokWord && clauseHeads[t.Text] {
			listEnd = i
			break
		}
	}
	return toks[pos:listEnd]
}

// analyzeBlock analyzes a single SELECT block.
func analyzeBlock(block []fingerprint.Token, vocab map[string]bool, postgres, hasVocab bool) itemPlan {
	list := selectListSpan(block)
	if list == nil {
		return itemPlan{}
	}
	var scope fromAliasScope
	if postgres && hasVocab {
		scope = extractFromAliases(fromSpan(block), vocab)
	}
	out := itemPlan{hasTaintedAnonSRF: scope.taintedAnonSRF}
	for _, item := range splitTopLevel(list) {
		name, masked, star := analyzeItem(item, vocab)
		if !masked && postgres && hasVocab && (containsWholeRowRef(item, scope.aliases, vocab) || containsTaintedSRFRef(item, scope.taintedSRFs)) {
			masked = true
		}
		out.names = append(out.names, name)
		out.masked = append(out.masked, masked)
		out.stars = append(out.stars, star)
		if masked && name == "" {
			out.unnamedMasked = true
		}
	}
	return out
}

// analyzeOutputsMulti analyzes all set-operation branches of a CTE body or derived table.
func analyzeOutputsMulti(body []fingerprint.Token, vocab map[string]bool, postgres, hasVocab bool) (names []string, masked []bool, firstStarIdx int, unionWithStar, firstBranchStarOrUnnamed bool) {
	firstStarIdx = -1
	blocks := flattenSelectBlocks(body)
	if len(blocks) == 0 {
		return nil, nil, -1, false, false
	}
	var agg MaskPlan
	hasUnknownBranch := false
	for bIdx, blk := range blocks {
		if selectListSpan(blk) == nil {
			hasUnknownBranch = true
			if bIdx == 0 {
				firstBranchStarOrUnnamed = true
			}
			continue
		}
		bp := analyzeBlock(blk, vocab, postgres, hasVocab)
		if bp.hasTaintedAnonSRF && hasVocab {
			hasUnknownBranch = true
		}
		firstStarIdx, firstBranchStarOrUnnamed = trackBranchStarsAndNames(bIdx, bp, firstStarIdx, firstBranchStarOrUnnamed)
		agg = mergeItemPlan(agg, bp)
	}
	names = agg.ItemNames
	masked = agg.ItemMasked
	if hasVocab && (hasUnknownBranch || (len(blocks) > 1 && firstStarIdx >= 0)) {
		unionWithStar = true
		for i := range masked {
			masked[i] = true
		}
		if hasUnknownBranch && firstStarIdx < 0 {
			firstStarIdx = 0
		}
	}
	return names, masked, firstStarIdx, unionWithStar, firstBranchStarOrUnnamed
}

func trackBranchStarsAndNames(bIdx int, bp itemPlan, firstStarIdx int, firstBranchStarOrUnnamed bool) (int, bool) {
	for i, s := range bp.stars {
		if s && (firstStarIdx < 0 || i < firstStarIdx) {
			firstStarIdx = i
		}
		if bIdx == 0 && s {
			firstBranchStarOrUnnamed = true
		}
	}
	if bIdx == 0 {
		for _, n := range bp.names {
			if n == "" || keywordSkip[FoldIdentifier(n)] {
				return firstStarIdx, true
			}
		}
	}
	return firstStarIdx, firstBranchStarOrUnnamed
}

// analyzeItem evaluates a single SELECT list item: returns its output name, mask flag, and star flag.
func analyzeItem(item []fingerprint.Token, vocab map[string]bool) (name string, masked, star bool) {
	if len(item) == 0 {
		return "", false, false
	}
	if item[len(item)-1].IsPunct("*") {
		if len(item) == 1 || (len(item) >= 3 && item[len(item)-2].IsPunct(".")) {
			return "", false, true
		}
	}
	name = outputName(item)
	if name != "" && vocab[lookupLower(name)] {
		return name, true, false
	}
	return name, containsMaskedRef(item, vocab), false
}

// outputName extracts the output column name: word after top-level AS > trailing word of a qualified chain > trailing implicit alias
// (accepting both TokWord and TokQuotedIdent as identifiers).
func outputName(item []fingerprint.Token) string {
	isIdent := func(t fingerprint.Token) bool {
		return t.Kind == fingerprint.TokWord || t.Kind == fingerprint.TokQuotedIdent
	}
	depth := 0
	for i, t := range item {
		if t.IsPunct("(") {
			depth++
		} else if t.IsPunct(")") {
			depth--
		} else if depth == 0 && t.IsWord("as") {
			if i+1 < len(item) && isIdent(item[i+1]) {
				return item[i+1].Text
			}
			return ""
		}
	}
	last := item[len(item)-1]
	if !isIdent(last) {
		return ""
	}
	if len(item) == 1 {
		return last.Text
	}
	prev := item[len(item)-2]
	switch {
	case prev.IsPunct("."):
		return last.Text // Qualified column reference: the column name itself is the output name
	case isIdent(prev) || prev.Kind == fingerprint.TokNumber ||
		prev.Kind == fingerprint.TokString || prev.IsPunct(")") || prev.IsPunct("*"):
		return last.Text // Implicit alias
	default:
		return ""
	}
}

// containsMaskedRef reports whether an expression references any masked column (bare word or word after a dot;
// excludes function call names, qualifier positions, SQL keywords, and non-word tokens; quoted identifiers
// like `secret` or "SECRET" are matched after unquoting and case-folding).
func containsMaskedRef(item []fingerprint.Token, vocab map[string]bool) bool {
	for i, t := range item {
		if t.Kind != fingerprint.TokWord && t.Kind != fingerprint.TokQuotedIdent {
			continue
		}
		if !vocab[lookupLower(t.Text)] {
			continue
		}
		if keywordSkip[lookupLower(t.Text)] {
			continue
		}
		if i+1 < len(item) {
			n := item[i+1]
			if n.IsPunct("(") || n.IsPunct(".") {
				continue // Function name or qualifier position
			}
		}
		return true
	}
	return false
}

// ---- Helpers ----

func isIdentToken(t fingerprint.Token) bool {
	return t.Kind == fingerprint.TokWord || t.Kind == fingerprint.TokQuotedIdent
}
