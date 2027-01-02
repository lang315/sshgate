package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lang315/sshgate/internal/rpc"
)

// devProject makes a repository whose .sshgate-dev.json has entry for server
// "box", makes it the working directory, and returns it with the Stack's folder.
func devProject(t *testing.T, entry map[string]any) (repo, dir string, srv *ciServer, calls *[]string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runs the commands under a POSIX sh with POSIX paths")
	}
	repo = gitRepo(t)
	dir = filepath.Join(t.TempDir(), "my app")
	all := map[string]any{"dir": dir, "up": "echo started >> up.log && cat a.txt", "down": "echo down", "ports": []string{"5432", "8080:80"}}
	for k, v := range entry {
		all[k] = v
	}
	writeDev(t, repo, map[string]any{"box": all})
	t.Chdir(repo)
	calls = &[]string{}
	srv = &ciServer{ports: func(method string, p map[string]any) (any, error) {
		delete(p, "requestId")
		b, _ := json.Marshal(p)
		*calls = append(*calls, method+" "+string(b))
		return map[string]any{"closed": 2}, nil
	}}
	return repo, dir, srv, calls
}

func writeDev(t *testing.T, repo string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(repo, ".sshgate-dev.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func dev(t *testing.T, srv *ciServer, tool string) *mcp.CallToolResult {
	t.Helper()
	return callTool(t, BuildBridgeServer(srv.dial), tool, map[string]any{"server": "box", "description": "why"})
}

func TestDevUpThenDown(t *testing.T) {
	repo, dir, srv, calls := devProject(t, nil)
	res := dev(t, srv, "dev-up")
	want := "running on box: main " + git(t, repo, "rev-parse", "main")[:7] + "\n127.0.0.1:5432 -> 5432 on box\n127.0.0.1:8080 -> 80 on box\nexit code: 0\n"
	if res.IsError || !strings.HasPrefix(text(res), want) || !strings.Contains(text(res), "stdout:\na\n") {
		t.Fatalf("%v %q", res.IsError, text(res))
	}
	if len(srv.log) != 2 || srv.log[0]["description"] != "dev-up 2/4: why" || srv.log[1]["description"] != "dev-up 3/4: why" ||
		srv.log[1]["command"] != `sh -c "cd '`+dir+`' || exit 1; echo started >> up.log && cat a.txt"` || srv.log[1]["timeoutSec"] != float64(1800) {
		t.Fatalf("execs %v", srv.log)
	}
	open := `openPorts {"client":"test-client","description":"dev-up 4/4: why","dir":"` + dir + `","ports":["5432","8080:80"],"server":"box"}`
	if !reflect.DeepEqual(*calls, []string{open}) {
		t.Fatalf("%q", *calls)
	}

	*calls = nil
	res = dev(t, srv, "dev-down")
	if res.IsError || !strings.HasPrefix(text(res), "stopped on box, 2 ports closed\nexit code: 0\nstdout:\ndown\n") {
		t.Fatalf("%v %q", res.IsError, text(res))
	}
	if d := srv.log[2]; d["command"] != `sh -c "cd '`+dir+`' && test -f .git/sshgate-dev || { echo 'dev-up did not make this folder, so nothing was run in it' >&2; exit 1; }; echo down"` || d["description"] != "dev-down: why" || d["timeoutSec"] != float64(600) {
		t.Fatalf("%v", d)
	}
	if !reflect.DeepEqual(*calls, []string{`closePorts {"dir":"` + dir + `","server":"box"}`}) {
		t.Fatalf("%q", *calls)
	}
}

// A second dev-up moves the folder to the new commit and leaves what git does
// not track: a container's database may live there. A clean would delete it.
func TestDevUpKeepsUntrackedFiles(t *testing.T) {
	repo, dir, srv, _ := devProject(t, nil)
	if res := dev(t, srv, "dev-up"); res.IsError {
		t.Fatal(text(res))
	}
	os.Mkdir(filepath.Join(dir, "data"), 0o755)
	os.WriteFile(filepath.Join(dir, "data", "pg"), []byte("rows"), 0o600)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("K=v"), 0o600)
	commitFile(t, repo, "a.txt", "second\n", false)
	if res := dev(t, srv, "dev-up"); res.IsError || !strings.Contains(text(res), "stdout:\nsecond\n") {
		t.Fatal(text(res))
	}
	for name, want := range map[string]string{"data/pg": "rows", ".env": "K=v", "up.log": "started\nstarted\n"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v", name, b, err)
		}
	}
}

