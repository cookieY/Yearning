package database

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type constraintAdapterStub struct {
	Adapter
	items     []MetadataConstraint
	err       error
	supported bool
}

func (s *constraintAdapterStub) ListConstraints(context.Context, *PurposePool, string, string) ([]MetadataConstraint, error) {
	if !s.supported {
		panic("unsupported constraint reader must not execute")
	}
	return s.items, s.err
}

type constraintUnsupportedStub struct {
	Adapter
}

func TestListConstraintsCapabilityAndErrorPropagation(t *testing.T) {
	items := []MetadataConstraint{
		{SchemaName: "demo", TableName: "t_orders", ConstraintName: "chk_orders_amt", ConstraintType: "CHECK"},
	}
	got, supported, err := ListConstraints(context.Background(),
		&constraintAdapterStub{items: items, supported: true}, nil, "demo", "t_orders")
	if err != nil || !supported || len(got) != 1 || got[0].ConstraintName != "chk_orders_amt" {
		t.Fatalf("supported ListConstraints = %+v, %v, %v", got, supported, err)
	}

	got, supported, err = ListConstraints(context.Background(),
		&constraintUnsupportedStub{}, nil, "demo", "t_orders")
	if err != nil || supported || got != nil {
		t.Fatalf("unsupported ListConstraints = %+v, %v, %v", got, supported, err)
	}

	wantErr := errors.New("metadata query failed")
	_, supported, err = ListConstraints(context.Background(),
		&constraintAdapterStub{err: wantErr, supported: true}, nil, "demo", "t_orders")
	if !supported || !errors.Is(err, wantErr) {
		t.Fatalf("error ListConstraints = supported:%v err:%v", supported, err)
	}
}

func TestNormalizeConstraintType(t *testing.T) {
	cases := map[string]string{
		"PRIMARY KEY": "PRIMARY KEY",
		"p":           "PRIMARY KEY",
		"unique":      "UNIQUE",
		"FOREIGN KEY": "FOREIGN KEY",
		"c":           "CHECK",
		"exclude":     "EXCLUDE",
		"arbitrary":   "OTHER",
	}
	for raw, want := range cases {
		if got := NormalizeConstraintType(raw); got != want {
			t.Fatalf("NormalizeConstraintType(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestListConstraintsQueriesAndIdentifierValidation(t *testing.T) {
	if !strings.Contains(strings.ToUpper(mysqlListConstraintsSQL), "INFORMATION_SCHEMA.TABLE_CONSTRAINTS") {
		t.Fatalf("mysql constraints SQL must query information_schema.table_constraints: %s", mysqlListConstraintsSQL)
	}
	if !strings.Contains(pgListConstraintsSQL, "pg_catalog.pg_constraint") ||
		!strings.Contains(pgListConstraintsSQL, "$1") || !strings.Contains(pgListConstraintsSQL, "$2") {
		t.Fatalf("postgres constraints SQL invalid: %s", pgListConstraintsSQL)
	}
	a := &baseAdapter{ep: Endpoint{CompatibilityMod: "postgresql"}}
	if _, err := a.ListConstraints(context.Background(), nil, "bad;schema", "t_orders"); !errors.Is(err, ErrIdentifierInvalid) {
		t.Fatalf("invalid schema err = %v, want ErrIdentifierInvalid", err)
	}
	if _, err := a.ListConstraints(context.Background(), nil, "demo", "bad`table"); !errors.Is(err, ErrIdentifierInvalid) {
		t.Fatalf("invalid table err = %v, want ErrIdentifierInvalid", err)
	}
}
