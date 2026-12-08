package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// Default PTY dimensions.
const (
	defaultCols = 200
	defaultRows = 50
	readChunk   = 4096

	// mcpShellCols is the PTY width for the MCP exec shell. The kernel PTY
	// never inserts output-side wraps (only ONLCR), so raw cat/echo output is
	// width-independent; but programs that probe the terminal width and lay
	// out to it (ls columns, ps/table width, text wrappers) produce fewer
	// ambiguous wraps at a wide width — better fidelity for the agent.
	mcpShellCols = 1000
)

// TTY opcode for ECHO (RFC 4254 §8).
const ttyOpEcho = 53

// Framing sentinels.
const (
	startPrefix = "__RBSH_START__"
	donePrefix  = "__RBSH_DONE__"
	readyMarker = "__RBSH_READY__"

	// Interrupt exit code, reported for a command resolved by the probe line
	// rather than by its own done sentinel.
	interruptExitCode = 130
)

// quietTerminal silences input echo and shell tracing for every supported
// shell. stty -echo covers the kernel; set +o emacs/vi disables bash/ksh/readline
// line editing and unsetopt zle disables zsh's. `set +x; set +v` disables the
// shell's own xtrace/verbose, which a debugging command or an rc file can leave
// on: tracing makes the shell print the command wrapper — framing included —
// into the captured output. Each shell ignores the idiom it does not know (the
// resulting stderr is discarded), so no branching on shell identity is needed
// and a shell with no line editor is unaffected.
//
// Prompt variables are blanked in the same step: the MCP shell needs no prompt,
// and an empty prompt keeps shell-rendered prompt fragments out of the captured
// output. PS1..PS4 are POSIX/bourne; PROMPT/RPROMPT/RPS1 and the promptcr/sp
// options are zsh's, where PS1 alone does not control the rendered prompt.
// Assigning them in shells that lack them is harmless.
const quietTerminal = "set +x; set +v; " +
	"{ set +o emacs; set +o vi; } 2>/dev/null; " +
	"{ unsetopt zle; } 2>/dev/null; " +
	"stty -echo 2>/dev/null; " +
	"PS1=''; PS2=''; PS3=''; PS4=''; " +
	"PROMPT=''; RPROMPT=''; RPS1=''; " +
	"PROMPT_EOL_MARK=''; " +
	"{ unsetopt promptcr; unsetopt promptsp; } 2>/dev/null; " +
	"true"

// Max bytes to buffer when the terminal path is active (512 KiB).
const terminalBufMax = 512 * 1024

// Max output buffered for a single pending MCP command (2 MiB).
// When exceeded, the buffer is truncated: head 32 KiB + notice + tail 16 KiB.
// This prevents OOM from runaway output commands like "cat /dev/zero".
// Head+tail total is ~12K tokens — enough context for an agent to decide
// whether to re-run with head/tail or redirect to a file.
const (
	maxOutputBytes = 8 * 1024 * 1024
	headKeepBytes  = 64 * 1024
	tailKeepBytes  = 32 * 1024
)

// truncationNoticeFmt is inserted into the command output when maxOutputBytes
// is exceeded. The %d verb receives the number of bytes omitted.
const truncationNoticeFmt = "\n\n[RemoteBash: output truncated — %d bytes omitted. " +
	"Use head/tail or redirect to a file (> /path/to/file) for full output.]\n\n"

// DefaultExecTimeout bounds every remote_shell execution. It is a watchdog
// for a command the agent walked away from (e.g. stuck on an interactive
// prompt), not a work-time limit — legitimate long work belongs in the
// background (nohup … &) where it is invisible to the watchdog.
const DefaultExecTimeout = 10 * time.Minute

// InterruptGrace is how long a ^C-signalled command has to unwind (print its
// done sentinel) before the shell is torn down. Shared by the watchdog in
// waitForResult and RemoteSession.Interrupt.
const InterruptGrace = 5 * time.Second

// ── ANSI stripping ────────────────────────────────────────────────────

var ansiRe = regexp.MustCompile(
	"\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)" + // OSC ... BEL / ST
		"|\x1b[@-Z\\\\-_]" + // single-char ESC X
		"|\x1b\\[[0-9;?]*[ -/]*[@-~]", // CSI ...
)

// StripANSI removes ANSI escape sequences from binary data.
func StripANSI(data []byte) []byte {
	return ansiRe.ReplaceAll(data, nil)
}

// crlfRunRe matches one or more CRs immediately followed by a single LF
// ('\r\n', '\r\r\n', '\r\r\r\n', …). Collapsing the whole run to one LF
// prevents a PTY's ONLCR translation from doubling pre-existing CRLF
// endings (e.g. a Windows text file under `cat`) into blank lines.
var crlfRunRe = regexp.MustCompile(`\r+\n`)

// ── PersistentShell ───────────────────────────────────────────────────

// TapCallback receives raw PTY output bytes for the browser terminal path.
type TapCallback func(chunk []byte)

// TapHandle is a unique identifier for a registered tap, returned by AttachTap.
type TapHandle int

