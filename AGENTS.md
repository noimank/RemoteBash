# AGENTS.md

This file provides guidance to  ZCode when working with code in this repository.

## Commands

```bash
# Build
go build -o remotebash ./cmd/remotebash/

# Build stripped
go build -ldflags="-s -w" -o remotebash ./cmd/remotebash/

# Cross-compile (output to build/)
./scripts/build.sh                  # Linux/macOS
.\scripts\build.ps1                 # Windows

# Run
./remotebash --port 24587           # HTTP transport (dashboard + MCP on same port)
./remotebash --transport sse --port 24587
./remotebash --debug                # slog LevelDebug

# Test
go vet ./...
go test -race ./... -count=1        # race detector recommended
```

Tests live alongside source under `internal/`. Use `go get <pkg>` / `go mod tidy` for dependencies.

## Architecture

```
cmd/remotebash/main.go     CLI entry point
internal/
  config/                   Flag parsing, ServerConfig, Validate()
  server/                   HTTP server assembly, routing, recovery middleware
  api/                      REST handlers (clients CRUD, audit, logs) + WebSocket terminal
  mcp/                      MCP server + 4 tools (remote_shell, interrupt_remote_command, list_remote_clients, data_transfer)
  ssh/                      PersistentShell (PTY bash), RemoteSession (SSH lifecycle), relay, safe_rm
  manager/                  ConnectionManager — session registry, lifecycle, audit, warm-up
  database/                 Pure-Go SQLite (modernc.org/sqlite): schema, CRUD, slog→DB handler
  models/                   Shared types (Client, AuditEntry, API request/response)
web/                        //go:embed templates + vendored static files (xterm.js, Tailwind)
```

A single `net/http.ServeMux` hosts everything on one port: dashboard, audit, guide, logs, REST API, MCP, WebSocket terminal, and static files. Recovery middleware catches panics. `BASE_URL_PREFIX` env/flag mounts the app under a sub-path for reverse-proxy deployment.

### Persistent interactive shell

Commands run on a **single long-lived PTY shell** (the account's `$SHELL`, typically bash or zsh), not `/bin/bash -c` per call. The framing is deliberately **POSIX-only** — no PS1, `PROMPT_COMMAND`, `trap`, or readline/zle dependency — so bash, zsh, dash/ash and busybox `sh` behave identically:

- `Run(command, timeout)` wraps the command between sentinel tokens; the reader goroutine scans for the done sentinel and captures exit code + cwd.
- **Sentinels live in shell variables, not in payload text**: `initPayload` seeds `__rbsh_st` / `__rbsh_dn` once, and `buildPayload` prints frames through those variables. A shell that echoes its input (zsh's zle does, even with `stty -echo`) therefore cannot reproduce a sentinel, so an echoed payload can never be mistaken for framing.
- **Shell tracing/verbose never persists across calls**: every payload begins with `set +x; set +v`, and `quietTerminal` does the same at startup. A command that ran `set -x`/`set -v` (a debugging session, or an rc file) would otherwise make the shell print the whole wrapper — framing trailer included — into every later capture. The first command's own trace lands before the start sentinel and is discarded by the scanner; tracing enabled *inside* a command still applies to the rest of that command, and `cleanOutput` strips its wrapper-trailer trace. Do not restore the option afterwards: this is a machine channel, not a debugging console.
- **Startup is verified, not assumed**: `waitReady` blocks until the login shell stops emitting output (a motd / `Last login:` banner can otherwise swallow the init lines), then `seedSentinels` re-sends and *confirms* the sentinel variables took effect (up to 5 attempts). Without this, slow-rc hosts silently lose framing.
- MCP path: input echo, line editors, and shell tracing disabled via `quietTerminal` (stty -echo + `set +o emacs/vi` + `unsetopt zle` + `set +x; set +v`, prompts blanked), wide PTY (1000 cols), output cleaned via `normalizeOutput` (strip ANSI, normalise line endings, strip cursor-movement sequences).
- Browser terminal path: echo on, raw byte pass-through via `FeedRaw` + `AttachTap` — xterm.js renders colours/cursors.
- Runaway output bounded at 8 MiB (64 KiB head + notice + 32 KiB tail).
- **Execution limit** (`DefaultExecTimeout`, 10m) is a watchdog for abandoned/hung commands, not a work-time limit. Escalation ladder: at the limit send ^C (`\x03` → SIGINT to the foreground process group), wait `InterruptGrace` (5s) for the pending command to resolve; only if it doesn't does `Close()` tear the shell down. `RemoteSession.Interrupt` (MCP `interrupt_remote_command`) is the same ladder on demand.
- **^C aborts the payload line** — every interactive shell discards the rest of the current input line when ^C interrupts a foreground job, so the payload's own done sentinel never prints. `SendInterrupt` therefore writes ^C and then a **probe line** printing a complete done frame with exit 130 and the live `$PWD`. The now-idle shell reads and executes the probe on every shell alike, so interruption never depends on how a prompt is rendered. Teardown only happens if the probe frame doesn't appear within `InterruptGrace` (commands that ignore ^C, nested interactive shells).
- **Busy rejection**: `Exec` uses `execLock.TryLock()` — a second command while one is running fails immediately with the running command + elapsed time. Commands are never queued (a client that gave up waiting must not leave a phantom queued execution).

**PersistentShell concurrency**: a single `sync.Mutex` protects all mutable state. `Run()` dispatches under the lock, then waits on the result channel *without* the lock. The `readerLoop` goroutine acquires the lock briefly to append bytes and scan.

### RemoteSession lock order (never violate)

```
execLock → connectLock → shellLock → connMu
```

- `execLock` serialises `Exec` callers (`TryLock` for the busy check; held for the whole command)
- `connectLock` serialises Connect vs Disconnect
- `shellLock` guards shell, shellType, homeCache, cwd
- `connMu` (RWMutex) guards conn + keepaliveDone; all reads via `snapshotConn()`

The persistent shell's own `mu` is independent of this chain. `Interrupt` deliberately skips `execLock` (the pending `Exec` holds it while parked in `waitForResult`) — it takes only `shellLock` to fetch the shell pointer, then polls `PendingInfo` for the unwind.

### Connection lifecycle

Lazy connect on first `Exec()`. SSH errors trigger `Disconnect()`; next call reconnects. Two-layer keepalive: TCP `SO_KEEPALIVE` (15s) + SSH global request every 30s (`wantReply=false`). `WarmUp()` async-connects enabled clients at startup.

### Database

Pure-Go SQLite (no CGO) with WAL + foreign_keys + busy_timeout, single-writer pool. Three tables: `clients`, `audit_log`, `server_log`. Schema migration on every open (`IF NOT EXISTS`). Column names in dynamic UPDATE validated against whitelist.