// run-ci cleans its folder and dev-up must not: neither takes the other's.
func TestDevUpAndRunCIRefuseEachOthersFolder(t *testing.T) {
	repo, dir, srv, calls := devProject(t, nil)
	writeCI(t, repo, map[string]any{"box": map[string]any{"dir": dir, "command": "echo ci"}})
	if res := dev(t, srv, "dev-up"); res.IsError {
		t.Fatal(text(res))
	}
	if res := dev(t, srv, "run-ci"); !res.IsError || !strings.Contains(text(res), "name another dir in .sshgate-ci.json") {
		t.Fatalf("run-ci: %q", text(res))
	}
	os.RemoveAll(dir)
	if res := dev(t, srv, "run-ci"); res.IsError {
		t.Fatal(text(res))
	}
	*calls = nil
	if res := dev(t, srv, "dev-up"); !res.IsError || !strings.HasPrefix(text(res), "nothing was started: the checkout failed\n") ||
		!strings.Contains(text(res), "name another dir in .sshgate-dev.json") || len(*calls) != 0 {
		t.Fatalf("dev-up: %q %q", text(res), *calls)
	}
}

func TestDevUpFailures(t *testing.T) {
	t.Run("up fails", func(t *testing.T) {
		_, _, srv, calls := devProject(t, map[string]any{"up": "echo no .env && exit 3"})
		res := dev(t, srv, "dev-up")
		if !res.IsError || !strings.HasPrefix(text(res), "`up` failed on box, where the folder is now at main ") || !strings.Contains(text(res), "\nexit code: 3\nstdout:\nno .env\n") || !strings.Contains(text(res), "may still be open") || len(*calls) != 0 {
			t.Fatalf("%q %q", text(res), *calls)
		}
	})
	t.Run("ports refused", func(t *testing.T) {
		_, _, srv, _ := devProject(t, nil)
		srv.ports = func(string, map[string]any) (any, error) {
			return nil, &rpc.Error{Code: -32000, Message: "Denied by user"}
		}
		res := dev(t, srv, "dev-up")
		if !res.IsError || !strings.HasPrefix(text(res), "running on box: main ") || !strings.HasSuffix(text(res), "but its ports were not all opened here: Denied by user"+earlierPorts) {
			t.Fatalf("%q", text(res))
		}
	})
	t.Run("old hub", func(t *testing.T) {
		_, _, srv, _ := devProject(t, nil)
		srv.ports = nil
		if res := dev(t, srv, "dev-up"); !res.IsError || !strings.Contains(text(res), "restart the app") {
			t.Fatalf("%q", text(res))
		}
	})
	// The Stack may have had ports in the last run.
	t.Run("no ports", func(t *testing.T) {
		_, _, srv, calls := devProject(t, map[string]any{"ports": []string{}})
		res := dev(t, srv, "dev-up")
		if res.IsError || len(*calls) != 1 || !strings.HasPrefix((*calls)[0], "closePorts ") || srv.log[1]["description"] != "dev-up 3/3: why" {
			t.Fatalf("%q %q", text(res), *calls)
		}
	})
}

func TestDevDownKeepsPortsWhenDownDidNotRun(t *testing.T) {
	_, _, srv, calls := devProject(t, map[string]any{"down": "exit 4"})
	if res := dev(t, srv, "dev-up"); res.IsError {
		t.Fatal(text(res))
	}
	*calls = nil
	if res := dev(t, srv, "dev-down"); !res.IsError || !strings.HasPrefix(text(res), "the Stack's ports were not closed: `down` failed on box\nexit code: 4\n") || len(*calls) != 0 {
		t.Fatalf("%q %q", text(res), *calls)
	}
}

