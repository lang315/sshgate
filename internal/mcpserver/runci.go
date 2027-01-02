package mcpserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// loadEntry reads server's entry of the JSON file name in root, where unknown
// fields are refused.
func loadEntry[T any](root, name, example, server string) (c T, err error) {
	raw, err := os.ReadFile(filepath.Join(root, name))
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("no %s in the project folder; create one such as %s", name, example)
	}
	if err != nil {
		return c, err
	}
	var all map[string]T
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&all); err != nil {
		return c, fmt.Errorf("%s: %w; it must look like %s", name, err, example)
	}
	c, ok := all[server]
	if !ok {
		return c, fmt.Errorf("%s has no entry for %q; it has: %s", name, server, strings.Join(slices.Sorted(maps.Keys(all)), ", "))
	}
	return c, nil
}

// checkRepoDir checks the folder on the server that a tool makes and owns.
func checkRepoDir(file, server, dir string) error {
	if err := checkGitRemote(dir, true); err != nil {
		return fmt.Errorf("%s: dir of %s: %w", file, server, err)
	}
	if strings.Contains(dir, "'") {
		return fmt.Errorf("%s: dir of %s must not contain '", file, server)
	}
	return nil
}

// checkShellLine checks a command that ciShell will carry; field names it.
func checkShellLine(file, server, field, command string) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("%s: %s of %s is empty", file, field, server)
	}
	if strings.ContainsFunc(command, unsafeInQuotes) {
		return fmt.Errorf("%s: %s of %s must be one line without \" $ ` \\ %% ! or curly quotes; put it in a script in the repository and run that, for example sh scripts/ci.sh", file, field, server)
	}
	return nil
}

// checkRunTimeout fills in the default and checks the range.
func checkRunTimeout(file, server string, sec *int) error {
	if *sec == 0 {
		*sec = ciDefaultTimeout
	}
	if *sec < 1 || *sec > ciMaxTimeout {
		return fmt.Errorf("%s: timeoutSec of %s must be 1 to %d", file, server, ciMaxTimeout)
	}
	return nil
}

// loadCI reads server's entry of <root>/.sshgate-ci.json and checks it.
func loadCI(root, server string) (c ciConfig, err error) {
	if c, err = loadEntry[ciConfig](root, ciFile, ciExample, server); err == nil {
		err = cmp.Or(checkRepoDir(ciFile, server, c.Dir), checkShellLine(ciFile, server, "command", c.Command), checkRunTimeout(ciFile, server, &c.TimeoutSec))
	}
	return c, err
}

type checkoutPlan struct {
	Dest    string // SFTP folder the bundle is uploaded into
	Name    string // the bundle's file name
	Command string // puts the folder at the commit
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

// planCheckout is the checkout of run-ci (kind "ci") and dev-up ("dev"). The
// folder is made with a plain mkdir, which fails when it exists, and marked
// with the kind; a folder without that mark is therefore never overwritten,
// and a CI run cannot change files under a running Stack.
// A CI folder is forced to the commit and cleaned; its ignored files (build
// caches) survive. A Stack's folder holds data: a .env filled in there, a
// container's database. So git refuses, naming the files, rather than
// overwrite one that differs or is not tracked.
// shortcut: nothing stops two runs in one folder at once, the second would
// change files under the first; add a lock in the folder when that happens.
func planCheckout(kind, dir, branch, commit string) checkoutPlan {
	r, dest, name := gitPath(dir), path.Dir(dir), "."+path.Base(dir)+".sshgate-"+kind+".bundle"
	marker := "'" + r + "/.git/sshgate-" + kind + "'"
	force, clean := "--no-overwrite-ignore", ""
	if kind == "ci" {
		force, clean = "-f", " && git clean -q -ffd"
	}
	return checkoutPlan{Dest: dest, Name: name,
		Command: ciShell(dir, `{ test -f `+marker+` || { mkdir '`+r+`' && git init -q '`+r+`' && git -C '`+r+`' config core.autocrlf false && touch `+marker+`; }; } && `+
			`cd '`+r+`' && git fetch -q --no-tags '`+gitPath(dest)+"/"+name+`' refs/heads/`+branch+` && git checkout -q `+force+` --detach `+commit+clean)}
}

// runIn is the command line that runs command under sh in dir.
func runIn(dir, command string) string {
	return ciShell(dir, `cd '`+gitPath(dir)+`' || exit 1; `+command)
}

// checkout puts dir on the server at the branch's commit: one upload, one exec
// (steps 1 and 2). step makes a step's description; failed starts the error
// text. A nil result means it is there.
func (d bridgeDoor) checkout(ctx context.Context, req *mcp.CallToolRequest, server, branch, kind, dir string, step func(n int) string, failed string) (gitBundle, *mcp.CallToolResult) {
	wd, err := os.Getwd()
	if err != nil {
		return gitBundle{}, textErr("cannot read the project folder: " + err.Error())
	}
	b, cleanup, err := makeBundle(ctx, wd, branch, planCheckout(kind, dir, "", "").Name)
	if err != nil {
		return b, textErr(err.Error())
	}
	defer cleanup()
	plan, hint := planCheckout(kind, dir, b.Branch, b.Commit), ""
	if kind == "dev" {
		hint = "; if git names files above, they were changed or made on the server and are never overwritten: ask the user what to do with them"
	}
	if r := d.sendBundle(ctx, req, server, wd, b, plan.Dest, step(1), 600); r != nil {
		return b, r
	}
	out, r := d.exec(ctx, req, server, plan.Command, step(2), 600)
	if r != nil {
		return b, r
	}
	if out.Stdout == SentToTabText {
		return b, textErr(failed + ": the checkout was sent to the human's terminal")
	}
	if out.ExitCode != 0 {
		return b, textErr(failed + ": the checkout failed\n" + layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted) +
			"\nhint: it only uses a folder it made itself; if " + dir + " already exists, name another dir in .sshgate-" + kind + ".json" + hint)
	}
	return b, nil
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
	step := func(n int) string { return fmt.Sprintf("run-ci %d/3: %s", n, in.Description) }
	b, r := d.checkout(ctx, req, in.Server, in.Branch, "ci", c.Dir, step, "CI did not run")
	if r != nil {
		return r
	}
	out, r := d.exec(ctx, req, in.Server, runIn(c.Dir, c.Command), step(3), c.TimeoutSec)
	if r != nil {
		return r
	}
	if out.Stdout == SentToTabText {
		return textErr("no CI result: the command was sent to the human's terminal")
	}
	return textOK(layoutCI(in.Server, b, out))
}
