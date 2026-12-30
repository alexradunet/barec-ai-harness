// The interactive session, driven through a pseudo-terminal as a person drives it.
package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const replEnd = "\n\n> " // a finished turn: the prompt is back; read with expectBefore

// replLeave: Ctrl-D at the next prompt.
func replLeave(t *T, tm *term) {
	t.Helper()
	tm.expect("> ", 0)
	tm.send("\x04")
	t.intEq(tm.wait(0), 0)
}

// replTrustWith: $BAREC_HOME/config.json trusting folder, with the server's address.
func replTrustWith(t *T, folder string, f *fakeChat) {
	t.Helper()
	t.trust(folder, fmt.Sprintf("{'api_base': '%s'}", f.base))
}

func replIn(t *T, cwd string, env ...string) *term {
	t.Helper()
	return t.term(opts{cwd: cwd, env: env})
}

func replOscQueryCount(tm *term) int {
	return strings.Count(tm.rawText(), "\x1b]11;?\x1b\\")
}

// replAsked is the person's messages in a transcript, without harness notes, joined by "\n---\n".
func replAsked(t *T, d string) string {
	var out []string
	for _, m := range t.transcript(d) {
		c, ok := jstrOk(m, "content")
		if jstr(m, "role") == "user" && ok && !strings.HasPrefix(c, "[harness]") {
			out = append(out, c)
		}
	}
	return strings.Join(out, "\n---\n")
}

func replSaidIn(items []any) string {
	var out []string
	for _, m := range items {
		if jstr(m, "role") == "assistant" {
			out = append(out, jstr(m, "content"))
		}
	}
	return strings.Join(out, ",")
}

func replSaidByAssistant(t *T, d string) string {
	return replSaidIn(t.transcript(d))
}

func replLastUser(body any) string {
	text := ""
	for _, m := range messages(body) {
		if jstr(m, "role") == "user" {
			text = jstr(m, "content")
		}
	}
	return text
}

// replTermios is the settings of the terminal a test drives. Not through Fd(): that would change how the file is read.
func replTermios(t *T, tm *term) *unix.Termios {
	t.Helper()
	conn, err := tm.file.SyscallConn()
	t.require(err == nil, "the terminal's descriptor")
	var tio *unix.Termios
	var got error
	err = conn.Control(func(fd uintptr) { tio, got = termGet(int(fd)) })
	t.require(err == nil && got == nil, "tcgetattr")
	return tio
}

func replSetSize(t *T, tm *term, cols, rows uint16) {
	t.Helper()
	conn, err := tm.file.SyscallConn()
	t.require(err == nil, "the terminal's descriptor")
	var set error
	err = conn.Control(func(fd uintptr) {
		set = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
	})
	t.require(err == nil && set == nil, "TIOCSWINSZ")
}

func replCooked(tio *unix.Termios) bool {
	return tio.Lflag&unix.ICANON != 0 && tio.Lflag&unix.ECHO != 0
}

func TestReplAConversation(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Looking now.', 'tool_calls': [['bash', {'command': 'echo from-bash'}]]}",
			"{'content': 'It says hi.'}", "{'content': 'Second answer.'}")
		t.trust(t.tmp, fmt.Sprintf("{'api_base': '%s', 'context_window': 8192}", f.base))
		tm := replIn(t, "")
		tm.expect(fmt.Sprintf("barec %s \u00b7 test-model \u00b7 %s", barecVersion, t.tmp), 0)
		tm.expect("> ", 0)
		tm.line("/stats")
		t.contains(tm.expect("> ", 0), "The model, context and tokens are shown after each turn.")
		tm.line("what does it say?")
		shown := tm.expectBefore(replEnd, 0)
		t.contains(shown, "Looking now.")
		t.contains(shown, "$ echo from-bash")
		t.contains(shown, "  from-bash")
		t.contains(shown, "It says hi.")
		t.contains(shown, "test-model \u00b7 context 1.0K/8.2K (12%)")
		tm.expect("> ", 0)
		tm.line("and again")
		t.contains(tm.expectBefore(replEnd, 0), "Second answer.")
		tm.expect("> ", 0)
		tm.send("\x04") // Ctrl-D
		t.intEq(tm.wait(0), 0)
		d := t.lastSession()
		t.require(d != "", "a session")
		first, last := f.request(0), f.request(2)
		said := jsonLoadFile(t.rootPath("tests/golden/text.json")) // the wording recorded in tests/golden
		transcript, kept := pathJoin(d, "transcript.json"), pathJoin(d, "prompt.md")
		prompt := t.read(t.rootPath("prompt.md")) + jstr(said, "interactive_note")
		withPath := strings.ReplaceAll(prompt, "{transcript_path}", transcript)
		t.expect(!pathExists(kept), "no prompt.md") // the binary has it; a session does not keep a copy
		t.eq(content(first, 0), strings.ReplaceAll(withPath, "{image_part}", "an image_url part"))
		t.eq(content(first, 1), t.golden("context/bare.txt")+"what does it say?")
		t.eq(replLastUser(last), "and again")
		cfg, meta := asObj(jsonLoadFile(pathJoin(d, "config.json"))), t.state(d)
		t.expect(meta.get("interactive") == true, "interactive")
		t.expect(isNull(cfg.get("max_turns")), "max_turns is null")
		t.expect(cfg.get("progress_updates") == nil, "no progress_updates")
		t.eq(jstr(meta, "status"), "done")
		t.intEq(int(jnum(meta, "turn", 0)), 3)
		t.expect(strings.HasSuffix(replAsked(t, d), "what does it say?\n---\nand again"), "the questions")
		t.eq(t.names(d), "config.json, lock, log, state.json, transcript.json")
		listed := t.barec("sessions")
		t.exitIs(listed, 0)
		t.expect(strings.HasPrefix(listed.out, pathBase(d)+"  ") &&
			strings.HasSuffix(listed.out, "  what does it say?\n"), "the session listed: "+listed.out)
		t.intEq(strings.Count(listed.out, "\n"), 1) // one line
	})
}