// PersistentShell manages a single long-lived interactive PTY bash shell
// on an SSH connection.
//
// Concurrency model:
//   - s.mu protects all mutable state: buf, pending, ready, closed.
//   - s.tapsMu protects the taps slice.
//   - readerLoop is a single goroutine; it acquires mu, reads+scans,
//     then releases mu before firing tap callbacks.
//   - Run() serialises callers via mu; it sets pending under mu, then
//     the readerLoop's scan() resolves it under mu.
//   - Close() takes mu and tears everything down.
type PersistentShell struct {
	conn           *gossh.Client
	session        *gossh.Session
	stdin          io.WriteCloser
	stdout         io.Reader
	cols, rows     int
	safeRm         bool
	initScript     string
	promptTemplate string
	shellType      string // detected at startup: ash, bash, dash, zsh, etc.

	mu      sync.Mutex
	buf     []byte
	pending *pendingCmd
	ready   *readyState
	closed  bool

	taps    []tapEntry
	tapsMu  sync.RWMutex
	nextTap TapHandle

	ctx    context.Context
	cancel context.CancelFunc
}

type readyState struct {
	done chan struct{} // closed when init is complete
}

type tapEntry struct {
	cb     TapCallback
	handle TapHandle
}

type pendingCmd struct {
	pattern   *regexp.Regexp
	token     string // cached for fast done-prefix scanning via bytes.LastIndex
	result    chan cmdResult
	command   string    // original command text, for busy-rejection diagnostics
	startedAt time.Time // ditto
}

type cmdResult struct {
	rawOutput []byte
	exitCode  int
	cwd       string
	err       error
}

// NewPersistentShell creates an unstarted PersistentShell.
func NewPersistentShell(conn *gossh.Client, cols, rows int, safeRm bool,
	initScript, promptTemplate string) *PersistentShell {

	ctx, cancel := context.WithCancel(context.Background())
	return &PersistentShell{
		conn:           conn,
		cols:           cols,
		rows:           rows,
		safeRm:         safeRm,
		initScript:     initScript,
		promptTemplate: promptTemplate,
		ready:          &readyState{done: make(chan struct{})},
		ctx:            ctx,
		cancel:         cancel,
	}
}

// Start opens the PTY bash shell and initialises the selected mode.
func (s *PersistentShell) Start() error {
	session, err := s.conn.NewSession()
	if err != nil {
		return fmt.Errorf("new session: %w", err)
	}
	s.session = session

	// MCP path disables echo to prevent PTY echo of sentinel wrapper lines.
	modes := gossh.TerminalModes{}
	if s.promptTemplate == "" {
		modes[ttyOpEcho] = 0
	}

	if err := session.RequestPty("xterm-256color", s.rows, s.cols, modes); err != nil {
		session.Close()
		return fmt.Errorf("request pty: %w", err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return fmt.Errorf("stdin pipe: %w", err)
	}
	s.stdin = stdin

	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		return fmt.Errorf("stdout pipe: %w", err)
	}
	s.stdout = stdout

	if err := session.Shell(); err != nil {
		session.Close()
		return fmt.Errorf("start shell: %w", err)
	}

	go s.readerLoop()

	// Wait for the shell to take over the terminal before writing anything.
	// session.Shell() returns as soon as the request is sent; the remote login
	// shell still has to run its rc files and print its first prompt. Bytes
	// written in that window are consumed by the login process, not the shell:
	// on hosts with a slow rc (or a motd banner) the init lines get swallowed or
	// replayed twice, leaving the sentinel variables unset — which then breaks
	// every command's framing. Waiting for the first prompt removes the race.
	if err := s.waitReady(); err != nil {
		s.Close()
		return err
	}

	// Step 1 — Quiet the terminal BEFORE the init payload. stty -echo stops the
	// kernel from echoing; it does not stop a line editor (zsh's zle, bash's
	// readline in some modes) from redrawing input itself. Turning both editors
	// off is attempted unconditionally: each shell ignores the idiom it does not
	// know, and zle must be off or every payload line is echoed back.
	if err := s.sendInit(quietTerminal); err != nil {
		s.Close()
		return fmt.Errorf("disable echo: %w", err)
	}

	// Step 2 — Mode-specific init.
	if s.promptTemplate != "" {
		ps1Cmd := fmt.Sprintf("export PS1='%s'", s.promptTemplate)
		init := fmt.Sprintf(
			"printf '%%s' '%s'; %s; export PS2=''; export PROMPT_COMMAND=; printf '\\r\\033[2K'; true",
			readyMarker, ps1Cmd,
		)
		if err := s.sendInit(init); err != nil {
			s.Close()
			return fmt.Errorf("terminal init: %w", err)
		}
	} else {
		// MCP path: sentinel seeding is verified below by seedSentinels, which
		// also retries. Nothing to send here.
	}

	// Step 3 — Optional init script while echo is OFF.
	if s.initScript != "" {
		if err := s.sendInit("unalias rm 2>/dev/null"); err != nil {
			s.Close()
			return fmt.Errorf("unalias rm: %w", err)
		}
		escaped := strings.ReplaceAll(s.initScript, "'", "'\\''")
		if err := s.sendInit("eval '" + escaped + "' 2>/dev/null; true"); err != nil {
			s.Close()
			return fmt.Errorf("init script: %w", err)
		}
	}

	// Step 4 — Re-enable echo for browser terminal.
	if s.promptTemplate != "" {
		if err := s.sendInit("stty echo 2>/dev/null"); err != nil {
			s.Close()
			return fmt.Errorf("enable echo: %w", err)
		}
	}

	// MCP path: install the framing variables, then detect the shell type.
	//
	// Seeding is verified rather than assumed. A host whose login shell prints a
	// motd / "Last login:" banner (or sources a slow rc) can still be flushing
	// that output when init lines arrive, and a line landing in that window is
	// consumed as input to the login process instead of being executed. The
	// symptom is a shell that runs commands but whose sentinel variables are
	// unset, which silently breaks every command's framing. seedSentinels
	// retries until the variables are visibly in effect.
	if s.promptTemplate == "" {
		if err := s.seedSentinels(); err != nil {
			s.Close()
			return err
		}
		s.detectShellType()
		s.mu.Lock()
		close(s.ready.done)
		s.mu.Unlock()
		return nil
	}

	// Browser terminal: wait for readiness marker or process exit.
	deadline := time.Now().Add(15 * time.Second)
	for {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return fmt.Errorf("shell closed during init")
		}

		select {
		case <-s.ready.done:
			return nil
		case <-time.After(300 * time.Millisecond):
			if time.Now().After(deadline) {
				s.Close()
				return fmt.Errorf("remote shell did not produce a prompt within 15s — the host may not have /bin/bash")
			}
		case <-s.ctx.Done():
			return fmt.Errorf("shell closed during init")
		}
	}
}