// A folder dev-up refused belongs to something else: down must not stop it.
func TestDevDownOnlyInItsOwnFolder(t *testing.T) {
	_, dir, srv, calls := devProject(t, map[string]any{"down": "touch stopped"})
	os.Mkdir(dir, 0o755)
	git(t, dir, "init", "-q")
	if res := dev(t, srv, "dev-up"); !res.IsError {
		t.Fatal(text(res))
	}
	if res := dev(t, srv, "dev-down"); !res.IsError || !strings.Contains(text(res), "dev-up did not make this folder") || len(*calls) != 0 {
		t.Fatalf("%q %q", text(res), *calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "stopped")); err == nil {
		t.Fatal("down ran there")
	}
}

// What was made or changed on the server is never overwritten: dev-up stops
// and git names the file. Each change below replaces or deletes one.
func TestDevUpNeverOverwritesServerFiles(t *testing.T) {
	for name, c := range map[string]struct {
		tracked map[string]string // in the first commit
		file    string            // then written on the server
		change  func(t *testing.T, repo string)
		refused bool
	}{
		"tracked .env, then untracked in git": {map[string]string{".env": "K=\n"}, ".env", func(t *testing.T, repo string) {
			git(t, repo, "rm", "-q", "--cached", ".env")
			git(t, repo, "commit", "-qm", "rm")
		}, true},
		"tracked .env, same commit":    {map[string]string{".env": "K=\n"}, ".env", func(*testing.T, string) {}, false},
		"tracked .env, another change": {map[string]string{".env": "K=\n"}, ".env", func(t *testing.T, repo string) { commitFile(t, repo, "b.txt", "b", false) }, false},
		"a file where the database is": {nil, "data/pg", func(t *testing.T, repo string) { commitFile(t, repo, "data", "x", false) }, true},
		"ignored .env, then tracked": {map[string]string{".gitignore": ".env\n"}, ".env", func(t *testing.T, repo string) {
			os.WriteFile(filepath.Join(repo, ".env"), []byte("K=\n"), 0o644)
			git(t, repo, "add", "-f", ".env")
			git(t, repo, "commit", "-qm", "env")
		}, true},
		"ignored database, then a file there": {map[string]string{".gitignore": "data\n"}, "data/pg", func(t *testing.T, repo string) {
			os.WriteFile(filepath.Join(repo, "data"), []byte("x"), 0o644)
			git(t, repo, "add", "-f", "data")
			git(t, repo, "commit", "-qm", "data")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			repo, dir, srv, calls := devProject(t, nil)
			for f, body := range c.tracked {
				commitFile(t, repo, f, body, false)
			}
			if res := dev(t, srv, "dev-up"); res.IsError {
				t.Fatal(text(res))
			}
			mine := filepath.Join(dir, c.file)
			os.MkdirAll(filepath.Dir(mine), 0o755)
			os.WriteFile(mine, []byte("mine"), 0o600)
			c.change(t, repo)
			*calls = nil
			res := dev(t, srv, "dev-up")
			if b, err := os.ReadFile(mine); err != nil || string(b) != "mine" {
				t.Fatalf("%s: %q %v", c.file, b, err)
			}
			if res.IsError != c.refused || c.refused && (!strings.Contains(text(res), strings.Split(c.file, "/")[0]) || !strings.Contains(text(res), "never overwritten") || len(*calls) != 0) {
				t.Fatalf("%v %q", res.IsError, text(res))
			}
		})
	}
}

// A denial at any step is an error that stops the rest and says what may be
// left: the folder moved, older ports open.
func TestDevDeniedAtEachStep(t *testing.T) {
	for _, c := range []struct {
		tool, refuse string
		execs        int
		want         []string
	}{
		{"dev-up", "dev-up 1/4", 0, []string{"`up` did not run", "may still be open"}},
		{"dev-up", "dev-up 2/4", 1, []string{"`up` did not run", "may still be open"}},
		{"dev-up", "dev-up 3/4", 2, []string{"no result from `up` on box, where the folder is now at main ", "may still be open"}},
		{"dev-down", "dev-down", 1, []string{"the Stack's ports were not closed"}},
	} {
		_, _, srv, calls := devProject(t, nil)
		srv.refuse = c.refuse
		res := dev(t, srv, c.tool)
		for _, w := range append(c.want, "Denied by user") {
			if !res.IsError || !strings.Contains(text(res), w) {
				t.Errorf("%s: %q lacks %q", c.refuse, text(res), w)
			}
		}
		if len(*calls) != 0 || len(srv.log) != c.execs {
			t.Errorf("%s: went on: %q, %d execs", c.refuse, *calls, len(srv.log))
		}
	}
}

