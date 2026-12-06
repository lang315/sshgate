package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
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
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	lines, behave := read("scan_lines_test.go"), read("scan_behave_test.go")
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
				word := regexp.MustCompile(`\b` + id.Name + `\b`)
				if !word.MatchString(behave) {
					t.Errorf("%s is missing from the oracle list in scan_behave_test.go", id.Name)
				}
				if !notInLine[id.Name] && !word.MatchString(lines) {
					t.Errorf("%s is missing from TestPatternsStayInLine in scan_lines_test.go", id.Name)
				}
			}
		}
	}
	if n < 7 {
		t.Fatalf("found only %d rules in patterns.go: the parse lost them", n)
	}
}
