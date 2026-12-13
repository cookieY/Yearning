package application

import (
	"encoding/json"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type indexCheckResult uint8

const (
	indexCheckUnknown indexCheckResult = iota
	indexCheckCompliant
	indexCheckViolation
)

func init() {
	deterministicBuiltinSpecs["builtin.dml-require-indexed-where"] = builtinRuleSpec{
		category: "performance",
		match: func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
			return ctx.dmlUnindexedWhere == indexCheckViolation
		},
	}
	deterministicBuiltinSpecs["builtin.ddl-forbid-duplicate-index"] = builtinRuleSpec{
		category: "performance",
		match: func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
			return ctx.ddlDuplicateIndex == indexCheckViolation
		},
	}
}

func recordGroupIndexCompliance(
	byRule map[string]*provenRuleCompliance,
	g provider.AnonymizedGroup,
	op string,
	stageEngine string,
	isCreateIdx bool,
	idxMeta indexMetadataIndex,
) {
	if op == "update" || op == "delete" {
		switch analyzeDMLIndexedWhere(g, op, idxMeta) {
		case indexCheckCompliant:
			byRule["builtin.dml-require-indexed-where"].record(g.GroupID, true)
		case indexCheckViolation:
			byRule["builtin.dml-require-indexed-where"].record(g.GroupID, false)
		default:
			byRule["builtin.dml-require-indexed-where"].markUnprovenCandidate(g.GroupID)
		}
	}
	if isCreateIdx || op == "alter" {
		switch analyzeDDLDuplicateIndex(g, op, stageEngine, idxMeta) {
		case indexCheckCompliant:
			byRule["builtin.ddl-forbid-duplicate-index"].record(g.GroupID, true)
		case indexCheckViolation:
			byRule["builtin.ddl-forbid-duplicate-index"].record(g.GroupID, false)
		default:
			byRule["builtin.ddl-forbid-duplicate-index"].markUnprovenCandidate(g.GroupID)
		}
	}
}

type indexedTableEntry struct {
	columns   []string
	included  []string
	nonUnique bool
	primary   bool
}

type indexMetadataIndex struct {
	bySchemaTable           map[string][]indexedTableEntry
	byTable                 map[string][]indexedTableEntry
	ambiguousTable          map[string]bool
	incompleteBySchemaTable map[string]bool
	incompleteByTable       map[string]bool
}

func splitSchemaTableTokens(schemaTok, tableTok string) (string, string) {
	sk := strings.ToLower(strings.TrimSpace(schemaTok))
	tk := strings.ToLower(strings.TrimSpace(tableTok))
	if sk != "" && strings.HasPrefix(tk, sk+".") {
		tk = tk[len(sk)+1:]
	} else if dot := strings.LastIndex(tk, "."); dot >= 0 {
		if sk == "" {
			sk = tk[:dot]
		}
		tk = tk[dot+1:]
	}
	return sk, tk
}

func lowerStringSlice(raw any) ([]string, bool) {
	switch vals := raw.(type) {
	case []string:
		out := make([]string, 0, len(vals))
		for _, s := range vals {
			trimmed := strings.ToLower(strings.TrimSpace(s))
			if trimmed == "" || trimmed == "__truncated__" {
				return nil, false
			}
			out = append(out, trimmed)
		}
		return out, true
	case []any:
		out := make([]string, 0, len(vals))
		for _, item := range vals {
			s, ok := item.(string)
			trimmed := strings.ToLower(strings.TrimSpace(s))
			if !ok || trimmed == "" || trimmed == "__truncated__" {
				return nil, false
			}
			out = append(out, trimmed)
		}
		return out, true
	case nil:
		return nil, true
	default:
		return nil, false
	}
}

func factPositiveInt(raw any) bool {
	switch n := raw.(type) {
	case int:
		return n > 0
	case int64:
		return n > 0
	case float64:
		return n > 0
	case json.Number:
		v, err := n.Int64()
		return err == nil && v > 0
	default:
		return false
	}
}

func parseIndexMetadataEntries(rawIndexes any) ([]indexedTableEntry, bool) {
	var (
		entries    []indexedTableEntry
		incomplete bool
	)
	iterateMetadataColumns(rawIndexes, func(item map[string]any) {
		if incomplete {
			return
		}
		if item["has_expression"] == true || item["has_prefix"] == true ||
			factPositiveInt(item["expression_count"]) || factPositiveInt(item["prefix_column_count"]) {
			incomplete = true
			return
		}
		cols, okCols := lowerStringSlice(item["columns"])
		inc, okInc := lowerStringSlice(item["included_columns"])
		if !okCols || !okInc || len(cols) == 0 {
			incomplete = true
			return
		}
		nonUnique, _ := item["non_unique"].(bool)
		primary, _ := item["primary"].(bool)
		if primary {
			nonUnique = false
		}
		entries = append(entries, indexedTableEntry{
			columns:   cols,
			included:  inc,
			nonUnique: nonUnique,
			primary:   primary,
		})
	})
	return entries, incomplete
}

