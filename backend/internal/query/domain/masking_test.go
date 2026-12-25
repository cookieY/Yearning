// masking_test.go acceptance tests for static masking analysis (RCP-20260828-FLOW-MASKING ruling):
// closes alias escape (A as B), expression references, CTE rename chains, explicit column lists,
// recursion, UNION positional OR, star name rules, and false-positive exclusions.
package domain

import (
	"reflect"
	"strconv"
	"testing"
)

// maskOf is a convenience assertion helper returning columnName -> masked boolean.
func maskOf(t *testing.T, sql string, vocab []string, cols []string) []bool {
	t.Helper()
	return maskOfDialect(t, sql, false, vocab, cols)
}

func maskOfDialect(t *testing.T, sql string, pg bool, vocab []string, cols []string) []bool {
	t.Helper()
	plan, e := AnalyzeMasking(sql, pg, vocab)
	if e != nil {
		t.Fatalf("AnalyzeMasking(%q) error %v", sql, e)
	}
	return plan.ColumnMask(cols)
}

func TestMaskingAliasEscape(t *testing.T) {
	// Original owner ruling case: when A is sensitive, `A as B` must remain masked.
	vocab := []string{"a"}
	if got := maskOf(t, "select a as b from t", vocab, []string{"b"}); !got[0] {
		t.Error("A as B escape: b not masked")
	}
	if got := maskOf(t, "select a b from t", vocab, []string{"b"}); !got[0] {
		t.Error("implicit alias escape: b not masked")
	}
	// Direct column name.
	if got := maskOf(t, "select a from t", vocab, []string{"a"}); !got[0] {
		t.Error("bare a not masked")
	}
	// Qualified reference and qualified alias.
	if got := maskOf(t, "select t.a as z from t", vocab, []string{"z"}); !got[0] {
		t.Error("qualified t.a as z not masked")
	}
	if got := maskOf(t, "select t.a from t", vocab, []string{"a"}); !got[0] {
		t.Error("qualified t.a not masked")
	}
	// Column name after table alias dot.
	if got := maskOf(t, "select x.a as z from t x", vocab, []string{"z"}); !got[0] {
		t.Error("aliased-table x.a as z not masked")
	}
	// Non-sensitive columns remain unmasked.
	if got := maskOf(t, "select b from t", vocab, []string{"b"}); got[0] {
		t.Error("b incorrectly masked")
	}
}

func TestMaskingAliasedSensitiveColumnDoesNotMaskSibling(t *testing.T) {
	got := maskOfDialect(t,
		"select secret as exposed, note from qtarget.accounts order by id",
		true, []string{"secret"}, []string{"exposed", "note"})
	if !reflect.DeepEqual(got, []bool{true, false}) {
		t.Fatalf("aliased sensitive column contaminated sibling mask: %v", got)
	}
}

func TestMaskingExpressionContainment(t *testing.T) {
	vocab := []string{"secret"}
	cases := [][]string{
		{"select concat(secret, 'x') as z from t", "z"},
		{"select secret + 1 from t", "?column?"},
		{"select upper(secret) z from t", "z"},
		{"select coalesce(secret, 0) z from t", "z"},
		{"select case when secret > 0 then secret else 0 end z from t", "z"},
		{"select (select max(secret) from s) z from t", "z"},
	}
	for _, c := range cases {
		if got := maskOf(t, c[0], vocab, []string{c[1]}); !got[0] {
			t.Errorf("expression leak: %q output %q not masked", c[0], c[1])
		}
	}
	// Expressions that do not reference any masked column are not masked.
	if got := maskOf(t, "select concat(b, 'x') as z from t", vocab, []string{"z"}); got[0] {
		t.Error("unrelated expression masked")
	}
}