func TestDevClosePortsFailureIsAnError(t *testing.T) {
	for _, tool := range []string{"dev-up", "dev-down"} {
		_, _, srv, _ := devProject(t, map[string]any{"ports": []string{}})
		if res := dev(t, srv, "dev-up"); res.IsError {
			t.Fatal(text(res))
		}
		srv.ports = func(string, map[string]any) (any, error) { return nil, &rpc.Error{Code: -32000, Message: "broken"} }
		if res := dev(t, srv, tool); !res.IsError || !strings.Contains(text(res), "may still be open here: broken") {
			t.Errorf("%s: %q", tool, text(res))
		}
		srv.ports = nil // a hub that cannot open ports has none open
		if res := dev(t, srv, tool); res.IsError {
			t.Errorf("%s, old hub: %q", tool, text(res))
		}
	}
}

func TestDevUpBranch(t *testing.T) {
	repo, _, srv, _ := devProject(t, nil)
	git(t, repo, "checkout", "-q", "-b", "other")
	commitFile(t, repo, "a.txt", "other\n", false)
	git(t, repo, "checkout", "-q", "main")
	res := callTool(t, BuildBridgeServer(srv.dial), "dev-up", map[string]any{"server": "box", "branch": "other"})
	if res.IsError || !strings.HasPrefix(text(res), "running on box: other ") || !strings.Contains(text(res), "stdout:\nother\n") {
		t.Fatalf("%q", text(res))
	}
}

// Send to tab answers exit code 0 for a command that did not run here.
func TestDevSentToTabIsAnError(t *testing.T) {
	for _, c := range []struct{ tool, command string }{{"dev-up", "checkout"}, {"dev-up", "up.log"}, {"dev-down", "echo down"}} {
		_, _, srv, calls := devProject(t, nil)
		srv.answer = func(command string) map[string]any {
			if strings.Contains(command, c.command) {
				return map[string]any{"exitCode": 0, "stdout": SentToTabText}
			}
			return nil
		}
		if res := dev(t, srv, c.tool); !res.IsError || !strings.Contains(text(res), "terminal") || len(*calls) != 0 {
			t.Errorf("%s %s: %q %q", c.tool, c.command, text(res), *calls)
		}
	}
}

func TestDevConfigRefusedBeforeHub(t *testing.T) {
	repo := gitRepo(t)
	t.Chdir(repo)
	srv := &ciServer{}
	check := func(want string) {
		t.Helper()
		for _, tool := range []string{"dev-up", "dev-down"} {
			if res := dev(t, srv, tool); !res.IsError || !strings.Contains(text(res), want) {
				t.Errorf("%s: %q, want %q", tool, text(res), want)
			}
		}
	}
	check("no .sshgate-dev.json in the project folder")
	for want, bad := range map[string]map[string]any{
		"dir of box":         {"dir": "dev/app"},
		"up of box":          {"up": "echo $HOME"},
		"up of box is empty": {"up": ""},
		"down of box":        {"down": "a\nb"},
		`"8080:80"`:          {"ports": []string{"80"}},
		"listed twice":       {"ports": []string{"5432", "5432:1"}},
		"1 to 3600":          {"timeoutSec": 3601},
		"unknown field":      {"port": []string{"5432"}},
	} {
		entry := map[string]any{"dir": "/srv/app", "up": "true", "down": "true"}
		for k, v := range bad {
			entry[k] = v
		}
		writeDev(t, repo, map[string]any{"box": entry})
		check(want)
	}
	if len(srv.log) != 0 {
		t.Fatal(fmt.Sprint("reached the hub: ", srv.log))
	}
}