func TestReplASmallWindowIsNotedOnceAndALargeOneNot(t *testing.T) {
	run(t, func(t *T) {
		cases := []struct {
			window string
			noted  bool
		}{{"8192", true}, {"131072", false}, {"null", false}}
		for _, c := range cases {
			f := t.fake()
			t.trust(t.tmp, fmt.Sprintf("{'api_base': '%s', 'context_window': %s}", f.base, c.window))
			tm := replIn(t, "")
			shown := tm.expect("> ", 0)
			t.expect(c.noted == strings.Contains(shown, "context window 8,192 tokens: barec is meant for 128k or more"),
				"the note for "+c.window)
			tm.send("\x04")
			t.intEq(tm.wait(0), 0)
			// said once at most: without that one note, the screen never mentions it
			rest := strings.Replace(tm.screen(), "barec is meant for 128k or more", "", 1)
			t.lacks(rest, "128k")
		}
	})
}

func TestReplFirstMessageOnTheCommandLine(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Fixed.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{}, "fix the failing test")
		tm.expect("> fix the failing test", 0)
		t.contains(tm.expectBefore(replEnd, 0), "Fixed.")
		tm.expect("> ", 0)
		tm.line("/quit")
		t.intEq(tm.wait(0), 0)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "</context>\n\nfix the failing test"), "the message")
	})
}

func TestReplTheFolderIsAskedAboutOnce(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}", "{'content': 'ok'}")
		repo := t.path("repo")
		os.MkdirAll(repo, 0o755)
		t.exitIs(t.runIn(opts{}, "git", "init", "-q", repo), 0)
		t.write(pathJoin(repo, "AGENTS.md"), "Project rules here.\n")
		there := opts{cwd: repo}
		tm := t.term(there, "--api-base", f.base)
		shown := tm.expect("[y/n] ", 0)
		t.contains(shown, "Do you trust the files in this folder?")
		t.contains(shown, repo)
		t.contains(shown, "no sandbox")
		tm.line("y")
		tm.expect("> ", 0)
		tm.line("hello")
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		t.contains(content(f.request(0), 1), "Project rules here.")
		t.jsonEq(jobj(jsonLoadFile(pathJoin(t.home, "config.json")), "projects"), fmt.Sprintf("{'%s': 'trusted'}", repo))
		again := t.term(there, "--api-base", f.base)
		t.lacks(again.expect("> ", 0), "Do you trust")
		again.send("\x04")
		t.intEq(again.wait(0), 0)
	})
}

func TestReplSayingNoKeepsTheInstructionsOut(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		t.write(t.path("AGENTS.md"), "Project rules here.\n")
		tm := t.term(opts{}, "--api-base", f.base)
		tm.expect("[y/n] ", 0)
		tm.line("n")
		tm.expect("> ", 0)
		tm.line("hello")
		tm.expectBefore(replEnd, 0)
		t.lacks(content(f.request(0), 1), "Project rules here.")
		t.jsonEq(jobj(jsonLoadFile(pathJoin(t.home, "config.json")), "projects"),
			fmt.Sprintf("{'%s': 'untrusted'}", t.tmp))
		tm.line("/status")
		t.contains(tm.expect("now  ", 0), "(not trusted: its AGENTS.md and skills are left out)")
	})
}

func TestReplBackingOutOfTheQuestionStartsNothing(t *testing.T) {
	run(t, func(t *T) {
		tm := replIn(t, "")
		tm.expect("[y/n] ", 0)
		tm.send("\x04")
		t.intEq(tm.wait(0), 0)
		t.expect(t.lastSession() == "", "no session")
	})
}

