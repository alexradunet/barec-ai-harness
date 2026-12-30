// The headless loop, second part: errors and exit statuses, the key, Ctrl-C, the reasoning effort, the output limit
// and the suggestion to fold.
package main

import (
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// hlbOne is `barec --api-base <srv> -p TASK [ARG...]` in the test's folder.
func hlbOne(t *T, f *fakeChat, args ...string) result {
	t.Helper()
	return t.barec(append([]string{"--api-base", f.base, "-p"}, args...)...)
}

func hlbConfigOf(d string) string {
	return pathJoin(d, "config.json")
}

func hlbReadConfig(d string) any {
	return jsonLoadFile(hlbConfigOf(d))
}

func hlbToolResult(body any, i int) string {
	text, _ := at(toolResults(body), i).(string)
	return text
}

func hlbSettingsWith(t *T, f *fakeChat, more string) {
	t.Helper()
	v := asObj(J(more))
	v.set("api_base", f.base)
	t.write(pathJoin(t.home, "config.json"), jsonDump(v, 0))
}

func hlbLastEvent(t *T, out string) any {
	t.Helper()
	all := t.events(out, "")
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

func TestHeadlessNothingListeningIsSaidQuickly(t *testing.T) {
	run(t, func(t *T) {
		began := monoS()
		r := t.barecIn(opts{timeoutS: 30}, "-p", "x", "--api-base", t.closedBase(), "--model", "m")
		t.exitIs(r, 1)
		t.expect(monoS()-began < 15, "said within 15 seconds")
		t.contains(r.err, fmt.Sprintf("nothing is listening at 127.0.0.1:%d (the connection was refused)",
			t.closedPort()))
	})
}

func TestHeadlessContextOverflowStopsWithItsOwnStatus(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'error': 400, 'payload': {'error': {'message': 'the request exceeds the available context " +
			"size', 'type': 'x'}}}")
		t.settings("{'context_window': 8192}")
		r := hlbOne(t, f, "do it", "--json")
		t.exitIs(r, 2)
		t.eq(jstr(hlbLastEvent(t, r.out), "status"), "context_full")
		t.eq(jstr(hlbLastEvent(t, r.out), "summary"), "the context no longer fits the model's window of 8,192 tokens "+
			"(last request: 0 tokens before this turn)")
	})
}

func TestHeadlessContextOverflowInAnotherServersWording(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'error': 400, 'payload': {'error': 'Trying to keep the first 9000 tokens when context the " +
			"overflows. However, the model is loaded with context length of only 8192 tokens, which is " +
			"not enough.'}}")
		r := hlbOne(t, f, "do it", "--json")
		t.eq(jstr(hlbLastEvent(t, r.out), "status"), "context_full")
	})
}

func TestHeadlessJsonReportsCallsThatNeverRan(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'tool_calls': [['nope', {}], ['bash', {'timeout_s': 5}]]}", "{'content': 'ok'}")
		r := hlbOne(t, f, "do it", "--json")
		results, starts := t.events(r.out, "tool_result"), t.events(r.out, "tool_start")
		t.require(len(results) == 2, "two tool results")
		t.eq(jstr(results[0], "name"), "nope")
		t.expect(strings.HasPrefix(jstr(results[0], "result"), "unknown to"), "the first result starts 'unknown to'")
		t.eq(jstr(results[1], "name"), "bash")
		t.expect(strings.HasPrefix(jstr(results[1], "result"), "bash: miss"), "the second result starts 'bash: miss'")
		t.require(len(starts) == 2, "two tool starts")
		for i := 0; i < 2; i++ {
			t.expect(isNull(jobj(starts[i], "output")), "a start's output is null")
		}
	})
}

func TestHeadlessToolCallWithoutANameIsReportedAsSuch(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'tool_calls': [[null, {}]]}", "{'content': 'ok'}")
		hlbOne(t, f, "do it")
		t.jsonEq(toolResults(f.request(1)), "['unknown tool (no name)']")
	})
}

func TestHeadlessEmptyRepliesAreRetriedThenReported(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': ''}", "{'content': '  '}", "{'content': ''}")
		r := hlbOne(t, f, "do it")
		t.exitIs(r, 1)
		t.intEq(f.count(), 3)
		t.contains(r.err, "returned no assistant text or tool calls in 3 consecutive responses")
		t.eq(roles(f.request(2)), "system,user")
	})
}

