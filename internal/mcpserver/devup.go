package mcpserver

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
)

// dev-up and dev-down (spec 2027-01-02-dev-stack-design.md) run a project's
// Stack on a Dev host. Like run-ci they are ordinary door calls the hub decides
// and audits; openPorts is the one the hub has for them.

const (
	devFile    = ".sshgate-dev.json"
	devExample = `{"<server>": {"dir": "/home/me/dev/app", "up": "docker compose -f compose.yml -f compose.dev.yml up -d --build --wait", "down": "docker compose -f compose.yml -f compose.dev.yml down", "ports": ["5432", "8080:80"], "timeoutSec": 1800}}`
	portsOld   = "The running sshgate app is older than this bridge and does not support opening ports; restart the app"
)

type devConfig struct {
	Dir        string   `json:"dir"` // the Stack's folder on the server, SFTP form
	Up         string   `json:"up"`  // run by sh in that folder, as is Down
	Down       string   `json:"down"`
	Ports      []string `json:"ports"` // config.ParsePorts
	TimeoutSec int      `json:"timeoutSec"`
}

// loadDev reads server's entry of <root>/.sshgate-dev.json and checks it.
func loadDev(server string) (c devConfig, ports []config.PortForward, err error) {
	wd, err := os.Getwd()
	if err != nil {
		return c, nil, fmt.Errorf("cannot read the project folder: %w", err)
	}
	if c, err = loadEntry[devConfig](wd, devFile, devExample, server); err != nil {
		return c, nil, err
	}
	if err := cmp.Or(checkRepoDir(devFile, server, c.Dir), checkShellLine(devFile, server, "up", c.Up),
		checkShellLine(devFile, server, "down", c.Down), checkRunTimeout(devFile, server, &c.TimeoutSec)); err != nil {
		return c, nil, err
	}
	if ports, err = config.ParsePorts(c.Ports); err != nil {
		return c, nil, fmt.Errorf("%s: ports of %s: %w", devFile, server, err)
	}
	return c, ports, nil
}

type bridgeDevUpInput struct {
	Server      string `json:"server" jsonschema:"connection name from list-servers; it needs an entry in .sshgate-dev.json"`
	Branch      string `json:"branch,omitempty" jsonschema:"local branch whose committed state runs there; default the branch HEAD names"`
	Description string `json:"description,omitempty" jsonschema:"one sentence on what it is for; shown to the approver and recorded in the audit log; at most 480 bytes"`
}

type bridgeDevDownInput struct {
	Server      string `json:"server" jsonschema:"connection name from list-servers; it needs an entry in .sshgate-dev.json"`
	Description string `json:"description,omitempty" jsonschema:"one sentence on why; shown to the approver and recorded in the audit log; at most 480 bytes"`
}

const devUpDescription = "Run your project's services (a Stack, such as its docker compose services) on a saved SSH server and reach them here as 127.0.0.1 ports, so this machine keeps its memory and CPU. " +
	"Settings come from `.sshgate-dev.json` in your project folder (this tool's working directory), one entry per server: `" + devExample + "`. " +
	"It sends the committed state of one local branch to `dir`, runs `up` there, then opens `ports`, each `\"PORT\"` or `\"LOCAL:SERVER\"`, local 1024 or higher. " +
	"`dir` is a folder only for this, in SFTP form: it must not exist before the first run and its parent must. Files made or changed there, such as a `.env` or a database folder, are never overwritten: if the commit needs to, dev-up stops and names them. " +
	"`up` and `down` are run by sh in `dir`, one line without \" $ ` \\ % !; `up` must return once the services run (with docker compose: `up -d --wait`), and the compose files must publish each port on the server. `timeoutSec` is for `up`, 1-3600, default 1800. " +
	"Run the service being edited on this machine, pointed at the opened ports: services there see commits, not edits, and cannot call back to this machine. " +
	"If `up` fails for a missing `.env`, call request-secrets with `<dir>/.env`, then dev-up again; calling it again is always safe. " +
	"Up to four approvals: upload, checkout, `up`, and the ports. The ports always need the human, also with auto-allow on, except when the same ones are still open. " +
	"An opened port needs no more approvals, so use it only for this project's work. Ports stay open and reconnect until dev-down, Stop in the app, or the app quits. " +
	"For logs or status use exec in `dir` (docker compose logs, docker compose ps). Needs git on the server's PATH; not available on servers configured with a su password."

const devDownDescription = "Stop what dev-up started: run `down` from `.sshgate-dev.json` in the Stack's folder on the server, then close its ports here. " +
	"One approval, for the command. If it is denied or fails, the ports stay open. sshgate deletes no data: `docker compose down` keeps the volumes."

// earlierPorts ends the answer of a dev-up that stopped early: it closes nothing.
const earlierPorts = "; ports an earlier dev-up opened may still be open (dev-down closes them)"

