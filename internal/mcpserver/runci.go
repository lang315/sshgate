package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// run-ci (spec 2026-12-22-run-ci-design.md) lives in the bridge like git-push:
// one upload and two execs, each an ordinary door call the hub decides and
// audits, each command shown in full on its card. Both commands run under sh on
// every OS, so && works whatever the server's shell is.

const (
	ciFile           = ".sshgate-ci.json"
	ciDefaultTimeout = 1800
	ciMaxTimeout     = 3600 // the hub's cap for an exec
	ciExample        = `{"<server>": {"dir": "/home/me/ci/app", "command": "go vet ./... && go test ./...", "timeoutSec": 1800}}`
)

type ciConfig struct {
	Dir        string `json:"dir"`     // the CI folder on the server, SFTP form
	Command    string `json:"command"` // run by sh in that folder
	TimeoutSec int    `json:"timeoutSec"`
}

// loadCI reads server's entry of <root>/.sshgate-ci.json and checks it.
func loadCI(root, server string) (c ciConfig, err error) {
	raw, err := os.ReadFile(filepath.Join(root, ciFile))
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("no %s in the project folder; create one such as %s", ciFile, ciExample)
	}
	if err != nil {
		return c, err
	}
	var all map[string]ciConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&all); err != nil {
		return c, fmt.Errorf("%s: %w; it must look like %s", ciFile, err, ciExample)
	}
	c, ok := all[server]
	if !ok {
		var names []string
		for n := range all {
			names = append(names, n)
		}
		slices.Sort(names)
		return c, fmt.Errorf("%s has no entry for %q; it has: %s", ciFile, server, strings.Join(names, ", "))
	}
	if err := checkGitRemote(c.Dir, true); err != nil {
		return c, fmt.Errorf("%s: dir of %s: %w", ciFile, server, err)
	}
	if strings.Contains(c.Dir, "'") {
		return c, fmt.Errorf("%s: dir of %s must not contain '", ciFile, server)
	}
	if strings.TrimSpace(c.Command) == "" {
		return c, fmt.Errorf("%s: command of %s is empty", ciFile, server)
	}
	if strings.ContainsFunc(c.Command, unsafeInQuotes) {
		return c, fmt.Errorf("%s: command of %s must be one line without \" $ ` \\ %% ! or curly quotes; put it in a script in the repository and run that, for example sh scripts/ci.sh", ciFile, server)
	}
	if c.TimeoutSec == 0 {
		c.TimeoutSec = ciDefaultTimeout
	}
	if c.TimeoutSec < 1 || c.TimeoutSec > ciMaxTimeout {
		return c, fmt.Errorf("%s: timeoutSec of %s must be 1 to %d", ciFile, server, ciMaxTimeout)
	}
	return c, nil
}

type ciPlan struct {
	Dest     string // SFTP folder the bundle is uploaded into
	Name     string // the bundle's file name
	Checkout string // puts the CI folder at the commit
	Run      string // runs the command there
}

// ciShell is the command line that runs body, which holds nothing special in
// double quotes, under sh from any login shell. Windows has no sh on its PATH,
// but git runs a one-off ! alias with the one it brings. git may hand an alias
// the GIT_DIR of the folder it starts in, so that is dropped. Elsewhere plain
// sh -c is used: interactive bash and zsh, and csh always, would expand the !.
func ciShell(dir, body string) string {
	if winDrive.MatchString(dir) {
		return `git -c "alias.sshgate-ci=!unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE; ` + body + `" sshgate-ci`
	}
	return `sh -c "` + body + `"`
}

// planCI: the folder is made with a plain mkdir, which fails when it exists,
// and marked; an unmarked folder is therefore never cleaned or overwritten.
// Ignored files (build caches) survive git clean.
// shortcut: nothing stops two runs in one folder at once, the second would
// change files under the first; add a lock in the folder when that happens.
func planCI(dir, command, branch, commit string) ciPlan {
	r, dest, name := gitPath(dir), path.Dir(dir), "."+path.Base(dir)+".sshgate-ci.bundle"
	marker := "'" + r + "/.git/sshgate-ci'"
	return ciPlan{Dest: dest, Name: name,
		Checkout: ciShell(dir, `{ test -f `+marker+` || { mkdir '`+r+`' && git init -q '`+r+`' && git -C '`+r+`' config core.autocrlf false && touch `+marker+`; }; } && `+
			`cd '`+r+`' && git fetch -q --no-tags '`+gitPath(dest)+"/"+name+`' refs/heads/`+branch+` && git checkout -q -f --detach `+commit+` && git clean -q -ffd`),
		Run: ciShell(dir, `cd '`+r+`' || exit 1; `+command),
	}
}

