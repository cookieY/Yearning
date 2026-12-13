package database

import (
	"context"
	"errors"
	"strings"
)

// MetadataConstraint holds normalized constraint metadata for a single table.
// ConstraintType is always one of the controlled uppercase enum values.
type MetadataConstraint struct {
	SchemaName     string
	TableName      string
	ConstraintName string
	ConstraintType string
}

type constraintReader interface {
	ListConstraints(ctx context.Context, pool *PurposePool, schema, table string) ([]MetadataConstraint, error)
}

func listConstraintsSQL(engine string) string {
	if engine == "mysql" {
		return mysqlListConstraintsSQL
	}
	return pgListConstraintsSQL
}

// NormalizeConstraintType restricts raw catalog constraint types to a
// controlled ASCII enum so driver text can never leak across privacy boundaries.
func NormalizeConstraintType(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "PRIMARY KEY", "P":
		return "PRIMARY KEY"
	case "UNIQUE", "U":
		return "UNIQUE"
	case "FOREIGN KEY", "F":
		return "FOREIGN KEY"
	case "CHECK", "C":
		return "CHECK"
	case "EXCLUDE", "X":
		return "EXCLUDE"
	default:
		return "OTHER"
	}
}

// ListConstraints queries table constraints via the optional dialect adapter
// extension without altering the frozen MetadataReader contract.
func ListConstraints(ctx context.Context, a Adapter, pool *PurposePool, schema, table string) ([]MetadataConstraint, bool, error) {
	reader, ok := a.(constraintReader)
	if !ok {
		return nil, false, nil
	}
	rows, err := reader.ListConstraints(ctx, pool, schema, table)
	if err != nil {
		return nil, true, err
	}
	return rows, true, nil
}

func (a *baseAdapter) ListConstraints(ctx context.Context, pool *PurposePool, schema, table string) ([]MetadataConstraint, error) {
	if err := ValidateIdentifier(schema); err != nil {
		return nil, err
	}
	if err := ValidateIdentifier(table); err != nil {
		return nil, err
	}
	var out []MetadataConstraint
	err := pool.withReadQueryer(ctx, true, func(q queryer) error {
		rows, err := q.QueryContext(ctx, listConstraintsSQL(a.engine()), schema, table)
		if err != nil {
			return errors.New("database: metadata query failed")
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name, rawType string
			if err := rows.Scan(&name, &rawType); err != nil {
				return err
			}
			out = append(out, MetadataConstraint{
				SchemaName:     schema,
				TableName:      table,
				ConstraintName: name,
				ConstraintType: NormalizeConstraintType(rawType),
			})
		}
		return rows.Err()
	})
	return out, err
}
