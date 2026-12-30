// The headless loop: `barec -p`, the bash tool, the transcript the model edits, retries. What the model is sent is
// compared byte for byte with the recording of the same script (tests/golden/headless).
package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// hlaOne is `barec --api-base <srv> -p TASK [ARG...]` in the test's folder.
func hlaOne(t *T, srv *fakeChat, args ...string) result {
	t.Helper()
	return t.barec(append([]string{"--api-base", srv.base, "-p"}, args...)...)
}

func hlaConfigOf(d string) string {
	return pathJoin(d, "config.json")
}

func hlaReadConfig(d string) any {
	return jsonLoadFile(hlaConfigOf(d))
}

func hlaLastUser(body any) string {
	text := ""
	for _, m := range messages(body) {
		if jstr(m, "role") == "user" {
			text = jstr(m, "content")
		}
	}
	return text
}

// hlaItem is item i of a list (negative: from the end), or nil.
func hlaItem(list []any, i int) any {
	if i < 0 {
		i += len(list)
	}
	if i < 0 || i >= len(list) {
		return nil
	}
	return list[i]
}

func hlaToolResult(body any, i int) string {
	text, _ := hlaItem(toolResults(body), i).(string)
	return text
}

// ---- the model sees the same thing ----------------------------------------------------------------------------------

type hlaRecorded struct {
	rec, now []any // the recorded requests, and this run's
	h        string
}

// hlaBoth is the requests for script, and those recorded in tests/golden/headless/NAME.json, from a run on a session
// folder configured with more. What differs between two runs (the folder, the user, how long a command took) is taken
// out of both. BAREC_RECORD=1 rewrites the recording from this run.
func hlaBoth(t *T, name string, srv *fakeChat, more string) hlaRecorded {
	t.Helper()
	extra := newObj()
	if more != "" {
		extra = asObj(J(more))
	}
	extra.set("context_window", 8192.0)
	got := hlaRecorded{h: t.makeSession(srv.base, jsonDump(extra, 0))}
	os.Setenv("BAREC_HOME", t.path("home"))
	t.intEq(t.agentRun(got.h, task), 0)
	transcriptNow := stable(t.read(pathJoin(got.h, "transcript.json")), t.tmp)
	all := []any{}
	for k := 0; k < srv.count(); k++ {
		all = append(all, jdup(srv.request(k)))
	}
	got.now = jeach(jsonLoose(stable(jsonDump(all, jfASCII), t.tmp)))
	path := t.rootPath(fmt.Sprintf("tests/golden/headless/%s.json", name))
	if os.Getenv("BAREC_RECORD") != "" {
		rec := newObj().set("requests", jdup(got.now)).set("transcript", transcriptNow)
		t.write(path, jsonDump(rec, jfIndent)+"\n")
	}
	golden := jsonLoadFile(path)
	t.require(golden != nil, "the recording "+path+" loads")
	t.eq(transcriptNow, jstr(golden, "transcript"))
	got.rec = jeach(jobj(golden, "requests"))
	return got
}

func hlaSameRequests(t *T, got hlaRecorded) {
	t.Helper()
	if jsonSame(got.now, got.rec) {
		return
	}
	n := len(got.rec)
	if len(got.now) != n {
		t.intEq(len(got.now), n)
	}
	for k := 0; k < n; k++ {
		a, b := hlaItem(got.now, k), hlaItem(got.rec, k)
		if k >= len(got.now) || jsonSame(a, b) {
			continue
		}
		t.Errorf("request %d differs from the recording\n--- recorded\n%s\n--- now\n%s\n---", k, dump(b), dump(a))
	}
}

