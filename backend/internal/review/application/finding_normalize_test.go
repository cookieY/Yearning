package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestNormalizeFindingKey(t *testing.T) {
	k1 := "skill.a6a8dfde-1111-4222-8333-444455556666"
	k2 := "skill.b7b9e0ef-9999-4888-8777-111122223333"
	e1 := "exp.c1c2d3d4-5555-4666-8777-888899990000"
	skills := []agent.SkillInjection{
		{Name: "custom.ddl-forbid-timestamp-type", FindingKey: k1},
		{Name: "custom.dml-require-indexed-where", FindingKey: k2},
	}
	mandatory := map[string]bool{k1: true, k2: true}
	advisory := map[string]string{e1: "medium"}

	t.Run("exact key preserved", func(t *testing.T) {
		got, reason := normalizeFindingKey(k1, skills, mandatory, advisory)
		if got != k1 || reason != "" {
			t.Fatalf("got (%q, %q), want (%q, \"\")", got, reason, k1)
		}
	})

	t.Run("skill name mapped", func(t *testing.T) {
		got, reason := normalizeFindingKey("custom.ddl-forbid-timestamp-type", skills, mandatory, advisory)
		if got != k1 || reason != "skill_name" {
			t.Fatalf("got (%q, %q), want (%q, \"skill_name\")", got, reason, k1)
		}
	})

	t.Run("1-2 char uuid edit distance aligned", func(t *testing.T) {
		got, reason := normalizeFindingKey("skill.a6a8dfde-1111-4222-8333-444455556667", skills, mandatory, advisory)
		if got != k1 || reason != "uuid_edit_distance" {
			t.Fatalf("got (%q, %q), want (%q, \"uuid_edit_distance\")", got, reason, k1)
		}
		gotExp, reasonExp := normalizeFindingKey("exp.c1c2d3d4-5555-4666-8777-888899990001", skills, mandatory, advisory)
		if gotExp != e1 || reasonExp != "uuid_edit_distance" {
			t.Fatalf("got (%q, %q), want (%q, \"uuid_edit_distance\")", gotExp, reasonExp, e1)
		}
	})

	t.Run("unique 8-char prefix aligned", func(t *testing.T) {
		got, reason := normalizeFindingKey("skill.a6a8dfde-aaaa-4bbb-8ccc-ddddeeeeffff", skills, mandatory, advisory)
		if got != k1 || reason != "uuid_prefix" {
			t.Fatalf("got (%q, %q), want (%q, \"uuid_prefix\")", got, reason, k1)
		}
	})

	t.Run("cross-skill prefix suffix splice rejected", func(t *testing.T) {
		spliced := "skill.a6a8dfde-0000-4000-8000-111122223333"
		got, reason := normalizeFindingKey(spliced, skills, mandatory, advisory)
		if got != spliced || reason != "" {
			t.Fatalf("cross-skill splice must stay unaligned, got (%q, %q)", got, reason)
		}
	})
}

func TestNormalizeUUIDRef(t *testing.T) {
	id1 := "11111111-aaaa-4bbb-8ccc-1234567890ab"
	id2 := "99999999-dddd-4eee-8fff-abcdef123456"
	valid := map[string]bool{id1: true, id2: true}

	if got, healed := normalizeUUIDRef(id1, valid); got != id1 || healed {
		t.Fatalf("exact id altered: (%q, %v)", got, healed)
	}
	if got, healed := normalizeUUIDRef("11111111-aaaa-4bbb-8ccc-1234567890ac", valid); got != id1 || !healed {
		t.Fatalf("expected 1-char drift healed to %q, got (%q, %v)", id1, got, healed)
	}
	far := "11111111-aaaa-4bbb-8ccc-ffffffffffff"
	if got, healed := normalizeUUIDRef(far, valid); got != far || healed {
		t.Fatalf("expected far id untouched, got (%q, %v)", got, healed)
	}
}

func TestScrubInternalProseIdentifiers(t *testing.T) {
	k1 := "skill.a6a8dfde-1111-4222-8333-444455556666"
	names := map[string]string{k1: "custom.dml-require-indexed-where"}

	zhInput := "Checked index_metadata.indexes via table_statistics and safe_explain for " + k1 + " (unknown exp.00000000-0000-4000-8000-000000000001)."
	zhGot := scrubInternalProseIdentifiers(zhInput, names, "zh-CN")
	for _, leaked := range []string{"index_metadata", "table_statistics", "safe_explain", k1, "exp.00000000"} {
		if strings.Contains(zhGot, leaked) {
			t.Fatalf("zh-CN prose still contains %q: %q", leaked, zhGot)
		}
	}
	if !strings.Contains(zhGot, "custom.dml-require-indexed-where") {
		t.Fatalf("expected matched skill name preserved in zh-CN prose: %q", zhGot)
	}

	enInput := "Verified index_metadata and schema_metadata for " + k1
	enGot := scrubInternalProseIdentifiers(enInput, names, "en-US")
	if !strings.Contains(enGot, "index metadata") || !strings.Contains(enGot, "schema metadata") || strings.Contains(enGot, "index_metadata") {
		t.Fatalf("unexpected en-US scrubbed prose: %q", enGot)
	}
}

func TestClassifyStageModelTurnErrorCapsTruncatedRetries(t *testing.T) {
	truncErr := fmt.Errorf("%w: eof", provider.ErrOutputTruncated)
	schemaErr := fmt.Errorf("%w: bad json", provider.ErrSchemaInvalid)

	truncRetries := 0
	truncLocale := 0
	out1 := classifyStageModelTurnError(context.Background(), stageModelTurnInput{
		runID:          "run-1",
		canRetry:       true,
		localeFailures: &truncLocale,
		schemaRetries:  &truncRetries,
	}, truncErr, nil)
	if out1.retry != modelTurnRetrySchema || truncRetries != 1 {
		t.Fatalf("first truncated error must retry once, got retry=%v count=%d", out1.retry, truncRetries)
	}
	out2 := classifyStageModelTurnError(context.Background(), stageModelTurnInput{
		runID:          "run-1",
		canRetry:       true,
		localeFailures: &truncLocale,
		schemaRetries:  &truncRetries,
	}, truncErr, nil)
	if out2.retry != modelTurnNoRetry || out2.err == nil {
		t.Fatalf("second truncated error must stop retrying, got retry=%v err=%v", out2.retry, out2.err)
	}

	schemaRetries := 0
	schemaLocale := 0
	for i := 0; i < 2; i++ {
		out := classifyStageModelTurnError(context.Background(), stageModelTurnInput{
			runID:          "run-1",
			canRetry:       true,
			localeFailures: &schemaLocale,
			schemaRetries:  &schemaRetries,
		}, schemaErr, nil)
		if out.retry != modelTurnRetrySchema {
			t.Fatalf("non-truncated schema retry %d must continue (RCP-20261101), got %v", i+1, out.retry)
		}
	}
	if !errors.Is(truncErr, provider.ErrSchemaInvalid) {
		t.Fatal("ErrOutputTruncated must wrap ErrSchemaInvalid")
	}
}
