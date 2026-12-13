package database

import (
	"reflect"
	"testing"
)

func TestParsePostgresExplain_ModifyTableAndNestedIndexes(t *testing.T) {
	t.Parallel()

	t.Run("update ModifyTable sums child Seq Scan Plan Rows", func(t *testing.T) {
		t.Parallel()
		raw := `[{"Plan":{"Node Type":"ModifyTable","Operation":"Update","Relation Name":"t_big_events","Plan Rows":0,"Total Cost":37.75,"Plans":[{"Node Type":"Seq Scan","Relation Name":"t_big_events","Plan Rows":1200,"Total Cost":37.75}]}}]`
		fact, err := parsePostgresExplain([]string{"QUERY PLAN"}, [][]string{{raw}})
		if err != nil {
			t.Fatalf("parsePostgresExplain failed: %v", err)
		}
		if fact.AccessMethod != "ModifyTable" {
			t.Fatalf("AccessMethod = %q, want ModifyTable", fact.AccessMethod)
		}
		if fact.EstimatedRows != 1200 {
			t.Fatalf("EstimatedRows = %d, want 1200", fact.EstimatedRows)
		}
	})

	t.Run("delete ModifyTable collects child Index Scan rows and Index Name", func(t *testing.T) {
		t.Parallel()
		raw := `[{"Plan":{"Node Type":"ModifyTable","Operation":"Delete","Relation Name":"t_orders","Plan Rows":0,"Total Cost":12.50,"Plans":[{"Node Type":"Index Scan","Index Name":"idx_orders_status","Relation Name":"t_orders","Plan Rows":42,"Total Cost":12.50}]}}]`
		fact, err := parsePostgresExplain([]string{"QUERY PLAN"}, [][]string{{raw}})
		if err != nil {
			t.Fatalf("parsePostgresExplain failed: %v", err)
		}
		if fact.EstimatedRows != 42 {
			t.Fatalf("EstimatedRows = %d, want 42", fact.EstimatedRows)
		}
		if !reflect.DeepEqual(fact.IndexNames, []string{"idx_orders_status"}) {
			t.Fatalf("IndexNames = %v, want [idx_orders_status]", fact.IndexNames)
		}
	})

	t.Run("standard select root plan preserves rows and recursive indexes", func(t *testing.T) {
		t.Parallel()
		raw := `[{"Plan":{"Node Type":"Hash Join","Plan Rows":85,"Total Cost":25.0,"Plans":[{"Node Type":"Index Scan","Index Name":"idx_a","Plan Rows":10},{"Node Type":"Index Scan","Index Name":"idx_b","Plan Rows":20},{"Node Type":"Index Scan","Index Name":"idx_a","Plan Rows":5}]}}]`
		fact, err := parsePostgresExplain([]string{"QUERY PLAN"}, [][]string{{raw}})
		if err != nil {
			t.Fatalf("parsePostgresExplain failed: %v", err)
		}
		if fact.AccessMethod != "Hash Join" {
			t.Fatalf("AccessMethod = %q, want Hash Join", fact.AccessMethod)
		}
		if fact.EstimatedRows != 85 {
			t.Fatalf("EstimatedRows = %d, want 85", fact.EstimatedRows)
		}
		if !reflect.DeepEqual(fact.IndexNames, []string{"idx_a", "idx_b"}) {
			t.Fatalf("IndexNames = %v, want [idx_a idx_b]", fact.IndexNames)
		}
	})
}
