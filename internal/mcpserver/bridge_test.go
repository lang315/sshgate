package mcpserver

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
	"github.com/lang315/sshgate/internal/sshx"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeHub serves a minimal MCP-door method table for the bridge, faithful to
// the real door: listServers/exec/sudoExec are request-only.
func fakeHub(t *testing.T, execResp map[string]any, execErr string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		s := rpc.NewServer()
		s.HandleRequest("listServers", func(context.Context, json.RawMessage) (any, error) {
			return []map[string]any{{"name": "vis", "host": "10.0.0.12", "locked": false}, {"name": "db", "host": "db.example", "locked": true}}, nil
		})
		execHandler := func(_ context.Context, raw json.RawMessage) (any, error) {
			if execErr != "" {
				return nil, &rpc.Error{Code: -32000, Message: execErr}
			}
			return execResp, nil
		}
		s.HandleRequest("exec", execHandler)
		s.HandleRequest("sudoExec", execHandler)
		go s.Serve(context.Background(), server, server)
		return client, nil
	}
}

func callTool(t *testing.T, srv *mcp.Server, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	go srv.Run(context.Background(), st)
	cl := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := cl.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func text(r *mcp.CallToolResult) string { return r.Content[0].(*mcp.TextContent).Text }

func TestBridgeExecSuccess(t *testing.T) {
	srv := BuildBridgeServer(fakeHub(t, map[string]any{"exitCode": 0, "stdout": "hi\n", "stderr": ""}, ""))
	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "echo hi"})
	if res.IsError || !strings.Contains(text(res), "exit code: 0") || !strings.Contains(text(res), "hi") {
		t.Fatalf("got %+v", text(res))
	}
}

func TestBridgeHubErrorVerbatim(t *testing.T) {
	srv := BuildBridgeServer(fakeHub(t, nil, "Denied by user: nope"))
	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "ls"})
	if !res.IsError || text(res) != "Denied by user: nope" {
		t.Fatalf("got %v %q", res.IsError, text(res))
	}
}

func TestBridgeHubDownMessage(t *testing.T) {
	srv := BuildBridgeServer(func(context.Context) (net.Conn, error) { return nil, net.ErrClosed })
	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "ls"})
	if !res.IsError || text(res) != "Open the app to approve commands" {
		t.Fatalf("got %q", text(res))
	}
	res = callTool(t, srv, "list-servers", nil)
	if !res.IsError || text(res) != "Open the app to approve commands" {
		t.Fatalf("got %q", text(res))
	}
}

func TestBridgeListServers(t *testing.T) {
	srv := BuildBridgeServer(fakeHub(t, nil, ""))
	res := callTool(t, srv, "list-servers", nil)
	want := "- vis (10.0.0.12)\n- db (db.example) [locked: unlock the app]\n"
	if res.IsError || text(res) != want {
		t.Fatalf("got %q", text(res))
	}
}

// TestBridgeExecCancelForwardsToHub verifies that when the MCP client
// cancels an in-flight exec call, the bridge sends the hub a cancel for the
// exact requestId it used for that exec, on the same connection.
func TestBridgeExecCancelForwardsToHub(t *testing.T) {
	started := make(chan string, 1)
	cancelled := make(chan string, 1)

	dial := func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		s := rpc.NewServer()
		var mu sync.Mutex
		inflight := map[string]context.CancelFunc{}
		s.HandleRequest("exec", func(ctx context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				RequestID string `json:"requestId"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
			}
			reqCtx, cancel := context.WithCancel(ctx)
			mu.Lock()
			inflight[p.RequestID] = cancel
			mu.Unlock()
			started <- p.RequestID
			<-reqCtx.Done()
			return nil, context.Canceled
		})
		s.Handle("cancel", func(_ context.Context, raw json.RawMessage) (any, error) {
			var p struct {
				RequestID string `json:"requestId"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, &rpc.Error{Code: -32602, Message: "invalid params"}
			}
			mu.Lock()
			if c, ok := inflight[p.RequestID]; ok {
				c()
			}
			mu.Unlock()
			cancelled <- p.RequestID
			return map[string]bool{"ok": true}, nil
		})
		go s.Serve(context.Background(), server, server)
		return client, nil
	}

	srv := BuildBridgeServer(dial)
	ct, st := mcp.NewInMemoryTransports()
	go srv.Run(context.Background(), st)
	cl := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := cl.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go cs.CallTool(ctx, &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"server": "vis", "command": "sleep 5"}})

	var reqID string
	select {
	case reqID = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("hub never saw exec")
	}

	cancel()

	select {
	case got := <-cancelled:
		if got != reqID {
			t.Fatalf("cancel requestId = %q, want %q", got, reqID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hub never saw cancel")
	}
}

// crashingHub dials fine but the hub reads the request and then hangs up
// without answering, simulating the app closing or crashing mid-request.
func crashingHub() func(context.Context) (net.Conn, error) {
	return func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			buf := make([]byte, 4096)
			server.Read(buf) // consume the request, then hang up unanswered
			server.Close()
		}()
		return client, nil
	}
}

