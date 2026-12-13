package application

import (
	"fmt"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type builtinRuleSpec struct {
	category    string
	maxStatKey  string
	maxParamKey string
	maxFallback int64
	match       func(g provider.AnonymizedGroup, params map[string]any, ctx builtinMatchCtx) bool
}

func deterministicGuardBlockedSummary(locale string, count int) string {
	if locale == "en-US" {
		return fmt.Sprintf("Blocked by enabled built-in review rules (%d violation(s) detected).", count)
	}
	return fmt.Sprintf("\u547d\u4e2d\u5df2\u542f\u7528\u7684\u5185\u7f6e\u5ba1\u6838\u89c4\u5219\uff08\u5171 %d \u9879\u9ad8\u5371\u8fdd\u89c4\uff09\uff0c\u5df2\u963b\u65ad\u63d0\u4ea4\u3002", count)
}

func builtinGroupOp(g provider.AnonymizedGroup) string {
	if op, ok := statementKindOfGroup(g); ok {
		return op
	}
	if m := reShapeOpToken.FindStringSubmatch(g.RepresentativeShape); len(m) == 2 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	return ""
}

func isDDLGroup(g provider.AnonymizedGroup, op string) bool {
	if strings.Contains(strings.ToLower(g.RepresentativeShape), "kind=ddl") {
		return true
	}
	switch op {
	case "create", "alter", "drop", "truncate", "rename":
		return true
	}
	return false
}

func statBoolOK(g provider.AnonymizedGroup, key string) (bool, bool) {
	if g.Statistics == nil {
		return false, false
	}
	v, ok := g.Statistics[key].(bool)
	return v, ok
}

func statBool(g provider.AnonymizedGroup, key string) bool {
	v, ok := statBoolOK(g, key)
	return ok && v
}

func statIntOK(g provider.AnonymizedGroup, key string) (int64, bool) {
	if g.Statistics == nil {
		return 0, false
	}
	switch n := g.Statistics[key].(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func statString(g provider.AnonymizedGroup, key string) string {
	if g.Statistics == nil {
		return ""
	}
	s, _ := g.Statistics[key].(string)
	return strings.ToLower(strings.TrimSpace(s))
}

func paramInt(params map[string]any, key string, fallback int64) int64 {
	if params == nil {
		return fallback
	}
	switch n := params[key].(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return fallback
	}
}

func stringInParamList(val string, raw any) bool {
	val = strings.ToLower(strings.TrimSpace(val))
	switch list := raw.(type) {
	case []string:
		for _, item := range list {
			if strings.EqualFold(strings.TrimSpace(item), val) {
				return true
			}
		}
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok && strings.EqualFold(strings.TrimSpace(s), val) {
				return true
			}
		}
	}
	return false
}

func newBoolBuiltinSpec(category, statKey string) builtinRuleSpec {
	return builtinRuleSpec{
		category: category,
		match: func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
			return statBool(g, statKey)
		},
	}
}

func newNegBoolBuiltinSpec(category, statKey string) builtinRuleSpec {
	return builtinRuleSpec{
		category: category,
		match: func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
			v, ok := statBoolOK(g, statKey)
			return ok && !v
		},
	}
}

func newMaxStatBuiltinSpec(category, statKey, paramKey string, fallback int64) builtinRuleSpec {
	return builtinRuleSpec{
		category: category, maxStatKey: statKey, maxParamKey: paramKey, maxFallback: fallback,
		match: func(g provider.AnonymizedGroup, params map[string]any, _ builtinMatchCtx) bool {
			n, ok := statIntOK(g, statKey)
			return ok && n > paramInt(params, paramKey, fallback)
		},
	}
}

func newCustomBuiltinSpec(category string, match func(provider.AnonymizedGroup, map[string]any, builtinMatchCtx) bool) builtinRuleSpec {
	return builtinRuleSpec{category: category, match: match}
}

