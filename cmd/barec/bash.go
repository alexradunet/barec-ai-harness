// The one tool: a bash command in its own process group, its output in a file, killed when its time is up.
package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	maxOutputBytes     = 64 << 20 // a command writing more than this is killed
	defaultOutputChars = 40000
)

// toolSpecs is the tools list of a Chat Completions request: the one bash function.
func toolSpecs(user string) []any {
	about := fmt.Sprintf(
		"Run a bash command (bash -lc) as %s in the workdir from config.json. Returns combined stdout+stderr and the "+
			"exit code; the process group is killed after timeout_s seconds (default from config.json). For a job that "+
			"should keep running, start it detached and log to a file: nohup CMD > LOG 2>&1 &  then read LOG later.",
		user)
	describe := "Required: a clear, concise description of what this command does, in active voice and in the " +
		"person's language. Never use words like 'complex' or 'risk'; just describe what it does. " +
		"Use plain words, not internal reasoning. Do not echo the command's text, flags or file paths: " +
		"the person often reads this description without seeing the command. " +
		"For simple commands (git, npm, standard CLI tools), keep it brief (about 5–10 English words, " +
		"or similarly concise in the person's language): " +
		"ls → 'List files in current directory'; git status → 'Show working tree status'; " +
		"npm install → 'Install package dependencies'. " +
		"For commands harder to parse at a glance (pipes, obscure flags, etc.), add enough context to " +
		"clarify what they do: find . -name '*.tmp' -delete → 'Find and delete temporary files recursively'; " +
		"git reset --hard origin/main → 'Discard all local changes and match remote main'; " +
		"curl -s url | jq '.data[]' → 'Fetch JSON from URL and extract data array elements'."
	props := newObj().
		set("command", newObj().set("type", "string")).
		set("timeout_s", newObj().set("type", "integer").set("description", "seconds before the command is killed")).
		set("description", newObj().set("type", "string").set("description", describe))
	params := newObj().set("type", "object").set("properties", props).
		set("required", []any{"command", "description"}).set("additionalProperties", false)
	fn := newObj().set("name", "bash").set("description", about).set("parameters", params)
	return []any{newObj().set("type", "function").set("function", fn)}
}

// commandEnv is the environment commands get: barec's own, without the variable that holds the API key, so a command
// the model runs cannot read the key and print it into the transcript, and with BAREC_VAULT, by which the memory
// skill finds the folder before it holds anything. It is only told: barec takes the vault from config.json.
func commandEnv(cfg *Obj) []string {
	key := jstr(cfg, "api_key_env")
	var out []string
	for _, e := range os.Environ() {
		if (key == "" || !strings.HasPrefix(e, key+"=")) && !strings.HasPrefix(e, "BAREC_VAULT=") {
			out = append(out, e)
		}
	}
	return append(out, "BAREC_VAULT="+vaultDir())
}

// ---- running --------------------------------------------------------------------------------------------------------

// readOutput is what the command wrote; of a very long output, its start and its end.
func readOutput(outfile string) string {
	const part = 2000000
	size := fileSize(outfile)
	f, err := os.Open(outfile)
	if err != nil {
		return ""
	}
	defer f.Close()
	if size <= 2*part {
		raw, _ := io.ReadAll(f)
		return utf8Clean(raw)
	}
	raw := make([]byte, part)
	n, _ := io.ReadFull(f, raw)
	raw = append(raw[:n], fmt.Sprintf("\n…[%d bytes omitted here; full output: %s]…\n", size-2*part, outfile)...)
	f.Seek(size-part, io.SeekStart)
	tail, _ := io.ReadAll(f)
	return utf8Clean(append(raw, tail...))
}

// toolOutputPath is where call k of this turn writes its output.
func toolOutputPath(a *Agent, k int) string {
	return fmt.Sprintf("%s/t%03d_c%d.txt", a.outDir, a.metaInt("turn"), k)
}

// strtodAll is text as C's strtod reads it when all of it is a number, else NaN. ParseFloat differs in two ways that
// would change which timeouts are let through: it wants an exponent on a hexadecimal number, and it lets "_"
// separate that number's digits.
func strtodAll(text string) float64 {
	unsigned := strings.ToLower(strings.TrimLeft(text, "+-"))
	if strings.HasPrefix(unsigned, "0x") && !strings.Contains(unsigned, "p") {
		text += "p0"
	}
	parsed, err := strconv.ParseFloat(text, 64)
	if err != nil || strings.Contains(text, "_") {
		return math.NaN()
	}
	return parsed
}

