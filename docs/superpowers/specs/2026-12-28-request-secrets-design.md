# AI asks for secrets, the human types them in the app

Date: 2026-12-28. Status: approved in conversation. The decisions in "Decided" were agreed in conversation; details marked "my call" are the author's.

## Why

An agent deploying an app often needs a secret it must not see, such as a payment provider's API keys. Today it stops and writes "add these two lines to `/home/apps/shop/.env` on the server, do not send the keys in chat, tell me when done". The person then opens a terminal, edits the file, and goes back to the chat.

With this tool the agent asks through sshgate, the person pastes the values into the app on the Mac, the hub writes them into the file, and the agent carries on when the call returns.

## Goals

- A new MCP tool, `request-secrets {server, path, keys, description}`, for `.env`-style files (`KEY=value` lines).
- The values go from the app to the hub to the server. They never reach the MCP door, the bridge, or the AI.
- The file keeps its owner, mode and other lines.
- Many servers, many files, different keys: each call names one server, one file and its own key names, and nothing about them is configured beforehand. Several files mean several calls, each with its own card.

## Decided

| Question | Decision |
|---|---|
| Shape | A tool of its own that only writes the file. No `{{secret:NAME}}` placeholder in `exec`: there the values would pass through a command the AI wrote. |
| Wait | 15 minutes instead of 5, for this request type only. |
| Afterwards | The hub forgets the values. Nothing is saved to the vault. |
| Files that need sudo | Refused with a clear error. |
| Special characters | Plain values are written as typed, others in single quotes; a value holding `'` or a line break is refused. |
| Key already in the file | Its line is replaced in place. The old value is never shown or recorded. |
| Missing file | Created with mode 0600. The folder must exist. |
| Empty fields | Every field must be filled before Write is enabled. |
| Symlink path | Refused. |
| `hub --cli` | Can deny such a request, not fill it. |

## Non-goals

- No entry in the MCP client. The MCP specification forbids form elicitation for API keys, and its URL mode would need a web page, which sshgate no longer has.
- No tool in `--host` mode: there is no app to type into.
- No JSON, YAML or multi-line (PEM) secrets, no removing keys, no editing key names on the card.

## Anti-goals

- A value never goes into an audit record, a log, stderr, an error string, a notification, or a reply to the AI.
- No auto-allow grant ever answers this request. A human always types.

## Known limits

- This keeps secrets out of the chat. It does not stop an agent that can `exec` on the host from reading the file later. Output redaction masks what it recognises: `PAY_PRIVATE_KEY=…` is masked, `PAY_PUBLIC_KEY=…` is not (checked against `RedactPatterns`).
- The vault does not idle-lock while a request is pending, so one request can hold it open for up to 15 minutes.
- The file is checked only after the person presses Write, because checking earlier would let the AI probe files without approval. If the write fails, the values must be typed again.
- Go strings cannot be wiped, so "forgets" means no reference is kept, not that the memory is zeroed.

## Tool

Input: `server`; `path`, absolute and clean (`files.CheckAbs`, at most 4096 bytes, no control or format characters); `keys`, 1 to 20 unique names matching `[A-Za-z_][A-Za-z0-9_]*`, at most 128 bytes each; `description`, as for `exec`.

Success reads like this, with the `created` line only for a new file:

```
wrote 2 keys to /home/apps/shop/.env
added: PAY_PUBLIC_KEY
replaced: PAY_PRIVATE_KEY
created the file (mode 0600)
```

The description tells the agent to use this tool instead of asking for secrets in chat, not to read the values back, and that a running app needs a restart to see them. An older hub answers "method not found", and the bridge says to restart the app, as for `execStdin`.

## Hub

MCP door: `requestSecrets`, request-only, strict params, cancelled by `requestId`. `Hub.RequestSecrets` follows the approval half of `Transfer`:

