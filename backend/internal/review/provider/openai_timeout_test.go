package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithPerAttemptTimeout_IndependentPerRetryAndBoundedByOuterDeadline(t *testing.T) {
	t.Run("schema_repair_gets_fresh_attempt_timeout", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			time.Sleep(90 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"not-json"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"schema_version\":1,\"review_run_id\":\"` + ProbeRunID + `\",\"outcome\":\"complete\",\"summary\":\"ok\",\"findings\":[],\"tool_requests\":[]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		}))
		defer srv.Close()

		hc := &HTTPClient{Inner: srv.Client()}
		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID: "p1", Name: "t", BaseURL: srv.URL + "/v1", ModelName: "m", APIKey: "k",
			PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64),
		}, hc)
		if err != nil {
			t.Fatalf("NewOpenAIAdapter: %v", err)
		}

		// Two 90ms attempts (total >180ms) must succeed when per-attempt timeout is 150ms.
		ctx := WithPerAttemptTimeout(context.Background(), 150*time.Millisecond)
		out, err := adapter.ReviewStructured(ctx, ProbeRequest())
		if err != nil {
			t.Fatalf("ReviewStructured failed across fresh repair attempt: %v", err)
		}
		if hits.Load() != 2 || len(out.Calls) != 2 {
			t.Fatalf("expected 2 attempts/calls, got hits=%d calls=%d", hits.Load(), len(out.Calls))
		}
	})

	t.Run("transient_503_retry_gets_fresh_attempt_timeout", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			time.Sleep(110 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"busy"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"schema_version\":1,\"review_run_id\":\"` + ProbeRunID + `\",\"outcome\":\"complete\",\"summary\":\"ok\",\"findings\":[],\"tool_requests\":[]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		}))
		defer srv.Close()

		hc := &HTTPClient{Inner: srv.Client()}
		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID: "p1", Name: "t", BaseURL: srv.URL + "/v1", ModelName: "m", APIKey: "k",
			PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64),
		}, hc)
		if err != nil {
			t.Fatalf("NewOpenAIAdapter: %v", err)
		}

		// Attempt 1 (110ms) + 1s backoff + attempt 2 (110ms) exceeds 180ms total, yet each attempt is <180ms.
		ctx := WithPerAttemptTimeout(context.Background(), 180*time.Millisecond)
		out, err := adapter.ReviewStructured(ctx, ProbeRequest())
		if err != nil {
			t.Fatalf("ReviewStructured failed on 503 retry with fresh attempt timeout: %v", err)
		}
		if hits.Load() != 2 || len(out.Calls) != 2 {
			t.Fatalf("expected 2 attempts/calls, got hits=%d calls=%d", hits.Load(), len(out.Calls))
		}
	})

	t.Run("hung_single_attempt_times_out_at_per_attempt_limit", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		hc := &HTTPClient{Inner: srv.Client()}
		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID: "p1", Name: "t", BaseURL: srv.URL + "/v1", ModelName: "m", APIKey: "k",
			PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64),
		}, hc)
		if err != nil {
			t.Fatalf("NewOpenAIAdapter: %v", err)
		}

		ctx := WithPerAttemptTimeout(context.Background(), 90*time.Millisecond)
		if _, err := adapter.ReviewStructured(ctx, ProbeRequest()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	})

	t.Run("outer_stage_deadline_still_caps_execution", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		hc := &HTTPClient{Inner: srv.Client()}
		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID: "p1", Name: "t", BaseURL: srv.URL + "/v1", ModelName: "m", APIKey: "k",
			PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64),
		}, hc)
		if err != nil {
			t.Fatalf("NewOpenAIAdapter: %v", err)
		}

		outer, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		ctx := WithPerAttemptTimeout(outer, 600*time.Millisecond)
		if _, err := adapter.ReviewStructured(ctx, ProbeRequest()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected outer context.DeadlineExceeded, got %v", err)
		}
	})
}
