---
paths:
  - "internal/hub/stackports.go"
  - "internal/config/ports.go"
  - "internal/hub/tunnels.go"
  - "app/view/approvals.go"
  - "app/view/tunnels.go"
---

# Stack ports: the AI asks, a human opens

- `openPorts {requestId, client, server, dir, ports, description}` and `closePorts {server, dir}` on the MCP door (request-only, strict params; spec `2027-01-02-dev-stack-design.md`, terms in `GLOSSARY.md`). `ports` are `"PORT"` or `"LOCAL:REMOTE"` strings, parsed only by `config.ParsePorts` (at most 32, local at least 1024, no local port twice). A Stack is `server` plus `dir`.
- `Hub.OpenPorts`: `resolveForAI` (strict: `ErrLocked` under soft lock too), validate, answer at once when the Stack has exactly these ports running or reconnecting, `broker.Submit` with `Request.Ports`, re-resolve (`ErrServerChanged`), close the Stack's other ports and open the missing ones. All or nothing for the ports it opens: a cancel, a Stop or an edit meanwhile undoes them. Whatever ends tunnels of a server or a Stack goes through `tunnelSet.cut`, which also counts the cut, and `startTunnel` refuses to add a tunnel when the count moved since before the last resolve. Opens of one server take turns (`openTurn`, cancellable), since one can wait minutes for a silent host; nothing else waits for a turn. It never calls `autoStart`: an open port serves every local program, AI agents included, with no further approval. Do not add a grant, a bind address or a target host.
- Stack tunnels are `liveTunnel`s with `stack` set: local, `127.0.0.1` to the server's `127.0.0.1`, in no list on disk. They end with the hub, on a server change, and when the server is hidden from AI (`endStackTunnels`); a reconnect resolves with `resolveForAI`. One that ended by itself keeps its row until Stop, `closePorts` or the next `openPorts` (`forgetTunnel`).
- `closePorts` needs no approval and works while locked: it only takes access away, and it never waits for a dial.
- The app must not read `tunnels.list` when one appears (it counts as UI activity), so its `tunnels.state` notes carry `stack` and the whole `tunnel`, and `model.ApplyTunnelState` adds and drops the row.
- Audit: one `kind: "tunnel"`, `phase: "request"` record per decided or expired request (`client`, `description`, `dir`, `ports`, `outcome`, `reason`, `waitMs`); start and end records carry `dir`.
