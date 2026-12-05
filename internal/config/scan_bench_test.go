package config

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// realisticLines mix app logs, ssh logs, JSON and .env-style config, source
// code and prose; the key words appear in about a fifth of the lines, none a
// secret.
var realisticLines = []func(i int) string{
	func(i int) string {
		return fmt.Sprintf("2026-12-04T12:%02d:%02dZ INFO request handled path=/api/v1/items/%d status=200 bytes=%d\n", i/60%60, i%60, i, i*7)
	},
	func(i int) string {
		return fmt.Sprintf("2026-12-04T12:%02d:%02dZ DEBUG upstream http://10.0.%d.%d:8080/health ok in %dms\n", i/60%60, i%60, i%250, i%200, i%90)
	},
	func(i int) string {
		return fmt.Sprintf("Dec  4 12:00:%02d host sshd[%d]: Failed password for invalid user admin from 10.1.2.%d port 4%d ssh2\n", i%60, i, i%250, i%9999)
	},
	func(i int) string {
		return fmt.Sprintf("{\"level\":\"info\",\"msg\":\"cache hit\",\"keyId\":\"k-%d\",\"auth\":true,\"ts\":%d}\n", i, i*13)
	},
	func(i int) string {
		return fmt.Sprintf("DB_HOST=db%d.internal\nDB_PASSWORD=${DB_PASSWORD}\nTOKEN_TTL=300\n", i%10)
	},
	func(i int) string {
		return fmt.Sprintf("func (c *Client) refreshToken(ctx context.Context, key string) error { // line %d\n", i)
	},
	func(i int) string {
		return "The quick brown fox jumps over the lazy dog while the server keeps a primary key and the user passed the check.\n"
	},
	func(i int) string {
		return fmt.Sprintf("\tif err := validate(req); err != nil { return fmt.Errorf(\"bad request %d: %%w\", err) }\n", i)
	},
	func(i int) string {
		return fmt.Sprintf("2026-12-04T12:00:%02dZ WARN slow query table=orders rows=%d took=%dms\n", i%60, i*3, i%5000)
	},
	func(i int) string {
		return fmt.Sprintf("<div class=\"row\"><span>item %d</span><a href=\"/items/%d\">view</a></div>\n", i, i)
	},
}

// BenchmarkScanSecrets: 64 MiB with no secret. "text" has none of the key
// words; "keywords" holds them in lines that are not secrets, so the prefilter
// cannot skip a window; "realistic" is mixed logs, config and code; "binary" is random bytes.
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
		{"realistic", gen(func(i int) string {
			return realisticLines[i%len(realisticLines)](i)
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