func TestHeadlessRequestsAndTranscriptMatchRecording(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'Looking.', 'tool_calls': [['bash', {'command': 'echo hi; echo there >&2'}]]}`,
			`{'reasoning': 'hmm', 'tool_calls': [['bash', {'command': 'exit 3', 'timeout_s': 5}], ['nope', {'a': 1}]]}`,
			`{'tool_calls': [['bash', {'timeout_s': 5}], ['bash', {'command': 'true', 'timeout_s': 'soon'}], `+
				`['bash', {'command': 'echo é ☃'}]]}`,
			`{'content': 'All done.'}`)
		got := hlaBoth(t, "requests_and_transcript", srv, "")
		hlaSameRequests(t, got) // the system prompt, every message, the tool, every other field
		t.intEq(len(got.now), 4)
	})
}

func TestHeadlessToolOutputIsShortenedAsRecorded(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'seq 1 30000'}]]}`, `{'content': 'ok'}`)
		got := hlaBoth(t, "long_output", srv, `{'tool_output_max_chars': 2000}`)
		hlaSameRequests(t, got)
		result := hlaToolResult(hlaItem(got.now, 1), 0)
		t.contains(result, "full output:")
		t.contains(result, "ROOT/session/log/outputs/t001_c1.txt")
		out := pathJoin(got.h, "log/outputs/t001_c1.txt")
		t.expect(strings.HasSuffix(t.read(out), "\n30000\n"), "the whole output is in the file")
	})
}

func TestHeadlessBashTimeoutMatchesRecording(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'echo start; sleep 30', 'timeout_s': 1}]]}`,
			`{'content': 'ok'}`)
		got := hlaBoth(t, "bash_timeout", srv, "")
		hlaSameRequests(t, got)
		t.expect(strings.HasSuffix(hlaToolResult(hlaItem(got.now, 1), 0), "[killed after 1s timeout]"),
			"the result ends with the timeout")
	})
}

func TestHeadlessStatusLineMatchesRecording(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'true'}]]}`, `{'content': 'ok'}`)
		got := hlaBoth(t, "status_line", srv, "")
		t.expect(strings.HasPrefix(hlaLastUser(hlaItem(got.now, 1)), "[harness] turn 1 | context 1,000 / 8,192 tokens | "+
			"total in 1,000 (cached 800) out 30 | 0.0 min elapsed"), "the status line: "+hlaLastUser(hlaItem(got.now, 1)))
		hlaSameRequests(t, got)
	})
}

func TestHeadlessReplyWithoutStreaming(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'json': {'content': null, 'tool_calls': [['bash', {'command': 'echo plain'}]]}}`,
			`{'json': {'content': 'fin'}}`)
		got := hlaBoth(t, "no_streaming", srv, `{'stream': false}`)
		hlaSameRequests(t, got)
		t.expect(jobj(hlaItem(got.now, 0), "stream") == false, "stream is false in the request")
		t.jsonEq(toolResults(hlaItem(got.now, 1)), `['plain\n[exit 0, 0.0s]']`)
		items := t.transcript(got.h)
		t.jsonEq(hlaItem(items, -2), `{'role': 'assistant', 'content': 'fin'}`)
	})
}

func TestHeadlessOutputLimitAndExtraFieldsAreSentAsRecorded(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'ok'}`)
		got := hlaBoth(t, "extra_fields", srv,
			`{'max_output_tokens': 64, 'request_extra': {'temperature': 0.2, 'top_k': 40}}`)
		hlaSameRequests(t, got)
		first := hlaItem(got.now, 0)
		t.expect(jnum(first, "temperature", 0) == 0.2 && jnum(first, "top_k", 0) == 40, "the extra fields are sent")
	})
}

// ---- barec -p -------------------------------------------------------------------------------------------------------

