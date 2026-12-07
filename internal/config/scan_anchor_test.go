package config

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
)

// regexInstances returns strings that expr matches, one per alternative with
// the shortest repeat counts, so a test can ask the prefilters about every
// shape the pattern itself holds. A class gives all its runes when it has at
// most 8, else one: the first of "0Aa_- !" it holds.
func regexInstances(t *testing.T, expr string) []string {
	t.Helper()
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	var walk func(n *syntax.Regexp) []string
	walk = func(n *syntax.Regexp) []string {
		switch n.Op {
		case syntax.OpLiteral:
			return []string{string(n.Rune)}
		case syntax.OpCharClass:
			var all []string
			count := 0
			for i := 0; i < len(n.Rune); i += 2 {
				count += int(n.Rune[i+1]-n.Rune[i]) + 1
			}
			if count <= 8 {
				for i := 0; i < len(n.Rune); i += 2 {
					for c := n.Rune[i]; c <= n.Rune[i+1]; c++ {
						all = append(all, string(c))
					}
				}
				return all
			}
			for _, c := range "0Aa_- !" {
				for i := 0; i < len(n.Rune); i += 2 {
					if n.Rune[i] <= c && c <= n.Rune[i+1] {
						return []string{string(c)}
					}
				}
			}
			t.Fatalf("no pick for a class of %q", expr)
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			return []string{"a"}
		case syntax.OpCapture:
			return walk(n.Sub[0])
		case syntax.OpPlus:
			return walk(n.Sub[0])
		case syntax.OpRepeat:
			return []string{strings.Repeat(walk(n.Sub[0])[0], n.Min)}
		case syntax.OpAlternate:
			var all []string
			for _, s := range n.Sub {
				all = append(all, walk(s)...)
			}
			return all
		case syntax.OpConcat:
			acc := []string{""}
			for _, s := range n.Sub {
				var next []string
				for _, a := range acc {
					for _, b := range walk(s) {
						next = append(next, a+b)
					}
				}
				acc = next
			}
			return acc
		}
		return []string{""} // star, quest, empty match, anchors and \b
	}
	out := walk(re)
	m := regexp.MustCompile(expr)
	for _, in := range out {
		if !m.MatchString(in) {
			t.Fatalf("instance %q does not match %q", in, expr)
		}
	}
	return out
}

// A prefix added to tokenRe without its tokenAnchors entry fails.
func TestTokenAnchorsTrackTokenRe(t *testing.T) {
	for _, in := range regexInstances(t, tokenRe.String()) {
		if !mayHaveToken(in) {
			t.Errorf("mayHaveToken misses %q", in)
		}
	}
}

// candidateLines finds a key by kwAnchors, a header by hdrAnchors.
func TestLineAnchorsTrackKvHeadAndHeaderRe(t *testing.T) {
	has := func(in string, words []string) bool {
		for _, w := range words {
			if strings.Contains(strings.ToLower(in), w) {
				return true
			}
		}
		return false
	}
	for _, in := range regexInstances(t, kvHead) {
		if !has(in, kwAnchors) {
			t.Errorf("kwAnchors miss %q", in)
		}
	}
	for _, in := range regexInstances(t, headerRe.String()) {
		if !has(in, hdrAnchors) || candidateLines(in) == "" {
			t.Errorf("hdrAnchors or candidateLines miss %q", in)
		}
	}
}

// clsKeyChar is a hand copy of kvHead's key character class, [a-z0-9_.-] under
// (?i), for the bytes below 0x80 (needsFullPass sends the folds above to the full pass).
func TestKeyCharTracksKvHead(t *testing.T) {
	p, err := syntax.Parse(kvHead, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	var walk func(*syntax.Regexp)
	walk = func(n *syntax.Regexp) {
		if n.Op == syntax.OpCharClass && len(n.Rune) > 8 { // not the quote and blank classes
			found++
			for b := 0; b < 128; b++ {
				in := false
				for i := 0; i < len(n.Rune); i += 2 {
					in = in || n.Rune[i] <= rune(b) && rune(b) <= n.Rune[i+1]
				}
				if in != clsKeyChar[b] {
					t.Errorf("byte %#x: kvHead class %v, clsKeyChar %v", b, in, clsKeyChar[b])
				}
			}
		}
		for _, s := range n.Sub {
			walk(s)
		}
	}
	walk(p)
	if found != 2 {
		t.Fatalf("found %d key classes in kvHead, want 2: update this test", found)
	}
}

// Every PEM regexp match holds pemAnchor, which gates the full pass.
func TestPemAnchorTracksPemRegexps(t *testing.T) {
	for _, re := range []*regexp.Regexp{pemRe, orphanEndRe, binPemRe} {
		for _, in := range regexInstances(t, re.String()) {
			if !strings.Contains(in, pemAnchor) {
				t.Errorf("%q lacks %q", in, pemAnchor)
			}
		}
	}
}

// A shape urlRe accepts that mayHaveURL rejects fails.
func TestMayHaveURLTracksUrlRe(t *testing.T) {
	for _, in := range regexInstances(t, urlRe.String()) {
		if !mayHaveURL(in) {
			t.Errorf("mayHaveURL misses %q", in)
		}
	}
}