func (s *PersistentShell) sendInit(line string) error {
	_, err := s.stdin.Write([]byte(line + "\n"))
	return err
}

// waitReady blocks until the remote login shell has finished starting up and is
// reading input, so init lines are not consumed by the login process.
//
// There is no protocol-level ready signal, so this waits for output to go quiet:
// a shell that has printed its prompt and stopped emitting bytes is reading
// stdin. Waiting for silence (rather than for a specific prompt string) keeps
// this shell-agnostic — prompts differ wildly (bash `$`, zsh with a colour
// escape, a custom `user@host cwd #`) and any pattern would be a guess.
func (s *PersistentShell) waitReady() error {
	const (
		startupLimit = 15 * time.Second
		quietFor     = 250 * time.Millisecond
		pollEvery    = 40 * time.Millisecond
	)

	deadline := time.Now().Add(startupLimit)
	var lastLen = -1 // -1: nothing received yet
	var quietSince time.Time

	for {
		now := time.Now()
		if now.After(deadline) {
			return fmt.Errorf("remote shell did not settle within %v", startupLimit)
		}

		s.mu.Lock()
		closed := s.closed
		n := len(s.buf)
		s.mu.Unlock()
		if closed {
			return fmt.Errorf("remote shell closed during startup")
		}

		switch {
		case n != lastLen:
			// New output (or the first output) — still starting.
			lastLen = n
			quietSince = time.Time{}
		case n > 0:
			// Size unchanged and output seen: accumulate quiet time.
			if quietSince.IsZero() {
				quietSince = now
			} else if now.Sub(quietSince) >= quietFor {
				// Settled: the shell printed its prompt and stopped. Drop the
				// banner so it cannot leak into the first command's capture.
				s.mu.Lock()
				s.buf = s.buf[:0]
				s.mu.Unlock()
				return nil
			}
		}

		time.Sleep(pollEvery)
	}
}

// ── Reader loop ──────────────────────────────────────────────────────

func (s *PersistentShell) readerLoop() {
	buf := make([]byte, readChunk)
	for {
		n, err := s.stdout.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			// Fire tap callbacks outside the lock.
			s.tapsMu.RLock()
			taps := make([]tapEntry, len(s.taps))
			copy(taps, s.taps)
			s.tapsMu.RUnlock()
			for _, t := range taps {
				func() {
					defer func() { recover() }()
					t.cb(chunk)
				}()
			}

			// Append and scan under the main lock.
			s.mu.Lock()
			s.buf = append(s.buf, chunk...)
			s.scanLocked()
			s.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				slog.Debug("读取循环已结束", "err", err)
			} else {
				slog.Warn("读取循环异常结束", "err", err)
			}
			break
		}
	}

	// Mark the shell dead so Alive() stops lying.  Without this, callers reuse
	// a shell whose PTY died (e.g. idle SSH timeout) and FeedRaw fails with
	// "PTY 写入失败" on the next keystroke.
	s.mu.Lock()
	s.closed = true
	if s.pending != nil {
		select {
		case s.pending.result <- cmdResult{err: fmt.Errorf("remote shell closed before command finished")}:
		default:
		}
		s.pending = nil
	}
	s.mu.Unlock()
}

