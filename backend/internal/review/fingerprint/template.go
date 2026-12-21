package fingerprint

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

// idRole records the mapper-independent identifier role of a token.
type idRole struct {
	kind      privacy.IdentifierKind
	name      string
	quoted    bool
	namespace string
}

// specialKind is a structural collapse instruction recorded by AST projection.
type specialKind uint8

const (
	specialInList       specialKind = iota // IN (literal list) collapse
	specialValuesTuples                    // VALUES multi-tuple collapse
	specialLimitComma                      // MySQL LIMIT off,cnt -> canonicalized as limit cnt offset off
)

type specialSpan struct {
	kind     specialKind
	tokStart int // apply collapse within token interval [start,end)
	tokEnd   int
	count    int // element/tuple count
}

// renderPlan holds the immutable AST-derived rendering annotations for a token stream.
type renderPlan struct {
	roles      []idRole
	keepRaw    []bool
	specials   []specialSpan
	kind       string
	features   []string
	inSizes    []int
	tupleCount int
}

// kindShort is the short name of a role in the fingerprint sequence.
var kindShort = map[privacy.IdentifierKind]string{
	privacy.KindDatabase:   "db",
	privacy.KindSchema:     "sch",
	privacy.KindTable:      "tbl",
	privacy.KindColumn:     "col",
	privacy.KindIndex:      "idx",
	privacy.KindConstraint: "con",
	privacy.KindAlias:      "al",
	privacy.KindCTE:        "cte",
	privacy.KindGeneric:    "id",
}

// foldPunct folds equivalent surface operators into canonical form (canonicalize_equivalent_surface_syntax).
var foldPunct = map[string]string{
	"!=": "<>", "==": "=", "&&": "and", ":=": "=",
}

// renderState holds shared state for template rendering.
type renderState struct {
	toks     []Token
	roles    []idRole
	keepRaw  []bool
	specials []specialSpan
	// Per-statement role ordinal (deduplicated by lowercase original name for cross-dialect equivalence).
	seq map[string]int
}

func newRenderState(toks []Token, plan renderPlan) *renderState {
	st := &renderState{toks: toks, roles: plan.roles, keepRaw: plan.keepRaw, specials: plan.specials}
	if len(st.roles) < len(toks) {
		roles := make([]idRole, len(toks))
		copy(roles, st.roles)
		st.roles = roles
	}
	if len(st.keepRaw) < len(toks) {
		keep := make([]bool, len(toks))
		copy(keep, st.keepRaw)
		st.keepRaw = keep
	}
	st.seq = map[string]int{}
	return st
}

// roleOrdinal returns the per-statement ordinal for (kind, lowerName), allocating on first appearance.
func (st *renderState) roleOrdinal(kind privacy.IdentifierKind, name string) int {
	key := string(kind) + "\x00" + strings.ToLower(name)
	if n, ok := st.seq[key]; ok {
		return n
	}
	st.seq[key] = len(st.seq) + 1
	return st.seq[key]
}

// specialAt returns the collapse instruction covering token i (start <= i < end), or nil if none.
func (st *renderState) specialAt(i int) *specialSpan {
	for k := range st.specials {
		s := &st.specials[k]
		if i >= s.tokStart && i < s.tokEnd {
			return s
		}
	}
	return nil
}

// CanonicalSequence outputs the canonical fingerprint input sequence:
// role -> per-statement ordinal events, literal -> type events, IN/VALUES cardinality collapsing,
// equivalent surface operator folding, and MySQL LIMIT off,cnt canonicalized as limit cnt offset off.
func (st *renderState) CanonicalSequence() []string {
	out := make([]string, 0, len(st.toks))
	skipUntil := -1
	for i := 0; i < len(st.toks); i++ {
		if i < skipUntil {
			continue
		}
		if s := st.specialAt(i); s != nil {
			switch s.kind {
			case specialInList:
				out = append(out, "g:in")
				skipUntil = s.tokEnd
				continue
			case specialValuesTuples:
				// Retain only the structure of the first tuple and collapse remaining tuples.
				out = append(out, st.toks[i].Text) // '('
				emitted, _ := st.renderTupleInside(i)
				out = append(out, emitted...)
				out = append(out, ")")
				out = append(out, "g:tuples")
				skipUntil = s.tokEnd
				continue
			case specialLimitComma:
				// LIMIT off, cnt -> canonicalized as limit cnt offset off;
				// k:limit was already emitted by the regular token path, so only the count/offset sequence is appended here.
				if s.tokStart+2 < len(st.toks) {
					out = append(out, st.literalEvent(s.tokStart+2))
					out = append(out, "k:offset")
					out = append(out, st.literalEvent(s.tokStart))
				}
				skipUntil = s.tokEnd
				continue
			}
		}
		out = append(out, st.canonicalEvent(i))
	}
	return out
}

