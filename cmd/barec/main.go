// Command line entry point.
package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// installSigint: Ctrl-C stops the turn at the next place that looks.
func installSigint() {
	interrupts := make(chan os.Signal, 4)
	signal.Notify(interrupts, syscall.SIGINT)
	go func() {
		for range interrupts {
			gCancel.Store(true)
		}
	}()
}

// ---- headless -------------------------------------------------------------------------------------------------------

const (
	untrustedHeadless = "This folder is not trusted, so its AGENTS.md and project skills are left out. To load them, " +
		"run `barec` here once and trust the folder."
	jsonSchema = 3 // of the events `-p --json` prints; raised when one changes its meaning or loses a field
)

// jsonOut is `--json`: one line per event the agent reports, the same events the terminal renderer draws. Streamed
// pieces are left out: the whole reply follows as an "assistant" event.
type jsonOut struct {
	out    io.Writer
	failed error // a line could not be written: the run must not end as a success
}

func (j *jsonOut) event(kind string, data *Obj) {
	if kind == "text" || kind == "reasoning" || kind == "stream_end" {
		return
	}
	line := newObj().set("kind", kind)
	for _, field := range data.members() {
		line.set(field.key, jdup(field.val))
	}
	if _, err := fmt.Fprintf(j.out, "%s\n", jsonDump(line, 0)); err != nil {
		j.failed = err
	}
}

// runHeadless runs one message in a session without the interface: the task of a new session, or the next message of
// an earlier one (overrides: the settings given for this run).
func runHeadless(dir string, asJSON, resumed bool, text string, overrides *Obj, display *DisplayConfig) (int, string) {
	a := newAgent(dir)
	a.logToStderr = false
	if err := a.open(); err != nil { // nothing ran, so there is no result to report
		fmt.Fprintf(os.Stderr, "barec: %s\n", err)
		return codeOf(err), ""
	}
	defer a.close()
	for _, field := range overrides.members() {
		a.cfg.set(field.key, jdup(field.val))
	}
	renderer := newRenderer(os.Stderr, display)
	renderer.showThinking = jgetTruthy(a.cfg, "show_thinking")
	events := &jsonOut{out: os.Stdout}
	// `--json` prints the events on stdout, and nothing is drawn on stderr
	a.observer = renderer.event
	if asJSON {
		a.observer = events.event
	}
	a.observe("session", newObj().set("schema", float64(jsonSchema)).set("id", pathBase(dir)).set("path", dir).
		set("version", barecVersion).set("resumed", resumed))
	out := a.submit(text)
	renderer.closeLine()
	// `result` ends every run that started, an interrupted one too
	usage := newObj()
	for _, key := range []string{"model_calls", "tool_calls", "input_tokens", "cached_tokens", "output_tokens"} {
		usage.set(key, jdup(a.meta.get(key)))
	}
	a.observe("result", newObj().set("status", out.status).set("summary", out.summary).set("session", dir).
		set("model", jdup(a.cfg.get("model"))).set("usage", usage))
	rc := out.exit
	if events.failed != nil {
		fmt.Fprintf(os.Stderr, "barec: the JSON events could not be written to standard output: %s\n",
			strerror(events.failed))
		if rc == exitDone {
			rc = exitError
		}
	}
	if asJSON {
		return rc, ""
	}
	renderer.dim(fmt.Sprintf("%s · %s · session %s", statusText(a), out.status, dir))
	return rc, out.summary
}

// headlessSession is the earlier session a headless run goes on in ("" for a new one), or the exit status after
// saying why there is none.
func headlessSession(cwd string, cont bool, resume string, fork bool) (string, int) {
	d, ok := sessionPick(cwd, false, cont, resume, " (see `barec sessions --all`)")
	if !ok {
		return "", exitUsage
	}
	if d != "" && (fork || sessionForeign(d)) { // another machine's session goes on in a copy of this one's
		var copied string
		var err error
		verb := "copy"
		if fork {
			verb = "fork"
			copied, err = sessionFork(d, false)
		} else {
			copied, err = sessionAdopt(d)
		}
		if err != nil { // going on would quietly start a new session instead of the copy asked for
			fmt.Fprintf(os.Stderr, "Could not %s session %s: %s.\n", verb, pathBase(d), err)
			return "", codeOf(err)
		}
		d = copied
	}
	return d, -1
}