// scanLocked scans buf for a readiness marker or a pending command's done
// token. Must be called with s.mu held.
func (s *PersistentShell) scanLocked() {
	// Terminal-mode readiness detection.
	if s.promptTemplate != "" {
		select {
		case <-s.ready.done:
			// already ready
		default:
			idx := bytes.Index(s.buf, []byte(readyMarker))
			if idx >= 0 {
				nl := bytes.IndexByte(s.buf[idx:], '\n')
				end := idx + len(readyMarker)
				if nl >= 0 {
					end = idx + nl + 1
				}
				s.buf = s.buf[end:]
				close(s.ready.done)
				return
			}
		}
	}

	if s.pending == nil {
		// No active command — keep memory bounded for terminal path.
		select {
		case <-s.ready.done:
			if len(s.buf) > terminalBufMax {
				s.buf = s.buf[len(s.buf)-terminalBufMax/2:]
			}
		default:
		}
		return
	}

	// Fast scan: use bytes.LastIndex to find the done sentinel prefix.
	// This avoids O(n²) regex scanning of the full buffer on every 4 KiB
	// chunk for long-running / high-output commands.
	doneKey := []byte(donePrefix + ":" + s.pending.token + ":")
	if idx := bytes.LastIndex(s.buf, doneKey); idx >= 0 {
		// Found a candidate — run the full regex to extract groups.
		// Only search from a conservative window before the done prefix
		// so the regex never scans megabytes of early output.
		m := s.pending.pattern.FindSubmatch(s.buf)
		if m != nil {
			rawOutput := make([]byte, len(m[1]))
			copy(rawOutput, m[1])
			exitCode := 0
			if _, err := fmt.Sscanf(string(m[2]), "%d", &exitCode); err != nil {
				slog.Warn("scanLocked: unable to parse exit code", "captured", string(m[2]))
			}
			cwd := strings.TrimRight(string(m[3]), " ")
			s.buf = s.buf[len(m[0]):]

			p := s.pending
			s.pending = nil
			select {
			case p.result <- cmdResult{rawOutput: rawOutput, exitCode: exitCode, cwd: cwd}:
			default:
			}
			return
		}
		// If FindSubmatch returned nil (partial match of prefix inside
		// legitimate output), keep scanning — it wasn't our sentinel.
	}

	// Enforce max output buffer while waiting for the done sentinel.
	// Guards against OOM from runaway output (cat /dev/zero, yes, find /, etc.).
	if len(s.buf) > maxOutputBytes {
		s.truncateBufferLocked()
	}
}

// truncateBufferLocked truncates s.buf when it exceeds maxOutputBytes.
// Keeps head (headKeepBytes) and tail (tailKeepBytes), inserting a
// human-readable truncation notice so agents know output was cut.
// Must be called with s.mu held.
func (s *PersistentShell) truncateBufferLocked() {
	total := len(s.buf)
	omitted := total - headKeepBytes - tailKeepBytes
	if omitted <= 0 {
		return
	}

	notice := []byte(fmt.Sprintf(truncationNoticeFmt, omitted))

	newLen := headKeepBytes + len(notice) + tailKeepBytes
	truncated := make([]byte, newLen)
	copy(truncated, s.buf[:headKeepBytes])
	copy(truncated[headKeepBytes:], notice)
	copy(truncated[headKeepBytes+len(notice):], s.buf[total-tailKeepBytes:])
	s.buf = truncated

	slog.Warn("命令输出缓冲区已截断",
		"total_bytes", total,
		"kept_bytes", newLen,
		"omitted_bytes", omitted,
	)
}

// ── Command execution (MCP path) ──────────────────────────────────────

// Run executes a command on the persistent shell and returns its output.
// Callers are serialised by the internal mutex.
func (s *PersistentShell) Run(command string, timeout time.Duration) (*CommandOutput, error) {
	t0 := time.Now()

	// Phase 1: dispatch under mu — set up the pending command and write to stdin.
	resultCh, token, err := s.dispatch(command)
	if err != nil {
		return nil, err
	}

	// Phase 2: wait without mu — readerLoop can call scanLocked().
	return s.waitForResult(command, token, timeout, resultCh, t0)
}

// dispatch writes the command payload and returns a result channel + token.
// It holds mu for its entire duration, releasing it before returning.
// Callers MUST NOT hold mu.
func (s *PersistentShell) dispatch(command string) (chan cmdResult, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, "", fmt.Errorf("persistent shell is closed")
	}
	if s.pending != nil {
		return nil, "", fmt.Errorf("another command is already running on this shell")
	}

	// Discard stale idle bytes.
	s.buf = s.buf[:0]

	token := randomToken()
	resultCh := make(chan cmdResult, 1)
	s.pending = &pendingCmd{
		pattern:   s.donePattern(token),
		token:     token,
		result:    resultCh,
		command:   command,
		startedAt: time.Now(),
	}

	payload := s.buildPayload(command, token)
	if _, err := s.stdin.Write(payload); err != nil {
		s.pending = nil
		return nil, "", fmt.Errorf("write command: %w", err)
	}

	return resultCh, token, nil
}

// waitForResult blocks on the result channel, escalating when the timeout
// hits: first ^C (preserving the shell and its state), then a full teardown
// if the command ignores SIGINT within InterruptGrace.
// Must be called without mu held.
func (s *PersistentShell) waitForResult(command, token string, timeout time.Duration, resultCh chan cmdResult, t0 time.Time) (*CommandOutput, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()

	select {
	case r := <-resultCh:
		return s.finishResult(command, token, t0, r)
	case <-ctx.Done():
		// Watchdog. ^C first: the shell (cwd, env, functions) survives and
		// the payload's done sentinel completes with the ^C exit code.
		if err := s.SendInterrupt(); err == nil {
			grace := time.NewTimer(InterruptGrace)
			defer grace.Stop()
			select {
			case r := <-resultCh:
				out, err := s.finishResult(command, token, t0, r)
				if err == nil {
					out.Output = fmt.Sprintf(
						"[RemoteBash: hit the %v execution limit — ^C sent, command interrupted, "+
							"session preserved. Run long work in the background (nohup … &) and poll "+
							"to avoid this limit.]\n\n", timeout.Round(time.Second)) + out.Output
				}
				return out, err
			case <-grace.C:
			}
		}
		return nil, s.teardownTimedOut(command, token, timeout)
	}
}

