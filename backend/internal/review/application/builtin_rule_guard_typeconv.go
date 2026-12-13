package application

import (
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func init() {
	deterministicBuiltinSpecs["builtin.ddl-implicit-type-conversion"] = builtinRuleSpec{
		category: "compatibility",
		match: func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
			return ctx.whereImplicitTypeConv
		},
	}
}

var typeConvDialectFlags = fingerprint.DialectFlags{
	BacktickIdent:            true,
	DoubleQuoteIdent:         true,
	BackslashEscape:          true,
	HashLineComment:          true,
	ExecutableVersionComment: true,
	DollarQuote:              true,
	DollarParam:              true,
	NestedBlockComment:       true,
}

type litKind uint8

const (
	litNone litKind = iota
	litString
	litNumber
)

type colRefIdent struct {
	qualifier string
	column    string
}

type whereColumnTypeIndex struct {
	qualified   map[string]string // lower(table) + "\x00" + lower(col) -> type_class
	unqualified map[string]string // lower(col) -> type_class when unambiguous
	ambiguous   map[string]bool
}

func buildWhereColumnTypeIndex(evidence []provider.NormalizedEvidenceRef) whereColumnTypeIndex {
	idx := whereColumnTypeIndex{
		qualified:   map[string]string{},
		unqualified: map[string]string{},
		ambiguous:   map[string]bool{},
	}
	for _, ev := range evidence {
		if ev.FactKind != "schema_metadata" || ev.Fact == nil {
			continue
		}
		if ex, _ := ev.Fact["existence"].(string); ex != "" && !strings.EqualFold(ex, "present") {
			continue
		}
		tableName, _ := ev.Fact["table"].(string)
		tableKey := strings.ToLower(strings.TrimSpace(tableName))
		iterateMetadataColumns(ev.Fact["columns"], func(col map[string]any) {
			colName, _ := col["column_name"].(string)
			typeStatus, _ := col["type_status"].(string)
			typeClass, _ := col["type_class"].(string)
			cKey := strings.ToLower(strings.TrimSpace(colName))
			tc := strings.ToLower(strings.TrimSpace(typeClass))
			if cKey == "" || tc == "" || tc == "other" || strings.EqualFold(typeStatus, "unknown") {
				return
			}
			if tableKey != "" {
				idx.qualified[tableKey+"\x00"+cKey] = tc
			}
			if idx.ambiguous[cKey] {
				return
			}
			if prev, exists := idx.unqualified[cKey]; exists && prev != tc {
				delete(idx.unqualified, cKey)
				idx.ambiguous[cKey] = true
				return
			}
			idx.unqualified[cKey] = tc
		})
	}
	return idx
}

func iterateMetadataColumns(raw any, fn func(map[string]any)) {
	switch cols := raw.(type) {
	case []map[string]any:
		for _, c := range cols {
			if c != nil {
				fn(c)
			}
		}
	case []any:
		for _, item := range cols {
			if c, ok := item.(map[string]any); ok && c != nil {
				fn(c)
			}
		}
	}
}

func (idx whereColumnTypeIndex) empty() bool {
	return len(idx.qualified) == 0 && len(idx.unqualified) == 0
}

func (idx whereColumnTypeIndex) resolve(ref colRefIdent, groupTables []string) (string, bool) {
	if idx.empty() || ref.column == "" {
		return "", false
	}
	if ref.qualifier != "" {
		if tc, ok := idx.qualified[ref.qualifier+"\x00"+ref.column]; ok {
			return tc, true
		}
	}
	if len(groupTables) == 1 {
		if tc, ok := idx.qualified[groupTables[0]+"\x00"+ref.column]; ok {
			return tc, true
		}
	} else if len(groupTables) > 1 {
		resolved := ""
		for _, tbl := range groupTables {
			tc, ok := idx.qualified[tbl+"\x00"+ref.column]
			if !ok {
				continue
			}
			if resolved != "" && resolved != tc {
				return "", false
			}
			resolved = tc
		}
		if resolved != "" {
			return resolved, true
		}
	}
	if tc, ok := idx.unqualified[ref.column]; ok {
		return tc, true
	}
	return "", false
}

