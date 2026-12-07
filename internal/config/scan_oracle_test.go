package config

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"unicode"
)

// scanSecretsOracle is ScanSecrets as it was before the prefilter and the
// parallel windows, kept verbatim (window sizes made parameters) as the
// reference the new code must match on every input.
func scanSecretsOracle(r *Redactor, rd io.Reader, window, overlap int) (map[string]int, error) {
	buf := make([]byte, overlap+window)
	carry := 0
	for {
		n, err := io.ReadFull(rd, buf[carry:carry+window])
		if n > 0 {
			s, sec := r.RedactCount(string(buf[:carry+n]))
			var c map[string]int
			if bytes.IndexByte(buf[carry:carry+n], 0) >= 0 {
				c = binaryPatterns(s)
			} else {
				_, c = RedactPatterns(s)
			}
			if sec > 0 {
				if c == nil {
					c = map[string]int{}
				}
				c["secret"] += sec
			}
			if len(c) > 0 {
				return c, nil
			}
			end := carry + n
			carry = min(overlap, end)
			copy(buf, buf[end-carry:end])
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func checkSame(t *testing.T, r *Redactor, in string, window, overlap int, half bool) {
	t.Helper()
	rd := func() io.Reader {
		if half {
			return iotest.HalfReader(strings.NewReader(in))
		}
		return strings.NewReader(in)
	}
	want, werr := scanSecretsOracle(r, rd(), window, overlap)
	got, gerr := scanSecrets(r, rd(), window, overlap)
	if !maps.Equal(got, want) || (got == nil) != (want == nil) || (gerr == nil) != (werr == nil) {
		t.Fatalf("window=%d overlap=%d half=%v in=%q\n got %v %v\nwant %v %v", window, overlap, half, in, got, gerr, want, werr)
	}
}

const (
	pemFull   = "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAu1SU1LfVLPHCozMxH2Mo4lgOEePzNm0t\n-----END RSA PRIVATE KEY-----\n"
	ghTok     = "ghp_0123456789abcdefghij0123456789abcdef"
	vaultSec  = "s3cr3tVal"
	smallWin  = 64
	smallOver = 16
)

func TestScanSecretsMatchesOracle(t *testing.T) {
	cases := []string{
		"", "plain text\n", "password=hunter2x\n", "PassWord=hunter2x\n", "PASSWORD: hunter2x",
		"ſecret=hunter2x\n", "KEY=abcdef12\n", "api_Key=abcdef12\n", "paſſword=hunter2x\n",
		"ééü password=hunter2x ü\n", "日本語 token: abcdef123456 日本語\n",
		"Authorization: Bearer abcdefghijklmnop\n", "Cookie: sid=abcdef123456\n", "X-API-Key: abcdef123456\n",
		"Set-Cookie: a=b123456789\n", "https://user:pw12345@host/x\n", "see https://example.com/a and b@c\n",
		"://:@ ://x:y@", ghTok, "x " + ghTok + " y", "AKIAABCDEFGHIJKLMNOP", "task-force disk_usage sk-short",
		"sk-" + strings.Repeat("a1", 12), "eyJabcde.eyJabcde.abcdefghij1", "xoxb-1234567890-abc",
		pemFull, "-----BEGIN OPENSSH PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----\n",
		"\x00" + pemFull, "\x00" + ghTok, "\x00password=hunter2x\n", "\x00-----BEGIN OPENSSH PRIVATE KEY-----\x00",
		"\x00 " + vaultSec + " \x00", "a " + vaultSec + " b", "tok" + vaultSec + "en=abc12345\n",
		"\x00sk-ssh-ed25519-cert-v01@openssh.com\x00", "\xff\xfe password=abc12345\n",
	}
	if ins, _ := filepath.Glob(filepath.Join("testdata", "redact", "*.in")); len(ins) > 0 {
		for _, f := range ins {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			cases = append(cases, string(b), "\x00"+string(b))
		}
	}
	base := len(cases)
	// edges: a secret straddling the window edge and the overlap, text and binary
	for _, sec := range []string{pemFull, ghTok, "password=hunter2x\n", vaultSec, "Authorization: Bearer abcdefghijklmnop\n"} {
		for pad := smallWin - len(sec) - 3; pad <= smallWin+smallOver+3; pad++ {
			if pad < 0 {
				continue
			}
			p := strings.Repeat("x", pad)
			cases = append(cases, p+sec, "\x00"+p+sec, p+sec+strings.Repeat("y", 3*smallWin), p+"\x00"+sec,
				strings.Repeat("y", 2*smallWin)+p+sec)
		}
	}
	// a NUL only in a window's overlap does not make the next window binary
	cases = append(cases, "\x00"+strings.Repeat("x", smallWin-1)+"\npassword=hunter2x\n")
	step := 1 // under -race the edge cases past base sample every step-th; CI runs them all without it
	if raceOn {
		step = 6
	}
	for i, in := range cases {
		if i >= base && i%step != 0 {
			continue
		}
		for _, half := range []bool{false, true} {
			checkSame(t, NewRedactor(vaultSec), in, smallWin, smallOver, half)
			checkSame(t, NewRedactor(), in, smallWin, smallOver, half)
			if i < base { // production sizes allocate 1 MiB a run
				checkSame(t, NewRedactor(vaultSec), in, scanWindow, scanOverlap, half)
			}
		}
	}
}

// Every rune whose (?i) fold reaches an ASCII letter of the key words is
// handled by scanText's whole-window fallback (U+017F and U+212A only).
func TestScanFoldAnchors(t *testing.T) {
	letters := map[rune]bool{}
	for _, k := range kwAnchors {
		for _, c := range k {
			letters[c] = true
		}
	}
	for _, c := range "authorizesx-pi" { // headerRe names
		letters[c] = true
	}
	for r := rune(128); r <= unicode.MaxRune; r++ {
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < 128 && letters[unicode.ToLower(f)] && r != 0x17f && r != 0x212a {
				t.Fatalf("U+%04X folds to %q, not covered", r, f)
			}
		}
	}
}

func FuzzScanSecretsMatchesOracle(f *testing.F) {
	for _, s := range []string{"password=hunter2x\n", pemFull, ghTok, "\x00" + ghTok, "https://u:p@h/", "Cookie: a=b", "ſecret=abc12345", vaultSec} {
		f.Add(s, uint8(0))
		f.Add(strings.Repeat("x", 60)+s, uint8(1))
		f.Add("\x00"+strings.Repeat("x", 50)+s, uint8(0))
	}
	f.Fuzz(func(t *testing.T, in string, mode uint8) {
		window, overlap := smallWin, smallOver
		if mode&2 != 0 {
			window, overlap = 7, 3
		}
		r := NewRedactor()
		if mode&4 != 0 {
			r = NewRedactor(vaultSec, "key")
		}
		checkSame(t, r, in, window, overlap, mode&1 != 0)
	})
}