// devUp is dev-up. Its door calls return a non-nil result when they fail.
func (d bridgeDoor) devUp(ctx context.Context, req *mcp.CallToolRequest, in bridgeDevUpInput) *mcp.CallToolResult {
	c, ports, err := loadDev(in.Server)
	if err != nil {
		return textErr(err.Error())
	}
	steps := 4
	if len(ports) == 0 {
		steps = 3
	}
	step := func(n int) string { return fmt.Sprintf("dev-up %d/%d: %s", n, steps, in.Description) }
	b, r := d.checkout(ctx, req, in.Server, in.Branch, "dev", c.Dir, step, "nothing was started")
	if r != nil {
		return textErr(text0(r) + "\nnote: `up` did not run" + earlierPorts)
	}
	where := fmt.Sprintf("%s, where the folder is now at %s %s", in.Server, b.Branch, b.Commit[:7])
	out, r := d.exec(ctx, req, in.Server, runIn(c.Dir, c.Up), step(3), c.TimeoutSec)
	if r != nil {
		return textErr("`up` did not finish on " + where + ": " + text0(r) + "\nnote: no port was opened by this run" + earlierPorts)
	}
	if out.Stdout == SentToTabText {
		return textErr("no result: `up` was sent to the human's terminal\nnote: no port was opened by this run" + earlierPorts)
	}
	ran := layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted)
	if out.ExitCode != 0 {
		return textErr("`up` failed on " + where + "\n" + ran + "\nnote: no port was opened by this run" + earlierPorts)
	}
	at := fmt.Sprintf("running on %s: %s %s\n", in.Server, b.Branch, b.Commit[:7])
	if len(ports) == 0 { // the last run may have had some
		if _, r := d.closePorts(ctx, req, in.Server, c.Dir); r != nil {
			return textErr(at + "but ports it had before may still be open here: " + text0(r))
		}
		return textOK(at + ran)
	}
	r, _ = d.with(ctx, func(cl *rpc.Client) (*mcp.CallToolResult, error) {
		return callHub(ctx, req, cl, "openPorts", map[string]any{"requestId": randID(), "client": clientName(req), "server": in.Server,
			"dir": c.Dir, "ports": c.Ports, "description": step(4)}, nil, portsOld), nil
	})
	if r != nil {
		return textErr(at + "but its ports were not all opened here: " + text0(r) + earlierPorts)
	}
	var s strings.Builder
	s.WriteString(at)
	for _, p := range ports {
		fmt.Fprintf(&s, "127.0.0.1:%d -> %d on %s\n", p.Local, p.Remote, in.Server)
	}
	return textOK(s.String() + ran)
}

// devDown is dev-down.
func (d bridgeDoor) devDown(ctx context.Context, req *mcp.CallToolRequest, in bridgeDevDownInput) *mcp.CallToolResult {
	c, _, err := loadDev(in.Server)
	if err != nil {
		return textErr(err.Error())
	}
	const open = "the Stack's ports were not closed: "
	out, r := d.exec(ctx, req, in.Server, planDown(c.Dir, c.Down), "dev-down: "+in.Description, 600)
	if r != nil {
		return textErr(open + text0(r))
	}
	if out.Stdout == SentToTabText {
		return textErr(open + "`down` was sent to the human's terminal")
	}
	ran := layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted)
	if out.ExitCode != 0 {
		return textErr(open + "`down` failed on " + in.Server + "\n" + ran)
	}
	n, r := d.closePorts(ctx, req, in.Server, c.Dir)
	if r != nil {
		return textErr("stopped on " + in.Server + ", but its ports may still be open here: " + text0(r))
	}
	return textOK(fmt.Sprintf("stopped on %s, %d %s closed\n", in.Server, n, plural(n, "port", "ports")) + ran)
}

// planDown runs command only in a folder dev-up made: dir may name another
// project's folder, which dev-up refused, and down would stop that project.
func planDown(dir, command string) string {
	return ciShell(dir, `cd '`+gitPath(dir)+`' && test -f .git/sshgate-dev || { echo 'dev-up did not make this folder, so nothing was run in it' >&2; exit 1; }; `+command)
}

// closePorts closes the Stack's ports; it needs no approval. A hub without the
// method has none open.
func (d bridgeDoor) closePorts(ctx context.Context, req *mcp.CallToolRequest, server, dir string) (int, *mcp.CallToolResult) {
	var out struct{ Closed int }
	r, _ := d.with(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
		return callHub(ctx, req, c, "closePorts", map[string]any{"server": server, "dir": dir}, &out, portsOld), nil
	})
	if r != nil && text0(r) == portsOld {
		r = nil
	}
	return out.Closed, r
}

// text0 is the text of a result textErr made.
func text0(r *mcp.CallToolResult) string { return r.Content[0].(*mcp.TextContent).Text }