func hlbStopsAtMaxTurns(t *T) {
	t.Helper()
	call := "{'tool_calls': [['bash', {'command': 'true'}]]}"
	f := t.fake(call, call, call, call, call)
	h := t.makeSession(f.base, "{'max_turns': 2}")
	t.intEq(t.agentRun(h, task), 2)
	t.intEq(f.count(), 2)
	st := t.state(h)
	t.eq(jstr(st, "status"), "stopped_max_turns")
	t.eq(jstr(st, "finish_summary"), "max_turns=2 reached")
}

func TestHeadlessMaxTurns(t *testing.T) {
	run(t, func(t *T) {
		hlbStopsAtMaxTurns(t)
	})
}

// ---- the key --------------------------------------------------------------------------------------------------------

// hlbFoundIn is whether any file under dir holds text.
func hlbFoundIn(t *T, dir, text string) bool {
	t.Helper()
	found := false
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), text) {
			t.Errorf("the key is in %s", path)
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func TestHeadlessKeyIsSentAndNeverWritten(t *testing.T) {
	run(t, func(t *T) {
		key := "sk-test-0123456789abcdef"
		f := t.fake("{'tool_calls': [['bash', {'command': 'echo working'}]]}", "{'content': 'ok'}")
		o := opts{env: []string{"MY_KEY=sk-test-0123456789abcdef"}}
		t.exitIs(t.barecIn(o, "-p", "do it", "--api-base", f.base, "--api-key-env", "MY_KEY"), 0)
		t.eq(jstr(f.headers(0), "authorization"), "Bearer "+key)
		t.eq(jstr(hlbReadConfig(t.lastSession()), "api_key_env"), "MY_KEY")
		t.expect(!hlbFoundIn(t, t.home, key), "the key is in no file")
	})
}

func TestHeadlessNoAuthorizationHeaderWithoutAKey(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		t.exitIs(hlbOne(t, f, "do it"), 0)
		t.expect(jobj(f.headers(0), "authorization") == nil, "no authorization header")
	})
}

// ---- exit statuses: 0 done, 1 error, 2 stopped at a limit, 64 usage, 130 interrupted --------------------------------

func TestHeadlessExitStatus0WhenTheModelReplies(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'all done'}")
		r := hlbOne(t, f, "do it", "--json")
		t.exitIs(r, 0)
		t.eq(jstr(hlbLastEvent(t, r.out), "status"), "done")
	})
}

func TestHeadlessExitStatus1OnAnErrorReply(t *testing.T) {
	run(t, func(t *T) {
		boom := "{'error': 500, 'payload': {'error': {'message': 'boom'}}}"
		f := t.fake(boom, boom, boom, boom, boom, boom, boom, boom)
		r := t.barecIn(opts{timeoutS: 120}, "-p", "do it", "--api-base", f.base, "--json")
		t.exitIs(r, 1)
		t.eq(jstr(hlbLastEvent(t, r.out), "status"), "error")
	})
}

func TestHeadlessExitStatus2AtMaxTurns(t *testing.T) {
	run(t, func(t *T) {
		hlbStopsAtMaxTurns(t)
	})
}

func TestHeadlessExitStatus64ForUsageErrors(t *testing.T) {
	run(t, func(t *T) {
		t.intEq(t.barec("--no-such-flag").status, 64)
		t.intEq(t.barec("-p", "").status, 64)
	})
}

// ---- Ctrl-C ---------------------------------------------------------------------------------------------------------

func hlbWaitForFile(t *T, path string) {
	t.Helper()
	deadline := monoS() + 20
	for !pathExists(path) && monoS() < deadline {
		sleepS(0.05)
	}
	t.require(pathExists(path), path+" exists")
}