var deterministicBuiltinSpecs = map[string]builtinRuleSpec{
	"builtin.ddl-allow-create-view": newBoolBuiltinSpec("compatibility", "ddl_is_create_view"),
	"builtin.ddl-allow-partition":   newBoolBuiltinSpec("compatibility", "ddl_has_partition"),
	"builtin.ddl-column-default-check": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		cols, ok1 := statIntOK(g, "ddl_column_count")
		defs, ok2 := statIntOK(g, "ddl_default_count")
		if !ok1 || !ok2 || cols <= 0 {
			return false
		}
		required := cols - countDefaultExemptColumns(g, ctx.engine)
		return required > 0 && defs < required
	}),
	"builtin.ddl-column-nullable-check": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		cols, ok1 := statIntOK(g, "ddl_column_count")
		nn, ok2 := statIntOK(g, "ddl_not_null_count")
		if !ok1 || !ok2 || cols <= 0 {
			return false
		}
		required := cols - countNotNullExemptColumns(g)
		return required > 0 && nn < required
	}),
	"builtin.ddl-float-double-decimal": newBoolBuiltinSpec("compatibility", "ddl_has_float_double"),
	"builtin.ddl-forbid-column-position-change": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		return ctx.engine != "postgresql" && statBool(g, "ddl_changes_column_position")
	}),
	"builtin.ddl-forbid-column-type-change": newBoolBuiltinSpec("compatibility", "ddl_alters_column_type"),
	"builtin.ddl-forbid-drop-database": newCustomBuiltinSpec("availability", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		return statString(g, "ddl_drop_target") == "database"
	}),
	"builtin.ddl-forbid-drop-other": newCustomBuiltinSpec("availability", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		switch statString(g, "ddl_drop_target") {
		case "view", "index", "trigger", "procedure", "function", "other":
			return true
		}
		return false
	}),
	"builtin.ddl-forbid-drop-table": newCustomBuiltinSpec("availability", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		return statString(g, "ddl_drop_target") == "table"
	}),
	"builtin.ddl-forbid-foreign-key": newBoolBuiltinSpec("compatibility", "ddl_has_foreign_key"),
	"builtin.ddl-forbid-unnamed-index": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		n, ok := statIntOK(g, "ddl_index_unnamed_count")
		return ok && n > 0
	}),
	"builtin.ddl-identifier-keyword": newNegBoolBuiltinSpec("compatibility", "ddl_table_identifier_not_keyword"),
	"builtin.ddl-index-name-prefix":  newNegBoolBuiltinSpec("compatibility", "ddl_index_prefix_conformant"),
	"builtin.ddl-max-char-length": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, params map[string]any, _ builtinMatchCtx) bool {
		charMax := paramInt(params, "max_char_length", 10)
		varcharMax := paramInt(params, "max_varchar_length", 1024)
		if n, ok := statIntOK(g, "ddl_max_char_length"); ok && n > charMax {
			return true
		}
		n, ok := statIntOK(g, "ddl_max_varchar_length")
		return ok && n > varcharMax
	}),
	"builtin.ddl-max-index-count":       newMaxStatBuiltinSpec("performance", "ddl_index_count", "max_index_count", 5),
	"builtin.ddl-max-index-key-parts":   newMaxStatBuiltinSpec("performance", "ddl_index_max_key_parts", "max_index_key_parts", 5),
	"builtin.ddl-max-table-name-length": newMaxStatBuiltinSpec("compatibility", "ddl_table_name_length", "max_table_name_length", 10),
	"builtin.ddl-multi-alter": newCustomBuiltinSpec("compatibility", func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		return ctx.op == "alter" && ctx.totalAlter > 1
	}),
	"builtin.ddl-multi-ddl": newCustomBuiltinSpec("compatibility", func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		return ctx.isDDL && ctx.totalDDL > 1
	}),
	"builtin.ddl-pk-integer":  newNegBoolBuiltinSpec("compatibility", "ddl_pk_is_integer"),
	"builtin.ddl-pk-named-id": newNegBoolBuiltinSpec("compatibility", "ddl_pk_named_id"),
	"builtin.ddl-require-column-comments": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		if isCreateIndexGroup(g) {
			return false
		}
		cols, ok1 := statIntOK(g, "ddl_column_count")
		if !ok1 || cols <= 0 {
			return false
		}
		if ctx.engine == "postgresql" {
			return ctx.pgColCommentCount < cols
		}
		cmts, ok2 := statIntOK(g, "ddl_column_comment_count")
		return ok2 && cmts < cols
	}),
	"builtin.ddl-require-primary-key": newCustomBuiltinSpec("correctness", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		if ctx.op != "create" || statBool(g, "ddl_is_create_view") || isCreateIndexGroup(g) {
			return false
		}
		hasPK, ok := statBoolOK(g, "ddl_has_primary_key")
		return ok && !hasPK
	}),
	"builtin.ddl-require-table-comment": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		if isCreateIndexGroup(g) || statBool(g, "ddl_is_create_view") || (ctx.engine == "postgresql" && ctx.hasPGTableComment) {
			return false
		}
		present, ok := statBoolOK(g, "ddl_table_comment_present")
		return ok && !present
	}),
	"builtin.ddl-special-type": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		if ctx.engine == "postgresql" {
			return hasPGSpecialType(g.RepresentativeAnonymizedSQL)
		}
		return statBool(g, "ddl_has_special_type")
	}),
	"builtin.ddl-view-forbid-select-star": newCustomBuiltinSpec("performance", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		return statBool(g, "ddl_is_create_view") && statBool(g, "ddl_view_select_star")
	}),
	"builtin.dml-forbid-subselect":        newBoolBuiltinSpec("correctness", "dml_has_subselect"),
	"builtin.dml-insert-explicit-columns": newNegBoolBuiltinSpec("correctness", "insert_has_columns"),
	"builtin.dml-insert-forbid-null":      newBoolBuiltinSpec("correctness", "insert_has_null_literal"),
	"builtin.dml-insert-max-batch-rows":   newMaxStatBuiltinSpec("performance", "values_row_count_max", "max_batch_rows", 1000),
	"builtin.dml-require-where": newCustomBuiltinSpec("operability", func(g provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		return (ctx.op == "update" || ctx.op == "delete") && statBool(g, "unbounded_mutation")
	}),
	"builtin.dml-where-not-null-literal": newBoolBuiltinSpec("correctness", "where_literal_null"),
	"builtin.forbid-truncate": newCustomBuiltinSpec("availability", func(_ provider.AnonymizedGroup, _ map[string]any, ctx builtinMatchCtx) bool {
		return ctx.op == "truncate"
	}),
	"builtin.max-group-statement-count": newCustomBuiltinSpec("performance", func(g provider.AnonymizedGroup, params map[string]any, _ builtinMatchCtx) bool {
		return g.StatementCount > paramInt(params, "max_group_statements", 10000)
	}),
	"builtin.max-in-value-count":         newMaxStatBuiltinSpec("performance", "in_value_count_max", "max_in_values", 1000),
	"builtin.max-statement-size":         newMaxStatBuiltinSpec("performance", "max_statement_bytes", "max_statement_bytes", 262144),
	"builtin.ddl-autoincrement-init-one": newNegBoolBuiltinSpec("compatibility", "ddl_autoincrement_init_one"),
	"builtin.ddl-autoincrement-unsigned": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		if !statBool(g, "ddl_has_auto_increment") {
			return false
		}
		okVal, ok := statBoolOK(g, "ddl_autoincrement_unsigned")
		return ok && !okVal
	}),
	"builtin.ddl-charset-allowlist": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, params map[string]any, _ builtinMatchCtx) bool {
		cs := statString(g, "ddl_charset")
		return cs != "" && !stringInParamList(cs, params["allowed_charsets"])
	}),
	"builtin.ddl-collation-allowlist": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, params map[string]any, _ builtinMatchCtx) bool {
		col := statString(g, "ddl_collation")
		return col != "" && !stringInParamList(col, params["allowed_collations"])
	}),
	"builtin.ddl-forbid-across-db-rename": newBoolBuiltinSpec("compatibility", "ddl_across_db_rename"),
	"builtin.ddl-pk-auto-increment": newCustomBuiltinSpec("compatibility", func(g provider.AnonymizedGroup, _ map[string]any, _ builtinMatchCtx) bool {
		return statBool(g, "ddl_has_primary_key") && !statBool(g, "ddl_has_auto_increment")
	}),
	"builtin.dml-forbid-limit":    newBoolBuiltinSpec("compatibility", "dml_has_limit"),
	"builtin.dml-forbid-order-by": newBoolBuiltinSpec("compatibility", "dml_has_order_by"),
}
