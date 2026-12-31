// The interactive session: a line-editing prompt in a terminal that scrolls. The reply streams as it comes, each
// command the model runs gets a line and the end of its output, Ctrl-C stops the turn, Ctrl-D leaves.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/ergochat/readline"
	"golang.org/x/sys/unix"
)

// Repl is one interactive session.
type Repl struct {
	dir, cwd  string
	a         *Agent
	r         *Renderer
	in        *termInput
	rl        *readline.Instance
	rlcfg     *readline.Config // the one the editor holds: its prompts are changed in place, between keys
	prompt    string           // the person's mark
	showStats bool             // the model, context and tokens under each turn
	quit      bool
	overrides *Obj // the flags, for the sessions /new, /resume and /fork open
}

// say: the text may hold a server's error, a reply or a title: only its words reach the terminal.
func (r *Repl) say(format string, args ...any) {
	r.r.closeLine()
	r.r.write(stripControls(fmt.Sprintf(format, args...)))
	r.r.out.WriteByte('\n')
	r.r.midline = false
	r.r.shown()
	r.r.out.Flush()
}

func (r *Repl) dim(format string, args ...any) {
	r.r.dim(fmt.Sprintf(format, args...))
}

// ---- the terminal's input -------------------------------------------------------------------------------------------
// The editor reads the terminal through this. It gives back what was read ahead of it, drops the terminal's answer
// to the background query (OSC 11 shares the input queue with the keys), answers the editor's question about where
// the cursor is, and turns a SIGINT at the prompt into the Ctrl-C key.

const (
	oscPrefixLen = len("\x1b]11;rgb:")
	oscMax       = 128
	loneEscapeS  = 0.1 // an Escape with nothing after it for this long is the key
	cursorQuery  = "\x1b[6n"
	cursorAtHome = "\x1b[1;1R"
)

type termInput struct {
	mu        sync.Mutex
	pending   []byte
	osc       []byte // what may be the terminal's answer
	hold      int    // of osc: the part the startup query already read
	filter    bool
	escapeAt  float64
	interrupt bool // a SIGINT is Ctrl-C here: a prompt is up
}

// replayCandidate: a long match is a terminal reply, not a command; short mismatches are ordinary escape keys.
func (in *termInput) replayCandidate(candidate []byte) {
	if len(candidate) < oscPrefixLen {
		in.pending = append(in.pending, candidate...)
	}
}

func (in *termInput) filterReplayInvalid() {
	from := in.hold
	if from < oscPrefixLen && len(in.osc) > oscPrefixLen {
		from = oscPrefixLen
	}
	from = min(from, len(in.osc))
	esc := bytes.IndexByte(in.osc[from:], 0x1b)
	if esc < 0 {
		in.pending = append(in.pending, in.osc[from:]...)
		in.osc, in.hold = in.osc[:0], 0
		return
	}
	in.pending = append(in.pending, in.osc[from:from+esc]...)
	in.osc = append(in.osc[:0], in.osc[from+esc:]...)
	in.hold = 0 // the new Escape is input, not the held probe fragment
	switch theme, _ := osc11Theme(in.osc); theme {
	case osc11Incomplete:
	case osc11Dark, osc11Light:
		in.osc = in.osc[:0]
	default:
		in.pending = append(in.pending, in.osc...) // unmatched new sequence: replay all of it
		in.osc = in.osc[:0]
	}
}

func (in *termInput) filterByte(c byte) {
	if len(in.osc) == oscMax {
		in.filterReplayInvalid()
	}
	if len(in.osc) == 0 && c != 0x1b {
		in.pending = append(in.pending, c)
		return
	}
	in.osc = append(in.osc, c)
	if len(in.osc) == 1 {
		in.escapeAt = monoS()
	}
	switch theme, _ := osc11Theme(in.osc); theme {
	case osc11Incomplete:
	case osc11Dark, osc11Light:
		in.osc, in.hold = in.osc[:0], 0 // complete late reply: consume it
	default:
		in.filterReplayInvalid()
	}
}

