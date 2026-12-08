package ssh

import (
	"fmt"
	"strings"
	"testing"
)

func TestStripANSI(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"hello", "hello"},
		{"\x1b[32mgreen\x1b[0m", "green"},
		{"\x1b[1;32mbold green\x1b[0m", "bold green"},
		{"\x1b]0;title\x07text", "text"},
		{"\x1b]0;title\x1b\\text", "text"},
		{"no color \x1b[31mred\x1b[0m here", "no color red here"},
		{"\x1b[?25lhidden cursor", "hidden cursor"},
		{"", ""},
	}
	for _, tc := range cases {
		got := string(StripANSI([]byte(tc.in)))
		if got != tc.want {
			t.Errorf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ── normalizeOutput ──────────────────────────────────────────────────────

func TestNormalizeOutput_CRLF(t *testing.T) {
	raw := []byte("line1\r\nline2\r\nline3")
	got := normalizeOutput(raw)
	want := "line1\nline2\nline3"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_StandaloneCR(t *testing.T) {
	raw := []byte("progress: 0%\rprogress: 50%\rprogress: 100%")
	got := normalizeOutput(raw)
	want := "progress: 0%\nprogress: 50%\nprogress: 100%"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Regression: a PTY with ONLCR maps every '\n' to '\r\n'. When the source
// already uses CRLF, ONLCR doubles it to '\r\r\n', which must collapse to a
// single LF — not two (which would surface as a spurious blank line in cat).
func TestNormalizeOutput_OnlcrDoubledCRLF(t *testing.T) {
	raw := []byte("line1\r\r\nline2\r\r\n")
	got := normalizeOutput(raw)
	want := "line1\nline2\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CRLFMixedWithLoneCR(t *testing.T) {
	// Plain CRLF, ONLCR-doubled CRLF, and a lone CR (progress redraw) combined.
	raw := []byte("a\r\nb\r\r\nc\r\rdone")
	got := normalizeOutput(raw)
	want := "a\nb\nc\n\ndone"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_Tab(t *testing.T) {
	raw := []byte("col1\tcol2\tcol3")
	got := normalizeOutput(raw)
	want := "col1\tcol2\tcol3"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_Backspace(t *testing.T) {
	raw := []byte("abc\b\bxy")
	got := normalizeOutput(raw)
	want := "axy"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_ColourCodes(t *testing.T) {
	raw := []byte("before\x1b[32mgreen\x1b[0mafter")
	got := normalizeOutput(raw)
	want := "beforegreenafter"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_ControlChars(t *testing.T) {
	raw := []byte("a\x01b\x02c")
	got := normalizeOutput(raw)
	want := "abc"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_DELChar(t *testing.T) {
	raw := []byte("hello\x7Fworld")
	got := normalizeOutput(raw)
	want := "helloworld"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_Empty(t *testing.T) {
	got := normalizeOutput([]byte{})
	if got != "" {
		t.Errorf("got %q, want empty string", got)
	}
}

func TestNormalizeOutput_Nil(t *testing.T) {
	got := normalizeOutput(nil)
	if got != "" {
		t.Errorf("got %q, want empty string", got)
	}
}

func TestNormalizeOutput_LsSimulation(t *testing.T) {
	raw := []byte("\x1b[0m\x1b[01;34mdir1\x1b[0m  \x1b[01;32mfile.txt\x1b[0m\r\n")
	got := normalizeOutput(raw)
	want := "dir1  file.txt\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_UTF8(t *testing.T) {
	raw := []byte("=== 运行时间 ===\n 20:26:09 up 6 days")
	got := normalizeOutput(raw)
	want := "=== 运行时间 ===\n 20:26:09 up 6 days"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_UTF8WithANSI(t *testing.T) {
	raw := []byte("\x1b[01;34m目录\x1b[0m  \x1b[01;32m文件.txt\x1b[0m\r\n")
	got := normalizeOutput(raw)
	want := "目录  文件.txt\n"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// ── removeBackspaceOverstrikes ───────────────────────────────────────────

func TestRemoveBackspaceOverstrikes(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"abc\b\bxy", "axy"},
		{"hello\b\b\b\b\bworld", "world"},
		{"no backspaces", "no backspaces"},
		{"\bstart", "start"},
		{"", ""},
	}
	for _, tc := range tests {
		got := removeBackspaceOverstrikes(tc.in)
		if got != tc.want {
			t.Errorf("removeBackspaceOverstrikes(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRemoveBackspaceOverstrikes_MultiByte(t *testing.T) {
	// Single backspace deletes full preceding rune, not partial byte.
	got := removeBackspaceOverstrikes("测试\btest")
	if got != "测test" {
		t.Errorf("got %q, want %q", got, "测test")
	}
}

func TestRemoveBackspaceOverstrikes_MultiByteManyBackspaces(t *testing.T) {
	got := removeBackspaceOverstrikes("测试\b\btest")
	if got != "test" {
		t.Errorf("got %q, want %q", got, "test")
	}
}

func TestRemoveBackspaceOverstrikes_ConsecutiveBackspaces(t *testing.T) {
	got := removeBackspaceOverstrikes("abc\b\b\b")
	if got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

// ── CSI erase handling ───────────────────────────────────────────────────

func TestNormalizeOutput_CSI_EraseToEnd(t *testing.T) {
	// \x1b[K — erase from cursor to end. Removes only the escape sequence.
	raw := []byte("Downloading... 50%\x1b[K")
	got := normalizeOutput(raw)
	want := "Downloading... 50%"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_EraseToEndThenMore(t *testing.T) {
	raw := []byte("old text\x1b[Knew text")
	got := normalizeOutput(raw)
	want := "old textnew text"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_EraseEntireLine(t *testing.T) {
	// \x1b[2K — erase entire line. Everything before is discarded.
	raw := []byte("stale content\x1b[2Kfresh")
	got := normalizeOutput(raw)
	want := "fresh"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_EraseToStart(t *testing.T) {
	// \x1b[1K — erase from start to cursor.
	raw := []byte("prefix\x1b[1Ksuffix")
	got := normalizeOutput(raw)
	want := "suffix"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_MixedEraseAndColor(t *testing.T) {
	// Realistic: color + erase sequences interleaved.
	raw := []byte("\x1b[01;32m50%\x1b[0m\x1b[K\x1b[01;32m100%\x1b[0m")
	got := normalizeOutput(raw)
	want := "50%100%"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_MultiLineErase(t *testing.T) {
	raw := []byte("line1 old\x1b[2Kline1 new\nline2 old\x1b[2Kline2 new")
	got := normalizeOutput(raw)
	want := "line1 new\nline2 new"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_ProgressBar(t *testing.T) {
	// Simulate a progress bar: print, erase, print, erase, final.
	raw := []byte("[==>      ] 25%\x1b[2K[====>    ] 50%\x1b[2K[========] 100%")
	got := normalizeOutput(raw)
	want := "[========] 100%"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNormalizeOutput_CSI_ComplexEraseAcrossLines(t *testing.T) {
	raw := []byte("Header\nitem1\x1b[2Kupdated1\nitem2\x1b[K more\nFooter")
	got := normalizeOutput(raw)
	want := "Header\nupdated1\nitem2 more\nFooter"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// ── Helper functions ─────────────────────────────────────────────────────

func TestBashQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hello", "'hello'"},
		{"it's", "'it'\\''s'"},
		{"", "''"},
	}
	for _, tc := range cases {
		got := bashQuote(tc.in)
		if got != tc.want {
			t.Errorf("bashQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRandomToken(t *testing.T) {
	t1 := randomToken()
	t2 := randomToken()
	if len(t1) != 32 {
		t.Errorf("expected 32-char hex token, got %d", len(t1))
	}
	if t1 == t2 {
		t.Errorf("two random tokens should not be equal")
	}
}

// ── donePattern multi-line matching ──────────────────────────────────────

func TestDonePattern_MultiLineOutput(t *testing.T) {
	// Verify donePattern matches output spanning multiple lines with (?s).
	// The raw regex capture includes a trailing newline; cleanOutput strips it.
	shell := &PersistentShell{}
	token := "abc123def456abc123def456abc1"
	pattern := shell.donePattern(token)

	input := "__RBSH_START__:abc123def456abc123def456abc1__\n" +
		"Filesystem      Size  Used Avail Use% Mounted on\n" +
		"/dev/sda1       100G   50G   50G  50% /\n" +
		"tmpfs           3.1G   44K  3.1G   1% /run/user/1000\n" +
		"=== 运行时间 ===\n" +
		" 20:41:53 up 6 days, 23:40,  1 user,  load average: 0.56\n" +
		"__RBSH_DONE__:abc123def456abc123def456abc1:0:CWD:/home/noimank__\n" +
		"noimank@debian-server:~$ "

	m := pattern.FindSubmatch([]byte(input))
	if m == nil {
		t.Fatal("regex did not match multi-line output — missing (?s) flag?")
	}

	// Verify the full cleanOutput pipeline produces correct final output.
	rawOutput := m[1]
	exitCode := string(m[2])
	cwd := string(m[3])

	if exitCode != "0" {
		t.Errorf("exitCode = %q, want 0", exitCode)
	}
	if cwd != "/home/noimank" {
		t.Errorf("cwd = %q, want /home/noimank", cwd)
	}

	clean := shell.cleanOutput(rawOutput, "df -h", token)
	if clean != "Filesystem      Size  Used Avail Use% Mounted on\n"+
		"/dev/sda1       100G   50G   50G  50% /\n"+
		"tmpfs           3.1G   44K  3.1G   1% /run/user/1000\n"+
		"=== 运行时间 ===\n"+
		" 20:41:53 up 6 days, 23:40,  1 user,  load average: 0.56" {
		t.Errorf("cleanOutput mismatch:\ngot: %q", clean)
	}

	// Sentinel and prompt must not leak into final output.
	if strings.Contains(clean, "noimank@debian-server") {
		t.Error("prompt leaked into final output")
	}
	if strings.Contains(clean, "__RBSH_DONE__") {
		t.Error("done sentinel leaked into final output")
	}
}

func TestDonePattern_SingleLineOutput(t *testing.T) {
	shell := &PersistentShell{}
	token := "deadbeef12345678deadbeef12345678"
	pattern := shell.donePattern(token)

	input := "__RBSH_START__:deadbeef12345678deadbeef12345678__\n" +
		"total 42\n" +
		"__RBSH_DONE__:deadbeef12345678deadbeef12345678:0:CWD:/tmp__\n"

	m := pattern.FindSubmatch([]byte(input))
	if m == nil {
		t.Fatal("regex did not match single-line output")
	}

	clean := shell.cleanOutput(m[1], "ls", token)
	if clean != "total 42" {
		t.Errorf("cleanOutput = %q, want %q", clean, "total 42")
	}
}

func TestDonePattern_NegativeExitCode(t *testing.T) {
	shell := &PersistentShell{}
	token := "00000000000000000000000000000000"
	pattern := shell.donePattern(token)

	input := "__RBSH_START__:00000000000000000000000000000000__\n" +
		"command not found\n" +
		"__RBSH_DONE__:00000000000000000000000000000000:-127:CWD:/root__\n"

	m := pattern.FindSubmatch([]byte(input))
	if m == nil {
		t.Fatal("regex did not match negative exit code")
	}
	if string(m[2]) != "-127" {
		t.Errorf("exitCode = %q, want -127", string(m[2]))
	}
	if string(m[3]) != "/root" {
		t.Errorf("cwd = %q, want /root", string(m[3]))
	}

	clean := shell.cleanOutput(m[1], "nonexistent", token)
	if clean != "command not found" {
		t.Errorf("cleanOutput = %q, want %q", clean, "command not found")
	}
}

func TestDonePattern_EmptyOutput(t *testing.T) {
	shell := &PersistentShell{}
	token := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pattern := shell.donePattern(token)

	input := "__RBSH_START__:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa__\n" +
		"__RBSH_DONE__:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:0:CWD:/home__\n"

	m := pattern.FindSubmatch([]byte(input))
	if m == nil {
		t.Fatal("regex did not match empty output")
	}

	clean := shell.cleanOutput(m[1], "true", token)
	if clean != "" {
		t.Errorf("cleanOutput = %q, want empty string", clean)
	}
}

func TestDonePattern_CRLF(t *testing.T) {
	shell := &PersistentShell{}
	token := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	pattern := shell.donePattern(token)

	input := "__RBSH_START__:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb__\r\n" +
		"hello world\r\n" +
		"__RBSH_DONE__:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb:0:CWD:/tmp__\r\n"

	m := pattern.FindSubmatch([]byte(input))
	if m == nil {
		t.Fatal("regex did not match CRLF output")
	}

	clean := shell.cleanOutput(m[1], "echo hello", token)
	if clean != "hello world" {
		t.Errorf("cleanOutput = %q, want %q", clean, "hello world")
	}
}

// Regression for the "cat prints blank lines" bug: cat of a Windows (CRLF)
// text file through an ONLCR PTY delivers '\r\r\n' per line. cleanOutput must
// yield one line per source line, with no inserted blank lines.
func TestCleanOutput_CatCRLFFile(t *testing.T) {
	shell := &PersistentShell{}
	token := "cccccccccccccccccccccccccccccccc"
	raw := []byte("header row\r\r\n" +
		"data line 1\r\r\n" +
		"data line 2\r\r\n")
	clean := shell.cleanOutput(raw, "cat win.txt", token)
	want := "header row\ndata line 1\ndata line 2"
	if clean != want {
		t.Errorf("cleanOutput = %q, want %q", clean, want)
	}
}

func TestBuildPayload_HasNoSentinelLiterals(t *testing.T) {
	s := NewPersistentShell(nil, 100, 30, false, "", "")
	token := "abc123def456abc123def456abc1"
	p := string(s.buildPayload("echo hi", token))

	// Sentinels must never appear literally in the payload: a shell that echoes
	// its input (zsh's zle does) would otherwise reproduce them, and the echoed
	// line could be parsed as command framing. They live in $__rbsh_st /
	// $__rbsh_dn instead, seeded once by initPayload.
	for _, lit := range []string{startPrefix, donePrefix} {
		if strings.Contains(p, lit) {
			t.Fatalf("payload contains sentinel literal %q: %s", lit, p)
		}
	}
	if !strings.Contains(p, token) {
		t.Fatalf("payload missing token: %s", p)
	}
	// Framing is printed from the variables, not from literals.
	for _, part := range []string{`"$__rbsh_st"`, `"$__rbsh_dn"`} {
		if !strings.Contains(p, part) {
			t.Fatalf("payload missing framing var %q: %s", part, p)
		}
	}
	if !strings.Contains(p, `eval "$__rbsh_cmd"`) {
		t.Fatalf("payload missing eval: %s", p)
	}
}

// A shell whose rc — or a previous debugging command — enabled xtrace/verbose
// prints the whole wrapper, framing included, into the capture. Every payload
// must clear those options *before* the framing starts, so only the first
// command's trace can leak (and that lands before the start sentinel, which the
// scanner discards).
func TestBuildPayload_DisablesTraceAndVerboseFirst(t *testing.T) {
	s := NewPersistentShell(nil, 100, 30, false, "", "")
	token := "abc123def456abc123def456abc1"
	p := string(s.buildPayload("echo hi", token))

	if !strings.HasPrefix(p, "set +x; set +v; ") {
		t.Fatalf("payload must clear xtrace/verbose before framing: %s", p)
	}
	// The exit status is expanded by the done printf itself, keeping the
	// trailer to a single command whose trace is easy to strip.
	if !strings.Contains(p, `"$?"`) {
		t.Fatalf("done frame must expand $? directly: %s", p)
	}
	if strings.Contains(p, "__rbsh_e") {
		t.Fatalf("obsolete __rbsh_e capture must be gone: %s", p)
	}
}

func TestQuietTerminal_DisablesTraceAndVerbose(t *testing.T) {
	if !strings.HasPrefix(quietTerminal, "set +x; set +v; ") {
		t.Fatalf("quietTerminal must start by disabling xtrace/verbose: %s", quietTerminal)
	}
}

func TestInitPayload_SeedsSentinelVariables(t *testing.T) {
	init := initPayload()
	for _, want := range []string{
		"__rbsh_st='" + startPrefix + "'",
		"__rbsh_dn='" + donePrefix + "'",
	} {
		if !strings.Contains(init, want) {
			t.Fatalf("init missing %q: %s", want, init)
		}
	}
	// The MCP shell needs no prompt at all; touching PS1 would couple framing
	// to prompt semantics, which differ between shells.
	if strings.Contains(init, "PS1") {
		t.Fatalf("init must not touch PS1: %s", init)
	}
}

// The probe line is what resolves an interrupted command: every interactive
// shell aborts the payload line on ^C, so the payload's own done sentinel never
// prints. The probe prints a complete frame with the interrupt exit code and
// the live cwd using only POSIX printf.
func TestProbePayload_EmitsCompleteInterruptFrame(t *testing.T) {
	s := NewPersistentShell(nil, 100, 30, false, "", "")
	token := "abc123def456abc123def456abc1"
	p := s.probePayload(token)

	if !strings.Contains(p, `"$__rbsh_dn"`) {
		t.Fatalf("probe does not use the done sentinel variable: %s", p)
	}
	if !strings.Contains(p, token) {
		t.Fatalf("probe missing token: %s", p)
	}
	if !strings.Contains(p, fmt.Sprint(interruptExitCode)) {
		t.Fatalf("probe missing interrupt exit code: %s", p)
	}
	if !strings.Contains(p, "CWD:") || !strings.Contains(p, `"$PWD"`) {
		t.Fatalf("probe missing cwd capture: %s", p)
	}
	// No sentinel literal: the probe line can itself be echoed.
	for _, lit := range []string{startPrefix, donePrefix} {
		if strings.Contains(p, lit) {
			t.Fatalf("probe contains sentinel literal %q: %s", lit, p)
		}
	}
}

// The probe's frame must be recognised by the same done regex the payload uses,
// with exit 130 and the real cwd, and the partial output preserved.
func TestProbePayload_ParsedByDonePattern(t *testing.T) {
	s := NewPersistentShell(nil, 100, 30, false, "", "")
	token := "abc123def456abc123def456abc1"

	buf := []byte(startPrefix + ":" + token + "__\r\nPARTIAL\r\n" +
		donePrefix + ":" + token + ":130:CWD:/home/noimank__\r\n")

	m := s.donePattern(token).FindSubmatch(buf)
	if m == nil {
		t.Fatal("probe frame not matched by donePattern")
	}
	if got := string(m[2]); got != "130" {
		t.Errorf("exit code = %q, want 130", got)
	}
	if got := string(m[3]); got != "/home/noimank" {
		t.Errorf("cwd = %q, want /home/noimank", got)
	}
	if !strings.Contains(string(m[1]), "PARTIAL") {
		t.Errorf("partial output lost: %q", m[1])
	}
}

// cleanOutput must drop leading blank lines and preserve content, regardless of
// which shell produced the bytes.
func TestCleanOutput_TrimsSurroundingBlankLines(t *testing.T) {
	s := &PersistentShell{}
	token := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	raw := []byte("\r\n\r\nactual output\r\n\r\n")
	if got := s.cleanOutput(raw, "echo x", token); got != "actual output" {
		t.Errorf("cleanOutput = %q, want %q", got, "actual output")
	}
}
func TestCleanOutput_StripsEchoedStartSentinel(t *testing.T) {
	token := "6f9086745477c19da9920a220f75286f"
	sh := &PersistentShell{}
	start := startPrefix + ":" + token + "__"
	done := donePrefix + ":" + token + ":"

	// Payload echo (with a contiguous sentinel copy) + the real sentinel and
	// output, then the done sentinel. This is the live byte shape.
	buf := []byte("echo-junk\r\n" + start + "\r\n" + start + "\r\nOUT0\r\n" +
		done + "130:CWD:/tmp__\r\n")

	m := sh.donePattern(token).FindSubmatch(buf)
	if m == nil {
		t.Fatal("done pattern did not match")
	}
	// The captured group does begin with the echoed sentinel — that is the bug.
	if !strings.HasPrefix(string(m[1]), start) {
		t.Fatalf("test precondition lost: m[1] = %q", m[1])
	}

	got := sh.cleanOutput(m[1], "printf OUT0", token)
	if got != "OUT0" {
		t.Errorf("cleanOutput = %q, want %q — echoed start sentinel leaked", got, "OUT0")
	}
	if strings.Contains(got, startPrefix) {
		t.Errorf("start sentinel leaked into output: %q", got)
	}
}

// A command whose real output happens to start with sentinel-like text must
// not be mangled: only lines carrying THIS command's token are stripped.
func TestCleanOutput_KeepsForeignSentinelText(t *testing.T) {
	sh := &PersistentShell{}
	token := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	raw := []byte("__RBSH_START__:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb__\nreal output")
	got := sh.cleanOutput(raw, "echo x", token)
	if got != "__RBSH_START__:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb__\nreal output" {
		t.Errorf("foreign sentinel text was stripped: %q", got)
	}
}

// When the executed command enables tracing for itself (set -x; …), the shell
// traces every simple command — including the wrapper's done printf. That
// trailer trace is not command output and must be stripped; the command's own
// trace lines are what the caller asked for and stay.
func TestCleanOutput_StripsDonePrintfTrace(t *testing.T) {
	sh := &PersistentShell{}
	token := "08d0f15492b75490b14acc43f755765f"
	raw := []byte("echo HI\nHI\necho THERE\nTHERE\n" +
		"printf '%s:%s:%s:CWD:%s__\\n' __RBSH_DONE__ " + token + " 0 /home/noimank\n")

	got := sh.cleanOutput(raw, "set -x; echo HI; echo THERE", token)
	want := "echo HI\nHI\necho THERE\nTHERE"
	if got != want {
		t.Errorf("trailer trace not stripped:\ngot  %q\nwant %q", got, want)
	}
}

// Older payloads captured $? into __rbsh_e, so their traced trailer was two
// lines. Keep stripping those as a safety net, but only when a done-frame trace
// proves the trailer was traced.
func TestCleanOutput_StripsLegacyExitTrace(t *testing.T) {
	sh := &PersistentShell{}
	token := "08d0f15492b75490b14acc43f755765f"
	raw := []byte("OUT\n__rbsh_e=0 \n" +
		"printf '%s:%s:%s:CWD:%s__\\n' __RBSH_DONE__ " + token + " 0 /home/noimank\n")

	if got := sh.cleanOutput(raw, "echo OUT", token); got != "OUT" {
		t.Errorf("legacy trailer trace not stripped: %q", got)
	}
}

// The tail stripper must not eat real output that merely resembles wrapper
// bookkeeping: without a done-frame trace, nothing is stripped.
func TestCleanOutput_KeepsTrailingSetPlusX(t *testing.T) {
	sh := &PersistentShell{}
	token := "08d0f15492b75490b14acc43f755765f"
	raw := []byte("mode: debug\nset +x")
	if got := sh.cleanOutput(raw, "cat mode.txt", token); got != "mode: debug\nset +x" {
		t.Errorf("real output was stripped: %q", got)
	}
}

// A done sentinel that carries a different command's token is real output, not
// this command's framing.
func TestCleanOutput_KeepsForeignDoneTrace(t *testing.T) {
	sh := &PersistentShell{}
	token := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	line := "printf '%s:%s:%s:CWD:%s__\\n' __RBSH_DONE__ bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 0 /tmp"
	if got := sh.cleanOutput([]byte("log\n"+line), "cat log", token); got != "log\n"+line {
		t.Errorf("foreign done trace was stripped: %q", got)
	}
}
