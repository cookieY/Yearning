package fingerprint

import (
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

const astBlueprintCacheMaxEntries = 512

type astIdent struct {
	Name   string
	Quoted bool
}

type astTableIdent struct {
	Schema    astIdent
	Name      astIdent
	Namespace string // "cte" for CTEs, derived tables, VALUES, JSON_TABLE, and SRFs
}

func (t astTableIdent) isVirtual() bool {
	return t.Namespace == "cte"
}

func (t astTableIdent) sameAs(other astTableIdent) bool {
	return strings.EqualFold(t.Schema.Name, other.Schema.Name) &&
		strings.EqualFold(t.Name.Name, other.Name.Name) &&
		t.Namespace == other.Namespace
}

type astObjectSpec struct {
	Kind      privacy.IdentifierKind
	Relation  Relation
	Name      astIdent
	Namespace string
	Schema    astIdent
	Parent    astTableIdent
}

type astValidityObjSpec struct {
	Kind   ValidityObjectKind
	Name   astIdent
	Schema astIdent
	Parent astTableIdent
}

type astReqSpec struct {
	Object    astValidityObjSpec
	State     ValidityRequirementState
	Condition ValidityCondition
	Clause    int
}

type astEffSpec struct {
	Action      ValidityEffectAction
	Object      astValidityObjSpec
	Replacement *astValidityObjSpec
	Condition   ValidityCondition
	Clause      int
}

// astSemanticBlueprint holds mapper-independent semantic and rendering facts extracted from
// an official dialect AST so homogeneous bulk batches can cache and reuse parse results without leaking state.
type astSemanticBlueprint struct {
	Supported           bool
	MetadataComplete    bool
	PathUnsafe          bool
	StatementKind       string
	Features            []string
	Roles               []idRole
	KeepRaw             []bool
	Specials            []specialSpan
	InListSizes         []int
	TupleCount          int
	Operation           ValidityOperation
	ValidityComplete    bool
	DefinitionsComplete bool
	Unsupported         string
	Objects             []astObjectSpec
	Requirements        []astReqSpec
	Effects             []astEffSpec
}

func (bp astSemanticBlueprint) toRenderPlan() renderPlan {
	return renderPlan{
		roles:      bp.Roles,
		keepRaw:    bp.KeepRaw,
		specials:   bp.Specials,
		kind:       bp.StatementKind,
		features:   bp.Features,
		inSizes:    bp.InListSizes,
		tupleCount: bp.TupleCount,
	}
}

type astScopeEntry struct {
	table      astTableIdent
	isAlias    bool
	aliasIdent astIdent
}

type astScope struct {
	parent      *astScope
	ctes        map[string]astTableIdent
	sources     map[string]astScopeEntry
	sourceOrder []astTableIdent
}

func newASTScope(parent *astScope) *astScope {
	return &astScope{parent: parent}
}

func astScopeKey(id astIdent) string {
	if id.Quoted {
		return "q:" + id.Name
	}
	return "u:" + strings.ToLower(id.Name)
}

func (s *astScope) addCTE(id astIdent) astTableIdent {
	if s.ctes == nil {
		s.ctes = map[string]astTableIdent{}
	}
	t := astTableIdent{Name: id, Namespace: "cte"}
	s.ctes[strings.ToLower(id.Name)] = t
	s.ctes[astScopeKey(id)] = t
	return t
}

func (s *astScope) lookupCTE(id astIdent) (astTableIdent, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.ctes == nil {
			continue
		}
		if t, ok := cur.ctes[astScopeKey(id)]; ok {
			return t, true
		}
		if !id.Quoted {
			if t, ok := cur.ctes[strings.ToLower(id.Name)]; ok {
				return t, true
			}
		}
	}
	return astTableIdent{}, false
}