func TestHeadlessInterruptStopsTheCommandAndClosesTheCall(t *testing.T) {
	run(t, func(t *T) {
		pidfile := t.path("pid")
		script := fmt.Sprintf("{'tool_calls': [['bash', {'command': 'echo $$ > %s; sleep 60'}]]}", pidfile)
		f := t.fake(script, "{'content': 'never'}")
		p := t.barecStart(opts{}, "-p", "x", "--api-base", f.base)
		hlbWaitForFile(t, pidfile)
		sleepS(0.2)
		p.cmd.Process.Signal(syscall.SIGINT)
		r := p.wait()
		t.exitIs(r, 130)
		t.eq(r.out, "")
		d := t.lastSession()
		items := t.transcript(d)
		t.require(len(items) > 0, "the transcript has items")
		t.jsonEq(items[len(items)-1], "{'role': 'tool', 'tool_call_id': "+
			"'call_0_0', 'content': '[interrupted by the user before this finished]'}")
		t.eq(jstr(t.state(d), "status"), "interrupted")
		t.intEq(f.count(), 1)
		pid, err := strconv.Atoi(strings.TrimSpace(t.read(pidfile)))
		t.require(err == nil && pid > 0, "the command wrote its process id")
		sleepS(0.3)
		t.expect(syscall.Kill(pid, 0) != nil, "the command is gone")
	})
}

func hlbLate(k int, body any) any {
	sleepS(30)
	return J("{'content': 'late'}")
}

func TestHeadlessJsonEndsWithAResultWhenInterrupted(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{}")
		f.on(0, hlbLate)
		p := t.barecStart(opts{}, "-p", "x", "--json", "--api-base", f.base)
		f.wait(1, 20)
		sleepS(0.2)
		p.cmd.Process.Signal(syscall.SIGINT)
		r := p.wait()
		t.exitIs(r, 130)
		t.eq(jstr(hlbLastEvent(t, r.out), "kind"), "result")
		t.eq(jstr(hlbLastEvent(t, r.out), "status"), "interrupted")
	})
}

func TestHeadlessInterruptWhileTheModelAnswers(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{}")
		f.on(0, hlbLate)
		p := t.barecStart(opts{}, "-p", "x", "--api-base", f.base)
		f.wait(1, 20)
		sleepS(0.2)
		began := monoS()
		p.cmd.Process.Signal(syscall.SIGINT)
		r := p.wait()
		t.exitIs(r, 130)
		t.expect(monoS()-began < 5, "stopped within 5 seconds")
		t.eq(jstr(t.state(t.lastSession()), "status"), "interrupted")
	})
}

func TestHeadlessAResultThatCannotBeSavedStopsTheRunAndIsNotRunAgain(t *testing.T) {
	run(t, func(t *T) {
		if os.Geteuid() == 0 { // root can write into a read-only folder
			return
		}
		second := t.path("second")
		script := fmt.Sprintf("{'tool_calls': [['bash', {'command': 'chmod 555 \\\"%s\\\"/sessions/*'}], "+
			"['bash', {'command': "+
			"'touch %s'}]]}", t.home, second)
		f := t.fake(script, "{'content': 'after'}")
		r := hlbOne(t, f, "do it")
		d := t.lastSession()
		state := pathJoin(d, "state.json")
		os.Chmod(d, 0o755)
		t.exitIs(r, 1)
		// no second request, and the rest of the batch did not run
		t.intEq(f.count(), 1)
		t.expect(!pathExists(second), "the second command did not run")
		t.contains(r.err, fmt.Sprintf("cannot write %s: Permission denied. The command ran, but its result could not "+
			"be saved; it is not run again", state))
		// what was kept: the calls, saved before they ran; reopened, they get the missing-result note, and the old
		// file on disk is not taken for a person's edit
		t.exitIs(t.barec("-p", "go on", "-c"), 0)
		t.jsonEq(toolResults(f.request(1)), "['[harness] this tool call has no result: the agent process "+
			"stopped before it returned', '[harness] this tool call has no result: the agent process stopped "+
			"before it returned']")
		t.lacks(userTexts(f.request(1)), "loaded your edited transcript")
		t.expect(!pathExists(second), "the second command still did not run")
	})
}

func TestHeadlessATimeoutTooLargeForAnIntegerIsRefused(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'tool_calls': [['bash', {'command': 'true', 'timeout_s': 1e300}], ['bash', {'command': "+
			"'true', 'timeout_s': 0.5}], ['bash', {'command': 'true', 'timeout_s': -3}]]}",
			"{'content': 'ok'}")
		t.exitIs(hlbOne(t, f, "do it"), 0)
		start := "bash: timeout_s must be between 1 and 86400 seconds, got "
		// every digit of the double, as C's "%.0f" prints it
		huge := new(big.Float).SetFloat64(1e300).Text('f', 0)
		want := []any{}
		for _, got := range []string{huge, "0", "-3"} {
			want = append(want, fmt.Sprintf("%s%s; the command was not run", start, got))
		}
		results := toolResults(f.request(1))
		if !jsonSame(results, want) {
			t.Errorf("want %s\ngot %s", jsonDump(want, 0), dump(results))
		}
	})
}

