package application

import (
	"errors"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/diagnostics/domain"
)

func TestAllowedHeadsDiagnosticsInvocationErrorMapping(t *testing.T) {
	err := mapLLMInvocationError(errors.New(`review: no active provider for head "ai-diagnose"`))
	var de *domain.Error
	if !errors.As(err, &de) {
		t.Fatalf("expected diagnostics domain.Error, got %v", err)
	}
	detail, _ := de.Meta["detail"].(string)
	if !strings.Contains(detail, "supports head ai-diagnose") {
		t.Fatalf("expected explicit unmatched ai-diagnose head detail in Meta, got %+v", de.Meta)
	}
}
