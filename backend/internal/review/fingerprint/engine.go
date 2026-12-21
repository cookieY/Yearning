package fingerprint

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

// HMACPurpose matches cryptographic-key-contract hmac.purposes;
// isolation from AEAD/password-hashing keys is guaranteed by the keyring.
const HMACPurpose = "sql_fingerprint"

// QualityExact / QualityLexer are the only quality values permitted by the contract.
const (
	QualityExact = "exact"
	QualityLexer = "compatible_lexer"
)

// Error names (error-codes.json 2002-2006 domain).
const (
	ErrNameBatchTooLarge  = "SQL_BATCH_TOO_LARGE"
	ErrNameParseFailed    = "SQL_PARSE_FAILED"
	ErrNameFingerFailed   = "SQL_FINGERPRINT_FAILED"
	ErrNameAnonFailed     = "SQL_ANONYMIZATION_FAILED"
	ErrNameTooManyFprints = "TOO_MANY_FINGERPRINTS"
)

// Failure is a structured fingerprint failure (fail closed); Detail must never contain raw SQL or literals.
type Failure struct {
	Code      string
	Detail    string
	Offset    int64
	HasOffset bool
	Statement int
}

func (f *Failure) Error() string {
	return fmt.Sprintf("fingerprint: %s: %s", f.Code, f.Detail)
}

// Signer provides fingerprint HMAC and KeyID.
// The production implementation injects crypto.Crypter from the composition root (see CryptoSigner).
type Signer interface {
	KeyID() string
	HMACSHA256(data []byte) ([]byte, error)
}

// CrypterHMAC is the minimal interface satisfied by *crypto.Crypter.
type CrypterHMAC interface {
	HMAC(purpose string, data []byte) ([]byte, error)
	HMACKeyID(purpose string) (string, error)
}

// CryptoSigner adapts crypto.Crypter to Signer; purpose is fixed to sql_fingerprint.
type CryptoSigner struct{ C CrypterHMAC }

func (s CryptoSigner) KeyID() string {
	id, err := s.C.HMACKeyID(HMACPurpose)
	if err != nil {
		return ""
	}
	return id
}

func (s CryptoSigner) HMACSHA256(data []byte) ([]byte, error) {
	return s.C.HMAC(HMACPurpose, data)
}

// DefaultStatementBytes matches contract max_statement_bytes.
const DefaultStatementBytes = 524288

// Options are engine construction options.
type Options struct {
	MaxStatementBytes int // 0 uses DefaultStatementBytes
}

// Result is the complete contract output for a single statement.
type Result struct {
	AlgorithmVersion         string
	DialectProfile           string
	StatementKind            string
	FingerprintKeyID         string
	CanonicalFingerprintHMAC string
	DialectFingerprintHMAC   string
	ExecutionShapeHMAC       string
	AnonymizedSQL            string
	Objects                  []ObjectReference
	MetadataContextComplete  bool
	PostgresPathUnsafe       bool
	Validity                 StatementValidity
	LiteralTypeCounts        map[string]int
	TupleCount               int
	ParameterCount           int
	Quality                  string
	OptimizerHints           []string
	DialectFeatures          []string
	InListSizes              []int
	ByteLen                  int
	Warnings                 []string
}

// Engine executes lexing -> classification -> normalization -> dual fingerprinting -> anonymization for a single statement.
type Engine struct {
	signer   Signer
	opts     Options
	astCache *astBlueprintCache
}

// NewEngine constructs an engine; fails closed if signer is nil.
func NewEngine(signer Signer, opts Options) (*Engine, error) {
	if signer == nil {
		return nil, &Failure{Code: ErrNameFingerFailed, Detail: "nil signer"}
	}
	if signer.KeyID() == "" {
		return nil, &Failure{Code: ErrNameFingerFailed, Detail: "signer key id unavailable"}
	}
	if opts.MaxStatementBytes <= 0 {
		opts.MaxStatementBytes = DefaultStatementBytes
	}
	return &Engine{signer: signer, opts: opts, astCache: newASTBlueprintCache()}, nil
}

// Analyze analyzes a single statement (without trailing semicolon).
// mapper provides Run-scoped stable identifier mapping; when nil, an isolated temporary mapper is used.
func (e *Engine) Analyze(profile Profile, sql []byte, mapper *privacy.RunMapper) (Result, error) {
	if err := profile.Validate(); err != nil {
		return Result{}, &Failure{Code: ErrNameParseFailed, Detail: "dialect_profile_unknown"}
	}
	if len(sql) > e.opts.MaxStatementBytes {
		return Result{}, &Failure{Code: ErrNameBatchTooLarge, Detail: fmt.Sprintf("statement %d bytes exceeds %d", len(sql), e.opts.MaxStatementBytes)}
	}
	lex, err := Tokenize(sql, profile.Flags())
	if err != nil {
		return Result{}, &Failure{Code: ErrNameParseFailed, Detail: "lexical proof failed: " + err.Error()}
	}
	return e.AnalyzeLexed(profile, sql, lex, mapper)
}