func buildIndexMetadataIndex(evidence []provider.NormalizedEvidenceRef) indexMetadataIndex {
	idx := indexMetadataIndex{
		bySchemaTable:           map[string][]indexedTableEntry{},
		byTable:                 map[string][]indexedTableEntry{},
		ambiguousTable:          map[string]bool{},
		incompleteBySchemaTable: map[string]bool{},
		incompleteByTable:       map[string]bool{},
	}
	schemaByTable := map[string]string{}
	for _, ev := range evidence {
		if ev.FactKind != "index_metadata" || ev.Fact == nil {
			continue
		}
		if ex, _ := ev.Fact["existence"].(string); ex != "" && !strings.EqualFold(ex, "present") {
			continue
		}
		sk, tk := splitSchemaTableTokens(stringField(ev.Fact, "schema"), stringField(ev.Fact, "table"))
		if tk == "" {
			continue
		}
		if ev.Fact["metadata_complete"] != true || ev.Fact["truncated"] == true || !metadataFactComplete(ev.Fact) {
			idx.markIncomplete(sk, tk)
			continue
		}
		entries, incomplete := parseIndexMetadataEntries(ev.Fact["indexes"])
		if incomplete {
			idx.markIncomplete(sk, tk)
			continue
		}
		idx.recordEntries(sk, tk, entries, schemaByTable)
	}
	return idx
}

func (idx indexMetadataIndex) recordEntries(sk, tk string, entries []indexedTableEntry, schemaByTable map[string]string) {
	if sk != "" {
		key := sk + "\x00" + tk
		if !idx.incompleteBySchemaTable[key] {
			idx.bySchemaTable[key] = entries
		}
	}
	if idx.ambiguousTable[tk] || idx.incompleteByTable[tk] {
		return
	}
	if prevSk, seen := schemaByTable[tk]; seen {
		if prevSk != sk {
			delete(idx.byTable, tk)
			idx.ambiguousTable[tk] = true
			return
		}
	} else {
		schemaByTable[tk] = sk
	}
	idx.byTable[tk] = entries
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func (idx indexMetadataIndex) markIncomplete(sk, tk string) {
	if sk != "" {
		key := sk + "\x00" + tk
		idx.incompleteBySchemaTable[key] = true
		delete(idx.bySchemaTable, key)
	}
	idx.incompleteByTable[tk] = true
	delete(idx.byTable, tk)
}

func (idx indexMetadataIndex) lookup(obj provider.AnonymizedObjectReference) ([]indexedTableEntry, bool) {
	if obj.Kind != "table" || strings.TrimSpace(obj.Token) == "" {
		return nil, false
	}
	sk, tk := splitSchemaTableTokens(obj.SchemaToken, obj.Token)
	if tk == "" {
		return nil, false
	}
	if sk != "" {
		key := sk + "\x00" + tk
		if idx.incompleteBySchemaTable[key] {
			return nil, false
		}
		entries, ok := idx.bySchemaTable[key]
		return entries, ok
	}
	if idx.incompleteByTable[tk] || idx.ambiguousTable[tk] {
		return nil, false
	}
	entries, ok := idx.byTable[tk]
	return entries, ok
}

func uniqueGroupTableObjects(g provider.AnonymizedGroup) []provider.AnonymizedObjectReference {
	if len(g.Objects) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(g.Objects))
	out := make([]provider.AnonymizedObjectReference, 0, len(g.Objects))
	for _, obj := range g.Objects {
		if obj.Kind != "table" || strings.TrimSpace(obj.Token) == "" {
			continue
		}
		sk, tk := splitSchemaTableTokens(obj.SchemaToken, obj.Token)
		k := sk + "\x00" + tk
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, obj)
	}
	return out
}

