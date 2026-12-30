// wire_uuid_projection.go implements bijective, keyless deterministic RFC 4122 UUIDv4
// projection at the SAN LLM wire boundary so repeated invocations of identical SQL
// and evidence produce byte-stable wire IDs without altering DB primary keys.
package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/google/uuid"
)

type wireRunIDContextKey struct{}

func deterministicWireRunIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(wireRunIDContextKey{}).(string)
	return s
}

// deterministicUUIDv4 derives a valid RFC 4122 UUIDv4 (version=4, variant=10xx)
// deterministically from SHA-256 over a length-prefixed domain tag and keyless parts.
func deterministicUUIDv4(domainTag string, parts ...string) string {
	return deterministicUUIDv4WithExtra(domainTag, parts)
}

func deterministicUUIDv4WithExtra(domainTag string, parts []string, extra ...string) string {
	h := sha256.New()
	writeLenPrefixed(h, domainTag)
	for _, p := range parts {
		writeLenPrefixed(h, p)
	}
	for _, p := range extra {
		writeLenPrefixed(h, p)
	}
	sum := h.Sum(nil)
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40 // RFC 4122 version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant 10xx
	return uuid.UUID(b).String()
}

func writeLenPrefixed(h interface{ Write([]byte) (int, error) }, s string) {
	_, _ = h.Write([]byte(strconv.Itoa(len(s))))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(s))
	_, _ = h.Write([]byte{';'})
}

type wireUUIDProjector struct {
	overrideRunID string
	origRunID     string
	wireRunID     string

	groupOrigToWire map[string]string
	groupWireToOrig map[string]string
	evOrigToWire    map[string]string
	evWireToOrig    map[string]string
}

func newWireUUIDProjector(overrideRunID string) *wireUUIDProjector {
	return &wireUUIDProjector{
		overrideRunID:   strings.TrimSpace(overrideRunID),
		groupOrigToWire: make(map[string]string),
		groupWireToOrig: make(map[string]string),
		evOrigToWire:    make(map[string]string),
		evWireToOrig:    make(map[string]string),
	}
}

func canonicalGroupKeyParts(engineProfile string, g provider.AnonymizedGroup) []string {
	var ranges strings.Builder
	for i, rg := range g.StatementOrdinalRanges {
		if i > 0 {
			ranges.WriteByte(',')
		}
		ranges.WriteString(strconv.FormatInt(int64(rg.Start), 10))
		ranges.WriteByte('-')
		ranges.WriteString(strconv.FormatInt(int64(rg.End), 10))
	}
	return []string{
		engineProfile,
		g.RepresentativeShape,
		g.RepresentativeAnonymizedSQL,
		strconv.FormatInt(int64(g.StatementOrdinal), 10),
		ranges.String(),
	}
}

func assignBijectiveWireUUID(
	origID string,
	domainTag string,
	parts []string,
	origToWire map[string]string,
	wireToOrig map[string]string,
) string {
	if existing, ok := origToWire[origID]; ok {
		return existing
	}
	for salt := 0; ; salt++ {
		var cand string
		if salt == 0 {
			cand = deterministicUUIDv4WithExtra(domainTag, parts)
		} else {
			cand = deterministicUUIDv4WithExtra(domainTag, parts, "salt="+strconv.Itoa(salt))
		}
		if prev, taken := wireToOrig[cand]; !taken || prev == origID {
			origToWire[origID] = cand
			wireToOrig[cand] = origID
			return cand
		}
	}
}

// ProjectRequest returns a shallow-cloned provider.Request whose group_id,
// evidence_id, embedded safe_explain fact["group_id"], and eligible review_run_id
// are deterministically projected onto valid RFC 4122 UUIDv4 values.
func (p *wireUUIDProjector) ProjectRequest(req provider.Request) provider.Request {
	if p == nil {
		return req
	}
	out := req
	p.origRunID = req.ReviewRunID

	var projectedGroupIDs []string
	out.AnonymizedStatementGroups, projectedGroupIDs = p.projectRequestGroups(req.EngineProfile, req.AnonymizedStatementGroups)
	out.NormalizedEvidence = p.projectRequestEvidence(req.NormalizedEvidence)
	out.ReviewRunID = p.projectRequestRunID(req.EngineProfile, req.ReviewRunID, projectedGroupIDs)
	return out
}

