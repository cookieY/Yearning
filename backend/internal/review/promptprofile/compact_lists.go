package promptprofile

import (
	"fmt"
	"strings"
)

const (
	// MaxInlineListItems caps VALUES tuples and IN-list elements preserved verbatim in SAN SQL.
	MaxInlineListItems = 16
	// CompactListHeadItems is the prefix count kept when compacting oversized IN lists.
	CompactListHeadItems = 8
	// CompactListTailItems is the suffix count kept when compacting oversized IN lists.
	CompactListTailItems = 2
	// CompactValuesHeadTuples is the prefix tuple count kept when compacting oversized VALUES batches.
	CompactValuesHeadTuples = 3
	// CompactValuesTailTuples is the suffix tuple count kept when compacting oversized VALUES batches.
	CompactValuesTailTuples = 1
)

// CompactOversizedSQLLists compacts oversized VALUES (...),(...) batches and IN (...) literal lists
// into bounded head/tail samples with a valid SQL block-comment omission marker so SAN prompts stay
// within model context budgets while remaining syntactically valid.
func CompactOversizedSQLLists(sqlText string, maxItems int) string {
	if maxItems <= 0 || sqlText == "" {
		return sqlText
	}
	var out strings.Builder
	out.Grow(len(sqlText))

	n := len(sqlText)
	i := 0
	changed := false
	for i < n {
		if skipped, ok := skipQuotedOrComment(sqlText, i); ok {
			out.WriteString(sqlText[i:skipped])
			i = skipped
			continue
		}
		if isWordStartByte(sqlText[i]) && (i == 0 || !isWordContByte(sqlText[i-1])) {
			end := scanWordEnd(sqlText, i)
			word := sqlText[i:end]
			lower := strings.ToLower(word)
			if lower == "values" || lower == "value" {
				if compacted, nextIdx, ok := compactValuesClause(sqlText, i, end, maxItems); ok {
					out.WriteString(compacted)
					i = nextIdx
					changed = true
					continue
				}
			} else if lower == "in" {
				if compacted, nextIdx, ok := compactInClause(sqlText, i, end, maxItems); ok {
					out.WriteString(compacted)
					i = nextIdx
					changed = true
					continue
				}
			}
			out.WriteString(word)
			i = end
			continue
		}
		out.WriteByte(sqlText[i])
		i++
	}
	if !changed {
		return sqlText
	}
	return out.String()
}

func compactValuesClause(sqlText string, kwStart, kwEnd, maxItems int) (string, int, bool) {
	firstParen := skipWSAndComments(sqlText, kwEnd)
	if firstParen >= len(sqlText) || sqlText[firstParen] != '(' {
		return "", 0, false
	}
	type span struct{ start, end int }
	var tuples []span
	pos := firstParen
	for pos < len(sqlText) && sqlText[pos] == '(' {
		closeIdx, ok := findMatchingParen(sqlText, pos)
		if !ok {
			return "", 0, false
		}
		tuples = append(tuples, span{start: pos, end: closeIdx + 1})
		after := skipWSAndComments(sqlText, closeIdx+1)
		if after >= len(sqlText) || sqlText[after] != ',' {
			pos = closeIdx + 1
			break
		}
		nextTuple := skipWSAndComments(sqlText, after+1)
		if nextTuple >= len(sqlText) || sqlText[nextTuple] != '(' {
			pos = closeIdx + 1
			break
		}
		pos = nextTuple
	}
	if len(tuples) <= maxItems {
		return "", 0, false
	}
	head := min(CompactValuesHeadTuples, len(tuples))
	tail := min(CompactValuesTailTuples, len(tuples)-head)
	omitted := len(tuples) - head - tail
	if omitted <= 0 {
		return "", 0, false
	}
	var b strings.Builder
	b.WriteString(sqlText[kwStart:firstParen])
	for idx := 0; idx < head; idx++ {
		if idx > 0 {
			b.WriteString(", ")
		}
		b.WriteString(sqlText[tuples[idx].start:tuples[idx].end])
	}
	fmt.Fprintf(&b, ", /* ... +%d more rows omitted ... */ ", omitted)
	for idx := len(tuples) - tail; idx < len(tuples); idx++ {
		if idx > len(tuples)-tail {
			b.WriteString(", ")
		}
		b.WriteString(sqlText[tuples[idx].start:tuples[idx].end])
	}
	return b.String(), tuples[len(tuples)-1].end, true
}

