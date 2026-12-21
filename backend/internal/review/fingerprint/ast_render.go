package fingerprint

import (
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

const maxASTWalkDepth = 64

type annotatedPart struct {
	id   astIdent
	kind privacy.IdentifierKind
	ns   string
}

// tokenAnnotator maps official AST nodes onto token indices in lex.Tokens
// without re-lexing or modifying the original token slice.
type tokenAnnotator struct {
	toks        []Token
	offsetShift int
	byStart     map[int]int
	roles       []idRole
	keepRaw     []bool
	specials    []specialSpan
	inSizes     []int
	tupleCount  int
	features    []string
	featureSeen map[string]bool
	usedInOpen  map[int]bool
	usedWords   map[int]bool
	depth       int
	tooDeep     bool
}

func newTokenAnnotator(toks []Token, offsetShift int) *tokenAnnotator {
	byStart := make(map[int]int, len(toks))
	for i, tok := range toks {
		if _, exists := byStart[tok.Start]; !exists {
			byStart[tok.Start] = i
		}
	}
	return &tokenAnnotator{
		toks:        toks,
		offsetShift: offsetShift,
		byStart:     byStart,
		roles:       make([]idRole, len(toks)),
		keepRaw:     make([]bool, len(toks)),
	}
}

func (a *tokenAnnotator) enterDepth() bool {
	a.depth++
	if a.depth > maxASTWalkDepth {
		a.tooDeep = true
		return false
	}
	return true
}

func (a *tokenAnnotator) leaveDepth() {
	if a.depth > 0 {
		a.depth--
	}
}

func (a *tokenAnnotator) tokIdxAtByte(bytePos int) (int, bool) {
	if bytePos < 0 {
		return -1, false
	}
	idx, ok := a.byStart[bytePos+a.offsetShift]
	return idx, ok
}

func (a *tokenAnnotator) setRole(idx int, role idRole) {
	if idx < 0 || idx >= len(a.roles) || role.kind == "" || role.name == "" {
		return
	}
	if a.roles[idx].kind == "" || role.kind != privacy.KindGeneric {
		a.roles[idx] = role
	}
}

func (a *tokenAnnotator) pinKeepRawAt(idx int) {
	if idx < 0 || idx >= len(a.keepRaw) {
		return
	}
	if a.toks[idx].Kind == TokWord {
		a.keepRaw[idx] = true
	}
}

func (a *tokenAnnotator) addFeature(f string) {
	if f == "" {
		return
	}
	if a.featureSeen == nil {
		a.featureSeen = map[string]bool{}
	}
	if a.featureSeen[f] {
		return
	}
	a.featureSeen[f] = true
	a.features = append(a.features, f)
}

func (a *tokenAnnotator) matchesIdent(idx int, id astIdent) bool {
	if idx < 0 || idx >= len(a.toks) || id.Name == "" {
		return false
	}
	tok := a.toks[idx]
	if tok.Kind == TokQuotedIdent {
		return tok.Text == id.Name
	}
	return tok.Kind == TokWord && strings.EqualFold(tok.Text, id.Name)
}

func (a *tokenAnnotator) tokIdent(idx int, fallback string) astIdent {
	if idx >= 0 && idx < len(a.toks) {
		tok := a.toks[idx]
		if tok.Kind == TokQuotedIdent {
			return astIdent{Name: tok.Text, Quoted: true}
		}
		if tok.Kind == TokWord {
			return astIdent{Name: tok.Literal, Quoted: false}
		}
	}
	return astIdent{Name: fallback}
}

func (a *tokenAnnotator) pinIdentAt(bytePos int, id astIdent, kind privacy.IdentifierKind, ns string) int {
	idx, ok := a.tokIdxAtByte(bytePos)
	if !ok || !a.matchesIdent(idx, id) {
		return -1
	}
	actual := a.tokIdent(idx, id.Name)
	a.setRole(idx, idRole{kind: kind, name: actual.Name, quoted: actual.Quoted, namespace: ns})
	return idx
}

func (a *tokenAnnotator) pinChainAt(bytePos int, parts []annotatedPart, fallbackStart int) (int, int) {
	if len(parts) == 0 {
		return fallbackStart, fallbackStart
	}
	if idx, ok := a.tokIdxAtByte(bytePos); ok {
		if a.matchPartsAt(idx, parts) {
			a.applyPartsAt(idx, parts)
			return idx, idx + len(parts)*2 - 1
		}
	}
	return a.pinChainFrom(fallbackStart, parts)
}

func (a *tokenAnnotator) pinChainFrom(start int, parts []annotatedPart) (int, int) {
	if len(parts) == 0 {
		return start, start
	}
	if start < 0 {
		start = 0
	}
	for i := start; i < len(a.toks); i++ {
		if a.roles[i].kind != "" {
			continue
		}
		if a.matchPartsAt(i, parts) {
			a.applyPartsAt(i, parts)
			return i, i + len(parts)*2 - 1
		}
	}
	return -1, start
}

func (a *tokenAnnotator) matchPartsAt(start int, parts []annotatedPart) bool {
	cur := start
	for i, p := range parts {
		if i > 0 {
			if cur >= len(a.toks) || !a.toks[cur].IsPunct(".") {
				return false
			}
			cur++
		}
		if !a.matchesIdent(cur, p.id) {
			return false
		}
		cur++
	}
	return true
}

func (a *tokenAnnotator) applyPartsAt(start int, parts []annotatedPart) {
	cur := start
	for i, p := range parts {
		if i > 0 {
			cur++ // '.'
		}
		actual := a.tokIdent(cur, p.id.Name)
		a.setRole(cur, idRole{kind: p.kind, name: actual.Name, quoted: actual.Quoted, namespace: p.ns})
		cur++
	}
}

func (a *tokenAnnotator) pinChainGenericAt(bytePos int, names []string, fallbackStart int) (int, int) {
	parts := make([]annotatedPart, 0, len(names))
	for _, n := range names {
		if n != "" {
			parts = append(parts, annotatedPart{id: astIdent{Name: n}, kind: privacy.KindGeneric})
		}
	}
	return a.pinChainAt(bytePos, parts, fallbackStart)
}

func (a *tokenAnnotator) pinTableChainAt(bytePos int, tbl astTableIdent, fallbackStart int) (int, int) {
	if tbl.Name.Name == "" {
		return -1, fallbackStart
	}
	kind := privacy.KindTable
	if tbl.isVirtual() {
		kind = privacy.KindCTE
	}
	var parts []annotatedPart
	if tbl.Schema.Name != "" {
		parts = append(parts, annotatedPart{id: tbl.Schema, kind: privacy.KindSchema})
	}
	parts = append(parts, annotatedPart{id: tbl.Name, kind: kind, ns: tbl.Namespace})
	return a.pinChainAt(bytePos, parts, fallbackStart)
}

func (a *tokenAnnotator) pinAliasAfter(afterIdx int, alias astIdent, colAliases []astIdent) int {
	cur := afterIdx
	if cur < 0 {
		return afterIdx
	}
	if alias.Name != "" {
		if cur < len(a.toks) && a.toks[cur].IsWord("as") {
			cur++
		}
		if cur < len(a.toks) && a.matchesIdent(cur, alias) {
			actual := a.tokIdent(cur, alias.Name)
			a.setRole(cur, idRole{kind: privacy.KindAlias, name: actual.Name, quoted: actual.Quoted})
			cur++
		}
	}
	if len(colAliases) > 0 && cur < len(a.toks) && a.toks[cur].IsPunct("(") {
		closeIdx := matchingParen(a.toks, cur)
		if closeIdx > cur {
			idx := cur + 1
			for _, c := range colAliases {
				for idx < closeIdx && a.toks[idx].IsPunct(",") {
					idx++
				}
				if idx < closeIdx && a.matchesIdent(idx, c) {
					actual := a.tokIdent(idx, c.Name)
					a.setRole(idx, idRole{kind: privacy.KindAlias, name: actual.Name, quoted: actual.Quoted})
					idx++
				}
			}
			cur = closeIdx + 1
		}
	}
	return cur
}

func (a *tokenAnnotator) pinSelectAliasInSpan(start, end int, alias astIdent) {
	if alias.Name == "" || start < 0 || end <= start {
		return
	}
	if end > len(a.toks) {
		end = len(a.toks)
	}
	for i := end - 1; i >= start; i-- {
		if a.toks[i].IsPunct(")") || a.toks[i].IsPunct("(") {
			break
		}
		if a.matchesIdent(i, alias) {
			actual := a.tokIdent(i, alias.Name)
			a.setRole(i, idRole{kind: privacy.KindAlias, name: actual.Name, quoted: actual.Quoted})
			return
		}
	}
}

func (a *tokenAnnotator) pinControlledTypeAt(idx int) int {
	if idx < 0 || idx >= len(a.toks) || a.toks[idx].Kind != TokWord || !isTypeWord(a.toks[idx].Text) {
		return idx
	}
	first := a.toks[idx].Text
	a.pinKeepRawAt(idx)
	cur := idx + 1
	if cur < len(a.toks) && a.toks[cur].Kind == TokWord && (a.toks[cur].Text == "precision" || a.toks[cur].Text == "varying") {
		a.pinKeepRawAt(cur)
		cur++
	}
	if cur < len(a.toks) && a.toks[cur].IsPunct("(") {
		if closeIdx := matchingParen(a.toks, cur); closeIdx > cur {
			cur = closeIdx + 1
		}
	}
	if (first == "timestamp" || first == "time") &&
		cur+2 < len(a.toks) &&
		(a.toks[cur].IsWord("with") || a.toks[cur].IsWord("without")) &&
		a.toks[cur+1].IsWord("time") && a.toks[cur+2].IsWord("zone") {
		// Advance without keepRaw so columns named "time"/"zone" never trip AssertNoLeak.
		cur += 3
	}
	return cur
}

func (a *tokenAnnotator) findWordFrom(start int, word string) int {
	if start < 0 {
		start = 0
	}
	depth := 0
	for i := start; i < len(a.toks); i++ {
		if a.toks[i].IsPunct("(") {
			depth++
			continue
		}
		if a.toks[i].IsPunct(")") {
			if depth == 0 {
				return -1
			}
			depth--
			continue
		}
		if depth == 0 && a.toks[i].IsWord(word) {
			return i
		}
	}
	return -1
}

func (a *tokenAnnotator) findWordAnywhere(start int, word string) int {
	if start < 0 {
		start = 0
	}
	for i := start; i < len(a.toks); i++ {
		if a.toks[i].IsWord(word) {
			return i
		}
	}
	return -1
}

func (a *tokenAnnotator) markSpecialInListAt(inIdx, count int) bool {
	if inIdx < 0 || inIdx >= len(a.toks) || count <= 0 {
		return false
	}
	openIdx := inIdx
	if a.toks[openIdx].IsWord("in") {
		openIdx++
	}
	if openIdx >= len(a.toks) || !a.toks[openIdx].IsPunct("(") {
		return false
	}
	if a.usedInOpen != nil && a.usedInOpen[openIdx] {
		return false
	}
	closeIdx := matchingParen(a.toks, openIdx)
	if closeIdx <= openIdx+1 {
		return false
	}
	if !isLiteralOnlyList(a.toks, openIdx+1, closeIdx) {
		return false
	}
	if a.usedInOpen == nil {
		a.usedInOpen = map[int]bool{}
	}
	a.usedInOpen[openIdx] = true
	a.specials = append(a.specials, specialSpan{
		kind:     specialInList,
		tokStart: openIdx,
		tokEnd:   closeIdx + 1,
		count:    count,
	})
	a.inSizes = append(a.inSizes, count)
	return true
}

func (a *tokenAnnotator) findUnusedWordFrom(start int, word string) int {
	for i := max(0, start); i < len(a.toks); i++ {
		if a.toks[i].IsWord(word) && (a.usedWords == nil || !a.usedWords[i]) {
			if a.usedWords == nil {
				a.usedWords = map[int]bool{}
			}
			a.usedWords[i] = true
			return i
		}
	}
	return -1
}

// findInKeywordAfterExpr locates the IN keyword following an expression starting at exprStart.
// If the expression begins with '(' it skips over that balanced group first so nested IN clauses inside a subquery LHS are not re-matched.
func (a *tokenAnnotator) findInKeywordAfterExpr(exprStart int) int {
	cur := max(0, exprStart)
	if cur < len(a.toks) && a.toks[cur].IsPunct("(") {
		if closeIdx := matchingParen(a.toks, cur); closeIdx > cur {
			cur = closeIdx + 1
		}
	}
	return a.findWordFrom(cur, "in")
}

func isLiteralOnlyList(toks []Token, start, end int) bool {
	if start >= end {
		return false
	}
	expectItem := true
	for i := start; i < end; i++ {
		t := toks[i]
		if expectItem {
			if (t.IsPunct("-") || t.IsPunct("+")) && i+1 < end && toks[i+1].Kind == TokNumber {
				i++
				expectItem = false
				continue
			}
			if _, ok := LiteralTypeOf(t); !ok {
				return false
			}
			expectItem = false
			continue
		}
		if !t.IsPunct(",") {
			return false
		}
		expectItem = true
	}
	return !expectItem
}

func (a *tokenAnnotator) markSpecialValuesTuplesFrom(start, tupleCount int) int {
	if tupleCount <= 0 {
		return start
	}
	valIdx := -1
	depth := 0
	for i := max(0, start); i < len(a.toks); i++ {
		if a.toks[i].IsPunct("(") {
			depth++
			continue
		}
		if a.toks[i].IsPunct(")") {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 0 && a.roles[i].kind == "" && (a.toks[i].IsWord("values") || a.toks[i].IsWord("value")) {
			valIdx = i
			break
		}
	}
	if valIdx < 0 || valIdx+1 >= len(a.toks) || !a.toks[valIdx+1].IsPunct("(") {
		return start
	}
	firstOpen := valIdx + 1
	cur := firstOpen
	lastClose := -1
	counted := 0
	for counted < tupleCount && cur < len(a.toks) && a.toks[cur].IsPunct("(") {
		closeIdx := matchingParen(a.toks, cur)
		if closeIdx < 0 {
			return start
		}
		lastClose = closeIdx
		counted++
		cur = closeIdx + 1
		if counted < tupleCount && cur < len(a.toks) && a.toks[cur].IsPunct(",") {
			cur++
		}
	}
	if counted == 0 || lastClose < 0 {
		return start
	}
	a.specials = append(a.specials, specialSpan{
		kind:     specialValuesTuples,
		tokStart: firstOpen,
		tokEnd:   lastClose + 1,
		count:    counted,
	})
	a.tupleCount += counted
	return lastClose + 1
}

func (a *tokenAnnotator) markSpecialLimitCommaFrom(start int) {
	limitIdx := a.findWordFrom(start, "limit")
	if limitIdx < 0 || limitIdx+3 >= len(a.toks) {
		return
	}
	offTok, commaTok, cntTok := a.toks[limitIdx+1], a.toks[limitIdx+2], a.toks[limitIdx+3]
	_, offOK := LiteralTypeOf(offTok)
	_, cntOK := LiteralTypeOf(cntTok)
	if !offOK || !commaTok.IsPunct(",") || !cntOK {
		return
	}
	a.specials = append(a.specials, specialSpan{
		kind:     specialLimitComma,
		tokStart: limitIdx + 1,
		tokEnd:   limitIdx + 4,
	})
}

func (a *tokenAnnotator) markControlledOptionSpan(start, end int) {
	start = max(start, 0)
	if end > len(a.toks) {
		end = len(a.toks)
	}
	for i := start; i < end; i++ {
		if a.toks[i].Kind == TokWord {
			a.markControlledOptionAt(i, end)
		}
	}
}

func (a *tokenAnnotator) markControlledOptionAt(i, end int) {
	switch a.toks[i].Text {
	case "engine":
		a.pinControlledVal(i+1, end, true, isControlledStorageEngine)
	case "charset":
		a.pinControlledVal(i+1, end, true, isControlledCharset)
	case "character":
		if i+1 < end && a.toks[i+1].IsWord("set") {
			a.pinControlledVal(i+2, end, true, isControlledCharset)
		}
	case "collate":
		a.pinControlledVal(i+1, end, true, isControlledCollation)
	case "using":
		a.pinControlledVal(i+1, end, false, isControlledIndexMethod)
	case "partition":
		a.markPartitionByAt(i, end)
	}
}

func (a *tokenAnnotator) pinControlledVal(i, end int, optEq bool, check func(string) bool) {
	valIdx := i
	if optEq {
		valIdx = skipOptionalEq(a.toks, i, end)
	}
	if valIdx < end && a.toks[valIdx].Kind == TokWord && check(a.toks[valIdx].Text) {
		a.pinKeepRawAt(valIdx)
	}
}

func (a *tokenAnnotator) markPartitionByAt(i, end int) {
	if i+1 >= end || !a.toks[i+1].IsWord("by") {
		return
	}
	a.pinKeepRawAt(i)
	a.pinKeepRawAt(i + 1)
	cur := i + 2
	if cur < end && a.toks[cur].IsWord("linear") {
		cur++
	}
	if cur < end && isAnyWord(a.toks[cur], "range", "list", "hash", "key") {
		a.pinKeepRawAt(cur)
		cur++
		if cur < end && a.toks[cur].IsWord("columns") {
			a.pinKeepRawAt(cur)
		}
	}
}

func isAnyWord(tok Token, words ...string) bool {
	if tok.Kind != TokWord {
		return false
	}
	for _, w := range words {
		if tok.Text == w {
			return true
		}
	}
	return false
}

func skipOptionalEq(toks []Token, i, end int) int {
	if i < end && toks[i].IsPunct("=") {
		return i + 1
	}
	return i
}

func matchingParen(toks []Token, openIdx int) int {
	if openIdx < 0 || openIdx >= len(toks) || !toks[openIdx].IsPunct("(") {
		return -1
	}
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].IsPunct("(") {
			depth++
		} else if toks[i].IsPunct(")") {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func topLevelCommaSpans(toks []Token, start, end int) [][2]int {
	if start < 0 {
		start = 0
	}
	if end > len(toks) {
		end = len(toks)
	}
	var spans [][2]int
	depth := 0
	cur := start
	for i := start; i < end; i++ {
		if toks[i].IsPunct("(") {
			depth++
		} else if toks[i].IsPunct(")") && depth > 0 {
			depth--
		} else if depth == 0 && toks[i].IsPunct(",") {
			spans = append(spans, [2]int{cur, i})
			cur = i + 1
		}
	}
	if cur < end {
		spans = append(spans, [2]int{cur, end})
	}
	return spans
}

func (a *tokenAnnotator) markIntervalUnitAt(start int) {
	if start < 0 || start >= len(a.toks) || !a.toks[start].IsWord("interval") {
		return
	}
	cur := start + 1
	if cur < len(a.toks) && (a.toks[cur].IsPunct("+") || a.toks[cur].IsPunct("-")) {
		cur++
	}
	if cur < len(a.toks) {
		if _, ok := LiteralTypeOf(a.toks[cur]); ok {
			cur++
			if cur < len(a.toks) && a.toks[cur].Kind == TokWord && isTimeUnitWord(a.toks[cur].Text) {
				a.pinKeepRawAt(cur)
			}
		}
	}
}

func (a *tokenAnnotator) markAllIntervals() {
	for i := range a.toks {
		if a.toks[i].IsWord("interval") {
			a.markIntervalUnitAt(i)
		}
	}
}

func (a *tokenAnnotator) copyInto(bp *astSemanticBlueprint) {
	if a.tooDeep {
		bp.Supported = false
		bp.MetadataComplete = false
		bp.ValidityComplete = false
		bp.DefinitionsComplete = false
		if bp.Unsupported == "" {
			bp.Unsupported = "parser_fallback"
		}
		return
	}
	bp.Roles = a.roles
	bp.KeepRaw = a.keepRaw
	bp.Specials = a.specials
	bp.InListSizes = a.inSizes
	bp.TupleCount = a.tupleCount
	bp.Features = a.features
}