func TestMaskingCTEPropagation(t *testing.T) {
	vocab := []string{"secret"}
	// Rename inside CTE -> outer reference (rename chain propagation).
	if got := maskOf(t, "with w as (select secret as c from t) select c from w", vocab, []string{"c"}); !got[0] {
		t.Error("CTE rename c not masked")
	}
	// Double rename across chained CTEs.
	if got := maskOf(t, "with w as (select secret as c from t) select c as z from w", vocab, []string{"z"}); !got[0] {
		t.Error("double rename z not masked")
	}
	// Outer expression referencing a renamed CTE column.
	if got := maskOf(t, "with w as (select secret as c from t) select c + 1 z from w", vocab, []string{"z"}); !got[0] {
		t.Error("CTE rename in expression not masked")
	}
	// Outer AS alias over a renamed CTE column.
	if got := maskOf(t, "with w as (select secret as c from t) select c as z, b from w", vocab, []string{"z", "b"}); !got[0] || got[1] {
		t.Errorf("CTE rename mixed cols = %v; want [true false]", got)
	}
	// Explicit CTE column list mapped by position.
	if got := maskOf(t, "with w(p, q) as (select secret, b from t) select p as z, q from w", vocab, []string{"z", "q"}); !got[0] || got[1] {
		t.Errorf("explicit column list = %v; want [true false]", got)
	}
	// Upstream CTE propagating into downstream CTE.
	if got := maskOf(t, "with w as (select secret as c from t), v as (select c as d from w) select d from v", vocab, []string{"d"}); !got[0] {
		t.Error("chained CTE rename not masked")
	}
	// Recursive CTE two-pass propagation.
	if got := maskOf(t, "with recursive r as (select secret as c, 1 as n from t union all select c, n+1 from r where n < 3) select c as z from r", vocab, []string{"z"}); !got[0] {
		t.Error("recursive CTE rename not masked")
	}
	// Masked column inside a CTE does not taint unreferenced CTE outputs.
	if got := maskOf(t, "with w as (select secret as c from t) select b from w join x on w.c = x.k", vocab, []string{"b"}); got[0] {
		t.Error("unrelated CTE output masked")
	}
}

func TestMaskingStar(t *testing.T) {
	vocab := []string{"secret"}
	// Star expansion preserves column names: evaluated by runtime name rule.
	if got := maskOf(t, "select * from t", vocab, []string{"id", "secret", "name"}); !reflect.DeepEqual(got, []bool{false, true, false}) {
		t.Errorf("star name rule = %v", got)
	}
	// Table-qualified star.
	if got := maskOf(t, "select t.* from t", vocab, []string{"id", "secret"}); !got[1] {
		t.Error("qualified star name rule failed")
	}
	// Star + CTE rename (marked CTE output name enters MaskedNames).
	if got := maskOf(t, "with w as (select secret as c, b from t) select * from w", vocab, []string{"c", "b"}); !got[0] || got[1] {
		t.Errorf("star over renamed CTE = %v; want [true false]", got)
	}
	// Star mixed with ordinary renamed item (positional mismatch falls back to MaskedNames).
	if got := maskOf(t, "select *, concat(secret, 'x') as z from t", vocab, []string{"id", "secret", "z"}); !reflect.DeepEqual(got, []bool{false, true, true}) {
		t.Errorf("star + renamed expr = %v", got)
	}
	// Star over a renamed FROM subquery: positional propagation into MaskedNames.
	if got := maskOf(t, "select * from (select secret as c, b from t) x", vocab, []string{"c", "b"}); !got[0] || got[1] {
		t.Errorf("star over derived subquery = %v; want [true false]", got)
	}
}

func TestMaskingUnion(t *testing.T) {
	vocab := []string{"secret"}
	sql := "select secret as z, b from t union all select c, d from u"
	if got := maskOf(t, sql, vocab, []string{"z", "b"}); !got[0] || got[1] {
		t.Errorf("union positional OR = %v; want [true false]", got)
	}
	// Masked column in the second UNION branch: result columns inherit first-branch names while positional OR masks the column.
	sql2 := "select a, b from t union all select x.secret, d from u x"
	if got := maskOf(t, sql2, vocab, []string{"a", "b"}); !got[0] {
		t.Errorf("union second branch flag lost: %v", got)
	}
}

