package application

import (
	"context"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

var (
	preconditionSchema = "schema_1"
	preconditionTable  = fingerprint.ValidityObject{
		Kind:        fingerprint.ValidityObjectTable,
		Token:       "table_1",
		SchemaToken: preconditionSchema,
	}
	preconditionColumn = fingerprint.ValidityObject{
		Kind:        fingerprint.ValidityObjectColumn,
		Token:       "column_1",
		SchemaToken: preconditionSchema,
		ParentToken: preconditionTable.Token,
	}
	preconditionIndex = fingerprint.ValidityObject{
		Kind:        fingerprint.ValidityObjectIndex,
		Token:       "index_1",
		SchemaToken: preconditionSchema,
		ParentToken: preconditionTable.Token,
	}
)

func statementValidityAt(
	ordinal int32,
	operation fingerprint.ValidityOperation,
	requirements []fingerprint.ValidityRequirement,
	effects []fingerprint.ValidityEffect,
) StatementValidityAtOrdinal {
	return StatementValidityAtOrdinal{
		Ordinal: ordinal,
		Facts: fingerprint.StatementValidity{
			Complete:            true,
			DefinitionsComplete: true,
			Operation:           operation,
			Requirements:        requirements,
			Effects:             effects,
		},
	}
}

func requirePresent(object fingerprint.ValidityObject) fingerprint.ValidityRequirement {
	return fingerprint.ValidityRequirement{
		Object:    object,
		State:     fingerprint.ValidityRequirementPresent,
		Condition: fingerprint.ValidityConditionNone,
	}
}

func requireAbsent(object fingerprint.ValidityObject) fingerprint.ValidityRequirement {
	return fingerprint.ValidityRequirement{
		Object:    object,
		State:     fingerprint.ValidityRequirementAbsent,
		Condition: fingerprint.ValidityConditionNone,
	}
}

func createEffect(object fingerprint.ValidityObject) fingerprint.ValidityEffect {
	return fingerprint.ValidityEffect{
		Action:    fingerprint.ValidityEffectCreate,
		Object:    object,
		Condition: fingerprint.ValidityConditionNone,
	}
}

func dropEffect(object fingerprint.ValidityObject) fingerprint.ValidityEffect {
	return fingerprint.ValidityEffect{
		Action:    fingerprint.ValidityEffectDrop,
		Object:    object,
		Condition: fingerprint.ValidityConditionNone,
	}
}

func evaluateValidity(t *testing.T, program ValidityProgram, facts ValidityFactIndex) ValidityResult {
	t.Helper()
	return evaluateValidityWithEngine(t, "", program, facts)
}

func evaluateValidityWithEngine(
	t *testing.T,
	engine string,
	program ValidityProgram,
	facts ValidityFactIndex,
) ValidityResult {
	t.Helper()
	result, err := NewPreconditionEvaluator().Evaluate(context.Background(), ValidityInput{
		Engine:  engine,
		Program: program,
		Facts:   facts,
	})
	if err != nil {
		t.Fatalf("evaluate preconditions: %v", err)
	}
	return result
}

func requireEvidenceIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		seen[id] = true
	}
	if len(got) != len(want) {
		t.Fatalf("evidence IDs = %v, want %v", got, want)
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("evidence IDs = %v, want %v", got, want)
		}
	}
}

func TestPreconditionEvaluatorRequiresPresentTable(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-absent"},
		},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("result = %+v, want one invalidity", result)
	}
	violation := result.Violations[0]
	if violation.Ordinal != 1 ||
		violation.Object != preconditionTable ||
		violation.Required != fingerprint.ValidityRequirementPresent ||
		violation.Observed != ValidityFactAbsent ||
		violation.Reason != ViolationRequiredPresentObservedAbsent ||
		len(violation.EvidenceIDs) != 1 ||
		violation.EvidenceIDs[0] != "evidence-table-absent" {
		t.Fatalf("violation = %+v", violation)
	}
}

func TestPreconditionEvaluatorViolationBeforeLaterUnknownWins(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationUpdate,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requirePresent(preconditionColumn),
				},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-absent"},
		},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("known violation followed by unknown = %+v", result)
	}
	if result.Statements[0].Status != ValidityInvalid {
		t.Fatalf("statement result = %+v", result.Statements[0])
	}
	requireEvidenceIDs(t, result.Violations[0].EvidenceIDs, "evidence-table-absent")
}

func TestPreconditionEvaluatorRequiresOrdinalOnePrefix(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				5,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-absent"},
		},
	})
	if result.Status != ValidityUnknown || len(result.Violations) != 0 {
		t.Fatalf("non-one prefix result = %+v", result)
	}
	if len(result.Statements) != 1 ||
		result.Statements[0].Reason != ValidityReasonIncompleteProgram {
		t.Fatalf("statement results = %+v", result.Statements)
	}
}