func (s *astScope) addSource(table astTableIdent, alias astIdent) {
	if s.sources == nil {
		s.sources = map[string]astScopeEntry{}
	}
	hasAlias := alias.Name != ""
	entry := astScopeEntry{
		table:      table,
		isAlias:    hasAlias,
		aliasIdent: alias,
	}
	if hasAlias {
		s.sources[astScopeKey(alias)] = entry
		s.sources["f:"+strings.ToLower(alias.Name)] = entry
	} else if table.Name.Name != "" {
		s.sources[astScopeKey(table.Name)] = entry
		s.sources["f:"+strings.ToLower(table.Name.Name)] = entry
	}
	if table.Name.Name != "" {
		s.sourceOrder = append(s.sourceOrder, table)
	}
}

func (s *astScope) lookupSource(id astIdent) (astScopeEntry, bool) {
	for cur := s; cur != nil; cur = cur.parent {
		if cur.sources == nil {
			continue
		}
		if e, ok := cur.sources[astScopeKey(id)]; ok {
			return e, true
		}
		if !id.Quoted {
			if e, ok := cur.sources["f:"+strings.ToLower(id.Name)]; ok {
				return e, true
			}
		}
		if e, ok := cur.sources["f:"+strings.ToLower(id.Name)]; ok && !e.aliasIdent.Quoted && !e.table.Name.Quoted {
			return e, true
		}
	}
	return astScopeEntry{}, false
}

func (s *astScope) soleSource() (astTableIdent, bool) {
	if len(s.sourceOrder) == 1 {
		return s.sourceOrder[0], true
	}
	return astTableIdent{}, false
}

// astQuoteTracker determines whether an identifier reported by an official AST
// was originally quoted in the SQL source (for case-sensitive scoping).
type astQuoteTracker struct {
	toks         []Token
	offsetShift  int
	byStart      map[int]Token
	quotedByName map[string]bool
	unquotedOrig map[string]bool
	unquotedLow  map[string]bool
}

func newASTQuoteTracker(toks []Token, offsetShift int) *astQuoteTracker {
	qt := &astQuoteTracker{
		toks:         toks,
		offsetShift:  offsetShift,
		byStart:      make(map[int]Token, len(toks)),
		quotedByName: make(map[string]bool, 8),
		unquotedOrig: make(map[string]bool, 8),
		unquotedLow:  make(map[string]bool, 8),
	}
	for _, tok := range toks {
		switch tok.Kind {
		case TokQuotedIdent:
			qt.byStart[tok.Start] = tok
			qt.quotedByName[tok.Text] = true
		case TokWord:
			qt.byStart[tok.Start] = tok
			if !isReserved(tok.Text) {
				qt.unquotedOrig[tok.Literal] = true
				qt.unquotedLow[strings.ToLower(tok.Text)] = true
			}
		}
	}
	return qt
}

func (qt *astQuoteTracker) ident(name string) astIdent {
	if name == "" {
		return astIdent{}
	}
	if !qt.quotedByName[name] {
		return astIdent{Name: name, Quoted: false}
	}
	if !qt.unquotedOrig[name] {
		return astIdent{Name: name, Quoted: true}
	}
	return astIdent{Name: name, Quoted: !qt.unquotedLow[strings.ToLower(name)]}
}

func (qt *astQuoteTracker) identAt(pos int, name string) astIdent {
	if name == "" {
		return astIdent{}
	}
	if pos >= 0 {
		adj := pos + qt.offsetShift
		if tok, ok := qt.byStart[adj]; ok {
			if tok.Kind == TokQuotedIdent && tok.Text == name {
				return astIdent{Name: name, Quoted: true}
			}
			if tok.Kind == TokWord && strings.EqualFold(tok.Text, name) {
				return astIdent{Name: name, Quoted: false}
			}
		}
	}
	return qt.ident(name)
}