// finishResult converts a resolved cmdResult into a CommandOutput.
func (s *PersistentShell) finishResult(command, token string, t0 time.Time, r cmdResult) (*CommandOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if r.err != nil {
		return nil, r.err
	}

	clean := s.cleanOutput(r.rawOutput, command, token)
	return &CommandOutput{
		Output:     clean,
		ExitCode:   r.exitCode,
		Cwd:        r.cwd,
		DurationMs: int(time.Since(t0).Milliseconds()),
	}, nil
}

// teardownTimedOut captures partial output, resets the shell and returns the
// timeout error for the caller. Last step of the watchdog escalation after
// ^C went unanswered.
func (s *PersistentShell) teardownTimedOut(command, token string, timeout time.Duration) error {
	s.mu.Lock()
	partialBuf := make([]byte, len(s.buf))
	copy(partialBuf, s.buf)
	s.pending = nil
	s.mu.Unlock()

	partial := s.cleanPartialOutput(partialBuf, command, token)
	s.Close()

	detail := fmt.Sprintf(
		"Command hit the %v execution limit and ignored ^C for %v — the remote shell session was reset.\n"+
			"remote_shell cannot answer interactive prompts. "+
			"The command may be waiting for input; retry with non-interactive flags or "+
			"include the required input in the command.\n"+
			"For work longer than the limit, run it in the background (nohup … &) and poll.",
		timeout.Round(time.Second), InterruptGrace)
	if partial != "" {
		detail += "\nOutput captured before timeout:\n" + partial
	}
	return fmt.Errorf("%s", detail)
}

// PendingInfo reports the command currently holding the shell, if any.
// Used for busy-rejection diagnostics and by Interrupt's polling loop.
func (s *PersistentShell) PendingInfo() (command string, startedAt time.Time, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		return "", time.Time{}, false
	}
	return s.pending.command, s.pending.startedAt, true
}

// SendInterrupt stops the running command. It writes ^C, then — once the
// foreground job has been signalled — writes a probe line that prints a
// well-formed done frame with the interrupt exit code and the real cwd.
//
// The probe is what makes interruption portable. Every interactive shell
// (bash, zsh, dash, ash) aborts the rest of the current input line when ^C
// interrupts a foreground job, so the payload's own done sentinel never
// prints. Relying on the reprinted prompt instead would couple completion
// detection to PS1/PROMPT_COMMAND/precmd — all shell-specific. A fresh line
// fed to the now-idle shell is read and executed by every shell alike.
//
// The probe is written under mu so it cannot interleave with Close() or a
// subsequent dispatch.
func (s *PersistentShell) SendInterrupt() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending == nil {
		return fmt.Errorf("no command is running")
	}
	if s.stdin == nil {
		return fmt.Errorf("persistent shell is not running")
	}

	if _, err := s.stdin.Write([]byte{0x03}); err != nil {
		return err
	}
	// Write the probe immediately: the line discipline consumes ^C as a signal
	// (it is not part of the input line the shell reads), so the probe cannot
	// be merged into the aborted command. Verified on bash, zsh and dash with
	// zero delay between the two writes.
	//
	// Done under mu: a dispatch cannot start in this window because it requires
	// the same lock, and the pending command is still set, so the probe's frame
	// is always attributed to it.
	if _, err := s.stdin.Write([]byte(s.probePayload(s.pending.token))); err != nil {
		return err
	}
	return nil
}

// CommandOutput is the result returned by Run().
type CommandOutput struct {
	Output     string
	ExitCode   int
	Cwd        string
	DurationMs int
}

// ── Raw passthrough (browser terminal path) ───────────────────────────

// AttachTap registers a callback that receives raw PTY output.
// Returns a handle that can be used to detach the tap.
func (s *PersistentShell) AttachTap(cb TapCallback) func() {
	s.tapsMu.Lock()
	s.nextTap++
	h := s.nextTap
	s.taps = append(s.taps, tapEntry{cb: cb, handle: h})
	s.tapsMu.Unlock()

	return func() {
		s.tapsMu.Lock()
		defer s.tapsMu.Unlock()
		s.taps = slices.DeleteFunc(s.taps, func(e tapEntry) bool {
			return e.handle == h
		})
	}
}

// ClearBuffer discards buffered PTY output (called after attaching a new tap).
func (s *PersistentShell) ClearBuffer() {
	s.mu.Lock()
	s.buf = s.buf[:0]
	s.mu.Unlock()
}

// FeedRaw sends raw bytes to the PTY stdin (browser terminal keystrokes).
// Reads s.stdin under s.mu to avoid racing Close() which sets stdin=nil
// under the same lock.
func (s *PersistentShell) FeedRaw(data []byte) error {
	s.mu.Lock()
	stdin := s.stdin
	s.mu.Unlock()
	if stdin == nil {
		return fmt.Errorf("persistent shell is not running")
	}
	_, err := stdin.Write(data)
	return err
}