func groupTableNames(g provider.AnonymizedGroup) []string {
	if len(g.Objects) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(g.Objects))
	out := make([]string, 0, len(g.Objects))
	for _, obj := range g.Objects {
		if obj.Kind != "table" || strings.TrimSpace(obj.Token) == "" {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(obj.Token))
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

func analyzeWhereImplicitTypeConversion(
	g provider.AnonymizedGroup,
	colTypes whereColumnTypeIndex,
	engine string,
) (hasViolation bool, pgUnknownLiteralOnly bool) {
	if colTypes.empty() || strings.TrimSpace(g.RepresentativeAnonymizedSQL) == "" {
		return false, false
	}
	lex, err := fingerprint.Tokenize([]byte(g.RepresentativeAnonymizedSQL), typeConvDialectFlags)
	if err != nil || len(lex.Tokens) == 0 {
		return false, false
	}
	whereToks, ok := extractTopLevelWhereTokens(lex.Tokens)
	if !ok || len(whereToks) == 0 {
		return false, false
	}
	preds := splitWherePredicates(whereToks)
	if len(preds) == 0 {
		return false, false
	}
	tables := groupTableNames(g)
	isPG := engine == "postgresql"
	allSimple := true
	sawPGUnknownLit := false

	for _, pred := range preds {
		if hasExplicitWhereCastOnColumn(pred, colTypes, tables) {
			hasViolation = true
			continue
		}
		viol, pgUnknown, simple := evalWherePredicate(pred, colTypes, tables, isPG)
		if viol {
			hasViolation = true
		}
		if pgUnknown {
			sawPGUnknownLit = true
		}
		if !simple {
			allSimple = false
		}
	}
	if !hasViolation && isPG && allSimple && sawPGUnknownLit {
		pgUnknownLiteralOnly = true
	}
	return hasViolation, pgUnknownLiteralOnly
}

func extractTopLevelWhereTokens(toks []fingerprint.Token) ([]fingerprint.Token, bool) {
	depth := 0
	start := -1
	for i, tok := range toks {
		switch {
		case tok.IsPunct("("):
			depth++
			continue
		case tok.IsPunct(")"):
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && tok.IsWord("where") {
			start = i + 1
			break
		}
	}
	if start < 0 || start >= len(toks) {
		return nil, false
	}
	end := len(toks)
	depth = 0
	for i := start; i < len(toks); i++ {
		tok := toks[i]
		switch {
		case tok.IsPunct("("):
			if i+1 < len(toks) && (toks[i+1].IsWord("select") || toks[i+1].IsWord("with")) {
				return nil, false
			}
			depth++
			continue
		case tok.IsPunct(")"):
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && (tok.IsPunct(";") || isWhereClauseStopWord(tok)) {
			end = i
			break
		}
	}
	if end <= start {
		return nil, false
	}
	return toks[start:end], true
}

func isWhereClauseStopWord(tok fingerprint.Token) bool {
	if tok.Kind != fingerprint.TokWord {
		return false
	}
	switch tok.Text {
	case "group", "order", "having", "limit", "offset", "returning", "for", "union", "intersect", "except", "window":
		return true
	}
	return false
}

func splitWherePredicates(toks []fingerprint.Token) [][]fingerprint.Token {
	toks = unwrapBalancedParens(toks)
	if len(toks) == 0 {
		return nil
	}
	var out [][]fingerprint.Token
	depth := 0
	start := 0
	for i, tok := range toks {
		switch {
		case tok.IsPunct("("):
			depth++
		case tok.IsPunct(")"):
			if depth > 0 {
				depth--
			}
		case depth == 0 && (tok.IsWord("and") || tok.IsWord("or")):
			out = append(out, splitWherePredicates(toks[start:i])...)
			start = i + 1
		}
	}
	if start < len(toks) {
		tail := unwrapBalancedParens(toks[start:])
		if len(tail) == len(toks) {
			out = append(out, tail)
		} else if len(tail) > 0 {
			out = append(out, splitWherePredicates(tail)...)
		}
	}
	return out
}

func unwrapBalancedParens(toks []fingerprint.Token) []fingerprint.Token {
	for len(toks) >= 2 && toks[0].IsPunct("(") && toks[len(toks)-1].IsPunct(")") {
		depth := 0
		closesAtEnd := true
		for i, tok := range toks {
			if tok.IsPunct("(") {
				depth++
			} else if tok.IsPunct(")") {
				depth--
				if depth == 0 && i < len(toks)-1 {
					closesAtEnd = false
					break
				}
			}
		}
		if !closesAtEnd || depth != 0 {
			break
		}
		toks = toks[1 : len(toks)-1]
	}
	return toks
}

func findCastAsPosition(pred []fingerprint.Token, openPos int) int {
	depth := 1
	for j := openPos + 1; j < len(pred) && depth > 0; j++ {
		switch {
		case pred[j].IsPunct("("):
			depth++
		case pred[j].IsPunct(")"):
			depth--
		case depth == 1 && pred[j].IsWord("as"):
			return j
		}
	}
	return -1
}

func whereTokensResolveColumn(
	toks []fingerprint.Token,
	colTypes whereColumnTypeIndex,
	tables []string,
	fromTrailing bool,
) bool {
	var (
		ref colRefIdent
		ok  bool
	)
	if fromTrailing {
		ref, ok = trailingColRef(toks)
	} else {
		ref, ok = parseColumnRef(toks)
	}
	if !ok {
		return false
	}
	_, resolved := colTypes.resolve(ref, tables)
	return resolved
}

func hasExplicitWhereCastOnColumn(
	pred []fingerprint.Token,
	colTypes whereColumnTypeIndex,
	tables []string,
) bool {
	for i := 1; i < len(pred); i++ {
		if pred[i].IsPunct("::") && whereTokensResolveColumn(pred[:i], colTypes, tables, true) {
			return true
		}
		if pred[i-1].IsWord("cast") && pred[i].IsPunct("(") {
			asPos := findCastAsPosition(pred, i)
			if asPos > i+1 && whereTokensResolveColumn(pred[i+1:asPos], colTypes, tables, false) {
				return true
			}
		}
	}
	return false
}

func evalWherePredicate(
	pred []fingerprint.Token,
	colTypes whereColumnTypeIndex,
	tables []string,
	isPG bool,
) (violation, pgUnknownLit, simple bool) {
	if isHarmLessNullCheck(pred, colTypes, tables) {
		return false, false, true
	}
	if col, listStart, ok := parseInPredicate(pred); ok {
		tc, resolved := colTypes.resolve(col, tables)
		if !resolved {
			return false, false, false
		}
		return evalInLiterals(pred[listStart+1:len(pred)-1], tc, isPG)
	}
	cmpIdx := -1
	depth := 0
	for i, tok := range pred {
		if tok.IsPunct("(") {
			depth++
			continue
		}
		if tok.IsPunct(")") {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && isComparisonPunct(tok) {
			if cmpIdx >= 0 {
				return false, false, false
			}
			cmpIdx = i
		}
	}
	if cmpIdx <= 0 || cmpIdx >= len(pred)-1 {
		return false, false, false
	}
	lhs, rhs := pred[:cmpIdx], pred[cmpIdx+1:]
	if ref, ok := parseColumnRef(lhs); ok {
		if lk := parseSimpleLiteral(rhs); lk != litNone {
			return checkColumnVsLiteral(ref, lk, colTypes, tables, isPG)
		}
		return false, false, false
	}
	if ref, ok := parseColumnRef(rhs); ok {
		if lk := parseSimpleLiteral(lhs); lk != litNone {
			return checkColumnVsLiteral(ref, lk, colTypes, tables, isPG)
		}
		return false, false, false
	}
	return false, false, false
}

func checkColumnVsLiteral(
	ref colRefIdent,
	lk litKind,
	colTypes whereColumnTypeIndex,
	tables []string,
	isPG bool,
) (violation, pgUnknownLit, simple bool) {
	tc, resolved := colTypes.resolve(ref, tables)
	if !resolved {
		return false, false, false
	}
	viol, pgUnk := classifyColumnLiteralPair(tc, lk, isPG)
	return viol, pgUnk, true
}

func classifyColumnLiteralPair(tc string, lk litKind, isPG bool) (violation, pgUnknownLit bool) {
	switch tc {
	case "string":
		if lk == litNumber {
			return true, false
		}
	case "integer", "decimal":
		if lk == litString {
			if isPG {
				return false, true
			}
			return true, false
		}
	case "temporal", "uuid", "boolean":
		if isPG && lk == litString {
			return false, true
		}
	}
	return false, false
}

func isHarmLessNullCheck(pred []fingerprint.Token, colTypes whereColumnTypeIndex, tables []string) bool {
	n := len(pred)
	if n < 3 {
		return false
	}
	end := n
	if pred[end-1].IsWord("null") {
		end--
	} else if end >= 2 && pred[end-2].IsPunct(":") && pred[end-1].IsWord("null") {
		end -= 2
	} else {
		return false
	}
	if end >= 1 && pred[end-1].IsWord("not") {
		end--
	}
	if end < 2 || !pred[end-1].IsWord("is") {
		return false
	}
	ref, ok := parseColumnRef(pred[:end-1])
	if !ok {
		return false
	}
	_, resolved := colTypes.resolve(ref, tables)
	return resolved
}

func parseInPredicate(pred []fingerprint.Token) (colRefIdent, int, bool) {
	n := len(pred)
	if n < 4 || !pred[n-1].IsPunct(")") {
		return colRefIdent{}, -1, false
	}
	inIdx := -1
	depth := 0
	for i, tok := range pred {
		if tok.IsPunct("(") {
			depth++
		} else if tok.IsPunct(")") && depth > 0 {
			depth--
		} else if depth == 0 && tok.IsWord("in") {
			inIdx = i
			break
		}
	}
	if inIdx <= 0 || inIdx+2 >= n || !pred[inIdx+1].IsPunct("(") {
		return colRefIdent{}, -1, false
	}
	lhsEnd := inIdx
	if pred[lhsEnd-1].IsWord("not") {
		lhsEnd--
	}
	ref, ok := parseColumnRef(pred[:lhsEnd])
	if !ok {
		return colRefIdent{}, -1, false
	}
	return ref, inIdx + 1, true
}

func evalInLiterals(items []fingerprint.Token, tc string, isPG bool) (violation, pgUnknownLit, simple bool) {
	if len(items) == 0 {
		return false, false, false
	}
	simple = true
	start := 0
	for i := 0; i <= len(items); i++ {
		if i < len(items) && !items[i].IsPunct(",") {
			continue
		}
		lk := parseSimpleLiteral(stripCollapsedInCount(items[start:i]))
		if lk == litNone {
			simple = false
		} else {
			v, p := classifyColumnLiteralPair(tc, lk, isPG)
			if v {
				violation = true
			}
			if p {
				pgUnknownLit = true
			}
		}
		start = i + 1
	}
	return violation, pgUnknownLit, simple
}

func isComparisonPunct(tok fingerprint.Token) bool {
	if tok.Kind != fingerprint.TokPunct {
		return false
	}
	switch tok.Text {
	case "=", "==", "!=", "<>", "<", "<=", ">", ">=", "<=>":
		return true
	}
	return false
}

func stripCollapsedInCount(toks []fingerprint.Token) []fingerprint.Token {
	if len(toks) == 5 && toks[0].IsPunct(":") && toks[2].IsPunct("[") &&
		toks[3].Kind == fingerprint.TokNumber && toks[4].IsPunct("]") {
		return toks[:2]
	}
	return toks
}

func parseSimpleLiteral(toks []fingerprint.Token) litKind {
	if len(toks) == 0 {
		return litNone
	}
	if len(toks) == 1 && toks[0].Kind == fingerprint.TokString {
		return litString
	}
	if len(toks) == 2 && toks[0].IsPunct(":") {
		switch {
		case toks[1].IsWord("string"), toks[1].IsWord("str"),
			toks[1].IsWord("date"), toks[1].IsWord("timestamp"), toks[1].IsWord("uuid"):
			return litString
		}
	}
	start := 0
	if toks[0].IsPunct("+") || toks[0].IsPunct("-") {
		start = 1
	}
	rest := toks[start:]
	if len(rest) == 1 && rest[0].Kind == fingerprint.TokNumber {
		return litNumber
	}
	if len(rest) == 2 && rest[0].IsPunct(":") {
		switch {
		case rest[1].IsWord("number"), rest[1].IsWord("num"),
			rest[1].IsWord("int"), rest[1].IsWord("decimal"):
			return litNumber
		}
	}
	return litNone
}

func parseColumnRef(toks []fingerprint.Token) (colRefIdent, bool) {
	switch len(toks) {
	case 1:
		name, ok := identTokenLower(toks[0], false)
		if !ok {
			return colRefIdent{}, false
		}
		return colRefIdent{column: name}, true
	case 3:
		if !toks[1].IsPunct(".") {
			return colRefIdent{}, false
		}
		q, ok1 := identTokenLower(toks[0], true)
		c, ok2 := identTokenLower(toks[2], true)
		if !ok1 || !ok2 {
			return colRefIdent{}, false
		}
		return colRefIdent{qualifier: q, column: c}, true
	case 5:
		if !toks[1].IsPunct(".") || !toks[3].IsPunct(".") {
			return colRefIdent{}, false
		}
		if _, ok := identTokenLower(toks[0], true); !ok {
			return colRefIdent{}, false
		}
		q, ok1 := identTokenLower(toks[2], true)
		c, ok2 := identTokenLower(toks[4], true)
		if !ok1 || !ok2 {
			return colRefIdent{}, false
		}
		return colRefIdent{qualifier: q, column: c}, true
	default:
		return colRefIdent{}, false
	}
}

func trailingColRef(toks []fingerprint.Token) (colRefIdent, bool) {
	for _, n := range []int{5, 3, 1} {
		if len(toks) >= n {
			if ref, ok := parseColumnRef(toks[len(toks)-n:]); ok {
				return ref, true
			}
		}
	}
	return colRefIdent{}, false
}

func identTokenLower(tok fingerprint.Token, allowReserved bool) (string, bool) {
	switch tok.Kind {
	case fingerprint.TokQuotedIdent:
		s := strings.ToLower(strings.TrimSpace(tok.Text))
		return s, s != ""
	case fingerprint.TokWord:
		if _, isLit := fingerprint.ClassifyWordLiteral(tok.Text); isLit {
			return "", false
		}
		if !allowReserved {
			switch tok.Text {
			case "current_date", "current_time", "current_timestamp", "localtime", "localtimestamp":
				return "", false
			}
		}
		return strings.ToLower(tok.Text), tok.Text != ""
	default:
		return "", false
	}
}

// prunePGUnknownLiteralFalsePositives drops PostgreSQL false-positive built-in
// findings in two deterministically proven cases:
//  1. builtin.ddl-implicit-type-conversion when observed schema_metadata proves all
//     WHERE predicates compare compatible types against PG unknown single-quoted
//     string literals without casts or string-vs-number comparisons.
//  2. builtin.ddl-require-table-comment / builtin.ddl-require-column-comments when
//     companion COMMENT ON TABLE/COLUMN statements prove full comment coverage.
func prunePGUnknownLiteralFalsePositives(
	out *stageOutcome,
	groups []provider.AnonymizedGroup,
	evidence []provider.NormalizedEvidenceRef,
	stageEngine string,
) int {
	return pruneDeterministicBuiltinFalsePositives(out, nil, groups, evidence, stageEngine)
}

func deterministicGuardPassedSummary(locale string) string {
	if locale == "en-US" {
		return "Pre-review completed against verified metadata and enabled rules; no violations found."
	}
	return "\u5df2\u7ed3\u5408\u6838\u9a8c\u5143\u6570\u636e\u4e0e\u5df2\u542f\u7528\u89c4\u5219\u5b8c\u6210\u9884\u5ba1\uff0c\u672a\u53d1\u73b0\u8fdd\u89c4\u9879\u3002"
}
