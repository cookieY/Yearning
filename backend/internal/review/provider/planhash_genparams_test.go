// List returns a paginated list (created|id cursor; search = name substring, §18.73 server-side q).
package provider

import (
	"strings"
	"testing"
)

func hashEndpoint(cfg map[string]any) string {
	eps := []Endpoint{{
		ProviderID: "p1", ModelName: "m", ProviderKind: "openai_compatible",
		PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64),
		Configuration: cfg,
	}}
	return PlanHash(eps)
}

func TestPlanHashEmptyOverrideEqualsOmitted(t *testing.T) {
	if hashEndpoint(nil) != hashEndpoint(map[string]any{}) {
		t.Fatal("empty override must produce the same identity as omitted configuration")
	}
	if hashEndpoint(nil) != hashEndpoint(map[string]any{"structured_output_mode": "json_object"}) {
		t.Fatal("system-managed output mode must not enter the plan identity")
	}
}

func TestPlanHashMapOrderIndependent(t *testing.T) {
	a := map[string]any{"reasoning_effort": "high", "max_tokens": 4096.0, "temperature": 0.5}
	b := map[string]any{"temperature": 0.5, "max_tokens": 4096.0, "reasoning_effort": "high"}
	// Get retrieves an entry by ID.
	if hashEndpoint(a) != hashEndpoint(b) {
		t.Fatal("plan hash must not depend on map iteration order")
	}
}

func TestPlanHashEquivalentNumericFormsSameIdentity(t *testing.T) {
	// Insert creates a new row (RowsAffected=1).
	if hashEndpoint(map[string]any{"temperature": 1.0}) != hashEndpoint(map[string]any{"temperature": 1.0}) {
		t.Fatal("equivalent numeric forms must share identity")
	}
	if hashEndpoint(map[string]any{"max_tokens": 1024.0}) != hashEndpoint(map[string]any{"max_tokens": 1024.0}) {
		t.Fatal("equivalent numeric forms must share identity (max_tokens)")
	}
}

func TestPlanHashChangesOnParamChange(t *testing.T) {
	base := hashEndpoint(map[string]any{"max_tokens": 1024.0, "temperature": 0.2, "reasoning_effort": "low"})
	variants := []map[string]any{
		{"max_tokens": 2048.0, "temperature": 0.2, "reasoning_effort": "low"},
		{"max_tokens": 1024.0, "temperature": 0.3, "reasoning_effort": "low"},
		{"max_tokens": 1024.0, "temperature": 0.2, "reasoning_effort": "high"},
		{"max_tokens": 1024.0, "temperature": 0.2},
	}
	for i, v := range variants {
		if hashEndpoint(v) == base {
			t.Fatalf("variant %d must change the plan identity", i)
		}
	}
}

func TestGenerationParamsCanonicalKnownForm(t *testing.T) {
	got := GenerationParamsCanonical(map[string]any{"reasoning_effort": "low", "max_tokens": 512.0, "temperature": 0.25})
	want := "max_tokens=512;reasoning_effort=low;temperature=0.25;"
	if got != want {
		t.Fatalf("canonical form mismatch:\n got %q\nwant %q", got, want)
	}
	if GenerationParamsCanonical(nil) != "" || GenerationParamsCanonical(map[string]any{}) != "" {
		t.Fatal("empty configuration must canonicalize to the empty string")
	}
}

func TestRuleShardingCanonicalAndPlanHash(t *testing.T) {
	if got := RuleShardingCanonical(map[string]any{ConfigKeyEnableRuleSharding: false}); got != "" {
		t.Fatalf("disabled sharding must canonicalize empty, got %q", got)
	}
	if hashEndpoint(nil) != hashEndpoint(map[string]any{ConfigKeyEnableRuleSharding: false}) {
		t.Fatal("disabled rule sharding must keep PlanHash identical to omitted config")
	}
	enabled := map[string]any{
		ConfigKeyEnableRuleSharding:  true,
		ConfigKeySkillShardSize:      float64(25),
		ConfigKeyExpShardSize:        float64(20),
		ConfigKeyMaxShardConcurrency: float64(4),
	}
	if got := RuleShardingCanonical(enabled); got != "enabled=true;skill=25;exp=20;conc=4;" {
		t.Fatalf("unexpected canonical string: %q", got)
	}
	if hashEndpoint(nil) == hashEndpoint(enabled) {
		t.Fatal("enabled rule sharding must alter PlanHash")
	}
	legacyExplicit := map[string]any{
		ConfigKeyEnableRuleSharding:  true,
		ConfigKeyShardingStrategy:    ShardingStrategyLegacyUUID,
		ConfigKeySkillShardSize:      float64(25),
		ConfigKeyExpShardSize:        float64(20),
		ConfigKeyMaxShardConcurrency: float64(4),
	}
	if RuleShardingCanonical(legacyExplicit) != RuleShardingCanonical(enabled) {
		t.Fatalf("explicit legacy_uuid must match omitted strategy canonical string: %q", RuleShardingCanonical(legacyExplicit))
	}
	if hashEndpoint(legacyExplicit) != hashEndpoint(enabled) {
		t.Fatal("explicit legacy_uuid must match omitted strategy PlanHash")
	}
	semantic := map[string]any{
		ConfigKeyEnableRuleSharding:  true,
		ConfigKeyShardingStrategy:    ShardingStrategySemantic,
		ConfigKeySkillShardSize:      float64(25),
		ConfigKeyExpShardSize:        float64(20),
		ConfigKeyMaxShardConcurrency: float64(4),
	}
	if got := RuleShardingCanonical(semantic); got != "enabled=true;skill=25;exp=20;conc=4;strategy=semantic;" {
		t.Fatalf("unexpected semantic canonical string: %q", got)
	}
	if hashEndpoint(semantic) == hashEndpoint(enabled) {
		t.Fatal("semantic sharding strategy must alter PlanHash")
	}
	for _, sz := range []int{35, 40} {
		if got := ResolveRuleShardingConfig(map[string]any{ConfigKeySkillShardSize: float64(sz)}).SkillShardSize; got != sz {
			t.Fatalf("expected skill_shard_size=%d, got %d", sz, got)
		}
	}
	if got := ResolveRuleShardingConfig(map[string]any{ConfigKeySkillShardSize: float64(41)}).SkillShardSize; got != DefaultSkillShardSize {
		t.Fatalf("expected out-of-range skill_shard_size=41 to fall back to %d, got %d", DefaultSkillShardSize, got)
	}
}
