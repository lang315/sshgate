package mcpserver

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lang315/sshgate/internal/rpc"
)

// ciServer is a door whose "server" is this machine: upload copies the bundle
// and exec runs the command under sh with real git. log collects the commands;
// answer, when set, may replace an exec's result.
type ciServer struct {
	log    []map[string]any
	shell  []string // the login shell and its flags; default sh
	answer func(command string) map[string]any
	refuse string                                             // an upload, or the exec with this in its description, is denied
	ports  func(method string, p map[string]any) (any, error) // openPorts and closePorts; nil: a hub without them
}

func (c *ciServer) dial(context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	s := rpc.NewServer()
	s.HandleRequest("upload", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p struct {
			Root, Description string
			Local, Remote     []string
		}
		json.Unmarshal(raw, &p)
		if c.refuse != "" && strings.Contains(p.Description, c.refuse) {
			return nil, &rpc.Error{Code: -32000, Message: "Denied by user"}
		}
		b, err := os.ReadFile(filepath.Join(p.Root, p.Local[0]))
		if err == nil {
			err = os.WriteFile(filepath.Join(p.Remote[0], filepath.Base(p.Local[0])), b, 0o600)
		}
		if err != nil {
			return nil, &rpc.Error{Code: -32000, Message: err.Error()}
		}
		return map[string]any{"files": 1, "bytes": len(b)}, nil
	})
	s.HandleRequest("exec", func(_ context.Context, raw json.RawMessage) (any, error) {
		var p map[string]any
		json.Unmarshal(raw, &p)
		c.log = append(c.log, p)
		if d, _ := p["description"].(string); c.refuse != "" && strings.Contains(d, c.refuse) {
			return nil, &rpc.Error{Code: -32000, Message: "Denied by user"}
		}
		command := p["command"].(string)
		if c.answer != nil {
			if r := c.answer(command); r != nil {
				return r, nil
			}
		}
		var out, errb strings.Builder
		sh := append(c.shell[:len(c.shell):len(c.shell)], "-c", command)
		if c.shell == nil {
			sh = []string{"sh", "-c", command}
		}
		cmd := exec.Command(sh[0], sh[1:]...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = os.TempDir(), &out, &errb
		cmd.Run()
		return map[string]any{"exitCode": cmd.ProcessState.ExitCode(), "stdout": out.String(), "stderr": errb.String(), "durationMs": 83000}, nil
	})
	for _, m := range []string{"openPorts", "closePorts"} {
		if c.ports != nil {
			s.HandleRequest(m, func(_ context.Context, raw json.RawMessage) (any, error) {
				var p map[string]any
				json.Unmarshal(raw, &p)
				return c.ports(m, p)
			})
		}
	}
	go s.Serve(context.Background(), server, server)
	return client, nil
}

// ciProject makes a repository with a .sshgate-ci.json for server "box",
// makes it the working directory, and returns it with the CI folder's path.
func ciProject(t *testing.T, command string) (repo, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs the commands under a POSIX sh with POSIX paths")
	}
	repo = gitRepo(t)
	dir = filepath.Join(t.TempDir(), "my ci")
	writeCI(t, repo, map[string]any{"box": map[string]any{"dir": dir, "command": command}})
	t.Chdir(repo)
	return repo, dir
}

func writeCI(t *testing.T, repo string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(repo, ".sshgate-ci.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitFile(t *testing.T, repo, name, body string, amend bool) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", name)
	args := []string{"commit", "-qm", name}
	if amend {
		args = append(args, "--amend")
	}
	git(t, repo, args...)
}