// renderTupleInside renders events inside the first VALUES tuple (up to the matching ')').
func (st *renderState) renderTupleInside(openIdx int) ([]string, int) {
	var out []string
	depth := 0
	for i := openIdx; i < len(st.toks); i++ {
		t := st.toks[i]
		if t.IsPunct("(") {
			depth++
			if i > openIdx {
				out = append(out, "(")
			}
			continue
		}
		if t.IsPunct(")") {
			depth--
			if depth == 0 {
				return out, i
			}
			out = append(out, ")")
			continue
		}
		out = append(out, st.canonicalEvent(i))
	}
	return out, len(st.toks)
}

// literalEvent returns the literal event text at position i.
func (st *renderState) literalEvent(i int) string {
	if lt, ok := LiteralTypeOf(st.toks[i]); ok {
		return "l:" + string(lt)
	}
	return "l:?"
}

// canonicalEvent outputs the canonical event at position i.
func (st *renderState) canonicalEvent(i int) string {
	t := st.toks[i]
	if r := st.roles[i]; r.kind != "" {
		return fmt.Sprintf("r:%s:%d", kindShort[r.kind], st.roleOrdinal(r.kind, r.name))
	}
	switch t.Kind {
	case TokString, TokNumber, TokDollarString, TokParam:
		return st.literalEvent(i)
	case TokWord:
		if lt, ok := ClassifyWordLiteral(t.Text); ok {
			return "l:" + string(lt)
		}
		return "k:" + t.Text
	case TokQuotedIdent:
		// Quoted identifiers without a role are treated as generic identifiers (defensive path).
		return fmt.Sprintf("r:%s:%d", kindShort[privacy.KindGeneric], st.roleOrdinal(privacy.KindGeneric, t.Text))
	case TokPunct:
		if folded, ok := foldPunct[t.Text]; ok {
			return "k:" + folded
		}
		return "k:" + t.Text
	}
	return "k:" + t.Text
}

// DialectSequence outputs the dialect fingerprint input: canonical sequence + profile + dialect features + Hint categories.
func (st *renderState) DialectSequence(profile Profile, kind string, features, hints []string) string {
	var b strings.Builder
	b.WriteString(AlgorithmVersion)
	b.WriteString("|profile=")
	b.WriteString(profile.String())
	b.WriteString("|kind=")
	b.WriteString(kind)
	for _, e := range st.CanonicalSequence() {
		b.WriteString("|")
		b.WriteString(e)
	}
	fs := append([]string{}, features...)
	sort.Strings(fs)
	b.WriteString("|features=")
	b.WriteString(strings.Join(fs, ","))
	hs := append([]string{}, hints...)
	sort.Strings(hs)
	b.WriteString("|hints=")
	b.WriteString(strings.Join(hs, ","))
	return b.String()
}

// ExecutionShapeSequence outputs the execution shape fingerprint input:
// canonical structure + cardinality buckets (total parameters, VALUES tuple count, element count per IN list).
func (st *renderState) ExecutionShapeSequence(kind string, paramCount, tupleCount int, inSizes []int) string {
	var b strings.Builder
	b.WriteString(AlgorithmVersion)
	b.WriteString("|kind=")
	b.WriteString(kind)
	for _, e := range st.CanonicalSequence() {
		b.WriteString("|")
		b.WriteString(e)
	}
	b.WriteString("|pcount=")
	b.WriteString(CardinalityBucket(paramCount))
	b.WriteString("|tuples=")
	b.WriteString(CardinalityBucket(tupleCount))
	sizes := append([]int{}, inSizes...)
	sort.Ints(sizes)
	b.WriteString("|in=")
	for i, n := range sizes {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(CardinalityBucket(n))
	}
	return b.String()
}