// take moves what is ready into p.
func (in *termInput) take(p []byte) int {
	in.mu.Lock()
	defer in.mu.Unlock()
	n := copy(p, in.pending)
	in.pending = in.pending[n:]
	return n
}

// loneEscape: an unpaired Escape remains an Escape key.
func (in *termInput) loneEscape() {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.filter && len(in.osc) == 1 && monoS()-in.escapeAt >= loneEscapeS {
		if in.hold == 0 {
			in.pending = append(in.pending, in.osc[0])
		}
		in.osc, in.hold = in.osc[:0], 0
	}
}

func (in *termInput) feed(data []byte) {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, c := range data {
		if c == 0 {
			// Ctrl-D typed while the model works: the terminal, cooked then, keeps it as a NUL. GNU readline
			// did nothing on one; this editor would put it in the line.
			continue
		}
		if in.filter {
			in.filterByte(c)
		} else {
			in.pending = append(in.pending, c)
		}
	}
}

// typedAhead takes what was typed while the model worked, before the editor makes the terminal raw. The terminal
// was cooked then, and a Ctrl-D typed in it is an end-of-input mark: read here it is an empty read and gone. Left
// for the editor it would arrive as a key, which on macOS and the BSDs is Ctrl-D itself and would leave barec at
// the prompt. The few rounds bound a terminal that has hung up, where every read is empty: the editor sees that.
func (in *termInput) typedAhead() {
	buf := make([]byte, 4096)
	for range 8 {
		fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
		if ready, err := unix.Poll(fds, 0); err != nil || ready == 0 {
			return
		}
		n, err := unix.Read(0, buf)
		if err != nil {
			return
		}
		in.feed(buf[:n])
	}
}

func (in *termInput) Read(p []byte) (int, error) {
	buf := make([]byte, 256)
	for {
		if n := in.take(p); n > 0 {
			return n, nil
		}
		if gCancel.Load() && len(p) > 0 {
			gCancel.Store(false)
			p[0] = 3 // a SIGINT from outside is the key the editor knows
			return 1, nil
		}
		fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
		ready, err := unix.Poll(fds, 50) // short: gCancel and a lone Escape are looked at between
		if err != nil && err != unix.EINTR {
			return 0, io.EOF
		}
		if err != nil || ready == 0 {
			in.loneEscape()
			continue
		}
		n, err := unix.Read(0, buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return 0, io.EOF
		}
		in.feed(buf[:n])
	}
}

// Write is the editor's output. It asks the terminal where the cursor is before every prompt and waits for the
// answer; a prompt here always starts its line, so the answer is given without asking a terminal that may not know
// the question.
func (in *termInput) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(cursorQuery)) {
		in.mu.Lock()
		in.pending = append(in.pending, cursorAtHome...)
		in.mu.Unlock()
		rest := bytes.ReplaceAll(p, []byte(cursorQuery), nil)
		if _, err := os.Stdout.Write(rest); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return os.Stdout.Write(p)
}

// ---- the prompt -----------------------------------------------------------------------------------------------------

const leaveHint = "^C  (Ctrl-D or /quit leaves)"

// restoreTerminalOnExit: the editor holds the terminal raw while a prompt is up, so a signal that ends barec must put
// it back first; then barec dies of the signal as before.
func restoreTerminalOnExit() {
	saved, err := termGet(0)
	if err != nil {
		return
	}
	fatal := make(chan os.Signal, 1)
	signal.Notify(fatal, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		sig := <-fatal
		termSet(0, saved)
		signal.Reset(sig)
		syscall.Kill(os.Getpid(), sig.(syscall.Signal))
	}()
}

// wordStart is where the word the cursor is in starts: after the last blank, so the @ stays part of it.
func wordStart(line []rune, pos int) int {
	at := pos
	for at > 0 && line[at-1] != ' ' && line[at-1] != '\t' && line[at-1] != '\n' {
		at--
	}
	return at
}

