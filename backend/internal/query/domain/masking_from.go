// masking_from.go contains FROM-clause derived-table collection, PostgreSQL whole-row and
// tainted set-returning-function alias tracking, and low-level token helpers for masking.go.
package domain

import "github.com/cookieY/YearningX/backend/internal/review/fingerprint"

// fromSpan extracts the token span of the first top-level FROM clause in the block.
func fromSpan(block []fingerprint.Token) []fingerprint.Token {
	depth := 0
	start, end := -1, len(block)
	for i, t := range block {
		if t.IsPunct("(") {
			depth++
			continue
		}
		if t.IsPunct(")") {
			depth--
			continue
		}
		if depth != 0 || t.Kind != fingerprint.TokWord {
			continue
		}
		if t.Text == "from" && start < 0 {
			start = i + 1
			continue
		}
		if start >= 0 && clauseHeads[t.Text] {
			end = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	return block[start:end]
}

// collectDerivedTables recursively collects derived tables from FROM/JOIN clauses and scalar subqueries
// inside SELECT lists without descending into WHERE EXISTS predicates.
func collectDerivedTables(toks []fingerprint.Token, ctes []*cteInfo) []*subqueryInfo {
	var out []*subqueryInfo
	var walk func(queryToks []fingerprint.Token)
	walk = func(queryToks []fingerprint.Token) {
		for _, blk := range flattenSelectBlocks(queryToks) {
			if from := fromSpan(blk); len(from) > 0 {
				collectDerivedFromSpan(from, &out, walk)
			}
			if list := selectListSpan(blk); len(list) > 0 {
				collectDerivedInSelectList(list, walk)
			}
		}
	}
	walk(toks)
	for _, c := range ctes {
		walk(c.body)
	}
	return out
}

func collectDerivedFromSpan(from []fingerprint.Token, out *[]*subqueryInfo, walk func([]fingerprint.Token)) {
	inOn := false
	for i := 0; i < len(from); {
		t := from[i]
		if next, nextInOn, handled := advanceFromClauseState(from, i, inOn); handled {
			if next < 0 {
				return
			}
			i, inOn = next, nextInOn
			continue
		}
		if t.IsPunct("(") {
			next, ok := collectDerivedParen(from, i, inOn, out, walk)
			if !ok {
				return
			}
			i = next
			continue
		}
		i++
	}
}

func advanceFromClauseState(from []fingerprint.Token, i int, inOn bool) (next int, nextInOn, handled bool) {
	t := from[i]
	if t.IsPunct(",") {
		return i + 1, false, true
	}
	if t.Kind != fingerprint.TokWord {
		return i, inOn, false
	}
	switch t.Text {
	case "on":
		return i + 1, true, true
	case "using":
		if i+1 < len(from) && from[i+1].IsPunct("(") {
			end, ok := matchParen(from, i+1)
			if !ok {
				return -1, inOn, true
			}
			return end + 1, inOn, true
		}
		return i + 1, inOn, true
	case "join", "inner", "left", "right", "full", "cross", "natural", "straight_join":
		return i + 1, false, true
	default:
		return i, inOn, false
	}
}

func collectDerivedParen(from []fingerprint.Token, i int, inOn bool, out *[]*subqueryInfo, walk func([]fingerprint.Token)) (int, bool) {
	end, ok := matchParen(from, i)
	if !ok {
		return 0, false
	}
	if inOn {
		return end + 1, true
	}
	inner := from[i+1 : end]
	if isQueryExpr(inner) {
		_, cols, next := parseOptionalAliasAndCols(from, end+1)
		*out = append(*out, &subqueryInfo{explicitCols: cols, body: inner})
		walk(inner)
		return next, true
	}
	if i == 0 || !isIdentToken(from[i-1]) {
		collectDerivedFromSpan(inner, out, walk)
	}
	return end + 1, true
}

func collectDerivedInSelectList(list []fingerprint.Token, walk func([]fingerprint.Token)) {
	for i := 0; i < len(list); {
		if !list[i].IsPunct("(") {
			i++
			continue
		}
		end, ok := matchParen(list, i)
		if !ok {
			return
		}
		inner := list[i+1 : end]
		if isQueryExpr(inner) {
			walk(inner)
		} else {
			collectDerivedInSelectList(inner, walk)
		}
		i = end + 1
	}
}

func skipWITHPrefix(toks []fingerprint.Token) int {
	pos := 1
	if tokenWord(toks, pos) == "recursive" {
		pos++
	}
	for {
		if tokenWord(toks, pos) == "" {
			return pos
		}
		pos++
		if pos < len(toks) && toks[pos].IsPunct("(") {
			end, ok := matchParen(toks, pos)
			if !ok {
				return len(toks)
			}
			pos = end + 1
		}
		if tokenWord(toks, pos) != "as" {
			return pos
		}
		pos++
		if tokenWord(toks, pos) == "not" {
			pos++
		}
		if tokenWord(toks, pos) == "materialized" {
			pos++
		}
		if pos >= len(toks) || !toks[pos].IsPunct("(") {
			return pos
		}
		end, ok := matchParen(toks, pos)
		if !ok {
			return len(toks)
		}
		pos = end + 1
		if pos < len(toks) && toks[pos].IsPunct(",") {
			pos++
			continue
		}
		return pos
	}
}

// parseOptionalAliasAndCols parses an optional `[AS] alias [(col1, col2, ...)]` immediately after a
// table reference or derived table closing parenthesis.
func parseOptionalAliasAndCols(toks []fingerprint.Token, pos int) (alias string, cols []string, next int) {
	next = pos
	if next >= len(toks) {
		return "", nil, next
	}
	if toks[next].Kind == fingerprint.TokWord && toks[next].Text == "as" {
		next++
		if next < len(toks) && isIdentToken(toks[next]) {
			alias = toks[next].Text
			next++
		}
	} else if isIdentToken(toks[next]) && !(toks[next].Kind == fingerprint.TokWord && aliasStopWords[toks[next].Text]) {
		alias = toks[next].Text
		next++
	}
	if alias != "" && next < len(toks) && toks[next].IsPunct("(") {
		if end, ok := matchParen(toks, next); ok {
			cols = parenWords(toks, next+1, end)
			next = end + 1
		}
	}
	return alias, cols, next
}

// fromAliasScope captures relation aliases and tainted table-function aliases visible in a FROM clause.
type fromAliasScope struct {
	aliases        map[string]bool
	taintedSRFs    map[string]bool
	taintedAnonSRF bool
}

// extractFromAliases returns folded relation aliases (explicit alias or table name) and tainted
// set-returning function aliases visible in a FROM clause.
func extractFromAliases(from []fingerprint.Token, vocab map[string]bool) fromAliasScope {
	scope := fromAliasScope{
		aliases:     map[string]bool{},
		taintedSRFs: map[string]bool{},
	}
	expectTable, inOn := true, false
	for i := 0; i < len(from); {
		if next, nextExpect, nextInOn, handled := stepFromJoinState(from, i, expectTable, inOn); handled {
			if next < 0 {
				return scope
			}
			i, expectTable, inOn = next, nextExpect, nextInOn
			continue
		}
		if !expectTable {
			i++
			continue
		}
		next, ok := consumeFromFactor(from, i, vocab, &scope)
		if !ok {
			return scope
		}
		i = next
		expectTable = false
	}
	return scope
}

func stepFromJoinState(from []fingerprint.Token, i int, expectTable, inOn bool) (next int, nextExpect, nextInOn, handled bool) {
	t := from[i]
	if t.IsPunct(",") {
		return i + 1, true, false, true
	}
	if inOn {
		return stepFromOnClause(from, i)
	}
	if t.Kind != fingerprint.TokWord {
		return i, expectTable, false, false
	}
	switch t.Text {
	case "on":
		return i + 1, false, true, true
	case "using":
		return skipUsingClause(from, i)
	case "join":
		return i + 1, true, false, true
	case "inner", "left", "right", "full", "cross", "natural", "outer", "straight_join":
		return i + 1, false, false, true
	case "only", "lateral":
		if expectTable {
			return i + 1, true, false, true
		}
		return i, false, false, false
	default:
		return i, expectTable, false, false
	}
}

func stepFromOnClause(from []fingerprint.Token, i int) (next int, nextExpect, nextInOn, handled bool) {
	t := from[i]
	if t.IsPunct("(") {
		end, ok := matchParen(from, i)
		if !ok {
			return -1, false, true, true
		}
		return end + 1, false, true, true
	}
	if t.Kind == fingerprint.TokWord {
		switch t.Text {
		case "join":
			return i + 1, true, false, true
		case "inner", "left", "right", "full", "cross", "natural", "straight_join":
			return i + 1, false, false, true
		}
	}
	return i + 1, false, true, true
}

func skipUsingClause(from []fingerprint.Token, i int) (next int, nextExpect, nextInOn, handled bool) {
	if i+1 < len(from) && from[i+1].IsPunct("(") {
		end, ok := matchParen(from, i+1)
		if !ok {
			return -1, false, false, true
		}
		return end + 1, false, false, true
	}
	return i + 1, false, false, true
}

func consumeFromFactor(from []fingerprint.Token, i int, vocab map[string]bool, scope *fromAliasScope) (int, bool) {
	t := from[i]
	if t.IsPunct("(") {
		return consumeFromParenFactor(from, i, vocab, scope)
	}
	if isIdentToken(t) {
		return consumeFromIdentFactor(from, i, vocab, scope)
	}
	return i + 1, true
}

func consumeFromParenFactor(from []fingerprint.Token, i int, vocab map[string]bool, scope *fromAliasScope) (int, bool) {
	end, ok := matchParen(from, i)
	if !ok {
		return 0, false
	}
	inner := from[i+1 : end]
	if !isQueryExpr(inner) {
		sub := extractFromAliases(inner, vocab)
		mergeKeys(scope.aliases, sub.aliases)
		mergeKeys(scope.taintedSRFs, sub.taintedSRFs)
		scope.taintedAnonSRF = scope.taintedAnonSRF || sub.taintedAnonSRF
	}
	alias, _, next := parseOptionalAliasAndCols(from, end+1)
	if alias != "" {
		scope.aliases[FoldIdentifier(alias)] = true
	}
	return next, true
}

func consumeFromIdentFactor(from []fingerprint.Token, i int, vocab map[string]bool, scope *fromAliasScope) (int, bool) {
	lastIdent := from[i].Text
	i++
	for i+1 < len(from) && from[i].IsPunct(".") && isIdentToken(from[i+1]) {
		lastIdent = from[i+1].Text
		i += 2
	}
	if i < len(from) && from[i].IsPunct("(") {
		return consumeTableFunctionFactor(from, i, vocab, scope)
	}
	// PostgreSQL table inheritance marker `FROM users* u`.
	if i < len(from) && from[i].IsPunct("*") {
		i++
	}
	next, ok := skipTablesampleClause(from, i)
	if !ok {
		return 0, false
	}
	alias, _, next := parseOptionalAliasAndCols(from, next)
	if alias != "" {
		scope.aliases[FoldIdentifier(alias)] = true
	} else {
		scope.aliases[FoldIdentifier(lastIdent)] = true
	}
	return next, true
}

func consumeTableFunctionFactor(from []fingerprint.Token, i int, vocab map[string]bool, scope *fromAliasScope) (int, bool) {
	end, ok := matchParen(from, i)
	if !ok {
		return 0, false
	}
	args := from[i+1 : end]
	tainted := containsMaskedRef(args, vocab) ||
		containsWholeRowRef(args, scope.aliases, vocab) ||
		containsTaintedSRFRef(args, scope.taintedSRFs)
	alias, _, next := parseOptionalAliasAndCols(from, end+1)
	if tainted {
		// A tainted PostgreSQL SRF (e.g. LATERAL json_each(row_to_json(u)) AS r) can expose
		// sensitive values through qualified, unqualified, or implicit columns (`value`, `r.val`, `*`).
		scope.taintedAnonSRF = true
		if alias != "" {
			folded := FoldIdentifier(alias)
			scope.aliases[folded] = true
			scope.taintedSRFs[folded] = true
		}
	}
	return next, true
}

// skipTablesampleClause skips PostgreSQL `TABLESAMPLE [schema.]method (...) [REPEATABLE (...)]`.
func skipTablesampleClause(from []fingerprint.Token, i int) (int, bool) {
	if tokenWord(from, i) != "tablesample" {
		return i, true
	}
	i += 2
	for i+1 < len(from) && from[i].IsPunct(".") && isIdentToken(from[i+1]) {
		i += 2
	}
	if i < len(from) && from[i].IsPunct("(") {
		end, ok := matchParen(from, i)
		if !ok {
			return 0, false
		}
		i = end + 1
	}
	if tokenWord(from, i) == "repeatable" && i+1 < len(from) && from[i+1].IsPunct("(") {
		end, ok := matchParen(from, i+1)
		if !ok {
			return 0, false
		}
		i = end + 1
	}
	return i, true
}

// exprSpanOfItem strips a trailing top-level output alias (`AS alias` or implicit alias) from a SELECT item.
func exprSpanOfItem(item []fingerprint.Token) []fingerprint.Token {
	depth := 0
	for i, t := range item {
		if t.IsPunct("(") {
			depth++
		} else if t.IsPunct(")") {
			depth--
		} else if depth == 0 && t.IsWord("as") {
			return item[:i]
		}
	}
	if len(item) >= 2 && isIdentToken(item[len(item)-1]) {
		prev := item[len(item)-2]
		if !prev.IsPunct(".") && (isIdentToken(prev) || prev.Kind == fingerprint.TokNumber ||
			prev.Kind == fingerprint.TokString || prev.IsPunct(")") || prev.IsPunct("*")) {
			return item[:len(item)-1]
		}
	}
	return item
}

// containsTaintedSRFRef reports whether an expression references any column or value derived from a
// tainted PostgreSQL set-returning function alias (e.g. `r` or `r.val`).
func containsTaintedSRFRef(item []fingerprint.Token, tainted map[string]bool) bool {
	if len(tainted) == 0 {
		return false
	}
	expr := exprSpanOfItem(item)
	for i, t := range expr {
		if !isIdentToken(t) {
			continue
		}
		folded := FoldIdentifier(t.Text)
		if t.Kind == fingerprint.TokWord && keywordSkip[folded] {
			continue
		}
		if i > 0 && expr[i-1].IsPunct(".") {
			continue
		}
		if i+1 < len(expr) && expr[i+1].IsPunct("(") {
			continue
		}
		if tainted[folded] {
			return true
		}
	}
	return false
}

// containsWholeRowRef detects PostgreSQL whole-row relation references (e.g. row_to_json(u), to_jsonb(u),
// u::text, CAST(u AS text), or bare SELECT u FROM users u) that bypass column-name scanning.
func containsWholeRowRef(item []fingerprint.Token, blockAliases, vocab map[string]bool) bool {
	expr := exprSpanOfItem(item)
	for i := 0; i < len(expr); i++ {
		t := expr[i]
		if t.IsPunct("(") {
			if end, ok := matchParen(expr, i); ok && isQueryExpr(expr[i+1:end]) {
				if queryContainsWholeRowRef(expr[i+1:end], blockAliases, vocab) {
					return true
				}
				i = end
			}
			continue
		}
		if isStandaloneAliasRef(expr, i, blockAliases) {
			return true
		}
	}
	return false
}

func queryContainsWholeRowRef(inner []fingerprint.Token, blockAliases, vocab map[string]bool) bool {
	for _, subBlk := range flattenSelectBlocks(inner) {
		subList := selectListSpan(subBlk)
		if subList == nil {
			return true
		}
		subScope := extractFromAliases(fromSpan(subBlk), vocab)
		if subScope.taintedAnonSRF {
			return true
		}
		subAliases := union(blockAliases, subScope.aliases)
		for _, subItem := range splitTopLevel(subList) {
			if containsWholeRowRef(subItem, subAliases, vocab) || containsTaintedSRFRef(subItem, subScope.taintedSRFs) {
				return true
			}
		}
	}
	return false
}

func isStandaloneAliasRef(expr []fingerprint.Token, i int, blockAliases map[string]bool) bool {
	t := expr[i]
	if !isIdentToken(t) {
		return false
	}
	folded := FoldIdentifier(t.Text)
	if t.Kind == fingerprint.TokWord && keywordSkip[folded] {
		return false
	}
	if i > 0 && expr[i-1].IsPunct(".") {
		return false
	}
	if i+1 < len(expr) && (expr[i+1].IsPunct(".") || expr[i+1].IsPunct("(")) {
		return false
	}
	return blockAliases[folded]
}

// parenWords extracts a top-level comma-separated sequence of identifier words inside parentheses
// (for explicit CTE and derived-table column lists).
func parenWords(toks []fingerprint.Token, start, end int) []string {
	var out []string
	for i := start; i < end; i++ {
		if isIdentToken(toks[i]) {
			out = append(out, toks[i].Text)
		}
	}
	return out
}

// splitTopLevel splits a token slice by top-level commas.
func splitTopLevel(toks []fingerprint.Token) [][]fingerprint.Token {
	var out [][]fingerprint.Token
	start := 0
	depth := 0
	for i, t := range toks {
		if t.IsPunct("(") {
			depth++
		} else if t.IsPunct(")") {
			depth--
		} else if depth == 0 && t.IsPunct(",") {
			out = append(out, toks[start:i])
			start = i + 1
		}
	}
	if start < len(toks) {
		out = append(out, toks[start:])
	}
	return out
}

func toSet(words []string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words {
		if w != "" {
			out[FoldIdentifier(w)] = true
		}
	}
	return out
}

// normalizeVocab normalizes vocabulary entries into Unicode case-folded keys (sharing the same domain as token words and column names).
func normalizeVocab(words []string) []string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		out = append(out, lookupLower(w))
	}
	return out
}

func mergeKeys(dst, src map[string]bool) {
	for k := range src {
		dst[k] = true
	}
}

func union(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}
