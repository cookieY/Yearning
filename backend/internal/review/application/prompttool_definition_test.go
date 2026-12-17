package application

import (
	"strings"
	"testing"
)

// section 18.66: definition = {knowledge_text, max_severity, version} — finding template surface is retired,
// leaving validation of non-empty/bounded body, severity enum, and version.
func TestValidatePromptToolDefinitionThreeFieldModel(t *testing.T) {
	base := PromptToolDefinition{
		KnowledgeText: "require where",
		MaxSeverity:   "high",
		Version:       1,
	}
	if err := ValidatePromptToolDefinition(base); err != nil {
		t.Fatalf("valid high definition rejected: %v", err)
	}
	crit := base
	crit.MaxSeverity = "critical"
	if err := ValidatePromptToolDefinition(crit); err != nil {
		t.Fatalf("valid critical definition rejected: %v", err)
	}
	for _, nonBlocking := range []string{"info", "low", "medium"} {
		bad := base
		bad.MaxSeverity = nonBlocking
		if err := ValidatePromptToolDefinition(bad); err == nil {
			t.Fatalf("non-blocking max_severity %q accepted on write validation", nonBlocking)
		}
		if err := ValidatePersistedPromptToolDefinition(bad); err != nil {
			t.Fatalf("persisted legacy max_severity %q rejected on read/snapshot validation: %v", nonBlocking, err)
		}
	}
	bad := base
	bad.MaxSeverity = "severe"
	if err := ValidatePromptToolDefinition(bad); err == nil {
		t.Fatal("unknown max_severity accepted")
	}
	bad = base
	bad.MaxSeverity = ""
	if err := ValidatePromptToolDefinition(bad); err == nil {
		t.Fatal("empty max_severity accepted")
	}
	bad = base
	bad.KnowledgeText = "   "
	if err := ValidatePromptToolDefinition(bad); err == nil {
		t.Fatal("blank knowledge_text accepted")
	}
}

func TestPromptToolPreviewEmitsConfiguredBlockingSeverity(t *testing.T) {
	highRendered := renderPromptToolInjection("rule-high", nil, PromptToolDefinition{
		KnowledgeText: "require where",
		MaxSeverity:   "high",
		Version:       1,
	})
	if !strings.Contains(highRendered, "effective_severity: high (every actual violation of this mandatory rule is High and blocks submission)") {
		t.Fatalf("effective High policy missing:\n%s", highRendered)
	}
	if strings.Contains(highRendered, "legacy_max_severity_compatibility") {
		t.Fatalf("legacy compatibility metadata must not be rendered:\n%s", highRendered)
	}

	critRendered := renderPromptToolInjection("rule-crit", nil, PromptToolDefinition{
		KnowledgeText: "require where",
		MaxSeverity:   "critical",
		Version:       1,
	})
	if !strings.Contains(critRendered, "effective_severity: critical (every actual violation of this mandatory rule is Critical and blocks submission)") {
		t.Fatalf("effective Critical policy missing:\n%s", critRendered)
	}

	legacyRendered := renderPromptToolInjection("rule-legacy", nil, PromptToolDefinition{
		KnowledgeText: "require where",
		MaxSeverity:   "medium",
		Version:       1,
	})
	if !strings.Contains(legacyRendered, "effective_severity: critical") {
		t.Fatalf("legacy non-blocking rule must fail closed to critical:\n%s", legacyRendered)
	}
}