// mentions completes file names, also after an @. The text typed reaches the model as typed: the model reads the
// file itself. This only helps the person write it.
type mentions struct{}

func (mentions) Do(line []rune, pos int) ([][]rune, int) {
	word := strings.TrimPrefix(string(line[wordStart(line, pos):pos]), "@")
	dir, base := ".", word
	if slash := strings.LastIndexByte(word, '/'); slash >= 0 {
		dir, base = word[:slash+1], word[slash+1:]
	}
	names, _ := listDir(dir)
	var out [][]rune
	for _, name := range names {
		if !strings.HasPrefix(name, base) || (base == "" && name[0] == '.') {
			continue
		}
		rest := name[len(base):]
		if isDir(pathJoin(dir, name)) {
			rest += "/" // after a folder's slash no space; after a file none is needed
		}
		out = append(out, []rune(rest))
	}
	return out, len([]rune(base))
}

// editorSize is the terminal's size for the editor. A terminal that does not say (a serial line, a new
// pseudo-terminal) is taken as $COLUMNS by $LINES, then 80 by 24, as GNU readline did: the editor completes nothing
// on a screen it believes has no room.
func editorSize() (width, height int) {
	if ws, err := unix.IoctlGetWinsize(1, unix.TIOCGWINSZ); err == nil {
		width, height = int(ws.Col), int(ws.Row)
	}
	fallback := func(have int, name string, otherwise int) int {
		if have > 0 {
			return have
		}
		if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
			return n
		}
		return otherwise
	}
	return fallback(width, "COLUMNS", 80), fallback(height, "LINES", 24)
}

func (r *Repl) startEditor() error {
	r.rlcfg = &readline.Config{Prompt: r.prompt, Stdin: r.in, Stdout: r.in, AutoComplete: mentions{},
		DisableAutoSaveHistory: true, InterruptPrompt: leaveHint, EOFPrompt: "\n", FuncGetSize: editorSize}
	// What Ctrl-C says depends on whether it drops something typed. The editor reads these fields at each key, in
	// the goroutine that calls ReadLine, which is also where this runs.
	r.rlcfg.Listener = func(line []rune, _ int, _ rune) ([]rune, int, bool) {
		if len(line) == 0 && r.rlcfg.Prompt == r.prompt {
			r.rlcfg.InterruptPrompt = leaveHint
		} else {
			r.rlcfg.InterruptPrompt = "^C"
		}
		return nil, 0, false
	}
	var err error
	r.rl, err = readline.NewFromConfig(r.rlcfg)
	return err
}

// readLine is a line from the person; ok false at the end of input (Ctrl-D), or at Ctrl-C when stops (stopped is set
// then). Otherwise Ctrl-C drops what is typed.
func (r *Repl) readLine(prompt string, stops bool) (line string, ok, stopped bool) {
	r.r.out.Flush()
	r.rlcfg.Prompt = prompt
	r.in.typedAhead()
	for {
		line, err := r.rl.ReadLine()
		switch {
		case errors.Is(err, readline.ErrInterrupt) && stops:
			return "", false, true
		case errors.Is(err, readline.ErrInterrupt):
			continue
		case err != nil:
			return "", false, false
		}
		if line != "" && !stops {
			r.rl.SaveToHistory(line)
		}
		return line, true, false
	}
}

// ---- terminal background query --------------------------------------------------------------------------------------

func pollInput(timeoutMs int) (ready bool, err error) {
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	n, err := unix.Poll(fds, timeoutMs)
	if err != nil {
		return false, err
	}
	return n > 0 && fds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) != 0, nil
}

