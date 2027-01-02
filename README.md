<p align="center"><img src="app/icon/icon.png" width="128" height="128" alt="sshgate app icon: a shield holding a terminal prompt above a keyhole"></p>

# sshgate

**sshgate** lets an AI agent (Claude Code or any MCP client) run shell commands on your SSH servers, but only after you approve each command in a desktop app by default (see [Auto-allow](#auto-allow) for the one opt-in exception). It is one Go binary plus a desktop app:

- the **bridge** (`sshgate`), which your MCP client starts;
- the **hub** (`sshgate hub`), which holds an encrypted vault of saved servers, the SSH connections, and the approval queue;
- the **desktop app** (`app/`, macOS), a native Go app that runs the hub and gives you SSH terminal tabs next to the AI's pending requests. On Windows and Linux there is no desktop app; [`hub --cli`](#approving-without-the-app-hub---cli) approves from a terminal.

Every AI command is approved by a human by default. You may put one host on auto-allow (plain exec and file copies by default; root hosts and sudo-exec only when you opt in per host) for a set time, or until turned off; it is visible while on, audited, and stoppable at any time. The AI only sees servers you mark visible, and only connects to a server whose host key you have pinned.

sshgate started as a Go rewrite of [tufantunc/ssh-mcp](https://github.com/tufantunc/ssh-mcp) (MIT) and is now a separate project, not affiliated with or endorsed by it.

## Contents

- [How it works](#how-it-works)
- [Quick start](#quick-start)
- [The desktop app](#the-desktop-app)
- [Safety model](#safety-model)
- [Tools the AI gets](#tools-the-ai-gets)
- [Running a project's services on another machine](#running-a-projects-services-on-another-machine)
- [Approving without the app: `hub --cli`](#approving-without-the-app-hub---cli)
- [Standalone mode: `--host`](#standalone-mode---host)
- [Files and environment variables](#files-and-environment-variables)
- [Moving from the `ssh-mcp` name](#moving-from-the-ssh-mcp-name)
- [Development](#development)
- [License](#license)

## How it works

```
Claude Code ──stdio──▶ sshgate (bridge) ──per-user socket──▶ sshgate hub ──SSH──▶ your servers
                                                                  ▲
                                          desktop app ──stdio─────┘  (unlock, approve, terminals)
```

1. The AI calls `exec` through the bridge. The bridge holds no secrets and makes no decisions; it forwards the call to the hub over a socket only your user can open.
2. The hub checks that the server exists, is visible to AI, has a pinned host key, and that the vault is unlocked (a host on auto-allow also runs while the app is locked). Then it queues the request, unless the host is on [auto-allow](#auto-allow), in which case it runs at once.
3. The app shows the request: server, `user@host:port`, the exact command, and the AI's description (marked unverified). You **Deny**, **Allow**, or **Send to tab**.
4. On Allow, the hub runs the command over its cached SSH connection, masks every saved secret and every value that looks like a secret (private keys, passwords, tokens) in the output, caps each stream at 64 KiB, writes an audit record, and returns the result to the AI.

## Quick start

**Prerequisites:** macOS, Go (the version in `go.mod`), Xcode's `swiftc`, and an MCP client such as Claude Code.

1. Build and install the app (about 25 MB):

        cd app && ../scripts/build-ghostty-vt.sh build/natives && ./scripts/package-mac.sh
        rm -rf /Applications/sshgate.app && ditto out/sshgate.app /Applications/sshgate.app

   The first script builds the terminal library from Ghostty's sources with a Zig toolchain it downloads; the second writes `app/out/sshgate.app`. Quit sshgate before replacing an installed copy. The bundle carries its own `sshgate` binary (`sshgate.app/Contents/Resources/sshgate`), which your MCP client runs as the bridge (step 6); `sshgate --version` prints the version it was built with. The bundle is ad-hoc signed for your own machine only; it is not notarized.

   The icon is `app/icon/icon.icns`; `app/scripts/make-icon.sh` rebuilds it from `app/icon/icon-source.png` (needs python3 with Pillow; only after changing the image).

2. **Create your vault.** The first launch asks for a master password (at least 8 characters). It cannot be recovered; lose it and the vault cannot be opened.

3. **Add a host.** On the **Hosts** tab click **New host**: Address, optional Label (defaults to the address), port, User, and Password. `+ Key or agent` switches to key or agent authentication.

   Already use `ssh`? Click **Import from SSH config** instead. It lists the hosts in `~/.ssh/config` and pins each host key from your user known_hosts files (`UserKnownHostsFile`, normally `~/.ssh/known_hosts`), so the first connect asks nothing. Hosts behind `ProxyJump` or `ProxyCommand` are skipped. Passwords are not in `ssh_config`: add them in the editor afterwards.

4. **Connect once and trust the key.** Click the host card. The app shows the server's `SHA256:` fingerprint, its key type, and whether `~/.ssh/known_hosts` lists the same key. Check it, then click **Trust and connect** (mouse only; **Cancel** is the default). The key is now pinned.

5. **Let the AI see it.** Edit the host, open **AI access**, and turn on **Visible to AI**.

6. **Register the bridge** with Claude Code, with no flags, using the binary inside the bundle:

        claude mcp add --transport stdio sshgate -- /Applications/sshgate.app/Contents/Resources/sshgate

7. Ask Claude to run something on that host, then approve it in the app.

Keep the app running while the AI works (closing the window leaves it running in the menu bar). When the app is not running, every tool call fails with "Open the app to approve commands".

## The desktop app

- **Hosts** is the first tab: a searchable grid of host cards. Click a card to open a terminal. Chips along the bottom of a card mark servers visible to **AI**, servers with a **New key** (not pinned yet), running tunnels, and an auto-allow grant (**Auto 42m**, **Auto ∞**, **Auto paused**); the Files, Tunnels, Edit and Delete buttons sit beside them. The footer shows the vault file's path; copying that file is your backup.
- **Terminal tabs** open from a host card. They keep their SSH sessions when the vault locks, and offer **Reconnect** if the hub restarts.
- **Files** opens an SFTP browser tab from a host card: list, upload and download files or whole folders (or drop them from Finder), make folders, rename, and recursive delete. Everything runs as the host's login user, and every change and transfer is audited.
- **Tunnels** opens a tab per host for SSH port forwards, saved with the host in the vault: **Local** (a port on this machine reaches a host and port as seen from the server), **Remote** (a port on the server reaches one on this machine), and **Dynamic** (a SOCKS5 proxy here; connections leave from the server). Local listeners bind to loopback only. Tunnels keep running while the vault is locked and stop when the host is edited. When the connection drops, a tunnel reconnects by itself; if the vault is locked by then, it waits for you to unlock. A tunnel does not start on a local port another program already uses. Every start and stop is audited. The AI cannot see or start the tunnels you save. It can ask to open ports of a server for a project (see [Running a project's services on another machine](#running-a-projects-services-on-another-machine)): you allow or deny each request in the app, auto-allow never answers one, and the open ports show here with the project's folder and a **Stop** button.
- **Audit** is the second fixed tab, after Hosts: the audit log (`audit.jsonl`) newest first, with every AI request and its outcome, auto-allowed runs, host and auto-allow changes, file operations, and tunnels. It is a table grouped under one heading per day (Today, Yesterday, then the date), with columns for time, kind (Exec, Config, File, Tunnel), host, result, the command or change, and the exit code and notes. Rows are striped; an AI request that was denied or ended in an error is tinted red, and a non-zero exit code is amber. Filter by host, by the **Exec**, **Auto**, **Denied**, **Config**, **Files** and **Tunnels** chips (several on shows all of them), or by text; click a row for the full command, the AI's description, and the raw record. It shows 200 records at a time; **Load older** goes further back, to the start of the file. New records appear while the tab is open. It needs an unlocked vault, forgets what it showed when the vault locks, and changes nothing; the footer shows the file's path and how many malformed lines it skipped in the records loaded so far.
- **AI requests** is a column on the right. It opens itself when a request arrives and closes only when you close it; closing it never denies or drops a request, and the **AI** button in the tab bar turns amber while requests wait.
  - **Deny** is the default: Enter in the reason field denies, and the reason goes back to the AI.
  - **Allow** and **Send to tab** need a mouse click and stay disabled for 500 ms after anything in the list changes or scrolls, so nothing is clickable the instant it moves under your cursor.
  - **Send to tab** pastes the command into your own terminal for that server instead of running it.
  - A **SECRETS** request (`request-secrets`) has one password field per key and two buttons, **Deny** and **Write**. **Write** is mouse-only under the same delay and needs every field filled. The card marks a value that will be written in single quotes.
  - Sudo requests have a red edge. Non-ASCII characters in a command are highlighted with their code points (`U+0456`), so a look-alike `gіthub.com` stands out.
  - From a terminal, `Cmd+Shift+A` jumps to the oldest request's reason field; `Esc` returns to the terminal.
  - Below the requests, **Auto-allowed** lists the last 50 commands that ran on auto-allow: server, a **SUDO** tag for sudo-exec, exit status, time, the full command, a `stdin N B` tag when the command had stdin, and the AI's description. **Stop all auto-allow** ends every grant.
- **Host editor.** It never shows a saved password: leave a field empty to keep it, or click **Clear** to remove it. Changing the address or port forgets the pinned key and every password you don't re-enter, closes that server's tabs, and denies its waiting requests.
- **Host key changed.** A server that presents a different key is refused, and the app shows both fingerprints. If the change was expected, click **Forget host key** in the editor and connect again.
- **Themes.** Dark, light, or **Auto** (follows the OS), from the ☾ / ☀ / Auto control.
- **Settings.** The ⚙ button between the theme control and **Lock** opens Settings while the vault is unlocked. It holds one setting today, **Keep running while locked** under Auto-allow: how long hosts on auto-allow keep running while the app is locked, **24 hours** (the default), **3 days**, **7 days**, or **No limit**. Raising it shows an amber notice (red for **No limit**) that lists the hosts on auto-allow now and says any program running as your user can use that access too. **Save** needs a mouse click and waits 500 ms after the notice changes; Enter and Esc cancel. Every change is in the audit log.
- **Locking.** After 15 minutes with no activity and nothing pending, the app locks itself; **Lock** does it by hand. If a host is on auto-allow when either happens, the app still locks (terminals, files, tunnels, the editor and approvals need the master password again), but the AI keeps running on that host until the grant ends, the soft-lock limit set in **Settings** (⚙, 24 hours by default; 3 days, 7 days or no limit) passes, or you press **Stop auto-allow and lock** on the unlock screen, which needs no password. A timed grant does not keep the app open. While locked, the AI's calls to every other host fail and terminals keep running.
- **Notifications.** When the window is not focused, a new request shows an OS notification and a count on the tray icon.
- **Running in the background.** Closing the window does not quit the app: the window and the Dock icon go away, and sshgate keeps running behind its shield icon in the menu bar, so the AI can still reach your servers and new requests still notify you. The vault stays unlocked until the 15-minute idle lock or **Lock**. **Show** in the menu bar icon's menu, a notification, or opening the app again brings the window back; **Quit** there (or ⌘Q) quits.

### Auto-allow

In a host's editor, open **AI access** (the host must be visible to AI and have a pinned key) and pick a duration in the **Auto-allow** select: 15 min, 30 min, 60 min, 2 h, 4 h, or "Until turned off", then Save and confirm in the dialog Save shows you. Plain `exec` calls, `upload` and `download` run without a click for that long, at most 2 at a time per host; a 3rd, `sudo-exec` (unless you opt in below), `request-secrets` and opening ports still wait for you, and fail while the app is locked. The dialog lists this, the risks, and when the grant ends; its **Enable** is mouse-only, waits 500 ms, like **Allow**, and in a small window waits until you have scrolled through the text. **Stop** on the host card (always shown while a grant is on), **Stop all auto-allow** in the AI column, **Stop auto-allow and lock** on the unlock screen, the timer running out, or the soft-lock limit from **Settings** passing while the app is locked (24 hours by default) all end it. Every run is in the audit log, and runs made while the app is open also show in the AI column's Auto-allowed feed. Runs made while the app is locked are not in the feed: after you unlock, a line says how many ran, and the Audit tab lists them.

Two opt-ins in the same section, off by default and independent of each other, widen what a grant covers:

- **Allow on root hosts** lets a grant run on a `root` login, or a host with a stored su or sudo password. Honest risk: the AI runs as root, and a command it plants can capture the su or sudo password you type or store.
- **Also auto-allow sudo-exec** lets `sudo-exec` run without asking on a granted host, the same as plain exec. Honest risk: the AI has full root on that host for as long as the grant runs.

A grant "Until turned off" is paused after a restart, the soft-lock limit, or **Stop auto-allow and lock** until you click **Resume**; a plain lock, by hand or from inactivity, does not pause it. If the hub refuses a grant when you save (for example a `root` host without **Allow on root hosts**), the host edits are still saved and the app tells you auto-allow was not turned on.

What stops unattended work on an auto-allowed host:

- The app quitting or crashing: the hub stops with it, which ends every grant.
- A restart of the hub: it starts locked, and a grant "Until turned off" is paused until Resume.
- A timed grant reaching its deadline.
- The app having been locked for the soft-lock limit set in **Settings** (24 hours by default). With **No limit**, only **Stop auto-allow and lock**, a restart or a crash ends it.
- The AI needing a host with no grant, or `sudo-exec` on a host without the sudo opt-in.
- The machine going to sleep.

The soft-lock limit is stored in the vault, under its MAC, and only changes while the app is unlocked. An older sshgate refuses a vault whose limit is not 24 hours (it reads the field as tampering): set it back to 24 hours before downgrading. While the app is locked, a copy of the vault file older than the one in use is treated as tampering and stops auto-allow; while it is unlocked, or across a restart, an older copy with a valid MAC is accepted, as it is for every other setting.

A dropped SSH connection does not stop it: the next run reconnects.

### Unlock with Touch ID (macOS)

Open **Settings**, turn on **Unlock with Touch ID**, and type your master password once. From then on the unlock screen has an **Unlock with Touch ID** button and asks by itself when you open the app or come back to its window. The password field always works.

The app keeps your master password in `~/Library/Application Support/sshgate/touchid.json`, encrypted to a key inside your Mac's Secure Enclave that only opens with a fingerprint enrolled today. The file is useless on another machine. Adding or removing a fingerprint turns Touch ID off; unlock with the password and turn it on again. Turning it off in Settings deletes the file. It does not protect against someone at your unlocked Mac who can use your finger.

## Safety model

- A human decides every AI command by default. The one exception is a host put on auto-allow: a grant is not a privilege boundary, and anything it leaves running (cron jobs, SSH keys, shell startup files) outlives the grant. If sudoers keeps a global timestamp (`timestamp_type=global`, or an old sudo with `!tty_tickets`), a human running sudo in a terminal lets auto runs use `sudo -n` as root for that ticket's lifetime; sshgate cannot see this. A `sudo` function planted during a grant can capture a password the human types in a terminal on that host.
- The AI sees only servers marked **Visible to AI**, and only while the vault is unlocked, or, while the app is locked, on hosts you put on auto-allow.
- Every connection from the hub verifies a pinned host key. The hub never learns a key on its own; you pin it by clicking **Trust** after seeing the fingerprint.
- An approval is bound to the `user@host:port` and key you saw. If the server is edited while a request waits, the request fails with "server changed".
- The vault uses Argon2id for the master key, AES-GCM with per-field authenticated data for each secret, and an HMAC over the whole file. A tampered or corrupt vault file is refused, never overwritten.
- The master password is never read from a file or environment variable, only typed into the app (or `hub --cli`).
- Saved secrets are masked in all command output. The audit log (`audit.jsonl`, next to the vault) records every request and decision, never command output; an allowed run's record counts what was redacted, by kind.
- Redaction is a seatbelt, not a boundary, and it is always on with no opt-out. Before output reaches the AI, sshgate also masks:
  - private key blocks;
  - the value after a key whose name has a password word (`password`, `passwd`, `pwd`, `passphrase`, or `pass` last) or a secret word (`secret`, or `token`, `auth`, `apikey`, `credential(s)`, `api_key`, `access_key`, `private_key`, `secret_key`, `app_key`, `encryption_key`, `signing_key`, `master_key`, `session_key`, `hmac_key` last), plus redis `requirepass` and `masterauth`; other `*_KEY` names (`JWT_KEY`, `LICENSE_KEY`, `PIN`) are not covered. A key whose last word names a setting about a secret, not the secret, is kept (`secretName`, `secret_ref`, `password_file`, `password_min_length`, `PASSWORD_MAX_AGE`, and similar `name`, `ref`, `file`, `path`, `length`, `min`, `max`, `age`, `days`, `count`, `attempts`, `retries`, `policy`, `timeout`), and so is an nsswitch `passwd: files systemd` line. The same rules apply to JSON escaped inside a string (`{\"password\":\"x\"}`, as in `kubectl` annotations and docker logs) and to the quoted elements of a one-line array under a secret key, plain or escaped (`{"Authorization":["Bearer x"]}`);
  - credential headers (`Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key`; `Authorization` also as `HTTP_AUTHORIZATION=…`, `REDIRECT_HTTP_AUTHORIZATION=…`, `Authorization="…"` or `Authorization => …`), URL passwords, and well-known token families: AWS (`AKIA`, `ASIA`), GitHub (`ghp_`… and `github_pat_`), GitLab (`glpat-`), Slack (`xox…`), `sk-`, Stripe secret and restricted keys (`sk_live_`, `sk_test_`, `rk_live_`, `rk_test_`), and JWTs. Stripe `whsec_` and `pk_` and any other prefix are not handled.

  It misses:
  - a secret with no key and no known prefix (a password alone on a line), `.pgpass` lines, secrets split across lines (except PEM blocks), and anything encoded (`base64`, `xxd`, `rev`, `gzip`);
  - WordPress `define('DB_PASSWORD', …)`, XML `<password>`, `curl -u user:pw`, `mysql -pPW`, short `-p value` flags (`sshpass -p`), a one-line `.netrc`, `/etc/shadow` hashes, and an unencoded `@` inside a URL password;
  - a value the keep rules leave alone: one starting with `$` and an identifier or with `%s`/`%d`/`%v`/`%q`, letters followed by `(` or `[`, an absolute or `~/` path (not one holding `+` or ending in `=`, which is base64), or a placeholder such as `changeme`, `none` or `yes`, so a real password like `$ecr3t!` or `Hunter[2x9` is not masked;
  - an unquoted value with spaces, masked only up to the first space;
  - a value that merely looks like a path, such as `/x9Kq2/aBcdEfGh/Ij` (no `+`, no trailing `=`);
  - double-escaped JSON (`\\\"password\\\"`) and PHP `print_r` output (`[password] => x`, `[HTTP_AUTHORIZATION] => Bearer x`);
  - a lone `-----END … PRIVATE KEY-----` whose BEGIN the output cap cut off: the text from the start of the kept tail through it is masked, which can hide ordinary text before it. On output the cap does not cut, a lone END (a `grep` hit, source code) is left alone;
  - arrays that span lines or nest;
  - `auth: {password hunter2x}` (a flow map holding a space-separated pair): the value stays in clear while a mask is counted.

  A prompt-injected AI can encode output to get it past redaction; the auto-allow warnings above still apply. To see a real value yourself, use **Send to tab**: the command then runs in your terminal and its output never reaches the AI.
- The socket between bridge and hub is per-user and checked both ways (UID on Unix, SID on Windows). The AI's side can list servers and submit commands; it cannot unlock, approve, or read secrets.

## Tools the AI gets

| Tool | Arguments | Notes |
|---|---|---|
| `list-servers` | none | Servers visible to AI, one per line as `- name (host)`, host being the IP or hostname, so an agent that knows only an IP can find the name; `[locked: unlock the app]` while the vault is locked, except hosts on auto-allow while the app is locked. No approval needed. |
| `exec` | `server` (required, a name from `list-servers`), `command`, `description` (optional, at most 500 bytes), `stdin` (optional, at most 256 KiB), `timeoutSec` (1–3600, default 60) | Waits for your decision for up to 5 minutes, then fails as expired. Runs at once on a host with an auto-allow grant. |
| `request-secrets` | `server`, `path` (absolute), `keys` (1 to 20 names), `description` (optional); bridge only | You type the values into the app and the hub writes them into the file; the AI gets back only the key names. Waits up to 15 minutes; auto-allow never answers it. |
| `sudo-exec` | same as `exec`, without `stdin` | Runs `sudo -S` with the saved sudo password, or `sudo -n` if none is saved. Always waits for you, unless the host has a grant and **Also auto-allow sudo-exec** is ticked. |

`stdin` lets an agent edit a project on the host: it writes a file with `cat > path` and the content as `stdin`, or edits one with `git apply` and a unified diff as `stdin`. You see the full stdin in the request before you allow it, and the audit log keeps it. Send to tab is not available for a command with stdin. After an update, restart the app before an agent uses stdin: an app still running the older hub refuses it. Not available on a host with a su password, or with `sudo-exec`. Stdin may hold newlines, tabs, carriage returns and the joiners and byte-order mark of ordinary text (ZWNJ, ZWJ, BOM); other control and invisible formatting characters are refused. Stdin containing `[REDACTED:` is refused (it is masked output, and writing it back would corrupt the file), so an agent cannot write or patch text that contains that marker.

On connecting, the bridge also sends a short usage guide (MCP `instructions`): which tool to pick, how approval works, and what to do after a denial. It is advice to the AI, not a control; the hub decides every request as before.

Through the bridge the AI also gets `upload` and `download` (not in `--host` mode). They copy files and folders, binary ones included, between the folder the MCP client started the bridge in (the project folder; local paths are relative to it and the hub refuses any that leave it; it also refuses a project folder that is your home folder or contains it) and an existing absolute folder on a saved server. Arguments: `server`, `local` and `remote` (1 to 100 sources and one destination folder), `overwrite` (default false: existing files are skipped), `description`, `timeoutSec` (1–3600, default 600). Each call waits for your decision like `exec`, and runs at once on a host with an auto-allow grant (audited `approval: "auto"`); Send to tab is not available. Not available on a host with a su password. A downloaded file holding a recognised secret (the kinds above, or a saved secret of that server) is not saved and is listed as refused with its kinds. Downloaded files are written without execute bits.

`request-secrets` puts API keys and passwords into a `.env`-style file (`KEY=value` lines) without them passing through the chat:

- A key already in the file has its line replaced where it stands, keeping leading blanks and `export ` (`KEY = value` counts, and becomes `KEY=value`; anything else on that line, such as a comment, goes). Other keys go at the end. The file keeps its owner, mode and inode. A missing file is created with mode 0600; its folder must exist.
- A value made only of letters, digits and `_-./:@%+=,` is written as typed, any other in single quotes. A value holding a single quote, a line break or a control character cannot be written, and one is at most 8 KiB. Spaces around what you type are trimmed. `docker run --env-file` keeps the quotes as part of the value, and Docker Compose reads a quoted value ending in `\` as unclosed.
- Refused: a key set twice, a key whose current value opens a quote that does not close on its line, a key that appears inside another key's multiline quoted value, a quote that never closes, a symlink, a file over 32 KiB or holding a NUL byte, a server with a su password, and a file the login user cannot write (no sudo). No JSON, YAML or multi-line (PEM) secrets, and no removing keys.
- The values are not saved in the vault, the audit log or anywhere else by sshgate. This keeps them out of the chat; it does not stop an agent that can run commands on the host from reading the file later, and a running app needs a restart to see them.

`run-ci` (bridge only) runs your project's CI command on one saved server and reports `CI passed` or `CI failed` with the output. Put `.sshgate-ci.json` in the project folder, one entry per server:

```json
{
  "linux-box": { "dir": "/home/me/ci/app", "command": "go vet ./... && go test ./..." },
  "win-box": { "dir": "/C:/Users/me/ci/app", "command": "sh scripts/ci.sh", "timeoutSec": 3600 }
}
```

- `dir` is a folder only for CI. Its parent must exist; `run-ci` makes the folder itself and refuses one it did not make. Every run puts it at exactly the tested commit and deletes untracked files there; ignored files (build caches) stay.
- `command` runs under `sh` in that folder on every OS (on Windows, the `sh` of Git for Windows). It is one line without `"`, `$`, `` ` ``, `\`, `%` or `!`; put anything longer in a script in the repository. `timeoutSec` is 1–3600, default 1800.
- Arguments: `server`, `branch` (default the current one; committed work only), `description`. Each run asks you three times, for the upload, the checkout and the command, or not at all on a host with an auto-allow grant. Do one run at a time per folder.
- The server needs git, not a GitHub login. After an update, restart the app: an older one still stops a command after 600 seconds.
- The file names your servers and folders. Leave it out of a public repository.

`dev-up` and `dev-down` (bridge only) run a project's services on another machine and open their ports here: see [the next section](#running-a-projects-services-on-another-machine).

- Each command runs in a fresh non-interactive shell, so `cd` and environment variables do not carry over between calls; combine steps into one command. The exception is a server with a saved **su** password: its commands run inside one persistent root shell.
- The result is `exit code: N`, then `stdout:` and `stderr:` sections. A non-zero exit code is a normal result, not a tool error.
- Values that look like secrets are replaced by `[REDACTED:<kind>]`, where the kind is `private_key`, `password`, `secret`, `auth_header`, `url_password` or `token`; a key and its separator stay (`DB_PASSWORD=[REDACTED:password]`). The result then ends with one line such as `note: sshgate redacted 3 values (private_key ×1, password ×2); the values are withheld from AI clients`. Saved secrets show as `***` and are not counted. The same applies in standalone `--host` mode.
- The `description` is shown to you and written to the audit log. It is never executed.

**Client timeouts.** Claude Code does not give up before the approval window (5 minutes, 15 for `request-secrets`): its hard per-call limit (`MCP_TOOL_TIMEOUT`) defaults to about 28 hours, and its idle limit for stdio servers is 30 minutes. Other clients may use shorter timeouts; raise them above the window if calls fail while a request is still waiting.

## Running a project's services on another machine

`dev-up` starts a project's services on a saved server and makes them answer on `127.0.0.1` here, so Postgres, Redis and the rest use that machine's memory while you edit and run one service on this one.

**Set up the other machine once.** Use a Linux machine with no production work on it. Windows and macOS are not tested for this.

1. Install git and Docker with the Compose plugin, and let the login user run `docker`. That user is then as good as root there.
2. Make Docker publish ports on that machine's `127.0.0.1` by default, not on its network. Put this in `/etc/docker/daemon.json` and restart Docker. `ip` covers Docker's own default network, the rest the networks Compose creates from then on. A compose file that writes `0.0.0.0:` itself is still open. Use Docker 28 or later: before it, other machines on the same local network segment could reach these ports anyway.

   ```json
   { "ip": "127.0.0.1", "default-network-opts": { "bridge": { "com.docker.network.bridge.host_binding_ipv4": "127.0.0.1" } } }
   ```

3. Add the server in the app, open a terminal once to trust its host key, and tick **Visible to AI**.

**Set up the project.** Put `.sshgate-dev.json` in its folder, one entry per server, and leave it out of a public repository:

```json
{
  "dev-box": {
    "dir": "/home/me/dev/app",
    "up": "docker compose -f compose.yml -f compose.dev.yml up -d --build --wait",
    "down": "docker compose -f compose.yml -f compose.dev.yml down",
    "ports": ["5432", "6379", "8080:80"]
  }
}
```

- `dir` is a folder only for this. Its parent must exist; `dev-up` makes the folder itself and refuses one it did not make. Files made or changed there, such as `.env` or a database folder, are never overwritten: if a commit would, `dev-up` stops and names them. Each project needs its own `dir`, with a different last folder name, which Compose uses as the project name.
- `up` and `down` follow the rules of `run-ci`'s `command`. `timeoutSec` (1–3600, default 1800) is for `up`.
- `ports` are `"PORT"` or `"HERE:THERE"`, `HERE` at least 1024, up to 32. The compose files must publish each one on the server; if yours does not publish the database, add a small `compose.dev.yml` that does.

**Use it.** Ask the agent to run `dev-up`. It asks you up to four times: the upload, the checkout, `up`, and the ports. Auto-allow covers the first three, never the ports. If `up` needs a `.env`, the agent asks for the values with `request-secrets`.

- **An open port has no further approval**: any program on this computer, AI agents included, can use it until it is closed. The request says so.
- The ports are in the server's **Tunnels** tab under the project's folder, with a **Stop** button. They reconnect after a dropped connection; while the vault is locked they wait for the unlock.
- Services keep running when you quit the app; the ports close. (Closing the window keeps both: the app stays in the menu bar.) `dev-down` runs `down` and closes the ports. sshgate deletes no data, and `docker compose down` keeps volumes.
- The server runs committed work, not your edits, and nothing there can call a service on this machine.

## Approving without the app: `hub --cli`

On Windows, Linux, or a machine without a display, build the binary, put it on your `PATH` (for example `cp sshgate ~/go/bin/`), run the hub in a terminal, and approve from there:

    go build -o sshgate ./cmd/sshgate
    sshgate hub --cli
    # a [id]=allow  d [id] [reason]=deny  D [reason]=deny all
    # s [id]=send to tab (prints the command for you to paste)
    # u=unlock  p=list pending  q=quit   (the id is needed only when 2+ requests wait)

Register the bridge there with `claude mcp add --transport stdio sshgate -- sshgate`.

`hub --cli` cannot create a vault or edit hosts, and can only deny a `request-secrets` call: the values are typed in the app. Create and fill the vault in the desktop app on a Mac, then copy `servers.json` to the headless one: the file is portable and opens with the same master password (hosts that use a key file need it at the same path).

`sshgate hub` also accepts `--store=<path>` (a vault other than the default), `--sshConfig=<path>` (the SSH config to import from), and `--idleLock=<duration>` (a Go duration of at least `1s`, replacing the 15-minute default). It refuses `--insecureIgnoreHostKey`.

## Standalone mode: `--host`

For a single throwaway server with no vault, no hub, and **no approval step**, pass the connection on the command line:

    claude mcp add --transport stdio sshgate -- sshgate --host=192.168.1.100 --user=admin --password=secret

In this mode the AI's commands run immediately. Use it only where that is acceptable.

| Flag | Meaning |
|---|---|
| `--host`, `--user` | Required. |
| `--port` | Default 22. |
| `--password` or `--key` | Password, or path to a private key. |
| `--sudoPassword` | Password for `sudo-exec`. |
| `--suPassword` | Run `exec` inside a persistent `su` root shell. |
| `--disableSudo` | Remove the `sudo-exec` tool. |
| `--timeout` | Per-command timeout in milliseconds (default 60000). |
| `--maxChars` | Maximum command length (default 1000; `none` or `0` for no limit). |
| `--insecureIgnoreHostKey` | Skip host-key checks. Otherwise the first key seen is trusted for the rest of the session. |

In this mode, `exec` appends the `description` to the command as a shell comment, and `list-servers` shows the one connection.

The same flags work in any MCP client's JSON config:

```json
{
  "mcpServers": {
    "sshgate": {
      "command": "sshgate",
      "args": ["--host=1.2.3.4", "--user=root", "--key=/path/to/key"]
    }
  }
}
```

## Files and environment variables

| Path | What |
|---|---|
| `~/.config/sshgate/servers.json` | The vault (mode 0600). Copy it to back up. |
| `~/.config/sshgate/audit.jsonl` | Audit log, one JSON record per line: every request and its outcome (`waitMs` is how long it waited for you; auto-allowed runs carry `approval: "auto"`), host and auto-allow changes, file transfers, and tunnels. Never command output. sshgate only appends to it and never rotates, truncates or deletes it, so it keeps every record (at least 7 days is a requirement for any future rotation) and grows without limit; the Audit tab reads it from the end, so opening the tab stays fast however large it gets (a text search with few matches still reads the whole file). |
| `~/Library/Application Support/sshgate/touchid.json` | Touch ID unlock's sealed master password (macOS, only when turned on). |
| `$SSHGATE_RUNTIME_DIR/sshgate/hub.sock`, else `/run/user/<uid>/sshgate/hub.sock` (Linux), else `/tmp/sshgate-<uid>/hub.sock` | Bridge-to-hub socket. On Windows, the named pipe `\\.\pipe\sshgate-hub-<SID>`. |

| Variable | Read by | Effect |
|---|---|---|
| `SSHGATE_RUNTIME_DIR` | hub and bridge | Where the socket lives. Set the same value for both, including in the MCP client's environment. `TMPDIR` and `XDG_RUNTIME_DIR` are ignored on purpose. |
| `SSHGATE_BIN` | desktop app | The `sshgate` binary to run as the hub. Default: `sshgate` at the repository root, one directory above `app/` (or inside the macOS bundle), then `PATH`. |
| `SSHGATE_STORE` | desktop app | Passed to the hub as `--store=`. |
| `SSHGATE_SSH_CONFIG` | desktop app | Passed to the hub as `--sshConfig=`: the SSH config **Import from SSH config** reads (default `~/.ssh/config`). |
| `SSHGATE_IDLE_LOCK` | desktop app | Passed to the hub as `--idleLock=`, for testing. |
| `SSHGATE_TOUCHID_HELPER` | desktop app | The Touch ID helper to run instead of `sshgate-touchid`, for testing. |

A packaged app (a macOS bundle) ignores every `SSHGATE_*` variable above and removes them from the hub's environment, so whoever can set your environment cannot swap the hub that receives your master password.

## Moving from the `ssh-mcp` name

Earlier builds of this code were named `ssh-mcp`. To keep your vault and saved servers, move the config directory once and re-register the bridge:

    mv ~/.config/ssh-mcp ~/.config/sshgate
    claude mcp remove ssh-mcp; claude mcp add --transport stdio sshgate -- sshgate

The vault format is unchanged. Environment variables are now `SSHGATE_*` instead of `SSH_MCP_*`.

## Development

    go vet ./...
    go test -short ./...          # unit tests
    go test -race ./...           # plus SSH integration tests (Docker, via testcontainers); what CI runs
    cd app && MYGO_GHOSTTY_VT=$PWD/build/natives/libghostty-vt.dylib go test -race ./...   # the native app's tests

Without Docker, the integration tests skip themselves instead of failing. `go run ./internal/sshx/sshtest/sshtestd -write-store=<path> -password=<pw>` starts a fake SSH server with a ready vault for trying the app. Design specs, plans, and the roadmap are in `docs/superpowers/`; `CLAUDE.md` describes the architecture. See [CONTRIBUTING.md](./CONTRIBUTING.md) and the [Code of Conduct](./CODE_OF_CONDUCT.md).

## License

MIT, see [LICENSE](./LICENSE). Use at your own risk. sshgate is not affiliated with or endorsed by any SSH or MCP provider, or by the original ssh-mcp project.
