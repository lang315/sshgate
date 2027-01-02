package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lang315/sshgate/internal/config"
	"github.com/lang315/sshgate/internal/rpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	hubDownMsg    = "Open the app to approve commands"
	hubCrashedMsg = "App closed or crashed"
	hubNoStdinMsg = "The running sshgate app is older than this bridge and does not support stdin; restart the app"
)

type bridgeExecInput struct {
	Server      string `json:"server" jsonschema:"connection name from list-servers"`
	Command     string `json:"command" jsonschema:"shell command to execute; requires human approval in the app"`
	Description string `json:"description,omitempty" jsonschema:"one sentence on what the command does and why; shown to the approver next to the command (marked unverified) and recorded in the audit log, never executed; at most 500 bytes, no control characters"`
	TimeoutSec  int    `json:"timeoutSec,omitempty" jsonschema:"execution timeout in seconds, 1-3600, default 60"`
	Stdin       string `json:"stdin,omitempty" jsonschema:"text piped to the command's standard input, shown in full to the approver and recorded in the audit log; use it to write files (cat > path) or apply a unified diff (git apply); at most 256 KiB; newlines, tabs and carriage returns allowed, other control characters rejected"`
}

// bridgeSudoInput is sudo-exec's input: no stdin, since sudo -S reads the
// password from stdin.
type bridgeSudoInput struct {
	Server      string `json:"server" jsonschema:"connection name from list-servers"`
	Command     string `json:"command" jsonschema:"shell command to execute; requires human approval in the app"`
	Description string `json:"description,omitempty" jsonschema:"one sentence on what the command does and why; shown to the approver next to the command (marked unverified) and recorded in the audit log, never executed; at most 500 bytes, no control characters"`
	TimeoutSec  int    `json:"timeoutSec,omitempty" jsonschema:"execution timeout in seconds, 1-3600, default 60"`
}

// execOut is the MCP door's answer to exec, sudoExec and execStdin.
type execOut struct {
	ExitCode   int            `json:"exitCode"`
	Stdout     string         `json:"stdout"`
	Stderr     string         `json:"stderr"`
	Redacted   map[string]int `json:"redacted"`
	DurationMs int64          `json:"durationMs"`
}

func clientName(req *mcp.CallToolRequest) string {
	if req != nil && req.Session != nil {
		if ip := req.Session.InitializeParams(); ip != nil && ip.ClientInfo != nil {
			return ip.ClientInfo.Name
		}
	}
	return "unknown"
}

func randID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// hubCallErr classifies a failed hub RPC. An *rpc.Error is the hub's own
// policy text (denied, locked, not found, ...) and must reach the AI
// verbatim. Anything else is a transport failure — a dropped connection, a
// crashed hub mid-request — whose raw text (e.g. "io: read/write on closed
// pipe") must never reach the AI; the underlying error is logged to stderr
// instead.
func hubCallErr(err error) *mcp.CallToolResult {
	var rpcErr *rpc.Error
	if errors.As(err, &rpcErr) {
		return textErr(rpcErr.Message)
	}
	fmt.Fprintln(os.Stderr, "sshgate bridge: hub transport error:", err)
	return textErr(hubCrashedMsg)
}

// callHub makes one door call with the progress ticker and cancel handling
// shared by every approval-gated tool. It returns nil on success (out is
// filled), else the result to hand the AI. noMethod, when set, is the text for
// a hub that does not know the method (-32601).
func callHub(ctx context.Context, req *mcp.CallToolRequest, c *rpc.Client, method string, params map[string]any, out any, noMethod string) *mcp.CallToolResult {
	// Progress notifications keep MCP clients that reset their timeout on
	// progress alive while the human decides. The ticker goroutine is joined
	// (not just signalled) right after c.Call returns, so it never leaks and
	// never fires once the call has finished.
	var notifying atomic.Bool
	notifying.Store(true)
	stop, done := make(chan struct{}), make(chan struct{})
	if tok := req.Params.GetProgressToken(); tok != nil && req.Session != nil {
		go func() {
			defer close(done)
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-t.C:
					if notifying.Load() {
						_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: tok, Message: "waiting for approval in the app"})
					}
				case <-stop:
					return
				}
			}
		}()
	} else {
		close(done)
	}

	callErr := c.Call(ctx, method, params, out)
	notifying.Store(false)
	close(stop)
	<-done // ticker goroutine has fully exited before we proceed

	if ctx.Err() != nil {
		// Client cancelled while we were waiting: withdraw the pending
		// request from the hub before returning.
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		id, _ := params["requestId"].(string)
		_ = c.Call(cctx, "cancel", map[string]string{"requestId": id}, nil)
		return textErr("cancelled by client")
	}
	var rpcErr *rpc.Error
	if noMethod != "" && errors.As(callErr, &rpcErr) && rpcErr.Code == -32601 {
		return textErr(noMethod)
	}
	if callErr != nil {
		return hubCallErr(callErr)
	}
	return nil
}

