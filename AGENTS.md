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

Commands run on a **single long-lived PTY bash shell**, not `/bin/bash -c` per call:

- `Run(command, timeout)` wraps the command between sentinel tokens; the reader goroutine scans for the done sentinel and captures exit code + cwd.
- MCP path: echo disabled, wide PTY (1000 cols), output cleaned via `normalizeOutput` (strip ANSI, normalise line endings, strip cursor-movement sequences).
- Browser terminal path: echo on, raw byte pass-through via `FeedRaw` + `AttachTap` — xterm.js renders colours/cursors.
- Runaway output bounded at 8 MiB (64 KiB head + notice + 32 KiB tail).
- **Execution limit** (`DefaultExecTimeout`, 10m) is a watchdog for abandoned/hung commands, not a work-time limit. Escalation ladder: at the limit send ^C (`\x03` → SIGINT to the foreground process group), wait `InterruptGrace` (5s) for the pending command to resolve; only if it doesn't does `Close()` tear the shell down. `RemoteSession.Interrupt` (MCP `interrupt_remote_command`) is the same ladder on demand.
- **^C aborts the payload line** — interactive bash discards the rest of the line after an interrupted foreground job, so the done sentinel never prints after a successful ^C. Detection therefore relies on the prompt: `buildPayload` seeds PS1 with a per-command marker (`__RBSH_IDLE__<token>:$PWD@@`, `$PWD` expanded at prompt time) BEFORE the interruptible `eval`; when the shell reprints its prompt, `scanLocked` resolves the pending command with exit 130, partial output and the real cwd — the session (cwd/env) survives. Teardown only happens if the marker doesn't appear within `InterruptGrace` (commands that ignore ^C, nested interactive shells).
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