// identChainAt resolves dot-separated identifier quoting starting at byte offset pos.
func (qt *astQuoteTracker) identChainAt(pos int, names []string) []astIdent {
	out := make([]astIdent, len(names))
	if pos >= 0 {
		adj := pos + qt.offsetShift
		for i, tok := range qt.toks {
			if tok.Start == adj {
				if qt.matchIdentChainAtIndex(i, names, out) {
					return out
				}
				break
			}
		}
	}
	for i, name := range names {
		out[i] = qt.ident(name)
	}
	return out
}

func (qt *astQuoteTracker) matchIdentChainAtIndex(idx int, names []string, out []astIdent) bool {
	cur := idx
	for i, name := range names {
		if i > 0 {
			if cur >= len(qt.toks) || !qt.toks[cur].IsPunct(".") {
				return false
			}
			cur++
		}
		if cur >= len(qt.toks) {
			return false
		}
		tok := qt.toks[cur]
		switch {
		case tok.Kind == TokQuotedIdent && tok.Text == name:
			out[i] = astIdent{Name: name, Quoted: true}
		case tok.Kind == TokWord && strings.EqualFold(tok.Text, name):
			out[i] = astIdent{Name: name, Quoted: false}
		default:
			return false
		}
		cur++
	}
	return true
}

type bpBuilder struct {
	qt             *astQuoteTracker
	skipColumnReqs bool
	skipColName    astIdent
	skipColParent  astTableIdent
	// clause is the 1-based ALTER TABLE subcommand ordinal currently being
	// extracted; 0 for non-ALTER statements or single-action ALTER statements.
	clause int
	out    astSemanticBlueprint
}

func newBPBuilder(toks []Token, offsetShift int) *bpBuilder {
	return &bpBuilder{
		qt: newASTQuoteTracker(toks, offsetShift),
		out: astSemanticBlueprint{
			Supported:           true,
			MetadataComplete:    true,
			ValidityComplete:    true,
			DefinitionsComplete: true,
		},
	}
}

func (b *bpBuilder) invalidate(reason string) {
	b.out.ValidityComplete = false
	b.out.DefinitionsComplete = false
	if b.out.Unsupported == "" {
		b.out.Unsupported = reason
	}
}

// invalidateSequentialAlter always records unsupported_sequential_alter_actions
// so an earlier unmodeled clause cannot mask a later pass-order conflict.
func (b *bpBuilder) invalidateSequentialAlter() {
	b.out.ValidityComplete = false
	b.out.DefinitionsComplete = false
	b.out.Unsupported = "unsupported_sequential_alter_actions"
}

func (b *bpBuilder) markMetadataIncomplete() {
	b.out.MetadataComplete = false
}

func (b *bpBuilder) addObject(spec astObjectSpec) {
	if spec.Name.Name == "" || spec.Kind == "" {
		return
	}
	if spec.Relation == "" {
		spec.Relation = RelationReference
	}
	b.out.Objects = append(b.out.Objects, spec)
}

func (b *bpBuilder) addReq(obj astValidityObjSpec, state ValidityRequirementState, cond ValidityCondition) {
	if obj.Name.Name == "" || obj.Kind == "" {
		return
	}
	if cond == "" {
		cond = ValidityConditionNone
	}
	b.out.Requirements = append(b.out.Requirements, astReqSpec{
		Object: obj, State: state, Condition: cond, Clause: b.clause,
	})
}

func (b *bpBuilder) addEff(action ValidityEffectAction, obj astValidityObjSpec, repl *astValidityObjSpec, cond ValidityCondition) {
	if obj.Name.Name == "" || obj.Kind == "" {
		return
	}
	if cond == "" {
		cond = ValidityConditionNone
	}
	b.out.Effects = append(b.out.Effects, astEffSpec{
		Action: action, Object: obj, Replacement: repl, Condition: cond, Clause: b.clause,
	})
}

func (b *bpBuilder) tableValidityObj(t astTableIdent) astValidityObjSpec {
	return astValidityObjSpec{
		Kind:   ValidityObjectTable,
		Name:   t.Name,
		Schema: t.Schema,
	}
}

