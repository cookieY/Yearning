package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRepetitionDetector_NormalLongThinkNeverTrips(t *testing.T) {
	t.Parallel()

	det := newRepetitionDetector("reasoning")
	var b strings.Builder
	for i := 0; i < 400; i++ {
		chunk := fmt.Sprintf("Step %03d: checking table_%03d column_%03d index selectivity and foreign key constraints for batch ordinal %d.\n", i, i, i*3, i+1)
		b.WriteString(chunk)
		if tripped, reason := det.Feed(chunk); tripped {
			t.Fatalf("normal long reasoning falsely tripped at step %d (%d bytes): %s", i, b.Len(), reason)
		}
	}
	if det.totalBytes < 20000 {
		t.Fatalf("expected >20KB normal think input, got %d bytes", det.totalBytes)
	}

	// Pure JSON in content channel (>12KB with repeated JSON keys/boilerplate) must never trip think-collapse.
	jsonDet := newRepetitionDetector("content")
	if tripped, reason := jsonDet.Feed(`{"schema_version":1,"outcome":"complete","findings":[`); tripped {
		t.Fatalf("JSON prefix falsely tripped: %s", reason)
	}
	for i := 0; i < 200; i++ {
		item := fmt.Sprintf(`{"finding_key":"k%03d","category":"performance","severity":"medium","fact_basis":"model_only","title":"Notice %03d","message":"Check table_%03d"},`, i, i, i)
		if tripped, reason := jsonDet.Feed(item); tripped {
			t.Fatalf("pure JSON >12KB falsely tripped think-collapse at item %d (%d bytes): %s", i, jsonDet.totalBytes, reason)
		}
	}
	if jsonDet.totalBytes < 14000 || !jsonDet.closedThink {
		t.Fatalf("expected >14KB pure JSON with closedThink=true, got bytes=%d closedThink=%v", jsonDet.totalBytes, jsonDet.closedThink)
	}
}

func TestRepetitionDetector_ConsecutiveRepeatAndCollapseTrip(t *testing.T) {
	t.Parallel()

	t.Run("consecutive_repeat_content", func(t *testing.T) {
		det := newRepetitionDetector("content")
		unit := "Let me re-verify the WHERE clause index coverage for this table. "
		tripped := false
		for i := 0; i < 8; i++ {
			if ok, _ := det.Feed(unit); ok {
				tripped = true
				break
			}
		}
		if !tripped {
			t.Fatal("expected consecutive >=32-byte x6 loop to trip circuit breaker")
		}
	})

	t.Run("think_entropy_collapse", func(t *testing.T) {
		det := newRepetitionDetector("reasoning")
		// Near-duplicate alternating sentences that avoid exact short period but collapse entropy over >12KB.
		p1 := "Checking rule alpha against schema metadata for orders table....\n"
		p2 := "Checking rule beta  against schema metadata for orders table....\n"
		tripped := false
		for i := 0; i < 260; i++ {
			chunk := p1
			if i%3 == 0 {
				chunk = p2
			}
			if ok, _ := det.Feed(chunk); ok {
				tripped = true
				break
			}
		}
		if !tripped {
			t.Fatal("expected unconverged >12KB low-entropy reasoning loop to trip circuit breaker")
		}
	})
}