func TestPreconditionEvaluatorDoesNotCrossOrdinalGap(t *testing.T) {
	laterTable := preconditionTable
	laterTable.Token = "table_2"
	program := ValidityProgram{
		Complete: false,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
			statementValidityAt(
				3,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(laterTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactPresent, Complete: true},
		laterTable:        {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityUnknown || len(result.Violations) != 0 {
		t.Fatalf("ordinal gap result = %+v", result)
	}
	if result.Statements[1].Reason != ValidityReasonIncompleteProgram {
		t.Fatalf("gap statement = %+v", result.Statements[1])
	}
}

func TestPreconditionEvaluatorKeepsInvalidPrefixBeforeGap(t *testing.T) {
	laterTable := preconditionTable
	laterTable.Token = "table_2"
	program := ValidityProgram{
		Complete: false,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
			statementValidityAt(
				3,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(laterTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-absent"},
		},
		laterTable: {State: ValidityFactPresent, Complete: true},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("invalid prefix before gap = %+v", result)
	}
	if result.Violations[0].Ordinal != 1 ||
		result.Statements[1].Reason != ValidityReasonIncompleteProgram {
		t.Fatalf("result = %+v", result)
	}
}

func TestPreconditionEvaluatorDoesNotPassEarlierUnknownToFindViolation(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationUpdate,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionColumn),
					requirePresent(preconditionTable),
				},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-absent"},
		},
	})
	if result.Status != ValidityUnknown || len(result.Violations) != 0 {
		t.Fatalf("unknown before later violation = %+v", result)
	}
	if result.Statements[0].Reason != ValidityReasonMissingFact {
		t.Fatalf("statement result = %+v", result.Statements[0])
	}
}

func TestPreconditionEvaluatorUsesOrderedEffects(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{requireAbsent(preconditionTable)},
				[]fingerprint.ValidityEffect{createEffect(preconditionTable)},
			),
			statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityValid {
		t.Fatalf("create-then-select result = %+v", result)
	}
	if len(result.Statements) != 2 ||
		result.Statements[0].Status != ValidityValid ||
		result.Statements[1].Status != ValidityValid {
		t.Fatalf("statement results = %+v", result.Statements)
	}
}

