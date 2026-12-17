// finding_normalize.go provides deterministic post-processing for model outputs:
// bounded UUID copy-drift normalization for finding_key, group_id, and evidence_id references,
// and locale-aware scrubbing of internal tool/rule identifiers from user-facing prose.
package application

import (
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

var (
	reSkillOrExpKeyToken      = regexp.MustCompile(`(?i)\b(?:skill|exp)\.[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reIndexMetadataToken      = regexp.MustCompile(`(?i)\bindex_metadata(?:\.indexes)?\b`)
	reTableStatsToken         = regexp.MustCompile(`(?i)\btable_statistics\b`)
	reSchemaMetadataToken     = regexp.MustCompile(`(?i)\bschema_metadata\b`)
	reSafeExplainToken        = regexp.MustCompile(`(?i)\bsafe_explain\b`)
	reDatasourceIdentityToken = regexp.MustCompile(`(?i)\bdatasource_identity\b`)
	reFingerprintGroupIDToken = regexp.MustCompile(`(?i)\bfingerprint_group_ids?\b`)
)

type uuidKeyCandidate struct {
	key  string
	uuid string
}

func splitPrefixedUUIDKey(key string) (prefix string, uuidPart string, ok bool) {
	switch {
	case strings.HasPrefix(key, "skill."):
		prefix = "skill."
	case strings.HasPrefix(key, "exp."):
		prefix = "exp."
	default:
		return "", "", false
	}
	rest := key[len(prefix):]
	if len(rest) != 36 {
		return "", "", false
	}
	if _, err := uuid.Parse(rest); err != nil {
		return "", "", false
	}
	return prefix, strings.ToLower(rest), true
}

// normalizeFindingKey aligns minor model copy drift on finding_key back to the mounted skill/advisory key.
// Ambiguous prefix+suffix splices across multiple mounted rules are rejected untouched.
func normalizeFindingKey(
	rawKey string,
	stageSkills []agent.SkillInjection,
	mandatorySeverities map[string]string,
	advisoryCaps map[string]string,
) (string, string) {
	if _, ok := mandatorySeverities[rawKey]; ok {
		return rawKey, ""
	}
	if _, ok := advisoryCaps[rawKey]; ok {
		return rawKey, ""
	}
	var nameMatch string
	nameMatches := 0
	for _, sk := range stageSkills {
		if _, ok := mandatorySeverities[sk.FindingKey]; ok && strings.EqualFold(sk.Name, rawKey) {
			nameMatch = sk.FindingKey
			nameMatches++
		}
	}
	if nameMatches == 1 {
		return nameMatch, "skill_name"
	}
	prefix, rawUUID, ok := splitPrefixedUUIDKey(rawKey)
	if !ok {
		return rawKey, ""
	}
	candidates := collectPrefixedUUIDKeyCandidates(prefix, mandatorySeverities, advisoryCaps)
	if len(candidates) == 0 {
		return rawKey, ""
	}
	return matchCloseUUIDKey(rawKey, rawUUID, candidates)
}

func collectPrefixedUUIDKeyCandidates(prefix string, mandatorySeverities map[string]string, advisoryCaps map[string]string) []uuidKeyCandidate {
	var candidates []uuidKeyCandidate
	if prefix == "skill." {
		for k := range mandatorySeverities {
			if p, u, valid := splitPrefixedUUIDKey(k); valid && p == prefix {
				candidates = append(candidates, uuidKeyCandidate{key: k, uuid: u})
			}
		}
		return candidates
	}
	for k := range advisoryCaps {
		if p, u, valid := splitPrefixedUUIDKey(k); valid && p == prefix {
			candidates = append(candidates, uuidKeyCandidate{key: k, uuid: u})
		}
	}
	return candidates
}

func matchCloseUUIDKey(rawKey, rawUUID string, candidates []uuidKeyCandidate) (string, string) {
	var editMatch string
	editCount := 0
	for _, c := range candidates {
		if provider.ASCIIEditDistance(rawUUID, c.uuid) <= 2 {
			editMatch = c.key
			editCount++
		}
	}
	if editCount == 1 {
		return editMatch, "uuid_edit_distance"
	}

	rawPrefix := rawUUID[:8]
	rawSuffix := rawUUID[len(rawUUID)-12:]
	var prefixMatches []uuidKeyCandidate
	for _, c := range candidates {
		if c.uuid[:8] == rawPrefix {
			prefixMatches = append(prefixMatches, c)
		}
	}
	if len(prefixMatches) == 1 {
		matched := prefixMatches[0]
		for _, other := range candidates {
			if other.key != matched.key && other.uuid[len(other.uuid)-12:] == rawSuffix {
				return rawKey, ""
			}
		}
		return matched.key, "uuid_prefix"
	}
	return rawKey, ""
}

// normalizeUUIDRef aligns a 36-char UUID reference with <= 2 edit distance when uniquely matched in validIDs.
func normalizeUUIDRef(rawID string, validIDs map[string]bool) (string, bool) {
	if validIDs[rawID] {
		return rawID, false
	}
	if len(rawID) != 36 {
		return rawID, false
	}
	if _, err := uuid.Parse(rawID); err != nil {
		return rawID, false
	}
	lowRaw := strings.ToLower(rawID)
	var match string
	matches := 0
	for cand := range validIDs {
		if len(cand) != 36 {
			continue
		}
		if _, err := uuid.Parse(cand); err != nil {
			continue
		}
		if provider.ASCIIEditDistance(lowRaw, strings.ToLower(cand)) <= 2 {
			match = cand
			matches++
		}
	}
	if matches == 1 {
		return match, true
	}
	return rawID, false
}

func buildSkillNamesByKey(stageSkills []agent.SkillInjection) map[string]string {
	out := make(map[string]string, len(stageSkills))
	for _, sk := range stageSkills {
		if sk.FindingKey != "" && sk.Name != "" {
			out[strings.ToLower(sk.FindingKey)] = sk.Name
		}
	}
	return out
}

// scrubInternalProseIdentifiers replaces leaked internal tool/skill keys in user-facing prose.
func scrubInternalProseIdentifiers(text string, skillNamesByKey map[string]string, outputLocale string) string {
	if text == "" {
		return text
	}
	isEN := outputLocale == "en-US"
	ruleFallback := "\u5ba1\u6838\u89c4\u5219"
	indexMeta := "\u7d22\u5f15\u5143\u6570\u636e"
	tableStats := "\u8868\u7edf\u8ba1\u4fe1\u606f"
	schemaMeta := "\u8868\u7ed3\u6784\u5143\u6570\u636e"
	execPlan := "\u6267\u884c\u8ba1\u5212"
	dsMeta := "\u6570\u636e\u6e90\u4fe1\u606f"
	stmtGroup := "\u8bed\u53e5\u5206\u7ec4"
	if isEN {
		ruleFallback = "review rule"
		indexMeta = "index metadata"
		tableStats = "table statistics"
		schemaMeta = "schema metadata"
		execPlan = "execution plan"
		dsMeta = "datasource metadata"
		stmtGroup = "statement group"
	}
	out := reSkillOrExpKeyToken.ReplaceAllStringFunc(text, func(tok string) string {
		if name := skillNamesByKey[strings.ToLower(tok)]; name != "" {
			return name
		}
		return ruleFallback
	})
	out = reIndexMetadataToken.ReplaceAllString(out, indexMeta)
	out = reTableStatsToken.ReplaceAllString(out, tableStats)
	out = reSchemaMetadataToken.ReplaceAllString(out, schemaMeta)
	out = reSafeExplainToken.ReplaceAllString(out, execPlan)
	out = reDatasourceIdentityToken.ReplaceAllString(out, dsMeta)
	out = reFingerprintGroupIDToken.ReplaceAllString(out, stmtGroup)
	return out
}