func TestOpenAIAdapter_SSEStreamingAndLoopBreaker(t *testing.T) {
	t.Parallel()

	const runID = "00000000-0000-4000-8000-000000000001"
	validJSON := `{"schema_version":1,"review_run_id":"` + runID + `","outcome":"complete","summary":"ok","findings":[],"tool_requests":[]}`

	t.Run("normal_sse_with_reasoning_and_usage", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			chunks := []string{
				`data: {"choices":[{"delta":{"reasoning_content":"Inspecting schema and indexes carefully for statement 1."}}]}`,
				`data: {"choices":[{"delta":{"content":` + fmt.Sprintf("%q", validJSON[:40]) + `}}]}`,
				`data: {"choices":[{"delta":{"content":` + fmt.Sprintf("%q", validJSON[40:]) + `},"finish_reason":"stop"}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":321,"completion_tokens":89}}`,
				`data: [DONE]`,
			}
			for _, c := range chunks {
				_, _ = io.WriteString(w, c+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
		}))
		defer srv.Close()

		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID:          "p-sse-ok",
			Name:                "san-sse",
			ProviderKind:        "openai_compatible",
			BaseURL:             srv.URL,
			ModelName:           "vigil-4b",
			PrivacyContractHash: PrivacyContractHashSAN,
			OutputSchemaHash:    OutputSchemaHash,
			APIKey:              "k",
			Configuration:       map[string]any{"system_prompt_profile": "san"},
		}, &HTTPClient{Inner: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		out, err := adapter.ReviewStructured(context.Background(), Request{
			RequestSchemaVersion: 1,
			ReviewRunID:          runID,
			EngineProfile:        "mysql/mysql",
			SystemPrompt:         "sys",
		})
		if err != nil {
			t.Fatalf("unexpected SSE error: %v", err)
		}
		if out.Response == nil || out.Response.Outcome != "complete" {
			t.Fatalf("unexpected response: %+v", out.Response)
		}
		if out.Usage.InputTokens != 321 || out.Usage.OutputTokens != 89 {
			t.Fatalf("unexpected SSE usage: %+v", out.Usage)
		}
	})

	t.Run("pathological_sse_loop_aborts_and_cancels_upstream", func(t *testing.T) {
		var serverSawCancel atomic.Bool
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			unit := "Repeating the exact same verification step without making progress. "
			for i := 0; i < 500; i++ {
				select {
				case <-r.Context().Done():
					serverSawCancel.Store(true)
					return
				default:
				}
				_, err := io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", unit))
				if err != nil {
					serverSawCancel.Store(true)
					return
				}
				if fl != nil {
					fl.Flush()
				}
				time.Sleep(2 * time.Millisecond)
			}
		}))
		defer srv.Close()

		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID:          "p-sse-loop",
			Name:                "san-sse",
			ProviderKind:        "openai_compatible",
			BaseURL:             srv.URL,
			ModelName:           "vigil-4b",
			PrivacyContractHash: PrivacyContractHashSAN,
			OutputSchemaHash:    OutputSchemaHash,
			APIKey:              "k",
			Configuration:       map[string]any{"system_prompt_profile": "san"},
		}, &HTTPClient{Inner: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.ReviewStructured(context.Background(), Request{
			RequestSchemaVersion: 1,
			ReviewRunID:          runID,
			EngineProfile:        "mysql/mysql",
			SystemPrompt:         "sys",
		})
		if !errors.Is(err, ErrRepetitionLoopAborted) {
			t.Fatalf("expected ErrRepetitionLoopAborted, got %v", err)
		}
		// Give server goroutine a brief moment to observe context cancellation.
		deadline := time.Now().Add(500 * time.Millisecond)
		for !serverSawCancel.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !serverSawCancel.Load() {
			t.Fatal("expected upstream HTTP stream to be canceled immediately on circuit break")
		}
	})

	t.Run("stream_options_400_fallback", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			n := attempts.Add(1)
			if n == 1 && strings.Contains(string(raw), "stream_options") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"unknown field stream_options"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", validJSON))
		}))
		defer srv.Close()

		adapter, err := NewOpenAIAdapter(Endpoint{
			ProviderID:          "p-sse-fallback",
			Name:                "san-sse",
			ProviderKind:        "openai_compatible",
			BaseURL:             srv.URL,
			ModelName:           "vigil-4b",
			PrivacyContractHash: PrivacyContractHashSAN,
			OutputSchemaHash:    OutputSchemaHash,
			APIKey:              "k",
			Configuration:       map[string]any{"system_prompt_profile": "san"},
		}, &HTTPClient{Inner: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		out, err := adapter.ReviewStructured(context.Background(), Request{
			RequestSchemaVersion: 1,
			ReviewRunID:          runID,
			EngineProfile:        "mysql/mysql",
			SystemPrompt:         "sys",
		})
		if err != nil || out.Response == nil || out.Response.Outcome != "complete" {
			t.Fatalf("expected fallback retry without stream_options to succeed, got out=%+v err=%v", out, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("expected 2 attempts, got %d", attempts.Load())
		}
	})
}
