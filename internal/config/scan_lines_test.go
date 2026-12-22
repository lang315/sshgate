package config

import (
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
	"time"
)

// scanText marks only when candidateLines does, and narrows by line, so the
// rules it relies on must stay within one line: no char class or literal may
// match '\n' (headerRe's lead character, the one before the line, aside).
func TestPatternsStayInLine(t *testing.T) {
	lead := `(^|[^a-z0-9_-])`
	if !strings.Contains(headerRe.String(), lead) {
		t.Fatal("headerRe changed its lead group; check it still stops at a line start")
	}
	hdr := regexp.MustCompile(strings.Replace(headerRe.String(), lead, `(^)`, 1))
	for name, re := range map[string]*regexp.Regexp{"header": hdr, "url": urlRe, "kv": kvRe, "kvBracket": kvBracketRe,
		"kvArray": kvArrayRe, "elem": elemRe, "token": tokenRe} {
		p, err := syntax.Parse(re.String(), syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		var walk func(*syntax.Regexp)
		walk = func(n *syntax.Regexp) {
			switch n.Op {
			case syntax.OpAnyChar:
				t.Errorf("%s: (?s). matches a newline", name)
			case syntax.OpCharClass:
				for i := 0; i+1 < len(n.Rune); i += 2 {
					if n.Rune[i] <= '\n' && '\n' <= n.Rune[i+1] {
						t.Errorf("%s: class %v matches a newline", name, n)
					}
				}
			case syntax.OpLiteral:
				if strings.ContainsRune(string(n.Rune), '\n') {
					t.Errorf("%s: literal with a newline", name)
				}
			}
			for _, s := range n.Sub {
				walk(s)
			}
		}
		walk(p)
	}
}

// checkLines: on a window with no anchor, the candidate lines mark exactly when the window does.
func checkLines(t *testing.T, s string) {
	t.Helper()
	if needsFullPass(s) {
		return
	}
	_, want := RedactPatterns(s)
	cand := candidateLines(s)
	var got map[string]int
	if cand != "" {
		_, got = RedactPatterns(cand)
	}
	if (got == nil) != (want == nil) {
		t.Fatalf("candidates %q mark %v, window %q marks %v", cand, got, s, want)
	}
}

// Every corpus line that marks something is a candidate (or needsFullPass): a new
// rule with no anchor in candidateLines fails here.
func TestCandidateLinesCorpus(t *testing.T) {
	ins, _ := filepath.Glob(filepath.Join("testdata", "redact", "*.in"))
	if len(ins) == 0 {
		t.Fatal("no corpus")
	}
	for _, f := range ins {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		checkLines(t, string(b))
		for _, l := range strings.SplitAfter(string(b), "\n") {
			checkLines(t, l)
		}
	}
}

// Random lines from key-ish pieces, whole and cut at every byte.
func TestCandidateLinesRandom(t *testing.T) {
	pieces := []string{"password", "PASSWORD", "Passwd", "token", "auth", "Authorization", "authorization", "api_key", "apiKey", "key", "secret",
		"pwd", "PWD", "requirepass", "credentials", "cookie", "Set-Cookie", "X-Api-Key", "--token", "--password", "x", "foo", "DB_", "_name", "-", ".", "_",
		"=", ":", ": ", " = ", " ", "  ", "\t", "\"", "'", "\\", "\\\"", "=>", ":=", "==", ",", ";", "[", "]", "(", ")", "{", "}", "<", ">", "$", "${", "%s", "/", "~/",
		"abc12345", "hunter2x", "true", "null", "xxx", "Bearer ", "[REDACTED:secret]", "\n", "\r\n", "\r", "é", "\x00"}
	rng := rand.New(rand.NewSource(7))
	step := 1 // under -race every step-th line (a multiple of 50, which cuts at every byte); CI runs them all without it
	if raceOn {
		step = 10
	}
	for i := 0; i < 20000; i += step {
		var sb strings.Builder
		for n := rng.Intn(12) + 1; n > 0; n-- {
			sb.WriteString(pieces[rng.Intn(len(pieces))])
		}
		s := sb.String()
		checkLines(t, s)
		if i%50 == 0 {
			for j := 1; j < len(s); j++ {
				checkLines(t, s[:j])
			}
		}
	}
}

func FuzzCandidateLines(f *testing.F) {
	for _, s := range []string{"password=hunter2x\n", "a key = b\n", "Failed password for root\n", "  password hunter2x\n", "--token abc12345 x\n", "x\n\"api_key\":\"abc12345\"\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkLines(t, s) })
}

// Edges of the line narrowing, against the pre-narrowing scan: a pair at a
// window or line edge, CRLF, a lone CR, and prose around a key word.
func TestScanTextEdges(t *testing.T) {
	lines := []string{"password=hunter2x", "Failed password for root", "password hunter2x", "  password hunter2x  ", "--token abc12345",
		"Authorization: Bearer abcdefghijklmnop", "\"api_key\":\"abc12345\"", "auth_method=oidc", "key = value1x", "DB_PASSWORD=${X}",
		"x [\"a\"] password:[\"abc12345\"]", "passwd: files systemd"}
	var cases []string
	for _, l := range lines {
		for _, eol := range []string{"\n", "\r\n", "\r", ""} {
			cases = append(cases, l+eol, "ok"+eol+l+eol+"ok"+eol, l+eol+l+eol)
			for pad := smallWin - len(l) - 3; pad <= smallWin+smallOver+3; pad++ {
				if pad > 0 {
					p := strings.Repeat("x", pad)
					cases = append(cases, p+eol+l+eol, p+l+eol, p+"\n"+l+eol+strings.Repeat("y", smallWin))
				}
			}
		}
	}
	step := 1 // under -race every step-th case; CI runs them all without it
	if raceOn {
		step = 6
	}
	for i := 0; i < len(cases); i += step {
		in := cases[i]
		checkSame(t, NewRedactor(), in, smallWin, smallOver, false)
		checkSame(t, NewRedactor(vaultSec), in, smallWin, smallOver, true)
	}
}

// candidateLines stays linear on one long line full of anchors: 512 KiB must
// finish well inside a fixed bound (a quadratic scan takes minutes).
func TestCandidateLinesLongLine(t *testing.T) {
	for _, piece := range []string{"cookie ", "password=null "} {
		in := strings.Repeat(piece, (512<<10)/len(piece))
		start := time.Now()
		if candidateLines(in) == "" {
			t.Fatalf("%q: no candidate line", piece)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%q: candidateLines took %v on one 512 KiB line", piece, d)
		}
	}
}

// candidateLines copies kvHead's key characters and separator start by hand
// (clsKeyChar, the separator check); a change to either must be made there too.
func TestCandidateLinesTrackKvHead(t *testing.T) {
	for _, want := range []string{
		`(-{0,2}[a-z0-9_.-]*?(?:pass|pwd|secret|token|key|auth|credential)[a-z0-9_.-]*)`,
		`(\\?["']?)([ \t]*(?::=|==|=>|=|:)[ \t]*|[ \t]+)`,
	} {
		if !strings.Contains(kvHead, want) {
			t.Errorf("kvHead no longer holds %s: update candidateLines to match, then this test", want)
		}
	}
}