func TestPreconditionEvaluatorAppliesAlterClauseOrder(t *testing.T) {
	tableReq := requirePresent(preconditionTable)
	dropReq := requirePresent(preconditionIndex)
	dropReq.Clause = 1
	dropEff := dropEffect(preconditionIndex)
	dropEff.Clause = 1
	addReq := requireAbsent(preconditionIndex)
	addReq.Clause = 2
	addEff := createEffect(preconditionIndex)
	addEff.Clause = 2

	dropThenAdd := StatementValidityAtOrdinal{
		Ordinal: 1,
		Facts: fingerprint.StatementValidity{
			Complete:            true,
			DefinitionsComplete: true,
			Operation:           fingerprint.ValidityOperationAlter,
			Requirements:        []fingerprint.ValidityRequirement{tableReq, dropReq, addReq},
			Effects:             []fingerprint.ValidityEffect{dropEff, addEff},
		},
	}

	t.Run("drop then add same index passes when present and fails when absent", func(t *testing.T) {
		presentFacts := ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true, EvidenceIDs: []string{"ev-index"}},
		}
		result := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{dropThenAdd}}, presentFacts)
		if result.Status != ValidityValid || len(result.Violations) != 0 {
			t.Fatalf("drop then add same index = %+v, want valid", result)
		}
		absentFacts := ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactAbsent, Complete: true, EvidenceIDs: []string{"ev-index-absent"}},
		}
		absentResult := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{dropThenAdd}}, absentFacts)
		if absentResult.Status != ValidityInvalid || len(absentResult.Violations) != 1 ||
			absentResult.Violations[0].Reason != ViolationRequiredPresentObservedAbsent {
			t.Fatalf("drop on absent index = %+v, want invalid required-present", absentResult)
		}
	})

	t.Run("duplicate add in later clause fails", func(t *testing.T) {
		addReq1 := requireAbsent(preconditionIndex)
		addReq1.Clause = 1
		addReq2 := requireAbsent(preconditionIndex)
		addReq2.Clause = 2
		createEff1 := createEffect(preconditionIndex)
		createEff1.Clause = 1
		createEff2 := createEffect(preconditionIndex)
		createEff2.Clause = 2
		addTwice := StatementValidityAtOrdinal{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Complete:            true,
				DefinitionsComplete: true,
				Operation:           fingerprint.ValidityOperationAlter,
				Requirements:        []fingerprint.ValidityRequirement{tableReq, addReq1, addReq2},
				Effects:             []fingerprint.ValidityEffect{createEff1, createEff2},
			},
		}
		res := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{addTwice}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactAbsent, Complete: true},
		})
		if res.Status != ValidityInvalid || len(res.Violations) != 1 ||
			res.Violations[0].Reason != ViolationRequiredAbsentObservedPresent {
			t.Fatalf("create then duplicate create = %+v, want invalid required-absent", res)
		}
	})

	t.Run("uncertain objects do not leak across clauses", func(t *testing.T) {
		dropIfExistsReq := fingerprint.ValidityRequirement{
			Object:    preconditionColumn,
			State:     fingerprint.ValidityRequirementPresent,
			Condition: fingerprint.ValidityConditionIfExists,
			Clause:    1,
		}
		dropIfExistsEff := fingerprint.ValidityEffect{
			Action:    fingerprint.ValidityEffectDrop,
			Object:    preconditionColumn,
			Condition: fingerprint.ValidityConditionIfExists,
			Clause:    1,
		}
		addColReq := requireAbsent(preconditionColumn)
		addColReq.Clause = 2
		addColEff := createEffect(preconditionColumn)
		addColEff.Clause = 2
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Complete:            true,
						DefinitionsComplete: true,
						Operation:           fingerprint.ValidityOperationAlter,
						Requirements:        []fingerprint.ValidityRequirement{tableReq, dropIfExistsReq, addColReq},
						Effects:             []fingerprint.ValidityEffect{dropIfExistsEff, addColEff},
					},
				},
				statementValidityAt(2, fingerprint.ValidityOperationSelect, []fingerprint.ValidityRequirement{
					tableReq,
					requirePresent(preconditionColumn),
				}, nil),
			},
		}
		result, err := NewPreconditionEvaluator().Evaluate(context.Background(), ValidityInput{
			Engine:  "postgresql",
			Program: program,
			Facts: ValidityFactIndex{
				preconditionTable: {State: ValidityFactPresent, Complete: true},
			},
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if result.Status != ValidityValid || len(result.Violations) != 0 {
			t.Fatalf("pg DROP IF EXISTS then ADD COLUMN then SELECT = %+v, want valid", result)
		}
	})

	t.Run("negative clause ordinal is rejected as incomplete", func(t *testing.T) {
		badReq := requirePresent(preconditionIndex)
		badReq.Clause = -1
		stmt := StatementValidityAtOrdinal{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Complete:            true,
				DefinitionsComplete: true,
				Operation:           fingerprint.ValidityOperationAlter,
				Requirements:        []fingerprint.ValidityRequirement{tableReq, badReq},
			},
		}
		res := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{stmt}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true},
		})
		if res.Status != ValidityUnknown || res.Statements[0].Reason != ValidityReasonIncompleteStatement {
			t.Fatalf("negative clause = %+v, want unknown/incomplete_statement", res)
		}
	})

	t.Run("unmodeled alter skips requirements invalidated by earlier clause", func(t *testing.T) {
		unmodeledConstraint := StatementValidityAtOrdinal{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Complete:     false,
				Operation:    fingerprint.ValidityOperationAlter,
				Unsupported:  "unsupported_alter_constraint",
				Requirements: []fingerprint.ValidityRequirement{tableReq, dropReq, addReq},
				Effects:      []fingerprint.ValidityEffect{dropEff, addEff},
			},
		}
		resSkip := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{unmodeledConstraint}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true},
		})
		if resSkip.Status != ValiditySkipped || len(resSkip.Violations) != 0 {
			t.Fatalf("unmodeled alter drop+add when present = %+v, want skipped without violations", resSkip)
		}
		resInvalid := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{unmodeledConstraint}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactAbsent, Complete: true},
		})
		if resInvalid.Status != ValidityInvalid || len(resInvalid.Violations) != 1 ||
			resInvalid.Violations[0].Reason != ViolationRequiredPresentObservedAbsent {
			t.Fatalf("unmodeled alter drop+add when absent = %+v, want invalid required-present", resInvalid)
		}

		addReq1 := requireAbsent(preconditionIndex)
		addReq1.Clause = 1
		dropReq2 := requirePresent(preconditionIndex)
		dropReq2.Clause = 2
		unmodeledSeq := StatementValidityAtOrdinal{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Complete:     false,
				Operation:    fingerprint.ValidityOperationAlter,
				Unsupported:  "unsupported_sequential_alter_actions",
				Requirements: []fingerprint.ValidityRequirement{tableReq, addReq1, dropReq2},
				Effects:      []fingerprint.ValidityEffect{createEffect(preconditionIndex), dropEffect(preconditionIndex)},
			},
		}
		seqSkip := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{unmodeledSeq}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true},
		})
		if seqSkip.Status != ValiditySkipped || len(seqSkip.Violations) != 0 {
			t.Fatalf("unsupported sequential alter with present table = %+v, want skipped", seqSkip)
		}
		seqInvalid := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{unmodeledSeq}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactAbsent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true},
		})
		if seqInvalid.Status != ValidityInvalid || len(seqInvalid.Violations) != 1 {
			t.Fatalf("unsupported sequential alter with absent table = %+v, want invalid", seqInvalid)
		}
	})

	t.Run("clause 0 table uncertainty propagates to child clause effects", func(t *testing.T) {
		tableIfExists := fingerprint.ValidityRequirement{
			Object:    preconditionTable,
			State:     fingerprint.ValidityRequirementPresent,
			Condition: fingerprint.ValidityConditionIfExists,
		}
		addColReq := requireAbsent(preconditionColumn)
		addColReq.Clause = 1
		addColEff := createEffect(preconditionColumn)
		addColEff.Clause = 1
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Complete:            true,
						DefinitionsComplete: true,
						Operation:           fingerprint.ValidityOperationAlter,
						Requirements:        []fingerprint.ValidityRequirement{tableIfExists, addColReq},
						Effects:             []fingerprint.ValidityEffect{addColEff},
					},
				},
				statementValidityAt(2, fingerprint.ValidityOperationSelect, []fingerprint.ValidityRequirement{
					requirePresent(preconditionColumn),
				}, nil),
			},
		}
		res := evaluateValidity(t, program, ValidityFactIndex{
			preconditionColumn: {State: ValidityFactAbsent, Complete: true},
		})
		if res.Status != ValidityUnknown || res.Statements[1].Status != ValidityUnknown {
			t.Fatalf("uncertain table child add = %+v, want unknown for subsequent SELECT", res)
		}
	})

	t.Run("skipped later clause rolls back earlier clause effects", func(t *testing.T) {
		standaloneIdx := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectIndex, SchemaToken: preconditionSchema, Token: "index_standalone"}
		standaloneReq := requirePresent(standaloneIdx)
		standaloneReq.Clause = 2
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Complete:            true,
						DefinitionsComplete: true,
						Operation:           fingerprint.ValidityOperationAlter,
						Requirements:        []fingerprint.ValidityRequirement{tableReq, dropReq, standaloneReq},
						Effects:             []fingerprint.ValidityEffect{dropEff},
					},
				},
				statementValidityAt(2, fingerprint.ValidityOperationSelect, []fingerprint.ValidityRequirement{
					tableReq,
					requirePresent(preconditionIndex),
				}, nil),
			},
		}
		res := evaluateValidity(t, program, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			preconditionIndex: {State: ValidityFactPresent, Complete: true},
		})
		if res.Status != ValiditySkipped || res.Statements[0].Status != ValiditySkipped || res.Statements[1].Status != ValidityValid {
			t.Fatalf("skipped clause rollback = %+v, want stmt1 skipped and stmt2 valid", res)
		}
	})
}