func analyzeDMLIndexedWhere(
	g provider.AnonymizedGroup,
	op string,
	idxMeta indexMetadataIndex,
) indexCheckResult {
	if (op != "update" && op != "delete") || statBool(g, "unbounded_mutation") || strings.TrimSpace(g.RepresentativeAnonymizedSQL) == "" {
		return indexCheckUnknown
	}
	tables := uniqueGroupTableObjects(g)
	if len(tables) != 1 {
		return indexCheckUnknown
	}
	tableIndexes, ok := idxMeta.lookup(tables[0])
	if !ok {
		return indexCheckUnknown
	}
	leadingCols := make(map[string]bool, len(tableIndexes))
	for _, ix := range tableIndexes {
		if len(ix.columns) > 0 && ix.columns[0] != "" {
			leadingCols[ix.columns[0]] = true
		}
	}

	lex, err := fingerprint.Tokenize([]byte(g.RepresentativeAnonymizedSQL), typeConvDialectFlags)
	if err != nil || len(lex.Tokens) == 0 {
		return indexCheckUnknown
	}
	whereToks, ok := extractTopLevelWhereTokens(lex.Tokens)
	if !ok || len(whereToks) == 0 {
		return indexCheckUnknown
	}
	preds := splitWherePredicatesRespectingBetween(whereToks)
	if len(preds) == 0 {
		return indexCheckUnknown
	}

	bareCols := make([]colRefIdent, 0, len(preds))
	allUnderstood := true
	for _, pred := range preds {
		cols, understood := extractWherePredicateColumns(pred)
		if !understood {
			allUnderstood = false
		}
		bareCols = append(bareCols, cols...)
	}
	for _, col := range bareCols {
		if leadingCols[col.column] {
			return indexCheckCompliant
		}
	}
	if len(bareCols) > 0 && allUnderstood {
		return indexCheckViolation
	}
	return indexCheckUnknown
}

func splitWherePredicatesRespectingBetween(toks []fingerprint.Token) [][]fingerprint.Token {
	toks = unwrapBalancedParens(toks)
	if len(toks) == 0 {
		return nil
	}
	var out [][]fingerprint.Token
	depth := 0
	start := 0
	pendingBetweenAnd := false
	for i, tok := range toks {
		switch {
		case tok.IsPunct("("):
			depth++
		case tok.IsPunct(")"):
			if depth > 0 {
				depth--
			}
		case depth == 0 && tok.IsWord("between"):
			pendingBetweenAnd = true
		case depth == 0 && tok.IsWord("and"):
			if pendingBetweenAnd {
				pendingBetweenAnd = false
				continue
			}
			out = append(out, splitWherePredicatesRespectingBetween(toks[start:i])...)
			start = i + 1
		case depth == 0 && tok.IsWord("or"):
			pendingBetweenAnd = false
			out = append(out, splitWherePredicatesRespectingBetween(toks[start:i])...)
			start = i + 1
		}
	}
	if start < len(toks) {
		tail := unwrapBalancedParens(toks[start:])
		if len(tail) == len(toks) {
			out = append(out, tail)
		} else if len(tail) > 0 {
			out = append(out, splitWherePredicatesRespectingBetween(tail)...)
		}
	}
	return out
}

func extractWherePredicateColumns(pred []fingerprint.Token) ([]colRefIdent, bool) {
	if len(pred) == 0 {
		return nil, false
	}
	if len(pred) == 1 && (pred[0].IsWord("true") || pred[0].IsWord("false")) {
		return nil, true
	}
	if ref, ok := extractNullOrBoolCheckColumn(pred); ok {
		return []colRefIdent{ref}, true
	}
	if ref, listStart, ok := parseInPredicate(pred); ok {
		inner := pred[listStart+1 : len(pred)-1]
		if len(inner) > 0 && !inner[0].IsWord("select") && !inner[0].IsWord("with") {
			return []colRefIdent{ref}, true
		}
		return nil, false
	}
	if ref, ok := extractBetweenColumn(pred); ok {
		return []colRefIdent{ref}, true
	}
	if ref, ok := extractLikeColumn(pred); ok {
		return []colRefIdent{ref}, true
	}
	return extractComparisonColumns(pred)
}

func extractNullOrBoolCheckColumn(pred []fingerprint.Token) (colRefIdent, bool) {
	n := len(pred)
	if n < 3 {
		return colRefIdent{}, false
	}
	end := n
	switch {
	case pred[end-1].IsWord("null") || pred[end-1].IsWord("true") || pred[end-1].IsWord("false") || pred[end-1].IsWord("unknown"):
		end--
	case end >= 2 && pred[end-2].IsPunct(":") && pred[end-1].IsWord("null"):
		end -= 2
	default:
		return colRefIdent{}, false
	}
	if end >= 1 && pred[end-1].IsWord("not") {
		end--
	}
	if end < 2 || !pred[end-1].IsWord("is") {
		return colRefIdent{}, false
	}
	return parseColumnRef(pred[:end-1])
}

