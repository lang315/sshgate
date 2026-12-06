package config

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

const (
	scanWindow  = 1 << 20  // bytes read per window
	scanOverlap = 64 << 10 // carried into the next window, so a block across the edge matches
)

// ScanSecrets reports the redaction hits in rd: vault secrets (kind
// "secret") and RedactPatterns kinds. It reads windows of scanWindow bytes,
// each prefixed by the previous window's last scanOverlap bytes, and answers
// with the first window in file order that has a hit; the counts are that
// window's, a lower bound. Up to scanWorkers()+1 windows are scanned at once
// (the one awaited and scanWorkers() queued behind it), one more is read.
// Scans of windows already queued behind the first hit keep running in their
// goroutines until done; the result is unchanged.
// nil: nothing matched.
//
// A window whose newly read bytes hold a NUL is binary: the key-value, header
// and URL heuristics read format and UI strings in executables, locale packs
// and compressed data as secrets, so there only vault secrets, PEM blocks with
// a body and an END line, and prefixed tokens count. NUL padding can therefore
// hide a "password=..." line, on auto-allow runs too; accepted, since a grant
// already lets exec print any remote file in an encoding redaction misses.
func ScanSecrets(r *Redactor, rd io.Reader) (map[string]int, error) {
	return scanSecrets(r, rd, scanWindow, scanOverlap)
}

// scanRes is one in-order result: a window's counts, or (end) the read's end,
// err nil for EOF.
type scanRes struct {
	c   map[string]int
	end bool
	err error
}