func TestAppendValidityKeyIncludesClause(t *testing.T) {
	baseReq := requirePresent(preconditionIndex)
	clauseReq := baseReq
	clauseReq.Clause = 1
	k1 := string(appendValidityKey(nil, fingerprint.StatementValidity{
		Complete:     true,
		Operation:    fingerprint.ValidityOperationAlter,
		Requirements: []fingerprint.ValidityRequirement{baseReq},
	}))
	k2 := string(appendValidityKey(nil, fingerprint.StatementValidity{
		Complete:     true,
		Operation:    fingerprint.ValidityOperationAlter,
		Requirements: []fingerprint.ValidityRequirement{clauseReq},
	}))
	if k1 == k2 {
		t.Fatalf("appendValidityKey ignored requirement Clause: %q", k1)
	}

	baseEff := createEffect(preconditionIndex)
	clauseEff := baseEff
	clauseEff.Clause = 2
	ek1 := string(appendValidityKey(nil, fingerprint.StatementValidity{
		Complete:  true,
		Operation: fingerprint.ValidityOperationAlter,
		Effects:   []fingerprint.ValidityEffect{baseEff},
	}))
	ek2 := string(appendValidityKey(nil, fingerprint.StatementValidity{
		Complete:  true,
		Operation: fingerprint.ValidityOperationAlter,
		Effects:   []fingerprint.ValidityEffect{clauseEff},
	}))
	if ek1 == ek2 {
		t.Fatalf("appendValidityKey ignored effect Clause: %q", ek1)
	}
}

func TestPreconditionEvaluatorRejectsDuplicateCreate(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{requireAbsent(preconditionTable)},
				[]fingerprint.ValidityEffect{createEffect(preconditionTable)},
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactPresent, Complete: true},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("duplicate create result = %+v", result)
	}
	if result.Violations[0].Reason != ViolationRequiredAbsentObservedPresent {
		t.Fatalf("duplicate create violation = %+v", result.Violations[0])
	}
}

func TestPreconditionEvaluatorPreservesEvidenceThroughDerivedEffects(t *testing.T) {
	tests := []struct {
		name       string
		first      StatementValidityAtOrdinal
		second     StatementValidityAtOrdinal
		initial    ValidityFactIndex
		wantReason ValidityViolationReason
	}{
		{
			name: "create then duplicate",
			first: statementValidityAt(
				1,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{requireAbsent(preconditionTable)},
				[]fingerprint.ValidityEffect{createEffect(preconditionTable)},
			),
			second: statementValidityAt(
				2,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{requireAbsent(preconditionTable)},
				[]fingerprint.ValidityEffect{createEffect(preconditionTable)},
			),
			initial: ValidityFactIndex{
				preconditionTable: {
					State:       ValidityFactAbsent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-table-absent"},
				},
			},
			wantReason: ViolationRequiredAbsentObservedPresent,
		},
		{
			name: "drop then use",
			first: statementValidityAt(
				1,
				fingerprint.ValidityOperationDrop,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				[]fingerprint.ValidityEffect{dropEffect(preconditionTable)},
			),
			second: statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
			initial: ValidityFactIndex{
				preconditionTable: {
					State:       ValidityFactPresent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-table-present"},
				},
			},
			wantReason: ViolationRequiredPresentObservedAbsent,
		},
		{
			name: "create column then duplicate",
			first: statementValidityAt(
				1,
				fingerprint.ValidityOperationAlter,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requireAbsent(preconditionColumn),
				},
				[]fingerprint.ValidityEffect{createEffect(preconditionColumn)},
			),
			second: statementValidityAt(
				2,
				fingerprint.ValidityOperationAlter,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requireAbsent(preconditionColumn),
				},
				[]fingerprint.ValidityEffect{createEffect(preconditionColumn)},
			),
			initial: ValidityFactIndex{
				preconditionTable: {
					State:       ValidityFactPresent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-table-present"},
				},
				preconditionColumn: {
					State:       ValidityFactAbsent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-column-absent"},
				},
			},
			wantReason: ViolationRequiredAbsentObservedPresent,
		},
		{
			name: "drop column then use",
			first: statementValidityAt(
				1,
				fingerprint.ValidityOperationAlter,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requirePresent(preconditionColumn),
				},
				[]fingerprint.ValidityEffect{dropEffect(preconditionColumn)},
			),
			second: statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requirePresent(preconditionColumn),
				},
				nil,
			),
			initial: ValidityFactIndex{
				preconditionTable: {
					State:       ValidityFactPresent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-table-present"},
				},
				preconditionColumn: {
					State:       ValidityFactPresent,
					Complete:    true,
					EvidenceIDs: []string{"evidence-column-present"},
				},
			},
			wantReason: ViolationRequiredPresentObservedAbsent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := evaluateValidity(t, ValidityProgram{
				Complete: true,
				Statements: []StatementValidityAtOrdinal{
					tt.first,
					tt.second,
				},
			}, tt.initial)
			if result.Status != ValidityInvalid || len(result.Violations) != 1 {
				t.Fatalf("result = %+v, want one derived invalidity", result)
			}
			if result.Violations[0].Ordinal != 2 || result.Violations[0].Reason != tt.wantReason {
				t.Fatalf("violation = %+v", result.Violations[0])
			}
			switch tt.second.Facts.Requirements[0].Object {
			case preconditionTable:
				switch {
				case tt.name == "create then duplicate":
					requireEvidenceIDs(t, result.Violations[0].EvidenceIDs, "evidence-table-absent")
				case tt.name == "drop then use":
					requireEvidenceIDs(t, result.Violations[0].EvidenceIDs, "evidence-table-present")
				}
			case preconditionColumn:
				switch tt.name {
				case "create column then duplicate":
					requireEvidenceIDs(
						t,
						result.Violations[0].EvidenceIDs,
						"evidence-column-absent",
						"evidence-table-present",
					)
				case "drop column then use":
					requireEvidenceIDs(
						t,
						result.Violations[0].EvidenceIDs,
						"evidence-column-present",
						"evidence-table-present",
					)
				}
			}
		})
	}
}