type bridgeRunCIInput struct {
	Server      string `json:"server" jsonschema:"connection name from list-servers; it needs an entry in .sshgate-ci.json"`
	Branch      string `json:"branch,omitempty" jsonschema:"local branch whose committed state is tested; default the branch HEAD names"`
	Description string `json:"description,omitempty" jsonschema:"one sentence on what the run is for; shown to the approver and recorded in the audit log; at most 480 bytes"`
}

const runCIDescription = "Run your project's CI command on one saved SSH server, Linux, macOS or Windows, against the committed state of one local branch, and report pass or fail with the output. " +
	"The command comes from `.sshgate-ci.json` in your project folder (this tool's working directory), one entry per server: `" + ciExample + "`. " +
	"`dir` is a folder only for CI, in SFTP form (`/C:/Users/me/ci/app` on Windows): it must not exist before the first run, its parent must, and every run puts it at exactly the tested commit and deletes untracked files there; ignored files such as build caches stay. " +
	"`command` is run by sh in that folder on every OS (on Windows the sh of Git for Windows), so join steps with `&&`; it is one line without \" $ ` \\ % !, so put anything longer in a script in the repository. `timeoutSec` is 1-3600, default 1800. " +
	"Three approvals, the upload, the checkout and the command (both commands shown in full), unless the server has auto-allow on. " +
	"The first line of the result is `CI passed` or `CI failed`; a failed CI is a normal result, and a tool error means the command did not run or did not finish. " +
	"Uncommitted changes are never tested. Do one run at a time per folder. Submodules and LFS objects are not sent; shallow repositories are refused. Needs git on the server's PATH; not available on servers configured with a su password."

// layoutCI is the answer once the command ran: the verdict, then the exec
// result as layoutExec gives it.
func layoutCI(server string, b gitBundle, out execOut) string {
	verdict := "CI passed"
	if out.ExitCode != 0 {
		verdict = "CI failed"
	}
	took := ""
	if out.DurationMs > 0 { // absent from an older hub
		took = " in " + (time.Duration(out.DurationMs) * time.Millisecond).Round(100*time.Millisecond).String()
	}
	return fmt.Sprintf("%s on %s: %s %s%s\n", verdict, server, b.Branch, b.Commit[:7], took) +
		layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted)
}

// runCI is the tool. Its door calls return a non-nil result when they fail.
func (d bridgeDoor) runCI(ctx context.Context, req *mcp.CallToolRequest, in bridgeRunCIInput) *mcp.CallToolResult {
	wd, err := os.Getwd()
	if err != nil {
		return textErr("cannot read the project folder: " + err.Error())
	}
	c, err := loadCI(wd, in.Server)
	if err != nil {
		return textErr(err.Error())
	}
	b, cleanup, err := makeBundle(ctx, wd, in.Branch, planCI(c.Dir, "", "", "").Name)
	if err != nil {
		return textErr(err.Error())
	}
	defer cleanup()
	plan := planCI(c.Dir, c.Command, b.Branch, b.Commit)
	if r := d.sendBundle(ctx, req, in.Server, wd, b, plan.Dest, "run-ci 1/3: "+in.Description, 600); r != nil {
		return r
	}
	out, r := d.exec(ctx, req, in.Server, plan.Checkout, "run-ci 2/3: "+in.Description, 600)
	if r != nil {
		return r
	}
	if out.Stdout == SentToTabText {
		return textErr("CI did not run: the checkout was sent to the human's terminal")
	}
	if out.ExitCode != 0 {
		return textErr("CI did not run: the checkout failed\n" + layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted) +
			"\nhint: run-ci only uses a folder it made itself; if " + c.Dir + " already exists, name another dir in " + ciFile)
	}
	out, r = d.exec(ctx, req, in.Server, plan.Run, "run-ci 3/3: "+in.Description, c.TimeoutSec)
	if r != nil {
		return r
	}
	if out.Stdout == SentToTabText {
		return textErr("no CI result: the command was sent to the human's terminal")
	}
	return textOK(layoutCI(in.Server, b, out))
}