func TestReplCtrlCStopsTheTurnAndTheSessionGoesOn(t *testing.T) {
	run(t, func(t *T) {
		pid := t.path("pid")
		f := t.fake(fmt.Sprintf("{'tool_calls': [['bash', {'command': 'echo $$ > %s; sleep 60'}]]}", pid),
			"{'content': 'Understood.'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("run it")
		tm.expect("$ echo $$", 0)
		for deadline := monoS() + 10; !pathExists(pid) && monoS() < deadline; {
			sleepS(0.05)
		}
		tm.send("\x03")
		tm.expect("Interrupted \u00b7 tell the model what to do instead", 0)
		tm.expect("> ", 0)
		tm.line("never mind")
		t.contains(tm.expectBefore(replEnd, 0), "Understood.")
		sent := f.request(1)
		t.jsonEq(message(sent, 3), "{'role': 'tool', 'tool_call_id': 'call_0_0', 'content': '[interrupted by the "+
			"user before this finished]'}")
		t.eq(content(sent, 4), "[harness] the user interrupted your previous turn.")
		t.eq(content(sent, 5), "never mind")
		replLeave(t, tm)
	})
}

func TestReplATurnThatCannotBeSavedStopsAndTheSessionSaysSo(t *testing.T) {
	run(t, func(t *T) {
		if os.Geteuid() == 0 { // root can write into a read-only folder
			return
		}
		second := t.path("second")
		f := t.fake(fmt.Sprintf("{'tool_calls': [['bash', {'command': 'chmod 555 \\\"%s\\\"/sessions/*'}], "+
			"['bash', {'command': 'touch %s'}]]}", t.home, second), "{'content': 'never'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("go")
		shown := tm.expectBefore(replEnd, 0)
		d := t.lastSession()
		os.Chmod(d, 0o755)
		t.contains(shown, "error: cannot write")
		t.contains(shown, "The command ran, but its result could not be saved")
		t.intEq(f.count(), 1)
		t.expect(!pathExists(second), "the second command did not run")
		replLeave(t, tm)
	})
}

func TestReplCtrlCAtThePromptClearsTheLine(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.send("half a thought")
		tm.expect("half a thought", 0)
		tm.send("\x03")
		tm.expect("^C", 0)
		tm.expect("> ", 0)
		tm.send("\x03")
		tm.expect("(Ctrl-D or /quit leaves)", 0)
		tm.expect("> ", 0)
		tm.line("whole thought")
		tm.expectBefore(replEnd, 0)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "\n\nwhole thought"), "only the whole thought is sent")
		replLeave(t, tm)
	})
}

func TestReplLinesTypedWhileTheModelWorksAreReadWhenItIsDone(t *testing.T) {
	run(t, func(t *T) {
		// Typed ahead, as in a shell: the terminal keeps the lines, and the prompt reads them in order after the turn.
		f := t.fake("{'tool_calls': [['bash', {'command': 'sleep 1.5; echo slept'}]]}", "{'content': 'First.'}",
			"{'content': 'Second.'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		replSetSize(t, tm, 40, 12)
		tm.expect("> ", 0)
		tm.line("start")
		tm.expect("$ sleep 1.5", 0)
		typed := " /not-a-command but a message long enough to wrap across the " +
			"terminal and keep its wrap-suffix"
		tm.line("/status")
		tm.line(typed)
		before := tm.expect("First.", 0)
		t.lacks(before, "/status") // kernel echo cannot collide with the response
		t.lacks(before, "wrap-suffix")
		after := tm.expect("Second.", 0) // the editor shows the buffered lines when it reads them
		t.contains(after, "session  ")
		t.contains(after, "wrap-suffix")
		t.intEq(f.count(), 3)
		t.eq(replLastUser(f.request(2)), typed[1:])
		questions := replAsked(t, t.lastSession())
		t.expect(strings.HasSuffix(questions, "start\n---\n/not-a-command but a message long enough to wrap across "+
			"the terminal and keep its wrap-suffix"), "the questions: "+questions)
		t.intEq(strings.Count(questions, "\n---\n"), 1) // two messages
		replLeave(t, tm)
	})
}

func TestReplCtrlDTypedWhileTheModelWorksIsNotPartOfTheNextLine(t *testing.T) {
	run(t, func(t *T) {
		// Not in the C tests: the cooked terminal hands a Ctrl-D typed during a turn to the prompt as a NUL, which
		// GNU readline ignored. In the line it would reach the model, and keep the next Ctrl-D from leaving.
		f := t.fake("{'tool_calls': [['bash', {'command': 'sleep 1; echo slept'}]]}", "{'content': 'First.'}",
			"{'content': 'Second.'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("start")
		tm.expect("$ sleep 1", 0)
		tm.send("\x04")
		tm.expect("First.", 0)
		tm.expect("> ", 0)
		tm.line("next")
		tm.expect("Second.", 0)
		t.eq(replLastUser(f.request(2)), "next")
		replLeave(t, tm)
	})
}

func TestReplCommandsAboutTheSession(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}", "{'content': 'again'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("/help")
		shown := tm.expect("Ctrl-D leaves", 0)
		for _, name := range []string{"/fork", "/edit", "/new", "/resume", "/rename", "/status", "/help", "/quit"} {
			t.contains(shown, "  "+name+" ")
		}
		for _, absent := range []string{"/model", "/effort", "/export", "!command"} {
			t.lacks(shown, absent)
		}
		tm.line("hello")
		tm.expectBefore(replEnd, 0)
		d := t.lastSession()
		tm.line("/status")
		shown = tm.expect("session in", 0)
		t.contains(shown, "session  "+d)
		t.contains(shown, "folder   "+t.tmp+"\n")
		t.contains(shown, "server   "+f.base)
		t.contains(shown, "key      none")
		tm.line("again")
		tm.expectBefore(replEnd, 0)
		tm.line("/rename a better name")
		tm.expect("Renamed to a better name", 0)
		t.eq(jstr(t.state(d), "title"), "a better name")
		tm.line("/rename")
		tm.expect("/rename needs the title", 0)
		for _, gone := range []string{"/usage", "/skills", "/context", "/exit", "/clear", "/branch", "/model",
			"/effort", "/export"} {
			tm.line(gone)
			tm.expect(fmt.Sprintf("No command %s (/help lists them", gone), 0)
		}
		tm.line("/quit")
		t.intEq(tm.wait(0), 0)
		t.intEq(f.count(), 2)
	})
}

