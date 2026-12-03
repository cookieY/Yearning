package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUnwrapJSONEnvelopePrefixlessThinkAndLiteralThinkInJSON(t *testing.T) {
	validJSON := `{"schema_version":1,"review_run_id":"` + ProbeRunID + `","outcome":"complete","summary":"ok","findings":[],"tool_requests":[]}`

	t.Run("prefixless </think> plain json", func(t *testing.T) {
		body := []byte("  reasoning step 1\nstep 2\n</think>\n\n" + validJSON + "\n")
		out, err := decodeStructured(body, ProbeRunID)
		if err != nil || out == nil || out.Summary != "ok" {
			t.Fatalf("expected prefixless </think> json to decode cleanly, out=%+v err=%v", out, err)
		}
	})

	t.Run("prefixless </think> fenced json", func(t *testing.T) {
		body := []byte("internal chain of thought\n</think>\n```json\n" + validJSON + "\n```")
		out, err := decodeStructured(body, ProbeRunID)
		if err != nil || out == nil || out.Summary != "ok" {
			t.Fatalf("expected prefixless </think> fenced json to decode cleanly, out=%+v err=%v", out, err)
		}
	})

	t.Run("explicit <think>...</think> tag preserved", func(t *testing.T) {
		body := []byte("<think>deliberating</think>\n" + validJSON)
		out, err := decodeStructured(body, ProbeRunID)
		if err != nil || out == nil || out.Summary != "ok" {
			t.Fatalf("expected <think>...</think> json to decode cleanly, out=%+v err=%v", out, err)
		}
	})

	t.Run("literal </think> inside valid bare json string must not strip", func(t *testing.T) {
		literalPayload := `{"schema_version":1,"review_run_id":"` + ProbeRunID + `","outcome":"complete","summary":"contains </think> marker literally","findings":[],"tool_requests":[]}`
		out, err := decodeStructured([]byte(literalPayload), ProbeRunID)
		if err != nil || out == nil {
			t.Fatalf("valid JSON containing literal </think> must not be stripped or corrupted: err=%v", err)
		}
		if !strings.Contains(out.Summary, "</think>") {
			t.Fatalf("expected summary to retain literal </think>, got %q", out.Summary)
		}
	})

	t.Run("literal </think> inside fenced json string must not strip", func(t *testing.T) {
		literalPayload := "```json\n{\"schema_version\":1,\"review_run_id\":\"" + ProbeRunID + "\",\"outcome\":\"complete\",\"summary\":\"fenced </think> value\",\"findings\":[],\"tool_requests\":[]}\n```"
		out, err := decodeStructured([]byte(literalPayload), ProbeRunID)
		if err != nil || out == nil {
			t.Fatalf("valid fenced JSON containing literal </think> must not be stripped: err=%v", err)
		}
		if !strings.Contains(out.Summary, "</think>") {
			t.Fatalf("expected fenced summary to retain literal </think>, got %q", out.Summary)
		}
	})

	t.Run("prefixless </think> followed by explicit <think>...</think> unwraps both", func(t *testing.T) {
		body := []byte("step1\n</think>\n<think>step2</think>\n" + validJSON)
		out, err := decodeStructured(body, ProbeRunID)
		if err != nil || out == nil || out.Summary != "ok" {
			t.Fatalf("expected combined prefixless + explicit think blocks to unwrap cleanly, out=%+v err=%v", out, err)
		}
		fenced := []byte("step1\n</think>\n<think>step2</think>\n```json\n" + validJSON + "\n```")
		out2, err2 := decodeStructured(fenced, ProbeRunID)
		if err2 != nil || out2 == nil || out2.Summary != "ok" {
			t.Fatalf("expected fenced combined think blocks to unwrap cleanly, out=%+v err=%v", out2, err2)
		}
	})

	t.Run("literal </think> inside bare json array must not strip", func(t *testing.T) {
		rawArr := []byte(`[{"note":"literal </think> value"}]`)
		got := string(UnwrapJSONEnvelope(rawArr))
		if got != string(rawArr) {
			t.Fatalf("UnwrapJSONEnvelope corrupted JSON array containing </think>: got %q want %q", got, string(rawArr))
		}
	})

	t.Run("single-line and trailing-newline closed fences unwrap cleanly", func(t *testing.T) {
		for _, sample := range []string{
			"```{\"a\":1}```",
			"```json {\"a\":1}```",
			"```json{\"a\":1}```",
			"```JSON\n{\"a\":1}\n```\n",
		} {
			got := string(UnwrapJSONEnvelope([]byte(sample)))
			if got != `{"a":1}` {
				t.Fatalf("UnwrapJSONEnvelope(%q) = %q, want {\"a\":1}", sample, got)
			}
		}
		if got := string(UnwrapJSONEnvelope([]byte("````"))); got != "````" {
			t.Fatalf("expected 4-backtick input not to panic or corrupt, got %q", got)
		}
	})
}

func TestReviewStructuredPrefixlessThinkFallback(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": "checking index selectivity first\n</think>\n{\"schema_version\":1,\"review_run_id\":\"" + ProbeRunID + "\",\"outcome\":\"complete\",\"summary\":\"ok-prefixless\",\"findings\":[],\"tool_requests\":[]}",
				},
			}},
		})
	}))
	defer srv.Close()

	adapter := modeTestAdapter(t, srv, map[string]any{ConfigKeyOutputMode: OutputModeJSONObject})
	out, err := adapter.ReviewStructured(context.Background(), Request{ReviewRunID: ProbeRunID})
	if err != nil {
		t.Fatalf("ReviewStructured with prefixless </think> failed: %v", err)
	}
	if out.Response == nil || out.Response.Summary != "ok-prefixless" {
		t.Fatalf("unexpected decoded response: %+v", out.Response)
	}
}

