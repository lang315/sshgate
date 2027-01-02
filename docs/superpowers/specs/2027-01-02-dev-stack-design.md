# Run a project's services on another machine, use them on localhost

Date: 2027-01-02. Status: decisions agreed in conversation (two question rounds); this text awaits review. Details marked "my call" are the author's. **Dev host** and **Stack** are defined in `GLOSSARY.md`.

Changes `2026-09-27-slice3b-port-forwarding-design.md` in three places: the AI may ask for tunnels, a tunnel reconnects, and a port clash is found before binding.

## Why

Building one system often means running a pile of Docker services. On the workstation they take the RAM needed for everything else. People with a spare machine want the services there, and the editor, the browser and the meeting here.

Most of the parts exist: `run-ci` puts a commit in a folder on a server and runs a command, `request-secrets` fills in `.env`, tunnels bring a port to `127.0.0.1`. What is missing is one step that joins them, and tunnels that survive a network drop.

## Goals

- `dev-up` puts the committed code on a Dev host, runs the project's own start command, and opens the Stack's ports on the workstation's loopback. `dev-down` undoes it.
- The service being edited runs on the workstation and reaches the rest at `127.0.0.1:<port>`.
- No server is special. sshgate has no default Dev host and no list of them; a project's file names any saved server.
- Every tunnel, old or new, comes back by itself after a drop.

## Decided

| Question | Decision | Not chosen |
|---|---|---|
| What "one machine" means | One Stack runs whole on one Dev host | One Stack across several hosts, or a scheduler (Swarm and k3s do that) |
| The service being edited | On the workstation; the rest runs from a commit | Live file sync |
| Docker access | `up` runs on the Dev host through `exec` | Forwarding the Docker socket: it is root on the Dev host for any local process, past every approval, and bind mounts break |
| Who starts it | The AI, through MCP tools; the app approves, shows and stops | A button in the app, which does not know the project |
| Configuration | `.sshgate-dev.json` in the project, as for `run-ci` | sshgate reading the compose file |
| Opening ports | Always a human decision, on auto-allow hosts too | Covered by a grant |
| A drop while the vault is locked | Wait for unlock, then reconnect | Keeping the host's credentials in memory while locked |
| Ports a compose file does not publish | The project adds a compose override | sshgate generating one |
| Ports open to the network | Closed once in the Dev host's Docker configuration | A check in the tool |
| Direction | Workstation to Dev host only | Containers calling a service on the workstation |
| Lifetime | The Stack runs until `dev-down`; sshgate never deletes its data | Stopping with the app |

## Non-goals

- No tools in `--host` mode, which has no hub.
- No log or status tool: the AI uses `exec` (`docker compose logs`, `docker compose ps`).
- No moving data between the workstation and the Dev host.
- No Windows or macOS Dev host promised in the first version. The command wrapper from `run-ci` covers Windows, but nobody has tested Docker through it.

## Configuration

`.sshgate-dev.json` in the project folder, one entry per server:

```json
{
  "<server>": {
    "dir": "/home/me/dev/app",
    "up": "docker compose -f compose.yml -f compose.dev.yml up -d --build --wait",
    "down": "docker compose -f compose.yml -f compose.dev.yml down",
    "ports": ["5432", "6379", "8080:80"],
    "timeoutSec": 1800
  }
}
```

- `dir`, `up`, `down` and `timeoutSec` follow `run-ci`'s rules for `dir`, `command` and `timeoutSec`. `timeoutSec` applies to `up`; `down` gets 600 s. Unknown fields are refused.
- `ports`: 0 to 32 entries, `"PORT"` or `"LOCAL:REMOTE"`. No local port twice. A local port below 1024 is refused with a hint such as `"8080:80"`: macOS refuses an ordinary user on `127.0.0.1:80` (checked 2027-01-02).
- Nothing reaches the hub before the file passes.
- The file names servers and user paths, so a public repository should ignore it. This one does (`/.sshgate-dev.json` in `.gitignore`).

sshgate does not know Docker: `up` can start anything.

## Tools

**`dev-up {server, branch?, description?}`**

1. Bundle the branch and upload it beside `dir`, as `run-ci` does.
2. Check out the exact commit in `dir`, one `exec`.
3. Run `up` in `dir`, one `exec`. A non-zero exit ends the call with the output; no port is opened.
4. Ask the hub to open `ports`. With none listed, close any the Stack still has.

That is four cards, or one on a host with auto-allow. The answer names the commit and each `127.0.0.1:LOCAL → server REMOTE`. If only step 4 fails, the error says the Stack is running and its ports are not open. Calling `dev-up` again is safe.