func compactInClause(sqlText string, kwStart, kwEnd, maxItems int) (string, int, bool) {
	openParen := skipWSAndComments(sqlText, kwEnd)
	if openParen >= len(sqlText) || sqlText[openParen] != '(' {
		return "", 0, false
	}
	closeParen, ok := findMatchingParen(sqlText, openParen)
	if !ok {
		return "", 0, false
	}
	innerStart := skipWSAndComments(sqlText, openParen+1)
	if innerStart < closeParen && isWordStartByte(sqlText[innerStart]) {
		firstEnd := scanWordEnd(sqlText, innerStart)
		firstLower := strings.ToLower(sqlText[innerStart:firstEnd])
		if firstLower == "select" || firstLower == "with" {
			return "", 0, false
		}
	}
	items := splitTopLevelCommaItems(sqlText[openParen+1 : closeParen])
	if len(items) <= maxItems {
		return "", 0, false
	}
	head := min(CompactListHeadItems, len(items))
	tail := min(CompactListTailItems, len(items)-head)
	omitted := len(items) - head - tail
	if omitted <= 0 {
		return "", 0, false
	}
	var b strings.Builder
	b.WriteString(sqlText[kwStart:openParen])
	b.WriteByte('(')
	b.WriteString(strings.Join(items[:head], ", "))
	fmt.Fprintf(&b, ", /* ... +%d more items omitted ... */ ", omitted)
	b.WriteString(strings.Join(items[len(items)-tail:], ", "))
	b.WriteByte(')')
	return b.String(), closeParen + 1, true
}

func splitTopLevelCommaItems(body string) []string {
	var items []string
	depth := 0
	start := 0
	i := 0
	for i < len(body) {
		if skipped, ok := skipQuotedOrComment(body, i); ok {
			i = skipped
			continue
		}
		switch body[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				item := strings.TrimSpace(body[start:i])
				if item != "" {
					items = append(items, item)
				}
				start = i + 1
			}
		}
		i++
	}
	if tail := strings.TrimSpace(body[start:]); tail != "" {
		items = append(items, tail)
	}
	return items
}

func skipSQLComment(s string, i int) (int, bool) {
	n := len(s)
	switch s[i] {
	case '#':
		j := i + 1
		for j < n && s[j] != '\n' {
			j++
		}
		return j, true
	case '-':
		if i+1 < n && s[i+1] == '-' {
			j := i + 2
			for j < n && s[j] != '\n' {
				j++
			}
			return j, true
		}
	case '/':
		if i+1 < n && s[i+1] == '*' {
			if closeIdx := strings.Index(s[i+2:], "*/"); closeIdx >= 0 {
				return i + 2 + closeIdx + 2, true
			}
			return n, true
		}
	}
	return i, false
}

func skipQuotedOrComment(s string, i int) (int, bool) {
	switch s[i] {
	case '\'':
		return scanQuotedLiteral(s, i, '\'', true), true
	case '"':
		return scanQuotedLiteral(s, i, '"', false), true
	case '`':
		return scanQuotedLiteral(s, i, '`', false), true
	}
	return skipSQLComment(s, i)
}

func scanQuotedLiteral(s string, start int, quote byte, allowBackslash bool) int {
	n := len(s)
	i := start + 1
	for i < n {
		if allowBackslash && s[i] == '\\' {
			i += 2
			continue
		}
		if s[i] == quote {
			if i+1 < n && s[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return n
}

func skipWSAndComments(s string, i int) int {
	n := len(s)
	for i < n {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			if next, ok := skipSQLComment(s, i); ok {
				i = next
				continue
			}
			return i
		}
	}
	return i
}

func findMatchingParen(s string, openIdx int) (int, bool) {
	depth := 0
	i := openIdx
	n := len(s)
	for i < n {
		if skipped, ok := skipQuotedOrComment(s, i); ok {
			i = skipped
			continue
		}
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, true
			}
		}
		i++
	}
	return 0, false
}

func isWordStartByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isWordContByte(b byte) bool {
	return isWordStartByte(b) || (b >= '0' && b <= '9')
}

func scanWordEnd(s string, start int) int {
	i := start
	for i < len(s) && isWordContByte(s[i]) {
		i++
	}
	return i
}