// scanSecrets reads windows in order and scans them in parallel (at most
// scanWorkers ahead), but answers as a sequential scan would: the first window
// in file order with a hit, or a read error only after every earlier window
// was clean.
func scanSecrets(r *Redactor, rd io.Reader, window, overlap int) (map[string]int, error) {
	stop := make(chan struct{})
	out := make(chan chan scanRes, scanWorkers())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(out)
		var prev []byte
		carry := 0
		send := func(ch chan scanRes) bool {
			select {
			case out <- ch:
				return true
			case <-stop:
				return false
			}
		}
		for {
			buf := make([]byte, overlap+window)
			copy(buf, prev[len(prev)-carry:])
			n, err := io.ReadFull(rd, buf[carry:carry+window])
			if n > 0 {
				ch := make(chan scanRes, 1)
				if !send(ch) {
					return
				}
				w, binary := buf[:carry+n], bytes.IndexByte(buf[carry:carry+n], 0) >= 0
				go func() { ch <- scanRes{c: scanWindowBytes(r, w, binary)} }()
				prev, carry = w, min(overlap, carry+n)
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = nil
			}
			if err != nil || n < window {
				ch := make(chan scanRes, 1)
				ch <- scanRes{end: true, err: err}
				send(ch)
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-done // nothing reads rd after we return
	}()
	for ch := range out {
		if res := <-ch; len(res.c) > 0 || res.end { // an empty map is no hit (a window the prefilters or the patterns found clean), so the scan goes on
			return res.c, res.err
		}
	}
	return nil, nil
}

func scanWorkers() int { return max(1, min(runtime.GOMAXPROCS(0), 8)) }

// scanWindowBytes is one window's verdict: the counts RedactPatterns (or, for
// a binary window, binaryPatterns) gives, plus vault secrets. The prefilters
// only skip a regex pass that cannot match.
func scanWindowBytes(r *Redactor, w []byte, binary bool) map[string]int {
	s, sec := r.RedactCount(string(w))
	var c map[string]int
	switch {
	case binary:
		if mayHaveToken(s) || strings.Contains(s, pemAnchor) {
			c = binaryPatterns(s)
		}
	default:
		c = scanText(s)
	}
	if sec > 0 {
		if c == nil {
			c = map[string]int{}
		}
		c["secret"] += sec
	}
	return c
}

const pemAnchor = "PRIVATE KEY" // every pemRe and binPemRe match holds it, case-sensitively

// needsFullPass: scanText sends such a window through the whole-window pass.
func needsFullPass(s string) bool {
	// (?i) also folds U+017F (long s) to s and U+212A (Kelvin) to k
	return strings.Contains(s, pemAnchor) || strings.Contains(s, "\u017f") || strings.Contains(s, "\u212a") || mayHaveToken(s) || mayHaveURL(s)
}

// scanText is RedactPatterns' counts for a text window, found cheaper when it
// can be. Every rule but PEM matches within one line (TestPatternsStayInLine),
// so with no PEM anchor a window marks nothing exactly when its candidate lines
// mark nothing: lines that might hold a key-value pair or header, which are
// few, run through RedactPatterns joined, the rest are skipped. A window with a
// hit, or an anchor this cannot narrow (PEM, token, URL password, a rune whose
// (?i) fold is a key letter), takes the whole-window pass, so counts are exact.
func scanText(s string) map[string]int {
	if needsFullPass(s) {
		_, c := RedactPatterns(s)
		return c
	}
	cand := candidateLines(s)
	if cand == "" {
		return nil
	}
	if _, c := RedactPatterns(cand); c == nil {
		return nil
	}
	_, c := RedactPatterns(s)
	return c
}

// kwAnchors are the lower-case words of kvHead, and "cookie" (headerRe), which
// TestScanFoldAnchors needs; candidateLines finds header names by hdrAnchors.
var kwAnchors = []string{"pass", "pwd", "secret", "token", "key", "auth", "credential", "cookie"}

// hdrAnchors: headerRe's names each hold one, case-insensitively.
var hdrAnchors = []string{"authorization", "cookie", "x-api-key"}

var clsKeyChar = class("A-Za-z0-9_.-") // kvHead's key characters

// candidateLines is the lines of s, each ended by '\n', that kvRe, kvBracketRe,
// kvArrayRe or headerRe could mark. A kv key is a whole run of key characters
// (a match cannot start inside a run: a value ends at a space, quote or
// backslash, none a key character), so it needs a key word, a separator
// start after the run (an optional \ and quote, then space, tab, ':' or '='),
// and keyKind to accept the run as the code does; headers need a name word.
// A superset of the lines that mark, never a subset.
func candidateLines(s string) string {
	// by hand: strings.ToLower turns invalid UTF-8 into U+FFFD and shifts byte
	// offsets, and valid runes change length too (U+212A KELVIN SIGN, 3 bytes,
	// lowers to "k", 1), which needsFullPass sends to the full pass.
	low := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		low[i] = c
	}
	l := string(low)
	var hits []int // positions on candidate lines; lines are found in one pass below
	flag := func(p int) { hits = append(hits, p) }
	for _, h := range hdrAnchors {
		for off := 0; ; {
			j := strings.Index(l[off:], h)
			if j < 0 {
				break
			}
			flag(off + j)
			off += j + len(h)
		}
	}
	kindOf := map[string]string{} // keyKind of each key run seen
	for _, k := range kwAnchors {
		for off := 0; ; {
			j := strings.Index(l[off:], k)
			if j < 0 {
				break
			}
			a, b := off+j, off+j+len(k)
			for a > 0 && clsKeyChar[s[a-1]] {
				a--
			}
			for b < len(s) && clsKeyChar[s[b]] {
				b++
			}
			off = b // the rest of this run is the same key
			c := b
			if c < len(s) && s[c] == '\\' {
				c++
			}
			if c < len(s) && (s[c] == '"' || s[c] == '\'') {
				c++
			}
			if c >= len(s) {
				continue
			}
			explicit := s[c] == ':' || s[c] == '='
			spaced := false // a whitespace-only separator; see spacedPair
			if s[c] == ' ' || s[c] == '\t' {
				d := c
				for d < len(s) && (s[d] == ' ' || s[d] == '\t') {
					d++
				}
				explicit = d < len(s) && (s[d] == ':' || s[d] == '=')
				spaced = true
			} else if !explicit {
				continue
			}
			kind, seen := kindOf[s[a:b]]
			if !seen {
				kind = keyKind(s[a:b])
				kindOf[s[a:b]] = kind
			}
			if kind == "" {
				continue
			}
			if !explicit && spaced {
				// spacedPair takes a "--flag value", or a password key alone on its line
				if !strings.HasPrefix(s[a:b], "--") {
					i := a
					for i > 0 && strings.IndexByte(" \t\"'\\", s[i-1]) >= 0 {
						i--
					}
					if kind != "password" || i > 0 && s[i-1] != '\n' {
						continue
					}
				}
			}
			flag(a)
		}
	}
	if len(hits) == 0 {
		return ""
	}
	slices.Sort(hits)
	// One forward walk: a search back to the line start per hit would be
	// quadratic on a long line full of anchors.
	var sb strings.Builder
	pos, start, end := 0, 0, -1
	for _, p := range hits {
		if p < end {
			continue // this line is already written
		}
		for ; pos < p; pos++ {
			if s[pos] == '\n' {
				start = pos + 1
			}
		}
		end = len(s)
		if e := strings.IndexByte(s[p:], '\n'); e >= 0 {
			end = p + e
		}
		sb.WriteString(s[start:end])
		sb.WriteByte('\n')
	}
	return sb.String()
}