**`dev-down {server, description?}`** runs `down` in `dir`, only when `dev-up` made that folder, then closes the Stack's ports. If `down` is denied or fails, the ports stay open and the answer says so.

Send to tab on any step is a tool error, as in `run-ci`.

**First run and `.env`.** `dir` does not exist before the first checkout, so the first `up` may fail for a missing `.env`. The tool description tells the agent to call `request-secrets` for `<dir>/.env`, which creates a missing file, and then `dev-up` again.

### The checkout differs from `run-ci`

The code is shared, with three differences:

- Its own marker, `.git/sshgate-dev`, and its own bundle name. A `run-ci` folder is refused here and the reverse, so a CI run cannot change files under a running Stack.
- **No `git clean`.** A container may keep its database in an untracked folder such as `./data`, and a clean would delete it. Files left from older commits are the price.

**No `checkout -f`** (changed after the review of pull request 3). It deleted a `.env` filled in on the server once git stopped tracking it, and an untracked `data/` when a commit had a file of that name. A plain checkout with `--no-overwrite-ignore` refuses and names the files. The price: a tracked file edited on the server blocks an update that changes it.

## Hub

Two request-only methods on the MCP door, strict params. An older hub answers "method not found", and the bridge says to restart the app.

**`openPorts {requestId, client, server, dir, ports, description}`** (`ports` as in the configuration), cancelled by `requestId`:

1. `resolveForAI` (strict: `ErrLocked` under soft lock too), then validate again: the hub does not trust the bridge. `autoStart` is never called.
2. If the Stack, identified by `server` and `dir`, already has exactly these ports running or reconnecting, answer at once. Nothing new is granted.
3. `broker.Submit` with `Request.Ports {dir, ports}` and the usual 5 minutes.
4. After approval: check ctx, resolve again, refuse with `ErrServerChanged` when the target or host key changed.
5. Make the Stack's ports exactly this list: keep the ones already open, close the others, open the rest. If one cannot open, close those this call opened and name the port in the error.

**`closePorts {server, dir}`** closes the Stack's tunnels. It needs no approval and works while locked, as `tunnels.stop` does: it only takes access away.

**Limits on what the AI can ask for.** Local tunnels only. The listener is `127.0.0.1` and the target is always `127.0.0.1` on the server; neither is a parameter, so a Dev host cannot be used to reach other machines on its network.

**Stack tunnels are not saved.** They live in the hub's tunnel set beside the saved ones, never in the vault, and end with the hub. They also end when the server changes or is hidden from AI (my call: hiding a server should take back what the AI was given).

**Audit.** One `kind: "tunnel"` record with the new phase `request` for every decided or expired request: `client`, `description`, `dir`, `ports`, `outcome`, `reason`, `waitMs`. Each tunnel then writes the usual start and end records.

## Every tunnel reconnects

This covers saved tunnels and Stack tunnels, and all three kinds. Today a drop ends a tunnel with "connection lost".

- New status `reconnecting`. On a drop the listener and its connections close, and the hub retries after 1 s, doubling to 30 s, until it succeeds or the tunnel is stopped. Programs using the port see a closed connection and must connect again.
- **While the vault is locked, soft or hard, it does not dial.** The row says "reconnects after unlock", and an unlock retries at once. Nothing new is kept in memory across a lock.
- All tunnels of one server share its connection and its retry clock. One dials; the others follow once it is up, or end with it when the login or the host key is refused.
- **Ends instead of retrying**: a host key mismatch, a refused login or a connection closed during it (retrying could lock the account), a server whose target or pinned key is no longer the one the tunnel started on, and a local port taken meanwhile.
- A remote tunnel refused by the server during a reconnect is retried: the server may hold the old port until it notices the dead session.
- A reconnect never counts as UI activity, so a tunnel cannot hold the vault open.
- Stop works at any point, locked or not. Every place that asks whether a tunnel is running counts `reconnecting` too, including the save and delete guards and the badge.
- A first start that fails is still an error at once.
- Each drop writes an end record ("connection lost, reconnecting") and each return a start record. Failed retries write nothing.

After the workstation sleeps, a dead connection can take about a minute to notice, because the keepalive pings every 30 s.

## Port clashes

Before binding, the hub dials the port on `127.0.0.1` and `::1`. If anything answers, the start fails with "port 5432 is already in use".

