---
paths:
  - "internal/hub/secrets.go"
  - "internal/files/env.go"
  - "internal/broker/broker.go"
  - "internal/config/sanitize.go"
  - "internal/hub/mcpdoor.go"
  - "internal/hub/uidoor.go"
  - "internal/mcpserver/bridge.go"
  - "app/view/secrets.go"
  - "app/view/approvals.go"
---

# request-secrets: the AI asks, a human types

- `request-secrets {server, path, keys, description}` (spec `2026-12-28-request-secrets-design.md`) is a bridge tool over the MCP door's `requestSecrets` (request-only, strict params, cancelled by `requestId`; a hub that predates it answers "method not found" and the bridge says to restart the app). `Hub.RequestSecrets`: `resolveForAI` (strict: `ErrLocked` under soft lock too) → `validateSecrets` (`files.CheckAbs`, at most 4096 bytes, no control or format character and no space at the end, which the approver could not see; 1 to 20 unique keys matching `[A-Za-z_][A-Za-z0-9_]*`, at most 128 bytes) → a su-password host refused (`ErrSecretsSu`) → `broker.Submit` with `Request.Secrets {path, keys}` and `Request.Expiry` 15 minutes (`secretsExpiry`; not sent to the UI; every other request keeps the broker's 5) → re-resolve, `ErrServerChanged` on a target or pin change, `ErrSecretsSu` for a su password saved meanwhile → `writeSecrets`. It never calls `autoStart`: no grant answers it, a human always types. Do not add one.
- Values: the UI door's `decide` takes `values: {KEY: value}`. `checkDecision` (broker) runs under the broker's lock before the request leaves the queue: `allowed` needs exactly the requested keys, each passing `config.ValidateEnvValue`, else the error goes to the UI and the request stays pending; `sent_to_tab` is refused (`ErrSendToTabSecrets`), as are `values` on any other request (`ErrValuesNotAsked`); a denial drops them. `Decision.Values` is `json:"-"` and reaches only the waiting `Submit`; the `decided` event is sent without it.
- A value never goes into an audit record, a log, stderr, an error, a notification or the AI's reply. No validation error quotes one, and after the values went out `writeErr` keeps only the code of an SFTP status error, since the server chooses its text and could quote them. `TestEndToEndRequestSecretsLeaksNothing` (`cmd/sshgate`) runs the real bridge and hub with marker values through a good and a failed write and searches every output; extend it with any new output path.
- `files.SetEnv` hides the file rules: `Lstat` (a symlink as the last path element, or anything but a regular file, refused), one read-write handle whose fstat must match (`sameRemoteFile`), at most 32 KiB before and after (one SFTP packet), no NUL byte, then new keys (sorted) at the end with the line ending of the file's last one, written from offset 0 and truncated, so owner, mode, ACLs and inode stay. ctx is not checked between the write and the truncate. A key already there (after blanks and `export `; comments do not count), a value that needs quoting and a missing file are refused for now. A refusal is a `files.EnvError`, fixed text the AI may see; anything else reaches it as `forAI`'s generic text.
- `writeSecrets` uses its own SFTP channel, 30 s (`secretsWriteTimeout`), closed `cancelGrace` after a timeout or cancel, and sits in the job set as an `aiTransfer`, so a server save, delete or forgetHostKey ends it with `ErrServerChanged`.
- Audit: one `kind: "file"` record, action `secrets`, for every decided or expired request, with `remote: [path]`, `keys` (names), `client`, `description`, `outcome`, `reason`, `waitMs`; validation, lock, su and withdrawn requests write none, and neither does a hub with no vault (unlike exec and transfers).
- `hub --cli` shows the path and keys and can only deny: `a` and `s` print `cliSecretsMsg`.
- App card (`app/view/secrets.go`, drawn by `buildItem`): the typed values live only in `dialogs.secrets[id]`, which `prune` (decided, expired, withdrawn, hub stop), the `locked` note and `dropDialogs` drop; never copy them into other state, an error or a log. Write is a mouse-only button under Allow's delay, enabled once every trimmed field is filled, and sends `hubapi.Client.Fill` (the only call that sends `values`); Enter in a field moves to the next. No Send to tab, no Allow, no `AutoFocus`. The audit row says "wrote" only for outcome `allowed`, else "write".
