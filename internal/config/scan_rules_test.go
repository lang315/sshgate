package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// Every *Re rule of patterns.go must appear in the hand-kept test lists, so a
// new rule cannot skip the in-line and behavioural ties (CLAUDE.md, pattern editor).
func TestRuleListsCoverPatterns(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "patterns.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// helpers that mask nothing on their own, or are part of another rule
	helper := map[string]bool{"pemBeginRe": true, "markerRe": true, "onlyMarkersRe": true, "exprPrefixRe": true, "elemRe": true}
	notInLine := map[string]bool{"pemRe": true, "orphanEndRe": true} // PEM spans lines
	// identifiers of one function only: a name in a comment or a string is no tie
	idents := func(file, fn string) map[string]bool {
		af, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, d := range af.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == fn {
				ast.Inspect(fd, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						out[id.Name] = true
					}
					return true
				})
			}
		}
		if len(out) == 0 {
			t.Fatalf("%s not found in %s", fn, file)
		}
		return out
	}
	lines := idents("scan_lines_test.go", "TestPatternsStayInLine")
	behave := idents("scan_behave_test.go", "TestScanMatchesOracleOnPatternVariants")
	n := 0
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.VAR {
			continue
		}
		for _, sp := range g.Specs {
			for _, id := range sp.(*ast.ValueSpec).Names {
				if !strings.HasSuffix(id.Name, "Re") || helper[id.Name] {
					continue
				}
				n++
				if !behave[id.Name] {
					t.Errorf("%s is missing from the oracle list in scan_behave_test.go", id.Name)
				}
				if !notInLine[id.Name] && !lines[id.Name] {
					t.Errorf("%s is missing from TestPatternsStayInLine in scan_lines_test.go", id.Name)
				}
			}
		}
	}
	if n < 7 {
		t.Fatalf("found only %d rules in patterns.go: the parse lost them", n)
	}
}
