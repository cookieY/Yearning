package application

import (
	"regexp"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

var reCreateTableHead = regexp.MustCompile(`(?is)^create\s+(?:(?:global\s+|local\s+)?temporary\s+|temp\s+|unlogged\s+)?table\s+(?:if\s+not\s+exists\s+)?`)

func isAlterAfterPositionToken(toks []fingerprint.Token, i int, seenColAction bool) bool {
	if !seenColAction || i+1 >= len(toks) {
		return false
	}
	if i > 0 {
		prev := toks[i-1]
		if prev.IsWord("rename") || prev.IsWord("add") || prev.IsWord("column") ||
			prev.IsWord("drop") || prev.IsWord("alter") || prev.IsWord("to") {
			return false
		}
	}
	nextKind := toks[i+1].Kind
	return nextKind == fingerprint.TokWord || nextKind == fingerprint.TokQuotedIdent
}

func isAlterFirstPositionToken(toks []fingerprint.Token, i int, seenColAction bool) bool {
	if !seenColAction {
		return false
	}
	if i > 0 {
		prev := toks[i-1]
		if prev.IsWord("nulls") || prev.IsWord("add") || prev.IsWord("column") ||
			prev.IsWord("drop") || prev.IsWord("rename") || prev.IsWord("alter") || prev.IsWord("to") {
			return false
		}
	}
	return i+1 >= len(toks) || toks[i+1].IsPunct(",") || toks[i+1].IsPunct(";")
}

func hasAlterColumnPosition(sql []byte) bool {
	lex, err := fingerprint.Tokenize(sql, fingerprint.DialectFlags{
		BacktickIdent:            true,
		DoubleQuoteIdent:         true,
		BackslashEscape:          true,
		HashLineComment:          true,
		ExecutableVersionComment: true,
		DollarQuote:              true,
		DollarParam:              true,
		NestedBlockComment:       true,
	})
	if err != nil {
		return reAfterFirst.Match(sql)
	}
	seenColAction := false
	for i, tok := range lex.Tokens {
		switch {
		case tok.IsWord("add") || tok.IsWord("modify") || tok.IsWord("change"):
			seenColAction = true
		case tok.IsWord("after"):
			if isAlterAfterPositionToken(lex.Tokens, i, seenColAction) {
				return true
			}
		case tok.IsWord("first"):
			if isAlterFirstPositionToken(lex.Tokens, i, seenColAction) {
				return true
			}
		}
	}
	return false
}

func populateCreateIndexFacts(f *stmtFacts, s string) {
	m := reCreateIndex.FindStringSubmatch(s)
	idx := reCreateIndex.FindStringSubmatchIndex(s)
	idxName := ""
	if m != nil && m[1] != "" {
		idxName = strings.ToLower(strings.Trim(m[1], "`\""))
		if dot := strings.LastIndex(idxName, "."); dot >= 0 {
			idxName = idxName[dot+1:]
		}
	}
	parts := 1
	if len(idx) >= 2 && idx[1] > 0 && idx[1]-1 < len(s) && s[idx[1]-1] == '(' {
		depth := 1
		for i := idx[1]; i < len(s) && depth > 0; i++ {
			switch s[i] {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 1 {
					parts++
				}
			}
		}
	}
	unnamed := int64(0)
	prefixOK := true
	if idxName == "" {
		unnamed = 1
	} else if !strings.HasPrefix(idxName, "idx_") && !strings.HasPrefix(idxName, "uniq_") {
		prefixOK = false
	}
	f.set("ddl_has_primary_key", false)
	f.set("ddl_has_foreign_key", false)
	f.set("ddl_has_partition", false)
	f.set("ddl_table_comment_present", false)
	f.set("ddl_has_float_double", false)
	f.set("ddl_has_special_type", false)
	f.set("ddl_column_comment_count", int64(0))
	f.set("ddl_column_count", int64(0))
	f.set("ddl_not_null_count", int64(0))
	f.set("ddl_default_count", int64(0))
	f.set("ddl_index_count", int64(1))
	f.set("ddl_index_max_key_parts", int64(parts))
	f.set("ddl_index_unnamed_count", unnamed)
	f.set("ddl_index_prefix_conformant", prefixOK)
	f.set("ddl_max_char_length", int64(0))
	f.set("ddl_max_varchar_length", int64(0))
}

func scanQuotedSpan(s string, i int, quote byte, allowBackslash bool) (nextIdx int, closed bool) {
	ch := s[i]
	if allowBackslash && ch == '\\' && i+1 < len(s) {
		return i + 1, false
	}
	if ch == quote {
		if i+1 < len(s) && s[i+1] == quote {
			return i + 1, false
		}
		return i, true
	}
	return i, false
}

func createTableBody(s string) string {
	loc := reCreateTableHead.FindStringIndex(s)
	if len(loc) < 2 {
		return s
	}
	var activeQuote byte
	open := -1
	for i := loc[1]; i < len(s); i++ {
		if activeQuote != 0 {
			var closed bool
			i, closed = scanQuotedSpan(s, i, activeQuote, activeQuote == '\'')
			if closed {
				activeQuote = 0
			}
			continue
		}
		switch s[i] {
		case '\'', '"', '`':
			activeQuote = s[i]
		case ';':
			return s
		case '(':
			open = i
		}
		if open >= 0 {
			break
		}
	}
	if open < 0 {
		return s
	}
	depth := 1
	inSingle := false
	for i := open + 1; i < len(s) && depth > 0; i++ {
		if inSingle {
			var closed bool
			i, closed = scanQuotedSpan(s, i, '\'', true)
			if closed {
				inSingle = false
			}
			continue
		}
		switch s[i] {
		case '\'':
			inSingle = true
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[open+1 : i]
			}
		}
	}
	return s
}

