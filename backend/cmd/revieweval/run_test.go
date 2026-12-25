//go:build revieweval

package main

import (
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestBuildEvalProviderConfig_StripsManagedOutputModeAndValidatesSharding(t *testing.T) {
	tplCfg := map[string]any{
		"system_prompt_profile":      "san",
		provider.ConfigKeyOutputMode: "json_schema",
		"temperature":                float64(0),
	}

	// Default strategy and preserved structured_output_mode.
	cfg, eff, err := buildEvalProviderConfig(tplCfg, true, "", 25, 20, 4, 0, false)
	if err != nil {
		t.Fatalf("unexpected error with managed structured_output_mode: %v", err)
	}
	if cfg[provider.ConfigKeyOutputMode] != "json_schema" {
		t.Fatalf("expected structured_output_mode preserved in cfgMap, got %v", cfg[provider.ConfigKeyOutputMode])
	}
	if !eff.Enabled || eff.ShardingStrategy != provider.ShardingStrategyLegacyUUID || eff.SkillShardSize != 25 || eff.ExpShardSize != 20 || eff.MaxShardConcurrency != 4 || eff.MinTotalRules != 0 {
		t.Fatalf("unexpected resolved sharding config: %+v", eff)
	}

	// Semantic strategy, sharding_min_total_rules, and widened skill_shard_size bounds (25, 30, 35, 40).
	for _, sz := range []int{25, 30, 35, 40} {
		cfg, eff, err = buildEvalProviderConfig(tplCfg, true, "semantic", sz, 0, 0, 30, true)
		if err != nil {
			t.Fatalf("expected skill_shard_size=%d with semantic strategy to pass, got %v", sz, err)
		}
		if eff.ShardingStrategy != provider.ShardingStrategySemantic || eff.SkillShardSize != sz || eff.MinTotalRules != 30 {
			t.Fatalf("unexpected eff config for sz=%d: %+v", sz, eff)
		}
		if !provider.StripDeterministicBuiltinRulesEnabled(cfg) {
			t.Fatalf("expected strip_deterministic_builtin_rules=true for sz=%d", sz)
		}
		if cfg[provider.ConfigKeyOutputMode] != "json_schema" {
			t.Fatalf("structured_output_mode lost for sz=%d", sz)
		}
	}

	// Explicit legacy_uuid override.
	_, eff, err = buildEvalProviderConfig(tplCfg, true, "legacy_uuid", 30, 0, 0, 0, false)
	if err != nil || eff.ShardingStrategy != provider.ShardingStrategyLegacyUUID || eff.SkillShardSize != 30 {
		t.Fatalf("legacy_uuid override failed: eff=%+v err=%v", eff, err)
	}

	// Single-path + strip_deterministic_builtin_rules must work independently without enabling sharding.
	cfgSingleStrip, effSingleStrip, err := buildEvalProviderConfig(tplCfg, false, "", 0, 0, 0, 0, true)
	if err != nil {
		t.Fatalf("expected single-path + strip_deterministic_builtin_rules to succeed, got %v", err)
	}
	if effSingleStrip.Enabled || !provider.StripDeterministicBuiltinRulesEnabled(cfgSingleStrip) {
		t.Fatalf("unexpected single-path strip config: eff=%+v strip=%v", effSingleStrip, provider.StripDeterministicBuiltinRulesEnabled(cfgSingleStrip))
	}

	// Rejected invalid values.
	badCases := []struct {
		name     string
		strategy string
		skillSz  int
		expSz    int
		maxConc  int
		minTotal int
	}{
		{"invalid_strategy", "random", 0, 0, 0, 0},
		{"skill_too_small", "", 19, 0, 0, 0},
		{"skill_too_large", "", 41, 0, 0, 0},
		{"skill_negative", "", -1, 0, 0, 0},
		{"exp_negative", "", 0, -1, 0, 0},
		{"conc_negative", "", 0, 0, -1, 0},
		{"min_total_negative", "", 0, 0, 0, -1},
		{"min_total_too_large", "", 0, 0, 0, 61},
	}
	for _, tc := range badCases {
		if _, _, err := buildEvalProviderConfig(tplCfg, true, tc.strategy, tc.skillSz, tc.expSz, tc.maxConc, tc.minTotal, false); err == nil {
			t.Fatalf("case %s expected error, got nil", tc.name)
		}
	}

	// Sub-flags must be rejected when sharding is disabled (neither CLI flag nor template enabled).
	for _, tc := range []struct {
		name     string
		strategy string
		skillSz  int
		expSz    int
		maxConc  int
		minTotal int
	}{
		{"strategy_when_disabled", "semantic", 0, 0, 0, 0},
		{"skill_size_when_disabled", "", 30, 0, 0, 0},
		{"exp_size_when_disabled", "", 0, 15, 0, 0},
		{"max_conc_when_disabled", "", 0, 0, 2, 0},
		{"min_total_when_disabled", "", 0, 0, 0, 30},
	} {
		if _, _, err := buildEvalProviderConfig(tplCfg, false, tc.strategy, tc.skillSz, tc.expSz, tc.maxConc, tc.minTotal, false); err == nil {
			t.Fatalf("case %s expected error when sharding disabled, got nil", tc.name)
		}
	}
	// Sub-flags succeed when template already sets enable_rule_sharding=true.
	tplEnabled := map[string]any{
		"system_prompt_profile":              "san",
		provider.ConfigKeyOutputMode:         "json_schema",
		provider.ConfigKeyEnableRuleSharding: true,
	}
	if _, eff, err := buildEvalProviderConfig(tplEnabled, false, "semantic", 35, 0, 0, 35, true); err != nil || !eff.Enabled || eff.ShardingStrategy != provider.ShardingStrategySemantic || eff.SkillShardSize != 35 || eff.MinTotalRules != 35 {
		t.Fatalf("expected template-enabled sharding override to succeed, eff=%+v err=%v", eff, err)
	}
}
