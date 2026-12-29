// target_tables.go Target table discovery for AI Assistant turns.
package application

import (
	"context"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/assistant/domain"
	"github.com/cookieY/YearningX/backend/internal/assistant/privacy"
	"github.com/cookieY/YearningX/backend/internal/assistant/tool"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

const maxHistoryContextTables = 4

// resolveTablesToDescribe extracts target tables from authoritative sources (explicit target_table
// and input_sql) and supplements them only with live catalog-verified table names referenced at
// identifier boundaries in the natural-language prompt. Unverified SQL extraction over natural-language
// prose runs only as a fallback when no authoritative tables exist and catalog listing is unavailable,
// preventing English verbs like "Update note ..." from registering column names as phantom tables.
func (s *Services) resolveTablesToDescribe(
	ctx context.Context,
	dsTarget tool.DatasourceTarget,
	schemaName string,
	targetTable string,
	inputSQL string,
	content string,
	profile fingerprint.Profile,
) []string {
	tables, _ := s.resolveTablesAndCatalogToDescribe(ctx, dsTarget, schemaName, targetTable, inputSQL, content, profile)
	return tables
}

func (s *Services) resolveTablesAndCatalogToDescribe(
	ctx context.Context,
	dsTarget tool.DatasourceTarget,
	schemaName string,
	targetTable string,
	inputSQL string,
	content string,
	profile fingerprint.Profile,
) ([]string, []string) {
	tables, catalogTables, _ := s.resolveTablesAndCatalogForTurn(ctx, dsTarget, schemaName, targetTable, inputSQL, content, nil, profile)
	return tables, catalogTables
}

func (s *Services) resolveTablesAndCatalogForTurn(
	ctx context.Context,
	dsTarget tool.DatasourceTarget,
	schemaName string,
	targetTable string,
	inputSQL string,
	content string,
	priorDraft *persistedDraftPayload,
	profile fingerprint.Profile,
) ([]string, []string, int) {
	tables := collectTargetTables(targetTable, inputSQL, "", profile)
	seen := make(map[string]bool, len(tables))
	for _, tbl := range tables {
		seen[strings.ToLower(tbl)] = true
	}
	listedFromCatalog, catalogTables, catalogByLow := s.listCatalogTables(ctx, dsTarget, schemaName)
	lowContent := strings.ToLower(content)
	for _, clean := range catalogTables {
		lowTbl := strings.ToLower(clean)
		if !seen[lowTbl] && mentionsIdentifier(lowContent, lowTbl) {
			seen[lowTbl] = true
			tables = append(tables, clean)
		}
	}
	directCount := len(tables)

	if directCount == 0 && priorDraft != nil {
		tables = appendPriorDraftTables(tables, seen, priorDraft, listedFromCatalog, catalogByLow, profile)
	}
	if listedFromCatalog && len(tables) == 0 && len(catalogTables) == 1 {
		tables = append(tables, catalogTables[0])
	}
	if !listedFromCatalog && len(tables) == 0 {
		tables = collectTargetTables("", "", content, profile)
	}
	return tables, catalogTables, directCount
}

func (s *Services) listCatalogTables(
	ctx context.Context,
	dsTarget tool.DatasourceTarget,
	schemaName string,
) (bool, []string, map[string]string) {
	if s.Authorizer == nil || s.Authorizer.Catalog == nil {
		return false, nil, nil
	}
	allTables, err := s.Authorizer.Catalog.ListTables(ctx, dsTarget, schemaName)
	if err != nil {
		return false, nil, nil
	}
	catalogTables := make([]string, 0, len(allTables))
	catalogByLow := make(map[string]string, len(allTables))
	for _, tbl := range allTables {
		clean := strings.TrimSpace(tbl)
		if clean == "" {
			continue
		}
		catalogTables = append(catalogTables, clean)
		catalogByLow[strings.ToLower(clean)] = clean
	}
	return true, catalogTables, catalogByLow
}

func appendPriorDraftTables(
	tables []string,
	seen map[string]bool,
	priorDraft *persistedDraftPayload,
	listedFromCatalog bool,
	catalogByLow map[string]string,
	profile fingerprint.Profile,
) []string {
	candidates := append([]string(nil), priorDraft.ReferencedTables...)
	if strings.TrimSpace(priorDraft.SQLText) != "" {
		candidates = append(candidates, ExtractTablesFromSQL(priorDraft.SQLText, profile)...)
	}
	for _, raw := range candidates {
		tbl := stripSchemaPrefix(raw)
		if tbl == "" {
			continue
		}
		low := strings.ToLower(tbl)
		if seen[low] {
			continue
		}
		if !listedFromCatalog {
			seen[low] = true
			tables = append(tables, tbl)
			continue
		}
		if canonical, ok := catalogByLow[low]; ok {
			seen[low] = true
			tables = append(tables, canonical)
		}
	}
	return tables
}

// collectHistoryTablesForScrubbing discovers catalog-verified tables mentioned in recent history
// for privacy-session scrubbing only (never injected into LLM metadata or knowledge prompts).
// User turns are scanned before assistant prose so distractor words cannot starve earlier turns.
func collectHistoryTablesForScrubbing(
	catalogTables []string,
	alreadyRegistered map[string]bool,
	existingHistory []domain.MessageView,
	keepRecent int,
) []string {
	if len(catalogTables) == 0 || len(existingHistory) == 0 {
		return nil
	}
	if keepRecent <= 0 {
		keepRecent = DefaultKeepRecentMessages
	}
	start := 0
	if len(existingHistory) > keepRecent {
		start = len(existingHistory) - keepRecent
	}
	seen := make(map[string]bool, len(alreadyRegistered))
	for k, v := range alreadyRegistered {
		if v {
			seen[k] = true
		}
	}
	catalogLow := make([]string, len(catalogTables))
	for i, tbl := range catalogTables {
		catalogLow[i] = strings.ToLower(tbl)
	}
	var out []string
	// Pass 1: register all catalog tables mentioned in user turns (unbounded by assistant-prose cap).
	out = appendMatchingHistoryTables(out, seen, catalogTables, catalogLow, existingHistory[start:], true, -1)
	// Pass 2: supplement up to maxHistoryContextTables from assistant prose.
	out = appendMatchingHistoryTables(out, seen, catalogTables, catalogLow, existingHistory[start:], false, maxHistoryContextTables)
	return out
}

func appendMatchingHistoryTables(
	out []string,
	seen map[string]bool,
	catalogTables []string,
	catalogLow []string,
	msgs []domain.MessageView,
	wantUser bool,
	limit int,
) []string {
	added := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if (msgs[i].Role == string(domain.RoleUser)) != wantUser {
			continue
		}
		lowMsg := strings.ToLower(msgs[i].Content)
		if lowMsg == "" {
			continue
		}
		for j, tbl := range catalogTables {
			if limit >= 0 && added >= limit {
				return out
			}
			lowTbl := catalogLow[j]
			if !seen[lowTbl] && mentionsIdentifier(lowMsg, lowTbl) {
				seen[lowTbl] = true
				out = append(out, tbl)
				added++
			}
		}
	}
	return out
}

