//go:build revieweval

package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWireTapTransport_SSEPassthroughAndOpsStrip(t *testing.T) {
	t.Parallel()

	t.Run("passthrough_streams_incrementally_and_captures_trace", func(t *testing.T) {
		releaseSecond := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"first chunk\"}}]}\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-releaseSecond
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		}))
		defer srv.Close()

		wc := &WireCaseContext{CaseID: "sse-pass", CaptureBodies: true}
		tr := &WireTapTransport{Base: srv.Client().Transport}
		req, _ := http.NewRequestWithContext(WithWireCaseContext(context.Background(), wc), http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader([]byte(`{"messages":[{"role":"user","content":"{}"}]}`)))
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		defer resp.Body.Close()

		// Verify first chunk arrives BEFORE releaseSecond is closed (proving no io.ReadAll stall).
		buf := make([]byte, 256)
		n, err := resp.Body.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), "first chunk") {
			t.Fatalf("expected immediate first SSE chunk, got n=%d err=%v body=%q", n, err, string(buf[:n]))
		}
		close(releaseSecond)
		rest, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll rest failed: %v", err)
		}
		if !strings.Contains(string(rest), "[DONE]") {
			t.Fatalf("missing [DONE] in rest: %q", string(rest))
		}
		traces := wc.Traces()
		if len(traces) != 1 || traces[0].StatusCode != 200 || !strings.Contains(traces[0].RawResponseBody, "first chunk") {
			t.Fatalf("expected captured SSE trace, got %+v", traces)
		}
	})

	t.Run("strip_synthetic_ops_across_split_sse_chunks", func(t *testing.T) {
		fullJSON := fmt.Sprintf(`{"schema_version":1,"outcome":"complete","findings":[{"finding_key":"k1","fact_basis":"evidence","evidence_ids":[%q]}]}`, SyntheticOpsEvidenceID)
		// Split right in the middle of SyntheticOpsEvidenceID to test cross-chunk stripping.
		splitIdx := strings.Index(fullJSON, SyntheticOpsEvidenceID) + 12
		part1 := fullJSON[:splitIdx]
		part2 := fullJSON[splitIdx:]

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"checking ops context\"}}]}\n\n")
			_, _ = io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", "<think>ok</think>"+part1))
			_, _ = io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", part2))
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		wc := &WireCaseContext{
			CaseID:             "sse-ops",
			OperationalContext: map[string]any{"approved": true},
			CaptureBodies:      true,
		}
		tr := &WireTapTransport{Base: srv.Client().Transport}
		reqBody, _ := json.Marshal(map[string]any{
			"messages": []map[string]any{
				{"role": "user", "content": "Review request JSON payload follows.\n{\"normalized_evidence\":[]}"},
			},
		})
		req, _ := http.NewRequestWithContext(WithWireCaseContext(context.Background(), wc), http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		outBytes, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("ReadAll failed: %v", err)
		}
		outStr := string(outBytes)
		if strings.Contains(outStr, SyntheticOpsEvidenceID) {
			t.Fatalf("SyntheticOpsEvidenceID leaked in stripped SSE output: %s", outStr)
		}
		if !strings.Contains(outStr, `"fact_basis":"model_only"`) && !strings.Contains(outStr, `\"fact_basis\":\"model_only\"`) {
			t.Fatalf("expected fact_basis downgraded to model_only after stripping ops evidence: %s", outStr)
		}
		if !strings.Contains(outStr, "checking ops context") || !strings.Contains(outStr, "[DONE]") {
			t.Fatalf("expected reasoning passthrough and [DONE] preserved: %s", outStr)
		}
		traces := wc.Traces()
		if len(traces) != 1 || !traces[0].OpsInjected || !traces[0].OpsStripped {
			t.Fatalf("expected OpsInjected=true and OpsStripped=true, got %+v", traces)
		}
	})

	t.Run("split_close_think_tag_and_brace_inside_think_do_not_break_stripping_or_streaming", func(t *testing.T) {
		releaseAfterThink := make(chan struct{})
		fullJSON := fmt.Sprintf(`{"schema_version":1,"outcome":"complete","findings":[{"finding_key":"k1","fact_basis":"evidence","evidence_ids":[%q]}]}`, SyntheticOpsEvidenceID)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			// Inline <think> prose containing a chunk starting with '{' must still stream immediately.
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"<think>analyzing..."}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"{\"draft\":true} still thinking"}}]}`+"\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-releaseAfterThink
			// Split </think> right across two chunks.
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"</th"}}]}`+"\n\n")
			_, _ = io.WriteString(w, fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", "ink>\n"+fullJSON))
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if fl != nil {
				fl.Flush()
			}
		}))
		defer srv.Close()

		wc := &WireCaseContext{
			CaseID:             "sse-split-think",
			OperationalContext: map[string]any{"approved": true},
			CaptureBodies:      true,
		}
		tr := &WireTapTransport{Base: srv.Client().Transport}
		reqBody, _ := json.Marshal(map[string]any{
			"messages": []map[string]any{
				{"role": "user", "content": "Review request JSON payload follows.\n{\"normalized_evidence\":[]}"},
			},
		})
		req, _ := http.NewRequestWithContext(WithWireCaseContext(context.Background(), wc), http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewReader(reqBody))
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip failed: %v", err)
		}
		defer resp.Body.Close()

		// Both <think> chunks (including the one starting with '{') must stream BEFORE releaseAfterThink.
		var early strings.Builder
		buf := make([]byte, 512)
		for !strings.Contains(early.String(), "still thinking") {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				early.Write(buf[:n])
			}
			if rerr != nil {
				t.Fatalf("unexpected early read error: %v (got %q)", rerr, early.String())
			}
		}
		close(releaseAfterThink)
		rest, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll rest failed: %v", err)
		}
		all := early.String() + string(rest)
		if strings.Contains(all, SyntheticOpsEvidenceID) {
			t.Fatalf("split </think> leaked SyntheticOpsEvidenceID: %s", all)
		}
		traces := wc.Traces()
		if len(traces) != 1 || !traces[0].OpsStripped {
			t.Fatalf("expected OpsStripped=true after split </think>, got %+v", traces)
		}
	})
}