func TestHeadlessACommandDoesNotInheritDescriptorsTheAgentHadOpen(t *testing.T) {
	run(t, func(t *T) {
		if !isDir("/proc/self/fd") { // needs /proc/self/fd
			return
		}
		f := t.fake("{'tool_calls': [['bash', {'command': "+
			"'ls /proc/self/fd | sort -n | tr \\'\\\\n\\' \\' \\''}]]}",
			"{'content': 'ok'}")
		// 300 is beyond the 256 the children used to close; bash opens it, and barec inherits it
		line := fmt.Sprintf("exec \"$0\" -p x --api-base %s 300</dev/null", f.base)
		t.exitIs(t.runIn(opts{}, "bash", "-c", line, barecBin()), 0)
		seen, _, cut := strings.Cut(hlbToolResult(f.request(1), 0), "[exit")
		t.require(cut, "the command's result has its exit line")
		top := -1
		for _, n := range strings.Fields(seen) {
			fd, err := strconv.Atoi(n)
			t.require(err == nil, "a descriptor number: "+n)
			t.expect(fd != 300, "descriptor 300 is not inherited")
			top = max(top, fd)
		}
		// 0-2 are the command's own; one more is what ls opens
		t.expect(top >= 0 && top < 10, fmt.Sprintf("only the command's own descriptors (%s)", seen))
	})
}

func TestHeadlessANewSessionPicksTheFirstModelInAnyListShape(t *testing.T) {
	run(t, func(t *T) {
		for _, shape := range []string{"data", "models", "list"} {
			f := t.fake("{'content': 'hi'}")
			f.models(shape, "first", "second")
			hlbSettingsWith(t, f, "{}")
			t.exitIs(t.barec("-p", "hello"), 0)
			t.eq(jstr(f.request(0), "model"), "first")
		}
	})
}

func TestHeadlessAFailingChdirIsReportedAsTheShellWould(t *testing.T) {
	run(t, func(t *T) {
		if os.Geteuid() == 0 { // root enters any folder
			return
		}
		f := t.fake("{'content': 'ready'}", "{'tool_calls': [['bash', {'command': 'echo hi'}]]}",
			"{'content': 'ok'}")
		t.exitIs(hlbOne(t, f, "first"), 0)
		d, locked := t.lastSession(), t.path("locked")
		inside := pathJoin(locked, "inside")
		mkdirP(locked, 0o755)
		cfg := asObj(hlbReadConfig(d))
		t.require(cfg != nil, "the session has a config")
		cfg.set("workdir", inside)
		t.write(hlbConfigOf(d), jsonDump(cfg, 0))
		os.Chmod(locked, 0)
		r := t.barec("-p", "go", "-c")
		os.Chmod(locked, 0o700)
		t.exitIs(r, 0)
		t.jsonEq(toolResults(f.request(2)),
			fmt.Sprintf("['bash: cannot enter %s: Permission denied\\n[exit 126, 0.0s]']", inside))
	})
}

func TestHeadlessOnlyTheModelsAreAskedOfTheServer(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'hi'}")
		t.exitIs(hlbOne(t, f, "do it"), 0)
		t.eq(strings.Join(f.gets(), ","), "/v1/models")
	})
}

func TestHeadlessNothingIsAskedWhenTheModelIsConfigured(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'hi'}")
		hlbSettingsWith(t, f, "{'model': 'mine'}")
		t.exitIs(t.barec("-p", "hello"), 0)
		t.intEq(len(f.gets()), 0)
	})
}

func TestHeadlessWithoutAServerAddressNoSessionStarts(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("-p", "hello")
		t.exitIs(r, 1)
		t.eq(r.out, "")
		t.contains(r.err, "no model server is set: give its address with --api-base URL")
		t.exitIs(t.barec("sessions", "--all"), 0)
		t.lacks(t.barec("sessions", "--all").out, "hello")
		r = t.barec("models")
		t.exitIs(r, 1)
		t.contains(r.err, "no model server is set")
	})
}