// TestBridgeHubCrashMidCall covers fix-round-1 R34: a transport failure
// (dropped connection, not a hub-issued error) must never leak its raw text
// ("io: read/write on closed pipe" etc.) to the AI.
func TestBridgeHubCrashMidCall(t *testing.T) {
	srv := BuildBridgeServer(crashingHub())

	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "ls"})
	if !res.IsError || text(res) != "App closed or crashed" {
		t.Fatalf("exec: got %v %q", res.IsError, text(res))
	}

	res = callTool(t, srv, "list-servers", nil)
	if !res.IsError || text(res) != "App closed or crashed" {
		t.Fatalf("list-servers: got %v %q", res.IsError, text(res))
	}
}

// TestBridgeExecNoDoubleCap covers fix-round-1 R33: the hub already
// redacts and caps each stream, so the bridge must lay the text out as-is.
// Re-capping an already-capped, already-larger-than-DefaultOutputCap stream
// would slice through its "[truncated N bytes]" marker.
func TestBridgeExecNoDoubleCap(t *testing.T) {
	marker := "[truncated 434464 bytes]"
	head := strings.Repeat("a", config.DefaultOutputCap)
	tail := strings.Repeat("b", config.DefaultOutputCap)
	stdout := head + "\n… " + marker + " …\n" + tail // already > DefaultOutputCap

	srv := BuildBridgeServer(fakeHub(t, map[string]any{"exitCode": 0, "stdout": stdout, "stderr": ""}, ""))
	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "cat big"})
	if res.IsError {
		t.Fatalf("unexpected error: %q", text(res))
	}
	if !strings.Contains(text(res), marker) {
		t.Fatalf("marker not found verbatim: %q", text(res))
	}
	if !strings.Contains(text(res), stdout) {
		t.Fatalf("hub output was re-capped by the bridge: got %d bytes, want the full %d-byte stdout verbatim", len(text(res)), len(stdout))
	}
}

// The hub already masked and counted; the bridge only lays the counts out
// as the final note line, and adds none when the hub sent none.
func TestBridgeExecRedactedNote(t *testing.T) {
	srv := BuildBridgeServer(fakeHub(t, map[string]any{"exitCode": 0, "stdout": "DB_PASSWORD=[REDACTED:password]\n", "stderr": "",
		"redacted": map[string]int{"password": 1, "private_key": 2}}, ""))
	res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "cat .env"})
	want := "exit code: 0\nstdout:\nDB_PASSWORD=[REDACTED:password]\nnote: sshgate redacted 3 values (private_key ×2, password ×1); the values are withheld from AI clients\n"
	if res.IsError || text(res) != want {
		t.Fatalf("got %q", text(res))
	}
	srv = BuildBridgeServer(fakeHub(t, map[string]any{"exitCode": 0, "stdout": "hi\n", "stderr": ""}, ""))
	if res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "echo hi"}); strings.Contains(text(res), "note:") {
		t.Fatalf("note without redacted: %q", text(res))
	}
}

// doorRecorder serves the given MCP-door methods and reports each call's
// method and params.
func doorRecorder(methods ...string) (func(context.Context) (net.Conn, error), chan [2]any) {
	got := make(chan [2]any, 4)
	return func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		s := rpc.NewServer()
		for _, m := range methods {
			s.HandleRequest(m, func(_ context.Context, raw json.RawMessage) (any, error) {
				var p map[string]any
				json.Unmarshal(raw, &p)
				got <- [2]any{m, p}
				return map[string]any{"exitCode": 0, "stdout": "", "stderr": ""}, nil
			})
		}
		go s.Serve(context.Background(), server, server)
		return client, nil
	}, got
}

// Stdin goes on execStdin, so an older hub that would drop the unknown
// field refuses the call instead; plain exec sends no stdin key.
func TestBridgeExecForwardsStdin(t *testing.T) {
	dial, got := doorRecorder("exec", "execStdin")
	srv := BuildBridgeServer(dial)
	if res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "cat > f", "stdin": "a\nb\n"}); res.IsError {
		t.Fatalf("got %q", text(res))
	}
	if c := <-got; c[0] != "execStdin" || c[1].(map[string]any)["stdin"] != "a\nb\n" || c[1].(map[string]any)["command"] != "cat > f" {
		t.Fatalf("door call %v", c)
	}
	if res := callTool(t, srv, "exec", map[string]any{"server": "vis", "command": "ls"}); res.IsError {
		t.Fatalf("got %q", text(res))
	}
	if c := <-got; c[0] != "exec" {
		t.Fatalf("door call %v", c)
	} else if _, has := c[1].(map[string]any)["stdin"]; has {
		t.Fatalf("plain exec sent stdin: %v", c)
	}
}