// Resize changes the PTY dimensions (called when the browser terminal resizes).
// Reads s.session and writes s.cols/s.rows under s.mu to avoid racing Close().
func (s *PersistentShell) Resize(cols, rows int) error {
	s.mu.Lock()
	sess := s.session
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	if sess != nil {
		return sess.WindowChange(rows, cols)
	}
	return nil
}

// Alive reports whether the shell is running.
func (s *PersistentShell) Alive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed && s.session != nil
}

// SafeRmFlag returns the safe_rm flag that was baked-in at shell start.
func (s *PersistentShell) SafeRmFlag() bool {
	return s.safeRm
}

// ShellType returns the detected remote shell name (e.g. "ash", "bash", "dash", "zsh").
// Empty string means not yet detected. Only populated for the MCP path.
func (s *PersistentShell) ShellType() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shellType
}

// detectShellType runs a lightweight POSIX command to identify the remote shell.
// Must only be called during Start(), on the MCP path (promptTemplate == "").
func (s *PersistentShell) detectShellType() {
	// Pure shell parameter expansion — no external binaries needed.
	// Strips leading '-' (login shell marker) and leading path (e.g. /bin/ →).
	detectCmd := `_o=$0; _o=${_o#-}; echo "${_o##*/}"`
	result, err := s.Run(detectCmd, 5*time.Second)
	if err != nil {
		slog.Warn("shell类型检测失败", "err", err)
		return
	}
	s.shellType = strings.TrimSpace(result.Output)
	slog.Info("检测到远程shell类型", "type", s.shellType)
}

// Close tears down the shell.
func (s *PersistentShell) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.cancel()

	if s.pending != nil {
		select {
		case s.pending.result <- cmdResult{err: fmt.Errorf("shell closed")}:
		default:
		}
		s.pending = nil
	}

	if s.session != nil {
		s.session.Close()
		s.session = nil
	}
	s.stdin = nil
	s.stdout = nil
}

// ── Command payload construction ──────────────────────────────────────

// buildPayload renders one command for the persistent shell.
//
// The framing sentinels are NOT written literally in the payload: they live in
// the shell variables __rbsh_st/__rbsh_dn, seeded once by initPayload. A shell
// that echoes its input (zsh's ZLE does, even with stty -echo) therefore cannot
// reproduce a sentinel, so an echoed payload can never be mistaken for command
// framing. Everything here is POSIX sh — no PS1, PROMPT_COMMAND, trap, or
// readline/zle dependency.
//
// The payload starts with `set +x; set +v`. A previous command (or an rc file)
// can leave the shell's xtrace/verbose enabled; tracing then echoes every
// wrapper line — the trailer included — into the capture. The first command's
// own trace lands before the start sentinel and is discarded by the scanner.
// The options are deliberately not restored: this is a machine channel and a
// command's trace setting must not silently poison later calls. Tracing enabled
// *inside* a command still applies to the rest of that command; the trailer's
// trace is removed by cleanOutput.
//
// The done frame expands "$?" in the printf itself: that keeps the exit-code
// capture in the same command that prints the frame, so tracing the trailer
// leaves at most one extra line to strip (instead of an assignment + printf).
func (s *PersistentShell) buildPayload(command, token string) []byte {
	quoted := bashQuote(command)
	payload := fmt.Sprintf(
		"set +x; set +v; "+
			"__rbsh_tok=%s; "+
			"__rbsh_o=$-; "+
			"case $__rbsh_o in *e*) set +e; __rbsh_re=1;; *) __rbsh_re=0;; esac; "+
			"__rbsh_cmd=%s; "+
			"printf '%%s:%%s__\\n' \"$__rbsh_st\" \"$__rbsh_tok\"; "+
			"eval \"$__rbsh_cmd\"; "+
			"printf '%%s:%%s:%%s:CWD:%%s__\\n' \"$__rbsh_dn\" \"$__rbsh_tok\" \"$?\" \"$PWD\"; "+
			"[ \"$__rbsh_re\" = 1 ] && set -e; "+
			"unset __rbsh_cmd __rbsh_o __rbsh_re\n",
		token, quoted,
	)
	return []byte(payload)
}

// initPayload seeds the sentinel variables. Sent once when the shell starts;
// its own echo is harmless because no command is pending yet.
func initPayload() string {
	return fmt.Sprintf("__rbsh_st=%s; __rbsh_dn=%s; true",
		bashQuote(startPrefix), bashQuote(donePrefix))
}

