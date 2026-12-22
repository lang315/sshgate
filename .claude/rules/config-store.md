---
paths:
  - "internal/config/**"
  - "internal/mcpserver/resolve.go"
---

# Connection sources and store crypto

**mcpserver.Deps holds one connection source at a time** (`internal/mcpserver/resolve.go`):
- Standalone `--host` mode: `buildDeps` builds `Deps.CLI` from `config.ParseArgv`'s `--key=value` flags (`--host`, `--user`, `--password`, `--key`, `--sudoPassword`, `--suPassword`, ...) as the `"(default)"` server; it never reads the on-disk store (`Deps.File` stays nil).
- `sshgate hub` builds `Deps.File` from the on-disk store and never sets `Deps.CLI`; there's no `"(default)"` server through the hub.
- `Deps.Resolve(name)` for a `keychain` server (hub only) finds the key by `KeyName` and decrypts its blob with `config.KeyBlob` under `deps.MasterKey`; with no key it fails with "vault locked; unlock it in the app", so `IsLocked` treats a `keychain` server as encrypted and a hard lock refuses every new resolve (work already resolved may still sign). It sets `DialConfig.SEKeyBlob`, `PublicKey` and `KeyHelper`.
- `Deps.Resolve(name)` still has both branches (shared code) and turns either source into a `sshx.DialConfig`, decrypting secrets on demand. The file branch serves only the hub: `StrictHostKey`, the stored `HostKeyAlgo`, and no learner. Without a master key, encrypted servers are "locked" and fail with a clear error. Key/agent-only servers still resolve there, but the hub refuses every AI exec, and every UI-door `term.open`, while the vault is locked (hard-locked; under soft lock, hosts with a live grant run auto) — its MAC is unchecked until unlock — and `listServers` then reports every server locked (under soft lock, `ServersForMCP` reports a host with a live grant not locked). Under soft lock the key is not in `deps.MasterKey` but in `h.autoKey`, so `Deps.IsLocked` is true for every encrypted server; `resolveAutoLocked` resolves on a copy of the deps that carries it. A store with no KDF (no file, or a KDF-less one) is "no vault" to the hub (`noVaultLocked`): it was never MAC'd, so `listServers` is empty, AI exec fails with `ErrNoVault` (audited, never dialled), and `term.open` fails with "create a vault first"; `vault.create` is the only way forward.

**Store crypto** (`internal/config/crypto.go`, `store.go`):
- Argon2id derives the master key, and the KDF params plus a verifier blob are stored in the file; the KDF returns its 64 MiB work area to the OS after each derive (`debug.FreeOSMemory`; on darwin `GOMAXPROCS` is lowered to the KDF parallelism around the derive and release, empirical with the mechanism unknown, serialized by a mutex).
- A Keychain key blob is encrypted as `config.Encrypt(masterKey, "keychain/"+Name+"/blob", aad, base64(blob))` with `aad = Version|"keychain"|Name|PublicKey` (`keyBlobAAD`), so a blob copied onto another entry or a swapped public key fails to decrypt. The new auth value is `"keychain"` (`Server.KeyName`; `ApplyServer` clears `KeyName` for any other auth, as it clears `KeyPath` for any auth but `key`). The vault `Version` is not bumped (it is in every AAD); `Keys` and `KeyName` are `omitempty`, so a file without keys marshals as before, and an older sshgate refuses a file with keys with "config MAC mismatch".
- Each secret field uses AES-GCM with an HKDF subkey labelled `"<serverName>/<field>"`. Its AAD binds version, name, field, host, port, user, and auth (`AADFor`). Renaming a server or changing host/port/user/auth therefore invalidates its ciphertexts. `config.ApplyServer` (the hub's `servers.save`; `ServerInput` secrets are write-only: nil keeps, "" clears) re-encrypts a kept secret only when its AAD changes, and on a host or port change drops the pin and every secret not re-supplied.
- A whole-file HMAC (`MAC`) is checked on load when a master key is present. `Save` bumps `Revision`, recomputes the MAC, and writes atomically (temp file, then rename, mode 0600).
- A corrupt or unreadable store is a hard error in both modes and is never overwritten.
