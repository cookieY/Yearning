// rule_sharding_config.go defines canonical configuration keys, bounds, and
// deterministic resolvers for exclusive rule sharding and independent advisory shards.
package provider

import (
	"fmt"
	"math"
)

const (
	ConfigKeyEnableRuleSharding             = "enable_rule_sharding"
	ConfigKeyShardingStrategy               = "sharding_strategy"
	ConfigKeySkillShardSize                 = "skill_shard_size"
	ConfigKeyExpShardSize                   = "exp_shard_size"
	ConfigKeyMaxShardConcurrency            = "max_shard_concurrency"
	ConfigKeyShardingMinTotalRules          = "sharding_min_total_rules"
	ConfigKeyStripDeterministicBuiltinRules = "strip_deterministic_builtin_rules"
	ConfigKeyEnableStreamLoopBreaker        = "enable_stream_loop_breaker"

	ShardingStrategyLegacyUUID = "legacy_uuid"
	ShardingStrategySemantic   = "semantic"

	DefaultSkillShardSize        = 25
	MinSkillShardSize            = 20
	MaxSkillShardSize            = 40
	DefaultExpShardSize          = 20
	MinExpShardSize              = 10
	MaxExpShardSize              = 30
	DefaultMaxShardConcurrency   = 4
	MinMaxShardConcurrency       = 1
	MaxMaxShardConcurrency       = 4
	DefaultShardingMinTotalRules = 0
	MinShardingMinTotalRules     = 0
	MaxShardingMinTotalRules     = 60
)

// RuleShardingConfig holds resolved exclusive rule sharding settings for a provider endpoint.
type RuleShardingConfig struct {
	Enabled             bool
	ShardingStrategy    string
	SkillShardSize      int
	ExpShardSize        int
	MaxShardConcurrency int
	MinTotalRules       int
}

// ValidateShardingStrategy validates a sharding_strategy configuration value.
func ValidateShardingStrategy(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	switch s {
	case ShardingStrategyLegacyUUID, ShardingStrategySemantic:
		return s, true
	default:
		return "", false
	}
}

// ParseBoundedIntConfig parses an integer configuration value encoded as float64, int, or int64
// and validates that it lies within [minVal, maxVal].
func ParseBoundedIntConfig(v any, minVal, maxVal int) (int, bool) {
	var n int
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || t != math.Trunc(t) {
			return 0, false
		}
		if t < float64(minVal) || t > float64(maxVal) {
			return 0, false
		}
		n = int(t)
	case int:
		n = t
	case int64:
		if t < int64(minVal) || t > int64(maxVal) {
			return 0, false
		}
		n = int(t)
	default:
		return 0, false
	}
	if n < minVal || n > maxVal {
		return 0, false
	}
	return n, true
}

// ResolveRuleShardingConfig reads optional rule sharding fields from Endpoint.Configuration,
// applying conservative defaults and clamping invalid values safely.
func ResolveRuleShardingConfig(cfg map[string]any) RuleShardingConfig {
	out := RuleShardingConfig{
		Enabled:             false,
		ShardingStrategy:    ShardingStrategyLegacyUUID,
		SkillShardSize:      DefaultSkillShardSize,
		ExpShardSize:        DefaultExpShardSize,
		MaxShardConcurrency: DefaultMaxShardConcurrency,
		MinTotalRules:       DefaultShardingMinTotalRules,
	}
	if cfg == nil {
		return out
	}
	if enabled, ok := cfg[ConfigKeyEnableRuleSharding].(bool); ok {
		out.Enabled = enabled
	}
	if s, ok := ValidateShardingStrategy(cfg[ConfigKeyShardingStrategy]); ok {
		out.ShardingStrategy = s
	}
	if n, ok := ParseBoundedIntConfig(cfg[ConfigKeySkillShardSize], MinSkillShardSize, MaxSkillShardSize); ok {
		out.SkillShardSize = n
	}
	if n, ok := ParseBoundedIntConfig(cfg[ConfigKeyExpShardSize], MinExpShardSize, MaxExpShardSize); ok {
		out.ExpShardSize = n
	}
	if n, ok := ParseBoundedIntConfig(cfg[ConfigKeyMaxShardConcurrency], MinMaxShardConcurrency, MaxMaxShardConcurrency); ok {
		out.MaxShardConcurrency = n
	}
	if n, ok := ParseBoundedIntConfig(cfg[ConfigKeyShardingMinTotalRules], MinShardingMinTotalRules, MaxShardingMinTotalRules); ok {
		out.MinTotalRules = n
	}
	return out
}

// RuleShardingCanonical returns a deterministic fingerprint fragment when rule sharding is
// enabled, or "" when disabled so PlanHash stays byte-identical for default providers.
func RuleShardingCanonical(cfg map[string]any) string {
	resolved := ResolveRuleShardingConfig(cfg)
	if !resolved.Enabled {
		return ""
	}
	base := fmt.Sprintf("enabled=true;skill=%d;exp=%d;conc=%d;",
		resolved.SkillShardSize, resolved.ExpShardSize, resolved.MaxShardConcurrency)
	if resolved.ShardingStrategy == ShardingStrategySemantic {
		base += "strategy=semantic;"
	}
	if resolved.MinTotalRules > 0 {
		base += fmt.Sprintf("min_total=%d;", resolved.MinTotalRules)
	}
	return base
}

// StripDeterministicBuiltinRulesEnabled reports whether AST-complete built-in rules
// should be stripped from LLM <rules> prompts while remaining enforced in Go guards.
func StripDeterministicBuiltinRulesEnabled(cfg map[string]any) bool {
	if cfg == nil {
		return false
	}
	enabled, ok := cfg[ConfigKeyStripDeterministicBuiltinRules].(bool)
	return ok && enabled
}

// StripDeterministicBuiltinRulesCanonical returns a PlanHash fragment only when
// enabled so default providers remain byte-identical.
func StripDeterministicBuiltinRulesCanonical(cfg map[string]any) string {
	if !StripDeterministicBuiltinRulesEnabled(cfg) {
		return ""
	}
	return "strip_builtin=true;"
}