// seedSentinels installs the framing variables and proves they are in effect
// before the shell is used, re-sending the init line when a slow login banner
// consumed it. It deliberately does NOT use Run(): Run's framing depends on
// exactly the variables being installed, so seeding through it would be
// circular. Instead it writes a one-shot line carrying its own unique marker
// and waits for that marker to come back, which proves both that the line was
// executed and that the variables are set.
func (s *PersistentShell) seedSentinels() error {
	const attempts = 5
	var lastErr error

	for i := 0; i < attempts; i++ {
		probe := randomToken()[:16]
		line := initPayload() + "; " +
			fmt.Sprintf("printf 'RBSET:%s:%%s:%%s\\n' \"$__rbsh_st\" \"$__rbsh_dn\"", probe)

		if err := s.sendInit(line); err != nil {
			return fmt.Errorf("seed sentinels: %w", err)
		}

		got, err := s.waitForMarker(probe, 15*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		want := fmt.Sprintf("RBSET:%s:%s:%s", probe, startPrefix, donePrefix)
		if strings.TrimSpace(got) == want {
			return nil
		}
		lastErr = fmt.Errorf("sentinels not set (shell reported %q)", strings.TrimSpace(got))
	}
	return fmt.Errorf("shell init failed after %d attempts: %w", attempts, lastErr)
}

// waitForMarker waits until the marker line has been printed and returns the
// full line. It scans s.buf directly, independent of command framing.
func (s *PersistentShell) waitForMarker(probe string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	prefix := []byte("RBSET:" + probe + ":")

	for time.Now().Before(deadline) {
		s.mu.Lock()
		closed := s.closed
		idx := bytes.Index(s.buf, prefix)
		var line string
		if idx >= 0 {
			rest := s.buf[idx:]
			if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
				line = string(rest[:nl])
				s.buf = s.buf[idx+nl+1:]
			}
		}
		s.mu.Unlock()

		if closed {
			return "", fmt.Errorf("remote shell closed during init")
		}
		if line != "" {
			return line, nil
		}
		time.Sleep(30 * time.Millisecond)
	}
	return "", fmt.Errorf("no init response within %v", timeout)
}

// probePayload reports a well-formed done frame for the pending token with the
// interrupt exit code and the shell's current cwd. It is written to the shell
// after ^C when the payload line was aborted (all shells abort it), which is
// the only portable way to learn how an interrupted command ended: the shell
// reprints a prompt but that is presentation, not protocol.
func (s *PersistentShell) probePayload(token string) string {
	return fmt.Sprintf(
		"printf '%%s:%%s:%d:CWD:%%s__\\n' \"$__rbsh_dn\" %s \"$PWD\"\n",
		interruptExitCode, token,
	)
}

func (s *PersistentShell) donePattern(token string) *regexp.Regexp {
	return regexp.MustCompile(
		`(?s)` + // dot matches newline — command output spans multiple lines
			regexp.QuoteMeta(startPrefix+":"+token+"__") +
			` ?\r?\n` +
			`(.*?)` +
			regexp.QuoteMeta(donePrefix+":"+token+":") +
			`(-?\d+):CWD:(.*?)__ ?\r?\n`,
	)
}

// ── Output cleaning ───────────────────────────────────────────────────
//
// Pipeline: raw PTY bytes → collapseCSIErase → StripANSI →
//   removeBackspaceOverstrikes → normalise line endings →
//   strip control characters.
//
// Designed for MCP tool output: text delivered to an AI must be
// readable, UTF-8-clean, and free of terminal control artefacts.

// normalizeOutput cleans raw PTY output for AI consumption.
// Preserves UTF-8. Returns "" for nil/empty input.
func normalizeOutput(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}

	// Step 1: Collapse CSI erase-in-line sequences before stripping ANSI.
	// \x1b[K / \x1b[0K — erase to end of line (remove the escape).
	// \x1b[1K            — erase to start of line (keep text after).
	// \x1b[2K            — erase entire line (keep text after).
	text := collapseCSIErase(string(raw))

	// Step 2: Strip remaining ANSI escape sequences.
	clean := string(StripANSI([]byte(text)))

	// Step 3: Remove backspace overstrikes (rune-aware).
	clean = removeBackspaceOverstrikes(clean)

	// Step 4: Normalise line endings.
	// The remote PTY runs with ONLCR, so every program '\n' arrives as
	// '\r\n'. When the source itself already uses CRLF (Windows text files,
	// HTTP-style output, some loggers), ONLCR turns '\r\n' into '\r\r\n'.
	// The naive '\r\n'→'\n' then '\r'→'\n' two-pass would expand that to TWO
	// line feeds — the spurious blank lines seen in `cat` output.
	//
	// First collapse any CR-run + LF into a single LF, then map any surviving
	// lone CR (old-Mac endings, progress-bar redraws) to LF.
	clean = crlfRunRe.ReplaceAllString(clean, "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")

	// Step 5: Strip control characters.
	// Keep: \n (line feed), \t (tab), all printable chars (≥0x20, excludes DEL 0x7F).
	clean = stripControlChars(clean)

	return clean
}

// collapseCSIErase handles CSI K (erase-in-line) sequences.
// Operates line-by-line; only the escape bytes need ASCII parsing.
func collapseCSIErase(text string) string {
	// Fast path: no escape character present.
	if !strings.Contains(text, "\x1b[") {
		return text
	}

	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = collapseOneLineCSIErase(line)
	}
	return strings.Join(lines, "\n")
}

func collapseOneLineCSIErase(line string) string {
	if !strings.Contains(line, "\x1b[") {
		return line
	}

	// CSI 2K — erase entire line. Keep only what follows the last one.
	// CSI 1K — erase from start to cursor. Keep only what follows the last one.
	for _, seq := range []string{"\x1b[2K", "\x1b[1K"} {
		if idx := strings.LastIndex(line, seq); idx >= 0 {
			line = line[idx+len(seq):]
		}
	}

	// CSI 0K / CSI K — erase from cursor to end. Remove the sequence itself;
	// text before and after both survive (we lack cursor position).
	line = strings.ReplaceAll(line, "\x1b[0K", "")
	line = strings.ReplaceAll(line, "\x1b[K", "")

	return line
}