type bridgeUploadInput struct {
	Server      string   `json:"server" jsonschema:"connection name from list-servers"`
	Local       []string `json:"local" jsonschema:"files or folders to send, relative to your project folder (the working directory this tool runs in); at most 100"`
	Remote      string   `json:"remote" jsonschema:"existing remote folder to copy into, absolute path"`
	Overwrite   bool     `json:"overwrite,omitempty" jsonschema:"replace remote files that already exist; default false skips them"`
	Description string   `json:"description,omitempty" jsonschema:"one sentence on what the transfer is for; shown to the approver and recorded in the audit log; at most 500 bytes"`
	TimeoutSec  int      `json:"timeoutSec,omitempty" jsonschema:"transfer timeout in seconds, 1-3600, default 600"`
}

type bridgeDownloadInput struct {
	Server      string   `json:"server" jsonschema:"connection name from list-servers"`
	Remote      []string `json:"remote" jsonschema:"remote files or folders to fetch, absolute paths; at most 100"`
	Local       string   `json:"local" jsonschema:"existing folder to copy into, relative to your project folder; . is the project folder itself"`
	Overwrite   bool     `json:"overwrite,omitempty" jsonschema:"replace local files that already exist; default false skips them"`
	Description string   `json:"description,omitempty" jsonschema:"one sentence on what the transfer is for; shown to the approver and recorded in the audit log; at most 500 bytes"`
	TimeoutSec  int      `json:"timeoutSec,omitempty" jsonschema:"transfer timeout in seconds, 1-3600, default 600"`
}

type bridgeSecretsInput struct {
	Server      string   `json:"server" jsonschema:"connection name from list-servers"`
	Path        string   `json:"path" jsonschema:".env-style file (KEY=value lines) on the server, absolute path, created when missing; not a symlink"`
	Keys        []string `json:"keys" jsonschema:"names of the keys to ask for, 1 to 20, such as PAY_PRIVATE_KEY; names only, never values"`
	Description string   `json:"description,omitempty" jsonschema:"one sentence on what the secrets are for and where the user finds them; shown to the user (marked unverified) and recorded in the audit log; at most 500 bytes"`
}

type transferRefusal struct {
	Path  string         `json:"path"`
	Kinds map[string]int `json:"kinds"`
}

