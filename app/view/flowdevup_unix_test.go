//go:build unix

package view

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lang315/sshgate/app/internal/hubtest"
)

// The agent starts a Stack through the real bridge and hub, the person allows
// each step, and the Stack's port answers here until dev-down.
func TestFlowDevUp(t *testing.T) {
	f := flowWith(t, hubtest.Options{SFTP: true})
	project, port := t.TempDir(), freePort(t)
	file := fmt.Sprintf(`{"box": {"dir": "/home/app", "up": "compose up", "down": "compose down", "ports": ["%d:%d"]}}`, port, f.port)
	if err := os.WriteFile(filepath.Join(project, ".sshgate-dev.json"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", project, "-c", "maintenance.auto=false"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	t.Chdir(project) // the bridge starts in the project folder
	f.unlock()
	f.tt.SetSize(1100, 900)
	allow := func(what string) {
		t.Helper()
		f.until(func() bool { return len(f.a.Items()) == 1 && strings.Contains(strings.Join(f.tt.Texts(), "\n"), what) }, what)
		f.pass()
		f.click("Allow")
		f.until(func() bool { return !strings.Contains(strings.Join(f.tt.Texts(), "\n"), what) }, what+" to go")
	}
	ch := f.tool("dev-up", map[string]any{"server": "box", "description": "work"})
	allow("dev-up 1/4: work")
	allow("dev-up 2/4: work")
	allow("dev-up 3/4: work")
	f.until(func() bool { return f.tt.HasText(fmt.Sprintf("127.0.0.1:%d → %d on the server", port, f.port)) }, "the ports card")
	if c, err := net.Dial("tcp", loopback(port)); err == nil {
		c.Close()
		t.Fatal("open before the decision")
	}
	allow("dev-up 4/4: work")
	if r := f.result(ch); r.Err != nil || !strings.Contains(r.Stdout, fmt.Sprintf("127.0.0.1:%d -> %d on box\n", port, f.port)) {
		t.Fatalf("%+v", r)
	}
	// The Stack's service here is the SSH server itself: it speaks first.
	if b := readN(t, connect(t, port), 4); string(b) != "SSH-" {
		t.Fatalf("%q", b)
	}
	f.click("Tunnels box")
	f.until(func() bool { return f.tt.HasText("AI · /home/app") }, "the Stack row")

	ch = f.tool("dev-down", map[string]any{"server": "box", "description": "done"})
	allow("dev-down: done")
	if r := f.result(ch); r.Err != nil || !strings.Contains(r.Stdout, "1 port closed") {
		t.Fatalf("%+v", r)
	}
	f.until(func() bool { return !f.tt.HasText("AI · /home/app") }, "the Stack row to go")
	if c, err := net.Dial("tcp", loopback(port)); err == nil {
		c.Close()
		t.Fatal("still open after dev-down")
	}
}
