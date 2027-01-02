---
paths:
  - "app/**"
---

# The mygo desktop app

**`app/`** (the mygo desktop app, its own Go module; spec `2026-10-14-mygo-desktop-design.md`, built in slices 0 to 7; wraps the hub's UI door, protocol 19; comments naming `desktop/src/...` files refer to the retired Electron app, which exists only in git history):
- Packages: `hubproc` (spawns `sshgate hub` as `hubLaunch` does, restarts it with backoff), `door` (the JSON-RPC client), `hubapi` (typed calls and notifications), `model` (pure rules, with their tests), `view` (the `App` controller and screens on mygo's `ui`), `termconn` (terminals over `term.*` for the libghostty-vt plugin), `touchid`, and `cmd/sshgate-app` (window, tray, menu, hub launch, background mode).
- Packaged (`mygo.App.IsPackaged()`: the bundle path ends in `.app`) the app ignores and strips every `SSHGATE_*` knob and loads only the `libghostty-vt.dylib` in Resources whose SHA-256 is the one embedded at build time. It uses `~/Library/Application Support/sshgate` (`touchid.json`, in the format the Electron app wrote, so Touch ID carried over; `theme.json`) and the hub's socket and vault.
- Calls off the UI thread (`view/ask.go`): `ask`/`tell` run the work and bring the answer back through `Update`, and the caller names when it is too late as it asks: `whileHub` (the hub stopped; for tabs and jobs, which outlive a lock), `whileScreen` (the screen changed, so also lock then unlock; for dialogs and lists, which a lock drops), a `latest` for a read that only the newest counts, or nil (an unlock, a decision). Do not write `go func` with `a.Update` by hand; `dial` is the exception, since a late terminal must be closed. An answer touches its own dialog only if that is still the open one.
- View tests: folds (`Collapsible`) and audit row details animate, so what they show has no size until `tt.Advance`; use `clickFold` (`view/editor_test.go`) and `tt.Advance`, never a wall-clock wait (the Tester's clock does not follow it). `./view` takes about 6 minutes under `-race`.
- Background mode (`cmd/sshgate-app/background.go`, macOS only): a window close hides the window and the Dock icon (`Dock.Hide`), `OnBeforeQuit` sets `quitting` so Cmd+Q, the tray's Quit and SIGTERM still close it, and the tray's Show, a notification click and `OnActivate` call `showWindow` (`Dock.Show`, restore, show, focus). The hub and the unlocked vault keep running until the idle lock.