func (b *bpBuilder) childValidityObj(kind ValidityObjectKind, name astIdent, parent astTableIdent) astValidityObjSpec {
	return astValidityObjSpec{
		Kind:   kind,
		Name:   name,
		Schema: parent.Schema,
		Parent: parent,
	}
}

func (b *bpBuilder) addTableRef(table astTableIdent, rel Relation, requirePresent bool, cond ValidityCondition) {
	if table.Name.Name == "" {
		return
	}
	if table.Schema.Name != "" {
		b.addObject(astObjectSpec{Kind: privacy.KindSchema, Relation: RelationReference, Name: table.Schema, Schema: table.Schema})
	}
	kind := privacy.KindTable
	if table.isVirtual() {
		kind = privacy.KindCTE
	}
	b.addObject(astObjectSpec{
		Kind:      kind,
		Relation:  rel,
		Name:      table.Name,
		Namespace: table.Namespace,
		Schema:    table.Schema,
	})
	if requirePresent && !table.isVirtual() {
		b.addReq(b.tableValidityObj(table), ValidityRequirementPresent, cond)
	}
}

func (b *bpBuilder) addAliasRef(alias astIdent, parent astTableIdent) {
	if alias.Name == "" {
		return
	}
	b.addObject(astObjectSpec{
		Kind:     privacy.KindAlias,
		Relation: RelationReference,
		Name:     alias,
		Parent:   parent,
	})
}

func (b *bpBuilder) addColumnRef(col astIdent, parent astTableIdent, rel Relation, requirePresent bool) {
	if col.Name == "" {
		return
	}
	b.addObject(astObjectSpec{
		Kind:     privacy.KindColumn,
		Relation: rel,
		Name:     col,
		Parent:   parent,
	})
	skipSelf := b.skipColName.Name != "" &&
		strings.EqualFold(col.Name, b.skipColName.Name) &&
		col.Quoted == b.skipColName.Quoted &&
		parent.sameAs(b.skipColParent)
	if requirePresent && !b.skipColumnReqs && !skipSelf && !parent.isVirtual() && rel != RelationDefine {
		b.addReq(b.childValidityObj(ValidityObjectColumn, col, parent), ValidityRequirementPresent, ValidityConditionNone)
	}
}

func (b *bpBuilder) addRename(table astTableIdent, oldObj, newObj astValidityObjSpec) {
	if oldObj.Kind != ValidityObjectTable {
		oldObj.Parent = table
		newObj.Parent = table
		oldObj.Schema = table.Schema
		newObj.Schema = table.Schema
	}
	b.addReq(oldObj, ValidityRequirementPresent, ValidityConditionNone)
	b.addReq(newObj, ValidityRequirementAbsent, ValidityConditionNone)
	repl := newObj
	b.addEff(ValidityEffectRename, oldObj, &repl, ValidityConditionNone)
}

// alterHasReverseDependency detects multi-clause ALTER TABLE dependencies where
// a later clause changes an object that an earlier clause required in the
// opposite state (for example ADD before DROP/RENAME, RENAME before DROP,
// chained/swap RENAME, or index/constraint/validate clauses written before the
// ADD clause that introduces the referenced object).
func (b *bpBuilder) alterHasReverseDependency(reqAbsent, reqPresent map[string]bool, effStart int) bool {
	if len(reqAbsent) == 0 && len(reqPresent) == 0 {
		return false
	}
	for _, e := range b.out.Effects[effStart:] {
		if e.Object.Kind == ValidityObjectTable {
			continue
		}
		key := astValidityObjKey(e.Object)
		if (e.Action == ValidityEffectDrop || e.Action == ValidityEffectRename) && reqAbsent[key] {
			return true
		}
		if e.Action == ValidityEffectCreate && reqPresent[key] {
			return true
		}
		if e.Action == ValidityEffectRename && e.Replacement != nil && e.Replacement.Kind != ValidityObjectTable && reqPresent[astValidityObjKey(*e.Replacement)] {
			return true
		}
	}
	return false
}