func TestReplNewResumeAndFork(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}", "{'content': 'three'}", "{'content': 'four'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("first session")
		tm.expectBefore(replEnd, 0)
		sleepS(1.1) // session ids have one-second stamps
		tm.line("/new")
		tm.expect("/help lists the commands", 0)
		tm.expect("> ", 0)
		tm.line("second session")
		tm.expectBefore(replEnd, 0)
		dirs := t.sessions()
		t.require(len(dirs) == 2, "two sessions")
		old := dirs[0]
		t.lacks(dump(f.request(1)), "first session")
		tm.line("/resume")
		shown := tm.expect("/resume N switches to one", 0)
		t.contains(shown, "  1  ")
		t.contains(shown, "second session  (this one)")
		t.contains(shown, "  2  ")
		t.contains(shown, "first session")
		tm.line("/resume 2")
		tm.expect(fmt.Sprintf("resumed %s (3 items): first session", pathBase(old)), 0)
		tm.expect("> ", 0)
		tm.line("back here")
		tm.expectBefore(replEnd, 0)
		t.eq(replSaidIn(messages(f.request(2))), "one")
		t.eq(replLastUser(f.request(2)), "back here")
		sleepS(1.1)
		tm.line("/fork")
		tm.expect(fmt.Sprintf("Forked %s into ", pathBase(old)), 0)
		tm.expect("> ", 0)
		tm.line("in the copy")
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		copied := t.lastSession()
		t.require(copied != old && copied != dirs[1], "a third session")
		t.eq(jstr(t.state(copied), "title"), "first session (branch)")
		t.eq(replSaidByAssistant(t, copied), "one,three,four")
		t.eq(replSaidByAssistant(t, old), "one,three")
	})
}

func TestReplContinueAndResumeFlags(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}", "{'content': 'three'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{}, "hello")
		tm.expect("> hello", 0)
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		d := t.lastSession()
		tm = t.term(opts{}, "-c")
		tm.expect(fmt.Sprintf("resumed %s (3 items): hello", pathBase(d)), 0)
		tm.expect("> ", 0)
		tm.line("more")
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		t.eq(replLastUser(f.request(1)), "more")
		t.intEq(len(t.sessions()), 1)
		sleepS(1.1)
		tm = t.term(opts{}, "--resume", pathBase(d), "--fork", "--api-base", t.closedBase())
		shown := tm.expect("> ", 0)
		t.contains(shown, fmt.Sprintf("Forked %s into ", pathBase(d)))
		t.contains(shown, "Ignored for a resumed session: --api-base.")
		tm.line("in a copy")
		t.contains(tm.expectBefore(replEnd, 0), "three")
		replLeave(t, tm)
		t.intEq(len(t.sessions()), 2)
		missing := t.term(opts{}, "--resume", "nope")
		t.intEq(missing.wait(0), 64)
		t.contains(missing.screen(), "No single session matches 'nope'.")
	})
}

func TestReplMessagesThatAreCommandsAndLinesThatAreNot(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("/review the parser")
		tm.expect("No command /review (/help lists them; start the line with a space to send it as a message).", 0)
		tm.line("!rm -rf build") // the retired shortcut is not handed to the model to run
		tm.expect("No ! shortcut: run commands in your own shell", 0)
		tm.expect("> ", 0)
		tm.line(" /status is what I typed")
		tm.expectBefore(replEnd, 0)
		t.intEq(f.count(), 1)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "</context>\n\n/status is what I typed"), "the message")
		replLeave(t, tm)
	})
}

