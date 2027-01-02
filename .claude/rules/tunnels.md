---
paths:
  - "internal/hub/tunnels.go"
  - "internal/hub/tunnelretry.go"
  - "internal/tunnel/**"
  - "internal/config/tunnel.go"
  - "app/view/tunnels.go"
---

# Tunnels

- Tunnels (`tunnels.go`, `internal/tunnel`): local, remote, and dynamic (SOCKS5) forwards are saved per server in the vault (`config.Tunnel`), written only by `tunnels.save`/`tunnels.delete` through `config.Update`, and kept by `ApplyServer` across other edits; `dialChanged` ignores them (and `aiVisible`), so saving a tunnel or flipping visibility never closes the connection. `tunnels.start` runs the forward on the manager's shared client (`Registry.Get`/`mgr.Client()`) and binds loopback only — the bind address is not a field — needs an unlocked vault and a pinned host key, and never prompts to trust one. Running tunnels are the hub's, not any door's, so they survive lock; `tunnels.stop` is a notification and works while locked. `tunnels.delete` of a running tunnel ends it first. A tunnel ends on a stop or a server change (`endServerTunnels`, "server changed"); start and end each write a `kind: "tunnel"` audit record. The MCP door has no `tunnels.*`; its `openPorts` makes unsaved tunnels of its own (`.claude/rules/stack-ports.md`).
- Reconnect (`tunnelretry.go`, spec `2027-01-02-dev-stack-design.md`): one goroutine per tunnel (`watchTunnel`). A dropped connection makes the tunnel `reconnecting` (`err` says what it waits for) and it redials after 1 s, doubling to 30 s. While the vault is locked, soft or hard, it never dials, keeps nothing that could, and only polls the `unlocked` atomic; the unlock is noticed within a second. It ends instead of retrying on anything but a network error or `ErrConfigChanged` (the next try reads the server again) (`networkError`: `sshx.LoginError`, a handshake that failed after a credential went out, must not be repeated), on another target or pin than the one it started on, and on a busy local port; a refused remote forward is retried only here, since the server may still hold the port. The tunnels of a server share one retry clock and one dial (`redialState`); a dial that fails for good ends every tunnel of the server (`endDropped`), so a login is refused once, not once per tunnel. It never calls `h.touch`. Any check for a running tunnel uses `liveTunnel.active`, which counts `reconnecting`. A drop writes an end record, the return a start record, a failed retry nothing.
- Before binding a local or dynamic tunnel, `portAnswers` dials the port on `127.0.0.1` and `::1`: on macOS a bind of `127.0.0.1:P` succeeds while another program holds `0.0.0.0:P`, `[::]:P` or `[::1]:P`.
