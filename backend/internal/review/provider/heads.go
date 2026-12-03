package provider

import (
	"bytes"
	"fmt"
	"strings"
)

// ConfigKeyAllowedHeads is the optional JSON configuration key restricting
// which AI task heads may dispatch requests to an Endpoint.
const ConfigKeyAllowedHeads = "allowed_heads"

// Canonical AI task heads routed across YearningX.
const (
	HeadAIReview     = "ai-review"
	HeadAIAssistant  = "ai-assistant"
	HeadAIDiagnose   = "ai-diagnose"
	HeadPromptToolAI = "prompttool_ai"
)

// NormalizeHead canonicalizes head aliases into one of the four supported task heads.
func NormalizeHead(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case HeadAIReview, "review":
		return HeadAIReview, true
	case HeadAIAssistant, "assistant":
		return HeadAIAssistant, true
	case HeadAIDiagnose, "diagnose", "diagnostics":
		return HeadAIDiagnose, true
	case HeadPromptToolAI, "prompttool-ai", "prompttool":
		return HeadPromptToolAI, true
	default:
		return "", false
	}
}

// ValidateAllowedHeadsValue validates and deduplicates an optional allowed_heads configuration value.
// An empty slice is accepted and clears head restrictions so the provider serves all heads.
func ValidateAllowedHeadsValue(v any) ([]string, error) {
	var rawHeads []string
	switch typed := v.(type) {
	case []string:
		rawHeads = typed
	case []any:
		rawHeads = make([]string, 0, len(typed))
		for _, elem := range typed {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("allowed_heads must be an array of head names (ai-review, ai-assistant, ai-diagnose, prompttool_ai)")
			}
			rawHeads = append(rawHeads, s)
		}
	default:
		return nil, fmt.Errorf("allowed_heads must be an array of head names (ai-review, ai-assistant, ai-diagnose, prompttool_ai)")
	}

	seen := make(map[string]bool, len(rawHeads))
	out := make([]string, 0, len(rawHeads))
	for _, raw := range rawHeads {
		canonical, ok := NormalizeHead(raw)
		if !ok {
			return nil, fmt.Errorf("unknown allowed_heads entry %q (allowed: ai-review, ai-assistant, ai-diagnose, prompttool_ai)", raw)
		}
		if !seen[canonical] {
			seen[canonical] = true
			out = append(out, canonical)
		}
	}
	return out, nil
}

// ParseAllowedHeads inspects cfg[ConfigKeyAllowedHeads] and distinguishes an
// unrestricted configuration (absent, nil, or valid empty slice: restricted=false, valid=true)
// from an explicit head allowlist (restricted=true, valid=true) and a malformed value
// (restricted=true, valid=false, which callers must treat fail-closed).
func ParseAllowedHeads(cfg map[string]any) (heads []string, restricted bool, valid bool) {
	if cfg == nil {
		return nil, false, true
	}
	raw, exists := cfg[ConfigKeyAllowedHeads]
	if !exists || raw == nil {
		return nil, false, true
	}
	validated, err := ValidateAllowedHeadsValue(raw)
	if err != nil {
		return nil, true, false
	}
	if len(validated) == 0 {
		return nil, false, true
	}
	return validated, true, true
}

// AllowedHeads returns the normalized deduplicated allowed_heads list from cfg,
// or nil if absent, empty, or invalid.
func AllowedHeads(cfg map[string]any) []string {
	heads, _, valid := ParseAllowedHeads(cfg)
	if !valid || len(heads) == 0 {
		return nil
	}
	return heads
}

// AllowsHead reports whether the Endpoint permits requests from head.
// When allowed_heads is omitted, nil, or an empty slice, all valid heads are permitted.
// When allowed_heads is present and malformed, AllowsHead fails closed (returns false).
func (e Endpoint) AllowsHead(head string) bool {
	heads, restricted, valid := ParseAllowedHeads(e.Configuration)
	if !valid {
		return false
	}
	target, ok := NormalizeHead(head)
	if !ok {
		return false
	}
	if !restricted {
		return true
	}
	for _, h := range heads {
		if h == target {
			return true
		}
	}
	return false
}

// FilterEndpointsForHead filters endpoints by head while preserving ascending priority order.
// When head is empty, a shallow copy of endpoints is returned unchanged.
func FilterEndpointsForHead(endpoints []Endpoint, head string) []Endpoint {
	if strings.TrimSpace(head) == "" {
		return append([]Endpoint(nil), endpoints...)
	}
	out := make([]Endpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		if ep.AllowsHead(head) {
			out = append(out, ep)
		}
	}
	return out
}

func isFenceTagChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func unwrapMarkdownJSONFence(trimmed []byte) []byte {
	if len(trimmed) < 6 || !bytes.HasPrefix(trimmed, []byte("```")) || !bytes.HasSuffix(trimmed, []byte("```")) {
		return trimmed
	}
	inner := trimmed[3 : len(trimmed)-3]
	if nl := bytes.IndexByte(inner, '\n'); nl >= 0 && len(bytes.TrimSpace(inner[:nl])) == 0 {
		return bytes.TrimSpace(inner[nl+1:])
	}
	trimmedInner := bytes.TrimSpace(inner)
	if len(trimmedInner) == 0 || trimmedInner[0] == '{' || trimmedInner[0] == '[' {
		return trimmedInner
	}
	if len(trimmedInner) >= 4 && strings.EqualFold(string(trimmedInner[:4]), "json") {
		if len(trimmedInner) == 4 || !isFenceTagChar(trimmedInner[4]) {
			return bytes.TrimSpace(trimmedInner[4:])
		}
	}
	return trimmed
}