func stripSchemaPrefix(raw string) string {
	clean := strings.TrimSpace(raw)
	if dot := strings.LastIndexByte(clean, '.'); dot >= 0 {
		clean = clean[dot+1:]
	}
	return strings.Trim(strings.TrimSpace(clean), "`\"'")
}

func (s *Services) registerHistoryTablesForScrubbing(
	ctx context.Context,
	priv *privacy.TurnPrivacySession,
	dsTarget tool.DatasourceTarget,
	schemaName string,
	alreadyRegistered map[string]bool,
	catalogTables []string,
	existingHistory []domain.MessageView,
) {
	if s.Authorizer == nil || priv == nil {
		return
	}
	keepRecent := s.BudgetConfig.withDefaults().KeepRecentMessages
	for _, tblName := range collectHistoryTablesForScrubbing(catalogTables, alreadyRegistered, existingHistory, keepRecent) {
		_, _ = s.Authorizer.DescribeAuthorizedTable(ctx, priv, dsTarget, schemaName, tblName)
	}
}

func isASCIIIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func mentionsIdentifier(lowText, lowIdent string) bool {
	if lowText == "" || lowIdent == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(lowText[offset:], lowIdent)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(lowIdent)
		leftOK := start == 0 || !isASCIIIdentByte(lowText[start-1])
		rightOK := end == len(lowText) || !isASCIIIdentByte(lowText[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func collectTargetTables(explicitTable, inputSQL, prompt string, profile fingerprint.Profile) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(t string) {
		clean := strings.Trim(strings.TrimSpace(t), "`\"'")
		if clean == "" {
			return
		}
		low := strings.ToLower(clean)
		if !seen[low] {
			seen[low] = true
			out = append(out, clean)
		}
	}
	if explicitTable != "" {
		add(explicitTable)
	}
	if inputSQL != "" {
		for _, t := range ExtractTablesFromSQL(inputSQL, profile) {
			add(t)
		}
	}
	if prompt != "" {
		for _, t := range ExtractTablesFromSQL(prompt, profile) {
			add(t)
		}
	}
	return out
}