func TestReplEditCommandOpensTheTranscriptInTheEditor(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'A long answer.'}", "{'content': 'ok'}")
		replTrustWith(t, t.tmp, f)
		// shortens the answer in place, as a person would in an editor
		t.stub(t.tmp, "editor.sh", "sed 's/\"A long answer\\.\"/\"Short.\"/' \"$1\" > \"$1.new\" && cat \"$1.new\" > "+
			"\"$1\" && rm \"$1.new\"")
		tm := replIn(t, "", "EDITOR="+t.path("editor.sh"))
		tm.expect("> ", 0)
		tm.line("hello")
		tm.expectBefore(replEnd, 0)
		tm.line("/edit")
		tm.expect("an edited transcript is loaded with your next message", 0)
		tm.expect("> ", 0)
		tm.line("go on")
		t.contains(tm.expectBefore(replEnd, 0), "context edited: ")
		sent := f.request(1)
		t.jsonEq(message(sent, 2), "{'role': 'assistant', 'content': 'Short.'}")
		t.eq(content(sent, -2), "[harness] loaded your edited transcript.json (3 -> 3 items).")
		t.eq(content(sent, -1), "go on")
		replLeave(t, tm)
	})
}

func TestReplAnErrorIsSaidAndTheSessionStays(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'error': 404, 'payload': {'error': {'message': 'no such model'}}}", "{'content': 'better'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("hello")
		tm.expect("error: 127.0.0.1 does not know the model test-model or the address (HTTP 404): no such model.", 0)
		tm.expect("> ", 0)
		tm.line("again")
		t.contains(tm.expectBefore(replEnd, 0), "better")
		replLeave(t, tm)
	})
}

func TestReplNeedsATerminal(t *testing.T) {
	run(t, func(t *T) {
		r := t.barecIn(opts{input: in("hello\n")})
		t.exitIs(r, 64)
		t.eq(r.err, "The interactive session needs a terminal; use `barec -p \"<task>\"` for scripts.\n")
	})
}

func TestReplAnOpenSessionHasOneOwnerEvenWhileItWaitsAtThePrompt(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}", "{'content': 'three'}")
		replTrustWith(t, t.tmp, f)
		a := t.term(opts{}, "first")
		a.expect("> first", 0)
		a.expectBefore(replEnd, 0)
		a.expect("> ", 0) // idle, and still holding the session
		d := t.lastSession()
		b := t.term(opts{}, "--resume", pathBase(d))
		t.intEq(b.wait(0), 75)
		t.contains(b.screen(), fmt.Sprintf("session %s is open in another barec; close it there first", pathBase(d)))
		busy := t.barec("-p", "more", "-c")
		t.exitIs(busy, 75)
		t.contains(busy.err, fmt.Sprintf("session %s is open in another barec", pathBase(d)))
		t.intEq(f.count(), 1)
		t.intEq(t.barec("sessions", "rm", pathBase(d), "-y").status, 75)
		t.expect(isDir(d), "the session is still there")
		a.line("/rename shared title")
		a.expect("Renamed to shared title", 0)
		t.eq(jstr(t.state(d), "title"), "shared title")
		t.intEq(int(jnum(t.state(d), "turn", 0)), 1)
		a.expect("> ", 0) // the command's own prompt: the next one is then the turn's, where Ctrl-D leaves
		a.line("second")
		a.expectBefore(replEnd, 0)
		replLeave(t, a)
		t.exitIs(t.barec("-p", "third", "-c"), 0) // closed: free for the next one
		t.intEq(f.count(), 3)
	})
}

func TestReplSwitchingToASessionThatIsOpenElsewhereKeepsThisOne(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}", "{'content': 'two'}", "{'content': 'three'}")
		replTrustWith(t, t.tmp, f)
		a := t.term(opts{}, "first")
		a.expect("> first", 0)
		a.expectBefore(replEnd, 0)
		sleepS(1.1) // session ids have one-second stamps
		b := t.term(opts{}, "second")
		b.expect("> second", 0)
		b.expectBefore(replEnd, 0)
		dirs := t.sessions()
		t.require(len(dirs) == 2, "two sessions")
		first := dirs[0] // the older one is a's
		b.line("/resume " + pathBase(first))
		b.expect(fmt.Sprintf("session %s is open in another barec; close it there first", pathBase(first)), 0)
		b.expect("> ", 0)
		b.line("still here")
		b.expectBefore(replEnd, 0)
		t.eq(replLastUser(f.request(2)), "still here")
		t.lacks(dump(f.request(2)), "first")
		replLeave(t, a)
		replLeave(t, b)
	})
}

func TestReplALongTurnEndsWithoutABell(t *testing.T) {
	run(t, func(t *T) {
		// The terminal is left alone; a notification is a wrapper's job (`barec; printf '\a'`).
		f := t.fake("{}")
		f.on(0, func(int, any) any {
			sleepS(1.5)
			return J("{'content': 'ok'}")
		})
		t.trust(t.tmp, fmt.Sprintf("{'api_base': '%s', 'notify': 'bell'}", f.base))
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("go")
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		t.lacks(tm.rawText(), "\a")
	})
}

func TestReplTabCompletesAFolderWithASlashAndNoSpace(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		replTrustWith(t, t.tmp, f)
		t.write(t.path("docsdir/a.md"), "x")
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.send("read @docsd\tZ\n")
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "read @docsdir/Z"), "the folder completed: "+
			content(f.request(0), 1))
	})
}

