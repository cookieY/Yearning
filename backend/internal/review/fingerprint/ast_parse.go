package fingerprint

import (
	"fmt"
	"strings"

	pgnode "github.com/pganalyze/pg_query_go/v6"
	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
	pg_query "github.com/wasilibs/go-pgquery"
)

// MySQLInsertRowAliasMeta records a MySQL 8.0.19+ INSERT ... VALUES/SET ... AS row_alias [(cols)]
// clause stripped so TiDB's parser can accept the statement.
type MySQLInsertRowAliasMeta struct {
	RowAlias       string
	RowAliasQuoted bool
	ColAliases     []string
}

// ParsePostgresAST parses a single PostgreSQL statement using libpg_query (PG 17 WASM).
// If libpg_query rejects PG 18 ALTER TABLE ... ADD [CONSTRAINT name] NOT NULL col [NO INHERIT] [NOT VALID],
// it retries using an equivalent CHECK (col IS NOT NULL) form.
func ParsePostgresAST(stmtText string) (*pgnode.ParseResult, error) {
	tree, _, _, err := parsePostgresASTWithText(stmtText)
	return tree, err
}

func parsePostgresASTWithText(stmtText string) (*pgnode.ParseResult, string, bool, error) {
	tree, err := pg_query.Parse(stmtText)
	if err != nil {
		if rewritten, ok := rewritePG18AddNotNullConstraintForPG17(stmtText); ok {
			if rTree, rErr := pg_query.Parse(rewritten); rErr == nil && rTree != nil && len(rTree.Stmts) > 0 {
				return rTree, rewritten, true, nil
			}
		}
		return nil, "", false, err
	}
	if tree == nil || len(tree.Stmts) == 0 {
		return nil, "", false, fmt.Errorf("empty statement")
	}
	return tree, stmtText, false, nil
}

// ParseMySQLAST parses a MySQL-family statement using TiDB's official parser.
// If TiDB rejects MySQL 8.0.19+ INSERT ... VALUES/SET ... AS row_alias [(cols)] [ON DUPLICATE KEY UPDATE],
// it strips only the verified row-alias clause, re-parses, and returns the stripped alias metadata.
func ParseMySQLAST(p *parser.Parser, stmtText string) ([]ast.StmtNode, MySQLInsertRowAliasMeta, error) {
	if p == nil {
		p = parser.New()
	}
	var meta MySQLInsertRowAliasMeta
	stmts, _, err := p.ParseSQL(stmtText)
	if err != nil {
		if rewritten, rMeta, ok := rewriteMySQLInsertRowAliasForTiDB(stmtText); ok {
			if rStmts, _, rErr := p.ParseSQL(rewritten); rErr == nil && len(rStmts) > 0 {
				stmts, meta, err = rStmts, rMeta, nil
			}
		}
	}
	if err != nil {
		return nil, MySQLInsertRowAliasMeta{}, err
	}
	if len(stmts) == 0 {
		return nil, MySQLInsertRowAliasMeta{}, fmt.Errorf("empty statement")
	}
	for _, node := range stmts {
		if ct, ok := node.(*ast.CreateTableStmt); ok {
			// TiDB's grammar permits bare "CREATE TABLE x" without columns/LIKE/AS SELECT,
			// whereas MySQL strictly requires at least one column definition (Error 4028).
			if len(ct.Cols) == 0 && ct.Select == nil && ct.ReferTable == nil {
				return nil, MySQLInsertRowAliasMeta{}, fmt.Errorf("CREATE TABLE requires at least one column definition")
			}
		}
	}
	out := make([]ast.StmtNode, len(stmts))
	copy(out, stmts)
	return out, meta, nil
}

const maxBuilderGrowHintBytes = 64 * 1024

// boundedBuilderGrowHint returns a capped preallocation hint for strings.Builder.Grow
// without overflowing int arithmetic on large inputs.
func boundedBuilderGrowHint(base, count, stride, maxBytes int) int {
	if maxBytes <= 0 || stride <= 0 {
		return 0
	}
	if base < 0 {
		base = 0
	}
	if base >= maxBytes {
		return maxBytes
	}
	if count <= 0 {
		return base
	}
	rem := maxBytes - base
	if count > rem/stride {
		return maxBytes
	}
	return base + count*stride
}

// QuickSyntaxShapeFromTokens normalizes literals and numbers while keeping identifier spelling,
// quoting, case, and punctuation intact so homogeneous bulk batches can share AST parse results.
func QuickSyntaxShapeFromTokens(tokens []Token) string {
	var b strings.Builder
	if len(tokens) > 0 {
		b.Grow(boundedBuilderGrowHint(0, len(tokens), 5, maxBuilderGrowHintBytes))
	}
	for i, tok := range tokens {
		if i > 0 {
			b.WriteByte(' ')
		}
		switch tok.Kind {
		case TokString, TokDollarString:
			if tok.Prefix != 0 {
				b.WriteByte(tok.Prefix)
			}
			b.WriteString("?s")
		case TokNumber:
			b.WriteByte('#')
		case TokParam:
			b.WriteString("$?")
		case TokQuotedIdent:
			b.WriteByte('"')
			b.WriteString(tok.Text)
			b.WriteByte('"')
		default:
			b.WriteString(tok.Text)
		}
	}
	return b.String()
}