// runPrint is headless: one task, activity on stderr, the model's final reply on stdout. With cont or resume the task
// is the next message of an earlier session; `-` reads the task from standard input.
func runPrint(given, cwd string, overrides *Obj, asJSON, cont bool, resume string, fork bool,
	display *DisplayConfig) int {
	task := strStrip(given)
	if task == "-" {
		whole, _ := io.ReadAll(os.Stdin)
		task = strStrip(string(whole))
	}
	if task == "" {
		fmt.Fprint(os.Stderr, "No task: give it after -p, or use `-p -` and write it to standard input.\n")
		return exitUsage
	}
	d, stop := headlessSession(cwd, cont, resume, fork)
	if stop >= 0 {
		return stop
	}
	rc, summary := 0, ""
	if d != "" {
		if flags := dropFixedOverrides(overrides); len(flags) > 0 {
			joined := flags[0]
			for _, flag := range flags[1:] {
				joined += ", " + flag
			}
			fmt.Fprintf(os.Stderr, "Ignored for a resumed session: %s.\n", joined)
		}
		rc, summary = runHeadless(d, asJSON, true, task, overrides, display)
	} else {
		// Nobody is asked here, so without this line the project's instructions would just quietly be missing.
		if trustLevel(cwd) != 1 && projectFilesPresent(cwd) {
			fmt.Fprintf(os.Stderr, "%s\n", untrustedHeadless)
		}
		created, err := sessionCreate(cwd, false, overrides, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "barec: %s\n", err)
			return exitError
		}
		// a task ends its line, as it was always sent
		rc, summary = runHeadless(created, asJSON, false, task+"\n", nil, display)
	}
	// the answer is what stdout is for: `x=$(barec -p ...)` must not take an error for one. A pipe or a file gets the
	// model's bytes as they are; an error, or an answer shown on a terminal, is read by a person, so what the model
	// or a server put in it does not drive the terminal
	if summary != "" {
		to := os.Stdout
		if rc != 0 {
			to = os.Stderr
		}
		if rc != 0 || isatty(1) {
			summary = stripControls(summary)
		}
		if _, err := fmt.Fprintf(to, "%s\n", summary); err != nil && rc == 0 {
			fmt.Fprintf(os.Stderr, "barec: the answer could not be written to standard output: %s\n", strerror(err))
			rc = exitError
		}
	}
	return rc
}

// ---- command line ---------------------------------------------------------------------------------------------------

const usageText = "usage: barec [-p TASK] [--json] [-c] [--resume SESSION] [--fork] [--model MODEL] " +
	"[--api-base URL]\n" +
	"                [--api-key-env NAME] [--effort LEVEL] [MESSAGE | COMMAND ...]\n" +
	"\n" +
	"An agent harness that leaves the decisions to the model. Run without a command for an interactive session in\n" +
	"the current directory.\n" +
	"\n" +
	"  -p, --print TASK     run TASK without the interactive UI; activity goes to stderr, the final summary to\n" +
	"                       stdout. `-p -` reads TASK from standard input\n" +
	"  --json               with -p: print one JSON event per line on stdout\n" +
	"  -c, --continue       continue the most recent session in this directory (with -p: TASK is its next message)\n" +
	"  --resume SESSION     resume a session by ID (prefix)\n" +
	"  --fork               with --resume or -c: go on in a copy of the session, leaving it as it was\n" +
	"  --model MODEL        model for this session\n" +
	"  --api-base URL       address of the OpenAI-compatible server, with its /v1\n" +
	"  --api-key-env NAME   environment variable that holds the API key, when the server wants one\n" +
	"  --effort LEVEL       reasoning effort of each request (none, low, medium, high, ...; unset: none sent)\n" +
	"  --version            print the version\n"