func TestMaskingVocabCaseNormalized(t *testing.T) {
	// H2 regression: uppercase entries in the vocabulary must not disable matching and leave sensitive columns unmasked.
	if got := maskOf(t, "select SECRET from t", []string{"Secret"}, []string{"secret"}); !got[0] {
		t.Error("uppercase vocab entry missed lowercase column")
	}
	if got := maskOf(t, "select secret as z from t", []string{"SECRET"}, []string{"z"}); !got[0] {
		t.Error("uppercase vocab missed aliased column")
	}
	if got := maskOf(t, "select name from t", []string{"SECRET"}, []string{"name"}); got[0] {
		t.Error("unrelated column masked")
	}
}

func TestMaskingVocabCaseStar(t *testing.T) {
	// H2 residual regression: star + uppercase vocabulary -- runtime name matching must also case-fold.
	if got := maskOf(t, "select * from t", []string{"SECRET"}, []string{"secret", "name"}); !got[0] || got[1] {
		t.Errorf("star with uppercase vocab = %v; want [true false]", got)
	}
}

func TestMaskingUnicodeCaseFold(t *testing.T) {
	// PostgreSQL quoted identifiers preserve spelling, but the approved masking
	// vocabulary remains case-insensitive across the full Unicode fold domain.
	got := maskOfDialect(t,
		`select "ΣΤΗΛΗ" as "ΔΙΑΡΡΟΗ" from t`, true,
		[]string{"στηλη"}, []string{"ΔΙΑΡΡΟΗ"})
	if len(got) != 1 || !got[0] {
		t.Fatalf("unicode case-folded sensitive column was not masked: %v", got)
	}
	if FoldIdentifier("Σ") != FoldIdentifier("ς") {
		t.Fatal("Unicode simple-fold cycle did not canonicalize final sigma")
	}
}

func TestMaskingQuotedIdent(t *testing.T) {
	// Quoted identifiers (backtick/double-quoted column names) match after content normalization.
	if got := maskOf(t, "select `secret` from t", []string{"secret"}, []string{"secret"}); !got[0] {
		t.Error("backtick-quoted masked column missed")
	}
	// Double-quoted identifiers follow PostgreSQL dialect semantics.
	if got := maskOfDialect(t, "select \"SECRET\" as z from t", true, []string{"secret"}, []string{"z"}); !got[0] {
		t.Error("double-quoted masked column missed")
	}
}

func TestMaskingFalsePositives(t *testing.T) {
	vocab := []string{"secret", "from"}
	// Vocabulary entry sharing a name with a SQL keyword: FROM clause keyword position must not trigger masking.
	if got := maskOf(t, "select id from t", vocab, []string{"id"}); got[0] {
		t.Error("keyword-named vocab word leaked into output mask")
	}
	// Table name / qualifier position: when `secret` is a table qualifier, only the column name after the dot is evaluated.
	if got := maskOf(t, "select secret.id from secret", []string{"secret"}, []string{"id"}); got[0] {
		t.Error("qualifier position counted as column ref")
	}
	// Function name sharing a name with a vocabulary entry: function call position does not trigger masking (only column references do).
	if got := maskOf(t, "select secret(1) z from t", []string{"secret"}, []string{"z"}); got[0] {
		t.Error("function name matched vocab")
	}
	// Case-insensitive normalization.
	if got := maskOf(t, "select SECRET as Z from t", []string{"secret"}, []string{"Z"}); !got[0] {
		t.Error("case-insensitive vocab match failed")
	}
}

