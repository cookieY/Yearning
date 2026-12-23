package application

import (
	"sort"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

// hasClauseOrdering reports whether the statement carries ALTER TABLE clause
// ordinals. Unordered statements keep the flat evaluation path.
func hasClauseOrdering(f fingerprint.StatementValidity) bool {
	for _, requirement := range f.Requirements {
		if requirement.Clause != 0 {
			return true
		}
	}
	for _, effect := range f.Effects {
		if effect.Clause != 0 {
			return true
		}
	}
	return false
}

// collectClauseOrdinals returns the distinct non-negative clause ordinals in
// ascending order, or ok=false if any requirement or effect has Clause < 0.
func collectClauseOrdinals(f fingerprint.StatementValidity) ([]int, bool) {
	clauseSet := map[int]struct{}{}
	for _, requirement := range f.Requirements {
		if requirement.Clause < 0 {
			return nil, false
		}
		clauseSet[requirement.Clause] = struct{}{}
	}
	for _, effect := range f.Effects {
		if effect.Clause < 0 {
			return nil, false
		}
		clauseSet[effect.Clause] = struct{}{}
	}
	clauses := make([]int, 0, len(clauseSet))
	for clause := range clauseSet {
		clauses = append(clauses, clause)
	}
	sort.Ints(clauses)
	return clauses, true
}

func clauseRequirements(reqs []fingerprint.ValidityRequirement, clause int) []fingerprint.ValidityRequirement {
	var out []fingerprint.ValidityRequirement
	for _, requirement := range reqs {
		if requirement.Clause == clause {
			out = append(out, requirement)
		}
	}
	return out
}

func clauseEffects(effs []fingerprint.ValidityEffect, clause int) []fingerprint.ValidityEffect {
	var out []fingerprint.ValidityEffect
	for _, effect := range effs {
		if effect.Clause == clause {
			out = append(out, effect)
		}
	}
	return out
}

// evaluateClauses evaluates a multi-action ALTER TABLE in ascending clause order:
// each clause checks its requirements against live state from earlier clauses
// and applies its effects before advancing.
func (s *evaluatorState) evaluateClauses(
	statement StatementValidityAtOrdinal,
) (ValidityStatus, ValidityReason, []PreconditionViolation) {
	clauses, ok := collectClauseOrdinals(statement.Facts)
	if !ok {
		return ValidityUnknown, ValidityReasonIncompleteStatement, nil
	}

	initialObjects := s.snapshotObjects()
	initialTableDefs := s.snapshotTableDefinitions()
	restore := func() {
		s.objects = initialObjects
		s.tableDefinitions = initialTableDefs
	}
	tableUncertain := map[fingerprint.ValidityObject]bool{}
	for _, clause := range clauses {
		before := s.snapshotObjects()
		uncertainObjects := make(map[fingerprint.ValidityObject]bool, len(tableUncertain))
		for object := range tableUncertain {
			uncertainObjects[object] = true
		}
		skippedEffects := map[fingerprint.ValidityObject]fingerprint.ValidityCondition{}
		requirements := clauseRequirements(statement.Facts.Requirements, clause)
		violations, stopStatus, stopReason := s.checkRequirements(
			statement.Ordinal, before, requirements, uncertainObjects, skippedEffects,
		)
		if stopStatus != "" {
			restore()
			return stopStatus, stopReason, violations
		}
		if len(violations) > 0 {
			restore()
			return ValidityInvalid, ValidityReasonComplete, violations
		}
		if clause == 0 {
			if hasSkippedTable(skippedEffects) {
				return ValidityValid, ValidityReasonComplete, nil
			}
			for object := range uncertainObjects {
				if object.Kind == fingerprint.ValidityObjectTable {
					tableUncertain[object] = true
				}
			}
		}
		effects := clauseEffects(statement.Facts.Effects, clause)
		if len(effects) > 0 {
			if errReason := s.applyEffects(statement, effects, before, uncertainObjects, skippedEffects); errReason != "" {
				restore()
				return ValidityUnknown, errReason, nil
			}
		}
	}
	return ValidityValid, ValidityReasonComplete, nil
}

func hasSkippedTable(skippedEffects map[fingerprint.ValidityObject]fingerprint.ValidityCondition) bool {
	for object := range skippedEffects {
		if object.Kind == fingerprint.ValidityObjectTable {
			return true
		}
	}
	return false
}

func (s *evaluatorState) snapshotObjects() map[fingerprint.ValidityObject]ValidityObjectFact {
	out := make(map[fingerprint.ValidityObject]ValidityObjectFact, len(s.objects))
	for object, fact := range s.objects {
		out[object] = fact
	}
	return out
}

func (s *evaluatorState) snapshotTableDefinitions() map[fingerprint.ValidityObject]bool {
	out := make(map[fingerprint.ValidityObject]bool, len(s.tableDefinitions))
	for object, complete := range s.tableDefinitions {
		out[object] = complete
	}
	return out
}

func (s *evaluatorState) checkRequirements(
	ordinal int32,
	before map[fingerprint.ValidityObject]ValidityObjectFact,
	requirements []fingerprint.ValidityRequirement,
	uncertainObjects map[fingerprint.ValidityObject]bool,
	skippedEffects map[fingerprint.ValidityObject]fingerprint.ValidityCondition,
) ([]PreconditionViolation, ValidityStatus, ValidityReason) {
	var violations []PreconditionViolation
	for _, requirement := range requirements {
		if !validRequirement(requirement) {
			return nil, ValidityUnknown, ValidityReasonIncompleteStatement
		}

		fact, reason := s.get(before, requirement.Object)
		if fact.State == ValidityFactUnknown {
			if requirement.Object.Kind == fingerprint.ValidityObjectIndex &&
				requirement.Object.ParentToken == "" &&
				requirement.Object.SchemaToken != "" {
				return nil, ValiditySkipped, ValidityReasonUnmodeledSyntax
			}
			if conditionAllowsUnknown(requirement) {
				uncertainObjects[requirement.Object] = true
				continue
			}
			if len(violations) > 0 {
				return violations, ValidityInvalid, ValidityReasonComplete
			}
			return nil, ValidityUnknown, reason
		}
		if fact.State == stateForRequirement(requirement.State) {
			continue
		}
		if conditionAllowsOpposite(requirement, fact.State) {
			skippedEffects[requirement.Object] = requirement.Condition
			continue
		}
		violationReason := ViolationRequiredPresentObservedAbsent
		if requirement.State == fingerprint.ValidityRequirementAbsent {
			violationReason = ViolationRequiredAbsentObservedPresent
		}
		violations = append(violations, PreconditionViolation{
			Ordinal: ordinal, Object: requirement.Object,
			Required: requirement.State, Observed: fact.State,
			Condition: requirement.Condition, Reason: violationReason,
			EvidenceIDs: append([]string(nil), fact.EvidenceIDs...),
		})
	}
	return violations, "", ""
}

func shouldSkipUnmodeledRequirement(
	statement fingerprint.StatementValidity,
	ordered bool,
	earliestMutation map[fingerprint.ValidityObject]int,
	requirement fingerprint.ValidityRequirement,
) bool {
	if !ordered || requirement.Clause <= 0 {
		return false
	}
	if statement.Unsupported == "unsupported_sequential_alter_actions" {
		return true
	}
	minClause, ok := earliestMutation[requirement.Object]
	return ok && minClause < requirement.Clause
}

func (s *evaluatorState) evaluateUnmodeledSyntax(
	statement StatementValidityAtOrdinal,
) (ValidityStatus, ValidityReason, []PreconditionViolation) {
	before := s.snapshotObjects()
	ordered := hasClauseOrdering(statement.Facts)
	var earliestMutation map[fingerprint.ValidityObject]int
	if ordered && statement.Facts.Unsupported != "unsupported_sequential_alter_actions" {
		earliestMutation = earliestClauseMutations(statement.Facts.Effects)
	}
	var violations []PreconditionViolation
	for _, requirement := range statement.Facts.Requirements {
		if !validRequirement(requirement) || shouldSkipUnmodeledRequirement(statement.Facts, ordered, earliestMutation, requirement) {
			continue
		}
		fact, reason := s.get(before, requirement.Object)
		if fact.State == ValidityFactUnknown {
			if requirement.Object.Kind == fingerprint.ValidityObjectIndex &&
				requirement.Object.ParentToken == "" &&
				requirement.Object.SchemaToken != "" {
				continue
			}
			if conditionAllowsUnknown(requirement) {
				continue
			}
			if len(violations) > 0 {
				return ValidityInvalid, ValidityReasonComplete, violations
			}
			return ValidityUnknown, reason, nil
		}
		if fact.State == stateForRequirement(requirement.State) || conditionAllowsOpposite(requirement, fact.State) {
			continue
		}
		violationReason := ViolationRequiredPresentObservedAbsent
		if requirement.State == fingerprint.ValidityRequirementAbsent {
			violationReason = ViolationRequiredAbsentObservedPresent
		}
		violations = append(violations, PreconditionViolation{
			Ordinal: statement.Ordinal, Object: requirement.Object,
			Required: requirement.State, Observed: fact.State,
			Condition: requirement.Condition, Reason: violationReason,
			EvidenceIDs: append([]string(nil), fact.EvidenceIDs...),
		})
	}
	if len(violations) > 0 {
		return ValidityInvalid, ValidityReasonComplete, violations
	}
	s.applyUnmodeledCreateEffects(before, statement.Facts.Effects)
	return ValiditySkipped, ValidityReasonUnmodeledSyntax, nil
}

func earliestClauseMutations(effects []fingerprint.ValidityEffect) map[fingerprint.ValidityObject]int {
	out := map[fingerprint.ValidityObject]int{}
	record := func(obj fingerprint.ValidityObject, clause int) {
		if clause <= 0 {
			return
		}
		if prev, ok := out[obj]; !ok || clause < prev {
			out[obj] = clause
		}
	}
	for _, effect := range effects {
		record(effect.Object, effect.Clause)
		if effect.Replacement != nil {
			record(*effect.Replacement, effect.Clause)
		}
	}
	return out
}

func (s *evaluatorState) applyUnmodeledCreateEffects(
	before map[fingerprint.ValidityObject]ValidityObjectFact,
	effects []fingerprint.ValidityEffect,
) {
	for _, effect := range effects {
		if !validEffect(effect) || effect.Action != fingerprint.ValidityEffectCreate || effect.Object.Kind != fingerprint.ValidityObjectTable {
			continue
		}
		if effect.Condition == fingerprint.ValidityConditionIfNotExists {
			if pre, _ := s.get(before, effect.Object); pre.State == ValidityFactPresent {
				continue
			}
		}
		evidence := s.effectEvidence(before, effect)
		s.set(effect.Object, ValidityFactPresent, evidence)
		s.tableDefinitions[effect.Object] = false
	}
}
