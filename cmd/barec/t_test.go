// The tests' own tools. Each test body runs in a process of its own (run): the test binary starts itself again for
// that one test, in a fresh folder with its own $BAREC_HOME, so a test may change the environment, the working
// directory and barec's globals without reaching the next one, and the tests run side by side. A test calls barec's
// functions directly, runs the binary (barec), or drives it on a pseudo-terminal (term), against the fake model
// server in fake_chat_test.go.
package main

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

const (
	childEnv     = "BAREC_T_CHILD" // set in the process that runs one test's body: this test's folder
	rootEnv      = "BAREC_T_ROOT"  // the repository
	testTimeoutS = 120
	task         = "Create hello.txt containing hello.\n"
)

// T is one test, running in its own process and folder.
type T struct {
	*testing.T
	tmp  string // this test's own folder (real path); the working directory when it starts
	home string // $BAREC_HOME: <tmp>/barec-home, not created
	root string // the repository
}

// TestMain builds the barec under test once and prepares what every test's process inherits.
func TestMain(m *testing.M) {
	if os.Getenv(childEnv) != "" {
		os.Exit(m.Run())
	}
	base, err := os.MkdirTemp("", "barec-tests.")
	if err == nil {
		base, err = filepath.EvalSymlinks(base)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	root, _ := filepath.Abs("../..")
	os.Setenv(rootEnv, root)
	os.Setenv("BAREC_T_BASE", base)
	if os.Getenv("BAREC_BIN") == "" {
		bin := filepath.Join(base, "barec-bin", "barec")
		args := []string{"build", "-o", bin}
		if raceEnabled {
			args = append(args, "-race")
		}
		build := exec.Command("go", append(args, ".")...)
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "cannot build barec: %s\n%s", err, out)
			os.Exit(2)
		}
		os.Setenv("BAREC_BIN", bin)
	}
	plainBash(base)
	// Never the real person's folders, no key from the environment, and no proxy between barec and 127.0.0.1.
	os.Setenv("BAREC_HOME", filepath.Join(base, "no-test-home"))
	os.Setenv("NO_PROXY", "*")
	os.Setenv("no_proxy", "*")
	for _, name := range []string{"BAREC_DISPLAY_DEFAULTS", "OPENAI_API_KEY", "VISUAL", "EDITOR", "NO_COLOR",
		"COLORTERM", "COLORFGBG", "BASH_ENV"} {
		os.Unsetenv(name)
	}
	code := m.Run()
	if os.Getenv("BAREC_TEST_KEEP") != "" {
		fmt.Printf("test folders kept in %s\n", base)
	} else {
		os.RemoveAll(base)
	}
	os.Exit(code)
}

// plainBash: barec runs commands with `bash -lc`, and what the machine's login files print would end up in the tool
// results. So the first bash on PATH is one that drops the -l: --noprofile would still read the logout files.
func plainBash(base string) {
	bash, err := exec.LookPath("bash")
	if err == nil {
		bash, err = filepath.EvalSymlinks(bash)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "the tests need bash on PATH")
		os.Exit(2)
	}
	dir := filepath.Join(base, "bin")
	text := fmt.Sprintf("#!%s\n[ \"$1\" = -lc ] && { shift; set -- -c \"$@\"; }\nexec -a bash '%s' \"$@\"\n", bash, bash)
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "bash"), []byte(text), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

var folderMu sync.Mutex
var folderN int