func TestMaskingUnnamedFailClosed(t *testing.T) {
	vocab := []string{"secret"}
	// Unnamed masked expression + star: positional alignment is lost and the expression has no name -> fail closed by masking all unmapped columns.
	sql := "select *, secret + 1 from t"
	got := maskOf(t, sql, vocab, []string{"id", "secret", "?column?"})
	if !got[2] {
		t.Errorf("unnamed masked expression lost under star: %v", got)
	}
}

func TestMaskingDerivedSubqueryDoubleRename(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-62w7-pjf3-r2ph #1: double rename through derived table.
	if got := maskOf(t, "select x.c as d from (select phone as c from users) x", vocab, []string{"d"}); !got[0] {
		t.Errorf("derived double rename d not masked: %v", got)
	}
	// Three-level nested derived-table rename.
	nested := "select z.e as f from (select y.d as e from (select x.c as d from (select phone as c from users) x) y) z"
	if got := maskOf(t, nested, vocab, []string{"f"}); !got[0] {
		t.Errorf("nested derived rename f not masked: %v", got)
	}
	// Non-sensitive sibling column remains unmasked.
	if got := maskOf(t, "select x.c as d, x.b from (select phone as c, b from users) x", vocab, []string{"d", "b"}); !reflect.DeepEqual(got, []bool{true, false}) {
		t.Errorf("derived double rename sibling = %v; want [true false]", got)
	}
}

func TestMaskingExplicitColumnListOverStar(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-62w7-pjf3-r2ph #2: CTE and derived-table explicit column lists over SELECT *.
	if got := maskOf(t, "with x(a, b, c) as (select * from users) select c from x", vocab, []string{"c"}); !got[0] {
		t.Errorf("CTE column list over * missed c: %v", got)
	}
	if got := maskOf(t, "select c from (select * from users) as x(a, b, c)", vocab, []string{"c"}); !got[0] {
		t.Errorf("derived column list over * missed c: %v", got)
	}
	if got := maskOfDialect(t, `with x("a", "b", "c") as (select * from users) select "c" from x`, true, vocab, []string{"c"}); !got[0] {
		t.Errorf("quoted CTE column list over * missed c: %v", got)
	}
	// Prefix columns strictly before the first star stay unmasked.
	if got := maskOf(t, "with x(id, b, c) as (select id, u.* from users u) select id, c from x", vocab, []string{"id", "c"}); !reflect.DeepEqual(got, []bool{false, true}) {
		t.Errorf("prefix before star = %v; want [false true]", got)
	}
}

func TestMaskingUnionWithStar(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-62w7-pjf3-r2ph #3: UNION mixing literals/star with SELECT * fails closed.
	if got := maskOf(t, "select 1 as a, 'x' as b, 'y' as c union all select * from users", vocab, []string{"a", "b", "c"}); !reflect.DeepEqual(got, []bool{true, true, true}) {
		t.Errorf("union with * not fully masked: %v", got)
	}
	if got := maskOf(t, "select * from safe_t union all select * from users", vocab, []string{"id", "note", "phone"}); !reflect.DeepEqual(got, []bool{true, true, true}) {
		t.Errorf("union with dual * not fully masked: %v", got)
	}
	if got := maskOf(t, "with c as (select 1 as a, 2 as b union all select * from users) select b from c", vocab, []string{"b"}); !got[0] {
		t.Errorf("CTE union with * missed b: %v", got)
	}
	if got := maskOf(t, "with c as (select * from safe_t union all select * from users) select note from c", vocab, []string{"note"}); !got[0] {
		t.Errorf("CTE union with dual * missed note: %v", got)
	}
	// Regressions: single SELECT * still masks only sensitive columns; WHERE EXISTS stays unmasked.
	if got := maskOf(t, "select * from users", vocab, []string{"id", "phone", "name"}); !reflect.DeepEqual(got, []bool{false, true, false}) {
		t.Errorf("single select * over-masked: %v", got)
	}
	if got := maskOf(t, "select id from orders where exists (select * from users)", vocab, []string{"id"}); got[0] {
		t.Errorf("WHERE EXISTS wrongly masked id: %v", got)
	}
	// Empty vocab never triggers fail-closed MaskAll.
	if got := maskOf(t, "select 1 as a, 2 as b union all select * from users", nil, []string{"a", "b"}); reflect.DeepEqual(got, []bool{true, true}) {
		t.Errorf("empty vocab wrongly masked union with *: %v", got)
	}
}

