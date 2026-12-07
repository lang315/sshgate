package config

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
	"unicode"
)

// variants is a set of strings for one regexp node: base is the plain
// instance a parent builds around, all every string worth trying at that node.
type variants struct {
	base string
	all  []string
	few  []string // the part of all that is cheap enough to combine with a sibling's other ways
	alts []string // the base of each way the node can match
}

// extraRunes are the non-ASCII runes a class is probed with: the two that
// (?i) folds to an ASCII letter, and two that fold to nothing.
var extraRunes = []rune{'\u017f', '\u212a', 'é', '中'}

func memberVariants(in func(rune) bool) variants {
	v := variants{}
	for c := rune(0); c < 128; c++ {
		// every ASCII member: a table that leaves a gap inside a run must show
		if in(c) {
			v.all = append(v.all, string(c))
		}
	}
	for _, c := range extraRunes {
		if in(c) {
			v.all = append(v.all, string(c))
			v.few = append(v.few, string(c))
		}
	}
	v.base = v.all[0]
	for _, c := range "0Aa_- !" {
		if in(c) {
			v.base = string(c)
			break
		}
	}
	v.few = append(v.few, v.base)
	v.alts = []string{v.base}
	return v
}

// regexVariants returns strings built from expr that a behavioural test runs
// through the scan: from a base instance, one position at a time takes every
// ASCII member of its class (plus extraRunes), every alternative, each
// (?i) literal in upper, lower and every fold of one rune, and a repeat's
// operand zero, min-1, min and min+1 times, so a prefilter that drops one
// shape the pattern accepts shows up as a count that differs from the full
// scan. Each such change is also tried beside every other way a sibling
// alternative can match (a separator only one of the names accepts).
func regexVariants(t *testing.T, expr string) []string {
	t.Helper()
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		t.Fatal(err)
	}
	rep := func(s string, n int) string { return strings.Repeat(s, max(n, 0)) }
	one := func(s string) variants { return variants{s, []string{s}, []string{s}, []string{s}} }
	var walk func(n *syntax.Regexp) variants
	walk = func(n *syntax.Regexp) variants {
		switch n.Op {
		case syntax.OpLiteral:
			s := string(n.Rune)
			if n.Flags&syntax.FoldCase == 0 {
				return one(s)
			}
			all := []string{strings.ToUpper(s), strings.ToLower(s)}
			few := all
			for i, r := range n.Rune {
				for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
					c := append([]rune(nil), n.Rune...)
					c[i] = f
					all = append(all, string(c))
					if f > 127 {
						few = append(few, string(c))
					}
				}
			}
			return variants{strings.ToLower(s), all, few, []string{strings.ToLower(s)}}
		case syntax.OpCharClass:
			return memberVariants(func(c rune) bool {
				for i := 0; i < len(n.Rune); i += 2 {
					if n.Rune[i] <= c && c <= n.Rune[i+1] {
						return true
					}
				}
				return false
			})
		case syntax.OpAnyChar:
			return memberVariants(func(rune) bool { return true })
		case syntax.OpAnyCharNotNL:
			return memberVariants(func(c rune) bool { return c != '\n' })
		case syntax.OpCapture:
			return walk(n.Sub[0])
		case syntax.OpPlus:
			v := walk(n.Sub[0])
			return variants{v.base, append(v.all, v.base+v.base), v.few, v.alts}
		case syntax.OpStar, syntax.OpQuest:
			v := walk(n.Sub[0])
			return variants{"", append(v.all, "", v.base+v.base), append(v.few, ""), append(v.alts, "")}
		case syntax.OpRepeat:
			v := walk(n.Sub[0])
			all := []string{rep(v.base, n.Min-1), rep(v.base, n.Min), rep(v.base, n.Min+1)}
			for _, s := range v.all {
				all = append(all, rep(s, n.Min), s) // every alternative min times, and once
				if n.Min > 1 {
					for _, p := range []int{0, n.Min / 2, n.Min - 1} {
						all = append(all, rep(v.base, p)+s+rep(v.base, n.Min-1-p))
					}
				}
			}
			// few: just the three counts around min, the rest multiplies with siblings
			return variants{rep(v.base, n.Min), all, all[:3], []string{rep(v.base, n.Min)}}
		case syntax.OpAlternate:
			out := variants{}
			for i, s := range n.Sub {
				v := walk(s)
				if i == 0 {
					out.base = v.base
				}
				out.all = append(out.all, v.all...)
				out.few = append(out.few, v.few...)
				out.alts = append(out.alts, v.alts...)
			}
			return out
		case syntax.OpConcat:
			subs := make([]variants, len(n.Sub))
			base := ""
			for i, s := range n.Sub {
				subs[i] = walk(s)
				base += subs[i].base
			}
			out := variants{base, []string{base}, []string{base}, []string{""}}
			for _, v := range subs { // every way of matching the whole, capped
				var next []string
				for _, a := range out.alts {
					for _, b := range v.alts {
						next = append(next, a+b)
					}
				}
				out.alts = next[:min(len(next), 12)] // 12 bounds the products of a long concat
			}
			join := func(i int, s string, j int, a string) string {
				b := ""
				for k, u := range subs {
					switch k {
					case i:
						b += s
					case j:
						b += a
					default:
						b += u.base
					}
				}
				return b
			}
			// element i takes each of its strings alone, and its few with element j
			// on each of its other ways
			for i, v := range subs {
				for _, s := range v.all {
					out.all = append(out.all, join(i, s, -1, ""))
				}
				for _, s := range v.few {
					for j, w := range subs {
						for _, a := range w.alts {
							if j != i && a != w.base {
								out.all = append(out.all, join(i, s, j, a))
							}
						}
					}
				}
			}
			out.few = out.all[:min(len(out.all), 16)] // 16 bounds the few of a parent
			return out
		}
		return one("") // empty match, anchors and \b
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range walk(re).all {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// The prefilters and the candidate scan may only skip work, never a hit: for
// strings built from every pattern the scan must count what the old full
// RedactPatterns (or, in a binary window, binaryPatterns) pass counts.
func TestScanMatchesOracleOnPatternVariants(t *testing.T) {
	// binary windows use only the PEM and token rules, so only they run there
	patterns := []struct {
		re     *regexp.Regexp
		binary bool
	}{{tokenRe, true}, {pemRe, true}, {binPemRe, true}, {orphanEndRe, true}, {headerRe, false}, {urlRe, false},
		{kvRe, false}, {kvBracketRe, false}, {kvArrayRe, false}, {regexp.MustCompile(kvHead), false}}
	// bare, and one of these in turn: each variant also sits in short text
	ctxs := [][2]string{{"a ", " b\n"}, {"\n", "\n"}, {"\xff ", "\xfe\n"}, {"x:", "\n"}}
	r := NewRedactor()
	done := map[string]bool{}
	step := 1 // under -race every step-th new string; CI runs them all without it
	if raceOn {
		step = 6
	}
	check := func(in string) {
		if !done[in] {
			done[in] = true
			if len(done)%step != 0 {
				return
			}
			checkSame(t, r, in, 4096, smallOver, false)
		}
	}
	// a kv rule's value part stays at its base form in the variants, which never
	// counts; so each kvHead variant is also paired with values that do
	vals := []string{"abc12345", `"abc12345"`, `'abc12345'`, `["abc12345"]`, `(abc12345`, `\"abc12345\"`}
	paired, counted := 0, 0
	for _, p := range patterns {
		vs := regexVariants(t, p.re.String())
		hits := 0
		for i, v := range vs {
			if p.re.MatchString(v) {
				hits++
			}
			c := ctxs[i%len(ctxs)]
			if p.re.String() == kvHead {
				for _, val := range vals {
					check(v + val)
					check(c[0] + v + val + c[1])
					paired++
					if _, n := RedactPatterns(v + val); len(n) > 0 {
						counted++
					}
				}
			}
			check(v)
			check(c[0] + v + c[1])
			if p.binary {
				check("\x00" + v)
				check("\x00" + c[0] + v + c[1])
			}
		}
		if hits == 0 {
			t.Errorf("no variant of %.40q matches it: the generator lost the pattern", p.re)
		}
	}
	// the pairing must pair with values that count, or it checks nothing
	if counted*3 < paired {
		t.Errorf("only %d of %d key+value strings count: the values do not pair", counted, paired)
	}
	t.Logf("kv pairing: %d of %d count", counted, paired)
	// keyKind decides which keys count, which no pattern shows: its own words
	// (the key word of kvHead may be only the last of them: "api_key").
	var keys []string
	for _, w := range []string{"pass", "password", "passwd", "passphrase", "pwd", "secret", "token", "auth", "apikey", "credential", "credentials", "authorization"} {
		keys = append(keys, w, "my_"+w, "X-"+w)
	}
	for _, w := range []string{"api", "access", "private", "secret", "app", "encryption", "signing", "master", "session", "hmac"} {
		keys = append(keys, w+"_key", w+"-key", w+".KEY")
	}
	for _, k := range keys {
		for _, f := range []string{"%s=abc12345", "%s: abc12345", `"%s": "abc12345"`, "--%s abc12345", "%s\n", "%s abc12345"} {
			in := strings.ReplaceAll(f, "%s", k)
			check(in)
			check("\n x " + in + "\n y")
		}
	}
}