func TestPreconditionEvaluatorHandlesConditionalNoOps(t *testing.T) {
	conditionalCreate := fingerprint.ValidityRequirement{
		Object:    preconditionTable,
		State:     fingerprint.ValidityRequirementAbsent,
		Condition: fingerprint.ValidityConditionIfNotExists,
	}
	conditionalDrop := fingerprint.ValidityRequirement{
		Object:    preconditionTable,
		State:     fingerprint.ValidityRequirementPresent,
		Condition: fingerprint.ValidityConditionIfExists,
	}
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{conditionalCreate},
				[]fingerprint.ValidityEffect{{
					Action:    fingerprint.ValidityEffectCreate,
					Object:    preconditionTable,
					Condition: fingerprint.ValidityConditionIfNotExists,
				}},
			),
			statementValidityAt(
				2,
				fingerprint.ValidityOperationDrop,
				[]fingerprint.ValidityRequirement{conditionalDrop},
				[]fingerprint.ValidityEffect{{
					Action:    fingerprint.ValidityEffectDrop,
					Object:    preconditionTable,
					Condition: fingerprint.ValidityConditionIfExists,
				}},
			),
		},
	}

	for _, initial := range []ValidityFactState{ValidityFactPresent, ValidityFactAbsent, ValidityFactUnknown} {
		t.Run(string(initial), func(t *testing.T) {
			facts := ValidityFactIndex{}
			if initial != ValidityFactUnknown {
				facts[preconditionTable] = ValidityObjectFact{State: initial, Complete: true}
			}
			result := evaluateValidity(t, program, facts)
			if result.Status != ValidityValid {
				t.Fatalf("conditional create/drop from %q = %+v", initial, result)
			}
		})
	}
}

