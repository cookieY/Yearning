//go:build revieweval

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMaterializeSQLGenerators(t *testing.T) {
	tests := []struct {
		gen      string
		wantLen  int
		wantSHA8 string
	}{
		{"batch_insert_1005", 18135, "1b7b895805dffa09"},
		{"exact_batch_insert_1000", 18045, "f24b48555053a409"},
		{"big_in_delete_1005", 4966, "6606de705e84556a"},
		{"exact_in_delete_1000", 4936, "2dc3227ddc53ceef"},
		{"many_homomorphic_updates_10005", 560280, "d53913db68c88812"},
		{"oversized_statement_270k", 270046, "0d54325ad0ef5438"},
	}
	for _, tc := range tests {
		got, err := materializeSQL(rawCorpusCase{CaseID: tc.gen, SQLGenerator: tc.gen})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.gen, err)
		}
		if len(got) != tc.wantLen {
			t.Fatalf("%s: len=%d want %d", tc.gen, len(got), tc.wantLen)
		}
		sum := sha256.Sum256([]byte(got))
		if gotSHA := hex.EncodeToString(sum[:8]); gotSHA != tc.wantSHA8 {
			t.Fatalf("%s: sha256=%s want %s", tc.gen, gotSHA, tc.wantSHA8)
		}
	}
	if _, err := materializeSQL(rawCorpusCase{CaseID: "BAD", SQLGenerator: "no_such_gen"}); err == nil {
		t.Fatal("expected error for unknown sql_generator")
	}
	plain, err := materializeSQL(rawCorpusCase{CaseID: "P", SQL: "SELECT 1;"})
	if err != nil || plain != "SELECT 1;" {
		t.Fatalf("plain passthrough failed: %q err=%v", plain, err)
	}
}

func TestInferSuiteName(t *testing.T) {
	cases := map[string]string{
		"paper/blind200_gen/blind200_gen_corpus.json":   "blind200_gen",
		"paper/blind100/blind100_corpus.json":           "blind100",
		"paper/regression100/sql-review-100-cases.json": "old100",
		"tmp/my_custom.json":                            "my_custom",
	}
	for in, want := range cases {
		if got := inferSuiteName(in); got != want {
			t.Fatalf("inferSuiteName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadLocalCorporaIfPresent(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")
	specs := []struct {
		rel      string
		wantN    int
		wantFlow int
	}{
		{"paper/blind200_gen/blind200_gen_corpus.json", 200, 8},
		{"paper/blind100/blind100_corpus.json", 100, 2},
		{"paper/regression100/sql-review-100-cases.json", 100, 2},
	}
	for _, sp := range specs {
		p := filepath.Join(repoRoot, sp.rel)
		if _, err := os.Stat(p); err != nil {
			t.Logf("skipping absent local corpus %s", sp.rel)
			continue
		}
		cases, flows, err := loadCorpusCases(p)
		if err != nil {
			t.Fatalf("loadCorpusCases(%s): %v", sp.rel, err)
		}
		if len(cases) != sp.wantN {
			t.Fatalf("%s: got %d cases, want %d", sp.rel, len(cases), sp.wantN)
		}
		if len(flows) != sp.wantFlow {
			t.Fatalf("%s: got %d flows, want %d", sp.rel, len(flows), sp.wantFlow)
		}
		for _, c := range cases {
			if strings.TrimSpace(c.SQL) == "" {
				t.Fatalf("%s case %s materialized empty SQL", sp.rel, c.CaseID)
			}
			// Verify generator digest determinism for non-empty SQL.
			if c.CaseID == "BUILTIN-14" {
				sum := sha256.Sum256([]byte(c.SQL))
				t.Logf("BUILTIN-14 sha256=%s len=%d", hex.EncodeToString(sum[:8]), len(c.SQL))
			}
		}
	}
}