// readTheme reads the terminal's answer for a fifth of a second. What is not one goes back to the input.
func (r *Repl) readTheme() {
	in := r.in
	var candidate []byte
	deadline := monoS() + 0.20
	one := make([]byte, 1)
	for {
		left := deadline - monoS()
		if gCancel.Load() || left <= 0 {
			break
		}
		ready, err := pollInput(int(left*1000) + 1)
		if err == unix.EINTR {
			continue
		}
		if err != nil || !ready {
			break
		}
		n, err := unix.Read(0, one)
		if err == unix.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			break
		}
		if len(candidate) == 0 && one[0] != 0x1b { // unrelated input: abort and replay it
			in.pending = append(in.pending, one[0])
			return
		}
		if len(candidate) == oscMax { // bounded even for a malformed endless reply
			in.replayCandidate(candidate)
			return
		}
		candidate = append(candidate, one[0])
		theme, _ := osc11Theme(candidate)
		if theme == osc11Incomplete {
			continue
		}
		if theme == osc11Dark || theme == osc11Light {
			r.r.setTheme(theme)
			candidate = nil
			break
		}
		in.replayCandidate(candidate) // malformed reply: fallback, never echo it
		return
	}
	// keep a partial reply for the input filter
	in.osc = append(in.osc[:0], candidate...)
	in.hold = len(candidate)
	in.escapeAt = monoS()
}

func sameTerminal(a, b int) bool {
	var sa, sb unix.Stat_t
	return unix.Fstat(a, &sa) == nil && unix.Fstat(b, &sb) == nil && sa.Rdev == sb.Rdev
}

// queryTheme asks the terminal for its background color, to pick the palette that reads on it. An error only when
// the terminal could not be put back.
func (r *Repl) queryTheme() error {
	if !r.r.color || !r.r.themeAuto || !r.r.wide || gCancel.Load() {
		return nil
	}
	if !isatty(0) || !isatty(1) || !sameTerminal(0, 1) {
		return nil
	}
	if ready, err := pollInput(0); err != nil || ready { // typed-ahead input wins; leave it queued
		return nil
	}
	saved, err := termGet(0)
	if err != nil {
		return nil
	}
	raw := *saved
	raw.Lflag &^= unix.ICANON | unix.ECHO
	raw.Cc[unix.VMIN] = 0
	raw.Cc[unix.VTIME] = 0
	if termSet(0, &raw) != nil {
		return nil
	}
	if r.r.out.Flush() == nil {
		if _, err := os.Stdout.WriteString("\x1b]11;?\x1b\\"); err == nil {
			r.in.filter = true // also consume replies which arrive after the deadline
			r.readTheme()
		}
	}
	return termSet(0, saved)
}

// ---- sessions -------------------------------------------------------------------------------------------------------

func (r *Repl) closeSession() {
	if r.a != nil {
		r.a.close()
	}
	r.a, r.dir = nil, ""
}

// openSession switches to dir only once it is open: a session that cannot be opened leaves the current one as it was.
// 0, or the exit status the failure would have at startup, after saying why.
func (r *Repl) openSession(dir string, overrides *Obj) int {
	a := newAgent(dir)
	a.logToStderr = false
	if err := a.open(); err != nil {
		r.say("%s", err)
		return codeOf(err)
	}
	r.closeSession()
	r.dir, r.a = dir, a
	for _, field := range overrides.members() {
		a.cfg.set(field.key, jdup(field.val))
	}
	a.observer = r.r.event
	// what the person sees follows the session's config; /thinking changes it for this run
	r.r.showThinking = jgetTruthy(a.cfg, "show_thinking")
	return 0
}

// openExisting: another session keeps the API it started with, as a resumed one does at startup.
func (r *Repl) openExisting(dir string) int {
	own := asObj(jdup(r.overrides))
	dropFixedOverrides(own)
	return r.openSession(dir, own)
}

// followWorkdir: a session of another folder: the commands the person runs, @ files, skills and trust follow the
// model there. The process folder moves too, as the @path completion is relative to it.
func (r *Repl) followWorkdir() {
	work := jstr(r.a.cfg, "workdir")
	if work == "" {
		return
	}
	there, errThere := realPathOf(work)
	now, errNow := realPathOf(r.cwd)
	if errThere == nil && errNow == nil && there == now {
		return
	}
	if errThere == nil && os.Chdir(there) == nil {
		r.cwd = there
		r.say("This session works in %s: commands and @ files are from there now.", there)
	} else {
		r.say("This session worked in %s, which is gone: commands and @ files stay in %s.", work, r.cwd)
	}
}