func validTokRange(s string, start, end int) bool {
	return start >= 0 && end >= start && end <= len(s)
}

func isMySQLRowAliasIdent(tok Token) bool {
	if tok.Kind == TokQuotedIdent {
		return true
	}
	if tok.Kind != TokWord {
		return false
	}
	switch tok.Text {
	case "select", "with", "table", "values", "value", "on", "duplicate", "key", "update", "set", "where", "from":
		return false
	default:
		return true
	}
}

func isMySQLODKUAt(toks []Token, idx int) bool {
	return idx+3 < len(toks) &&
		toks[idx].IsWord("on") &&
		toks[idx+1].IsWord("duplicate") &&
		toks[idx+2].IsWord("key") &&
		toks[idx+3].IsWord("update")
}

func matchMySQLRowAliasClause(toks []Token, i int, sawSet bool) (MySQLInsertRowAliasMeta, int, bool) {
	if i+1 >= len(toks) || !isMySQLRowAliasIdent(toks[i+1]) {
		return MySQLInsertRowAliasMeta{}, 0, false
	}
	meta := MySQLInsertRowAliasMeta{
		RowAlias:       toks[i+1].Text,
		RowAliasQuoted: toks[i+1].Kind == TokQuotedIdent,
	}
	endIdx := i + 2
	if endIdx < len(toks) && toks[endIdx].IsPunct("(") {
		if sawSet {
			return MySQLInsertRowAliasMeta{}, 0, false
		}
		var ok bool
		meta.ColAliases, endIdx, ok = parseMySQLRowColAliases(toks, endIdx)
		if !ok {
			return MySQLInsertRowAliasMeta{}, 0, false
		}
	}
	atEnd := endIdx == len(toks) || (endIdx == len(toks)-1 && toks[endIdx].IsPunct(";"))
	if !atEnd && !isMySQLODKUAt(toks, endIdx) {
		return MySQLInsertRowAliasMeta{}, 0, false
	}
	return meta, endIdx, true
}

func parseMySQLRowColAliases(toks []Token, openIdx int) ([]string, int, bool) {
	var cols []string
	idx := openIdx + 1
	for idx < len(toks) && !toks[idx].IsPunct(")") {
		if toks[idx].Kind != TokWord && toks[idx].Kind != TokQuotedIdent {
			return nil, 0, false
		}
		cols = append(cols, toks[idx].Text)
		idx++
		if idx < len(toks) && toks[idx].IsPunct(",") {
			idx++
			if idx < len(toks) && toks[idx].IsPunct(")") {
				return nil, 0, false
			}
			continue
		}
		break
	}
	if len(cols) == 0 || idx >= len(toks) || !toks[idx].IsPunct(")") {
		return nil, 0, false
	}
	return cols, idx + 1, true
}

func rewriteMySQLInsertRowAliasForTiDB(stmtText string) (string, MySQLInsertRowAliasMeta, bool) {
	lex, err := Tokenize([]byte(stmtText), Profile{Engine: "mysql", Mode: "mysql"}.Flags())
	if err != nil || len(lex.Tokens) < 4 || !lex.Tokens[0].IsWord("insert") {
		return "", MySQLInsertRowAliasMeta{}, false
	}
	toks := lex.Tokens
	depth := 0
	sawValues, sawSet := false, false
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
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
		if depth != 0 {
			continue
		}
		if !sawValues && !sawSet {
			if tok.IsWord("select") {
				return "", MySQLInsertRowAliasMeta{}, false
			}
			sawValues = tok.IsWord("values") || tok.IsWord("value")
			sawSet = tok.IsWord("set")
			continue
		}
		if isMySQLODKUAt(toks, i) {
			return "", MySQLInsertRowAliasMeta{}, false
		}
		if !tok.IsWord("as") {
			continue
		}
		meta, endIdx, ok := matchMySQLRowAliasClause(toks, i, sawSet)
		if !ok {
			return "", MySQLInsertRowAliasMeta{}, false
		}
		startByte, endByte := toks[i].Start, toks[endIdx-1].End
		if !validTokRange(stmtText, startByte, endByte) {
			return "", MySQLInsertRowAliasMeta{}, false
		}
		return stmtText[:startByte] + " " + stmtText[endByte:], meta, true
	}
	return "", MySQLInsertRowAliasMeta{}, false
}

func isPGIdentToken(tok Token) bool {
	return tok.Kind == TokWord || tok.Kind == TokQuotedIdent
}

func isPGNotNullColIdent(tok Token) bool {
	if tok.Kind == TokQuotedIdent {
		return true
	}
	if tok.Kind != TokWord {
		return false
	}
	switch tok.Text {
	case "not", "null", "no", "valid", "inherit":
		return false
	default:
		return true
	}
}

type pgByteReplacement struct {
	start int
	end   int
	text  string
}

