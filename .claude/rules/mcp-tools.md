---
paths:
  - "internal/mcpserver/tools.go"
  - "internal/mcpserver/server.go"
---

# Standalone --host tools

**MCP tools** (`internal/mcpserver/tools.go`): the `--host`-mode tool set. `runExec` validates the command (`SanitizeCommand` rejects control characters and enforces `--maxChars`; `exec` takes `stdin` (`ExecInput.Stdin`), checked with `config.ValidateStdin` and refused on a su-password host, while `sudo-exec` (`SudoInput`) does not), appends the description as a shell comment, resolves the server, and runs it. Output and errors pass through `config.Redactor`, which masks every secret in the `DialConfig`; output then goes through `config.RedactPatterns` and the cap together (`FormatExec` → `config.RedactCapStreams`) and ends with the same `note:` line as the bridge.