func (r *Repl) trusted() bool {
	flag, isBool := r.a.cfg.get("project_instructions").(bool)
	return flag || !isBool
}

func (r *Repl) banner(resumed bool) {
	r.say("barec %s · %s · %s", barecVersion, jstr(r.a.cfg, "model"), r.cwd)
	if resumed {
		title := firstUserText(r.dir)
		colon := ""
		if title != "" {
			colon = ": "
		}
		r.dim("resumed %s (%d items)%s%s", pathBase(r.dir), len(r.a.items), colon, title)
	} else {
		r.dim("/help lists the commands; Ctrl-C stops the model, Ctrl-D leaves")
	}
	if small := windowWarning(r.a.cfg); small != "" {
		r.dim("%s", small)
	}
}

// ---- a turn ---------------------------------------------------------------------------------------------------------

func (r *Repl) send(text string) {
	// Keep typed-ahead lines canonical and buffered, but stop their kernel echo from colliding with the renderer.
	saved, err := termGet(0)
	if err != nil {
		r.say("Could not read terminal settings: %s", strerror(err))
		return
	}
	noecho := *saved
	noecho.Lflag &^= unix.ECHO
	if err := termSet(0, &noecho); err != nil {
		r.say("Could not disable terminal echo: %s", strerror(err))
		return
	}
	r.r.said = false
	r.r.shown() // the line the person typed
	r.r.block = blockUser
	gCancel.Store(false)
	r.r.showBusy("working…")
	out := r.a.submit(text)
	gCancel.Store(false)
	r.r.closeLine()
	quiet := out.status == "done" && (r.r.said || out.summary == "")
	if !quiet || r.showStats {
		r.r.pad()
	}
	if out.status == "interrupted" {
		r.say("Interrupted · tell the model what to do instead")
	} else {
		if out.status != "done" {
			r.say("%s: %s", out.status, out.summary)
		} else if !quiet {
			r.say("%s", out.summary) // a reply not streamed
		}
		if r.showStats {
			r.dim("%s", statusText(r.a))
		}
	}
	echoErr := termSet(0, saved)
	r.r.block = blockNone
	if echoErr != nil {
		r.say("Could not restore terminal echo: %s", strerror(echoErr))
	}
}

// ---- commands -------------------------------------------------------------------------------------------------------

func cmdStatus(r *Repl, _ string) {
	c := r.a.cfg
	untrusted := ""
	if !r.trusted() {
		untrusted = " (not trusted: its AGENTS.md and skills are left out)"
	}
	r.say("session  %s", r.dir)
	r.say("folder   %s%s", r.cwd, untrusted)
	r.say("server   %s", jstr(c, "api_base"))
	if env := jstr(c, "api_key_env"); env != "" {
		set := "not set"
		if key, _ := configAPIKey(c); key != "" {
			set = "set"
		}
		r.say("key      $%s (%s)", env, set)
	} else {
		r.say("key      none")
	}
	r.say("now      %s", statusText(r.a))
}

// runOnFile runs `program path` with the terminal handed over until it ends; false when it did not run or failed.
func runOnFile(program, path string) bool {
	cmd := exec.Command("/bin/sh", "-c", program+" "+shellQuote(path))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	gCancel.Store(false)
	return err == nil
}

func cmdEdit(r *Repl, _ string) {
	editor := editorCommand("vi")
	// the file is written first when the session has none yet
	path := pathJoin(r.dir, "transcript.json")
	switch {
	case !pathExists(path) && (r.a.saveTranscript(true) != nil || r.a.saveMeta() != nil):
		r.say("/edit: %s", r.a.ioError)
	case !runOnFile(editor, path):
		r.say("/edit failed: `%s` did not run", editor)
	default:
		r.dim("an edited transcript is loaded with your next message")
	}
}

