package settings

import (
	"context"
	"testing"
)

func TestReadQueryApprovalEnabled_NilDBReturnsDefault(t *testing.T) {
	if got := ReadQueryApprovalEnabled(context.Background(), nil); got != DefaultQueryApprovalEnabled {
		t.Fatalf("expected default %v, got %v", DefaultQueryApprovalEnabled, got)
	}
}

func TestParseQueryApprovalEnabled(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "empty", raw: "", want: true},
		{name: "invalid_json", raw: "{not-json", want: true},
		{name: "missing_key", raw: `{"default_timeout_ms":30000}`, want: true},
		{name: "null_value", raw: `{"approval_enabled":null}`, want: true},
		{name: "disabled", raw: `{"approval_enabled":false}`, want: false},
		{name: "enabled", raw: `{"approval_enabled":true}`, want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseQueryApprovalEnabled([]byte(tc.raw)); got != tc.want {
				t.Fatalf("ParseQueryApprovalEnabled(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