func TestMaskingPostgresWholeRowExpressions(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-62w7-pjf3-r2ph #4: PostgreSQL whole-row serialization and bare relation references.
	if got := maskOfDialect(t, "select row_to_json(u) from users u", true, vocab, []string{"row_to_json"}); !got[0] {
		t.Errorf("row_to_json(u) not masked: %v", got)
	}
	multi := "select to_json(u), to_jsonb(u), u::text, cast(u as text), u from users u"
	if got := maskOfDialect(t, multi, true, vocab, []string{"j1", "j2", "t1", "t2", "row"}); !reflect.DeepEqual(got, []bool{true, true, true, true, true}) {
		t.Errorf("whole-row variants = %v; want all true", got)
	}
	if got := maskOfDialect(t, "select row_to_json(users) from public.users", true, vocab, []string{"j"}); !got[0] {
		t.Errorf("schema-qualified table whole-row ref not masked: %v", got)
	}
	if got := maskOfDialect(t, "select x.j as k from (select row_to_json(u) as j from users u) x", true, vocab, []string{"k"}); !got[0] {
		t.Errorf("derived renamed whole-row ref not masked: %v", got)
	}
	if got := maskOfDialect(t, "select u.id, row_to_json(u) as raw from users u", true, vocab, []string{"id", "raw"}); !reflect.DeepEqual(got, []bool{false, true}) {
		t.Errorf("sibling column next to row_to_json = %v; want [false true]", got)
	}
	if got := maskOfDialect(t, "select u.id as u, (select count(*) from orders) as cnt from users u", true, vocab, []string{"u", "cnt"}); !reflect.DeepEqual(got, []bool{false, false}) {
		t.Errorf("alias matching table name or scalar count wrongly masked: %v", got)
	}
	if got := maskOfDialect(t, "select (select row_to_json(u2) from users u2 limit 1) as raw from users u", true, vocab, []string{"raw"}); !got[0] {
		t.Errorf("scalar subquery row_to_json(u2) not masked: %v", got)
	}
	// Empty vocab never masks whole-row expressions.
	if got := maskOfDialect(t, "select row_to_json(u) from users u", true, nil, []string{"row_to_json"}); got[0] {
		t.Errorf("empty vocab wrongly masked row_to_json(u): %v", got)
	}
}

func TestMaskingUnionInDerivedAndCTE(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-wfp4-fww8-3752 #1: UNION inside derived table / CTE must inspect every branch.
	if got := maskOf(t, "select a from (select 1 as a union select phone from users) x", vocab, []string{"a"}); !got[0] {
		t.Errorf("derived union second branch missed: %v", got)
	}
	if got := maskOf(t, "with c as (select 1 as a union all select phone from users) select a from c", vocab, []string{"a"}); !got[0] {
		t.Errorf("CTE union second branch missed: %v", got)
	}
	if got := maskOf(t, "select a, b from (select 1 as a, 2 as b union all select phone, note from users) x", vocab, []string{"a", "b"}); !reflect.DeepEqual(got, []bool{true, false}) {
		t.Errorf("derived union multi-col = %v; want [true false]", got)
	}
}