func TestHeadlessPrintRunsATask(t *testing.T) {
	run(t, func(t *T) {
		work := t.path("work")
		mkdirP(work, 0o755)
		srv := t.fake(`{'content': 'Writing it.', 'tool_calls': [['bash', {'command': 'echo hello > hello.txt && `+
			`cat hello.txt'}]]}`, `{'content': 'Created hello.txt.'}`)
		t.settings(`{'context_window': 8192}`)
		r := t.barecIn(opts{cwd: work}, "-p", "do it", "--api-base", srv.base)
		t.exitIs(r, 0)
		d, hello := t.lastSession(), pathJoin(work, "hello.txt")
		t.eq(r.out, "Created hello.txt.\n")
		t.eq(t.read(hello), "hello\n")
		t.contains(r.err, "$ echo hello > hello.txt")
		t.contains(r.err, "Writing it.")
		first := srv.request(0)
		t.eq(jstr(first, "model"), "test-model")
		t.expect(jobj(first, "stream") == true, "stream is true in the request")
		t.eq(jstr(message(first, 0), "role"), "system")
		t.eq(t.names(d), "config.json, lock, log, state.json, transcript.json")
		transcript, prompt := pathJoin(d, "transcript.json"), t.read(t.rootPath("prompt.md"))
		withPath := strings.ReplaceAll(prompt, "{transcript_path}", transcript)
		want := strings.ReplaceAll(withPath, "{image_part}", "an image_url part")
		t.eq(content(first, 0), want)
		taskText := content(first, 1)
		start := fmt.Sprintf("<context>\n<environment>\ncwd: %s\nos: ", work)
		date := time.Now().Format("date: 2006-01-02")
		t.expect(strings.HasPrefix(taskText, start), "the first message starts with the context: "+taskText)
		t.expect(strings.HasSuffix(taskText, "</context>\n\ndo it\n"), "the first message ends with the task")
		t.contains(taskText, date)
		t.jsonEq(toolResults(srv.request(1)), `['hello\n[exit 0, 0.0s]']`)
		t.expect(strings.HasPrefix(hlaLastUser(srv.request(1)), "[harness] turn 1 | context 1,000 / 8,192 tokens | "+
			"total in 1,000 (cached 800) out 30 | 0.0 min elapsed"), "the status line: "+hlaLastUser(srv.request(1)))
		cfg, meta := hlaReadConfig(d), t.state(d)
		t.eq(jstr(cfg, "model"), "test-model")
		t.intEq(int(jnum(cfg, "context_window", 0)), 8192)
		t.eq(jstr(cfg, "workdir"), work)
		t.expect(jobj(cfg, "project_instructions") == false, "project_instructions is false")
		t.eq(jstr(meta, "status"), "done")
		t.intEq(int(jnum(meta, "turn", 0)), 2)
		t.intEq(int(jnum(meta, "model_calls", 0)), 2)
		t.intEq(int(jnum(meta, "bash_calls", 0)), 1)
		t.eq(jstr(meta, "finish_summary"), "Created hello.txt.")
		t.eq(jstr(meta, "cwd"), work)
		t.expect(meta.get("interactive") == false, "interactive is false")
		items := t.transcript(d)
		t.expect(strings.HasPrefix(jstr(hlaItem(items, -1), "content"), "[harness] turn 2 | "),
			"the transcript ends with the status line")
		good, saved := jsonLoadFile(pathJoin(d, "log/transcript.last_good.json")), jsonLoadFile(transcript)
		t.expect(good != nil && jsonSame(good, saved), "the last good transcript is the transcript")
	})
}

func TestHeadlessAReplyCutOffByTheTokenLimitGetsANoteAndAnotherCall(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'I was saying', 'finish': 'length'}`, `{'content': 'finished'}`)
		r := hlaOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		all := t.events(r.out, "")
		t.eq(jstr(hlaItem(all, -1), "summary"), "finished")
		t.contains(userTexts(srv.request(1)), `[harness] the model response was cut off: {"reason": "length"}`)
		var statuses []string
		for _, e := range t.events(r.out, "usage") {
			statuses = append(statuses, jstr(e, "status"))
		}
		t.eq(strings.Join(statuses, ","), "incomplete,completed")
	})
}

func TestHeadlessNoWindowInTheStatusLineWhenNothingSaysIt(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'true'}]]}`, `{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		t.expect(strings.HasPrefix(hlaLastUser(srv.request(1)), "[harness] turn 1 | context 1,000 tokens | total in "),
			"the status line: "+hlaLastUser(srv.request(1)))
		t.expect(isNull(jobj(hlaReadConfig(t.lastSession()), "context_window")), "context_window is null")
	})
}

func hlaSettingsWith(t *T, srv *fakeChat, more string) {
	t.Helper()
	t.settings(jsonDump(asObj(J(more)).set("api_base", srv.base), 0))
}

func TestHeadlessSettingsGiveTheAddressAndTheModel(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'hi'}`)
		hlaSettingsWith(t, srv, `{'model': 'mine', 'context_window': 4096, 'bash_timeout_s': 7}`)
		t.exitIs(t.barec("-p", "hello"), 0)
		t.eq(jstr(srv.request(0), "model"), "mine")
		t.expect(!slices.Contains(srv.gets(), "/v1/models"), "the models are not asked for")
		cfg := hlaReadConfig(t.lastSession())
		t.intEq(int(jnum(cfg, "context_window", 0)), 4096)
		t.intEq(int(jnum(cfg, "bash_timeout_s", 0)), 7)
	})
}

