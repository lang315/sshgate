---
paths:
  - "**/*_test.go"
  - "internal/sshx/sshtest/**"
  - "app/scripts/**"
  - "scripts/**"
---

# Opt-in live tests and dev tools

```bash
SSHGATE_LIVE_SSH=1 go test ./internal/hub -run TestLiveImportConnect -v   # opt-in: import your real ~/.ssh/config into a throwaway vault and open a terminal on each host ("1" = all, or a comma-separated alias list); skipped otherwise
SSHGATE_LIVE_VAULT=1 go test ./internal/hub -run TestLiveVaultConnect -v -count=1   # opt-in: open a terminal on each server of a copy of your real vault (SSHGATE_STORE, else ~/.config/sshgate/servers.json); asks the master password on /dev/tty, never writes the real vault
SSHGATE_LIVE_REDACT=1 go test ./internal/hub -run TestLiveRedact -v -count=1   # opt-in: run fixed read-only commands (env, cat of .env/credential files, git config, docker inspect) on each POSIX server of a copy of your real vault and mask the output as the hub does; prints one `host <name>: bytes=N private_key=N password=N secret=N auth_header=N url_password=N token=N` line per host, never output; fails on a tripwire (unmasked PEM, bearer, AKIA/ghp_/glpat-/xox token, vault secret), on an unreachable host, and when no host was checked; asks the master password on /dev/tty, never writes the real vault
SSHGATE_LIVE_SE=1 go test ./internal/sekey -run TestLiveSecureEnclave -v -count=1   # opt-in: makes a real Secure Enclave key on this Mac through the built `sshgate-touchid` and signs with it; skipped otherwise (the lock-screen case is a hand check)
SSHGATE_BENCH=1 [SSHGATE_BENCH_RTT=0,20,100,200] go test ./internal/hub -run TestTransferSpeed -v -count=1 -timeout 60m   # opt-in: SFTP transfer speed through the hub (app job flow and AI transfer, upload and download, 100 small files and one 64 MiB file) behind an in-process latency relay (`latencyRelay`, a delay line of RTT/2 per direction); prints one `path=... dir=... load=... rtt=...ms files=N bytes=N plan=S run=S total=S files/s=F MiB/s=M` line per case (`plan`/`run` on the job path only, `-` for AI; rates from `total`); takes tens of minutes at the default RTTs; skipped otherwise
SSHGATE_BENCH_OPENSSH=1 [SSHGATE_BENCH_RTT=0,20,100,200] [SSHGATE_BENCH_OPENSSH_N=0] [SSHGATE_BENCH_OPENSSH_DIR=upload|download|upload,download] [SSHGATE_BENCH_OPENSSH_PATH=job|ai] [SSHGATE_BENCH_OPENSSH_MIB=64] [SSHGATE_BENCH_OPENSSH_RUNS=1] go test ./internal/hub -run TestOpenSSHSpeed -v -count=1 -timeout 60m   # opt-in: one large file uploaded or downloaded by an app job (`_PATH` `job`, the default), or uploaded by an auto-allowed AI upload (`ai`; an AI download never splits, so `ai` with `download` is skipped), to or from the system `/usr/sbin/sshd` (a private instance on loopback, `sftp-server`) behind the latency relay, one `RESULT` line per run; `_N` is a comma-separated list of channel counts (0 = the shipped constants, 1 = no split), `_MIB` the file size, `_RUNS` runs per cell; skipped without sshd
go test ./internal/config -run TestRedactCorpus -update   # rewrite the redaction goldens (internal/config/testdata/redact/*.want); review every changed "# counts:" line
(cd app && ./scripts/make-icon.sh)   # macOS, python3 with Pillow: rebuild app/icon/icon.png and icon.icns from app/icon/icon-source.png (a square image, shield centred; outputs are committed); fails when the shield is not centred in the source
(cd app && ./scripts/build-touchid.sh)   # macOS: build <repo root>/sshgate-touchid (Touch ID helper from app/native/touchid/main.swift, ad-hoc signed; gitignored); package-mac.sh runs it and copies it into Contents/Resources
(cd app && SSHGATE_LIVE_HOST=<server> MYGO_GHOSTTY_VT=$PWD/build/natives/libghostty-vt.dylib go test ./view -run TestLiveFiles -v -count=1)   # opt-in: slice 3a checklist against a real host from a copy of your vault (SSHGATE_STORE, else the default; Windows OpenSSH hosts too); asks the master password on /dev/tty; remote writes only in <home>/sshgate-e2e-<ms>
(cd app && SSHGATE_LIVE_HOST=<server> [SSHGATE_LIVE_TUNNEL_TARGET=127.0.0.1:<sshd port>] go test ./view -run TestLiveTunnels -v -count=1)   # opt-in: slice 3b exit gate from a copy of your vault; a local and a SOCKS5 tunnel must carry the target's "SSH-" banner (default 127.0.0.1:22 as seen from the server), across a lock
go run ./internal/sshx/sshtest/sshtestd -write-store=<path> -password=<pw> [-write-known-hosts=<path>] [-sftp-root=<dir>]   # dev/test SSH server: accepts any password, prints PORT=<port>, writes a ready vault; `-write-known-hosts` writes its host key as a known_hosts line; `-sftp-root=<dir>` serves SFTP rooted in `<dir>`, home `<dir>/home`; a shell line `flood <N>` writes N bytes then FLOOD-DONE; an exec of exactly `stdin-echo` writes back its stdin; also serves `direct-tcpip` and loopback `tcpip-forward`
```

If Docker is unavailable, integration tests skip themselves instead of failing. They start `lscr.io/linuxserver/openssh-server` and connect with `Insecure: true`. `cmd/sshgate/e2e_test.go` is the exception: it drives a real bridge → hub → sshd approval flow but fakes the SSH server in-process (`internal/sshx/sshtest`), so it has no `testing.Short()` guard and needs no Docker.