// RenderAnonymized renders anonymized SQL (the model-visible form).
// Roles -> Run-scoped stable tokens; literals -> typed placeholders; IN/VALUES collapsed to [n];
// comments and full Hint text are omitted; mapping failures propagate errors fail-closed.
func RenderAnonymized(toks []Token, plan renderPlan, mapper *privacy.RunMapper) (string, error) {
	st := newRenderState(toks, plan)
	var parts []string
	skipUntil := -1
	for i := 0; i < len(toks); i++ {
		if i < skipUntil {
			continue
		}
		if s := st.specialAt(i); s != nil {
			emitted, next, err := st.renderSpecialAnon(s, i, mapper)
			if err != nil {
				return "", err
			}
			parts = append(parts, emitted...)
			skipUntil = next
			continue
		}
		ev, err := st.anonEvent(i, mapper)
		if err != nil {
			return "", err
		}
		parts = append(parts, ev)
	}
	return strings.Join(parts, " "), nil
}

func (st *renderState) renderSpecialAnon(s *specialSpan, i int, mapper *privacy.RunMapper) ([]string, int, error) {
	switch s.kind {
	case specialInList:
		lt := "param"
		for j := s.tokStart; j < s.tokEnd && j < len(st.toks); j++ {
			if l, ok := LiteralTypeOf(st.toks[j]); ok {
				lt = string(l)
				break
			}
		}
		return []string{"(", ":" + lt + fmt.Sprintf("[%d]", s.count), ")"}, s.tokEnd, nil
	case specialValuesTuples:
		inner, _, err := st.renderTupleInsideAnon(i, mapper)
		if err != nil {
			return nil, 0, err
		}
		out := make([]string, 0, len(inner)+3)
		out = append(out, "(")
		out = append(out, inner...)
		out = append(out, ")", fmt.Sprintf("[%d]", s.count))
		return out, s.tokEnd, nil
	default:
		out := make([]string, 0, s.tokEnd-s.tokStart)
		for j := s.tokStart; j < s.tokEnd && j < len(st.toks); j++ {
			ev, err := st.anonEvent(j, mapper)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, ev)
		}
		return out, s.tokEnd, nil
	}
}

// renderTupleInsideAnon renders anonymous tokens inside the first VALUES tuple; returns the position of the matching ')'.
func (st *renderState) renderTupleInsideAnon(openIdx int, mapper *privacy.RunMapper) ([]string, int, error) {
	var out []string
	depth := 0
	for i := openIdx; i < len(st.toks); i++ {
		t := st.toks[i]
		if t.IsPunct("(") {
			depth++
			if i > openIdx {
				out = append(out, "(")
			}
			continue
		}
		if t.IsPunct(")") {
			depth--
			if depth == 0 {
				return out, i, nil
			}
			out = append(out, ")")
			continue
		}
		ev, err := st.anonEvent(i, mapper)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, ev)
	}
	return out, len(st.toks), nil
}

// anonEvent outputs the anonymous token text at position i; returns an error on mapping failure.
func (st *renderState) anonEvent(i int, mapper *privacy.RunMapper) (string, error) {
	t := st.toks[i]
	if t.Kind == TokWord {
		if lt, ok := ClassifyWordLiteral(t.Text); ok {
			return ":" + string(lt), nil
		}
	}
	if r := st.roles[i]; r.kind != "" {
		tok, err := roleToken(mapper, r)
		if err != nil {
			return "", err
		}
		return tok, nil
	}
	switch t.Kind {
	case TokString, TokNumber, TokDollarString, TokParam:
		lt, _ := LiteralTypeOf(t)
		return ":" + string(lt), nil
	case TokWord:
		if st.keepRaw[i] || isReserved(t.Text) || st.isControlledFunctionPosition(i) {
			return t.Text, nil
		}
		tok, err := mapper.Token(privacy.KindGeneric, t.Literal)
		if err != nil {
			return "", err
		}
		return tok, nil
	case TokQuotedIdent:
		tok, err := mapper.Token(privacy.KindGeneric, t.Text)
		if err != nil {
			return "", err
		}
		return tok, nil
	case TokPunct:
		return t.Text, nil
	}
	return t.Text, nil
}

