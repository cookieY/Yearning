//go:build revieweval

package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWireTapTransport_ConcurrentOpsIsolation(t *testing.T) {
	transport := &WireTapTransport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			if !strings.Contains(string(raw), SyntheticOpsEvidenceID) {
				t.Errorf("expected injected synthetic ops id in request: %s", string(raw))
			}
			// Echo marker from injected operational_context back in assistant finding.
			respContent := `{"schema_version":1,"outcome":"complete","summary":"ok","findings":[{"evidence_ids":["` + SyntheticOpsEvidenceID + `"],"fact_basis":"evidence"}],"tool_requests":[]}`
			body, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": respContent}}},
			})
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}
	client := &http.Client{Transport: transport}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wc := &WireCaseContext{
				CaseID:             "case-" + itoa(idx),
				OperationalContext: map[string]any{"worker": idx},
				CaptureBodies:      true,
			}
			payload, _ := json.Marshal(map[string]any{
				"messages": []map[string]any{
					{"role": "user", "content": `{"review_run_id":"11111111-1111-4111-8111-111111111111","normalized_evidence":[]}`},
				},
			})
			req, _ := http.NewRequestWithContext(
				WithWireCaseContext(context.Background(), wc),
				http.MethodPost,
				"https://stub.invalid/v1/chat/completions",
				bytes.NewReader(payload),
			)
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("Do failed: %v", err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			out, _ := io.ReadAll(resp.Body)
			if strings.Contains(string(out), SyntheticOpsEvidenceID) {
				t.Errorf("synthetic evidence id leaked in response: %s", string(out))
			}
			if !strings.Contains(string(out), "model_only") {
				t.Errorf("expected fact_basis downgraded to model_only: %s", string(out))
			}
			traces := wc.Traces()
			if len(traces) != 1 || !traces[0].OpsInjected || !traces[0].OpsStripped {
				t.Errorf("unexpected traces: %+v", traces)
			}
		}(i)
	}
	wg.Wait()
}

func TestNormalizeWireJSONForParity_UUIDDeterministic(t *testing.T) {
	a := []byte(`{"b":2,"run":"11111111-1111-4111-8111-111111111111","ops":"` + SyntheticOpsEvidenceID + `"}`)
	b := []byte(`{"ops":"` + SyntheticOpsEvidenceID + `","run":"22222222-2222-4222-8222-222222222222","b":2}`)
	na := string(NormalizeWireJSONForParity(a))
	nb := string(NormalizeWireJSONForParity(b))
	if na != nb {
		t.Fatalf("normalized JSON mismatch:\n%s\n%s", na, nb)
	}
	if !strings.Contains(na, SyntheticOpsEvidenceID) {
		t.Fatalf("SyntheticOpsEvidenceID must be preserved: %s", na)
	}
}
