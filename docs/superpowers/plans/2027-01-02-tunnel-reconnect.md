# Tunnel Reconnect Implementation Plan

**Goal:** every tunnel comes back after a dropped connection, and a busy local port is found before binding.

**Architecture:** `StartTunnel`'s dial-and-bind half becomes `connectTunnel`, shared with a new reconnect loop. One goroutine per tunnel (`watchTunnel`) waits for a drop, then retries. It polls the hub's `unlocked` atomic, so the unlock path does not change.

**Spec:** `docs/superpowers/specs/2027-01-02-dev-stack-design.md`, sections "Every tunnel reconnects" and "Port clashes". This is pull request 1 of its build order; execution is inline, with one independent review before the pull request.

## Global Constraints

- Retry after 1 s, doubling to 30 s. No dial while the vault is locked, soft or hard.
- End, never retry: host key mismatch, refused login, changed target or pin, local port taken.
- A reconnect never calls `h.touch()`.
- UI door protocol 18, in `internal/hub/idle.go` and `app/hubproc/proc.go`.

## Review Focus

- Several tunnels of one offline server: one dial at a time, so a terminal or a save does not queue behind all of them.
- Stop while a reconnect dial is in flight: nothing is left listening.
- The server edited while a tunnel reconnects: it ends with "server changed".
- A login refused during a reconnect: exactly one attempt.
- A port in the ephemeral range with no listener: the clash probe must not connect to itself and call it busy.

## Tasks

- [x] **1. Port clash.** `internal/hub/tunnels.go`: `portAnswers(port int) bool` dials `127.0.0.1` and `::1`, used for `local` and `dynamic` before binding. Test `TestTunnelPortClash`: a listener on `0.0.0.0`, `[::]` and `[::1]` each makes `tunnels.start` answer `port N is already in use`.
- [x] **2. Reconnect.** `connectTunnel(lt, dc) (*ssh.Client, *tunnel.Forward, *tunnelFail)`, `watchTunnel(lt, client, fwd)`, status `reconnecting`. Tests: a drop returns to `running` and echoes again; locked means no dial until unlock; Stop while reconnecting; changed host key; refused login; remote forward; idle lock still fires; save, delete and start guards.
- [x] **3. App.** `model.TunnelLive`, `RunningTunnels` and `RemoteTunnels` count `reconnecting`; the row shows it with the hub's note and a Stop button. Protocol 18.
- [x] **4. Docs.** `.claude/rules/tunnels.md`, `.claude/rules/hub-doors.md`, `README.md`, a pointer in the 3b spec.
- [x] **Gate.** `go vet ./... && go test -race ./...` in the root and in `app/`, then the review.
