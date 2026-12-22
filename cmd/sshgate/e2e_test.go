package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/broker"
	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/hub"
	"github.com/lang315/sshgate/internal/sshx"
	"github.com/lang315/sshgate/internal/sshx/sshtest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// shortTmp is /tmp on Unix, where macOS caps a socket path at 104 bytes;
// Windows pipes have no such limit, and /tmp there is a path on the current drive.
func shortTmp() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return "/tmp"
}

func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sshgate")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// waitPending polls the broker for a pending request up to 10s instead of
// looping forever: a regression that never submits a request would otherwise
// hang this goroutine (and thus the test) indefinitely. On timeout it
// reports a failure and returns ok=false so the caller returns without
// deciding a nonexistent request.
func waitPending(t *testing.T, b *broker.Broker) (r broker.Request, ok bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p := b.Pending(); len(p) > 0 {
			return p[0], true
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("timed out waiting for a pending approval request")
	return broker.Request{}, false
}

// assertNoExec fails the test if a command reached the SSH server, proving a
// denied or hub-down call never dials out. Non-blocking: the paths it checks
// (broker denial, dial failure) return before any dial is attempted, so
// nothing further can arrive on Execs after the call already returned.
func assertNoExec(t *testing.T, srv *sshtest.Server) {
	t.Helper()
	select {
	case cmd := <-srv.Execs:
		t.Errorf("unexpected command reached the SSH server: %q", cmd)
	default:
	}
}

// TestEndToEndApprovalFlow proves the whole approval flow end to end: a real
// MCP client spawns the built sshgate binary in bridge mode, which forwards
// to an in-process hub over the MCP door socket, which runs the approved
// command over SSH against an in-process fake sshd (internal/sshx/sshtest),
// no Docker required.
func TestEndToEndApprovalFlow(t *testing.T) {
	srv := sshtest.Start(t)
	close(srv.Release) // no exec in this test needs to stay pending
	bin := buildBinary(t)

	// Vault with a password server: the host key must be pinned first, so
	// connect once directly (as the app would) to learn it.
	dir := t.TempDir()
	store := filepath.Join(dir, "servers.json")
	k, mk, err := config.NewKDF("pw")
	if err != nil {
		t.Fatal(err)
	}
	f := &config.File{Version: 1, KDF: &k, Servers: []config.Server{{Name: "box", Host: srv.Host, Port: srv.Port, User: "test", Auth: "password", AIVisible: true}}}
	enc, err := config.Encrypt(mk, "box/encPassword", config.AADFor(f, f.Servers[0], "encPassword"), "testpass")
	if err != nil {
		t.Fatal(err)
	}
	f.Servers[0].EncPassword = enc
	if err := config.Save(store, f, mk); err != nil {
		t.Fatal(err)
	}
	m := sshx.NewManager(sshx.DialConfig{Host: srv.Host, Port: srv.Port, User: "test", Password: "testpass", Auth: "password", TimeoutMs: 30000,
		OnLearnHostKey: func(fp string) { _ = config.RecordHostKey(store, "box", srv.Host, srv.Port, fp, "", mk) }})
	if _, err := m.Exec(context.Background(), "true"); err != nil {
		t.Fatal(err)
	}
	m.Close()
	select {
	case cmd := <-srv.Execs:
		if cmd != "true" {
			t.Fatalf("unexpected host-key-learning exec: %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe host-key-learning exec on Execs")
	}

	// Isolate the hub's MCP door socket path to a fresh, short directory so
	// this test never touches the real per-user hub socket. The bridge
	// subprocess below inherits this process's environment, so it dials the
	// same socket.
	smDir, err := os.MkdirTemp(shortTmp(), "sm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(smDir) })
	t.Setenv("SSHGATE_RUNTIME_DIR", smDir)

	auditPath := filepath.Join(dir, "audit.jsonl")
	audit, err := broker.OpenAudit(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() }) // before TempDir's cleanup: Windows cannot delete an open file
	h, err := hub.New(hub.Options{StorePath: store, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Unlock("pw"); err != nil {
		t.Fatal(err)
	}
	ln, err := hub.ListenMCPDoor()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Bounded, not context.WithCancel: if a regression ever stops a request
	// from reaching the broker, waitPending's decider bails at 10s but a
	// plain WithCancel ctx would leave CallTool blocked on broker.Submit
	// forever. WithTimeout bounds every call below that uses ctx.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go hub.ServeMCPDoor(ctx, ln, h)

	client := mcp.NewClient(&mcp.Implementation{Name: "claude-code-test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: exec.Command(bin)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. list-servers shows the visible server.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list-servers"})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "box") {
		t.Fatalf("list: %v %+v", err, res)
	}

	// 2. exec is approved -> output returned, redacted.
	go func() {
		b := h.Broker()
		r, ok := waitPending(t, b)
		if !ok {
			return
		}
		if r.Client != "claude-code-test" {
			t.Errorf("client name not forwarded: %q", r.Client)
		}
		b.Decide(r.ID, broker.Decision{Outcome: broker.Allowed})
	}()
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box", "command": "echo hello; echo testpass"}})
	if err != nil || res.IsError {
		t.Fatalf("exec: %v %+v", err, res)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, "hello") || !strings.Contains(txt, "***") || strings.Contains(txt, "testpass") || !strings.Contains(txt, "exit code: 0") {
		t.Fatalf("output wrong or leaked secret: %q", txt)
	}
	select {
	case cmd := <-srv.Execs:
		if cmd != "echo hello; echo testpass" {
			t.Fatalf("unexpected command executed: %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("approved command never reached the SSH server")
	}

	auditBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("audit file missing: %v", err)
	}
	if strings.Contains(string(auditBytes), "testpass") {
		t.Fatalf("audit log leaked secret: %s", auditBytes)
	}

	// 3. denied -> reason returned.
	go func() {
		b := h.Broker()
		r, ok := waitPending(t, b)
		if !ok {
			return
		}
		b.Decide(r.ID, broker.Decision{Outcome: broker.Denied, Reason: "not today"})
	}()
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box", "command": "rm -rf /"}})
	if err != nil {
		t.Fatalf("deny call: %v", err)
	}
	if !res.IsError || res.Content[0].(*mcp.TextContent).Text != "Denied by user: not today" {
		t.Fatalf("deny: %+v", res)
	}
	assertNoExec(t, srv) // denial returns before any dial; nothing should ever reach the SSH server

	// 4. hub down -> the fixed message.
	cancel()
	ln.Close()
	cs2, err := client.Connect(context.Background(), &mcp.CommandTransport{Command: exec.Command(bin)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs2.Close()
	res, err = cs2.CallTool(context.Background(), &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box", "command": "ls"}})
	if err != nil {
		t.Fatalf("hub down call: %v", err)
	}
	if !res.IsError || res.Content[0].(*mcp.TextContent).Text != "Open the app to approve commands" {
		t.Fatalf("hub down: %+v", res)
	}
	assertNoExec(t, srv) // hub is down; nothing should ever reach the SSH server
}

// TestEndToEndAutoAllow proves a plain exec on a granted host runs end to end
// without any human decision: same bridge -> hub -> in-process sshd path as
// TestEndToEndApprovalFlow, but no goroutine ever calls broker.Decide.
func TestEndToEndAutoAllow(t *testing.T) {
	srv := sshtest.Start(t)
	close(srv.Release)
	sftpRoot := t.TempDir()
	srv.ServeSFTP(sftpRoot)
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(proj, "back"), 0o755); err != nil {
		t.Fatal(err)
	}
	bytes256 := make([]byte, 256)
	for i := range bytes256 {
		bytes256[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(proj, "dist", "app.bin"), bytes256, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := buildBinary(t)

	dir := t.TempDir()
	store := filepath.Join(dir, "servers.json")
	k, mk, err := config.NewKDF("pw")
	if err != nil {
		t.Fatal(err)
	}
	f := &config.File{Version: 1, KDF: &k, Servers: []config.Server{{Name: "box", Host: srv.Host, Port: srv.Port, User: "test", Auth: "password", AIVisible: true}}}
	enc, err := config.Encrypt(mk, "box/encPassword", config.AADFor(f, f.Servers[0], "encPassword"), "testpass")
	if err != nil {
		t.Fatal(err)
	}
	f.Servers[0].EncPassword = enc
	if err := config.Save(store, f, mk); err != nil {
		t.Fatal(err)
	}
	m := sshx.NewManager(sshx.DialConfig{Host: srv.Host, Port: srv.Port, User: "test", Password: "testpass", Auth: "password", TimeoutMs: 30000,
		OnLearnHostKey: func(fp string) { _ = config.RecordHostKey(store, "box", srv.Host, srv.Port, fp, "", mk) }})
	if _, err := m.Exec(context.Background(), "true"); err != nil {
		t.Fatal(err)
	}
	m.Close()
	select {
	case cmd := <-srv.Execs:
		if cmd != "true" {
			t.Fatalf("unexpected host-key-learning exec: %q", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe host-key-learning exec on Execs")
	}

	smDir, err := os.MkdirTemp(shortTmp(), "sm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(smDir) })
	t.Setenv("SSHGATE_RUNTIME_DIR", smDir)

	auditPath := filepath.Join(dir, "audit.jsonl")
	audit, err := broker.OpenAudit(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { audit.Close() }) // before TempDir's cleanup: Windows cannot delete an open file
	h, err := hub.New(hub.Options{StorePath: store, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Unlock("pw"); err != nil {
		t.Fatal(err)
	}
	if err := h.SetAutoAllow("box", "15m"); err != nil {
		t.Fatal(err)
	}
	ln, err := hub.ListenMCPDoor()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// A short bound: if auto-allow regressed to needing approval, nothing
	// here ever decides, so the call would otherwise hang until this
	// deadline instead of the whole test hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go hub.ServeMCPDoor(ctx, ln, h)

	client := mcp.NewClient(&mcp.Implementation{Name: "claude-code-test", Version: "0"}, nil)
	bridge := exec.Command(bin)
	bridge.Dir = proj
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: bridge}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box", "command": "echo hi"}})
	if err != nil || res.IsError {
		t.Fatalf("exec: %v %+v", err, res)
	}
	txt := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, "hi") || !strings.Contains(txt, "exit code: 0") {
		t.Fatalf("output wrong: %q", txt)
	}
	if n := len(h.Broker().Pending()); n != 0 {
		t.Fatalf("request reached the broker: %d pending", n)
	}

	// Pattern redaction end to end (bridge → MCP door → hub → sshtest):
	// sshtest echoes the command, so the output is one line holding a PEM
	// block, a password= pair and a bearer header. The audit's command
	// field keeps them (it is vault-redacted only), so it is not checked.
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box",
		"command": "echo -----BEGIN RSA PRIVATE KEY----- MIIEowIBAAKCAQEAu1SU1LfV -----END RSA PRIVATE KEY-----; echo password=hunter2x; echo Authorization: Bearer abc123def"}})
	if err != nil || res.IsError {
		t.Fatalf("exec: %v %+v", err, res)
	}
	txt = res.Content[0].(*mcp.TextContent).Text
	for _, s := range []string{"MIIEowIBAAKCAQEAu1SU1LfV", "hunter2x", "abc123def"} {
		if strings.Contains(txt, s) {
			t.Fatalf("%q reached the AI: %q", s, txt)
		}
	}
	if !strings.HasSuffix(txt, "note: sshgate redacted 3 values (private_key ×1, password ×1, auth_header ×1); the values are withheld from AI clients\n") {
		t.Fatalf("note missing: %q", txt)
	}

	// stdin end to end: the in-process sshd echoes it back for "stdin-echo".
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "box", "command": "stdin-echo", "stdin": "line1\nline2\n"}})
	if err != nil || res.IsError {
		t.Fatalf("stdin exec: %v %+v", err, res)
	}
	if txt = res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "stdout:\nline1\nline2\n") {
		t.Fatalf("stdin output: %q", txt)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["command"] != "stdin-echo" || rec["stdin"] != "line1\nline2\n" || rec["approval"] != "auto" {
		t.Fatalf("audit: %v", rec)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "upload", Arguments: map[string]any{"server": "box", "local": []any{"dist"}, "remote": "/home"}})
	if err != nil || res.IsError {
		t.Fatalf("upload: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(txt, "uploaded 1 file, 256 bytes\n") {
		t.Fatalf("upload: %q", txt)
	}
	os.WriteFile(filepath.Join(sftpRoot, "home", "dist", ".env"), []byte("password=hunter2x\n"), 0o600)
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "download", Arguments: map[string]any{"server": "box", "remote": []any{"/home/dist"}, "local": "back"}})
	if err != nil || res.IsError {
		t.Fatalf("download: %v %+v", err, res)
	}
	txt = res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(txt, "refused 1 file") || strings.Contains(txt, "hunter2x") {
		t.Fatalf("download: %q", txt)
	}
	if b, _ := os.ReadFile(filepath.Join(proj, "back", "dist", "app.bin")); len(b) != 256 {
		t.Fatalf("round trip: %d bytes", len(b))
	}
	if _, err := os.Stat(filepath.Join(proj, "back", "dist", ".env")); !os.IsNotExist(err) {
		t.Fatal(".env downloaded")
	}

	// git-push end to end: the bundle lands over SFTP, and sshtest echoes the
	// one git command the exec card carried.
	if _, err := exec.LookPath("git"); err != nil {
		t.Log("git not installed; git-push part skipped")
		return
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = proj
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("add", "dist")
	git("commit", "-qm", "one")
	head := git("rev-parse", "main")
	push := func(args map[string]any, wantCmd, bundle string) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "git-push", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("git-push: %v %+v", err, res)
		}
		if txt := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, "stdout:\n"+wantCmd) {
			t.Fatalf("git-push answer: %q", txt)
		}
		b, err := os.ReadFile(filepath.Join(sftpRoot, bundle))
		if err != nil || !strings.HasPrefix(string(b), "# v2 git bundle\n") || !strings.Contains(string(b), "\n"+head+" refs/heads/main\n") {
			t.Fatalf("bundle %s: %v %q", bundle, err, b[:min(len(b), 120)])
		}
	}
	push(map[string]any{"server": "box", "remote": "/home/app", "create": true},
		`git clone -q -c core.autocrlf=false -b main "/home/.app.sshgate.bundle" "/home/app"`, "home/.app.sshgate.bundle")
	if err := os.MkdirAll(filepath.Join(sftpRoot, "home", "app", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	push(map[string]any{"server": "box", "remote": "/home/app"},
		`git -C "/home/app" pull -q --ff-only --no-recurse-submodules "/home/app/.git/sshgate.bundle" main`, "home/app/.git/sshgate.bundle")
	raw, err = os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(string(raw)), "\n")
	var fileRec, execRec map[string]any
	json.Unmarshal([]byte(lines[len(lines)-2]), &fileRec)
	json.Unmarshal([]byte(lines[len(lines)-1]), &execRec)
	if fileRec["kind"] != "file" || fileRec["approval"] != "auto" || execRec["approval"] != "auto" ||
		!strings.HasPrefix(execRec["command"].(string), `git -C "/home/app" pull`) {
		t.Fatalf("audit: %v / %v", fileRec, execRec)
	}
	// run-ci end to end through a real hub: one upload, then the checkout and
	// the CI command as two execs, all under the grant.
	if err := os.WriteFile(filepath.Join(proj, ".sshgate-ci.json"), []byte(`{"box": {"dir": "/home/ci", "command": "go vet ./...", "timeoutSec": 3000}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "run-ci", Arguments: map[string]any{"server": "box"}})
	if err != nil || res.IsError {
		t.Fatalf("run-ci: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(txt, "CI passed on box: main "+head[:7]) || !strings.Contains(txt, `stdout:`+"\n"+`git -C "/home/ci" -c "alias.sshgate-ci=!go vet ./..." sshgate-ci`) {
		t.Fatalf("run-ci answer: %q", txt)
	}
	if _, err := os.Stat(filepath.Join(sftpRoot, "home", ".ci.sshgate-ci.bundle")); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(string(raw)), "\n")
	for i, want := range []string{"run-ci 1/3: ", "run-ci 2/3: ", "run-ci 3/3: "} {
		var rec map[string]any
		json.Unmarshal([]byte(lines[len(lines)-3+i]), &rec)
		if rec["description"] != want || rec["approval"] != "auto" || (i == 2 && rec["timeoutSec"] != float64(3000)) {
			t.Fatalf("audit %d: %v", i, rec)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(proj, ".git", "sshgate-*")); len(left) != 0 {
		t.Fatalf("temp folders left: %v", left)
	}
}