func usageError(message, arg string) int {
	if arg != "" {
		message += " " + arg
	}
	fmt.Fprintf(os.Stderr, "barec: %s\n%s", message, usageText)
	commandUsage(os.Stderr)
	return exitUsage
}

// options is the command line before the first message or command.
type options struct {
	task, resume       string
	hasTask            bool
	asJSON, cont, fork bool
	overrides          *Obj
	rest               []string // from the first word that is not a flag
}

// parseArgs reads the flags; done is the exit status when there is nothing more to do, else -1.
func parseArgs(args []string) (o options, done int) {
	o.overrides = newObj()
	i := 0
	for ; i < len(args); i++ {
		arg := args[i]
		taken := takeFlag(o.overrides, args, &i)
		switch {
		case taken < 0:
			return o, usageError("expected one argument after", arg)
		case taken > 0:
		case arg == "--version":
			fmt.Println("barec " + barecVersion)
			return o, 0
		case arg == "-h" || arg == "--help":
			fmt.Print(usageText)
			commandUsage(os.Stdout)
			return o, 0
		case arg == "-p" || arg == "--print":
			if i++; i >= len(args) {
				return o, usageError("argument -p/--print: expected one argument", "")
			}
			o.task, o.hasTask = args[i], true
		case arg == "--json":
			o.asJSON = true
		case arg == "-c" || arg == "--continue":
			o.cont = true
		case arg == "--fork":
			o.fork = true
		case arg == "--resume":
			if i++; i >= len(args) || args[i] == "" || args[i][0] == '-' {
				return o, usageError("argument --resume: expected a session ID (-c continues the latest)", "")
			}
			o.resume = args[i]
		case arg == "--":
			o.rest = args[i+1:]
			return o, -1
		case len(arg) > 1 && arg[0] == '-':
			return o, usageError("unrecognized arguments:", arg)
		default:
			o.rest = args[i:]
			return o, -1
		}
	}
	return o, -1
}

func runMain(args []string) int {
	// A write to a closed pipe is an error to report, not a signal to die of. Caught and dropped, not ignored: a
	// command would inherit an ignored signal, and `yes | head` would no longer end as it does in a shell.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	o, done := parseArgs(args)
	if done >= 0 {
		return done
	}
	// a flag without the mode it modifies would otherwise be ignored without a word
	if o.asJSON && !o.hasTask {
		return usageError("--json needs -p", "")
	}
	if o.fork && !o.cont && o.resume == "" {
		return usageError("--fork needs -c or --resume", "")
	}
	user, err := readSettings()
	if err == nil {
		err = vaultCheck(user)
	}
	if err != nil { // going on would mean the defaults, and writing over the file
		fmt.Fprintf(os.Stderr, "%s\n", err)
		return exitError
	}
	display, err := displayConfigLoad(user)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		return exitError
	}
	if len(o.rest) > 0 && isCommand(o.rest[0]) {
		return runCommand(o.rest, o.overrides)
	}
	first := ""
	if len(o.rest) > 0 {
		first = o.rest[0]
	}
	cwd := here()
	installSigint()
	switch {
	case len(o.rest) > 1:
		return usageError("unrecognized arguments:", o.rest[1])
	case len(o.rest) > 0 && o.hasTask:
		return usageError("give the task once: after -p, or as a first message without -p", "")
	case o.hasTask:
		return runPrint(o.task, cwd, o.overrides, o.asJSON, o.cont, o.resume, o.fork, &display)
	}
	return runInteractive(cwd, first, o.overrides, o.cont, o.resume, o.fork, &display)
}

func main() {
	keepDescriptorsHere()
	os.Exit(runMain(os.Args[1:]))
}
