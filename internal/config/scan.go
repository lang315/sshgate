package config

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"runtime"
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
	case mayHaveText(s):
		_, c = RedactPatterns(s)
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

// kwAnchors are the lower-case words of kvHead; headerRe's names all hold one
// of them ("authorization", "x-api-key") or "cookie".
var kwAnchors = []string{"pass", "pwd", "secret", "token", "key", "auth", "credential", "cookie"}

// mayHaveText is false only when no RedactPatterns rule can match s, so
// RedactPatterns would count nothing.
func mayHaveText(s string) bool {
	// (?i) also folds U+017F (long s) to s and U+212A (Kelvin) to k
	if strings.Contains(s, pemAnchor) || strings.Contains(s, "\u017f") || strings.Contains(s, "\u212a") || mayHaveToken(s) || mayHaveURL(s) {
		return true
	}
	low := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		low[i] = c
	}
	for _, k := range kwAnchors {
		if bytes.Contains(low, []byte(k)) {
			return true
		}
	}
	return false
}

// mayHaveURL: urlRe needs "://" then, after non-separators, a ':'.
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
			return true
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