// ---- reasoning effort -----------------------------------------------------------------------------------------------

func TestHeadlessThinkingIsShownByDefault(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'reasoning': 'secret', 'content': 'Go.'}")
		r := hlbOne(t, f, "hello")
		t.exitIs(r, 0)
		t.contains(r.err, "secret")
		t.contains(r.err, "Go.")
	})
}

func TestHeadlessShowThinkingSettingHidesReasoning(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'reasoning': 'secret', 'content': 'Go.'}")
		hlbSettingsWith(t, f, "{'show_thinking': false}")
		r := hlbOne(t, f, "hello")
		t.exitIs(r, 0)
		t.lacks(r.err, "secret")
		t.contains(r.err, "Go.")
		// the person's setting reached the session
		t.expect(jobj(hlbReadConfig(t.lastSession()), "show_thinking") == false, "show_thinking is false")
	})
}

func TestHeadlessTheEffortIsOneTopLevelField(t *testing.T) {
	run(t, func(t *T) {
		for _, level := range []string{"", "none", "high", "xhigh"} {
			f := t.fake("{'content': 'ok'}")
			var r result
			if level != "" {
				r = hlbOne(t, f, "do it", "--effort", level)
			} else {
				r = hlbOne(t, f, "do it")
			}
			t.exitIs(r, 0)
			body := f.request(0)
			if level != "" {
				t.eq(jstr(body, "reasoning_effort"), level)
				t.eq(jstr(hlbReadConfig(t.lastSession()), "reasoning_effort"), level)
			} else {
				t.expect(jobj(body, "reasoning_effort") == nil, "no reasoning_effort")
				t.expect(jobj(body, "chat_template_kwargs") == nil, "no chat_template_kwargs")
			}
			t.expect(jobj(body, "think") == nil, "no think")
			sleepS(1.1) // session ids have one-second stamps: the newest is this run's
		}
	})
}

func TestHeadlessTheEffortCanComeFromTheConfigFileAndTheFlagBeatsIt(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'a'}", "{'content': 'b'}")
		hlbSettingsWith(t, f, "{'reasoning_effort': 'low'}")
		t.exitIs(t.barec("-p", "x"), 0)
		t.exitIs(t.barec("-p", "x", "--effort", "high"), 0)
		t.eq(jstr(f.request(0), "reasoning_effort"), "low")
		t.eq(jstr(f.request(1), "reasoning_effort"), "high")
	})
}

func TestHeadlessRequestExtraWinsOverTheEffort(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		hlbSettingsWith(t, f, "{'request_extra': {'reasoning_effort': 'low', 'chat_template_kwargs': {'x': 1}}}")
		t.exitIs(t.barec("-p", "x", "--effort", "high"), 0)
		t.eq(jstr(f.request(0), "reasoning_effort"), "low")
		t.jsonEq(jobj(f.request(0), "chat_template_kwargs"), "{'x': 1}")
	})
}

func TestHeadlessA400AboutEffortEndsTheTurnInsteadOfRetrying(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'error': 400, 'payload': {'error': {'message': 'invalid reasoning_effort: \\'bogus\\''}}}")
		r := hlbOne(t, f, "do it", "--effort", "bogus")
		t.exitIs(r, 1)
		t.intEq(f.count(), 1)
		t.eq(jstr(t.state(t.lastSession()), "status"), "error")
		t.contains(r.err, "effort")
	})
}

func TestHeadlessEffortOnAResumedRunAppliesToThatRunOnly(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'a'}", "{'content': 'b'}")
		t.exitIs(hlbOne(t, f, "a"), 0)
		d := t.lastSession()
		t.exitIs(t.barec("-c", "-p", "b", "--api-base", f.base, "--effort", "high"), 0)
		t.expect(jobj(f.request(0), "reasoning_effort") == nil, "no reasoning_effort in the first request")
		t.eq(jstr(f.request(1), "reasoning_effort"), "high")
		t.expect(isNull(jobj(hlbReadConfig(d), "reasoning_effort")), "the session's reasoning_effort is null")
	})
}

// ---- the output limit follows a small context window ----------------------------------------------------------------

