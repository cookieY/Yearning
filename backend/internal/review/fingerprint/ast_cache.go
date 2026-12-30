package fingerprint

import (
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/pingcap/tidb/pkg/parser"
)

type astBlueprintCache struct {
	mu      sync.RWMutex
	entries map[string]astCacheEntry
	parsers sync.Pool
}

type astCacheEntry struct {
	bp astSemanticBlueprint
	ok bool
}

func newASTBlueprintCache() *astBlueprintCache {
	return &astBlueprintCache{
		entries: make(map[string]astCacheEntry, 64),
		parsers: sync.Pool{
			New: func() any { return parser.New() },
		},
	}
}

func (c *astBlueprintCache) get(key string) (astSemanticBlueprint, bool, bool) {
	c.mu.RLock()
	e, hit := c.entries[key]
	c.mu.RUnlock()
	return e.bp, e.ok, hit
}

func (c *astBlueprintCache) put(key string, bp astSemanticBlueprint, ok bool) {
	c.mu.Lock()
	if len(c.entries) >= astBlueprintCacheMaxEntries {
		c.entries = make(map[string]astCacheEntry, 64)
	}
	c.entries[key] = astCacheEntry{bp: bp, ok: ok}
	c.mu.Unlock()
}

// astBlueprintCacheKey builds a collision-free length-delimited key for cacheable statements.
// DDL statements and COLLATE clauses bypass the cache so string-valued options cannot collide.
func astBlueprintCacheKey(mode string, toks []Token) (string, bool) {
	if len(toks) == 0 {
		return "", false
	}
	if toks[0].Kind == TokWord {
		switch toks[0].Text {
		case "create", "alter", "drop", "rename", "comment":
			return "", false
		}
	}
	var b strings.Builder
	b.Grow(boundedBuilderGrowHint(len(mode), len(toks), 8, maxBuilderGrowHintBytes))
	b.WriteString(mode)
	for _, tok := range toks {
		if tok.IsWord("collate") {
			return "", false
		}
		b.WriteByte('|')
		switch tok.Kind {
		case TokString, TokDollarString:
			b.WriteString("s:")
			if tok.Prefix != 0 {
				b.WriteByte(tok.Prefix)
			}
		case TokNumber:
			if strings.ContainsAny(tok.Text, ".eE") {
				b.WriteString("nf")
			} else {
				b.WriteString("ni")
			}
		case TokParam:
			b.WriteByte('p')
		case TokQuotedIdent:
			b.WriteString("q:")
			b.WriteString(strconv.Itoa(len(tok.Text)))
			b.WriteByte(':')
			b.WriteString(tok.Text)
		case TokWord:
			b.WriteString("w:")
			b.WriteString(strconv.Itoa(len(tok.Text)))
			b.WriteByte(':')
			b.WriteString(tok.Text)
		default:
			b.WriteString("x:")
			b.WriteString(strconv.Itoa(len(tok.Text)))
			b.WriteByte(':')
			b.WriteString(tok.Text)
		}
	}
	return b.String(), true
}

func (e *Engine) extractASTBlueprint(profile Profile, sql []byte, lex LexOutput) (astSemanticBlueprint, bool) {
	isPG := strings.EqualFold(profile.Mode, "postgresql")
	isMySQL := strings.EqualFold(profile.Mode, "mysql")
	if !isPG && !isMySQL {
		return astSemanticBlueprint{}, false
	}
	cacheKey, cacheable := astBlueprintCacheKey(profile.Mode, lex.Tokens)
	if cacheable && e.astCache != nil {
		if bp, ok, hit := e.astCache.get(cacheKey); hit {
			return bp, ok
		}
	}
	rawStr := string(sql)
	leadTrim := len(rawStr) - len(strings.TrimLeftFunc(rawStr, unicode.IsSpace))
	stmtText := strings.TrimSpace(rawStr)
	var bp astSemanticBlueprint
	var ok bool
	if isPG {
		if tree, rewrittenSQL, rewritten, err := parsePostgresASTWithText(stmtText); err == nil {
			qtToks := lex.Tokens
			shift := leadTrim
			if rewritten {
				if rLex, rErr := Tokenize([]byte(rewrittenSQL), profile.Flags()); rErr == nil {
					qtToks = rLex.Tokens
					shift = 0
				}
			}
			bp = extractPGSemanticBlueprint(tree, qtToks, shift)
			projectPGRender(tree, lex.Tokens, leadTrim, rewritten, &bp)
			ok = true
		}
	} else {
		var p *parser.Parser
		if e.astCache != nil {
			p = e.astCache.parsers.Get().(*parser.Parser)
			defer e.astCache.parsers.Put(p)
		}
		stmts, rowAlias, err := ParseMySQLAST(p, stmtText)
		if err == nil {
			bp = extractMySQLSemanticBlueprint(stmts, rowAlias, lex.Tokens, leadTrim)
			projectMySQLRender(stmts, rowAlias, lex.Tokens, leadTrim, &bp)
			ok = true
		}
	}
	if cacheable && e.astCache != nil {
		e.astCache.put(cacheKey, bp, ok)
	}
	return bp, ok
}

// HasAdjacentUnrecognizedPostgresOperator rejects operator spellings that the
// shared tokenizer split into adjacent punctuation. PostgreSQL permits custom
// operator names such as @@; treating two @ tokens as syntax would otherwise
// mark the statement semantically complete without resolving the operator.
func HasAdjacentUnrecognizedPostgresOperator(tokens []Token) bool {
	const postgresOperatorChars = "+-*/<>=~!@#%^&|`?"
	for i := 1; i < len(tokens); i++ {
		left, right := tokens[i-1], tokens[i]
		if left.Kind != TokPunct || right.Kind != TokPunct ||
			left.End != right.Start || len(left.Text) != 1 || len(right.Text) != 1 ||
			!strings.ContainsRune(postgresOperatorChars, rune(left.Text[0])) ||
			!strings.ContainsRune(postgresOperatorChars, rune(right.Text[0])) {
			continue
		}
		return true
	}
	return false
}

// IsPostgresStatementPathUnsafe reports whether a PostgreSQL statement may alter
// session-local relation, search_path, or operator semantics relative to the frozen baseline.
// Fails closed (returns true) when tokenization or AST parsing fails.
func IsPostgresStatementPathUnsafe(sql []byte, lex LexOutput) bool {
	if HasAdjacentUnrecognizedPostgresOperator(lex.Tokens) {
		return true
	}
	if len(lex.Tokens) == 0 {
		return false
	}
	tree, err := ParsePostgresAST(strings.TrimSpace(string(sql)))
	if err != nil {
		return true
	}
	for _, stmt := range tree.Stmts {
		if stmt != nil && pgNodeHasPathUnsafe(stmt.Stmt) {
			return true
		}
	}
	return false
}
