---
paths:
  - "internal/hub/hosts.go"
  - "internal/hub/import.go"
  - "internal/sshconfig/**"
  - "internal/config/update.go"
  - "internal/config/store.go"
  - "internal/config/server_input.go"
  - "internal/config/hostkey_store.go"
  - "app/view/editor.go"
  - "app/view/importsheet.go"
---

# Hub: host writes and import

- `Hub.writeVaultLocked` (`hosts.go`) is how the hub changes the vault: key, `config.Update`, reload, all under the `h.mu` the caller holds, so no lock lands inside a write (`TestVaultCannotLockDuringAWrite`; add a new kind of write there). `written` true with an error means only the reload failed: the change stands, so audit it and finish. Exceptions: `vault.create` (no key yet) and `recordTrust` (`config.RecordHostKey`), which hold `h.mu` the same way. `checkWritable` only refuses early.
- Host writes (`hosts.go`): `vault.create` derives the key once and saves, reloads, and unlocks in one `h.mu` section (kept servers lose `aiVisible` and their host-key pins; a KDF-less file with `Enc*` fields is refused; it is refused while the file or the hub's in-memory copy has a KDF, so a vault whose file went missing is not replaced). `servers.save`/`delete`/`forgetHostKey` need an unlocked vault (`writeKeyLocked`: `ErrLocked` or "create a vault first") and hold `h.mu` across their own `config.Update`, the `Reload` that follows, and ending the server's auto-allow grant, so they serialize with `servers.setAutoAllow` and any grant still armed when that section runs provably predates the write and is ended unconditionally (a rename ends it under both the old and new name); a failed post-write reload is returned to the caller (the write itself stands). The hub remembers the last reload error (a vault file that went missing counts as one: the hub keeps the last good copy and writes still fail, since `config.Update` will not sign a KDF-less file; a missing file when there never was a vault is just "no vault"), and `status` reports it as `storeError`, a fixed message with nothing from the file, which the app shows as a red banner until a reload succeeds. A save closes the server's connection (`Registry.Close`) only when the stored server changed beyond `aiVisible` (`dialChanged`), and denies its pending AI requests ("server changed"). Each writes a `kind: "config"` audit record (`broker.ConfigRecord`), never a secret.
- Import (`import.go`, `internal/sshconfig`): `import.scan` lists every alias in `~/.ssh/config` (`Options.SSHConfigPath`, `hub --sshConfig`; `Include` followed, patterns dropped) and resolves each with `ssh -G` (found with `exec.LookPath`, 5 s timeout, never dials): the first `IdentityFile` holding a private key gives key auth (agent auth instead when the key is encrypted and the ssh-agent holds it, as ssh would sign with that copy), else agent; `ProxyJump`/`ProxyCommand` hosts are skipped; the pin comes only from your user known_hosts files (`UserKnownHostsFile`, normally `~/.ssh/known_hosts`; `sshx.KnownHostKey`: ed25519, then ecdsa, then rsa; never a revoked or `@cert-authority` key). `import.apply {aliases}` takes names only, recomputes every field, and adds the ready ones as new servers (`aiVisible` false, no secrets) in one `config.Update`, with one `import` config audit record each. Both need an unlocked vault.
