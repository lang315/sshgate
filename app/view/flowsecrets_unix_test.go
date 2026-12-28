//go:build unix

package view

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/lang315/sshgate/app/internal/hubtest"
)

// The agent asks through the real bridge, the person types into the card, and
// the values are in the file on the server.
func TestFlowRequestSecrets(t *testing.T) {
	f := flowWith(t, hubtest.Options{SFTP: true})
	env := filepath.Join(f.sftp, "home", "shop.env")
	if err := os.WriteFile(env, []byte("PORT=80\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.unlock()
	f.tt.SetSize(1100, 900)
	ch := f.tool("request-secrets", map[string]any{"server": "box", "path": "/home/shop.env",
		"keys": []string{"PAY_PUBLIC_KEY", "PAY_PRIVATE_KEY"}, "description": "payment keys"})
	f.until(func() bool { return f.tt.HasText("SECRETS") && len(f.a.Items()) == 1 }, "the secrets card")
	typeInto(t, f.tt, "PAY_PUBLIC_KEY for box", "has space")
	typeInto(t, f.tt, "PAY_PRIVATE_KEY for box", " marker-private ")
	f.pass()
	f.click("Write")
	// The hub refuses the value: the card says why and keeps what was typed.
	f.until(func() bool {
		return strings.Contains(strings.Join(f.tt.Texts(), "\n"), "needs quoting")
	}, "the refusal")
	if len(f.a.Items()) != 1 || len(held(f.a)) != 2 {
		t.Fatalf("items %d, held %q", len(f.a.Items()), held(f.a))
	}
	f.click("PAY_PUBLIC_KEY for box")
	f.tt.Key(ui.Cmd, ui.KeyA)
	f.tt.Type("marker-public")
	f.tt.Frame()
	f.pass() // the error changed the card's height
	f.click("Write")
	if r := f.result(ch); r.Err != nil || r.ExitCode != 0 || !strings.Contains(r.Stdout, "PAY_PUBLIC_KEY") || strings.Contains(r.Stdout, "marker-") {
		t.Fatalf("%+v", r)
	}
	b, err := os.ReadFile(env)
	if err != nil || string(b) != "PORT=80\nPAY_PRIVATE_KEY=marker-private\nPAY_PUBLIC_KEY=marker-public\n" {
		t.Fatalf("%q %v", b, err)
	}
	f.until(func() bool { return len(f.a.Items()) == 0 }, "the card to go")
	if got := held(f.a); len(got) != 0 {
		t.Fatalf("still held %q", got)
	}

	f.click("Audit")
	const row = "wrote PAY_PUBLIC_KEY, PAY_PRIVATE_KEY to /home/shop.env"
	f.until(func() bool { return f.auditRows(row) == 1 }, "the audit row")
	if !f.tt.HasText(row) || !f.tt.HasText("box") {
		t.Fatal(f.tt.Texts())
	}
}