func hlbOutputLimitWith(t *T, window int, settings, command string) (float64, *fakeChat) {
	t.Helper()
	f := t.fake(fmt.Sprintf("{'tool_calls': [['bash', {'command': '%s'}]]}", command), "{'content': 'ok'}")
	if settings == "" {
		settings = "{}"
	}
	v := asObj(J(settings))
	if window != 0 {
		v.set("context_window", float64(window))
	}
	t.write(pathJoin(t.home, "config.json"), jsonDump(v, 0))
	t.exitIs(hlbOne(t, f, "do it"), 0)
	return jnum(hlbReadConfig(t.lastSession()), "tool_output_max_chars", -1), f
}

func TestHeadlessToolOutputIsCutToASmallWindow(t *testing.T) {
	run(t, func(t *T) {
		limit, f := hlbOutputLimitWith(t, 8192, "", "seq 1 30000")
		t.intEq(int(limit), 8192)
		result := hlbToolResult(f.request(1), 0)
		total := 0
		for i := 1; i <= 30000; i++ {
			total += len(strconv.Itoa(i)) + 1
		}
		t.contains(result, fmt.Sprintf("\xe2\x80\xa6[%d chars truncated; full output: ", total-8192))
		t.expect(utf8Len(result) < 8192+500, "the result is about the limit long")
	})
}

func TestHeadlessALargeWindowKeepsTheDefaultLimit(t *testing.T) {
	run(t, func(t *T) {
		limit, f := hlbOutputLimitWith(t, 131072, "", "seq 1 30000")
		t.intEq(int(limit), 40000)
		n := utf8Len(hlbToolResult(f.request(1), 0))
		t.expect(n > 40000 && n < 40500, fmt.Sprintf("the result is about 40000 long (%d)", n))
	})
}

func TestHeadlessAnUnknownWindowKeepsTheDefaultLimit(t *testing.T) {
	run(t, func(t *T) {
		limit, _ := hlbOutputLimitWith(t, 0, "", "true")
		t.intEq(int(limit), 40000)
	})
}

func TestHeadlessASetLimitWinsOverTheWindow(t *testing.T) {
	run(t, func(t *T) {
		limit, _ := hlbOutputLimitWith(t, 8192, "{'tool_output_max_chars': 40000}", "true")
		t.intEq(int(limit), 40000)
	})
}

func TestHeadlessASmallerSetLimitWinsOverTheWindow(t *testing.T) {
	run(t, func(t *T) {
		limit, _ := hlbOutputLimitWith(t, 8192, "{'tool_output_max_chars': 3000}", "true")
		t.intEq(int(limit), 3000)
	})
}

func TestHeadlessAContextWindowInTheConfigSetsTheLimitToo(t *testing.T) {
	run(t, func(t *T) {
		limit, _ := hlbOutputLimitWith(t, 0, "{'context_window': 4096}", "true")
		t.intEq(int(limit), 4096)
	})
}

func TestHeadlessAnAnswerThatCannotBeWrittenIsNotASuccess(t *testing.T) {
	run(t, func(t *T) {
		if !pathExists("/dev/full") { // needs /dev/full
			return
		}
		for _, asJSON := range []bool{false, true} {
			f := t.fake("{'content': 'the answer'}")
			args := []string{"-p", "x", "--api-base", f.base}
			if asJSON {
				args = append(args, "--json")
			}
			r := t.barecIn(opts{outPath: "/dev/full"}, args...)
			t.exitIs(r, 1)
			t.contains(r.err, "could not be written to standard output")
		}
	})
}

// ---- ported from hax and Freehand: a task that comes late, and replies with nothing in them ----

func TestHeadlessATaskFromASlowPipeIsWaitedFor(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		line := fmt.Sprintf("(sleep 0.4; printf 'first '; sleep 0.4; echo second) | '%s' -p - --api-base %s",
			barecBin(), f.base)
		t.exitIs(t.runIn(opts{}, "sh", "-c", line), 0)
		t.contains(content(f.request(0), 1), "first second")
	})
}

func TestHeadlessAnAssistantMessageWithNothingInItIsNotSent(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'an old reply'}", "{}", "{'content': 'done'}")
		t.exitIs(hlbOne(t, f, "one"), 0)
		// The model empties an old reply in its transcript: most servers refuse an assistant message with nothing
		// in it.
		f.on(1, func(k int, body any) any {
			return bashCall(fmt.Sprintf("f=%s/transcript.json\nsed 's/an old reply//' \"$f\" > \"$f.new\" && "+
				"mv \"$f.new\" \"$f\"", t.lastSession()))
		})
		t.exitIs(t.barec("-c", "-p", "two"), 0)
		t.contains(dump(f.request(1)), "an old reply")
		sent := f.request(2)
		t.eq(roles(sent), "system,user,user,user,assistant,tool,user,user") // only the new one
	})
}