1. `resolveForAI` (strict: `ErrLocked` under soft lock too), then validate. A su-password host is refused, since SFTP runs as the login user. `autoStart` is never called.
2. `broker.Submit` with `Request.Secrets {path, keys}` and a per-request expiry of 15 minutes (`broker.Request` gains an expiry that overrides the broker's; it is not sent to the UI).
3. After approval: count as running, check ctx, resolve again, and refuse with `ErrServerChanged` when the target or host key changed, or when a su password was saved meanwhile.
4. Write over a fresh SFTP channel with a 30 s timeout (my call), closing the channel on timeout or cancel as `runTransfer` does.
5. Write one audit record for every decided or expired request: `kind: "file"`, action `secrets`, `remote: [path]`, a new `keys` field with the names, plus `client`, `description`, `outcome`, `reason`, `waitMs`. As for `exec`, validation, lock and withdrawn requests write none.

UI door: `decide` gains `values: {KEY: value}`, and the protocol goes to 17.

- `allowed` on a secrets request needs exactly the requested keys, all valid; otherwise it is refused and the request stays pending, so the person can correct a value.
- `values` on any other request is refused, as is `sent_to_tab` on a secrets request.
- `Decision` carries the values only to the waiting `Submit`. The `decided` event is sent without them, and the field is `json:"-"`.

## Writing the file

One function in `internal/files` (my call on the name: `SetEnv(ctx, client, path, values)`), which returns the added and replaced keys and whether it created the file. It hides everything below.

**Values.** 1 byte to 8 KiB. Control and format characters and `'` are refused. The app trims surrounding whitespace, which is nearly always a paste accident (my call). A value made only of ASCII letters, digits and `_-./:@%+=,` is written as is; anything else goes in single quotes. `docker run --env-file` keeps those quotes as part of the value, so the card says when a value will be quoted.

**Existing file.** It must be a regular file of at most 32 KiB with no NUL byte.

- A line sets a key when it is `KEY=`, with optional leading spaces and `export ` (or `export` and a tab), which are kept, and optional spaces or tabs around the `=`. A replaced line is written as `KEY=value` after what was kept, so `KEY = value` is replaced and the file never gets the key twice. Commented lines do not count.
- Refused, naming the key: a key set twice, or one whose current value opens a quote that does not close on its line. Replacing either could break the file.
- A quote that any key's value opens and its line does not close is followed to the line that closes it. A requested key set on a line inside it is refused by name, whether or not it is also set outside one: some `.env` readers have no multiline values, so either reading could be wrong. A quote that never closes refuses the request, naming the key that opened it, since an appended key would land inside it. A multiline value that closes and holds no requested key is left byte for byte.
- New keys go at the end, after a newline if the last line lacks one. The file's CRLF or LF is kept.
- The write is in place through one open handle: write from offset 0, then truncate to the new length. That keeps owner, mode, ACLs and the inode, so a single-file Docker bind mount still sees the change. `upload`'s temp file plus rename would lose all of these. The size cap, checked on the new content too, keeps the write to one SFTP packet, so a dropped connection cannot leave half the text; one that drops between the write and the truncate can leave old bytes at the end when the file got shorter.

**Missing file.** Written inside a 0700 staging folder, set to 0600, then moved into place without replacing, reusing `makePrivate` and `commitRemote`. When the staging folder cannot be made, the request is refused.

The AI sees fixed texts for the expected failures (no permission, folder missing, symlink, not a regular file, too large, key set twice, open quote) and the generic connection error for the rest. Details go to the audit reason and stderr.

## App

A secrets request is a card in the AI requests column: server and target, `SECRETS`, the path, "replaces a key that is already there", the AI's description marked unverified, then one password field per key labelled with its name.

- Buttons are **Deny** and **Write**. Write takes a mouse click under the same delay rule as Allow, and needs every field filled. Enter in a value field moves to the next one; it neither writes nor denies.
- A new card never takes the focus.
- With several requests waiting, each card keeps its own values, and a value typed in one never shows in another. The server name and path stand at the top of the card, above the fields, so a key is not pasted for the wrong server.
- Typed values live only in the card's state. They are dropped when the request is decided, expires or is withdrawn, and on lock or a hub stop. A refused `decide` keeps them.
- The audit view shows `<server>: wrote <keys> to <path>`.

`hub --cli` prints the path and keys. `a` and `s` on such a request print that it needs the desktop app, and `d` denies.

## Tests

- `files`: add, replace, both; `export`, CRLF, no final newline, commented key; quoting; each refusal leaves the file byte-identical; mode, owner and inode kept (Docker integration test); new file is 0600; missing folder; symlink.
- `broker`: per-request expiry; values reach `Submit` and not the event; missing, extra or invalid values leave the request pending.
- Hub: a grant does not answer it; locked, soft-locked, su and server-changed refusals; cancel by `requestId`. One test sends a marker value through a full run and a failed run, then searches the audit file, stderr, every UI notification and the MCP reply for it.
- App: Write disabled until all fields are filled; two cards for different servers with the same key name keep separate values, and each write reaches its own server; Enter does not submit; values dropped on lock and withdrawal; a flow test on a real hub and `sshtestd`.

## Build order

Branch from `sshgate/main`, which has `run-ci`; local `main` is 5 commits behind it.

One branch and one PR, so `main` never has the tool without the card. Three tickets, in order:

1. The tool, the hub and both doors, `hub --cli`, audit, and adding new plain-valued keys to an existing file; every other file case is refused. Rule files (`hub-doors.md`, a new `request-secrets.md`) and `CLAUDE.md`'s tool list.
2. The app card and the audit view row.
3. Replacing a key, quoting, creating the file, their notes on the card, and `README.md`.

The open branch `feat/mcp-instructions` adds a usage guide for agents; it needs one line about this tool.