func TestReplTabCompletesAnAtPath(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'ok'}")
		replTrustWith(t, t.tmp, f)
		t.write(t.path("docs/unique_notes.md"), "x")
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.send("read @docs/uniq\t")
		tm.expect("@docs/unique_notes.md", 0)
		tm.send("\n")
		tm.expectBefore(replEnd, 0)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "read @docs/unique_notes.md"), "the path completed: "+
			content(f.request(0), 1))
		replLeave(t, tm)
	})
}

func TestReplResumingASessionOfAnotherFolderMovesThere(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}")
		a, b := t.path("a"), t.path("b")
		os.MkdirAll(a, 0o755)
		os.MkdirAll(b, 0o755)
		t.settings(fmt.Sprintf("{'api_base': '%s', 'projects': {'%s': 'trusted', '%s': 'trusted'}}", f.base, a, b))
		tm := t.term(opts{cwd: a}, "hello")
		tm.expect("> hello", 0)
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		d := t.lastSession()
		tm = t.term(opts{cwd: b})
		tm.expect("> ", 0)
		tm.line("/resume " + pathBase(d))
		shown := tm.expect("resumed "+pathBase(d), 0)
		t.contains(shown, fmt.Sprintf("This session works in %s: commands and @ files are from there now.", a))
		replLeave(t, tm)
	})
}

func TestReplStartingWithASessionOfAnotherFolderMovesThere(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'one'}")
		a, b := t.path("a"), t.path("b")
		os.MkdirAll(b, 0o755)
		t.write(pathJoin(a, "only-in-a.txt"), "")
		t.settings(fmt.Sprintf("{'api_base': '%s', 'projects': {'%s': 'trusted', '%s': 'trusted'}}", f.base, a, b))
		tm := t.term(opts{cwd: a}, "hello")
		tm.expect("> hello", 0)
		tm.expectBefore(replEnd, 0)
		replLeave(t, tm)
		d := t.lastSession()
		tm = t.term(opts{cwd: b}, "--resume", pathBase(d))
		shown := tm.expect("resumed ", 0)
		t.contains(shown, fmt.Sprintf("This session works in %s: commands and @ files are from there now.", a))
		tm.expect("> ", 0)
		tm.line("/status")
		tm.expect("folder   "+a+"\n", 0)
		tm.expect("> ", 0)
		tm.send("@only\t")
		tm.expect("@only-in-a.txt", 0)
		tm.send("\x15") // Ctrl-U: an empty line again, for Ctrl-D
		tm.send("\x04")
		t.intEq(tm.wait(0), 0)
	})
}

func TestReplCtrlCAtTheTrustQuestionLeaves(t *testing.T) {
	run(t, func(t *T) {
		tm := replIn(t, "")
		tm.expect("[y/n] ", 0)
		tm.send("y\x03")
		t.intEq(tm.wait(0), 130)
		t.expect(t.lastSession() == "", "no session")
		t.expect(!pathExists(pathJoin(t.home, "config.json")), "no config") // nothing answered, nothing saved
	})
}

func TestReplASignalThatEndsBarecGivesTheTerminalBack(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake()
		replTrustWith(t, t.tmp, f)
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
			tm := replIn(t, "")
			tm.expect("> ", 0)
			t.expect(replTermios(t, tm).Lflag&unix.ICANON == 0, "the editor reads key by key")
			syscall.Kill(tm.pid(), sig)
			t.intEq(tm.wait(0), 128+int(sig))
			t.expect(replCooked(replTermios(t, tm)), "the terminal is as it was")
		}
	})
}

func TestReplAForkThatFailsSaysSo(t *testing.T) {
	run(t, func(t *T) {
		t.write(pathJoin(t.home, "sessions/20200101-000000-abcdef/journal.jsonl"), "")
		tm := t.term(opts{}, "--resume", "20200101-000000-abcdef", "--fork")
		t.intEq(tm.wait(0), 1)
		t.contains(tm.screen(), "Could not fork session 20200101-000000-abcdef: session 20200101-000000-abcdef was "+
			"written by")
	})
}

