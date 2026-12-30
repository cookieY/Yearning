// validate.go performs Go-side schema validation of structured AI review outputs against
// ai-review-output.schema.json (free-form responses are never accepted as review success).
package provider

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Controlled output vocabularies matching ai-review-output.schema.json enums.
var (
	severitySet = map[string]bool{"info": true, "low": true, "medium": true, "high": true, "critical": true}
	categorySet = map[string]bool{
		"correctness": true, "performance": true, "availability": true,
		"security": true, "governance": true, "compatibility": true, "operability": true,
	}
	factBasisSet = map[string]bool{"evidence": true, "model_only": true}
)

// ValidateOutput verifies all required fields, bounds, unique keys, and fact_basis invariants on r.
func ValidateOutput(r *Response, expectRunID string) error {
	if r.SchemaVersion != 1 {
		return fmt.Errorf("schema_version must be 1, got %d", r.SchemaVersion)
	}
	if r.ReviewRunID != expectRunID {
		if isCloseUUIDCopyDrift(r.ReviewRunID, expectRunID, 2) {
			r.ReviewRunID = expectRunID
		} else {
			return fmt.Errorf("review_run_id mismatch")
		}
	}
	if r.Outcome != "complete" && r.Outcome != "partial" {
		return fmt.Errorf("outcome %q invalid", r.Outcome)
	}
	if n := utf8.RuneCountInString(r.Summary); n < 1 || n > 4000 {
		return fmt.Errorf("summary length %d out of range", n)
	}
	if len(r.Findings) > 1000 {
		return fmt.Errorf("findings exceed 1000")
	}
	seenKeys := map[string]bool{}
	for i, f := range r.Findings {
		if !validFindingKey(f.FindingKey) {
			return fmt.Errorf("findings[%d].finding_key %q invalid", i, f.FindingKey)
		}
		if seenKeys[f.FindingKey] {
			return fmt.Errorf("findings[%d].finding_key duplicate", i)
		}
		seenKeys[f.FindingKey] = true
		if !categorySet[f.Category] {
			return fmt.Errorf("findings[%d].category %q invalid", i, f.Category)
		}
		if !severitySet[f.Severity] {
			return fmt.Errorf("findings[%d].severity %q invalid", i, f.Severity)
		}
		if n := utf8.RuneCountInString(f.Title); n < 1 || n > 200 {
			return fmt.Errorf("findings[%d].title length out of range", i)
		}
		if n := utf8.RuneCountInString(f.Message); n < 1 || n > 4000 {
			return fmt.Errorf("findings[%d].message length out of range", i)
		}
		if utf8.RuneCountInString(f.Suggestion) > 4000 {
			return fmt.Errorf("findings[%d].suggestion too long", i)
		}
		if len(f.FingerprintGroupIDs) < 1 || len(f.FingerprintGroupIDs) > 1000 || !uniqueStrings(f.FingerprintGroupIDs) {
			return fmt.Errorf("findings[%d].fingerprint_group_ids invalid", i)
		}
		if len(f.EvidenceIDs) > 100 || !uniqueStrings(f.EvidenceIDs) {
			return fmt.Errorf("findings[%d].evidence_ids invalid", i)
		}
		if !factBasisSet[f.FactBasis] {
			return fmt.Errorf("findings[%d].fact_basis %q invalid", i, f.FactBasis)
		}
		if f.FactBasis == "evidence" && len(f.EvidenceIDs) < 1 {
			return fmt.Errorf("findings[%d] evidence basis without evidence_ids", i)
		}
		if f.FactBasis == "model_only" && len(f.EvidenceIDs) != 0 {
			return fmt.Errorf("findings[%d] model_only basis cites evidence", i)
		}
	}
	if len(r.ToolRequests) > 100 {
		return fmt.Errorf("tool_requests exceed 100")
	}
	seenCallIDs := map[string]bool{}
	for i, tr := range r.ToolRequests {
		if _, err := uuid.Parse(tr.ToolCallID); err != nil {
			return fmt.Errorf("tool_requests[%d].tool_call_id not a uuid", i)
		}
		if seenCallIDs[tr.ToolCallID] {
			return fmt.Errorf("tool_requests[%d].tool_call_id duplicate", i)
		}
		seenCallIDs[tr.ToolCallID] = true
		if !validToolName(tr.ToolName) {
			return fmt.Errorf("tool_requests[%d].tool_name %q invalid", i, tr.ToolName)
		}
	}
	return nil
}