func roleToken(mapper *privacy.RunMapper, role idRole) (string, error) {
	return mapper.ScopedToken(role.kind, roleScope(role.namespace, role.quoted), role.name)
}

func roleScope(namespace string, quoted bool) string {
	if namespace != "" {
		if quoted {
			return namespace + ":exact"
		}
		return namespace + ":fold"
	}
	if quoted {
		return privacy.ScopeCaseSensitive
	}
	return ""
}

// isControlledFunctionPosition reports an unqualified controlled built-in
// name immediately followed by '('. A built-in-looking column name must not
// become model-visible merely because it shares a function spelling.
func (st *renderState) isControlledFunctionPosition(i int) bool {
	if i < 0 || i+1 >= len(st.toks) || st.toks[i].Kind != TokWord {
		return false
	}
	if i > 0 && st.toks[i-1].IsPunct(".") {
		return false
	}
	return st.toks[i+1].IsPunct("(") && isBuiltinFunction(st.toks[i].Text)
}

// RenderFallbackAnonymized renders the compatible_lexer fallback form:
// reserved words and controlled built-in function names are preserved, while all other words / quoted identifiers
// are anonymized as generic ident_N; literals remain typed, comments and full Hint text are omitted, and mapping failures propagate errors.
func RenderFallbackAnonymized(lex LexOutput, mapper *privacy.RunMapper) (string, error) {
	st := newRenderState(lex.Tokens, renderPlan{})
	var parts []string
	for i := 0; i < len(lex.Tokens); i++ {
		t := lex.Tokens[i]
		switch t.Kind {
		case TokString, TokNumber, TokDollarString, TokParam:
			lt, _ := LiteralTypeOf(t)
			parts = append(parts, ":"+string(lt))
		case TokWord:
			if lt, ok := ClassifyWordLiteral(t.Text); ok {
				parts = append(parts, ":"+string(lt))
				continue
			}
			if isReserved(t.Text) || st.isControlledFunctionPosition(i) {
				parts = append(parts, t.Text)
				continue
			}
			tok, err := mapper.Token(privacy.KindGeneric, t.Literal)
			if err != nil {
				return "", err
			}
			parts = append(parts, tok)
		case TokQuotedIdent:
			tok, err := mapper.Token(privacy.KindGeneric, t.Text)
			if err != nil {
				return "", err
			}
			parts = append(parts, tok)
		case TokPunct:
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, " "), nil
}

// FallbackCanonicalSequence outputs the fallback canonical sequence:
// words / quoted identifiers -> generic identifier events (ordinals deduplicated by lowercase name); all else follows canonical rules.
func FallbackCanonicalSequence(lex LexOutput) []string {
	st := newRenderState(lex.Tokens, renderPlan{})
	out := make([]string, 0, len(lex.Tokens))
	for i := 0; i < len(lex.Tokens); i++ {
		t := lex.Tokens[i]
		switch t.Kind {
		case TokWord:
			if _, ok := ClassifyWordLiteral(t.Text); ok {
				out = append(out, st.literalEvent(i))
				continue
			}
			if isReserved(t.Text) || st.isControlledFunctionPosition(i) {
				out = append(out, "k:"+t.Text)
				continue
			}
			name := t.Literal
			out = append(out, fmt.Sprintf("r:%s:%d", kindShort[privacy.KindGeneric], st.roleOrdinal(privacy.KindGeneric, name)))
		case TokQuotedIdent:
			out = append(out, fmt.Sprintf("r:%s:%d", kindShort[privacy.KindGeneric], st.roleOrdinal(privacy.KindGeneric, t.Text)))
		default:
			out = append(out, st.canonicalEvent(i))
		}
	}
	return out
}