func TestReplThinkingAndCommandOutputCanBeHidden(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'reasoning': 'pondering-it', 'content': 'Shown.', 'tool_calls': [['bash', {'command': "+
			"'echo from-bash'}]]}", "{'content': 'One.'}",
			"{'reasoning': 'pondering-again', 'content': 'Two.', 'tool_calls': [['bash', {'command': "+
				"'echo again-bash'}]]}", "{'content': 'Three.'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("first")
		shown := tm.expectBefore(replEnd, 0)
		t.contains(shown, "pondering-it")
		t.contains(shown, "  from-bash")
		tm.expect("> ", 0)
		tm.line("/thinking off")
		t.contains(tm.expect("> ", 0), "Thinking is hidden.")
		tm.line("/tools brief")
		t.contains(tm.expect("> ", 0), "Commands: brief shows only the command.")
		tm.line("second")
		shown = tm.expectBefore(replEnd, 0)
		t.lacks(shown, "pondering-again")
		t.contains(shown, "Two.")
		t.contains(shown, "$ echo again-bash")
		t.lacks(shown, "  again-bash")
		t.contains(shown, "2 lines of output")
		tm.expect("> ", 0)
		tm.line("/tools loud")
		t.contains(tm.expect("> ", 0), "/tools takes brief, tail or full")
		tm.send("\x04")
		t.intEq(tm.wait(0), 0)
	})
}

func TestReplAColorTerminalKeepsTheConversationAtTheMargin(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'reasoning': 'Thinking clearly.', 'content': 'Ok.', 'tool_calls': "+
			"[['bash', {'command': 'echo from-bash'}]]}", "{'content': 'Done.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: []string{"TERM=xterm-256color"}}, "hello there")
		shown := tm.expect("Done.", 0)
		t.contains(shown, "> hello there")
		t.contains(shown, "Thinking clearly.")
		t.contains(shown, "\n\nOk.")
		t.contains(shown, "[bash] echo from-bash")
		t.contains(shown, "  from-bash")
		t.contains(shown, "  [exit 0")
		// no decorative role rails or rules
		for _, rail := range []string{"\u258c", "\u250a", "\u2502", "\u250c", "\u2514", "\u276f", "\u2500"} {
			t.lacks(shown, rail)
		}
		tm.expect("> ", 0)
		tm.send("\x04")
		t.intEq(tm.wait(0), 0)
		t.contains(tm.screen(), "> ")
		// what was written: the screen no longer has a line that was erased
		t.contains(tm.rawText(), "working\u2026")
		t.contains(tm.rawText(), "running\u2026")
	})
}

var replColor = []string{"TERM=xterm-256color"}

const replOscQuery = "\x1b]11;?\x1b\\"

func TestReplOsc11LightReplySelectsTheLightPalette(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:ffff/")
		sleepS(0.03) // a reply split across terminal reads
		tm.send("ffff/ffff\x1b\\")
		tm.expect("> ", 2)
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[0;38;5;25mOk.")
		t.intEq(replOscQueryCount(tm), 1)
		replLeave(t, tm)
		t.expect(replCooked(replTermios(t, tm)), "the terminal is as it was")
	})
}

func TestReplOsc11DarkBelReplySelectsTheDarkPalette(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:00/00/00\a")
		tm.expect("> ", 2)
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[0;38;5;75mOk.")
		replLeave(t, tm)
	})
}

func TestReplOsc11TimeoutFallsBackToColorfgbg(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: []string{"TERM=xterm-256color", "COLORFGBG=0;15"}})
		tm.expect("> ", 2) // no answer: the short query times out
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[0;38;5;25mOk.")
		t.intEq(replOscQueryCount(tm), 1)
		replLeave(t, tm)
	})
}

func TestReplLateOsc11ReplyIsFilteredBeforeReadline(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expect("> ", 2) // let the initial query time out
		tm.send("\x1b]11;rgb:ffff/ffff/ffff\a")
		tm.send("hello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "hello"), "hello was sent")
		t.lacks(tm.screen(), "rgb:")
		replLeave(t, tm)
	})
}

func TestReplFragmentedLateOsc11ReplyIsFiltered(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:ffff/")
		sleepS(0.25) // the probe deadline passes with a partial reply
		tm.expect("> ", 2)
		tm.send("ffff/ffff\a")
		tm.send("hello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "hello"), "hello was sent")
		t.lacks(tm.screen(), "rgb:")
		replLeave(t, tm)
	})
}

func TestReplHeldOscFragmentPreservesOrdinaryInput(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:")
		sleepS(0.25)
		tm.expect("> ", 2)
		tm.send("hello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "hello"), "hello was sent")
		t.lacks(tm.screen(), "11;rgb:")
		replLeave(t, tm)
	})
}

func TestReplHeldOscFragmentPreservesEscapeKeys(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:")
		sleepS(0.25)
		tm.expect("> ", 2)
		tm.send("\x1b[A")
		tm.send("hello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "hello"), "hello was sent")
		t.lacks(tm.screen(), "[Ahello")
		replLeave(t, tm)
	})
}

func TestReplHeldOscFragmentFiltersANewCompleteReply(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:")
		sleepS(0.25)
		tm.expect("> ", 2)
		tm.send("\x1b]11;rgb:ffff/ffff/ffff\ahello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "hello"), "hello was sent")
		t.lacks(tm.screen(), "rgb:")
		replLeave(t, tm)
	})
}

func TestReplHeldOscFragmentPreservesHexLikeInputBeforeEscape(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:")
		sleepS(0.25)
		tm.expect("> ", 2)
		tm.send("ab\x1b[A")
		tm.send("hello\n")
		tm.expect("Ok.", 2)
		t.expect(strings.HasSuffix(content(f.request(0), 1), "abhello"), "abhello was sent")
		t.lacks(tm.screen(), "[A")
		replLeave(t, tm)
	})
}