// AnalyzeLexed analyzes a pre-tokenized single statement (without trailing semicolon).
// Callers must pass lex produced by Tokenize(sql, profile.Flags()).
func (e *Engine) AnalyzeLexed(profile Profile, sql []byte, lex LexOutput, mapper *privacy.RunMapper) (Result, error) {
	if err := profile.Validate(); err != nil {
		return Result{}, &Failure{Code: ErrNameParseFailed, Detail: "dialect_profile_unknown"}
	}
	if len(sql) > e.opts.MaxStatementBytes {
		return Result{}, &Failure{Code: ErrNameBatchTooLarge, Detail: fmt.Sprintf("statement %d bytes exceeds %d", len(sql), e.opts.MaxStatementBytes)}
	}
	if mapper == nil {
		mapper = privacy.NewRunMapper()
	}
	if len(lex.Tokens) == 0 {
		return Result{}, &Failure{Code: ErrNameParseFailed, Detail: "empty statement"}
	}

	res := Result{
		AlgorithmVersion:  AlgorithmVersion,
		DialectProfile:    profile.String(),
		FingerprintKeyID:  e.signer.KeyID(),
		ByteLen:           len(sql),
		LiteralTypeCounts: map[string]int{},
		OptimizerHints:    dedupSorted(lex.Hints),
		DialectFeatures:   dedupSorted(lex.Features),
		Warnings:          []string{},
	}

	bp, astOK := e.extractASTBlueprint(profile, sql, lex)
	if strings.EqualFold(profile.Mode, "postgresql") {
		res.PostgresPathUnsafe = HasAdjacentUnrecognizedPostgresOperator(lex.Tokens) || !astOK || bp.PathUnsafe
	}

	var plan renderPlan
	var kind string
	var canonical []string
	res.ParameterCount, res.LiteralTypeCounts = countParams(lex.Tokens)

	if astOK && bp.Supported {
		plan = bp.toRenderPlan()
		kind = plan.kind
		if kind == "" {
			kind = fallbackKind(lex.Tokens)
		}
		res.Quality = QualityExact
		res.StatementKind = kind
		feats := make([]string, 0, len(lex.Features)+len(plan.features))
		feats = append(feats, lex.Features...)
		feats = append(feats, plan.features...)
		res.DialectFeatures = dedupSorted(feats)
		res.TupleCount = plan.tupleCount
		res.InListSizes = append([]int(nil), plan.inSizes...)

		st := newRenderState(lex.Tokens, plan)
		canonical = st.CanonicalSequence()
		canonHMAC, err := e.sign(AlgorithmVersion + "|canon|" + kind + "|" + strings.Join(canonical, "|"))
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "canonical hmac failed"}
		}
		res.CanonicalFingerprintHMAC = canonHMAC

		dialectHMAC, err := e.sign(st.DialectSequence(profile, kind, res.DialectFeatures, res.OptimizerHints))
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "dialect hmac failed"}
		}
		res.DialectFingerprintHMAC = dialectHMAC

		shapeHMAC, err := e.sign(st.ExecutionShapeSequence(kind, res.ParameterCount, res.TupleCount, res.InListSizes))
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "execution shape hmac failed"}
		}
		res.ExecutionShapeHMAC = shapeHMAC

		anonymized, anonErr := RenderAnonymized(lex.Tokens, plan, mapper)
		if anonErr != nil {
			return Result{}, &Failure{Code: ErrNameAnonFailed, Detail: "anonymization mapping failed (fail closed)"}
		}
		objects, val, matErr := materializeBlueprint(bp, mapper, profile.Engine)
		if matErr != nil {
			return Result{}, &Failure{Code: ErrNameAnonFailed, Detail: "anonymization mapping failed (fail closed)"}
		}
		res.AnonymizedSQL = anonymized
		res.Objects = objects
		res.Validity = val
		res.MetadataContextComplete = bp.MetadataComplete
	} else {
		kind = fallbackKind(lex.Tokens)
		res.StatementKind = kind
		res.Quality = QualityLexer
		res.Warnings = append(res.Warnings, "role_walk_incomplete")
		res.DialectFeatures = dedupSorted(lex.Features)
		res.InListSizes = []int{}
		res.TupleCount = 0

		canonical = FallbackCanonicalSequence(lex)
		canonHMAC, err := e.sign(AlgorithmVersion + "|canon|" + kind + "|" + strings.Join(canonical, "|"))
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "canonical hmac failed"}
		}
		res.CanonicalFingerprintHMAC = canonHMAC

		dialectHMAC, err := e.sign(fallbackDialectSequence(profile, kind, canonical, res.DialectFeatures, res.OptimizerHints))
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "dialect hmac failed"}
		}
		res.DialectFingerprintHMAC = dialectHMAC

		shapeSeq := AlgorithmVersion + "|kind=" + kind + "|lexer|" + strings.Join(canonical, "|")
		shapeHMAC, err := e.sign(shapeSeq)
		if err != nil {
			return Result{}, &Failure{Code: ErrNameFingerFailed, Detail: "execution shape hmac failed"}
		}
		res.ExecutionShapeHMAC = shapeHMAC

		anonymized, anonErr := RenderFallbackAnonymized(lex, mapper)
		if anonErr != nil {
			return Result{}, &Failure{Code: ErrNameAnonFailed, Detail: "anonymization mapping failed (fail closed)"}
		}
		res.AnonymizedSQL = anonymized
		res.MetadataContextComplete = false
		res.Objects = []ObjectReference{}
		reason := "parser_fallback"
		if astOK && bp.Unsupported != "" {
			reason = bp.Unsupported
		}
		res.Validity = StatementValidity{Unsupported: reason}
	}

	// Leak assertion: forbidden set = role names + literals + comment content; fails closed on any match.
	if err := privacy.AssertNoLeak(res.AnonymizedSQL, forbiddenSet(lex, plan)); err != nil {
		return Result{}, &Failure{Code: ErrNameAnonFailed, Detail: "leak assertion failed"}
	}
	return res, nil
}