type transferOut struct {
	Files        int               `json:"files"`
	Bytes        int64             `json:"bytes"`
	Skipped      int               `json:"skipped"`
	SkippedNames []string          `json:"skippedNames"`
	Refused      []transferRefusal `json:"refused"`
	RefusedCount int               `json:"refusedCount"`
	Errors       []string          `json:"errors"`
	ErrorCount   int               `json:"errorCount"`
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// layoutTransfer is what the AI reads after a transfer ran.
func layoutTransfer(op string, r transferOut) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%sed %d %s, %d bytes\n", op, r.Files, plural(r.Files, "file", "files"), r.Bytes)
	if r.Skipped > 0 {
		fmt.Fprintf(&b, "skipped %d existing %s (not overwritten): %s\n", r.Skipped, plural(r.Skipped, "file", "files"), strings.Join(r.SkippedNames, ", "))
	}
	if r.RefusedCount > 0 {
		fmt.Fprintf(&b, "refused %d %s holding a recognised secret (not saved):\n", r.RefusedCount, plural(r.RefusedCount, "file", "files"))
		for _, f := range r.Refused {
			var kinds []string
			for _, k := range config.RedactKinds {
				if n := f.Kinds[k]; n > 0 {
					kinds = append(kinds, fmt.Sprintf("%s ×%d", k, n))
				}
			}
			fmt.Fprintf(&b, "  %s (%s)\n", f.Path, strings.Join(kinds, ", "))
		}
	}
	if r.ErrorCount > 0 {
		fmt.Fprintf(&b, "%d %s:\n", r.ErrorCount, plural(r.ErrorCount, "error", "errors"))
		for _, e := range r.Errors {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	return b.String()
}

const transferOld = "The running sshgate app is older than this bridge and does not support file transfer; restart the app"

const secretsOld = "The running sshgate app is older than this bridge and does not support request-secrets; restart the app"

// bridgeDoor makes door calls, each on a fresh connection.
type bridgeDoor struct {
	dial func(ctx context.Context) (net.Conn, error)
}

func (d bridgeDoor) with(ctx context.Context, fn func(c *rpc.Client) (*mcp.CallToolResult, error)) (*mcp.CallToolResult, error) {
	conn, err := d.dial(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sshgate bridge: dial hub:", err)
		return textErr(hubDownMsg), nil
	}
	defer conn.Close()
	return fn(rpc.NewClient(conn, conn, nil))
}

// sendBundle uploads b, a file under root, into dest; nil means it arrived.
func (d bridgeDoor) sendBundle(ctx context.Context, req *mcp.CallToolRequest, server, root string, b gitBundle, dest, description string, timeoutSec int) *mcp.CallToolResult {
	res, _ := d.with(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
		var out transferOut
		if r := callHub(ctx, req, c, "upload", map[string]any{"requestId": randID(), "client": clientName(req), "server": server,
			"root": root, "local": []string{b.Rel}, "remote": []string{dest}, "overwrite": true,
			"description": description, "timeoutSec": timeoutSec}, &out, transferOld); r != nil {
			return r, nil
		}
		if out.Files != 1 || out.ErrorCount != 0 {
			return textErr(layoutTransfer("upload", out)), nil
		}
		return nil, nil
	})
	return res
}

// exec runs one command; a nil result means it ran and out is filled. Send to
// tab, which the hub answers with exit code 0, is an error here: nothing ran.
func (d bridgeDoor) exec(ctx context.Context, req *mcp.CallToolRequest, server, command, description string, timeoutSec int) (out execOut, res *mcp.CallToolResult) {
	res, _ = d.with(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
		return callHub(ctx, req, c, "exec", map[string]any{"requestId": randID(), "client": clientName(req), "server": server,
			"command": command, "description": description, "timeoutSec": timeoutSec}, &out, ""), nil
	})
	if res == nil && out.Stdout == SentToTabText {
		res = textErr(fmt.Sprintf("no result: %q was sent to the human's terminal instead of running here; ask the user what happened", description))
	}
	return out, res
}

// bridgeInstructions is the guide a client gets when it connects, before it
// loads any tool. Only what spans tools goes here; the rest is in each tool's
// description. Claude Code cuts it at 4096 characters. It is advice to the AI,
// not policy, and names no saved server: list-servers decides what is visible.
const bridgeInstructions = "sshgate runs commands and moves files on the user's saved SSH servers. Use it instead of ssh or scp in a local shell.\n" +
	"Start with list-servers (no approval needed) and use the names it returns.\n" +
	"Pick the tool: exec for a command, sudo-exec for root, upload and download for files, git-push to put a branch on a server, run-ci to test a branch there.\n" +
	"To run a project's services on another machine and use them here as localhost ports: dev-up, and dev-down when done.\n" +
	"Never ask for a password or key in chat: request-secrets has the user type it in the app and writes it to a .env-style file on the server.\n" +
	"Unless a server has auto-allow on, a human approves each step: combine related steps into one command and fill in `description`.\n" +
	"If a request is denied, do not retry it or work around it; ask the user.\n" +
	"The output `" + SentToTabText + "` means there is no result here, even with exit code 0; ask the user what happened.\n" +
	"`[REDACTED:<kind>]` and `***` are masked values; never write them back to a file."