// hereToOpen: another machine's session is carried on in a copy of this machine's: its folder is that machine's
// alone. What to open, or "" after saying why there is nothing.
func (r *Repl) hereToOpen(pick string) string {
	if !sessionForeign(pick) {
		return pick
	}
	copied, err := sessionAdopt(pick)
	if err != nil {
		r.say("/resume failed: %s", err)
		return ""
	}
	r.dim("%s is another machine's: going on in this machine's copy, %s", pathBase(pick), pathBase(copied))
	return copied
}

func (r *Repl) listToResume(rows []*SessionInfo) {
	for i, row := range rows {
		if i >= 20 {
			break
		}
		title, host, this := row.title, "", ""
		if title == "" {
			title = "(untitled)"
		}
		if row.host != "" { // a folder synced from anywhere
			host = "  (" + stripControls(row.host) + ")"
		}
		if row.path == r.dir {
			this = "  (this one)"
		}
		r.say("%3d  %s  %s%s%s", i+1, clock(row.asked), utf8Clip(title, 60), host, this)
	}
	r.dim("/resume N switches to one")
}

func cmdResume(r *Repl, arg string) {
	rows := sessionList(r.cwd, false, true)
	pick := ""
	switch {
	case arg != "":
		if k, err := strconv.Atoi(arg); err == nil && k >= 1 && k <= len(rows) {
			pick = rows[k-1].path
		} else {
			pick = sessionFind(arg)
		}
		if pick == "" {
			r.say("No single session matches %s.", arg)
		}
	case len(rows) == 0:
		r.say("No earlier session in this directory.")
	default:
		r.listToResume(rows)
	}
	if pick == "" {
		return
	}
	if pick = r.hereToOpen(pick); pick == "" {
		return
	}
	if pick == r.dir {
		r.say("That is this session.")
		return
	}
	if r.openExisting(pick) != 0 {
		return
	}
	r.followWorkdir()
	r.banner(true)
}

func cmdQuit(r *Repl, _ string) {
	r.quit = true
}

func cmdNew(r *Repl, _ string) {
	d, err := sessionCreate(r.cwd, true, r.overrides, true)
	if err != nil {
		r.say("/new failed: %s", err)
	} else if r.openSession(d, nil) == 0 {
		r.banner(false)
	}
}

func cmdFork(r *Repl, _ string) {
	// this process holds the session's lock: the copy is made under it, not by taking it again
	copied, err := sessionFork(r.dir, true)
	if err != nil {
		r.say("/fork failed: %s", err)
		return
	}
	before := pathBase(r.dir)
	if r.openExisting(copied) == 0 {
		r.followWorkdir()
		r.say("Forked %s into %s.", before, pathBase(r.dir))
	}
}

func cmdRename(r *Repl, arg string) {
	switch {
	case arg == "":
		r.say("/rename needs the title: /rename fix the login test")
	case r.a.setTitle(arg) == nil:
		r.say("Renamed to %s", arg)
	default:
		r.say("/rename: %s", r.a.ioError)
	}
}

// onOff switches flag as arg says; false, after saying what name takes, when arg is none of on, off or nothing.
func (r *Repl) onOff(name, arg string, flag *bool) bool {
	switch arg {
	case "":
		*flag = !*flag
	case "on", "off":
		*flag = arg == "on"
	default:
		r.say("%s takes on, off or nothing (to switch)", name)
		return false
	}
	return true
}

func either(flag bool, yes, no string) string {
	if flag {
		return yes
	}
	return no
}

// cmdThinking: what the person sees of the turns to come; the model's side does not change.
func cmdThinking(r *Repl, arg string) {
	if r.onOff("/thinking", arg, &r.r.showThinking) {
		r.say("Thinking is %s.", either(r.r.showThinking, "shown", "hidden"))
	}
}

func cmdStats(r *Repl, arg string) {
	if r.onOff("/stats", arg, &r.showStats) {
		r.say("The model, context and tokens are %s after each turn.", either(r.showStats, "shown", "not shown"))
	}
}