// bashTimeout is the one check of a command's timeout: the model's timeout_s, else bash_timeout_s from config.json.
// why says, when not "", why the command was not run.
func bashTimeout(cfg *Obj, args any) (seconds int64, why string) {
	given := jobj(args, "timeout_s")
	if given == nil || isNull(given) {
		given = nil
		if jgetTruthy(cfg, "bash_timeout_s") {
			given = cfg.get("bash_timeout_s")
		}
	}
	value := 120.0
	switch v := given.(type) {
	case nil:
	case float64:
		value = v
	case string:
		value = strtodAll(strStrip(v))
	default:
		value = math.NaN()
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, "bash: timeout_s must be a number of seconds; nothing was run"
	}
	whole := math.Trunc(value) + 0.0
	if whole < 1 || whole > 86400 {
		return 0, fmt.Sprintf("bash: timeout_s must be between 1 and 86400 seconds, got %.0f; the command was not run",
			whole)
	}
	return int64(whole), ""
}

// enterable says why cwd cannot be the folder a command runs in, or nil.
func enterable(cwd string) error {
	st, err := os.Stat(cwd)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return syscall.ENOTDIR
	}
	return syscall.Access(cwd, 1) // X_OK
}

// bashRun is how a started command ended.
type bashRun struct {
	state                    *os.ProcessState
	killed, flooded, stopped bool
	lost                     error // a wait that failed
}

// waitBash waits for the command, killing its whole group when the person stops the turn, its time is up, or it has
// written more than a disk should take (`yes` must not fill it).
func waitBash(cmd *exec.Cmd, outfile string, timeout int64) bashRun {
	var run bashRun
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline, nap := monoS()+float64(timeout), 0.002
	for {
		select {
		case err := <-done:
			if _, exited := err.(*exec.ExitError); err != nil && !exited {
				run.lost = err
			}
			run.state = cmd.ProcessState
			return run
		default:
		}
		switch {
		case gCancel.Load():
			run.stopped = true
		case monoS() >= deadline:
			run.killed = true
		case fileSize(outfile) > maxOutputBytes:
			run.flooded = true
		}
		if run.stopped || run.killed || run.flooded {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			run.state = cmd.ProcessState
			return run
		}
		sleepS(nap)
		if nap < 0.05 {
			nap *= 1.5
		}
	}
}

// toolBash runs the command and returns what the model is shown; cancelled when the person stopped it: the turn
// ends, and the output is not shown to the model.
func toolBash(a *Agent, args any, timeout int64, k int) (result string, cancelled bool) {
	command := jstr(args, "command")
	cwd := "."
	if dir := jstr(a.cfg, "workdir"); dir != "" {
		cwd = dir
	}
	mkdirP(cwd, 0o777)
	mkdirP(a.outDir, 0o777)
	outfile := toolOutputPath(a, k)
	env := commandEnv(a.cfg)
	t1 := nowS()
	shell := which("bash")
	if shell == "" {
		shell = which("sh")
	}
	if shell == "" {
		shell = "bash"
	}
	out, err := os.OpenFile(outfile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return fmt.Sprintf("bash: the tool call failed (%s: %s)", strerror(err), outfile), false
	}
	fmt.Fprintf(out, "$ %s\n", command)
	rc := 0
	var run bashRun
	// The shell never ran; say why in its place, as the shell would have, and report its usual status.
	if err := enterable(cwd); err != nil {
		fmt.Fprintf(out, "bash: cannot enter %s: %s\n", cwd, strerror(err))
		rc = 126
		out.Close()
	} else {
		cmd := &exec.Cmd{Path: shell, Args: []string{"bash", "-lc", command}, Dir: cwd, Env: env, Stdout: out,
			Stderr: out}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // its own group: all of it can be killed, and Ctrl-C is ours
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(out, "%s: %s\n", shell, strerror(err))
			rc = 127
			out.Close()
		} else {
			out.Close()
			run = waitBash(cmd, outfile, timeout)
			if ws, ok := run.state.Sys().(syscall.WaitStatus); run.lost != nil || !ok {
				rc = -1
			} else if ws.Exited() {
				rc = ws.ExitStatus()
			} else if ws.Signaled() {
				rc = -int(ws.Signal())
			} else {
				rc = -1
			}
		}
	}
	if run.stopped || gCancel.Load() {
		return "", true
	}
	dur := nowS() - t1
	text := readOutput(outfile)
	shownFrom := strings.TrimPrefix(text, fmt.Sprintf("$ %s\n", command))
	a.metaAdd("bash_calls", 1)
	limit := jnum(a.cfg, "tool_output_max_chars", 0)
	if !(limit >= 1 && limit <= 1e9) { // also NaN
		limit = defaultOutputChars
	}
	shown := truncateMiddle(shownFrom, int(limit), outfile)
	var tail string
	switch {
	case run.killed:
		tail = fmt.Sprintf("[killed after %ds timeout]", timeout)
	case run.flooded:
		tail = fmt.Sprintf("[killed after writing more than %d MiB of output, %.1fs]", maxOutputBytes>>20, dur)
	case run.lost != nil:
		tail = fmt.Sprintf("[exit status unknown (%s), %.1fs]", strerror(run.lost), dur)
	default:
		tail = fmt.Sprintf("[exit %d, %.1fs]", rc, dur)
	}
	if strStrip(shown) != "" {
		return strings.TrimRight(shown, "\n") + "\n" + tail, false
	}
	return tail, false
}