// A running hub older than this bridge has no execStdin: the AI is told to
// restart the app, and nothing ran.
func TestBridgeStdinOnOlderHub(t *testing.T) {
	dial, got := doorRecorder("exec")
	res := callTool(t, BuildBridgeServer(dial), "exec", map[string]any{"server": "vis", "command": "cat > f", "stdin": "x"})
	if !res.IsError || text(res) != hubNoStdinMsg {
		t.Fatalf("got %v %q", res.IsError, text(res))
	}
	if len(got) != 0 {
		t.Fatal("the older hub's exec was called")
	}
}

// inputSchemas maps each tool name to its input schema as JSON.
func inputSchemas(t *testing.T, srv *mcp.Server) map[string]string {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	go srv.Run(context.Background(), st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	lt, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, tool := range lt.Tools {
		b, _ := json.Marshal(tool.InputSchema)
		out[tool.Name] = string(b)
	}
	return out
}

func TestBridgeStdinOnlyOnExec(t *testing.T) {
	s := inputSchemas(t, BuildBridgeServer(fakeHub(t, nil, "")))
	if !strings.Contains(s["exec"], `"stdin"`) || strings.Contains(s["sudo-exec"], `"stdin"`) {
		t.Fatalf("exec: %s\nsudo-exec: %s", s["exec"], s["sudo-exec"])
	}
}

func TestBridgeUploadSendsRootAndPaths(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	dial, got := doorRecorder("upload")
	res := callTool(t, BuildBridgeServer(dial), "upload", map[string]any{"server": "vis", "local": []any{"dist"}, "remote": "/srv/app", "overwrite": true})
	if res.IsError {
		t.Fatal(text(res))
	}
	c := <-got
	p := c[1].(map[string]any)
	wd, _ := os.Getwd()
	if c[0] != "upload" || p["root"] != wd || p["remote"].([]any)[0] != "/srv/app" || p["local"].([]any)[0] != "dist" || p["overwrite"] != true {
		t.Fatalf("door call %v", c)
	}
}

func TestBridgeDownloadSendsRootAndPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	dial, got := doorRecorder("download")
	res := callTool(t, BuildBridgeServer(dial), "download", map[string]any{"server": "vis", "remote": []any{"/etc/x"}, "local": "."})
	if res.IsError {
		t.Fatal(text(res))
	}
	p := (<-got)[1].(map[string]any)
	if p["remote"].([]any)[0] != "/etc/x" || p["local"].([]any)[0] != "." {
		t.Fatalf("params %v", p)
	}
}

func TestBridgeTransferOnOlderHub(t *testing.T) {
	dial, _ := doorRecorder("exec")
	res := callTool(t, BuildBridgeServer(dial), "upload", map[string]any{"server": "vis", "local": []any{"a"}, "remote": "/r"})
	if !res.IsError || !strings.Contains(text(res), "does not support file transfer") {
		t.Fatalf("got %v %q", res.IsError, text(res))
	}
}

func TestLayoutTransfer(t *testing.T) {
	got := layoutTransfer("download", transferOut{Files: 2, Bytes: 10, Skipped: 1, SkippedNames: []string{"a"},
		RefusedCount: 1, Refused: []transferRefusal{{Path: "app/.env", Kinds: map[string]int{"password": 1}}}, ErrorCount: 1, Errors: []string{"x: permission denied"}})
	want := "downloaded 2 files, 10 bytes\n" +
		"skipped 1 existing file (not overwritten): a\n" +
		"refused 1 file holding a recognised secret (not saved):\n  app/.env (password ×1)\n" +
		"1 error:\n  x: permission denied\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if layoutTransfer("upload", transferOut{}) != "uploaded 0 files, 0 bytes\n" {
		t.Fatal("zero value")
	}
}

func TestTransferToolsOnlyOnBridge(t *testing.T) {
	if s := inputSchemas(t, BuildBridgeServer(nil)); s["upload"] == "" || s["download"] == "" || s["git-push"] == "" || s["run-ci"] == "" {
		t.Fatal("bridge lacks transfer tools")
	}
	d := &Deps{CLI: &config.CLIConfig{Host: "h", User: "u", HasHost: true, TimeoutMs: 60000, MaxChars: 1000}}
	s := inputSchemas(t, BuildServer(d, sshx.NewRegistry(), false, 1000))
	if s["upload"] != "" || s["download"] != "" || s["git-push"] != "" || s["run-ci"] != "" {
		t.Fatal("--host mode has transfer tools")
	}
}