// run runs body as the test, in a process of its own. Every test that touches files, the environment or barec's
// globals is written `func TestX(t *testing.T) { run(t, func(t *T) { ... }) }`.
func run(t *testing.T, body func(t *T)) {
	t.Helper()
	if tmp := os.Getenv(childEnv); tmp != "" {
		body(&T{T: t, tmp: tmp, home: filepath.Join(tmp, "barec-home"), root: os.Getenv(rootEnv)})
		return
	}
	t.Parallel()
	folderMu.Lock()
	folderN++
	tmp := filepath.Join(os.Getenv("BAREC_T_BASE"), fmt.Sprint(folderN))
	folderMu.Unlock()
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	child.Dir = tmp
	child.Env = append(os.Environ(), childEnv+"="+tmp, "BAREC_HOME="+filepath.Join(tmp, "barec-home"),
		"XDG_CONFIG_HOME="+filepath.Join(tmp, "xdg-config-unused"), // in case a test unsets BAREC_HOME
		"XDG_STATE_HOME="+filepath.Join(tmp, "xdg-state-unused"), "PWD="+tmp)
	var out bytes.Buffer
	child.Stdout, child.Stderr = &out, &out
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s\n%s", err, out.String())
		}
		if testing.Verbose() {
			t.Log(out.String())
		}
	case <-time.After(testTimeoutS * time.Second):
		child.Process.Kill()
		<-done
		t.Fatalf("timed out\n%s", out.String())
	}
}

// ---- checks ---------------------------------------------------------------------------------------------------------

func (t *T) eq(got, want string) bool {
	t.Helper()
	if got != want {
		t.Errorf("strings differ\n--- want\n%s\n--- got\n%s\n---", want, got)
	}
	return got == want
}

func (t *T) contains(hay, needle string) bool {
	t.Helper()
	if !strings.Contains(hay, needle) {
		t.Errorf("missing %q in:\n%s\n---", needle, hay)
		return false
	}
	return true
}

func (t *T) lacks(hay, needle string) bool {
	t.Helper()
	if strings.Contains(hay, needle) {
		t.Errorf("unexpected %q in:\n%s\n---", needle, hay)
		return false
	}
	return true
}

func (t *T) intEq(got, want int) bool {
	t.Helper()
	if got != want {
		t.Errorf("got %d, want %d", got, want)
	}
	return got == want
}

// expect is EXPECT(cond); require stops the test.
func (t *T) expect(cond bool, what string) {
	t.Helper()
	if !cond {
		t.Errorf("not true: %s", what)
	}
}

func (t *T) require(cond bool, what string) {
	t.Helper()
	if !cond {
		t.Fatalf("not true: %s", what)
	}
}

// J is JSON in tests, with ' for " so it reads as JSON: J("{'a': [1, 'x']}"). \' is a quote that stays.
func J(text string) any {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\\' && i+1 < len(text) && text[i+1] == '\'':
			i++
			b.WriteByte('\'')
		case text[i] == '\'':
			b.WriteByte('"')
		default:
			b.WriteByte(text[i])
		}
	}
	v := jsonLoose(b.String())
	if v == nil {
		panic("J(): not JSON: " + b.String())
	}
	return v
}

func dump(v any) string {
	if v == nil {
		return "(none)"
	}
	return jsonDump(v, 0)
}