func skipPGAlterTablePrefix(toks []Token) (int, bool) {
	if len(toks) < 5 || !toks[0].IsWord("alter") || !toks[1].IsWord("table") {
		return 0, false
	}
	p := 2
	if p+1 < len(toks) && toks[p].IsWord("if") && toks[p+1].IsWord("exists") {
		p += 2
	}
	if p < len(toks) && toks[p].IsWord("only") {
		p++
	}
	if p >= len(toks) || !isPGIdentToken(toks[p]) {
		return 0, false
	}
	p++
	if p < len(toks) && toks[p].IsPunct(".") {
		p++
		if p >= len(toks) || !isPGIdentToken(toks[p]) {
			return 0, false
		}
		p++
	}
	if p < len(toks) && toks[p].IsPunct("*") {
		p++
	}
	return p, true
}

func rewritePG18NotNullSpan(stmtText string, toks []Token, s, e int) (pgByteReplacement, bool) {
	if s >= e || !toks[s].IsWord("add") {
		return pgByteReplacement{}, false
	}
	idx := s + 1
	conRaw := ""
	if idx < e && toks[idx].IsWord("constraint") {
		if idx+1 >= e || !isPGIdentToken(toks[idx+1]) || !validTokRange(stmtText, toks[idx+1].Start, toks[idx+1].End) {
			return pgByteReplacement{}, false
		}
		conRaw = stmtText[toks[idx+1].Start:toks[idx+1].End]
		idx += 2
	}
	if idx+2 >= e || !toks[idx].IsWord("not") || !toks[idx+1].IsWord("null") || !isPGNotNullColIdent(toks[idx+2]) {
		return pgByteReplacement{}, false
	}
	colTok := toks[idx+2]
	if !validTokRange(stmtText, colTok.Start, colTok.End) {
		return pgByteReplacement{}, false
	}
	hasNoInherit, hasNotValid, ok := parsePG18NotNullFlags(toks, idx+3, e)
	if !ok || !validTokRange(stmtText, toks[s].Start, toks[e-1].End) {
		return pgByteReplacement{}, false
	}
	var b strings.Builder
	b.WriteString("ADD ")
	if conRaw != "" {
		b.WriteString("CONSTRAINT ")
		b.WriteString(conRaw)
		b.WriteByte(' ')
	}
	b.WriteString("CHECK (")
	b.WriteString(stmtText[colTok.Start:colTok.End])
	b.WriteString(" IS NOT NULL)")
	if hasNoInherit {
		b.WriteString(" NO INHERIT")
	}
	if hasNotValid {
		b.WriteString(" NOT VALID")
	}
	return pgByteReplacement{start: toks[s].Start, end: toks[e-1].End, text: b.String()}, true
}

func parsePG18NotNullFlags(toks []Token, idx, end int) (bool, bool, bool) {
	hasNoInherit, hasNotValid := false, false
	for idx < end {
		switch {
		case !hasNoInherit && idx+1 < end && toks[idx].IsWord("no") && toks[idx+1].IsWord("inherit"):
			hasNoInherit = true
			idx += 2
		case !hasNotValid && idx+1 < end && toks[idx].IsWord("not") && toks[idx+1].IsWord("valid"):
			hasNotValid = true
			idx += 2
		default:
			return false, false, false
		}
	}
	return hasNoInherit, hasNotValid, true
}

func rewritePG18AddNotNullConstraintForPG17(stmtText string) (string, bool) {
	lex, err := Tokenize([]byte(stmtText), Profile{Engine: "postgresql", Mode: "postgresql"}.Flags())
	if err != nil {
		return "", false
	}
	toks := lex.Tokens
	p, ok := skipPGAlterTablePrefix(toks)
	if !ok {
		return "", false
	}
	endTok := len(toks)
	if endTok > p && toks[endTok-1].IsPunct(";") {
		endTok--
	}
	for i := p; i < endTok; i++ {
		if toks[i].IsPunct(";") {
			return "", false
		}
	}
	var reps []pgByteReplacement
	depth, spanStart := 0, p
	for i := p; i < endTok; i++ {
		switch {
		case toks[i].IsPunct("("):
			depth++
		case toks[i].IsPunct(")") && depth > 0:
			depth--
		case depth == 0 && toks[i].IsPunct(","):
			if rep, ok := rewritePG18NotNullSpan(stmtText, toks, spanStart, i); ok {
				reps = append(reps, rep)
			}
			spanStart = i + 1
		}
	}
	if rep, ok := rewritePG18NotNullSpan(stmtText, toks, spanStart, endTok); ok {
		reps = append(reps, rep)
	}
	if len(reps) == 0 {
		return "", false
	}
	var out strings.Builder
	cursor := 0
	for _, r := range reps {
		if r.start < cursor || r.end > len(stmtText) {
			return "", false
		}
		out.WriteString(stmtText[cursor:r.start])
		out.WriteString(r.text)
		cursor = r.end
	}
	out.WriteString(stmtText[cursor:])
	return out.String(), true
}
