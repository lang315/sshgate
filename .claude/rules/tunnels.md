---
paths:
  - "internal/hub/tunnels.go"
  - "internal/tunnel/**"
  - "internal/config/tunnel.go"
  - "app/view/tunnels.go"
---

# Tunnels

- Tunnels (`tunnels.go`, `internal/tunnel`): local, remote, and dynamic (SOCKS5) forwards are saved per server in the vault (`config.Tunnel`), written only by `tunnels.save`/`tunnels.delete` through `config.Update`, and kept by `ApplyServer` across other edits; `dialChanged` ignores them (and `aiVisible`), so saving a tunnel or flipping visibility never closes the connection. `tunnels.start` runs the forward on the manager's shared client (`Registry.Get`/`mgr.Client()`) and binds loopback only — the bind address is not a field — needs an unlocked vault and a pinned host key, and never prompts to trust one. Running tunnels are the hub's, not any door's, so they survive lock; `tunnels.stop` is a notification and works while locked. `tunnels.delete` of a running tunnel ends it first. A tunnel ends on `client.Wait` ("connection lost") or on a server change (`endServerTunnels`, "server changed"); start and end each write a `kind: "tunnel"` audit record. No MCP-door access.