func TestHeadlessDisplaySettingsStayOutOfSessionAndModel(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'hi'}`)
		hlaSettingsWith(t, srv, `{'display': {'theme': 'dark', 'colors': {'reply': '38;5;213'}}}`)
		t.exitIs(t.barec("-p", "hello"), 0)
		dir := t.lastSession()
		raw, ok := t.readOk(hlaConfigOf(dir))
		t.require(ok, "the session has a config.json")
		t.lacks(raw, "display")
		t.lacks(raw, "38;5;213")
		sent := dump(srv.request(0))
		t.lacks(sent, "display")
		t.lacks(sent, "38;5;213")
		t.expect(jobj(hlaReadConfig(dir), "display") == nil, "no display in the session's config")
	})
}

func TestHeadlessModelFlagWins(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'hi'}`)
		hlaSettingsWith(t, srv, `{'model': 'mine'}`)
		t.exitIs(t.barec("-p", "hello", "--model", "other"), 0)
		t.eq(jstr(srv.request(0), "model"), "other")
	})
}

func TestHeadlessTaskFromStdinAndNoTask(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'ok'}`)
		r := hlaOne(t, srv, "-")
		t.exitIs(r, 64)
		t.contains(r.err, "No task")
		t.intEq(srv.count(), 0)
		r = t.barecIn(opts{input: in("from a pipe\n")}, "-p", "-", "--api-base", srv.base)
		t.exitIs(r, 0)
		t.expect(strings.HasSuffix(content(srv.request(0), 1), "</context>\n\nfrom a pipe\n"),
			"the piped text is the task: "+content(srv.request(0), 1))
		t.eq(r.out, "ok\n")
	})
}

func TestHeadlessJsonEvents(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'reasoning': 'thinking', 'content': 'Go.', 'tool_calls': [['bash', {'command': 'echo x'}]]}`,
			`{'content': 'Done.'}`)
		r := hlaOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		d := t.lastSession()
		seen := t.events(r.out, "")
		session := fmt.Sprintf("{'kind': 'session', 'schema': 3, 'id': '%s', 'path': '%s', 'version': '%s', "+
			"'resumed': false}", pathBase(d), d, barecVersion)
		t.jsonEq(hlaItem(seen, 0), session)
		var kinds []string
		for _, e := range seen {
			kinds = append(kinds, jstr(e, "kind"))
		}
		t.eq(strings.Join(kinds, ","), "session,usage,assistant,tool_start,tool_result,usage,assistant,result")
		usage, start := hlaItem(seen, 1), hlaItem(seen, 3)
		t.intEq(int(jnum(usage, "input_tokens", 0)), 1000)
		t.eq(jstr(usage, "status"), "completed")
		t.eq(jstr(usage, "model"), "test-model")
		t.eq(jstr(hlaItem(seen, 2), "text"), "Go.")
		t.eq(jstr(start, "name"), "bash")
		t.jsonEq(jobj(start, "args"), `{'command': 'echo x'}`)
		t.expect(strings.HasSuffix(jstr(start, "output"), "/log/outputs/t001_c1.txt"),
			"the output file: "+jstr(start, "output"))
		result := hlaItem(seen, 4)
		t.eq(jstr(result, "name"), "bash")
		t.eq(stable(jstr(result, "result"), ""), "x\n[exit 0, 0.0s]")
		end := fmt.Sprintf("{'kind': 'result', 'status': 'done', 'summary': 'Done.', 'session': '%s', 'model': "+
			"'test-model', 'usage': {'model_calls': 2, 'tool_calls': 1, 'input_tokens': 2001, 'cached_tokens': 1600, "+
			"'output_tokens': 60}}", d)
		t.jsonEq(hlaItem(seen, -1), end)
		t.eq(r.err, "")
		t.lacks(r.out, "thinking") // streamed pieces are the terminal's
	})
}