func (p *wireUUIDProjector) projectRequestGroups(
	engineProfile string,
	in []provider.AnonymizedGroup,
) ([]provider.AnonymizedGroup, []string) {
	if len(in) == 0 {
		return in, nil
	}
	groups := make([]provider.AnonymizedGroup, len(in))
	projectedIDs := make([]string, len(in))
	for i, g := range in {
		if g.GroupID != "" {
			g.GroupID = assignBijectiveWireUUID(
				g.GroupID,
				"san-wire-group-v1",
				canonicalGroupKeyParts(engineProfile, g),
				p.groupOrigToWire,
				p.groupWireToOrig,
			)
		}
		projectedIDs[i] = g.GroupID
		groups[i] = g
	}
	return groups, projectedIDs
}

func (p *wireUUIDProjector) projectRequestEvidence(in []provider.NormalizedEvidenceRef) []provider.NormalizedEvidenceRef {
	if len(in) == 0 {
		return in
	}
	evs := make([]provider.NormalizedEvidenceRef, len(in))
	for i, ev := range in {
		ev.Fact = p.projectFactGroupID(ev.Fact)
		if ev.EvidenceID != "" {
			factJSON, err := json.Marshal(ev.Fact)
			if err != nil {
				factJSON = []byte(fmt.Sprint(ev.Fact))
			}
			ev.EvidenceID = assignBijectiveWireUUID(
				ev.EvidenceID,
				"san-wire-evidence-v1",
				[]string{ev.FactKind, string(factJSON)},
				p.evOrigToWire,
				p.evWireToOrig,
			)
		}
		evs[i] = ev
	}
	return evs
}

func (p *wireUUIDProjector) projectFactGroupID(fact map[string]any) map[string]any {
	if fact == nil {
		return nil
	}
	rawGID, ok := fact["group_id"].(string)
	if !ok || rawGID == "" {
		return fact
	}
	wireGID, mapped := p.groupOrigToWire[rawGID]
	if !mapped {
		return fact
	}
	cloned := make(map[string]any, len(fact))
	for k, v := range fact {
		cloned[k] = v
	}
	cloned["group_id"] = wireGID
	return cloned
}

func (p *wireUUIDProjector) projectRequestRunID(engineProfile, reviewRunID string, projectedGroupIDs []string) string {
	switch {
	case p.overrideRunID != "":
		p.wireRunID = p.overrideRunID
	case reviewRunID != "" && isValidUUIDString(reviewRunID) && len(projectedGroupIDs) > 0:
		p.wireRunID = deterministicUUIDv4WithExtra("san-wire-run-v1", []string{engineProfile}, projectedGroupIDs...)
	default:
		p.wireRunID = reviewRunID
	}
	return p.wireRunID
}

func isValidUUIDString(s string) bool {
	_, err := uuid.Parse(strings.TrimSpace(s))
	return err == nil
}

func lookupReverseWireUUID(wireID string, wireToOrig map[string]string) (string, bool) {
	if orig, ok := wireToOrig[wireID]; ok {
		return orig, true
	}
	norm := strings.ToLower(strings.TrimSpace(wireID))
	if orig, ok := wireToOrig[norm]; ok {
		return orig, true
	}
	return "", false
}

// RestoreResponse losslessly maps projected wire UUIDs in a provider.Response
// back to the stage's internal UUIDs, leaving any unmapped/fabricated UUIDs
// intact so downstream fail-closed governance still rejects them.
func (p *wireUUIDProjector) RestoreResponse(resp *provider.Response) {
	if p == nil || resp == nil {
		return
	}
	if p.wireRunID != "" && strings.EqualFold(strings.TrimSpace(resp.ReviewRunID), p.wireRunID) {
		resp.ReviewRunID = p.origRunID
	}
	for i := range resp.Findings {
		f := &resp.Findings[i]
		for j, gid := range f.FingerprintGroupIDs {
			if orig, ok := lookupReverseWireUUID(gid, p.groupWireToOrig); ok {
				f.FingerprintGroupIDs[j] = orig
			}
		}
		for j, eid := range f.EvidenceIDs {
			if orig, ok := lookupReverseWireUUID(eid, p.evWireToOrig); ok {
				f.EvidenceIDs[j] = orig
			}
		}
	}
	for i := range resp.ToolRequests {
		tr := &resp.ToolRequests[i]
		if tr.Arguments == nil {
			continue
		}
		if gid, ok := tr.Arguments["group_id"].(string); ok && gid != "" {
			if orig, mapped := lookupReverseWireUUID(gid, p.groupWireToOrig); mapped {
				cloned := make(map[string]any, len(tr.Arguments))
				for k, v := range tr.Arguments {
					cloned[k] = v
				}
				cloned["group_id"] = orig
				tr.Arguments = cloned
			}
		}
	}
}
