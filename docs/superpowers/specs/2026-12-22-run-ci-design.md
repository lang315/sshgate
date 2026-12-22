# sshgate: `run-ci`, a project's CI command on a chosen server — Design

Date: 2026-12-22
Status: Approved in chat 2026-12-22 (three question rounds).

## Goal

An AI agent runs the project's CI command on one saved server, against the committed state of one branch, and gets a pass or fail it can trust. No git hosting, GitHub login or CI runner on the server.

## Decisions

| Question | Chosen | Not chosen |
|---|---|---|
| What "run CI" means | The server is the CI machine | A GitHub Actions self-hosted runner (takes jobs from outside sshgate's approvals); triggering a GitHub workflow |
| Who starts it | The AI, with an MCP tool | A button in the app (the app does not know the project; possible later) |
| Servers per run | One | A matrix with a joint result (the agent can call the tool once per server) |
| Where the command lives | `.sshgate-ci.json` in the project folder, per server | An argument of each call; replaying `.github/workflows` |
| Which code | A CI-only folder put at exactly the commit; ignored files stay | The server's own checkout; a new clone per run |
| Long runs | The hub's exec cap goes from 600 to 3600 s | A background job with polling |
| Approvals | One card per step: upload, checkout, command | One card for the run (a new hub request type; rejected for `git-push` too, since the card would show a summary and not the commands) |
| Shell | `sh` on every OS: `sh -c` on Linux and macOS, a one-off git alias on Windows, where `sh` is not on PATH | The server's own shell (`a; b` in PowerShell 5.1 can pass when `a` failed) |
| Config in git | Gitignored in this public repository | Committed |

## Behaviour

1. Read and check the server's entry: `dir` (SFTP form, not directly in a root folder, no `'`), `command` (one line, nothing that is special inside double quotes in sh, PowerShell or cmd), `timeoutSec`. Unknown fields are refused. Nothing reaches the hub before this passes.
2. Bundle the branch as `git-push` does and upload it beside `dir`.
3. Checkout, one exec. A missing `dir` is made with plain `mkdir` and marked with `.git/sshgate-ci`; an existing folder without the marker makes `mkdir` fail, so a real checkout named by mistake is never cleaned. Then fetch, `checkout -f --detach <commit>`, `clean -ffd`.
4. The command, one exec with the entry's timeout.

The answer starts with `CI passed` or `CI failed`, the commit and the run time (`durationMs`, new in the hub's exec answer; absent from an older hub). A failed command is a normal result. A denied step, a failed checkout, a timeout, and Send to tab are tool errors: Send to tab answers exit code 0 for a command that did not run here, so it must not read as a pass.

The agent can edit `.sshgate-ci.json`. That adds no power: each command is on its card, and `exec` already takes any command.

## After review (2026-12-22)

- Linux and macOS use `sh -c`, not the git alias: its `!` is history expansion in an interactive bash or zsh (Send to tab) and always in csh.
- The Windows alias unsets `GIT_DIR`, which git sets for an alias when the login folder is a repository with a separate git dir.
- An approved exec holds the idle lock off for 10 minutes only, as before the cap was raised. The command still finishes after the lock.
- Waiting for the shared su shell ends at the command's own timeout or cancel.
- No SSH keepalive was added for execs: Go's dialer already sends TCP keepalives every 15 s.

## Known limits

- A dropped connection ends the run; run it again.
- Two runs in one folder at once mix. There is no lock.
- Output is cut to 64 KiB per stream, head and tail kept.
- No submodules or LFS objects.

## Checked on a real server

2026-12-22, buildpc (Windows, PowerShell 5.1, git 2.56), dev bridge through the installed app, host under auto-allow: a first run made the folder and passed (`go vet` and two test packages); a failing first step stopped the `&&` chain and read as `CI failed`; a folder `run-ci` did not make was refused. Unchecked: `cmd.exe` as DefaultShell, a command longer than 600 s (needs an app with this hub), and the approval (non-auto) path, covered only by tests.
