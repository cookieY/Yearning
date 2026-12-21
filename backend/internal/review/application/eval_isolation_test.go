//go:build !revieweval

package application

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvalIsolation_DefaultBuildExcludesEvalAPIs(t *testing.T) {
	forbidden := map[string]bool{
		"OpenDatasourceCredentials":          true,
		"OpenDatasourceExecutionCredentials": true,
		"NewStandaloneEvalRunner":            true,
		"RecordFlowMetadata":                 true,
		"RecordProviderTemplates":            true,
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Clean(name))
		if rerr != nil {
			t.Fatalf("read %s: %v", name, rerr)
		}
		head := string(raw)
		if len(head) > 120 {
			head = head[:120]
		}
		if strings.Contains(head, "//go:build revieweval") {
			continue
		}
		file, perr := parser.ParseFile(fset, name, raw, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && forbidden[fn.Name.Name] {
				t.Fatalf("production file %s exports forbidden eval symbol %s under default build tags", name, fn.Name.Name)
			}
		}
	}
}