func (b *bpBuilder) recordClausePreconditions(reqAbsent, reqPresent map[string]bool, reqStart, effStart int) {
	freedInClause := map[string]bool{}
	for _, e := range b.out.Effects[effStart:] {
		if e.Object.Kind != ValidityObjectTable && (e.Action == ValidityEffectDrop || e.Action == ValidityEffectRename) {
			freedInClause[astValidityObjKey(e.Object)] = true
		}
	}
	for _, r := range b.out.Requirements[reqStart:] {
		if r.Object.Kind == ValidityObjectTable {
			continue
		}
		key := astValidityObjKey(r.Object)
		if r.State == ValidityRequirementAbsent {
			reqAbsent[key] = true
		} else if r.State == ValidityRequirementPresent && !freedInClause[key] {
			reqPresent[key] = true
		}
	}
}

func astValidityObjKey(o astValidityObjSpec) string {
	return string(o.Kind) + "\x00" + astScopeKey(o.Schema) + "\x00" +
		astScopeKey(o.Parent.Name) + "\x00" + o.Parent.Namespace + "\x00" + astScopeKey(o.Name)
}

func materializeBlueprint(
	bp astSemanticBlueprint,
	mapper *privacy.RunMapper,
	engine string,
) ([]ObjectReference, StatementValidity, error) {
	if mapper == nil {
		return []ObjectReference{}, StatementValidity{Unsupported: "mapper_unavailable"}, nil
	}
	objects, err := materializeObjects(bp.Objects, mapper)
	if err != nil {
		return nil, StatementValidity{}, err
	}
	val := StatementValidity{
		Complete:            bp.ValidityComplete,
		DefinitionsComplete: bp.DefinitionsComplete,
		Operation:           bp.Operation,
		Unsupported:         bp.Unsupported,
	}
	if !bp.Supported && val.Unsupported == "" {
		val.Unsupported = "parser_fallback"
	}
	seenReqs := make(map[ValidityRequirement]bool, len(bp.Requirements))
	for _, r := range bp.Requirements {
		obj, err := materializeValidityObject(r.Object, mapper)
		if err != nil {
			return nil, StatementValidity{}, err
		}
		req := ValidityRequirement{Object: obj, State: r.State, Condition: r.Condition, Clause: r.Clause}
		if seenReqs[req] {
			continue
		}
		seenReqs[req] = true
		val.Requirements = append(val.Requirements, req)
	}
	for _, e := range bp.Effects {
		obj, err := materializeValidityObject(e.Object, mapper)
		if err != nil {
			return nil, StatementValidity{}, err
		}
		eff := ValidityEffect{Action: e.Action, Object: obj, Condition: e.Condition, Clause: e.Clause}
		if e.Replacement != nil {
			repl, err := materializeValidityObject(*e.Replacement, mapper)
			if err != nil {
				return nil, StatementValidity{}, err
			}
			eff.Replacement = &repl
		}
		val.Effects = append(val.Effects, eff)
	}
	applyEngineConditionGate(&val, engine)
	return objects, val, nil
}

