package config

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// BenchmarkScanSecrets: 64 MiB with no secret. "text" has none of the key
// words; "keywords" holds them in lines that are not secrets, so the prefilter
// cannot skip a window; "binary" is random bytes.
func BenchmarkScanSecrets(b *testing.B) {
	const size = 64 << 20
	gen := func(line func(i int) string) []byte {
		var sb strings.Builder
		for i := 0; sb.Len() < size; i++ {
			sb.WriteString(line(i))
		}
		return []byte(sb.String()[:size])
	}
	bin := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(bin)
	cases := []struct {
		name string
		data []byte
	}{
		{"text", gen(func(i int) string {
			return fmt.Sprintf("2026-12-04T12:%02d:%02dZ INFO request handled path=/api/v1/items/%d status=200 bytes=%d dur=12ms\n", i/60%60, i%60, i, i*7)
		})},
		{"keywords", gen(func(i int) string {
			return fmt.Sprintf("2026-12-04T12:%02d:%02dZ INFO auth_method=oidc token_ttl=300 cache_key_len=%d user passed check %d\n", i/60%60, i%60, i, i*7)
		})},
		{"binary", bin},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(size)
			for i := 0; i < b.N; i++ {
				got, err := ScanSecrets(NewRedactor("hunter2-vault-secret"), bytes.NewReader(c.data))
				if err != nil || got != nil {
					b.Fatalf("got %v %v", got, err)
				}
			}
		})
	}
}