// stripControlChars removes C0/C1 control characters.
// Keeps: \n (0x0A), \t (0x09), and all printable characters (≥0x20, ≠0x7F).
func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7F) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// removeBackspaceOverstrikes removes each \b and the full rune preceding it.
// Uses a two-pointer approach on []rune for O(n) complexity.
func removeBackspaceOverstrikes(s string) string {
	if !strings.Contains(s, "\b") {
		return s
	}

	runes := []rune(s)
	dst := 0
	for _, r := range runes {
		if r == '\b' {
			if dst > 0 {
				dst-- // erase the previous rune
			}
		} else {
			runes[dst] = r
			dst++
		}
	}
	return string(runes[:dst])
}

func (s *PersistentShell) cleanOutput(raw []byte, command, token string) string {
	if len(raw) == 0 {
		return ""
	}

	text := normalizeOutput(raw)
	lines := strings.Split(text, "\n")

	// Strip leading start-sentinel lines. The done regex is non-greedy, so it
	// anchors on the FIRST start sentinel in the buffer; when the shell echoes
	// the payload line (zsh's ZLE does, even with stty -echo) that echo can
	// contain a contiguous sentinel copy, and the captured group then begins
	// with it. The token makes this unambiguous — a real command printing
	// "__RBSH_START__:<token>__" as its first line is not a concern.
	startLine := startPrefix + ":" + token + "__"
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == startLine {
		lines = lines[1:]
	}

	// Strip leading blank lines (typically just the newline after the
	// start sentinel that the regex consumed).
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}

	// Defensive: strip wrapper lines that may have leaked through PTY echo.
	// These are only stripped when they contain the rbsh token, preventing
	// false positives from legitimate output that happens to match the
	// command text.
	for len(lines) > 0 {
		first := strings.TrimSpace(lines[0])
		if strings.Contains(first, token) {
			if strings.HasPrefix(first, "__rbsh_cmd=") ||
				strings.HasPrefix(first, "__rbsh_opts=") ||
				first == strings.TrimSpace(command) {
				lines = lines[1:]
				continue
			}
		}
		break
	}

	// Strip trailing blank lines.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}

	// Strip a trailing wrapper trace. When the executed command itself enables
	// shell tracing (`set -x; ...`) the shell echoes the framing trailer before
	// printing it, so the capture can end with, e.g.:
	//
	//	printf '%s:%s:%s:CWD:%s__\n' __RBSH_DONE__ <token> 0 /home/x
	//
	// Carry-over tracing is cleared at the start of the next payload, so this is
	// the only wrapper artifact that can survive. The command's own trace lines
	// are preserved — the user asked for them — but its wrapper trailer is not
	// part of the output.
	lines = stripTrailingFrameTrace(lines, token)

	// Removing the trace may expose blank lines again.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}

	return strings.Join(lines, "\n")
}

// wrapperExitTraceRe matches the trailer trace that expanded the exit-code
// variable used by older payloads (__rbsh_e=$? prints as "__rbsh_e=0"). It is
// only stripped after a done-frame trace has been seen, so a command that merely
// prints those characters is left alone.
var wrapperExitTraceRe = regexp.MustCompile(`__rbsh_e=-?\d+\s*$`)

// stripTrailingFrameTrace removes the wrapper's own xtrace lines from the end of
// a capture. The done printf trace must carry this command's random token, the
// done sentinel literal (xtrace prints the expanded value), and "printf";
// requiring all three keeps legitimate output untouched — the token is generated
// per command and never appears in the command text.
func stripTrailingFrameTrace(lines []string, token string) []string {
	sawFrameTrace := false
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if strings.Contains(last, token) &&
			strings.Contains(last, donePrefix) &&
			strings.Contains(last, "printf") {
			lines = lines[:len(lines)-1]
			sawFrameTrace = true
			continue
		}
		if sawFrameTrace && wrapperExitTraceRe.MatchString(last) {
			lines = lines[:len(lines)-1]
			continue
		}
		break
	}
	return lines
}

func (s *PersistentShell) cleanPartialOutput(raw []byte, command, token string) string {
	if len(raw) == 0 {
		return ""
	}

	startSentinel := fmt.Sprintf("%s:%s__", startPrefix, token)
	startBytes := []byte(startSentinel)

	// Strip the start sentinel line.
	if idx := bytes.Index(raw, startBytes); idx >= 0 {
		if lineEnd := bytes.IndexByte(raw[idx:], '\n'); lineEnd >= 0 {
			raw = raw[idx+lineEnd+1:]
		} else {
			raw = raw[idx+len(startSentinel):]
		}
	}

	// Strip the done sentinel line and everything after it (prompt, etc.).
	// This handles the race where the done line arrived in buf but the
	// context deadline fired before the select could pick up the result.
	doneSentinel := fmt.Sprintf("%s:%s:", donePrefix, token)
	if idx := bytes.Index(raw, []byte(doneSentinel)); idx >= 0 {
		raw = raw[:idx]
		// Trim trailing \r\n or \n.
		raw = bytes.TrimRight(raw, "\r\n")
	}

	return s.cleanOutput(raw, command, token)
}

// ── Helpers ───────────────────────────────────────────────────────────

func bashQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func randomToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