func TestPreconditionEvaluatorAppliesConditionalEffectsPerTarget(t *testing.T) {
	absentTable := preconditionTable
	absentTable.Token = "t_absent"
	presentTable := preconditionTable
	presentTable.Token = "t_present"

	conditionalDrop := func(object fingerprint.ValidityObject) fingerprint.ValidityRequirement {
		return fingerprint.ValidityRequirement{
			Object:    object,
			State:     fingerprint.ValidityRequirementPresent,
			Condition: fingerprint.ValidityConditionIfExists,
		}
	}
	conditionalDropEffect := func(object fingerprint.ValidityObject) fingerprint.ValidityEffect {
		return fingerprint.ValidityEffect{
			Action:    fingerprint.ValidityEffectDrop,
			Object:    object,
			Condition: fingerprint.ValidityConditionIfExists,
		}
	}

	t.Run("mixed present and absent tables", func(t *testing.T) {
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				statementValidityAt(
					1,
					fingerprint.ValidityOperationDrop,
					[]fingerprint.ValidityRequirement{
						conditionalDrop(absentTable),
						conditionalDrop(presentTable),
					},
					[]fingerprint.ValidityEffect{
						conditionalDropEffect(absentTable),
						conditionalDropEffect(presentTable),
					},
				),
				statementValidityAt(
					2,
					fingerprint.ValidityOperationSelect,
					[]fingerprint.ValidityRequirement{requirePresent(presentTable)},
					nil,
				),
			},
		}
		result := evaluateValidity(t, program, ValidityFactIndex{
			absentTable:  {State: ValidityFactAbsent, Complete: true},
			presentTable: {State: ValidityFactPresent, Complete: true},
		})
		if result.Status != ValidityInvalid || len(result.Violations) != 1 {
			t.Fatalf("mixed conditional DROP result = %+v", result)
		}
		if result.Violations[0].Ordinal != 2 ||
			result.Violations[0].Object != presentTable ||
			result.Violations[0].Observed != ValidityFactAbsent {
			t.Fatalf("mixed conditional DROP violation = %+v", result.Violations[0])
		}
	})

	t.Run("duplicate target still drops once", func(t *testing.T) {
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				statementValidityAt(
					1,
					fingerprint.ValidityOperationDrop,
					[]fingerprint.ValidityRequirement{
						conditionalDrop(presentTable),
						conditionalDrop(presentTable),
					},
					[]fingerprint.ValidityEffect{
						conditionalDropEffect(presentTable),
						conditionalDropEffect(presentTable),
					},
				),
				statementValidityAt(
					2,
					fingerprint.ValidityOperationSelect,
					[]fingerprint.ValidityRequirement{requirePresent(presentTable)},
					nil,
				),
			},
		}
		result := evaluateValidity(t, program, ValidityFactIndex{
			presentTable: {State: ValidityFactPresent, Complete: true},
		})
		if result.Status != ValidityInvalid || len(result.Violations) != 1 ||
			result.Violations[0].Object != presentTable {
			t.Fatalf("duplicate conditional DROP result = %+v", result)
		}
	})

	t.Run("mixed present and absent indexes", func(t *testing.T) {
		absentIndex := preconditionIndex
		absentIndex.Token = "i_absent"
		presentIndex := preconditionIndex
		presentIndex.Token = "i_present"
		program := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				statementValidityAt(
					1,
					fingerprint.ValidityOperationDrop,
					[]fingerprint.ValidityRequirement{
						conditionalDrop(absentIndex),
						conditionalDrop(presentIndex),
					},
					[]fingerprint.ValidityEffect{
						conditionalDropEffect(absentIndex),
						conditionalDropEffect(presentIndex),
					},
				),
				statementValidityAt(
					2,
					fingerprint.ValidityOperationSelect,
					[]fingerprint.ValidityRequirement{requirePresent(presentIndex)},
					nil,
				),
			},
		}
		result := evaluateValidity(t, program, ValidityFactIndex{
			absentIndex:  {State: ValidityFactAbsent, Complete: true},
			presentIndex: {State: ValidityFactPresent, Complete: true},
		})
		if result.Status != ValidityInvalid || len(result.Violations) != 1 ||
			result.Violations[0].Object != presentIndex {
			t.Fatalf("mixed conditional index DROP result = %+v", result)
		}
	})
}

func TestPreconditionEvaluatorConditionalCreatePreservesExistingDefinition(t *testing.T) {
	conditionalCreate := fingerprint.ValidityRequirement{
		Object:    preconditionTable,
		State:     fingerprint.ValidityRequirementAbsent,
		Condition: fingerprint.ValidityConditionIfNotExists,
	}
	createNoOp := fingerprint.ValidityEffect{
		Action:    fingerprint.ValidityEffectCreate,
		Object:    preconditionTable,
		Condition: fingerprint.ValidityConditionIfNotExists,
	}
	createColumnNoOp := fingerprint.ValidityEffect{
		Action:    fingerprint.ValidityEffectCreate,
		Object:    preconditionColumn,
		Condition: fingerprint.ValidityConditionIfNotExists,
	}
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationCreate,
				[]fingerprint.ValidityRequirement{conditionalCreate},
				[]fingerprint.ValidityEffect{createNoOp, createColumnNoOp},
			),
			statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requirePresent(preconditionColumn),
				},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {
			State:       ValidityFactPresent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-table-present"},
		},
		preconditionColumn: {
			State:       ValidityFactAbsent,
			Complete:    true,
			EvidenceIDs: []string{"evidence-column-absent"},
		},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("conditional create overwrote the existing definition: %+v", result)
	}
	if result.Violations[0].Object != preconditionColumn ||
		result.Violations[0].Reason != ViolationRequiredPresentObservedAbsent {
		t.Fatalf("violation = %+v", result.Violations[0])
	}
}

func TestPreconditionEvaluatorMissingFactIsUnknown(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, nil)
	if result.Status != ValidityUnknown || len(result.Violations) != 0 {
		t.Fatalf("missing fact result = %+v", result)
	}
	if result.Statements[0].Reason != ValidityReasonMissingFact {
		t.Fatalf("statement reason = %q", result.Statements[0].Reason)
	}
}

func TestPreconditionEvaluatorUnknownPrefixBlocksLaterProof(t *testing.T) {
	incomplete := StatementValidityAtOrdinal{
		Ordinal: 1,
		Facts: fingerprint.StatementValidity{
			Complete:    false,
			Operation:   fingerprint.ValidityOperationAlter,
			Unsupported: "unsupported_action",
		},
	}
	program := ValidityProgram{
		Complete: false,
		Statements: []StatementValidityAtOrdinal{
			incomplete,
			statementValidityAt(
				2,
				fingerprint.ValidityOperationDrop,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				[]fingerprint.ValidityEffect{dropEffect(preconditionTable)},
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityUnknown || len(result.Violations) != 0 {
		t.Fatalf("unknown-prefix result = %+v", result)
	}
	if result.Statements[1].Reason != ValidityReasonAfterUnknown {
		t.Fatalf("later statement result = %+v", result.Statements[1])
	}
}

func TestPreconditionEvaluatorProvenInvalidPrefixWins(t *testing.T) {
	program := ValidityProgram{
		Complete: false,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
				nil,
			),
			{
				Ordinal: 2,
				Facts: fingerprint.StatementValidity{
					Complete:    false,
					Operation:   fingerprint.ValidityOperationAlter,
					Unsupported: "unsupported_action",
				},
			},
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityInvalid || len(result.Violations) != 1 {
		t.Fatalf("invalid-prefix result = %+v", result)
	}
	if result.Statements[1].Reason != ValidityReasonAfterInvalid {
		t.Fatalf("later statement result = %+v", result.Statements[1])
	}
}

func TestPreconditionEvaluatorColumnAndIndexTransitions(t *testing.T) {
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationAlter,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requireAbsent(preconditionColumn),
					requireAbsent(preconditionIndex),
				},
				[]fingerprint.ValidityEffect{
					createEffect(preconditionColumn),
					createEffect(preconditionIndex),
				},
			),
			statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionColumn),
					requirePresent(preconditionIndex),
				},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable:  {State: ValidityFactPresent, Complete: true},
		preconditionColumn: {State: ValidityFactAbsent, Complete: true},
		preconditionIndex:  {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityValid {
		t.Fatalf("column/index transitions = %+v", result)
	}
}