func TestAllowedHeadsNormalizationValidationAndFiltering(t *testing.T) {
	if _, err := ValidateAllowedHeadsValue("ai-review"); err == nil {
		t.Fatal("expected non-array allowed_heads to fail validation")
	}
	if _, err := ValidateAllowedHeadsValue([]any{"ai-review", 42}); err == nil {
		t.Fatal("expected non-string element in allowed_heads to fail validation")
	}
	if _, err := ValidateAllowedHeadsValue([]any{"ai-review", "unknown-head"}); err == nil {
		t.Fatal("expected unknown head name to fail validation")
	}

	got, err := ValidateAllowedHeadsValue([]any{"review", "AI-REVIEW", "assistant", "diagnostics", "prompttool-ai"})
	if err != nil {
		t.Fatalf("expected valid canonical/alias heads, got err=%v", err)
	}
	want := []string{HeadAIReview, HeadAIAssistant, HeadAIDiagnose, HeadPromptToolAI}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("normalized heads mismatch: got=%v want=%v", got, want)
	}

	empty, err := ValidateAllowedHeadsValue([]any{})
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty slice allowed, got %v err=%v", empty, err)
	}

	eps := []Endpoint{
		{ProviderID: "p-san", Name: "san-only", SelectionPriority: 1, Configuration: map[string]any{ConfigKeyAllowedHeads: []string{HeadAIReview}}},
		{ProviderID: "p-flash", Name: "deepseek-flash", SelectionPriority: 2},
		{ProviderID: "p-diag", Name: "diag-only", SelectionPriority: 3, Configuration: map[string]any{ConfigKeyAllowedHeads: []any{HeadAIDiagnose}}},
	}

	reviewEps := FilterEndpointsForHead(eps, HeadAIReview)
	if len(reviewEps) != 2 || reviewEps[0].ProviderID != "p-san" || reviewEps[1].ProviderID != "p-flash" {
		t.Fatalf("unexpected ai-review filtered endpoints: %+v", reviewEps)
	}

	assistantEps := FilterEndpointsForHead(eps, HeadAIAssistant)
	if len(assistantEps) != 1 || assistantEps[0].ProviderID != "p-flash" {
		t.Fatalf("expected ai-assistant to skip p-san and route to p-flash, got %+v", assistantEps)
	}

	diagEps := FilterEndpointsForHead(eps, HeadAIDiagnose)
	if len(diagEps) != 2 || diagEps[0].ProviderID != "p-flash" || diagEps[1].ProviderID != "p-diag" {
		t.Fatalf("unexpected ai-diagnose filtered endpoints: %+v", diagEps)
	}

	promptEps := FilterEndpointsForHead(eps, HeadPromptToolAI)
	if len(promptEps) != 1 || promptEps[0].ProviderID != "p-flash" {
		t.Fatalf("unexpected prompttool_ai filtered endpoints: %+v", promptEps)
	}
}

func TestAllowsHeadFailClosedOnMalformedConfig(t *testing.T) {
	allHeads := []string{HeadAIReview, HeadAIAssistant, HeadAIDiagnose, HeadPromptToolAI}

	for _, bad := range []any{"ai-review", 123, []any{42}, []string{"unknown-head"}} {
		cfg := map[string]any{ConfigKeyAllowedHeads: bad}
		if got := AllowedHeads(cfg); got != nil {
			t.Fatalf("expected AllowedHeads(%#v)=nil for view compatibility, got %v", bad, got)
		}
		if _, restricted, valid := ParseAllowedHeads(cfg); !restricted || valid {
			t.Fatalf("expected ParseAllowedHeads(%#v) restricted=true valid=false, got restricted=%v valid=%v", bad, restricted, valid)
		}
		ep := Endpoint{ProviderID: "p-bad", Configuration: cfg}
		for _, h := range allHeads {
			if ep.AllowsHead(h) {
				t.Fatalf("expected AllowsHead(%q)=false on malformed allowed_heads %#v", h, bad)
			}
			if filtered := FilterEndpointsForHead([]Endpoint{ep}, h); len(filtered) != 0 {
				t.Fatalf("expected malformed endpoint filtered out for head %q, got %+v", h, filtered)
			}
		}
	}

	for _, unrestrictedCfg := range []map[string]any{
		nil,
		{},
		{ConfigKeyAllowedHeads: nil},
		{ConfigKeyAllowedHeads: []string{}},
		{ConfigKeyAllowedHeads: []any{}},
	} {
		if _, restricted, valid := ParseAllowedHeads(unrestrictedCfg); restricted || !valid {
			t.Fatalf("expected unrestricted valid ParseAllowedHeads for %#v, got restricted=%v valid=%v", unrestrictedCfg, restricted, valid)
		}
		ep := Endpoint{ProviderID: "p-open", Configuration: unrestrictedCfg}
		for _, h := range allHeads {
			if !ep.AllowsHead(h) {
				t.Fatalf("expected AllowsHead(%q)=true for unrestricted config %#v", h, unrestrictedCfg)
			}
		}
	}
}