func toolDescriptions(t *testing.T, srv *mcp.Server) map[string]string {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	go srv.Run(context.Background(), st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	lt, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, tool := range lt.Tools {
		out[tool.Name] = tool.Description
	}
	return out
}

// The bridge's text must not teach POSIX-only shell on a Windows server.
func TestBridgeDescriptionsWindows(t *testing.T) {
	d := toolDescriptions(t, BuildBridgeServer(nil))
	for _, s := range []string{"/C:/", "PowerShell", "$LASTEXITCODE", "upload", "cd /app && ./run.sh", "cat > path"} {
		if !strings.Contains(d["exec"], s) {
			t.Errorf("exec description lacks %q", s)
		}
	}
	if !strings.Contains(d["sudo-exec"], "Linux and macOS only") {
		t.Error("sudo-exec description lacks the Linux and macOS note")
	}
	if !strings.Contains(d["upload"], "/C:/Users/") {
		t.Error("upload description lacks the Windows path form")
	}
	if !strings.Contains(d["list-servers"], "every sshgate tool") || strings.Contains(d["list-servers"], "of exec and sudo-exec") {
		t.Errorf("list-servers description: %q", d["list-servers"])
	}
}

func TestBridgeRequestSecrets(t *testing.T) {
	var got map[string]any
	dial := func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		s := rpc.NewServer()
		s.HandleRequest("requestSecrets", func(_ context.Context, raw json.RawMessage) (any, error) {
			json.Unmarshal(raw, &got)
			return map[string]any{"added": []string{"PAY_A", "PAY_B"}}, nil
		})
		go s.Serve(context.Background(), server, server)
		return client, nil
	}
	res := callTool(t, BuildBridgeServer(dial), "request-secrets", map[string]any{"server": "vis", "path": "/srv/.env", "keys": []string{"PAY_B", "PAY_A"}, "description": "why"})
	if res.IsError || text(res) != "wrote 2 keys to /srv/.env\nadded: PAY_A, PAY_B\n" {
		t.Fatalf("got %q", text(res))
	}
	if got["server"] != "vis" || got["path"] != "/srv/.env" || got["description"] != "why" || got["client"] != "test-client" || got["requestId"] == "" || len(got["keys"].([]any)) != 2 {
		t.Fatalf("params %v", got)
	}
}

func TestBridgeRequestSecretsSaysWhatItDid(t *testing.T) {
	dial := func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		s := rpc.NewServer()
		s.HandleRequest("requestSecrets", func(context.Context, json.RawMessage) (any, error) {
			return map[string]any{"added": []string{"PAY_A"}, "replaced": []string{"PAY_B"}, "created": true}, nil
		})
		go s.Serve(context.Background(), server, server)
		return client, nil
	}
	res := callTool(t, BuildBridgeServer(dial), "request-secrets", map[string]any{"server": "vis", "path": "/srv/.env", "keys": []string{"PAY_A", "PAY_B"}})
	if res.IsError || text(res) != "wrote 2 keys to /srv/.env\nadded: PAY_A\nreplaced: PAY_B\ncreated the file (mode 0600)\n" {
		t.Fatalf("got %q", text(res))
	}
}

func TestBridgeRequestSecretsOldHub(t *testing.T) {
	res := callTool(t, BuildBridgeServer(fakeHub(t, nil, "")), "request-secrets", map[string]any{"server": "vis", "path": "/srv/.env", "keys": []string{"A"}})
	if !res.IsError || !strings.Contains(text(res), "older than this bridge") || !strings.Contains(text(res), "restart the app") {
		t.Fatalf("got %q", text(res))
	}
}

// TestBridgeInstructions checks the guide a client gets before it loads any
// tool: it names every tool, and fits what Claude Code keeps (4096 characters).
func TestBridgeInstructions(t *testing.T) {
	srv := BuildBridgeServer(fakeHub(t, nil, ""))
	ct, st := mcp.NewInMemoryTransports()
	go srv.Run(context.Background(), st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	got := cs.InitializeResult().Instructions
	if len(got) > 4096 {
		t.Errorf("instructions are %d bytes, over 4096", len(got))
	}
	for name := range toolDescriptions(t, srv) {
		if !regexp.MustCompile(`(^|[^\w-])` + name + `($|[^\w-])`).MatchString(got) {
			t.Errorf("instructions do not name the tool %q", name)
		}
	}
	if !strings.Contains(got, "User chose to run this in their terminal") {
		t.Error("instructions do not explain the Send to tab answer")
	}
}