func TestHeadlessBrokenSettingsStopBeforeAnythingIsWritten(t *testing.T) {
	run(t, func(t *T) {
		path, sessions := pathJoin(t.home, "config.json"), pathJoin(t.home, "sessions")
		t.write(path, "{not json")
		r := t.barec("-p", "x")
		t.exitIs(r, 1)
		t.contains(r.err, "config.json")
		t.expect(!pathExists(sessions), "no sessions folder")
	})
}

func TestHeadlessInvalidDisplaySettingsStopBeforeASession(t *testing.T) {
	run(t, func(t *T) {
		t.settings(`{'display': {'theme': 'blue'}}`)
		sessions := pathJoin(t.home, "sessions")
		r := t.barec("-p", "x")
		t.exitIs(r, 1)
		t.contains(r.err, "display.theme")
		t.expect(!pathExists(sessions), "no sessions folder")
	})
}

func TestHeadlessUnknownOption(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("--provider", "anthropic", "-p", "x")
		t.exitIs(r, 64)
		t.contains(r.err, "unrecognized arguments: --provider")
	})
}

// ---- the bash tool --------------------------------------------------------------------------------------------------

func TestHeadlessBashKillsTheWholeProcessGroupOnTimeout(t *testing.T) {
	run(t, func(t *T) {
		mark := t.path("alive")
		script := fmt.Sprintf("{'tool_calls': [['bash', {'command': '(sleep 2; touch %s) & echo started; sleep 30', "+
			"'timeout_s': 1}]]}", mark)
		srv := t.fake(script, `{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		t.eq(hlaToolResult(srv.request(1), 0), "started\n[killed after 1s timeout]")
		sleepS(1.6)
		t.expect(!pathExists(mark), "what the command left in the background was killed too")
	})
}

func TestHeadlessBashRunsInTheWorkdirWithALoginShell(t *testing.T) {
	run(t, func(t *T) {
		work := t.path("w")
		mkdirP(work, 0o755)
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'pwd; echo $0; kill -9 $$'}]]}`, `{'content': 'ok'}`)
		t.exitIs(t.barecIn(opts{cwd: work}, "-p", "do it", "--api-base", srv.base), 0)
		t.eq(hlaToolResult(srv.request(1), 0), fmt.Sprintf("%s\nbash\n[exit -9, 0.0s]", work))
	})
}

func TestHeadlessBashDefaultTimeoutFromConfig(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'sleep 20'}]]}`, `{'content': 'ok'}`)
		hlaSettingsWith(t, srv, `{'model': 'm', 'bash_timeout_s': 1}`)
		t.exitIs(t.barec("-p", "x"), 0)
		t.eq(hlaToolResult(srv.request(1), 0), "[killed after 1s timeout]")
	})
}

func TestHeadlessToolOutputLimitFromTheUserConfig(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'seq 1 30000'}]]}`, `{'content': 'ok'}`)
		hlaSettingsWith(t, srv, `{'model': 'm', 'tool_output_max_chars': 2000}`)
		t.exitIs(t.barec("-p", "x"), 0)
		t.intEq(int(jnum(hlaReadConfig(t.lastSession()), "tool_output_max_chars", 0)), 2000)
		result := hlaToolResult(srv.request(1), 0)
		t.expect(result != "" && len(result) < 3000, "the result is shortened")
	})
}

func TestHeadlessBinaryOutputReachesTheModelAsText(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'printf \'a\\377b\\n\''}]]}`, `{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		t.eq(hlaToolResult(srv.request(1), 0), "a\xef\xbf\xbdb\n[exit 0, 0.0s]")
	})
}