func (e *Engine) sign(seq string) (string, error) {
	mac, err := e.signer.HMACSHA256([]byte(seq))
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(mac), nil
}

// countParams counts total parameters and literal type occurrences.
func countParams(toks []Token) (int, map[string]int) {
	counts := map[string]int{}
	total := 0
	for _, t := range toks {
		if lt, ok := LiteralTypeOf(t); ok {
			counts[string(lt)]++
			total++
		}
	}
	return total, counts
}

// forbiddenSet collects the leak forbidden set: identifier role names + literal contents + full comment text.
func forbiddenSet(lex LexOutput, plan renderPlan) []privacy.Forbidden {
	var out []privacy.Forbidden
	seen := map[string]struct{}{}
	add := func(val, what string) {
		if val == "" {
			return
		}
		key := what + "\x00" + strings.ToLower(val)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, privacy.Forbidden{Value: val, What: what})
	}
	for i, r := range plan.roles {
		if r.kind != "" && i < len(lex.Tokens) {
			add(r.name, "identifier:"+string(r.kind))
		}
	}
	st := newRenderState(lex.Tokens, plan)
	for i, t := range lex.Tokens {
		if i < len(plan.roles) && plan.roles[i].kind != "" {
			continue
		}
		switch t.Kind {
		case TokWord:
			if _, isLit := ClassifyWordLiteral(t.Text); isLit ||
				isReserved(t.Text) ||
				st.keepRaw[i] ||
				st.isControlledFunctionPosition(i) {
				continue
			}
			// Any remaining word is on the generic/anonymized path. Include it
			// in the leak assertion so a future renderer regression fails closed.
			add(t.Text, "metadata:word")
		case TokQuotedIdent:
			add(t.Text, "metadata:quoted_identifier")
		}
	}
	for _, t := range lex.Tokens {
		switch t.Kind {
		case TokString, TokDollarString:
			if t.Text != "" {
				add(t.Text, "literal:string")
			}
		case TokNumber:
			add(t.Text, "literal:number")
		case TokWord:
			// Word literals (null/true/false) also enter the forbidden set: upon a rendering regression,
			// AssertNoLeak must catch raw leakage of these literals.
			if _, isLit := ClassifyWordLiteral(t.Text); isLit {
				add(t.Text, "literal:word")
			}
		}
	}
	for _, c := range lex.Comments {
		add(c, "comment")
	}
	return out
}

// fallbackKind infers the statement category from the first word; returns "other" if unknown.
func fallbackKind(toks []Token) string {
	for _, t := range toks {
		if t.Kind == TokWord {
			if _, ok := statementKindHeads[t.Text]; ok {
				return t.Text
			}
			return "other"
		}
		if t.Kind == TokQuotedIdent || t.Kind == TokPunct {
			continue
		}
		return "other"
	}
	return "other"
}

// fallbackDialectSequence builds the fallback dialect sequence (structure + profile + features + Hint).
func fallbackDialectSequence(profile Profile, kind string, canonical []string, features, hints []string) string {
	var b strings.Builder
	b.WriteString(AlgorithmVersion)
	b.WriteString("|lexer|profile=")
	b.WriteString(profile.String())
	b.WriteString("|kind=")
	b.WriteString(kind)
	for _, e := range canonical {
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

func dedupSorted(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	set := map[string]struct{}{}
	for _, s := range in {
		set[s] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