The bind alone does not catch it. Checked on macOS with Go on 2027-01-02: with a listener on `0.0.0.0:P`, `[::]:P` or `[::1]:P`, binding `127.0.0.1:P` succeeds. A tunnel would then silently take the place of a local Postgres, or `localhost` would reach one database and `127.0.0.1` another. Saved tunnels have this problem today and get the same fix.

## App

The UI door protocol changes: a tunnel's `status` may be `reconnecting`, `pending` carries `ports`, and `tunnels.list` rows may carry `stack` (the `dir`). Build order says which version each lands in.

- **Card.** Server and target, `PORTS`, the Stack's folder, one line per port (`127.0.0.1:8080 → 80 on the server`), the AI's description marked unverified, and: "While open, any program on this computer, AI agents included, can use these ports without asking." Deny and Allow follow the same rules as a command; no Send to tab.
- **Tunnels tab.** Stack tunnels appear among the saved ones with the folder name and only a Stop button. A Stop is final until the next `dev-up`.
- **Notification** title: "AI wants to open ports". The audit view gets a row for the request.

`hub --cli` prints the ports and can allow or deny. It has no tunnel list, so there the ways to close ports are `dev-down` and quitting.

## Security notes

- The approval covers the port, not each use. Once Postgres is open, an agent with a shell on the workstation can query it with no card. This is the largest thing the feature gives away, and why a grant never answers it.
- Docker publishes on all addresses by default, so `"5432:5432"` on a rented server can put a development database on the internet. The setup guide has the user set this once in the Dev host's `/etc/docker/daemon.json`:

  ```json
  {"ip": "127.0.0.1", "default-network-opts": {"bridge": {"com.docker.network.bridge.host_binding_ipv4": "127.0.0.1"}}}
  ```

  It applies to networks created after a Docker restart. A compose file that writes `0.0.0.0:` itself is still open. Before Docker 28, other machines on the same local network segment could reach ports published on localhost.
- A login user in the `docker` group is as good as root on the Dev host. The guide says to use a machine with no production work on it.

## Known limits

- A service on the Dev host, such as an nginx in front, cannot reach the copy of a service running on the workstation. Call that service directly.
- A service that mounts its own source (`.:/app`) sees commits, not edits. Run it on the workstation while editing it.
- Git replaces a changed file instead of rewriting it, so a container with a single file mounted, such as `nginx.conf`, can keep the old one. Put `--force-recreate` in `up` if that matters.
- Compose names a project after its folder. Two Stacks on one host need different last folder names, or `-p`.
- The vault locks after 15 idle minutes, so a network blip during long editing keeps ports closed until the next unlock. If that hurts in practice, holding one host's credentials is the next thing to discuss.
- Two `dev-up` runs at once in one folder mix, as with `run-ci`.

## Tests

- **Bridge**: configuration checks; `dev-up` order; no ports after a failed `up`; `dev-down` keeps the ports when `down` fails; Send to tab is an error; an untracked `data/` survives a second checkout; a `run-ci` folder is refused.
- **Hub, ports**: a grant does not answer the request; locked, soft-locked, hidden and server-changed refusals; no card when the same ports are open; a changed list opens and closes the difference; all or nothing on a failure; a request cannot name another bind address or target; hiding the server ends the tunnels; `closePorts` while locked.
- **Hub, reconnect**, against the in-process SSH server: a drop returns to `running`; no dial while locked, and a retry on unlock; Stop during `reconnecting`; a login failure and a changed host key end it; the idle lock still fires with a tunnel reconnecting.
- **Clash**: a listener on each of `0.0.0.0`, `[::]` and `[::1]` makes the start fail.
- **App**: the card, a Stack row with only Stop, and a flow test on a real hub and `sshtestd`.

**Exit gate.** On a new OrbStack Linux machine with Docker: a real project's Postgres and Redis run there, its app runs on the Mac and uses both, the network is cut and restored, and the app works again without touching sshgate while it is unlocked. Then once more with the vault locked during the cut, where it returns after unlock. Docker inside such a machine is not yet checked.

## Build order

Three pull requests, each useful alone:

1. **Tunnels**: reconnect and the clash check, for the tunnels that exist today. Protocol 18 with `reconnecting`.
2. **Ports**: `openPorts` and `closePorts`, the card, the Stack rows, audit, `hub --cli`. Protocol 19, unless it ships in the same release as 1.
3. **`dev-up` and `dev-down`**: the bridge tools, the shared checkout, the setup guide in `README.md`, and the exit gate.

Each updates the rule files it changes (`tunnels.md`, `hub-doors.md`, `app.md`) and the tool list in `CLAUDE.md`.