func extractBetweenColumn(pred []fingerprint.Token) (colRefIdent, bool) {
	depth := 0
	betweenIdx := -1
	andIdx := -1
	for i, tok := range pred {
		switch {
		case tok.IsPunct("("):
			depth++
		case tok.IsPunct(")") && depth > 0:
			depth--
		case depth == 0 && tok.IsWord("between") && betweenIdx < 0:
			betweenIdx = i
		case depth == 0 && betweenIdx > 0 && tok.IsWord("and") && andIdx < 0:
			andIdx = i
		}
	}
	if betweenIdx <= 0 || andIdx <= betweenIdx+1 || andIdx >= len(pred)-1 {
		return colRefIdent{}, false
	}
	lhsEnd := betweenIdx
	if pred[lhsEnd-1].IsWord("not") {
		lhsEnd--
	}
	ref, ok := parseColumnRef(pred[:lhsEnd])
	if !ok {
		return colRefIdent{}, false
	}
	if !isSimpleOperand(pred[betweenIdx+1:andIdx]) || !isSimpleOperand(pred[andIdx+1:]) {
		return colRefIdent{}, false
	}
	return ref, true
}

func extractLikeColumn(pred []fingerprint.Token) (colRefIdent, bool) {
	depth := 0
	likeIdx := -1
	escapeIdx := -1
	for i, tok := range pred {
		switch {
		case tok.IsPunct("("):
			depth++
		case tok.IsPunct(")") && depth > 0:
			depth--
		case depth == 0 && (tok.IsWord("like") || tok.IsWord("ilike")) && likeIdx < 0:
			likeIdx = i
		case depth == 0 && likeIdx > 0 && tok.IsWord("escape") && escapeIdx < 0:
			escapeIdx = i
		}
	}
	if likeIdx <= 0 || likeIdx >= len(pred)-1 {
		return colRefIdent{}, false
	}
	lhsEnd := likeIdx
	if pred[lhsEnd-1].IsWord("not") {
		lhsEnd--
	}
	ref, ok := parseColumnRef(pred[:lhsEnd])
	if !ok {
		return colRefIdent{}, false
	}
	rhsEnd := len(pred)
	if escapeIdx > likeIdx {
		if escapeIdx == likeIdx+1 || escapeIdx >= len(pred)-1 || !isSimpleOperand(pred[escapeIdx+1:]) {
			return colRefIdent{}, false
		}
		rhsEnd = escapeIdx
	}
	if !isSimpleOperand(pred[likeIdx+1 : rhsEnd]) {
		return colRefIdent{}, false
	}
	return ref, true
}

func extractComparisonColumns(pred []fingerprint.Token) ([]colRefIdent, bool) {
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
				return nil, false
			}
			cmpIdx = i
		}
	}
	if cmpIdx <= 0 || cmpIdx >= len(pred)-1 {
		return nil, false
	}
	lhs, rhs := pred[:cmpIdx], pred[cmpIdx+1:]
	lCol, lIsCol := parseColumnRef(lhs)
	rCol, rIsCol := parseColumnRef(rhs)
	switch {
	case lIsCol && rIsCol:
		return []colRefIdent{lCol, rCol}, true
	case lIsCol && isSimpleOperand(rhs):
		return []colRefIdent{lCol}, true
	case rIsCol && isSimpleOperand(lhs):
		return []colRefIdent{rCol}, true
	case isSimpleOperand(lhs) && isSimpleOperand(rhs):
		return nil, true
	default:
		return nil, false
	}
}

func isSimpleOperand(toks []fingerprint.Token) bool {
	if len(toks) == 0 {
		return false
	}
	if parseSimpleLiteral(toks) != litNone {
		return true
	}
	if len(toks) == 1 {
		if toks[0].IsPunct("?") {
			return true
		}
		if toks[0].Kind == fingerprint.TokWord {
			switch toks[0].Text {
			case "null", "true", "false", "current_date", "current_time", "current_timestamp", "localtime", "localtimestamp":
				return true
			}
		}
		return false
	}
	if len(toks) == 2 {
		if toks[0].IsPunct("$") && toks[1].Kind == fingerprint.TokNumber {
			return true
		}
		if toks[0].IsPunct(":") && toks[1].Kind == fingerprint.TokWord {
			return true
		}
		if toks[0].Kind == fingerprint.TokWord && toks[1].Kind == fingerprint.TokString {
			return true
		}
		return false
	}
	if len(toks) == 3 {
		if toks[0].Kind == fingerprint.TokString && toks[1].IsPunct("::") && toks[2].Kind == fingerprint.TokWord {
			return true
		}
		if toks[0].Kind == fingerprint.TokWord && toks[1].IsPunct("(") && toks[2].IsPunct(")") {
			return true
		}
	}
	return false
}