// validToolName checks lowercase identifier syntax (<= 128 bytes) for requested tool names.
func validToolName(n string) bool {
	if len(n) == 0 || len(n) > 128 {
		return false
	}
	if n[0] < 'a' || n[0] > 'z' {
		return false
	}
	for i := 1; i < len(n); i++ {
		c := n[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validFindingKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	if k[0] < 'a' || k[0] > 'z' {
		return false
	}
	for i := 1; i < len(k); i++ {
		c := k[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func uniqueStrings(ss []string) bool {
	seen := map[string]bool{}
	for _, s := range ss {
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

// isCloseUUIDCopyDrift reports whether got and want are distinct valid 36-char UUIDs within maxDist edits.
func isCloseUUIDCopyDrift(got, want string, maxDist int) bool {
	if len(got) != 36 || len(want) != 36 || got == want {
		return false
	}
	if _, err := uuid.Parse(got); err != nil {
		return false
	}
	if _, err := uuid.Parse(want); err != nil {
		return false
	}
	return ASCIIEditDistance(strings.ToLower(got), strings.ToLower(want)) <= maxDist
}

// ASCIIEditDistance computes Levenshtein edit distance over byte sequences.
func ASCIIEditDistance(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b))
	prev = append(prev, 0)
	for j := range prev {
		prev[j] = j
	}
	curr := make([]int, len(b))
	curr = append(curr, 0)
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			best := prev[j] + 1
			if ins := curr[j-1] + 1; ins < best {
				best = ins
			}
			if sub := prev[j-1] + cost; sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// compileOutputSchema returns the strict JSON Schema enforced on model review outputs.
func compileOutputSchema() any {
	sev := map[string]any{"type": "string", "enum": []string{"info", "low", "medium", "high", "critical"}}
	cat := map[string]any{"type": "string", "enum": []string{"correctness", "performance", "availability", "security", "governance", "compatibility", "operability"}}
	uuidStr := func() map[string]any { return map[string]any{"type": "string"} }
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"schema_version": map[string]any{"type": "integer"},
			"review_run_id":  uuidStr(),
			"outcome":        map[string]any{"type": "string", "enum": []string{"complete", "partial"}},
			"summary":        map[string]any{"type": "string"},
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"finding_key":           map[string]any{"type": "string"},
						"category":              cat,
						"severity":              sev,
						"title":                 map[string]any{"type": "string"},
						"message":               map[string]any{"type": "string"},
						"suggestion":            map[string]any{"type": "string"},
						"fingerprint_group_ids": map[string]any{"type": "array", "items": uuidStr()},
						"evidence_ids":          map[string]any{"type": "array", "items": uuidStr()},
						"fact_basis":            map[string]any{"type": "string", "enum": []string{"evidence", "model_only"}},
					},
					"required": []string{"finding_key", "category", "severity", "title", "message",
						"suggestion", "fingerprint_group_ids", "evidence_ids", "fact_basis"},
					"additionalProperties": false,
				},
			},
			"tool_requests": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"tool_call_id": uuidStr(),
						"tool_name":    map[string]any{"type": "string"},
						"arguments":    map[string]any{"type": "object"},
					},
					"required":             []string{"tool_call_id", "tool_name", "arguments"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"schema_version", "review_run_id", "outcome", "summary", "findings", "tool_requests"},
		"additionalProperties": false,
	}
}