func TestMaskingParenthesizedSetBranches(t *testing.T) {
	vocab := []string{"phone"}
	// GHSA-wfp4-fww8-3752 #2: parenthesized set-operation branches must not be skipped.
	if got := maskOf(t, "select 1 as a union (select phone from users)", vocab, []string{"a"}); !got[0] {
		t.Errorf("parenthesized second UNION branch missed: %v", got)
	}
	if got := maskOf(t, "(select 1 as a) union all (select phone from users) order by a limit 5", vocab, []string{"a"}); !got[0] {
		t.Errorf("parenthesized both UNION branches with trailing ORDER/LIMIT missed: %v", got)
	}
	if got := maskOf(t, "select a from (select 1 as a union (select phone from users)) x", vocab, []string{"a"}); !got[0] {
		t.Errorf("derived parenthesized UNION branch missed: %v", got)
	}
	if got := maskOf(t, "with c as ((select 1 as a) union (select phone from users)) select a from c", vocab, []string{"a"}); !got[0] {
		t.Errorf("CTE parenthesized UNION branch missed: %v", got)
	}
}

func TestMaskingAdversarialReviewRegressions(t *testing.T) {
	vocab := []string{"phone"}

	// Finding 1 [High]: parenthesized set-operation subqueries.
	if got := maskOf(t, "select a from ((select 1 as a) union (select phone from users)) as x", vocab, []string{"a"}); !got[0] {
		t.Errorf("parenthesized set-op derived table missed a: %v", got)
	}
	if got := maskOf(t, "select a from ((select 1 as a, 2 as b) union all (select * from users)) as x", vocab, []string{"a"}); !got[0] {
		t.Errorf("parenthesized set-op derived table with * missed a: %v", got)
	}
	if got := maskOf(t, "select c from ((select 1, 2) union (select 3, phone from users)) as x(a, c)", vocab, []string{"c"}); !got[0] {
		t.Errorf("parenthesized set-op derived table with explicit cols missed c: %v", got)
	}
	pgScalarSetOp := "select ((select row_to_json(u2) from users u2 limit 1) union (select '{}'::json limit 1) limit 1) as raw from users u"
	if got := maskOfDialect(t, pgScalarSetOp, true, vocab, []string{"raw"}); !got[0] {
		t.Errorf("PG scalar set-op subquery missed row_to_json(u2): %v", got)
	}

	// Finding 2 [High]: UNION/INTERSECT/EXCEPT DISTINCT.
	if got := maskOf(t, "select 1 as a union distinct select phone from users", vocab, []string{"a"}); !got[0] {
		t.Errorf("UNION DISTINCT second branch missed: %v", got)
	}
	if got := maskOf(t, "select 1 as a union distinct select * from users", vocab, []string{"a"}); !got[0] {
		t.Errorf("UNION DISTINCT with * missed: %v", got)
	}
	if got := maskOf(t, "select 1 as a intersect distinct (select phone from users)", vocab, []string{"a"}); !got[0] {
		t.Errorf("INTERSECT DISTINCT parenthesized branch missed: %v", got)
	}
	if got := maskOf(t, "select a from (select 1 as a union distinct select phone from users) x", vocab, []string{"a"}); !got[0] {
		t.Errorf("derived UNION DISTINCT missed: %v", got)
	}

	// Finding 3 [High]: non-SELECT set-operation branches (TABLE tbl, VALUES).
	if got := maskOf(t, "select 1 as a, 'x' as b, 'y' as c union all table users", vocab, []string{"a", "b", "c"}); !reflect.DeepEqual(got, []bool{true, true, true}) {
		t.Errorf("UNION ALL TABLE users not fully masked: %v", got)
	}
	if got := maskOf(t, "select 1 as a, 'x' as b, 'y' as c union all (table users)", vocab, []string{"a", "b", "c"}); !reflect.DeepEqual(got, []bool{true, true, true}) {
		t.Errorf("UNION ALL (TABLE users) not fully masked: %v", got)
	}
	if got := maskOf(t, "select a from (select 1 as a, 'x' as b, 'y' as c union all table users) x", vocab, []string{"a"}); !got[0] {
		t.Errorf("derived UNION ALL TABLE users missed: %v", got)
	}

	// Finding 4 [High]: PostgreSQL tainted set-returning / LATERAL table functions.
	for _, sql := range []string{
		"select r from users u, lateral json_each(row_to_json(u)) as r",
		"select value from users u, lateral json_each(row_to_json(u)) as r",
		"select r from users u, lateral jsonb_each_text(to_jsonb(u)) as r",
		"select r.val from users u, lateral json_to_record(row_to_json(u)) as r(id int, val text)",
		"select row_to_json(r) from users u, lateral json_to_record(row_to_json(u)) as r(id int, val text)",
	} {
		if got := maskOfDialect(t, sql, true, vocab, []string{"out"}); !got[0] {
			t.Errorf("PG tainted SRF not masked: %q -> %v", sql, got)
		}
	}
	if got := maskOfDialect(t, "select g from generate_series(1, 10) g", true, vocab, []string{"g"}); got[0] {
		t.Errorf("harmless generate_series wrongly masked: %v", got)
	}

	// Finding 5 [Medium]: PostgreSQL SELECT DISTINCT ON (...) *.
	pgDistinctOn := "select distinct on (id) 1 as a, 2 as b from t union all select distinct on (id) * from users"
	if got := maskOfDialect(t, pgDistinctOn, true, vocab, []string{"a", "b"}); !reflect.DeepEqual(got, []bool{true, true}) {
		t.Errorf("PG DISTINCT ON with * not fully masked: %v", got)
	}

	// Finding 6 [Medium]: deep (18-level) nested derived-table rename chain.
	deep := "select phone as c1 from users"
	for lvl := 2; lvl <= 18; lvl++ {
		deep = "select c" + strconv.Itoa(lvl-1) + " as c" + strconv.Itoa(lvl) + " from (" + deep + ") s" + strconv.Itoa(lvl-1)
	}
	if got := maskOf(t, deep, vocab, []string{"c18"}); !got[0] {
		t.Errorf("18-level nested derived rename missed c18: %v", got)
	}

	// Finding 7 [Medium]: PostgreSQL TABLESAMPLE and inheritance table*.
	if got := maskOfDialect(t, "select row_to_json(u) from users tablesample system (10) as u", true, vocab, []string{"row_to_json"}); !got[0] {
		t.Errorf("PG TABLESAMPLE dropped alias u: %v", got)
	}
	if got := maskOfDialect(t, "select row_to_json(u) from users* u", true, vocab, []string{"row_to_json"}); !got[0] {
		t.Errorf("PG inheritance users* dropped alias u: %v", got)
	}

	// Finding 8 [Medium]: keywordSkip names in branch 0 of UNION+*.
	if got := maskOf(t, "with c as (select 1 as filter, 2 as rows union all select * from users) select filter as x, rows as y from c", vocab, []string{"x", "y"}); !reflect.DeepEqual(got, []bool{true, true}) {
		t.Errorf("keywordSkip column names in UNION+* bypassed masking: %v", got)
	}

	// Finding R2-1 [High]: FROM-less scalar subquery and standalone SRF with scalar whole-row arg.
	if got := maskOfDialect(t, "select (select row_to_json(u) from users u limit 1) as raw", true, vocab, []string{"raw"}); !got[0] {
		t.Errorf("FROM-less scalar row_to_json(u) not masked: %v", got)
	}
	if got := maskOfDialect(t, "select r.val from json_to_record((select row_to_json(u) from users u limit 1)) as r(id int, val text)", true, vocab, []string{"val"}); !got[0] {
		t.Errorf("standalone SRF over scalar row_to_json(u) not masked: %v", got)
	}
	if got := maskOfDialect(t, "select row_to_json(u) from users tablesample pg_catalog.system (10) as u", true, vocab, []string{"row_to_json"}); !got[0] {
		t.Errorf("PG schema-qualified TABLESAMPLE dropped alias u: %v", got)
	}
}

