# sshgate

## What this is

`sshgate`: a single Go binary, three modes. `sshgate --host=...` is a standalone MCP stdio server exposing `exec`, `sudo-exec`, and `list-servers` over one CLI-configured connection; it never touches the on-disk vault. Without `--host`, `sshgate` is a stateless bridge that forwards those three tools plus `upload`, `download` and `request-secrets` (six), and offers `git-push`, `run-ci`, `dev-up` and `dev-down` built on `upload`, `exec` and the hub's `openPorts`/`closePorts`, over stdio to `sshgate hub`, a separate process that owns the vault, the SSH connections, and an approval `broker` that blocks every AI-issued command on a human decision by default, unless the AI-issued command's host has an auto-allow grant (plain exec by default, or sudo-exec and root hosts with a per-host opt-in); the native mygo app in `app/` is the UI-door client, on macOS only (installed in `/Applications`); Windows and Linux have no desktop app (plan `2026-11-02-retire-electron.md`); `sshgate hub --cli` is a terminal stand-in for the same role, for headless use. `sshgate inbound <name>` is the forced command of an Inbound SSH `authorized_keys` line, run by sshd and never by hand. `sshgate web` only fails with a pointer to the app; there is no browser config UI.

## Commands

```bash
go build -o sshgate ./cmd/sshgate        # binary is gitignored
go test -short ./...                     # unit tests only; skips SSH integration tests
go test ./...                            # also runs the internal/sshx and internal/files integration tests (needs Docker, via testcontainers)
go test -race ./...                      # same, with the race detector; what CI runs (CI also runs `go test -race -short ./...` on windows-latest)
go test ./internal/sshx -run TestExecEcho -v   # single test
go vet ./...
go run ./cmd/sshgate hub --cli           # terminal approver; the bridge (no --host) needs a hub running to do anything
docker compose up                        # local openssh-server (test/secret on :2222) + sshgate against it
(cd app && ../scripts/build-ghostty-vt.sh build/natives && ./scripts/package-mac.sh)   # macOS: the mygo app, app/out/sshgate.app (about 25 MB), ad-hoc signed: `mygo build` is not used (it ships egoist's prebuilt libghostty-vt and cannot embed the hash of ours); the script builds the app with `-tags mygo_noinspector -X github.com/egoist/mygo.production=1 -X main.ghosttySHA=<hash of build/natives/libghostty-vt.dylib>`, `sshgate` (version from app/mygo.json via -X internal/mcpserver.Version), runs app/scripts/build-touchid.sh, puts all three and the icon into the bundle, and checks it (codesign, hashes, `sshgate --version`); it never launches the app; quit a running copy first (replacing a running bundle can crash it)
rm -rf /Applications/sshgate.app && ditto app/out/sshgate.app /Applications/sshgate.app   # install the mygo app (quit sshgate first)
(cd app && go test -race ./...)   # the mygo app's tests (`MYGO_GHOSTTY_VT=$PWD/build/natives/libghostty-vt.dylib` for the terminal ones); flow tests start a real hub and sshtestd
```

Opt-in live tests, the redaction goldens, the icon and Touch ID helper scripts, the dev SSH server (`sshtestd`), and how integration tests behave without Docker: `.claude/rules/dev-tests.md`.

## Architecture

`cmd/sshgate/main.go` routes on the first argument: `hub` goes to `runHub` (`hub.go`), `web` fails with a removal message, `version`/`--version` prints `sshgate <mcpserver.Version>` ("dev" unless set with `-ldflags -X`; it is also the version both MCP servers report), and anything else starts `runMCP` — standalone with `--host`, or a bridge to the hub without it. The hub reads the store at `~/.config/sshgate/servers.json`.