// ---- the suggestion to fold ----

const hlbFoldHint = "[harness] the context is "

// hlbGrow: request k's answer runs a command; the request after it reports tokens[k + 1] of context.
func hlbGrow(f *fakeChat, tokens []int) fakeFn {
	return func(k int, body any) any {
		f.usage(fmt.Sprintf("{'prompt_tokens': %d, 'completion_tokens': 1}", tokens[k+1]))
		return bashCall("true")
	}
}

func hlbHints(body any) int {
	return strings.Count(dump(body), hlbFoldHint)
}

func TestHeadlessAModelPastHalfItsWindowIsToldOnceThatItCanFold(t *testing.T) {
	run(t, func(t *T) {
		tokens := []int{4000, 4999, 5250, 6000, 3000, 5000, 5100}
		want := []int{0, 0, 0, 1, 1, 1, 2} // in request k: said after an earlier answer
		n := len(tokens)
		f := t.fake("{}", "{}", "{}", "{}", "{}", "{}", "{'content': 'ok'}")
		f.usage("{'prompt_tokens': 4000, 'completion_tokens': 1}")
		for k := 0; k < n-1; k++ {
			f.on(k, hlbGrow(f, tokens))
		}
		hlbSettingsWith(t, f, "{'model': 'm', 'context_window': 10000}")
		t.exitIs(t.barec("-p", "do it"), 0)
		t.require(f.count() == n, fmt.Sprintf("%d requests (got %d)", n, f.count()))
		for k := 0; k < n; k++ {
			t.intEq(hlbHints(f.request(k)), want[k])
		}
		// before the status line, so that folding the turn takes the hint with it
		t.eq(content(f.request(3), -2),
			"[harness] the context is 52% full; there is still room. If finished turns are no longer needed in "+
				"full, you can fold them into a summary (the context skill says how).")
		t.expect(strings.HasPrefix(content(f.request(3), -1), "[harness] turn 3 | context 5,250 / "),
			"the status line comes last: "+content(f.request(3), -1))
	})
}

func TestHeadlessAHintFromTheLastAnswerWaitsForTheNextMessage(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}")
		f.usage("{'prompt_tokens': 9000, 'completion_tokens': 1}")
		hlbSettingsWith(t, f, "{'model': 'm', 'context_window': 10000}")
		t.exitIs(t.barec("-p", "a"), 0)
		t.exitIs(t.barec("-c", "-p", "b"), 0)
		t.intEq(hlbHints(f.request(1)), 1)
		t.contains(dump(f.request(1)), "the context is 90% full. If") // no room is promised
	})
}

func TestHeadlessWithoutAKnownWindowNothingIsSuggested(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'tool_calls': [['bash', {'command': 'true'}]]}", "{'content': 'ok'}")
		f.usage("{'prompt_tokens': 900000, 'completion_tokens': 1}")
		hlbSettingsWith(t, f, "{'model': 'm'}")
		t.exitIs(t.barec("-p", "a"), 0)
		t.intEq(hlbHints(f.request(1)), 0)
	})
}

func TestHeadlessFoldHintPercentMovesTheSuggestionOrTurnsItOff(t *testing.T) {
	run(t, func(t *T) {
		cases := []struct {
			percent string
			want    int
		}{{"80", 0}, {"70", 1}, {"0", 0}, {"null", 1}} // at 75%; null is the default
		for _, c := range cases {
			f := t.fake("{'tool_calls': [['bash', {'command': 'true'}]]}", "{'content': 'ok'}")
			f.usage("{'prompt_tokens': 7500, 'completion_tokens': 1}")
			hlbSettingsWith(t, f, fmt.Sprintf("{'model': 'm', 'context_window': 10000, 'fold_hint_percent': %s}",
				c.percent))
			t.exitIs(t.barec("-p", "a"), 0)
			t.intEq(hlbHints(f.request(1)), c.want)
		}
	})
}