// jsonSame compares as cJSON_Compare did: objects whatever the order of their keys.
func jsonSame(a, b any) bool {
	switch x := a.(type) {
	case *Obj:
		y, ok := b.(*Obj)
		if !ok || x == nil || y == nil || len(x.m) != len(y.m) {
			return ok && x == nil && y == nil
		}
		for _, f := range x.m {
			if other := y.get(f.key); other == nil || !jsonSame(f.val, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonSame(x[i], y[i]) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && (x == y || math.Abs(x-y) <= math.Max(math.Abs(x), math.Abs(y))*2.3e-16)
	case nil:
		return b == nil
	}
	return a == b
}

// jsonEq: got is a JSON value; want is JSON text in J() notation.
func (t *T) jsonEq(got any, want string) bool {
	t.Helper()
	w := J(want)
	if got == nil || !jsonSame(got, w) {
		t.Errorf("JSON differs\n--- want\n%s\n--- got\n%s\n---", dump(w), dump(got))
		return false
	}
	return true
}

// ---- folders --------------------------------------------------------------------------------------------------------

func (t *T) path(rel string) string {
	return pathJoin(t.tmp, rel)
}

func (t *T) rootPath(rel string) string {
	return pathJoin(t.root, rel)
}

// write writes text to path, making its folders.
func (t *T) write(path, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatalf("cannot write %s: %s", path, err)
	}
}

// read is the whole file; ok false when it cannot be read.
func (t *T) read(path string) string {
	text, _ := t.readOk(path)
	return text
}

func (t *T) readOk(path string) (string, bool) {
	raw, err := os.ReadFile(path)
	return string(raw), err == nil
}

// ---- running programs -----------------------------------------------------------------------------------------------

// opts says how a program is run.
type opts struct {
	cwd      string   // "": the test's folder
	input    *string  // stdin; nil: none (/dev/null)
	env      []string // "NAME=VALUE" to set, "NAME" to unset
	cleanEnv bool     // start from an empty environment instead of the test's
	timeoutS float64  // 0: 60
	outPath  string   // stdout goes to this file (opened for writing, not truncated), not to out
}

// in is text as a program's standard input.
func in(text string) *string {
	return &text
}

type result struct {
	status   int // exit status; 128 + signal when killed
	out, err string
}

func barecBin() string {
	return os.Getenv("BAREC_BIN")
}

func envWith(base, changes []string, clean bool) []string {
	var env []string
	if !clean {
		for _, e := range base {
			name, _, _ := strings.Cut(e, "=")
			replaced := false
			for _, c := range changes {
				changed, _, _ := strings.Cut(c, "=")
				replaced = replaced || changed == name
			}
			if !replaced {
				env = append(env, e)
			}
		}
	}
	for _, c := range changes {
		if strings.Contains(c, "=") {
			env = append(env, c)
		}
	}
	return env
}

func statusOf(state *os.ProcessState) int {
	ws, ok := state.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}

// proc is a program in the background, with its output collected by wait.
type proc struct {
	t        *T
	cmd      *exec.Cmd
	mu       sync.Mutex
	out, err bytes.Buffer
	scanned  int // how far readLineWith has looked
	outDone  chan struct{}
	errDone  chan struct{}
	timeoutS float64
	isBarec  bool
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// startProc starts argv; its input is written while it runs.
func (t *T) startProc(o opts, argv ...string) *proc {
	t.Helper()
	p := &proc{t: t, timeoutS: o.timeoutS, outDone: make(chan struct{}), errDone: make(chan struct{})}
	if p.timeoutS <= 0 {
		p.timeoutS = 60
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = o.cwd
	if cmd.Dir == "" {
		cmd.Dir = t.tmp
	}
	cmd.Env = envWith(os.Environ(), o.env, o.cleanEnv)
	if o.input != nil {
		cmd.Stdin = strings.NewReader(*o.input)
	}
	errPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	var outPipe io.ReadCloser
	if o.outPath != "" {
		file, err := os.OpenFile(o.outPath, os.O_WRONLY|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatalf("cannot open %s: %s", o.outPath, err)
		}
		defer file.Close()
		cmd.Stdout = file
		close(p.outDone)
	} else if outPipe, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cannot start %s: %s", argv[0], err)
	}
	if outPipe != nil {
		go func() { io.Copy(lockedWriter{&p.mu, &p.out}, outPipe); close(p.outDone) }()
	}
	go func() { io.Copy(lockedWriter{&p.mu, &p.err}, errPipe); close(p.errDone) }()
	p.cmd = cmd
	return p
}

func (p *proc) pid() int {
	return p.cmd.Process.Pid
}

func (p *proc) wait() result {
	p.t.Helper()
	both := make(chan struct{})
	go func() { <-p.outDone; <-p.errDone; close(both) }()
	timedOut := false
	select {
	case <-both:
	case <-time.After(time.Duration(p.timeoutS * float64(time.Second))):
		timedOut = true
		p.cmd.Process.Kill()
		// what it started may hold the pipes open: do not wait for those
		select {
		case <-both:
		case <-time.After(2 * time.Second):
		}
	}
	p.cmd.Wait()
	p.mu.Lock()
	r := result{status: statusOf(p.cmd.ProcessState), out: p.out.String(), err: p.err.String()}
	p.mu.Unlock()
	if timedOut {
		p.t.Errorf("%s: still running after %.0fs; killed", p.cmd.Path, p.timeoutS)
	}
	// a race detector build reports on stderr; a report is a failure whatever the exit status
	if p.isBarec && (strings.Contains(r.err, "WARNING: DATA RACE") || strings.Contains(r.err, "panic: ")) {
		p.t.Errorf("barec reported:\n%s", r.err)
	}
	return r
}

// readLineWith reads p's stdout until a line holding wanted comes; that line. What was read stays for wait.
func (p *proc) readLineWith(wanted string, timeoutS float64) string {
	p.t.Helper()
	deadline := time.Now().Add(time.Duration(timeoutS * float64(time.Second)))
	for {
		p.mu.Lock()
		text := p.out.String()
		p.mu.Unlock()
		for {
			nl := strings.IndexByte(text[p.scanned:], '\n')
			if nl < 0 {
				break
			}
			line := text[p.scanned : p.scanned+nl]
			p.scanned += nl + 1
			if strings.Contains(line, wanted) {
				return line
			}
		}
		ended := false
		select {
		case <-p.outDone:
			ended = true
		default:
		}
		if ended || time.Now().After(deadline) {
			p.t.Fatalf("no line with %q on stdout; it said:\n%s\n---", wanted, text)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runIn runs any command, for the few tests that are not about barec itself (git).
func (t *T) runIn(o opts, argv ...string) result {
	t.Helper()
	return t.startProc(o, argv...).wait()
}

func (t *T) barecStart(o opts, args ...string) *proc {
	t.Helper()
	p := t.startProc(o, append([]string{barecBin()}, args...)...)
	p.isBarec = true
	return p
}

// barec runs the barec under test with args and waits for it.
func (t *T) barec(args ...string) result {
	t.Helper()
	return t.barecIn(opts{}, args...)
}

func (t *T) barecIn(o opts, args ...string) result {
	t.Helper()
	return t.barecStart(o, args...).wait()
}

// exitIs fails (and stops) the test unless r ended with status; shows its output.
func (t *T) exitIs(r result, want int) {
	t.Helper()
	if r.status != want {
		t.Fatalf("exit %d, want %d\n--- stdout\n%s\n--- stderr\n%s\n---", r.status, want, r.out, r.err)
	}
}

// ---- a terminal -----------------------------------------------------------------------------------------------------

// term is barec on a pseudo-terminal, as a person has it (TERM=dumb, COLUMNS=200). What it shows is kept as a screen
// that scrolls: finished lines, then the line the cursor is on, which the program may still redraw (the line editor
// does at every key). expect waits for text to appear on it.
type term struct {
	t       *T
	cmd     *exec.Cmd
	file    *os.File // the terminal's own side, for termios and the window size
	mu      sync.Mutex
	raw     []byte
	done    int    // raw bytes drawn
	lines   []byte // the finished lines
	cur     []rune // the line the cursor is on
	col     int
	seen    int // in the screen: where expect looks from
	rawSeen int
	status  int // -1 while running
	eof     chan struct{}
	exited  chan struct{}
}

// term starts barec on a pseudo-terminal. It is closed (killed if still running) when the test ends.
func (t *T) term(o opts, args ...string) *term {
	t.Helper()
	cmd := exec.Command(barecBin(), args...)
	cmd.Dir = o.cwd
	if cmd.Dir == "" {
		cmd.Dir = t.tmp
	}
	// the test's changes win over the terminal's defaults
	base := envWith(os.Environ(), []string{"TERM=dumb", "COLUMNS=200", "LINES=50"}, o.cleanEnv)
	cmd.Env = envWith(base, o.env, false)
	// the terminal has to be the program's controlling one, or Ctrl-C typed into it interrupts nothing
	file, err := pty.StartWithAttrs(cmd, nil, &syscall.SysProcAttr{Setsid: true, Setctty: true})
	if err != nil {
		t.Fatal(err)
	}
	tm := &term{t: t, cmd: cmd, file: file, status: -1, eof: make(chan struct{}), exited: make(chan struct{})}
	go tm.pump()
	go func() { cmd.Wait(); close(tm.exited) }()
	t.Cleanup(tm.close)
	return tm
}

func (tm *term) pump() {
	buf := make([]byte, 65536)
	for {
		n, err := tm.file.Read(buf)
		if n > 0 {
			tm.mu.Lock()
			tm.raw = append(tm.raw, buf[:n]...)
			tm.draw()
			tm.mu.Unlock()
		}
		if err != nil { // EIO once the program has closed its side
			close(tm.eof)
			return
		}
	}
}

func (tm *term) put(r rune) {
	for len(tm.cur) < tm.col {
		tm.cur = append(tm.cur, ' ')
	}
	if tm.col < len(tm.cur) {
		tm.cur[tm.col] = r
	} else {
		tm.cur = append(tm.cur, r)
	}
	tm.col++
}

// csi does what one control sequence asks of the line the cursor is on; colors and the rest are left out.
func (tm *term) csi(params string, final byte) {
	n := 0
	fmt.Sscanf(params, "%d", &n)
	switch final {
	case 'G':
		tm.col = max(n, 1) - 1
	case 'D':
		tm.col = max(tm.col-max(n, 1), 0)
	case 'C':
		tm.col += max(n, 1)
	case 'K', 'J':
		if n == 2 && final == 'K' {
			tm.cur = tm.cur[:0]
		} else if tm.col < len(tm.cur) {
			tm.cur = tm.cur[:tm.col]
		}
	}
}

// draw puts what has come in on the screen, holding back an escape sequence that is not complete yet.
func (tm *term) draw() {
	const query = "\x1b]11;?\x1b\\"
	for tm.done < len(tm.raw) {
		p := tm.raw[tm.done:]
		switch c := p[0]; {
		case c == '\r':
			tm.col = 0
			tm.done++
		case c == '\b':
			tm.col = max(tm.col-1, 0)
			tm.done++
		case c == '\a':
			tm.done++
		case c == '\n':
			tm.lines = append(tm.lines, strings.TrimRight(string(tm.cur), " ")...)
			tm.lines = append(tm.lines, '\n')
			tm.cur, tm.col = tm.cur[:0], 0
			tm.done++
		case c == 0x1b:
			if len(p) < 2 {
				return
			}
			if p[1] == ']' { // hide only barec's OSC 11 query, not arbitrary OSC
				n := min(len(p), len(query))
				if string(p[:n]) == query[:n] {
					if n < len(query) {
						return
					}
					tm.done += n
					continue
				}
			}
			if p[1] != '[' { // not a CSI: keep it
				tm.put(rune(c))
				tm.done++
				continue
			}
			q := 2
			for q < len(p) && (p[q] >= '0' && p[q] <= '9' || p[q] == ';' || p[q] == '?') {
				q++
			}
			if q >= len(p) {
				return
			}
			if p[q] >= 'a' && p[q] <= 'z' || p[q] >= 'A' && p[q] <= 'Z' {
				tm.csi(string(p[2:q]), p[q])
				tm.done += q + 1
			} else {
				tm.put(rune(c))
				tm.done++
			}
		default:
			r, size := rune(c), 1
			if c >= 0x80 {
				if !fullRune(p) {
					return
				}
				r, size = decodeRune(p)
			}
			tm.put(r)
			tm.done += size
		}
	}
}

func fullRune(p []byte) bool {
	need := 1
	switch {
	case p[0] >= 0xf0:
		need = 4
	case p[0] >= 0xe0:
		need = 3
	case p[0] >= 0xc0:
		need = 2
	}
	return len(p) >= need
}

func decodeRune(p []byte) (rune, int) {
	r := []rune(string(p[:min(len(p), 4)]))
	return r[0], len(string(r[0]))
}

func (tm *term) screenLocked() string {
	return string(tm.lines) + string(tm.cur)
}

// screen is everything shown so far.
func (tm *term) screen() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.screenLocked()
}

// rawText is everything shown so far, including escape sequences.
func (tm *term) rawText() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return string(tm.raw)
}

func (tm *term) expectAt(wanted string, timeoutS float64, consume bool) string {
	tm.t.Helper()
	if timeoutS <= 0 {
		timeoutS = 20
	}
	deadline := time.Now().Add(time.Duration(timeoutS * float64(time.Second)))
	for {
		tm.mu.Lock()
		screen := tm.screenLocked()
		from := min(tm.seen, len(screen))
		if at := strings.Index(screen[from:], wanted); at >= 0 {
			before := screen[from : from+at]
			tm.seen = from + at
			if consume {
				tm.seen += len(wanted)
			}
			tm.mu.Unlock()
			return before
		}
		tm.mu.Unlock()
		if time.Now().After(deadline) {
			tm.t.Fatalf("%q did not appear; the screen since the last match:\n%s\n---", wanted, screen[from:])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// expect waits for wanted to appear on screen and returns what came before it (0: 20 seconds).
func (tm *term) expect(wanted string, timeoutS float64) string {
	tm.t.Helper()
	return tm.expectAt(wanted, timeoutS, true)
}

// expectBefore is the same, but stops in front of wanted: it is still there for the next expect.
func (tm *term) expectBefore(wanted string, timeoutS float64) string {
	tm.t.Helper()
	return tm.expectAt(wanted, timeoutS, false)
}

// expectRaw waits for wanted in what the program wrote, before escape sequences are taken out.
func (tm *term) expectRaw(wanted string, timeoutS float64) string {
	tm.t.Helper()
	if timeoutS <= 0 {
		timeoutS = 20
	}
	deadline := time.Now().Add(time.Duration(timeoutS * float64(time.Second)))
	for {
		tm.mu.Lock()
		raw := string(tm.raw[tm.rawSeen:])
		if at := strings.Index(raw, wanted); at >= 0 {
			tm.rawSeen += at + len(wanted)
			tm.mu.Unlock()
			return raw[:at]
		}
		tm.mu.Unlock()
		if time.Now().After(deadline) {
			tm.t.Fatalf("raw %q did not appear; raw output:\n%q\n---", wanted, raw)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (tm *term) pid() int {
	return tm.cmd.Process.Pid
}

// send types keys.
func (tm *term) send(keys string) {
	tm.t.Helper()
	if _, err := tm.file.WriteString(keys); err != nil {
		tm.t.Fatalf("cannot type: %s", err)
	}
}

// line types text and Enter.
func (tm *term) line(text string) {
	tm.t.Helper()
	tm.send(text + "\n")
}

// wait reads until the program ends; its exit status (0: 20 seconds).
func (tm *term) wait(timeoutS float64) int {
	tm.t.Helper()
	if timeoutS <= 0 {
		timeoutS = 20
	}
	select {
	case <-tm.exited:
	case <-time.After(time.Duration(timeoutS * float64(time.Second))):
		tm.t.Fatalf("still running; the screen:\n%s\n---", tm.screen())
	}
	select { // what it wrote last
	case <-tm.eof:
	case <-time.After(time.Second):
	}
	tm.status = statusOf(tm.cmd.ProcessState)
	return tm.status
}

func (tm *term) close() {
	select {
	case <-tm.exited:
	default:
		tm.cmd.Process.Kill()
		<-tm.exited
	}
	tm.file.Close()
	if screen := tm.screen(); strings.Contains(screen, "WARNING: DATA RACE") || strings.Contains(screen, "panic: ") {
		tm.t.Errorf("barec reported:\n%s", screen)
	}
}

// ---- servers and stubs ----------------------------------------------------------------------------------------------

var closedPortNumber int
var closedPortHeld []io.Closer

// closedPort is a port of 127.0.0.1 where a connection is refused for as long as the test runs. An established
// connection keeps its port taken while nothing listens there, so a connection is refused on every system.
func (t *T) closedPort() int {
	t.Helper()
	if closedPortNumber != 0 {
		return closedPortNumber
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	closedPortHeld = []io.Closer{client, server} // open until the test ends
	closedPortNumber = listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return closedPortNumber
}

func (t *T) closedBase() string {
	t.Helper()
	return fmt.Sprintf("http://127.0.0.1:%d/v1", t.closedPort())
}

// stub is an executable shell script dir/name running body.
func (t *T) stub(dir, name, body string) {
	t.Helper()
	path := pathJoin(dir, name)
	t.write(path, fmt.Sprintf("#!/bin/sh\n%s\n", body))
	os.Chmod(path, 0o755)
}

// ---- what barec leaves behind ---------------------------------------------------------------------------------------

// sessions is this machine's session folders (sessionsDir()), sorted, as full paths.
func (t *T) sessions() []string {
	root := sessionsDir()
	names, _ := listDir(root)
	var out []string
	for _, name := range names {
		if path := pathJoin(root, name); isDir(path) {
			out = append(out, path)
		}
	}
	return out
}

// lastSession is the newest of them (they sort by time), or "".
func (t *T) lastSession() string {
	if all := t.sessions(); len(all) > 0 {
		return all[len(all)-1]
	}
	return ""
}

// names is the names in dir, sorted, joined by ", ".
func (t *T) names(dir string) string {
	names, _ := listDir(dir)
	return strings.Join(names, ", ")
}

// state is a session's state.json, or nil.
func (t *T) state(session string) *Obj {
	return asObj(jsonLoadFile(pathJoin(session, "state.json")))
}

// snapshot is every file in dir with a hash of its bytes, one per line: equal snapshots mean nothing in dir changed.
func (t *T) snapshot(dir string) string {
	names, _ := listDir(dir)
	var out strings.Builder
	for _, name := range names {
		path := pathJoin(dir, name)
		if raw, err := os.ReadFile(path); err == nil && isFile(path) {
			fmt.Fprintf(&out, "%s %s\n", name, sha256Hex(raw))
		}
	}
	return out.String()
}

// trust writes $BAREC_HOME/config.json trusting folder, with more (J() text of an object, or "") merged in.
func (t *T) trust(folder, more string) {
	t.Helper()
	cfg := newObj()
	if more != "" {
		cfg = asObj(J(more))
	}
	cfg.set("projects", newObj().set(realPath(folder), "trusted"))
	t.write(pathJoin(t.home, "config.json"), jsonDump(cfg, 0))
}

// settings writes $BAREC_HOME/config.json from J() text.
func (t *T) settings(json string) {
	t.Helper()
	t.write(pathJoin(t.home, "config.json"), jsonDump(J(json), 0))
}

// osLine names the system as the recordings do.
func (t *T) osLine() string {
	sysname, release, machine := unameFields()
	if sysname != "Darwin" {
		return fmt.Sprintf("%s %s (%s)", sysname, release, machine)
	}
	r := t.runIn(opts{}, "sw_vers", "-productVersion")
	return fmt.Sprintf("macOS %s (%s)", strStrip(r.out), machine)
}

// golden is a file in tests/golden with this run's folder, system and date put where the recording had @@TMP@@,
// @@OS@@ and @@DATE@@.
func (t *T) golden(name string) string {
	t.Helper()
	path := t.rootPath(pathJoin("tests/golden", name))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no recording %s", path)
	}
	return strings.NewReplacer("@@TMP@@", t.tmp, "@@OS@@", t.osLine(), "@@DATE@@",
		time.Now().Format("2006-01-02")).Replace(string(raw))
}

// barecOnPath is "PATH=<folder of the barec under test>:$PATH", for runs where the model calls `barec` by name.
func barecOnPath() string {
	return fmt.Sprintf("PATH=%s:%s", filepath.Dir(barecBin()), os.Getenv("PATH"))
}

// ---- what the model was sent ----------------------------------------------------------------------------------------

func messages(body any) []any {
	return jeach(jobj(body, "messages"))
}

// message is message i of a request body (negative: from the end), or nil.
func message(body any, i int) any {
	all := messages(body)
	if i < 0 {
		i += len(all)
	}
	if i < 0 || i >= len(all) {
		return nil
	}
	return all[i]
}

// content is its "content" when a string, else "".
func content(body any, i int) string {
	return jstr(message(body, i), "content")
}

// roles is the roles of a request's messages joined by ",".
func roles(body any) string {
	var out []string
	for _, m := range messages(body) {
		out = append(out, jstr(m, "role"))
	}
	return strings.Join(out, ",")
}

func joined(body any, role string, firstLine bool) string {
	var out []string
	for _, m := range messages(body) {
		text, ok := jstrOk(m, "content")
		if !ok || jstr(m, "role") != role {
			continue
		}
		if firstLine {
			text, _, _ = strings.Cut(text, "\n")
		}
		out = append(out, text)
	}
	return strings.Join(out, "\n---\n")
}

// userTexts is the contents of the user messages, joined by "\n---\n".
func userTexts(body any) string {
	return joined(body, "user", false)
}

// toolFirsts is the first lines of the tool results, joined by "\n---\n".
func toolFirsts(body any) string {
	return joined(body, "tool", true)
}

// bashCall is a script entry: one bash tool call running command.
func bashCall(command string) any {
	return newObj().set("tool_calls", []any{[]any{"bash", newObj().set("command", command)}})
}

var (
	stableUser    = regexp.MustCompile(`\(bash -lc\) as [^ \t\n]+ in the workdir`)
	stableTrailer = regexp.MustCompile(`\[(exit -?[0-9]+|killed \(timeout\)), [0-9]+(\.[0-9]+)?s\]`)
	stableMinutes = regexp.MustCompile(`[0-9]+\.[0-9] min elapsed`)
)

// stable is text without what differs from one run to the next: root (when not "") becomes ROOT, the user running
// the commands USER, and the time a command or the turn took 0.0.
func stable(text, root string) string {
	if root != "" {
		text = strings.ReplaceAll(text, root, "ROOT")
	}
	text = stableUser.ReplaceAllString(text, "(bash -lc) as USER in the workdir")
	text = stableTrailer.ReplaceAllString(text, "[$1, 0.0s]")
	return stableMinutes.ReplaceAllString(text, "0.0 min elapsed")
}

// toolResults is the tool results of a request, each with what differs between runs taken out.
func toolResults(body any) []any {
	out := []any{}
	for _, m := range messages(body) {
		if text, ok := jstrOk(m, "content"); ok && jstr(m, "role") == "tool" {
			out = append(out, stable(text, ""))
		}
	}
	return out
}

// events is the events of a --json run, those of one kind when kind is not "".
func (t *T) events(out, kind string) []any {
	t.Helper()
	events := []any{}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		e := jsonLoose(line)
		if e == nil {
			t.Errorf("not a JSON event: %s", line)
		} else if kind == "" || jstr(e, "kind") == kind {
			events = append(events, e)
		}
	}
	return events
}

// transcript is a session's items.
func (t *T) transcript(session string) []any {
	t.Helper()
	data := jsonLoadFile(pathJoin(session, "transcript.json"))
	if data == nil {
		t.Fatalf("no transcript in %s", session)
	}
	return jeach(jobj(data, "items"))
}

// makeSession is a session folder <tmp>/session that has only its config.json: apiBase, model "fake", workdir
// <tmp>/work, bash_timeout_s 20 and no key, with more (J() text of an object, or "") merged in.
func (t *T) makeSession(apiBase, more string) string {
	t.Helper()
	h, work := t.path("session"), t.path("work")
	os.MkdirAll(work, 0o755)
	cfg := asObj(J("{'model': 'fake', 'bash_timeout_s': 20, 'api_key_env': null}"))
	cfg.set("api_base", apiBase).set("workdir", work)
	if more != "" {
		for _, field := range asObj(J(more)).members() {
			cfg.set(field.key, field.val)
		}
	}
	t.write(pathJoin(h, "config.json"), jsonDump(cfg, 0))
	return h
}

// agentRun runs one message on a session folder in this process, as barec does, without the context block: the
// recordings hold the task as given. Returns the exit status barec would.
func (t *T) agentRun(session, text string) int {
	t.Helper()
	if !isFile(pathJoin(session, stateFile)) {
		workdir := jstr(jsonLoadFile(pathJoin(session, "config.json")), "workdir")
		if workdir == "" {
			workdir = "."
		}
		if err := stateSave(session, sessionIdentity(workdir, false, false)); err != nil {
			t.Fatal(err)
		}
	}
	a := newAgent(session)
	a.withContext = false
	if err := a.open(); err != nil {
		fmt.Fprintf(os.Stderr, "barec: %s\n", err)
		return codeOf(err)
	}
	defer a.close()
	return a.submit(text).exit
}

var _ = runtime.GOOS