// BuildBridgeServer forwards the AI tools to the hub's MCP door over a
// connection dial supplies. The bridge holds no secrets and no policy; the hub
// is the single policy point. Each door call dials fresh, so the bridge itself
// is stateless. git-push, run-ci and dev-up are the tools with local work: read-only
// git plus git bundle create into a temporary folder they remove, then ordinary
// uploads and execs the hub decides and audits.
func BuildBridgeServer(dial func(ctx context.Context) (net.Conn, error)) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "sshgate", Version: Version}, &mcp.ServerOptions{Instructions: bridgeInstructions})

	door := bridgeDoor{dial}
	withHub := door.with

	execTool := func(method string) func(context.Context, *mcp.CallToolRequest, bridgeExecInput) (*mcp.CallToolResult, any, error) {
		return func(ctx context.Context, req *mcp.CallToolRequest, in bridgeExecInput) (*mcp.CallToolResult, any, error) {
			res, err := withHub(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
				id := randID()
				params := map[string]any{
					"requestId": id, "client": clientName(req), "server": in.Server,
					"command": in.Command, "description": in.Description, "timeoutSec": in.TimeoutSec,
				}
				// Stdin goes on its own door method: a hub that predates it
				// answers "method not found" rather than dropping the field
				// and running the command without its stdin.
				method := method
				if in.Stdin != "" {
					method, params["stdin"] = "execStdin", in.Stdin
				}

				var out execOut
				noMethod := ""
				if method == "execStdin" {
					noMethod = hubNoStdinMsg
				}
				if r := callHub(ctx, req, c, method, params, &out, noMethod); r != nil {
					return r, nil
				}
				// The hub already redacted and capped each stream and
				// counted what it masked; lay out the text as-is, no
				// reprocessing (double-capping would corrupt an in-flight
				// "[truncated N bytes]" marker).
				return textOK(layoutExec(out.ExitCode, out.Stdout, out.Stderr, out.Redacted)), nil
			})
			return res, nil, err
		}
	}

	mcp.AddTool(s, &mcp.Tool{Name: "exec", Description: "Run a shell command on a saved SSH server through the sshgate desktop app. " +
		"Each call waits until a human approves or denies it in the app; after 5 minutes without a decision it fails as expired, so combine related steps into one command. " +
		"Each call runs in a fresh non-interactive shell: the working directory, environment variables and activated virtualenvs do not carry over, and ~/.bashrc is usually not read. " +
		"The shell depends on the server's OS. Linux and macOS: sh or bash; write `cd /app && ./run.sh` as one command. " +
		"Windows (OpenSSH): cmd.exe or Windows PowerShell 5.1, whichever the server's admin set; a remote path like `/C:/...` from upload, download or git-push, or `C:\\` in output, means Windows. " +
		"In PowerShell 5.1 `&&`, `cat > file` and `/dev/null` do not work: join steps with `;` and check `$LASTEXITCODE`; any failing program reports exit code 1 there. On a Windows server use upload to write a file. " +
		"(On a server configured with a su password, commands run as root inside one persistent root shell instead.) " +
		"The result is `exit code:` followed by `stdout:` and `stderr:` sections; a non-zero exit code is a normal result, not a tool error. Each stream is capped at 64 KiB (the middle is cut). Saved secrets are masked, and values that look like secrets (keys, passwords, tokens) are masked too, as `[REDACTED:<kind>]`, with a final `note:` line saying how many; there is no way to get them unmasked. " +
		"On Linux and macOS, to write a file, pass its content as `stdin` with `cat > path`; to edit one, pass a unified diff as `stdin` with `git apply` (or `patch -p1`). Never write back output that contained masked values (`***` or `[REDACTED:…]`): the file would be corrupted. `stdin` is not available on servers configured with a su password. " +
		"The call fails if the app is closed, no vault exists yet, the vault is locked, the server is not visible to AI or has no pinned host key, the human denies it, or 5 requests are already waiting."}, execTool("exec"))
	sudoExec := execTool("sudoExec")
	mcp.AddTool(s, &mcp.Tool{Name: "sudo-exec", Description: "Run a shell command with sudo on a saved SSH server through the sshgate desktop app. " +
		"The command runs as `sudo -S` with the server's saved sudo password, or as `sudo -n` when none is saved (which fails if sudo asks for a password). " +
		"Linux and macOS only. Approval, fresh-shell, output and failure rules are the same as exec."},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeSudoInput) (*mcp.CallToolResult, any, error) {
			return sudoExec(ctx, req, bridgeExecInput{Server: in.Server, Command: in.Command, Description: in.Description, TimeoutSec: in.TimeoutSec})
		})
	transfer := func(ctx context.Context, req *mcp.CallToolRequest, op, server, description string, overwrite bool, timeoutSec int, paths map[string]any) (*mcp.CallToolResult, any, error) {
		wd, err := os.Getwd()
		if err != nil {
			return textErr("cannot read the project folder: " + err.Error()), nil, nil
		}
		res, err := withHub(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
			params := map[string]any{"requestId": randID(), "client": clientName(req), "server": server, "root": wd,
				"overwrite": overwrite, "description": description, "timeoutSec": timeoutSec}
			for k, v := range paths {
				params[k] = v
			}
			var out transferOut
			if r := callHub(ctx, req, c, op, params, &out, transferOld); r != nil {
				return r, nil
			}
			return textOK(layoutTransfer(op, out)), nil
		})
		return res, nil, err
	}
	mcp.AddTool(s, &mcp.Tool{Name: "upload", Description: "Copy files or folders from your project folder (this tool's working directory) into an existing folder on a saved SSH server, through the sshgate desktop app. Binary files and folders are fine. Each call waits for a human to approve it, unless the server has auto-allow on. Existing remote files are skipped unless overwrite is true. Symlinks you name are refused; symlinks inside folders are skipped. Not available on servers configured with a su password. Remote paths on a Windows server look like `/C:/Users/me/app`. For a small text file on Linux or macOS, exec with stdin (`cat > path`) also works."},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeUploadInput) (*mcp.CallToolResult, any, error) {
			return transfer(ctx, req, "upload", in.Server, in.Description, in.Overwrite, in.TimeoutSec,
				map[string]any{"local": in.Local, "remote": []string{in.Remote}})
		})
	mcp.AddTool(s, &mcp.Tool{Name: "download", Description: "Copy files or folders from a saved SSH server into an existing folder inside your project folder, through the sshgate desktop app. Approval, auto-allow and overwrite rules are as for upload. Each downloaded file is checked for recognised secrets (private keys, passwords, tokens, the server's saved secrets); a file holding one is not saved and is listed as refused with its kinds. Not available on servers configured with a su password."},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeDownloadInput) (*mcp.CallToolResult, any, error) {
			return transfer(ctx, req, "download", in.Server, in.Description, in.Overwrite, in.TimeoutSec,
				map[string]any{"remote": in.Remote, "local": []string{in.Local}})
		})
	mcp.AddTool(s, &mcp.Tool{Name: "request-secrets", Description: "Ask the user for secrets (API keys, passwords, tokens) and have sshgate write them into a .env-style file on a saved SSH server. " +
		"Use this instead of asking for secrets in chat or telling the user to edit the file: the user types the values into the sshgate desktop app, and you get back only the names of the keys written. " +
		"Do not read the values back afterwards. A running app usually needs a restart before it sees them. " +
		"Each call names one server and one file and always waits for the user, up to 15 minutes; auto-allow never answers it. " +
		"A key already in the file gets its new value in place; other keys are added at the end; a missing file is created with mode 0600 (its folder must exist). " +
		"A value with characters other than letters, digits and _-./:@%+=, is written in single quotes, and one holding a single quote or a line break cannot be written. " +
		"The login user must be able to write the file (no sudo). Not available on servers configured with a su password."},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeSecretsInput) (*mcp.CallToolResult, any, error) {
			res, err := withHub(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
				var out struct {
					Added    []string `json:"added"`
					Replaced []string `json:"replaced"`
					Created  bool     `json:"created"`
				}
				if r := callHub(ctx, req, c, "requestSecrets", map[string]any{"requestId": randID(), "client": clientName(req), "server": in.Server,
					"path": in.Path, "keys": in.Keys, "description": in.Description}, &out, secretsOld); r != nil {
					return r, nil
				}
				n := len(out.Added) + len(out.Replaced)
				text := fmt.Sprintf("wrote %d %s to %s\n", n, plural(n, "key", "keys"), in.Path)
				if len(out.Added) > 0 {
					text += "added: " + strings.Join(out.Added, ", ") + "\n"
				}
				if len(out.Replaced) > 0 {
					text += "replaced: " + strings.Join(out.Replaced, ", ") + "\n"
				}
				if out.Created {
					text += "created the file (mode 0600)\n"
				}
				return textOK(text), nil
			})
			return res, nil, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "git-push", Description: gitPushDescription},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeGitPushInput) (*mcp.CallToolResult, any, error) {
			if in.TimeoutSec == 0 {
				in.TimeoutSec = 600
			}
			if in.TimeoutSec < 1 || in.TimeoutSec > 600 {
				return textErr("timeoutSec must be 1 to 600"), nil, nil
			}
			if err := checkGitRemote(in.Remote, in.Create); err != nil {
				return textErr(err.Error()), nil, nil
			}
			wd, err := os.Getwd()
			if err != nil {
				return textErr("cannot read the project folder: " + err.Error()), nil, nil
			}
			b, cleanup, err := makeBundle(ctx, wd, in.Branch, planGitPush(in.Remote, "", in.Create).Name)
			if err != nil {
				return textErr(err.Error()), nil, nil
			}
			defer cleanup()
			plan := planGitPush(in.Remote, b.Branch, in.Create)
			if r := door.sendBundle(ctx, req, in.Server, wd, b, plan.Dest, "git-push 1/2: "+in.Description, in.TimeoutSec); r != nil {
				return r, nil, nil
			}
			out, r := door.exec(ctx, req, in.Server, plan.Command, "git-push 2/2: "+in.Description, in.TimeoutSec)
			if r != nil {
				return r, nil, nil
			}
			return textOK(layoutGitPush(in.Server, plan, b, in.Remote, in.Create, out)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "run-ci", Description: runCIDescription},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeRunCIInput) (*mcp.CallToolResult, any, error) {
			return door.runCI(ctx, req, in), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "dev-up", Description: devUpDescription},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeDevUpInput) (*mcp.CallToolResult, any, error) {
			return door.devUp(ctx, req, in), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "dev-down", Description: devDownDescription},
		func(ctx context.Context, req *mcp.CallToolRequest, in bridgeDevDownInput) (*mcp.CallToolResult, any, error) {
			return door.devDown(ctx, req, in), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "list-servers", Description: "List the saved SSH servers the user has made visible to AI, one per line as `- name (host)`, where host is the server's IP address or hostname; to find a server by its IP, match the host and use its name. " +
		"A server marked `[locked: unlock the app]` cannot run commands until the user unlocks the app. " +
		"Use these names as the `server` argument of every sshgate tool; servers the user has not made visible never appear. Needs no approval."},
		func(ctx context.Context, req *mcp.CallToolRequest, _ ListInput) (*mcp.CallToolResult, any, error) {
			res, err := withHub(ctx, func(c *rpc.Client) (*mcp.CallToolResult, error) {
				var list []struct {
					Name   string `json:"name"`
					Host   string `json:"host"`
					Locked bool   `json:"locked"`
				}
				if err := c.Call(ctx, "listServers", nil, &list); err != nil {
					return hubCallErr(err), nil
				}
				if len(list) == 0 {
					return textOK("(no servers are visible to AI; enable 'Visible to AI' on a server in the app)"), nil
				}
				var b strings.Builder
				for _, entry := range list {
					lock := ""
					if entry.Locked {
						lock = " [locked: unlock the app]"
					}
					fmt.Fprintf(&b, "- %s (%s)%s\n", entry.Name, entry.Host, lock)
				}
				return textOK(b.String()), nil
			})
			return res, nil, err
		})
	return s
}