Each area has a rule file that loads by itself when Claude reads or edits a file it covers. Read it first when you inspect the area another way (Bash, grep, a subagent):
- the UI and MCP doors, the bridge, `git-push`, `run-ci`, `dev-up`, `dev-down`, `Hub.Unlock`: `.claude/rules/hub-doors.md`
- `Hub.Exec` order, the broker, redaction and the output cap: `.claude/rules/hub-exec.md`
- AI `upload`/`download` (`Hub.Transfer`): `.claude/rules/ai-transfer.md`
- `request-secrets` (`Hub.RequestSecrets`, `files.SetEnv`, `decide` with `values`): `.claude/rules/request-secrets.md`
- auto-allow grants, soft lock, the soft-lock limit: `.claude/rules/auto-allow.md`
- `vault.create`, `servers.save`/`delete`/`forgetHostKey`, `import.*`: `.claude/rules/host-writes.md`
- `servers.reveal` and the app's Show button: `.claude/rules/reveal.md`
- Touch ID unlock and the `sshgate-touchid` helper: `.claude/rules/touchid.md`
- `files.*` and transfer/delete jobs: `.claude/rules/files.md`
- `tunnels.*`: `.claude/rules/tunnels.md`
- `openPorts`, `closePorts`, Stack tunnels: `.claude/rules/stack-ports.md`
- `keys.*` and the Keychain view: `.claude/rules/keychain.md`
- `inbound.*`, `sshgate inbound`, the Inbound view: `.claude/rules/inbound.md`
- `audit.jsonl`, `audit.read`, `audit.appended`: `.claude/rules/audit.md`
- `mcpserver.Deps`, `Deps.Resolve`, the vault file and its crypto: `.claude/rules/config-store.md`
- `Registry`, `Manager`, auth, host keys: `.claude/rules/sshx.md`
- the `--host`-mode tool set: `.claude/rules/mcp-tools.md`
- the `app/` module: packages, packaging, view tests, background mode: `.claude/rules/app.md`
- opt-in live tests, redaction goldens, icon and helper scripts, `sshtestd`, Docker-less runs: `.claude/rules/dev-tests.md`

## Invariants

These hold across packages; the rule files above carry the detail.

- Every MCP exec goes through `broker.Submit` and blocks for a human decision (cap 5 pending, 5-minute expiry; 15 minutes for `request-secrets`), unless its host has an auto-allow grant (see `.claude/rules/auto-allow.md`); under soft lock a request that cannot run under a grant fails at once, unaudited, and never reaches the broker. `OnEvent` runs synchronously on the caller's goroutine with the broker's lock released, and `Decide` blocks until the matching "pending" event has gone out — a handler that calls `Decide` from inside its own "pending" callback deadlocks. No other auto-approval rules exist; do not add any without a spec change.
- `config.Update(path, masterKey, fn)` is the only store writer (hub, `RecordHostKey`): a package mutex plus `withFlock` (unix; mutex only elsewhere), then load (a missing file starts empty), check key and MAC for a KDF store (refused without a key), run `fn`, save. Nothing is written when `fn` fails, or when a key is given but the file has no KDF after `fn` (a vault stripped of its KDF is never re-signed; the hub's reload likewise refuses a file that lost its KDF).
- The master key is never read from an environment variable or file: `sshgate hub` gets it only from an explicit `unlock` call (the UI door's `unlock` method, or the CLI approver's `u` command). `--host` mode never touches the vault at all.
- Keep redaction (`config.Redactor`, then `config.RedactPatterns`) on every path that returns text to an AI client.
- Idle lock: every UI-door request except `status` counts as UI activity (`internal/hub/idle.go`, `uidoor.go`), as does a `term.write` with `user: true`, which the app sets only within `termconn.UserWindow` (1 s) of a real key, paste or input-method commit. So the app never polls `servers` or `pending` (or anything but `status`) and never calls the hub in response to `autoAllow.ran`, `autoAllow.off` or a timer: any of those would keep the vault unlocked forever.
- mygo pin: `app/go.mod` replaces `github.com/egoist/mygo` with the fork `github.com/lang315/mygo` at a pseudo-version (`go mod edit -replace github.com/egoist/mygo=github.com/lang315/mygo@<commit>`, then check API changes). `view/term.go` must keep `NoClipboardWrite: true`: the fork lets OSC 52 set the local clipboard otherwise (`TestHubNoClipboardWrite`).

## Conventions

- Security posture is intentional (fail closed, generic errors, redaction, no secret persistence outside the encrypted store). Commits (`fix: refuse corrupt config store...`, TOFU host keys) show the expected bar. Add a test when you change any of these paths.
- One exception to "no secret persistence outside the encrypted store": `touchid.json` holds the master password sealed to this Mac's Secure Enclave, behind Touch ID, opt-in (spec `2026-10-12-touchid-unlock-design.md`, Security). The app reads and writes it in `app/touchid`. Changing the master password, if a flow is ever added, must delete it.
- Design spec and implementation plan for the Go port are in `docs/superpowers/specs/` and `docs/superpowers/plans/`.

## Agent skills

### Issue tracker

Issues live in GitHub Issues of `lang315/sshgate` (gh CLI). See `docs/agents/issue-tracker.md`.

### Triage labels

The five default labels: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.