func TestPreconditionEvaluatorRenameMovesObjectIdentity(t *testing.T) {
	renamedTable := preconditionTable
	renamedTable.Token = "table_2"
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			statementValidityAt(
				1,
				fingerprint.ValidityOperationAlter,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requireAbsent(renamedTable),
				},
				[]fingerprint.ValidityEffect{{
					Action:      fingerprint.ValidityEffectRename,
					Object:      preconditionTable,
					Replacement: &renamedTable,
					Condition:   fingerprint.ValidityConditionNone,
				}},
			),
			statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{requirePresent(renamedTable)},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactPresent, Complete: true},
		renamedTable:      {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityValid {
		t.Fatalf("rename result = %+v", result)
	}
}

func TestPreconditionEvaluatorDefinitionsIncompleteOnlyPoisonsDependents(t *testing.T) {
	createTable := statementValidityAt(
		1,
		fingerprint.ValidityOperationCreate,
		[]fingerprint.ValidityRequirement{requireAbsent(preconditionTable)},
		[]fingerprint.ValidityEffect{createEffect(preconditionTable)},
	)
	createTable.Facts.DefinitionsComplete = false
	program := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			createTable,
			statementValidityAt(
				2,
				fingerprint.ValidityOperationSelect,
				[]fingerprint.ValidityRequirement{
					requirePresent(preconditionTable),
					requirePresent(preconditionColumn),
				},
				nil,
			),
		},
	}
	result := evaluateValidity(t, program, ValidityFactIndex{
		preconditionTable: {State: ValidityFactAbsent, Complete: true},
	})
	if result.Status != ValidityUnknown {
		t.Fatalf("incomplete definitions result = %+v", result)
	}
	if result.Statements[1].Reason != ValidityReasonIncompleteDefinitions {
		t.Fatalf("dependent reason = %q", result.Statements[1].Reason)
	}
}