func splitTopLevelCommaItems(body string) []string {
	var items []string
	start, depth, inSingle := 0, 0, false
	for i := 0; i < len(body); i++ {
		if inSingle {
			var closed bool
			i, closed = scanQuotedSpan(body, i, '\'', true)
			if closed {
				inSingle = false
			}
			continue
		}
		switch body[i] {
		case '\'':
			inSingle = true
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				items = append(items, body[start:i])
				start = i + 1
			}
		}
	}
	if start < len(body) {
		items = append(items, body[start:])
	}
	return items
}

func collectPGCommentMaps(aggs []aggregatedGroup) (map[string]bool, map[string]map[string]bool) {
	tableCommented := make(map[string]bool)
	colCommented := make(map[string]map[string]bool)
	for _, g := range aggs {
		sql := g.representativeAnonymizedSQL
		if rePGTableCommentStmt.MatchString(sql) {
			for _, obj := range g.objects {
				if obj.Kind == "table" && obj.Token != "" {
					tableCommented[obj.SchemaToken+"\x00"+obj.Token] = true
				}
			}
			continue
		}
		if !rePGColumnCommentStmt.MatchString(sql) {
			continue
		}
		for _, obj := range g.objects {
			if obj.Kind != "column" || obj.ParentToken == "" || obj.Token == "" {
				continue
			}
			tblKey := obj.SchemaToken + "\x00" + obj.ParentToken
			cols := colCommented[tblKey]
			if cols == nil {
				cols = make(map[string]bool)
				colCommented[tblKey] = cols
			}
			cols[obj.Token] = true
		}
	}
	return tableCommented, colCommented
}

func applyPGCreateCommentFacts(g *aggregatedGroup, tableCommented map[string]bool, colCommented map[string]map[string]bool) {
	if g.repOperation != "create" || g.facts.m == nil {
		return
	}
	cols, ok := g.facts.m["ddl_column_count"].(int64)
	if !ok || cols <= 0 {
		return
	}
	g.facts.m["ddl_has_special_type"] = hasPGSpecialType(g.representativeAnonymizedSQL)
	for _, obj := range g.objects {
		if obj.Kind != "table" || obj.Relation != fingerprint.RelationDefine || obj.Token == "" {
			continue
		}
		tblKey := obj.SchemaToken + "\x00" + obj.Token
		if tableCommented[tblKey] {
			g.facts.m["ddl_table_comment_present"] = true
		}
		if n := int64(len(colCommented[tblKey])); n > 0 {
			if existing, hasPrev := g.facts.m["ddl_column_comment_count"].(int64); !hasPrev || n > existing {
				g.facts.m["ddl_column_comment_count"] = n
			}
		}
		return
	}
}

// applyPostgresGroupFactRefinements reconciles PostgreSQL CREATE TABLE statistical
// facts across statement groups: exempts PG TEXT/JSONB from ddl_has_special_type and
// incorporates companion COMMENT ON TABLE/COLUMN groups into table/column comment facts.
func applyPostgresGroupFactRefinements(aggs []aggregatedGroup) {
	if len(aggs) == 0 {
		return
	}
	tableCommented, colCommented := collectPGCommentMaps(aggs)
	for i := range aggs {
		applyPGCreateCommentFacts(&aggs[i], tableCommented, colCommented)
	}
}