func TestRunCIPasses(t *testing.T) {
	repo, dir := ciProject(t, "pwd && cat a.txt")
	srv := &ciServer{}
	res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box", "description": "before merge"})
	h7 := git(t, repo, "rev-parse", "main")[:7]
	if res.IsError || !strings.HasPrefix(text(res), "CI passed on box: main "+h7+" in 1m23s\n") ||
		!strings.Contains(text(res), "my ci\na\n") {
		t.Fatalf("%v %q", res.IsError, text(res))
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != git(t, repo, "rev-parse", "main") {
		t.Fatalf("CI folder at %s", got)
	}
	if len(srv.log) != 2 || srv.log[0]["description"] != "run-ci 2/3: before merge" || srv.log[1]["description"] != "run-ci 3/3: before merge" ||
		srv.log[1]["command"] != `sh -c "cd '`+dir+`' || exit 1; pwd && cat a.txt"` || srv.log[1]["timeoutSec"] != float64(1800) {
		t.Fatalf("execs %v", srv.log)
	}
	if left, _ := filepath.Glob(filepath.Join(repo, ".git", "sshgate-*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// Every run tests exactly the branch's commit: an amend, a tracked file
// changed on the server and a stray file must not leak into the next run,
// while ignored files stay (build caches).
func TestRunCIStartsClean(t *testing.T) {
	repo, dir := ciProject(t, "ls && cat a.txt")
	commitFile(t, repo, ".gitignore", "cache/\n", false)
	srv := &ciServer{}
	run := func() string {
		t.Helper()
		res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box"})
		if res.IsError || !strings.HasPrefix(text(res), "CI passed") {
			t.Fatalf("%v %q", res.IsError, text(res))
		}
		return text(res)
	}
	run()
	commitFile(t, repo, "a.txt", "amended\n", true)
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("dirty\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "stray.txt"), nil, 0o644)
	os.Mkdir(filepath.Join(dir, "straydir"), 0o755)
	os.WriteFile(filepath.Join(dir, "straydir", "x"), nil, 0o644)
	os.Mkdir(filepath.Join(dir, "cache"), 0o755)
	os.WriteFile(filepath.Join(dir, "cache", "obj"), nil, 0o644)
	if out := run(); !strings.Contains(out, "stdout:\na.txt\ncache\namended\n") {
		t.Fatalf("%q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache", "obj")); err != nil {
		t.Fatal("ignored cache deleted")
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != git(t, repo, "rev-parse", "main") {
		t.Fatalf("CI folder at %s", got)
	}
}

// A folder run-ci did not make (a real checkout named by mistake) is refused
// with nothing in it touched, and the command does not run.
func TestRunCIRefusesForeignFolder(t *testing.T) {
	_, dir := ciProject(t, "echo ran")
	os.Mkdir(dir, 0o755)
	git(t, dir, "init", "-q")
	os.WriteFile(filepath.Join(dir, "work.txt"), []byte("unsaved"), 0o644)
	srv := &ciServer{}
	res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box"})
	if !res.IsError || !strings.HasPrefix(text(res), "CI did not run: the checkout failed\n") || !strings.Contains(text(res), "name another dir in .sshgate-ci.json") || len(srv.log) != 1 {
		t.Fatalf("%v %q %v", res.IsError, text(res), srv.log)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "work.txt")); string(b) != "unsaved" {
		t.Fatalf("work.txt %q", b)
	}
}

func TestRunCIFails(t *testing.T) {
	ciProject(t, "echo before && exit 7 && echo after")
	res := callTool(t, BuildBridgeServer((&ciServer{}).dial), "run-ci", map[string]any{"server": "box"})
	if res.IsError || !strings.HasPrefix(text(res), "CI failed on box: main ") || !strings.Contains(text(res), "exit code: 7\nstdout:\nbefore\n") || strings.Contains(text(res), "after") {
		t.Fatalf("%v %q", res.IsError, text(res))
	}
}

// Send to tab answers exit code 0 for a command that did not run here; it
// must never read as a pass.
func TestRunCISentToTabIsNotAPass(t *testing.T) {
	ciProject(t, "echo hi")
	for _, step := range []string{"checkout", "echo hi"} {
		srv := &ciServer{answer: func(command string) map[string]any {
			if strings.Contains(command, step) {
				return map[string]any{"exitCode": 0, "stdout": SentToTabText}
			}
			return nil
		}}
		res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box"})
		if !res.IsError || strings.Contains(text(res), "passed") || !strings.Contains(text(res), "terminal") {
			t.Errorf("%s: %v %q", step, res.IsError, text(res))
		}
		if step == "checkout" && !strings.HasPrefix(text(res), "CI did not run: ") {
			t.Errorf("the answer does not say the CI command never ran: %q", text(res))
		}
	}
}

func TestRunCIConfigRefusedBeforeHub(t *testing.T) {
	repo := gitRepo(t)
	t.Chdir(repo)
	srv := &ciServer{}
	check := func(name, want string) {
		t.Helper()
		res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box"})
		if !res.IsError || !strings.Contains(text(res), want) {
			t.Errorf("%s: %v %q", name, res.IsError, text(res))
		}
	}
	check("no file", "no .sshgate-ci.json in the project folder")
	for _, c := range []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{"relative dir", map[string]any{"dir": "ci/app", "command": "true"}, "dir of box"},
		{"dir in a root folder", map[string]any{"dir": "/app", "command": "true"}, "dir of box"},
		{"quote in dir", map[string]any{"dir": "/srv/it's", "command": "true"}, "must not contain '"},
		{"empty command", map[string]any{"dir": "/srv/app", "command": " "}, "is empty"},
		{"unsafe command", map[string]any{"dir": "/srv/app", "command": "echo $HOME"}, "put it in a script"},
		{"two-line command", map[string]any{"dir": "/srv/app", "command": "a\nb"}, "one line"},
		{"timeout", map[string]any{"dir": "/srv/app", "command": "true", "timeoutSec": 3601}, "1 to 3600"},
		{"typo", map[string]any{"dir": "/srv/app", "comand": "true"}, "unknown field"},
	} {
		writeCI(t, repo, map[string]any{"box": c.entry})
		check(c.name, c.want)
	}
	writeCI(t, repo, map[string]any{"web": map[string]any{}, "db": map[string]any{}})
	check("other servers", `no entry for "box"; it has: db, web`)
	if len(srv.log) != 0 {
		t.Fatalf("reached the hub: %v", srv.log)
	}
}

// The commands mean the same in any login shell, and in the interactive one a
// human pastes them into (Send to tab): no ! for bash, zsh or csh to expand.
func TestRunCIAnyLoginShell(t *testing.T) {
	for _, sh := range [][]string{{"sh"}, {"bash"}, {"zsh", "-f"}, {"tcsh", "-f"}, {"csh", "-f"}, {"bash", "--norc", "-i"}} {
		t.Run(strings.Join(sh, " "), func(t *testing.T) {
			if _, err := exec.LookPath(sh[0]); err != nil {
				t.Skip(sh[0] + " not installed")
			}
			_, dir := ciProject(t, "cat a.txt && echo 'b  c' && exit 7")
			srv := &ciServer{shell: sh}
			res := callTool(t, BuildBridgeServer(srv.dial), "run-ci", map[string]any{"server": "box"})
			if res.IsError || !strings.HasPrefix(text(res), "CI failed") || !strings.Contains(text(res), "exit code: 7\nstdout:\na\nb  c\n") {
				t.Fatalf("%v %q", res.IsError, text(res))
			}
			for _, e := range srv.log {
				if strings.Contains(e["command"].(string), "!") {
					t.Fatalf("history expansion: %s", e["command"])
				}
			}
			if _, err := os.Stat(filepath.Join(dir, ".git", "sshgate-ci")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// On Windows the commands start in the login folder as a git alias, and git
// hands the alias GIT_DIR when that folder is a repository with a separate git
// dir; the CI folder's git commands must not act on that repository.
func TestCIShellWindowsIgnoresLoginRepo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs the command under a POSIX sh")
	}
	gitRepo(t) // skips without git
	home, dir := t.TempDir(), filepath.Join(t.TempDir(), "ci")
	git(t, home, "init", "-q", "--separate-git-dir", filepath.Join(t.TempDir(), "dotfiles"))
	cmd := exec.Command("sh", "-c", ciShell("/C:/x", "git init -q '"+dir+"' && git -C '"+dir+"' config sshgate.probe yes"))
	cmd.Dir = home
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if git(t, dir, "config", "--local", "sshgate.probe") != "yes" || strings.Contains(git(t, home, "config", "--local", "--list"), "sshgate.probe") {
		t.Fatal("the alias worked on the login folder's repository")
	}
}

func TestPlanCIWindows(t *testing.T) {
	p := planCheckout("ci", "/C:/Users/me/ci/app", "feat/x", "0123abc")
	want := checkoutPlan{Dest: "/C:/Users/me/ci", Name: ".app.sshgate-ci.bundle",
		Command: `git -c "alias.sshgate-ci=!unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE; { test -f 'C:/Users/me/ci/app/.git/sshgate-ci' || { mkdir 'C:/Users/me/ci/app' && git init -q 'C:/Users/me/ci/app' && git -C 'C:/Users/me/ci/app' config core.autocrlf false && touch 'C:/Users/me/ci/app/.git/sshgate-ci'; }; } && cd 'C:/Users/me/ci/app' && git fetch -q --no-tags 'C:/Users/me/ci/.app.sshgate-ci.bundle' refs/heads/feat/x && git checkout -q -f --detach 0123abc && git clean -q -ffd" sshgate-ci`}
	run, wantRun := runIn("/C:/Users/me/ci/app", "go vet ./..."), `git -c "alias.sshgate-ci=!unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE; cd 'C:/Users/me/ci/app' || exit 1; go vet ./..." sshgate-ci`
	if p != want || run != wantRun {
		t.Fatalf("got %+v\n%s\nwant %+v\n%s", p, run, want, wantRun)
	}
}
