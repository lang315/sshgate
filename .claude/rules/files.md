---
paths:
  - "internal/hub/files.go"
  - "internal/hub/filejobs.go"
  - "internal/files/**"
  - "internal/sshx/sftp.go"
  - "app/view/files.go"
  - "app/view/filejobs.go"
---

# Files: browse, transfer and delete jobs

- Files (`files.go`, `filejobs.go`, `internal/files`): `files.list/mkdir/rename` run on the manager's shared SFTP client (`Manager.SFTP`, its setup bounded by `sftpSetupTimeout`, 30 s); `pinnedClient` refuses an unpinned server before touching the registry. Transfers and deletes are jobs (`files.plan` answers at once — a plan for an id still in use is refused — and walks in the background, `files.planned` is sent under the job lock so `files.done` always follows it, then `files.run {conflict}` → `files.progress`… → `files.done`; `files.cancel` is a notification and works while locked; `files.cancelAll` is main-only; a job stuck planning or running is force-closed after `cancelGrace`, 2 s, by closing its whole SSH channel — `sessionCloser`, since closing only stdin waits on the server), each on its own SFTP channel (`Manager.NewSFTP`). Params are decoded strictly (`strictParams`: exact keys, no duplicates). Remote names are untrusted (one element, UTF-8, `filepath.Localize` for downloads, case clashes are errors); local I/O goes through `os.Root` and local errors never carry absolute paths (`bare()`); files are written to random `O_EXCL` part files (a download's created 0600 locally; an upload's only inside a folder that is already 0700: a folder the run made itself, else a staging folder `.<name>.<random>.sshgate-part/` beside the destination, since `pkg/sftp` has no create-with-mode and a chmod cannot revoke an fd another user opened in between; `makePrivate` keeps an inherited setgid bit, which Linux's chmod would clear, and refuses a folder swapped for a link; a server that refuses `Mkdir` gets the part file beside the destination, chmodded 0600 one round trip after creation, as before), and committed without replacing unless the author chose overwrite; walks never follow symlinks (a selected one is resolved once) and an upload source swapped for a symlink after the plan is refused (`Lstat` + `SameFile`); a folder whose mkdir failed gets none of its files; depth limit 64 levels inclusive; duplicate top-level upload names are rejected; delete never uses `RemoveAll`. `servers.save/delete/forgetHostKey` end a server's jobs (`"server changed"`) before closing its connection. Each job writes start and end `kind: "file"` audit records (local paths included); mkdir and rename write one.