func materializeObjects(specs []astObjectSpec, mapper *privacy.RunMapper) ([]ObjectReference, error) {
	seen := map[string]bool{}
	objects := []ObjectReference{}
	for _, spec := range specs {
		token, err := mapper.ScopedToken(spec.Kind, roleScope(spec.Namespace, spec.Name.Quoted), spec.Name.Name)
		if err != nil {
			return nil, err
		}
		rel := spec.Relation
		if rel == "" {
			rel = RelationReference
		}
		obj := ObjectReference{Token: token, Kind: string(spec.Kind), Relation: rel}
		if spec.Schema.Name != "" {
			sTok, err := schemaToken(mapper, spec.Schema)
			if err != nil {
				return nil, err
			}
			obj.SchemaToken = sTok
		}
		if spec.Parent.Name.Name != "" {
			pTok, err := parentTableToken(mapper, spec.Parent)
			if err != nil {
				return nil, err
			}
			obj.ParentToken = pTok
		}
		if obj.SchemaToken == "" && spec.Parent.Schema.Name != "" {
			sTok, err := schemaToken(mapper, spec.Parent.Schema)
			if err != nil {
				return nil, err
			}
			obj.SchemaToken = sTok
		}
		key := obj.Token + "\x00" + obj.Kind + "\x00" + string(obj.Relation) + "\x00" + obj.SchemaToken + "\x00" + obj.ParentToken
		if seen[key] {
			continue
		}
		seen[key] = true
		objects = append(objects, obj)
	}
	return objects, nil
}

func schemaToken(mapper *privacy.RunMapper, id astIdent) (string, error) {
	return mapper.ScopedToken(privacy.KindSchema, roleScope("", id.Quoted), id.Name)
}

func parentTableToken(mapper *privacy.RunMapper, table astTableIdent) (string, error) {
	kind := privacy.KindTable
	if table.Namespace == "cte" {
		kind = privacy.KindCTE
	}
	return mapper.ScopedToken(kind, roleScope(table.Namespace, table.Name.Quoted), table.Name.Name)
}

func materializeValidityObject(o astValidityObjSpec, mapper *privacy.RunMapper) (ValidityObject, error) {
	tok, err := mapper.ScopedToken(privacy.IdentifierKind(o.Kind), roleScope("", o.Name.Quoted), o.Name.Name)
	if err != nil {
		return ValidityObject{}, err
	}
	out := ValidityObject{Kind: o.Kind, Token: tok}
	if o.Kind == ValidityObjectTable {
		if o.Schema.Name != "" {
			sTok, err := schemaToken(mapper, o.Schema)
			if err != nil {
				return ValidityObject{}, err
			}
			out.SchemaToken = sTok
		}
		return out, nil
	}
	if o.Parent.Name.Name != "" {
		pTok, err := parentTableToken(mapper, o.Parent)
		if err != nil {
			return ValidityObject{}, err
		}
		out.ParentToken = pTok
	}
	schemaID := o.Schema
	if o.Parent.Schema.Name != "" {
		schemaID = o.Parent.Schema
	}
	if schemaID.Name != "" {
		sTok, err := schemaToken(mapper, schemaID)
		if err != nil {
			return ValidityObject{}, err
		}
		out.SchemaToken = sTok
	}
	return out, nil
}

func applyEngineConditionGate(val *StatementValidity, engine string) {
	if engine == "" {
		return
	}
	for _, r := range val.Requirements {
		if !ValidityConditionSupported(engine, val.Operation, r.Object.Kind, r.Condition) {
			val.Complete = false
			val.DefinitionsComplete = false
			if val.Unsupported == "" {
				val.Unsupported = "engine_unsupported_conditional_ddl"
			}
			return
		}
	}
}

func isControlledPGType(names []string) bool {
	if len(names) == 0 {
		return true
	}
	if len(names) == 2 && strings.EqualFold(names[0], "pg_catalog") {
		return true
	}
	if len(names) > 1 {
		return false
	}
	return isTypeWord(names[0])
}

func isControlledPGFunc(names []string) bool {
	if len(names) == 0 {
		return true
	}
	if len(names) == 2 && strings.EqualFold(names[0], "pg_catalog") {
		switch strings.ToLower(names[1]) {
		case "btrim", "ltrim", "rtrim", "date_part", "timezone", "pg_collation_for", "overlaps", "substring", "position", "overlay", "upper", "lower", "now":
			return true
		}
		return isBuiltinFunction(names[1])
	}
	if len(names) > 1 {
		return false
	}
	return isBuiltinFunction(names[0])
}