func TestReplOsc11MalformedReplyUsesTheFallbackWithoutEcho(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: []string{"TERM=xterm-256color", "COLORFGBG=0;15"}})
		tm.expectRaw(replOscQuery, 2)
		tm.send("\x1b]11;rgb:00000/0/0\a")
		tm.expect("> ", 2)
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[0;38;5;25mOk.")
		t.lacks(tm.screen(), "00000")
		replLeave(t, tm)
	})
}

func TestReplAnExplicitThemeSkipsTheQuery(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		t.trust(t.tmp, fmt.Sprintf("{'api_base': '%s', 'display': {'theme': 'dark', 'colors': {'reply': '35'}}}",
			f.base))
		tm := t.term(opts{env: []string{"TERM=xterm-256color", "COLORFGBG=0;15"}})
		tm.expect("> ", 2)
		t.intEq(replOscQueryCount(tm), 0)
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[0;35mOk.")
		replLeave(t, tm)
	})
}

func TestReplDisplayDefaultsAndUserOverridesReachTheRenderer(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'tool_calls': [['bash', {'command': 'true'}]]}", "{'content': 'Ok.'}")
		defaults := t.path("display-defaults.json")
		t.write(defaults, "{\"theme\":\"dark\",\"colors\":{\"reply\":\"31\",\"tool\":\"32\"}}")
		t.trust(t.tmp, fmt.Sprintf("{'api_base': '%s', 'display': {'colors': {'reply': '35'}}}", f.base))
		tm := t.term(opts{env: []string{"TERM=xterm-256color", "BAREC_DISPLAY_DEFAULTS=" + defaults}})
		tm.expect("> ", 2)
		t.intEq(replOscQueryCount(tm), 0) // the inherited explicit dark theme skips OSC
		tm.line("hello")
		tm.expect("Ok.", 2)
		t.contains(tm.rawText(), "\033[1;32m[bash]") // tool inherits the default
		t.contains(tm.rawText(), "\033[0;35mOk.")    // reply wins in user JSON
		replLeave(t, tm)
	})
}

func TestReplInputDuringTheQueryIsReplayedToReadline(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': 'Ok.'}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{env: replColor})
		tm.expectRaw(replOscQuery, 2)
		tm.send("hello\n") // no OSC answer: the first byte aborts the probe
		tm.expect("Ok.", 2)
		t.contains(content(f.request(0), 1), "hello")
		t.intEq(replOscQueryCount(tm), 1)
		replLeave(t, tm)
	})
}

func TestReplAnErrorAndATitleDoNotDriveTheTerminal(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'error': 400, 'payload': {'error': {'message': 'no\\u001b]52;c;x\\u0007pe'}}}")
		replTrustWith(t, t.tmp, f)
		tm := t.term(opts{}, "hi\x1b]52;c;x\a there")
		tm.expect("> hi there", 0)
		tm.expect("nope", 0)
		replLeave(t, tm)
		t.lacks(tm.rawText(), "\x1b]52")
		tm = t.term(opts{}, "-c")
		tm.expect("hi there", 0)
		replLeave(t, tm)
		t.lacks(tm.rawText(), "\x1b]52")
	})
}

func TestReplRepliesAreFormattedUnlessMarkdownIsOff(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake("{'content': '**Bold** reply\\n\\n- item'}", "{'content': '**Raw** reply'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		tm.line("first")
		shown := tm.expectBefore(replEnd, 0)
		t.contains(shown, "Bold reply\n\n\u2022 item")
		t.lacks(shown, "**")
		tm.expect("> ", 0)
		tm.line("/markdown")
		t.contains(tm.expect("> ", 0), "Replies are shown as the model wrote them.")
		tm.line("second")
		t.contains(tm.expectBefore(replEnd, 0), "**Raw** reply")
		tm.expect("> ", 0)
		tm.line("/markdown on")
		t.contains(tm.expect("> ", 0), "Replies are shown formatted from their Markdown.")
		tm.line("/markdown loud")
		t.contains(tm.expect("> ", 0), "/markdown takes on, off or nothing (to switch)")
		tm.send("\x04")
		t.intEq(tm.wait(0), 0)
	})
}

// ---- ported from hax: a command and the terminal ----

func TestReplACommandThatAsksTheTerminalGetsNoAnswerAndEnds(t *testing.T) {
	run(t, func(t *T) {
		// ssh and sudo read a password from /dev/tty: on barec's own terminal that would take the person's typing, or
		// stop the command until its time is up
		f := t.fake("{'tool_calls': [['bash', {'command': 'cat; cat /dev/tty; echo ended'}]]}", "{'content': 'ok'}")
		replTrustWith(t, t.tmp, f)
		tm := replIn(t, "")
		tm.expect("> ", 0)
		began := monoS()
		tm.line("go")
		tm.expectBefore(replEnd, 0)
		t.expect(monoS()-began < 15, "the command ended soon")
		told := dump(f.request(1))
		t.contains(told, "/dev/tty")
		t.contains(told, "ended\\n[exit 0")
		replLeave(t, tm)
	})
}