func TestAnalyzeMaskingPlainExplainSelectHeaderGuards(t *testing.T) {
	vocab := []string{"id", "key", "type", "ref", "rows", "extra", "estrows", "query plan", "phone"}
	planColSets := [][]string{
		{"id", "select_type", "table", "partitions", "type", "possible_keys", "key", "key_len", "ref", "rows", "filtered", "Extra"},
		{"id", "select_type", "table", "type", "possible_keys", "key", "key_len", "ref", "rows", "Extra"},
		{"id", "estRows", "task", "access object", "operator info"},
	}
	for _, sql := range []string{
		"EXPLAIN SELECT phone FROM users WHERE id = 1",
		"EXPLAIN SELECT phone FROM users UNION SELECT phone FROM staff",
		"EXPLAIN WITH c AS (SELECT phone FROM users) SELECT * FROM c",
	} {
		for _, planCols := range planColSets {
			got := maskOfDialect(t, sql, false, vocab, planCols)
			for i, m := range got {
				if m {
					t.Errorf("EXPLAIN plan column %q unexpectedly masked for %q: %v", planCols[i], sql, got)
				}
			}
		}
		// PostgreSQL plain EXPLAIN returns single-column "QUERY PLAN" (never const-table values).
		gotPG := maskOfDialect(t, sql, true, vocab, []string{"QUERY PLAN"})
		if len(gotPG) != 1 || gotPG[0] {
			t.Errorf("PostgreSQL EXPLAIN QUERY PLAN unexpectedly masked for %q: %v", sql, gotPG)
		}
	}
	// Unexpected PostgreSQL headers fail closed when a masking vocabulary is configured.
	for _, badPGCols := range [][]string{{"EXPLAIN"}, {"phone"}, {"QUERY PLAN", "extra"}} {
		got := maskOfDialect(t, "EXPLAIN SELECT phone FROM users", true, vocab, badPGCols)
		for i, m := range got {
			if !m {
				t.Errorf("unexpected PG EXPLAIN column %q (%v) was not fail-closed masked: %v", badPGCols[i], badPGCols, got)
			}
		}
	}
	// Non-tabular MySQL-family outputs (MySQL 8.0.32+ global explain_format=JSON|TREE,
	// OceanBase Query Plan, or ANALYZE headers) must fail closed when a masking vocabulary is configured.
	for _, nonTabular := range [][]string{
		{"EXPLAIN"},
		{"Query Plan"},
		{"id", "select_type", "table", "type", "rows", "r_rows", "r_filtered", "Extra"},
		{"id", "estRows", "actRows", "task", "access object", "operator info"},
	} {
		got := maskOfDialect(t, "EXPLAIN SELECT phone FROM users WHERE id = 1", false, vocab, nonTabular)
		for i, m := range got {
			if !m {
				t.Errorf("non-tabular EXPLAIN column %q (%v) was not fail-closed masked: %v", nonTabular[i], nonTabular, got)
			}
		}
		gotEmpty := maskOfDialect(t, "EXPLAIN SELECT phone FROM users WHERE id = 1", false, nil, nonTabular)
		for i, m := range gotEmpty {
			if m {
				t.Errorf("empty-vocab EXPLAIN column %q unexpectedly masked: %v", nonTabular[i], gotEmpty)
			}
		}
	}
	// Non-plain EXPLAIN FORMAT=JSON (MySQL) and EXPLAIN (FORMAT JSON) (PG) must not take the unmasked shortcut.
	if got := maskOfDialect(t, "EXPLAIN FORMAT=JSON SELECT phone FROM users", false, vocab, []string{"phone"}); !got[0] {
		t.Errorf("non-plain EXPLAIN FORMAT=JSON skipped masking unexpectedly: %v", got)
	}
	if got := maskOfDialect(t, "EXPLAIN (FORMAT JSON) SELECT phone FROM users", true, vocab, []string{"phone"}); !got[0] {
		t.Errorf("non-plain PG EXPLAIN (FORMAT JSON) skipped masking unexpectedly: %v", got)
	}
}