func TestHeadlessCommandsDoNotGetTheApiKeyVariable(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'echo ${MY_KEY:-gone} ${KEEP_ME:-gone}'}]]}`,
			`{'content': 'ok'}`)
		hlaSettingsWith(t, srv, `{'model': 'm', 'api_key_env': 'MY_KEY'}`)
		t.exitIs(t.barecIn(opts{env: []string{"MY_KEY=s3cr3t-value", "KEEP_ME=kept"}}, "-p", "x"), 0)
		t.eq(jstr(srv.headers(0), "authorization"), "Bearer s3cr3t-value")
		t.eq(hlaToolResult(srv.request(1), 0), "gone kept\n[exit 0, 0.0s]")
	})
}

// ---- the transcript the model edits ---------------------------------------------------------------------------------

// hlaEdit is the model's edit, as it would make it in the shell when its command runs: the first item and a note.
func hlaEdit(t *T) fakeFn {
	return func(k int, body any) any {
		return bashCall("f=" + t.lastSession() + "/transcript.json\n" +
			`first=$(sed -n '/^  {/,/^  }/p' "$f" | sed -n '1,/^  }/p' | sed '$s/,$//')` + "\n" +
			`printf '{"items": [\n%s,\n{"role": "user", "content": "NOTES: all I need"}]}\n' ` +
			`"$first" > "$f.new" && mv "$f.new" "$f"`)
	}
}

func TestHeadlessModelEditsItsTranscriptMidTurn(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{}`, `{'content': 'ok'}`)
		srv.on(1, hlaEdit(t))
		r := hlaOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		d := t.lastSession()
		sent := srv.request(2)
		// the turn's own call and result were appended after the edited items, then the note and the status line
		t.eq(roles(sent), "system,user,user,assistant,tool,user,user")
		t.eq(content(sent, 2), "NOTES: all I need")
		t.eq(content(sent, 5), "[harness] loaded your edited transcript.json (4 -> 2 items; the 2 items of the "+
			"current turn were appended after them).")
		t.expect(strings.HasPrefix(content(sent, 6), "[harness] turn 2 | "), "the status line is last")
		edits := t.events(r.out, "transcript_edit")
		t.require(len(edits) == 1, "one transcript_edit event")
		e := edits[0]
		t.intEq(int(jnum(e, "items_before", 0)), 4)
		t.intEq(int(jnum(e, "items_after", 0)), 2)
		t.eq(jstr(e, "when"), "mid-turn")
		t.expect(jnum(e, "bytes_before", 0) > jnum(e, "bytes_after", 0) && jnum(e, "bytes_after", 0) > 0,
			"the edit made the transcript smaller")
		t.intEq(int(jnum(e, "tail", 0)), 2)
		t.intEq(int(jnum(t.state(d), "transcript_edits", 0)), 1)
	})
}

func hlaBreakIt(t *T) fakeFn {
	return func(k int, body any) any {
		return bashCall(fmt.Sprintf("echo '{broken' > %s/transcript.json", t.lastSession()))
	}
}

func TestHeadlessEditThatIsNotJsonIsNotLoaded(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{}`, `{'content': 'ok'}`)
		srv.on(0, hlaBreakIt(t))
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		sent := srv.request(1)
		t.eq(content(sent, -2), "[harness] transcript.json was edited but could not be loaded (invalid JSON at "+
			"line 1 column 3 (char 2)); the previous transcript is used.")
		t.jsonEq(toolResults(sent), `['[exit 0, 0.0s]']`)
	})
}

func hlaEmptyIt(t *T) fakeFn {
	return func(k int, body any) any {
		return bashCall(fmt.Sprintf("echo '{}' > %s/transcript.json", t.lastSession()))
	}
}

func TestHeadlessEditWithoutAnItemsListSaysSo(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{}`, `{'content': 'ok'}`)
		srv.on(0, hlaEmptyIt(t))
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		t.eq(content(srv.request(1), -2), "[harness] transcript.json was edited but could not be loaded (it has no "+
			"\"items\" list); the previous transcript is used.")
	})
}