func cmdMarkdown(r *Repl, arg string) {
	if r.onOff("/markdown", arg, &r.r.markdown) {
		r.say("Replies are shown %s.", either(r.r.markdown, "formatted from their Markdown", "as the model wrote them"))
	}
}

func cmdTools(r *Repl, arg string) {
	names := []string{"brief", "tail", "full"}
	what := []string{"only the command", "the command and the end of its output",
		"the command and its output (a long one cut in the middle)"}
	pick := -1
	for i, name := range names {
		if arg == name {
			pick = i
		}
	}
	if arg != "" && pick < 0 {
		r.say("/tools takes brief, tail or full")
		return
	}
	if pick >= 0 {
		r.r.tools = pick
	}
	r.say("Commands: %s shows %s.", names[r.r.tools], what[r.r.tools])
	if pick < 0 {
		r.dim("/tools brief|tail|full changes it; the whole output is always in the session's outputs")
	}
}

// replCommand is one row of THE table of the session's own commands: dispatch and /help come from it.
type replCommand struct {
	name, help string
	run        func(r *Repl, arg string)
}

var replTable []replCommand

func init() {
	replTable = []replCommand{
		{"/fork", "copy this conversation into a new session and go on there", cmdFork},
		{"/edit", "edit the model's transcript in $EDITOR; the edit is used from your next message", cmdEdit},
		{"/new", "start a new session in this directory", cmdNew},
		{"/resume", "switch to an earlier session of this directory (/resume N, or an ID)", cmdResume},
		{"/rename", "give this session a title", cmdRename},
		{"/status", "model, server, context and tokens of this session", cmdStatus},
		{"/thinking", "show or hide the model's thinking (/thinking on|off)", cmdThinking},
		{"/tools", "how much of each command's output to show: brief, tail or full", cmdTools},
		{"/markdown", "show replies formatted from their Markdown or as written (/markdown on|off)", cmdMarkdown},
		{"/stats", "show or hide the model, context and tokens after each turn (/stats on|off)", cmdStats},
		{"/help", "commands and keys", cmdHelp},
		{"/quit", "leave (Ctrl-D also works)", cmdQuit},
	}
}

func cmdHelp(r *Repl, _ string) {
	for _, c := range replTable {
		r.say("  %-9s %s", c.name, c.help)
	}
	r.say("  Ctrl-C stops the model; a line typed while it works is read when it is done; Ctrl-D leaves")
}

// command returns false when the line was not one of the session's own commands.
func (r *Repl) command(line string) bool {
	name, arg := line, ""
	if head := strings.IndexAny(line, " \t"); head >= 0 {
		name, arg = line[:head], strStrip(line[head:])
	}
	for _, c := range replTable {
		if c.name == name {
			c.run(r, arg)
			return true
		}
	}
	return false
}

func (r *Repl) handle(raw string) {
	text := strStrip(raw)
	// a line that begins with a space is a message whatever it starts with
	literal := strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")
	switch {
	case text == "":
	case !literal && text[0] == '!':
		// the shortcut is gone; sending the line would hand the model a command the person meant to run
		r.say("No ! shortcut: run commands in your own shell (start the line with a space to send it as a message).")
	case !literal && text[0] == '/' && r.command(text):
	case !literal && text[0] == '/' && !strings.Contains(text[1:], "/"):
		name, _, _ := strings.Cut(text, " ")
		r.say("No command %s (/help lists them; start the line with a space to send it as a message).", name)
	default:
		r.send(text)
	}
}