// mayHaveURL: urlRe needs "://", then after non-separators a ':', then a
// non-empty run of non-separators ('@' is one) and the '@'.
func mayHaveURL(s string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], "://")
		if j < 0 {
			return false
		}
		i += j + 3
		for i < len(s) && !strings.ContainsRune(" \t\n\f\r:/@\"'", rune(s[i])) {
			i++
		}
		if i < len(s) && s[i] == ':' {
			k := i + 1
			for k < len(s) && !strings.ContainsRune(" \t\n\f\r@/\"'", rune(s[k])) {
				k++
			}
			if k > i+1 && k < len(s) && s[k] == '@' {
				return true
			}
		}
	}
}

// class is a byte set built from "A-Z"-style ranges and single bytes.
func class(spec string) *[256]bool {
	var t [256]bool
	for i := 0; i < len(spec); i++ {
		if i+2 < len(spec) && spec[i+1] == '-' && spec[i] != '-' && spec[i+2] != '-' {
			for c := int(spec[i]); c <= int(spec[i+2]); c++ {
				t[c] = true
			}
			i += 2
		} else {
			t[spec[i]] = true
		}
	}
	return &t
}

var (
	clsUpperDigit = class("A-Z0-9")
	clsAlnum      = class("A-Za-z0-9")
	clsAlnumU     = class("A-Za-z0-9_")
	clsAlnumUD    = class("A-Za-z0-9_-")
	clsAlnumD     = class("A-Za-z0-9-")
)

// tokenAnchors are tokenRe's prefixes with the least run of bytes of its class
// that must follow, so "task-force" is not a hit. Superset of tokenRe: its \b
// and the exact lengths are not checked.
var tokenAnchors = []struct {
	prefix string
	cls    *[256]bool
	n      int
}{
	{"AKIA", clsUpperDigit, 16}, {"ASIA", clsUpperDigit, 16},
	{"ghp_", clsAlnum, 20}, {"gho_", clsAlnum, 20}, {"ghu_", clsAlnum, 20}, {"ghs_", clsAlnum, 20}, {"ghr_", clsAlnum, 20},
	{"github_pat_", clsAlnumU, 20}, {"glpat-", clsAlnumUD, 20},
	{"xoxa-", clsAlnumD, 10}, {"xoxb-", clsAlnumD, 10}, {"xoxp-", clsAlnumD, 10}, {"xoxr-", clsAlnumD, 10},
	{"sk-", clsAlnumUD, 20}, {"sk_live_", clsAlnumUD, 20}, {"sk_test_", clsAlnumUD, 20},
	{"rk_live_", clsAlnumUD, 20}, {"rk_test_", clsAlnumUD, 20},
	{"eyJ", clsAlnumUD, 5},
}

func mayHaveToken(s string) bool {
	for _, a := range tokenAnchors {
		for off := 0; ; {
			j := strings.Index(s[off:], a.prefix)
			if j < 0 {
				break
			}
			off += j + len(a.prefix)
			k := 0
			for k < a.n && off+k < len(s) && a.cls[s[off+k]] {
				k++
			}
			if k == a.n {
				return true
			}
		}
	}
	return false
}

// binPemRe is a PEM private key with a base64 body and an END line; the bare
// header text that OpenSSH and TLS tools carry as a string does not match.
var binPemRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----[A-Za-z0-9+/=:,\s-]{16,}?-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----`)

// binaryPatterns counts the high-precision RedactPatterns kinds only.
func binaryPatterns(s string) map[string]int {
	var c map[string]int
	add := func(kind string) {
		if c == nil {
			c = map[string]int{}
		}
		c[kind]++
	}
	for range binPemRe.FindAllStringIndex(s, -1) {
		add("private_key")
	}
	for _, t := range tokenRe.FindAllString(s, -1) {
		// sk- also starts OpenSSH key type names (sk-ssh-ed25519-cert-v01@openssh.com)
		if realToken(t) && !strings.HasPrefix(t, "sk-") {
			add("token")
		}
	}
	return c
}
