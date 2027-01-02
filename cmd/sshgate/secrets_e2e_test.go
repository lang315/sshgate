package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
	"github.com/lang315/sshgate/internal/sshx/sshtest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// lockedBuf is a bytes.Buffer two goroutines may use.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// TestEndToEndRequestSecretsLeaksNothing runs the real bridge and the real
// hub as processes. Marker values typed at the UI door must reach the file and
// nothing else: not the audit file, either process's stderr, anything the hub
// sends the UI, or the MCP reply, whether the write works or fails.
func TestEndToEndRequestSecretsLeaksNothing(t *testing.T) {
	srv := sshtest.Start(t)
	root := t.TempDir()
	srv.ServeSFTP(root)
	env := filepath.Join(root, "home", ".env")
	if err := os.WriteFile(env, []byte("A=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := buildBinary(t)

	dir := t.TempDir()
	store := filepath.Join(dir, "servers.json")
	k, mk, err := config.NewKDF("pw")
	if err != nil {
		t.Fatal(err)
	}
	f := &config.File{Version: 1, KDF: &k, Servers: []config.Server{{Name: "box", Host: srv.Host, Port: srv.Port, User: "test", Auth: "password", AIVisible: true, HostKey: srv.Fingerprint()}}}
	if f.Servers[0].EncPassword, err = config.Encrypt(mk, "box/encPassword", config.AADFor(f, f.Servers[0], "encPassword"), "testpass"); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(store, f, mk); err != nil {
		t.Fatal(err)
	}
	smDir, err := os.MkdirTemp(shortTmp(), "sm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(smDir) })
	environ := append(os.Environ(), "SSHGATE_RUNTIME_DIR="+smDir, "HOME="+dir, "USERPROFILE="+dir)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var hubErr, bridgeErr, hubOut lockedBuf
	hubCmd := exec.CommandContext(ctx, bin, "hub", "--store="+store, "--authorizedKeys="+filepath.Join(dir, "authorized_keys"))
	hubCmd.Env, hubCmd.Stderr = environ, &hubErr
	hubIn, err := hubCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := hubCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := hubCmd.Start(); err != nil {
		t.Fatal(err)
	}
	stopHub := sync.OnceFunc(func() { hubIn.Close(); hubCmd.Wait() })
	defer stopHub()
	pending := make(chan string, 8)
	ui := rpc.NewClient(io.TeeReader(stdout, &hubOut), hubIn, func(m string, raw json.RawMessage) {
		if m == "pending" {
			var p struct {
				Request struct {
					ID string `json:"id"`
				} `json:"request"`
			}
			json.Unmarshal(raw, &p)
			pending <- p.Request.ID
		}
	})
	if err := ui.Call(ctx, "unlock", map[string]string{"password": "pw"}, nil); err != nil {
		t.Fatalf("unlock: %v\n%s", err, hubErr.String())
	}

	bridge := exec.Command(bin)
	bridge.Env, bridge.Stderr = environ, &bridgeErr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: bridge}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	var replies strings.Builder
	// run asks for two keys, first answers with a value the hub refuses, then
	// with two it takes, and returns the tool's answer.
	run := func(a, b, first, second string) *mcp.CallToolResult {
		t.Helper()
		type answer struct {
			res *mcp.CallToolResult
			err error
		}
		c := make(chan answer, 1)
		go func() {
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "request-secrets", Arguments: map[string]any{
				"server": "box", "path": "/home/.env", "keys": []string{a, b}, "description": "payment keys"}})
			c <- answer{res, err}
		}()
		var id string
		select {
		case id = <-pending:
		case got := <-c:
			t.Fatalf("answered with nobody deciding: %+v %v", got.res, got.err)
		case <-ctx.Done():
			t.Fatal("no pending request")
		}
		err := ui.Call(ctx, "decide", map[string]any{"id": id, "outcome": "allowed", "values": map[string]string{a: first, b: "marker-refused '"}}, nil)
		if err == nil {
			t.Fatal("a value holding a quote was taken")
		}
		if err := ui.Call(ctx, "decide", map[string]any{"id": id, "outcome": "allowed", "values": map[string]string{a: first, b: second}}, nil); err != nil {
			t.Fatal(err)
		}
		got := <-c
		if got.err != nil {
			t.Fatal(got.err)
		}
		raw, _ := json.Marshal(got.res)
		replies.Write(raw)
		return got.res
	}

	res := run("PAY_PUBLIC_KEY", "PAY_PRIVATE_KEY", "marker-one", "marker-two")
	if txt := res.Content[0].(*mcp.TextContent).Text; res.IsError || txt != "wrote 2 keys to /home/.env\nadded: PAY_PRIVATE_KEY, PAY_PUBLIC_KEY\n" {
		t.Fatalf("answer %q", txt)
	}
	const want = "A=1\nPAY_PRIVATE_KEY=marker-two\nPAY_PUBLIC_KEY=marker-one\n"
	if b, _ := os.ReadFile(env); string(b) != want {
		t.Fatalf("file %q", b)
	}

	// A replacement, with a value that is quoted, and a created file.
	res = run("PAY_PUBLIC_KEY", "PAY_NEW", "marker five", "marker-six")
	if txt := res.Content[0].(*mcp.TextContent).Text; res.IsError || txt != "wrote 2 keys to /home/.env\nadded: PAY_NEW\nreplaced: PAY_PUBLIC_KEY\n" {
		t.Fatalf("answer %q", txt)
	}
	const replaced = "A=1\nPAY_PRIVATE_KEY=marker-two\nPAY_PUBLIC_KEY='marker five'\nPAY_NEW=marker-six\n"
	if b, _ := os.ReadFile(env); string(b) != replaced {
		t.Fatalf("file %q", b)
	}
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	res = run("MADE_A", "MADE_B", "marker-seven", "marker-eight")
	if txt := res.Content[0].(*mcp.TextContent).Text; res.IsError || txt != "wrote 2 keys to /home/.env\nadded: MADE_A, MADE_B\ncreated the file (mode 0600)\n" {
		t.Fatalf("answer %q", txt)
	}
	const want2 = "MADE_A=marker-seven\nMADE_B=marker-eight\n"
	if b, _ := os.ReadFile(env); string(b) != want2 {
		t.Fatalf("created file %q", b)
	}

	// The failed run: the server quotes what it was sent in its error.
	quoted := make(chan bool, 1)
	srv.FailSFTPWrite(func(b []byte) error {
		quoted <- bytes.Contains(b, []byte("marker-three"))
		return fmt.Errorf("cannot write %s", b)
	})
	res = run("KEY_THREE", "KEY_FOUR", "marker-three", "marker-four")
	if !res.IsError {
		t.Fatalf("failed write reported as done: %+v", res)
	}
	if !<-quoted {
		t.Fatal("the failing write did not carry the values")
	}
	if b, _ := os.ReadFile(env); string(b) != want2 {
		t.Fatalf("file after the failed run %q", b)
	}

	audit := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "audit.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cs.Close()
	stopHub() // both processes are gone: every buffer below is complete
	// Each place was really looked at: it holds what it should.
	for name, p := range map[string]struct{ text, has string }{
		"audit":         {audit(), `"keys":["KEY_THREE","KEY_FOUR"]`},
		"hub stderr":    {hubErr.String(), `secrets on "box": the write failed`},
		"bridge stderr": {bridgeErr.String(), ""},
		"UI door":       {hubOut.String(), `"method":"decided"`},
		"MCP replies":   {replies.String(), "PAY_PUBLIC_KEY"},
	} {
		if !strings.Contains(p.text, p.has) {
			t.Errorf("%s lacks %q: %s", name, p.has, p.text)
		}
		if strings.Contains(p.text, "marker") {
			t.Errorf("%s holds a value: %s", name, p.text)
		}
	}
	if n := strings.Count(audit(), `"action":"secrets"`); n != 4 {
		t.Errorf("%d audit records, want 4", n)
	}
}