// askTrust: the first time in a folder: whether the person trusts what is in it. 1 yes, 0 no, -1 backed out, -2
// Ctrl-C.
func (r *Repl) askTrust(cwd string) int {
	key, _ := projectRoot(cwd)
	fmt.Printf("Do you trust the files in this folder?\n  %s\n"+
		"Either way, commands run with your permissions: barec has no sandbox. Use a container for code you do "+
		"not trust.\n"+
		"  y  yes, I trust this folder: its AGENTS.md and project skills are loaded\n"+
		"  n  no: its AGENTS.md and project skills are left out\n", key)
	line, _, stopped := r.readLine("[y/n] ", true)
	if stopped {
		return -2
	}
	answer := -1
	if strings.HasPrefix(line, "y") || strings.HasPrefix(line, "Y") {
		answer = 1
	} else if strings.HasPrefix(line, "n") || strings.HasPrefix(line, "N") {
		answer = 0
	}
	if answer >= 0 {
		if err := setTrust(cwd, answer == 1); err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
		}
	}
	return answer
}

// sessionToGoOn is the earlier session to open ("" for a new one), a copy of it when it is to be forked or is
// another machine's; or the exit status after saying why there is none.
func sessionToGoOn(cwd string, cont bool, resume string, fork bool) (string, int) {
	d, ok := sessionPick(cwd, true, cont, resume, "")
	if !ok {
		return "", exitUsage
	}
	if d == "" || !(fork || sessionForeign(d)) {
		return d, -1
	}
	// go on in a copy; the session picked stays as it was
	if fork {
		copied, err := sessionFork(d, false)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Could not fork session %s: %s.\n", pathBase(d), err)
			return "", codeOf(err)
		}
		fmt.Fprintf(os.Stderr, "Forked %s into %s.\n", pathBase(d), pathBase(copied))
		return copied, -1
	}
	copied, err := sessionAdopt(d)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not copy session %s: %s.\n", pathBase(d), err)
		return "", codeOf(err)
	}
	fmt.Fprintf(os.Stderr, "%s is another machine's: going on in this machine's copy, %s.\n", pathBase(d),
		pathBase(copied))
	return copied, -1
}

func runInteractive(cwd, first string, overrides *Obj, cont bool, resume string, fork bool,
	display *DisplayConfig) int {
	if !isatty(0) {
		fmt.Fprint(os.Stderr, "The interactive session needs a terminal; use `barec -p \"<task>\"` for scripts.\n")
		return exitUsage
	}
	d, stop := sessionToGoOn(cwd, cont, resume, fork)
	if stop >= 0 {
		return stop
	}
	resumed := d != ""
	restoreTerminalOnExit()
	r := &Repl{cwd: cwd, overrides: overrides, in: &termInput{}, r: newRenderer(os.Stdout, display)}
	r.r.live, r.r.animate, r.r.interactive = true, true, true
	if r.queryTheme() != nil {
		fmt.Fprint(os.Stderr, "barec: could not restore the terminal after the background query\n")
		return exitError
	}
	r.prompt = r.r.userMarkText()
	if err := r.startEditor(); err != nil {
		fmt.Fprintf(os.Stderr, "barec: %s\n", err)
		return exitError
	}
	defer r.rl.Close()
	if !resumed {
		trust := 1
		if trustLevel(cwd) < 0 {
			trust = r.askTrust(cwd)
		}
		if trust == -2 {
			return exitInterrupted
		} else if trust < 0 {
			return 0
		}
		created, err := sessionCreate(cwd, true, overrides, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "barec: %s\n", err)
			return exitError
		}
		d = created
	} else {
		for _, flag := range dropFixedOverrides(overrides) {
			fmt.Fprintf(os.Stderr, "Ignored for a resumed session: %s.\n", flag)
		}
	}
	var own *Obj
	if resumed {
		own = overrides
	}
	if rc := r.openSession(d, own); rc != 0 {
		return rc
	}
	defer r.closeSession()
	defer r.r.stop()
	if resumed {
		r.followWorkdir()
	}
	r.banner(resumed)
	if first != "" {
		r.r.out.WriteString(r.prompt) // apart from the text: say would drop its color
		r.say("%s", first)
		r.handle(first)
	}
	for !r.quit {
		r.r.pad()
		line, ok, _ := r.readLine(r.prompt, false)
		if !ok {
			break
		}
		r.handle(line)
	}
	return 0
}