func TestHeadlessEditTheApiRejectsIsTakenBack(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{}`,
			`{'error': 400, 'payload': {'error': {'message': 'messages[2]: tool message without a call', `+
				`'type': 'bad'}}}`, `{'content': 'ok'}`)
		srv.on(1, hlaEdit(t))
		t.exitIs(hlaOne(t, srv, "do it"), 0)
		sent := srv.request(3)
		t.lacks(userTexts(sent), "NOTES: all I need")
		t.intEq(len(toolResults(sent)), 2) // the call that made the edit was run: it stays
		t.expect(strings.HasPrefix(hlaLastUser(sent), "[harness] the API rejected your edited transcript (HTTP 400); "+
			"the last accepted transcript was restored. Error: "), "the note: "+hlaLastUser(sent))
	})
}

// hlaReword is the person's edit between two runs: task becomes with in the first message.
func hlaReword(t *T, with string) {
	t.Helper()
	path := pathJoin(t.lastSession(), "transcript.json")
	raw := t.read(path)
	edited := strings.ReplaceAll(raw, "first task", with)
	t.require(raw != edited, "the transcript holds the first task")
	t.write(path, edited)
}

const hlaRefused = `{'error': 400, 'payload': {'error': {'message': 'messages[1]: bad', 'type': 'bad'}}}`

// The message sent on top of a refused edit is the person's, not part of the edit: the model still gets it.
func TestHeadlessAMessageSentWithARejectedEditIsKept(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'one'}`, hlaRefused, `{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "first task"), 0)
		hlaReword(t, "reworded task")
		t.exitIs(hlaOne(t, srv, "SECOND MESSAGE", "-c"), 0)
		t.contains(userTexts(srv.request(1)), "reworded task")
		sent := srv.request(2)
		texts := userTexts(sent)
		_, restored, found := strings.Cut(texts, "first task")
		t.lacks(texts, "reworded task")
		t.expect(found && strings.Contains(restored, "\n---\nSECOND MESSAGE\n---\n[harness] the API rejected your "+
			"edited "), "the message follows the restored transcript:\n"+texts)
		t.expect(strings.HasPrefix(hlaLastUser(sent), "[harness] the API rejected your edited transcript (HTTP 400)"),
			"the note: "+hlaLastUser(sent))
	})
}

// A turn that failed on something else leaves the edit undecided: both messages sent on top of it are kept.
func TestHeadlessMessagesSentBeforeAnEditIsRejectedAreAllKept(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'one'}`, `{'error': 401, 'payload': {'error': {'message': 'no'}}}`, hlaRefused,
			`{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "first task"), 0)
		hlaReword(t, "reworded task")
		t.exitIs(hlaOne(t, srv, "SECOND MESSAGE", "-c"), 1)
		t.exitIs(hlaOne(t, srv, "THIRD MESSAGE", "-c"), 0)
		t.contains(userTexts(srv.request(3)), "\n---\nSECOND MESSAGE\n---\nTHIRD MESSAGE\n---\n")
	})
}

// An accepted edit is what a later refused one goes back to, with the message sent on top of it.
func TestHeadlessARejectedEditGoesBackToTheEditAcceptedBeforeIt(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'one'}`, `{}`, hlaRefused, `{'content': 'ok'}`)
		srv.on(1, hlaEdit(t))
		t.exitIs(hlaOne(t, srv, "first task"), 0)
		hlaReword(t, "reworded task")
		t.exitIs(hlaOne(t, srv, "SECOND MESSAGE", "-c"), 0)
		texts := userTexts(srv.request(3))
		t.contains(texts, "reworded task")
		t.contains(texts, "\n---\nSECOND MESSAGE\n---\n")
		t.lacks(texts, "NOTES: all I need")
	})
}