func TestPreconditionEvaluatorConstraintPresentAbsentAndSkippedUnmodeledSyntax(t *testing.T) {
	conObj := fingerprint.ValidityObject{
		Kind: fingerprint.ValidityObjectConstraint, SchemaToken: "schema_1",
		ParentToken: preconditionTable.Token, Token: "constraint_1",
	}

	t.Run("constraint present passes drop constraint and invalidates absent", func(t *testing.T) {
		dropCon := statementValidityAt(1, fingerprint.ValidityOperationAlter, []fingerprint.ValidityRequirement{
			requirePresent(preconditionTable),
			requirePresent(conObj),
		}, []fingerprint.ValidityEffect{dropEffect(conObj)})

		resPresent := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{dropCon}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			conObj:            {State: ValidityFactPresent, Complete: true},
		})
		if resPresent.Status != ValidityValid {
			t.Fatalf("present constraint drop = %+v, want valid", resPresent)
		}

		resAbsent := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{dropCon}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			conObj:            {State: ValidityFactAbsent, Complete: true, EvidenceIDs: []string{"ev-1"}},
		})
		if resAbsent.Status != ValidityInvalid || len(resAbsent.Violations) != 1 || resAbsent.Violations[0].Object != conObj {
			t.Fatalf("absent constraint drop = %+v, want invalid", resAbsent)
		}

		dropConIfExists := statementValidityAt(1, fingerprint.ValidityOperationAlter, []fingerprint.ValidityRequirement{
			requirePresent(preconditionTable),
			{Object: conObj, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionIfExists},
		}, []fingerprint.ValidityEffect{{Action: fingerprint.ValidityEffectDrop, Object: conObj, Condition: fingerprint.ValidityConditionIfExists}})
		resIfExists := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{dropConIfExists}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
			conObj:            {State: ValidityFactAbsent, Complete: true},
		})
		if resIfExists.Status != ValidityValid {
			t.Fatalf("drop constraint if exists on absent constraint = %+v, want valid", resIfExists)
		}
	})

	t.Run("validityFactIndex extracts constraints from schema_metadata", func(t *testing.T) {
		facts := validityFactIndex(ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{statementValidityAt(1, fingerprint.ValidityOperationAlter, []fingerprint.ValidityRequirement{
				requirePresent(conObj),
			}, nil)},
		}, []provider.NormalizedEvidenceRef{{
			EvidenceID: "ev-schema-1",
			FactKind:   "schema_metadata",
			Fact: map[string]any{
				"schema": "schema_1", "table": preconditionTable.Token, "existence": "present",
				"fact_schema_version": 2, "metadata_complete": true,
				"columns":     []any{map[string]any{"column_name": "column_1"}},
				"constraints": []any{map[string]any{"constraint_name": "constraint_1", "constraint_type": "CHECK"}},
			},
		}})
		if got := facts[conObj]; got.State != ValidityFactPresent || !got.Complete {
			t.Fatalf("constraint fact from schema_metadata = %+v, want present/complete", got)
		}
	})

	t.Run("unmodeled valid syntax skips instead of unknown while absent table stays invalid", func(t *testing.T) {
		viewStmt := StatementValidityAtOrdinal{
			Ordinal: 1,
			Facts: fingerprint.StatementValidity{
				Complete:     false,
				Operation:    fingerprint.ValidityOperationCreate,
				Unsupported:  "unsupported_view",
				Requirements: []fingerprint.ValidityRequirement{requirePresent(preconditionTable)},
			},
		}
		resSkip := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{viewStmt}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactPresent, Complete: true},
		})
		if resSkip.Status != ValiditySkipped || resSkip.Statements[0].Reason != ValidityReasonUnmodeledSyntax {
			t.Fatalf("unmodeled view with present table = %+v, want skipped/unmodeled_syntax", resSkip)
		}
		resInvalid := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{viewStmt}}, ValidityFactIndex{
			preconditionTable: {State: ValidityFactAbsent, Complete: true},
		})
		if resInvalid.Status != ValidityInvalid || len(resInvalid.Violations) != 1 {
			t.Fatalf("unmodeled view with absent table = %+v, want invalid", resInvalid)
		}
	})

	t.Run("unmodeled CREATE VIEW and CTAS bind and apply table creation effects for subsequent statements", func(t *testing.T) {
		mapper := privacy.NewRunMapper()
		demoTok, _ := mapper.Token(privacy.KindSchema, "demo")
		accTok, _ := mapper.Token(privacy.KindTable, "accounts")
		copyTok, _ := mapper.Token(privacy.KindTable, "t_copy")
		viewTok, _ := mapper.Token(privacy.KindTable, "v_acc")
		binding := bindingOf("demo")
		rawProgram := ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Complete:    false,
						Operation:   fingerprint.ValidityOperationCreate,
						Unsupported: "create_table_as_select",
						Requirements: []fingerprint.ValidityRequirement{
							{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: copyTok}, State: fingerprint.ValidityRequirementAbsent, Condition: fingerprint.ValidityConditionNone},
							{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: accTok}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
						},
						Effects: []fingerprint.ValidityEffect{
							{Action: fingerprint.ValidityEffectCreate, Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: copyTok}, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 2,
					Facts: fingerprint.StatementValidity{
						Complete:     false,
						Operation:    fingerprint.ValidityOperationCreate,
						Unsupported:  "unsupported_view",
						Requirements: []fingerprint.ValidityRequirement{{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: accTok}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone}},
						Effects:      []fingerprint.ValidityEffect{{Action: fingerprint.ValidityEffectCreate, Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: viewTok}, Condition: fingerprint.ValidityConditionNone}},
					},
				},
				statementValidityAt(3, fingerprint.ValidityOperationSelect, []fingerprint.ValidityRequirement{
					requirePresent(fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: copyTok}),
					requirePresent(fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: demoTok, Token: viewTok}),
				}, nil),
			},
		}
		boundProgram, ok := bindValidityProgram(rawProgram, binding, mapper)
		if !ok || !boundProgram.Complete {
			t.Fatalf("bindValidityProgram failed: complete=%v ok=%v", boundProgram.Complete, ok)
		}
		copyBound := boundProgram.Statements[0].Facts.Effects[0].Object
		viewBound := boundProgram.Statements[1].Facts.Effects[0].Object
		accBound := boundProgram.Statements[0].Facts.Requirements[1].Object
		if copyBound.SchemaToken != demoTok || viewBound.SchemaToken != demoTok {
			t.Fatalf("expected bound Effect schema tokens: copy=%+v view=%+v", copyBound, viewBound)
		}
		res := evaluateValidity(t, boundProgram, ValidityFactIndex{
			accBound:  {State: ValidityFactPresent, Complete: true},
			copyBound: {State: ValidityFactAbsent, Complete: true},
			viewBound: {State: ValidityFactAbsent, Complete: true},
		})
		if res.Status != ValiditySkipped || len(res.Violations) != 0 {
			t.Fatalf("CTAS + CREATE VIEW followed by SELECT = %+v, want ValiditySkipped without false violation", res)
		}
		if res.Statements[2].Status != ValidityValid {
			t.Fatalf("subsequent SELECT status = %+v, want ValidityValid", res.Statements[2])
		}
	})

	t.Run("pg standalone drop index skips unknown table-less index", func(t *testing.T) {
		standaloneIdx := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectIndex, SchemaToken: "schema_1", Token: "index_1"}
		stmt := statementValidityAt(1, fingerprint.ValidityOperationDrop, []fingerprint.ValidityRequirement{
			requirePresent(standaloneIdx),
		}, []fingerprint.ValidityEffect{dropEffect(standaloneIdx)})
		res := evaluateValidity(t, ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{stmt}}, ValidityFactIndex{})
		if res.Status != ValiditySkipped || res.Statements[0].Reason != ValidityReasonUnmodeledSyntax {
			t.Fatalf("pg standalone DROP INDEX = %+v, want skipped", res)
		}
	})
}
