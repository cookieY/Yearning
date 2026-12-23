package fingerprint

import "strings"

// ValidityOperation is the parser-confirmed statement operation used by the
// deterministic execution-precondition evaluator.
type ValidityOperation string

const (
	ValidityOperationSelect      ValidityOperation = "select"
	ValidityOperationInsert      ValidityOperation = "insert"
	ValidityOperationUpdate      ValidityOperation = "update"
	ValidityOperationDelete      ValidityOperation = "delete"
	ValidityOperationMerge       ValidityOperation = "merge"
	ValidityOperationCreate      ValidityOperation = "create"
	ValidityOperationAlter       ValidityOperation = "alter"
	ValidityOperationDrop        ValidityOperation = "drop"
	ValidityOperationTruncate    ValidityOperation = "truncate"
	ValidityOperationComment     ValidityOperation = "comment"
	ValidityOperationSet         ValidityOperation = "set"
	ValidityOperationTransaction ValidityOperation = "transaction"
)

// ValidityObjectKind is one of the object classes covered by the bounded
// execution-precondition model.
type ValidityObjectKind string

const (
	ValidityObjectTable      ValidityObjectKind = "table"
	ValidityObjectColumn     ValidityObjectKind = "column"
	ValidityObjectIndex      ValidityObjectKind = "index"
	ValidityObjectConstraint ValidityObjectKind = "constraint"
)

// ValidityCondition records conditional DDL syntax that turns an otherwise
// invalid precondition into a successful no-op.
type ValidityCondition string

const (
	ValidityConditionNone        ValidityCondition = "none"
	ValidityConditionIfExists    ValidityCondition = "if_exists"
	ValidityConditionIfNotExists ValidityCondition = "if_not_exists"
)

// ValidityRequirementState is the observed state required by a statement.
type ValidityRequirementState string

const (
	ValidityRequirementPresent ValidityRequirementState = "present"
	ValidityRequirementAbsent  ValidityRequirementState = "absent"
)

// ValidityEffectAction is a deterministic state transition. A rename keeps
// Object as the old identity and Replacement as the new identity.
type ValidityEffectAction string

const (
	ValidityEffectCreate ValidityEffectAction = "create"
	ValidityEffectDrop   ValidityEffectAction = "drop"
	ValidityEffectRename ValidityEffectAction = "rename"
)

// ValidityObject contains only RunMapper tokens and their relationship scope.
// ParentToken distinguishes same-named columns or indexes on different tables.
type ValidityObject struct {
	Kind        ValidityObjectKind `json:"kind"`
	Token       string             `json:"token"`
	SchemaToken string             `json:"schema_token,omitempty"`
	ParentToken string             `json:"parent_token,omitempty"`
}

// String renders a stable display key for diagnostics and tests.
func (o ValidityObject) String() string {
	var b strings.Builder
	b.WriteString(string(o.Kind))
	b.WriteByte(':')
	if o.SchemaToken != "" {
		b.WriteString(o.SchemaToken)
		b.WriteByte('.')
	}
	if o.ParentToken != "" {
		b.WriteString(o.ParentToken)
		b.WriteByte('.')
	}
	b.WriteString(o.Token)
	return b.String()
}

// ValidityRequirement is a parser-confirmed existence predicate.
type ValidityRequirement struct {
	Object    ValidityObject           `json:"object"`
	State     ValidityRequirementState `json:"state"`
	Condition ValidityCondition        `json:"condition"`
	// Clause is the 1-based subcommand ordinal for ordered multi-action ALTER TABLE
	// statements; 0 means no clause ordering is required (single action/non-ALTER).
	Clause int `json:"clause,omitempty"`
}

// ValidityEffect is a parser-confirmed existence transition.
type ValidityEffect struct {
	Action      ValidityEffectAction `json:"action"`
	Object      ValidityObject       `json:"object"`
	Replacement *ValidityObject      `json:"replacement,omitempty"`
	Condition   ValidityCondition    `json:"condition"`
	// Clause is the 1-based subcommand ordinal for ordered multi-action ALTER TABLE
	// statements; 0 means no clause ordering is required (single action/non-ALTER).
	Clause int `json:"clause,omitempty"`
}

// StatementValidity is the per-original-statement semantic program consumed
// by the ordered evaluator. Complete means the statement's addressed-object
// preconditions/effects are safe to model. DefinitionsComplete additionally
// says every addressable column/index definition was captured.
type StatementValidity struct {
	Complete            bool                  `json:"complete"`
	DefinitionsComplete bool                  `json:"definitions_complete"`
	Operation           ValidityOperation     `json:"operation"`
	Requirements        []ValidityRequirement `json:"requirements,omitempty"`
	Effects             []ValidityEffect      `json:"effects,omitempty"`
	Unsupported         string                `json:"unsupported,omitempty"`
}

// IsUnmodeledSyntax reports whether the statement is syntactically valid DDL
// outside the bounded existence simulator's scope (as opposed to a parse
// fallback, mapper failure, or engine-unsupported conditional DDL).
func (v StatementValidity) IsUnmodeledSyntax() bool {
	if v.Complete {
		return false
	}
	switch v.Unsupported {
	case "unsupported_view",
		"create_table_as_select",
		"unsupported_schema_object",
		"unsupported_create_object",
		"unsupported_drop_object",
		"unsupported_alter_object",
		"unsupported_alter_action",
		"unsupported_add_action",
		"unsupported_drop_action",
		"unsupported_modify_action",
		"unsupported_alter_column_action",
		"unsupported_operation",
		"unsupported_standalone_index",
		"unsupported_alter_constraint",
		"unsupported_sequential_alter_actions":
		return true
	default:
		return false
	}
}

// ValidityConditionSupported reports whether the bounded conditional-DDL
// grammar is known to be supported across every contracted version of the
// actual engine. An empty engine is reserved for pure model tests. Vendor
// engines remain unknown until their full supported version range is proven.
func ValidityConditionSupported(
	engine string,
	operation ValidityOperation,
	objectKind ValidityObjectKind,
	condition ValidityCondition,
) bool {
	if condition == ValidityConditionNone {
		return true
	}
	if engine == "" {
		return true
	}
	engine = strings.ToLower(strings.TrimSpace(engine))
	switch engine {
	case "mysql":
		return operation == ValidityOperationCreate &&
			objectKind == ValidityObjectTable &&
			condition == ValidityConditionIfNotExists ||
			operation == ValidityOperationDrop &&
				objectKind == ValidityObjectTable &&
				condition == ValidityConditionIfExists
	case "postgresql":
		switch objectKind {
		case ValidityObjectTable:
			return operation == ValidityOperationCreate &&
				condition == ValidityConditionIfNotExists ||
				operation == ValidityOperationDrop &&
					condition == ValidityConditionIfExists
		case ValidityObjectIndex:
			return operation == ValidityOperationCreate &&
				condition == ValidityConditionIfNotExists ||
				operation == ValidityOperationDrop &&
					condition == ValidityConditionIfExists
		case ValidityObjectColumn:
			return operation == ValidityOperationAlter &&
				(condition == ValidityConditionIfNotExists ||
					condition == ValidityConditionIfExists)
		case ValidityObjectConstraint:
			return operation == ValidityOperationAlter &&
				condition == ValidityConditionIfExists
		}
	}
	return false
}
