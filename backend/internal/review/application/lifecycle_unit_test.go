package application

import (
	"context"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
)

func TestServicesLifecycleCtxAndCancellationPropagation(t *testing.T) {
	var nilSvc *Services
	if nilSvc.lifecycleCtx() == nil {
		t.Fatal("nil Services lifecycleCtx must return non-nil context")
	}
	defaultSvc := &Services{}
	if defaultSvc.lifecycleCtx() == nil {
		t.Fatal("default Services lifecycleCtx must return non-nil context")
	}

	ctx, cancel := context.WithCancel(context.Background())
	svc := &Services{LifecycleCtx: ctx}
	if svc.lifecycleCtx() != ctx {
		t.Fatal("lifecycleCtx must return injected LifecycleCtx")
	}

	cancel()
	er := &EphemeralRun{
		ID:    "run-cancel-test",
		state: domain.RunStateReady,
		Run:   persistence.ReviewRunModel{ID: "run-cancel-test", State: string(domain.RunStateReady)},
	}
	// Cancelled lifecycle context exits ExecuteEphemeralRun cleanly without panicking.
	NewAgentRunner(svc, AgentDeps{}).ExecuteEphemeralRun(svc.lifecycleCtx(), er)
	if svc.lifecycleCtx().Err() == nil {
		t.Fatal("expected cancelled lifecycleCtx error")
	}
}