// Results given to calls the edit left open belong to the edit, and go with it.
func TestHeadlessResultsAddedToARejectedEditGoWithIt(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{'content': 'one'}`, hlaRefused,
			`{'content': 'ok'}`)
		t.exitIs(hlaOne(t, srv, "first task"), 0)
		path := pathJoin(t.lastSession(), "transcript.json")
		data := asObj(jsonLoadFile(path))
		t.require(data != nil, "the transcript loads")
		kept := []any{}
		for _, item := range jeach(data.get("items")) {
			if jstr(item, "role") != "tool" {
				kept = append(kept, item)
			}
		}
		data.set("items", kept)
		t.expect(jsonSave(path, data, jfIndent) == nil, "the edited transcript is saved")
		t.exitIs(hlaOne(t, srv, "SECOND MESSAGE", "-c"), 0)
		t.eq(roles(srv.request(3)), "system,user,assistant,tool,user,assistant,user,user,user,user")
		t.contains(userTexts(srv.request(3)), "\n---\nSECOND MESSAGE\n---\n")
	})
}

func TestHeadlessDanglingToolCallGetsAResultWhenASessionIsRunAgain(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'content': 'ok'}`)
		h := t.makeSession(srv.base, "")
		raw := `{"items": [{"role": "user", "content": "task"}, {"role": "assistant", "content": "", "tool_calls": ` +
			`[{"id": "call_x", "type": "function", "function": {"name": "bash", "arguments": "{}"}}]}]}`
		t.write(pathJoin(h, "transcript.json"), raw)
		// as a process that stopped mid-turn left it: the transcript as saved, and the state saved with it
		t.write(pathJoin(h, "state.json"), fmt.Sprintf(`{"turn": 1, "status": "running", "transcript_items": 2, `+
			`"transcript_sha": "%s"}`, sha256Hex([]byte(raw))))
		t.intEq(t.agentRun(h, task), 0)
		sent := srv.request(0)
		t.jsonEq(toolResults(sent), `['[harness] this tool call has no result: the agent process stopped before `+
			`it returned']`)
		// a session that already has a conversation takes the task as its next message, after the note
		t.expect(strings.HasSuffix(userTexts(sent), "\n---\n[harness] 1 tool call(s) had no result because the agent "+
			"process stopped before they returned; each got an error result. Re-run them if still needed.\n---\n"+task),
			"the note, then the task:\n"+userTexts(sent))
	})
}

// ---- failures -------------------------------------------------------------------------------------------------------

func TestHeadlessServerErrorIsRetried(t *testing.T) {
	run(t, func(t *T) {
		busy := `{'error': 503, 'payload': {'error': {'message': 'loading model'}}}`
		srv := t.fake(busy, busy, `{'content': 'ok'}`)
		r := hlaOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		picked := []any{}
		for _, e := range t.events(r.out, "retry") {
			picked = append(picked, []any{jstr(e, "reason"), jnum(e, "attempt", -1), jnum(e, "max_retries", -1),
				jstr(e, "detail")})
		}
		t.jsonEq(picked, `[['HTTP 503', 1, 5, 'loading model'], ['HTTP 503', 2, 5, 'loading model']]`)
		t.intEq(srv.count(), 3)
		all := t.events(r.out, "")
		t.eq(jstr(hlaItem(all, -1), "status"), "done")
		t.intEq(int(jnum(t.state(t.lastSession()), "throttle_waits", 0)), 2)
	})
}

func TestHeadlessErrorThatCannotBeRetriedEndsTheRun(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'error': 401, 'payload': {'error': {'message': 'Invalid API key', 'code': ` +
			`'invalid_api_key'}}}`)
		r := hlaOne(t, srv, "do it")
		t.exitIs(r, 1)
		t.eq(r.out, "")
		t.intEq(srv.count(), 1)
		t.contains(r.err, "asked for an API key and none was sent (HTTP 401): Invalid API key.")
		t.eq(jstr(t.state(t.lastSession()), "status"), "error")
	})
}

func TestHeadlessUnknownModelIsExplained(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'error': 404, 'payload': {'error': {'message': 'model \'x\' not found'}}}`)
		r := hlaOne(t, srv, "do it")
		t.exitIs(r, 1)
		t.contains(r.err, "127.0.0.1 does not know the model test-model or the address (HTTP 404): model 'x' not "+
			"found.")
	})
}
