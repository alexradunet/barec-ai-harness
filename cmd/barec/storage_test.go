// What barec keeps on disk survives a crash mid-write, a symlinked config and odd input.
package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// ---- files replaced whole -------------------------------------------------------------------------------------------

func TestStorageASettingIsSavedThroughALinkedConfigAndKeepsItsMode(t *testing.T) {
	run(t, func(t *T) {
		kept, dotfiles := t.path("dotfiles/barec.json"), t.path("dotfiles")
		link := pathJoin(t.home, "config.json")
		t.write(kept, `{"notify": "none"}`)
		os.Chmod(kept, 0o640)
		mkdirP(t.home, 0o700)
		t.require(os.Symlink(kept, link) == nil, "the link is made")
		t.require(saveSetting("model", "qwen3") == nil, "the setting is saved")
		st, err := os.Lstat(link)
		t.expect(err == nil && st.Mode()&os.ModeSymlink != 0, "config.json is still a link")
		t.jsonEq(jsonLoadFile(kept), "{'notify': 'none', 'model': 'qwen3'}")
		st, err = os.Stat(kept)
		t.require(err == nil, "the file it points to is there")
		t.intEq(int(st.Mode().Perm()), 0o640)
		t.eq(t.names(dotfiles), "barec.json")
	})
}

func TestStorageTwoFoldersTrustedAtOnceAreBothKept(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake()
		path := pathJoin(t.home, "config.json")
		t.write(path, jsonDump(J(fmt.Sprintf("{'api_base': '%s'}", f.base)), 0))
		// a slow git widens the window between reading config.json and writing it back
		slow := t.path("bin")
		t.stub(slow, "git", fmt.Sprintf("sleep 0.3\nexec \"%s\" \"$@\"", which("git")))
		env := fmt.Sprintf("PATH=%s:%s", slow, os.Getenv("PATH"))
		folders := []string{t.path("a"), t.path("b")}
		var terms []*term
		for _, folder := range folders {
			mkdirP(folder, 0o755)
			terms = append(terms, t.term(opts{cwd: folder, env: []string{env}}))
		}
		for _, tm := range terms {
			tm.expect("[y/n] ", 0)
		}
		for _, tm := range terms {
			tm.line("y")
		}
		for _, tm := range terms {
			tm.expect("> ", 0)
		}
		t.jsonEq(jobj(jsonLoadFile(path), "projects"),
			fmt.Sprintf("{'%s': 'trusted', '%s': 'trusted'}", folders[0], folders[1]))
	})
}

// ---- the person's config.json ---------------------------------------------------------------------------------------

func TestStorageASettingOfTheWrongTypeStopsBeforeASession(t *testing.T) {
	run(t, func(t *T) {
		bad := []struct{ json, want string }{
			{"{'bash_timeout_s': '120'}", `config.json: "bash_timeout_s" must be a number.`},
			{"{'model': 7}", `config.json: "model" must be a string.`},
			{"{'reasoning_effort': false}", `config.json: "reasoning_effort" must be a string.`},
			{"{'show_thinking': 'no'}", `config.json: "show_thinking" must be true or false.`},
		}
		sessions, path := pathJoin(t.home, "sessions"), pathJoin(t.home, "config.json")
		for _, b := range bad {
			t.settings(b.json)
			r := t.barec("-p", "x", "--api-base", "http://127.0.0.1:9/v1")
			t.exitIs(r, 1)
			t.contains(r.err, b.want)
			t.expect(!pathExists(sessions), "no session was made")
		}
		before := t.read(path)
		t.expect(saveSetting("model", "x") != nil, "a setting is not saved into a file that cannot be used")
		t.eq(t.read(path), before) // like a file that is not JSON: never written over
	})
}

func TestStorageNullAndSettingsWithoutATypeAreAccepted(t *testing.T) {
	run(t, func(t *T) {
		t.settings("{'model': null, 'bash_timeout_s': null, 'show_thinking': null, 'send_reasoning': true, " +
			"'request_extra': {'temperature': 0.6}, 'max_retries': 2, 'notify': 3}")
		settings, err := readSettings()
		t.expect(settings != nil, "the settings are read")
		t.expect(err == nil, "without an error")
	})
}

func TestStorageTextAfterTheSettingsObjectIsAnError(t *testing.T) {
	run(t, func(t *T) {
		t.write(pathJoin(t.home, "config.json"), "{\"model\": \"a\"}\n{\"model\": \"b\"}\n")
		settings, err := readSettings()
		t.expect(settings == nil, "no settings")
		t.require(err != nil, "an error says why")
		t.contains(err.Error(), "is not valid JSON (line 2, column 1)")
	})
}

func TestStorageTheDisplayKeyIsMatchedExactlyLikeEveryOther(t *testing.T) {
	run(t, func(t *T) {
		display, err := displayConfigLoad(asObj(J("{'Display': {'theme': 'dark'}}")))
		t.require(err == nil, "the display settings load")
		t.intEq(display.theme, displayThemeAuto)
	})
}

// ---- sessions -------------------------------------------------------------------------------------------------------

func TestStorageASessionThatCannotBeWrittenRunsNothing(t *testing.T) {
	run(t, func(t *T) {
		if os.Geteuid() == 0 { // root can write into a read-only folder
			return
		}
		f := t.fake(`{'content': 'ok'}`)
		sessions := pathJoin(t.home, "sessions")
		mkdirP(sessions, 0o755)
		os.Chmod(sessions, 0o555)
		r := t.barec("-p", "go", "--api-base", f.base)
		os.Chmod(sessions, 0o755)
		t.exitIs(r, 1)
		t.contains(r.err, "barec: cannot write")
		t.intEq(f.count(), 0)
	})
}

// A process per question adds up: a session start asks where the repository begins from half a dozen places.
func TestStorageStartingASessionAsksGitOnce(t *testing.T) {
	run(t, func(t *T) {
		work, stubs, log, git := t.path("work"), t.path("bin"), t.path("git.log"), which("git")
		mkdirP(work, 0o755)
		t.require(t.runIn(opts{}, git, "init", "-q", work).status == 0, "git init")
		t.stub(stubs, "git", fmt.Sprintf("echo asked >> '%s'\nexec \"%s\" \"$@\"", log, git))
		env := fmt.Sprintf("PATH=%s:%s", stubs, os.Getenv("PATH"))
		f := t.fake(`{'content': 'ok'}`)
		t.trust(work, "")
		t.exitIs(t.barecIn(opts{cwd: work, env: []string{env}}, "-p", "hi", "--api-base", f.base), 0)
		t.contains(content(f.request(0), 1), fmt.Sprintf("git repository: %s\n", work))
		t.eq(t.read(log), "asked\n")
	})
}

// The answer that is kept must not outlive what it was about: a session can last longer than a repository.
func TestStorageARepositoryMadeOrRemovedLaterIsNoticed(t *testing.T) {
	run(t, func(t *T) {
		outer, inner, other := t.path("outer"), t.path("outer/inner"), t.path("other")
		mkdirP(inner, 0o755)
		mkdirP(other, 0o755)
		t.require(t.runIn(opts{}, "git", "init", "-q", outer).status == 0, "git init outer")
		t.eq(gitRoot(inner), outer)
		t.eq(gitRoot(inner), outer)
		t.require(t.runIn(opts{}, "git", "init", "-q", inner).status == 0, "git init inner")
		t.eq(gitRoot(inner), inner)
		t.expect(gitRoot(other) != inner, "another folder, another answer")
		t.require(t.runIn(opts{}, "git", "init", "-q", other).status == 0, "git init other")
		t.eq(gitRoot(other), other)
		t.require(rmRf(pathJoin(inner, ".git")) == nil, "the inner repository is removed")
		t.eq(gitRoot(inner), outer)
	})
}

// ---- text -----------------------------------------------------------------------------------------------------------

func TestStorageAsciiJsonOfInvalidUtf8HasReplacementCharacters(t *testing.T) {
	run(t, func(t *T) {
		v := jsonLoose("\"a\xff\xe8\xaf b \xc3\xa9 \xed\xa0\x80 \xf0\x9f\x99\x82 \xc0\xaf\"")
		t.require(v != nil, "the text parses")
		t.eq(jsonDump(v, jfASCII),
			`"a\ufffd\ufffd\ufffd b \u00e9 \ufffd\ufffd\ufffd \ud83d\ude42 \ufffd\ufffd"`)
	})
}

func TestStorageASkillFileWithAByteOrderMarkKeepsItsFrontMatter(t *testing.T) {
	run(t, func(t *T) {
		t.write(pathJoin(t.home, "skills/bom/SKILL.md"),
			"\xef\xbb\xbf---\nname: marked\ndescription: Saved by an editor that marks UTF-8\n---\nBody.\n")
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
		t.contains(content(f.request(0), 1), "\n- marked: Saved by an editor that marks UTF-8 (")
	})
}

func TestStorageAListReadsNoTranscriptOfASessionItLeavesOut(t *testing.T) {
	run(t, func(t *T) {
		d := pathJoin(t.home, "sessions/20260101-000000-abcdef")
		t.write(pathJoin(d, "state.json"), `{"cwd": "/elsewhere", "turn": 3, "created": "2026-01-01T00:00:00+0000", `+
			`"interactive": true}`)
		// reading it would wait for a writer that never comes
		t.require(syscall.Mkfifo(pathJoin(d, "transcript.json"), 0o600) == nil, "the fifo is made")
		r := t.barecIn(opts{timeoutS: 10}, "sessions")
		t.exitIs(r, 0)
		t.eq(r.out, "No sessions here yet.\n")
	})
}

// ---- checkpoints ----------------------------------------------------------------------------------------------------

const storageNoResult = "[harness] this tool call has no result: the agent process stopped before it returned"

func storageFinishedSession(t *T) (*fakeChat, string) {
	t.Helper()
	f := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{'content': 'first'}`, `{'content': 'second'}`)
	t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
	d := t.lastSession()
	t.require(d != "", "a session was made")
	return f, d
}

func storageSaveState(t *T, d string, state *Obj) {
	t.Helper()
	t.write(pathJoin(d, "state.json"), jsonDump(state, 0))
}

func storageFileSha(path string) string {
	raw, _ := readFile(path)
	return sha256Hex(raw)
}

func TestStorageATurnCutShortByACrashGoesOnFromTheLastSavedCall(t *testing.T) {
	run(t, func(t *T) {
		marker := t.path("killed")
		// the second command takes barec down, as a crash would; it must not be run a second time
		crash := fmt.Sprintf("test -e %s && exit 9; touch %s; kill -9 $PPID; sleep 1", marker, marker)
		first := asObj(J("{'tool_calls': [['bash', {'command': 'echo kept'}]]}"))
		first.set("tool_calls", append(jeach(first.get("tool_calls")), jeach(jobj(bashCall(crash), "tool_calls"))[0]))
		f := t.fake(jsonDump(first, 0), `{'content': 'after'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 128+9)
		d := t.lastSession()
		t.require(d != "", "a session was made")
		tail := jeach(jobj(t.state(d), "tail"))
		t.require(len(tail) == 2, "the tail holds the calls, and the result that came: "+dump(t.state(d)))
		t.eq(jstr(tail[0], "role"), "assistant")
		t.eq(jstr(tail[1], "role"), "tool")
		t.exitIs(t.barec("-p", "go on", "-c"), 0)
		t.intEq(f.count(), 2)
		results := toolFirsts(f.request(1))
		t.expect(results == "kept\n---\n"+storageNoResult || results == storageNoResult+"\n---\nkept",
			"one result is kept and the other is marked as missing: "+results)
		t.lacks(userTexts(f.request(1)), "loaded your edited")
		t.expect(jobj(t.state(d), "tail") == nil, "no tail is left")
	})
}

func TestStorageASaveCutShortAfterTheTranscriptWasWrittenIsCompleted(t *testing.T) {
	run(t, func(t *T) {
		f, d := storageFinishedSession(t)
		good := pathJoin(d, "log/transcript.last_good.json")
		os.Remove(good)
		st := t.state(d)
		zeros := strings.Repeat("0", 64)
		pending := fmt.Sprintf("{'old': '%s', 'new': '%s', 'items': %d, 'last_good': true}", zeros,
			jstr(st, "transcript_sha"), int(jnum(st, "transcript_items", 0)))
		st.set("transcript_sha", zeros)
		st.set("tail", J("[{'role': 'user', 'content': 'already in the new file'}]"))
		st.set("pending", J(pending))
		storageSaveState(t, d, st)
		t.exitIs(t.barec("-p", "more", "-c"), 0)
		sent := userTexts(f.request(f.count() - 1))
		t.lacks(sent, "already in the new file")
		t.lacks(sent, "loaded your edited")
		t.expect(isFile(good), "the backup is written")
		t.expect(jobj(t.state(d), "pending") == nil, "nothing is pending")
	})
}

func TestStorageASaveCutShortBeforeTheTranscriptWasWrittenKeepsTheTurn(t *testing.T) {
	run(t, func(t *T) {
		f, d := storageFinishedSession(t)
		st := t.state(d)
		pending := fmt.Sprintf("{'old': '%s', 'new': '%s', 'items': 99, 'last_good': true}",
			storageFileSha(pathJoin(d, "transcript.json")), strings.Repeat("f", 64))
		st.set("tail", J("[{'role': 'user', 'content': 'kept from the state'}]"))
		st.set("pending", J(pending))
		storageSaveState(t, d, st)
		t.exitIs(t.barec("-p", "more", "-c"), 0)
		sent := userTexts(f.request(f.count() - 1))
		t.expect(strings.HasSuffix(sent, "\n---\nkept from the state\n---\nmore"), "the tail is sent: "+sent)
		t.lacks(sent, "loaded your edited")
	})
}

func TestStorageASaveCutShortAndThenEditedIsNotGuessedAt(t *testing.T) {
	run(t, func(t *T) {
		f, d := storageFinishedSession(t)
		st := t.state(d)
		st.set("pending", J(fmt.Sprintf("{'old': '%s', 'new': '%s', 'items': 3, 'last_good': false}",
			strings.Repeat("a", 64), strings.Repeat("b", 64))))
		storageSaveState(t, d, st)
		before := t.snapshot(d)
		r := t.barec("-p", "more", "-c")
		t.exitIs(r, 1)
		t.contains(r.err, fmt.Sprintf("a save of session %s was cut short, and transcript.json has changed since",
			pathBase(d)))
		t.eq(t.snapshot(d), before)
		t.intEq(f.count(), 2)
	})
}

func TestStorageARestoreThatCannotBeReadIsNotAnnounced(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{}`,
			`{'error': 400, 'payload': {'error': {'message': 'messages[2]: tool message without a call', `+
				`'type': 'bad'}}}`, `{'content': 'never'}`)
		// The model replaces the transcript with its first item and a note, and breaks the backup.
		f.on(1, func(k int, body any) any {
			d := t.lastSession()
			path := pathJoin(d, "transcript.json")
			items := jeach(jobj(jsonLoadFile(path), "items"))
			if len(items) == 0 {
				return nil
			}
			kept := []any{jdup(items[0]), J("{'role': 'user', 'content': 'NOTES'}")}
			text := jsonDump(newObj().set("items", kept), jfASCII)
			return bashCall(fmt.Sprintf("cat > %s <<'EOF'\n%s\nEOF\nprintf '{broken' > %s/log/transcript.last_good.json",
				path, text, d))
		})
		r := t.barec("-p", "go", "--api-base", f.base)
		t.exitIs(r, 1)
		t.intEq(f.count(), 3)
		t.contains(r.err, "could not be read, so nothing was restored")
		for k := 0; k < 3; k++ {
			t.lacks(dump(f.request(k)), "transcript was restored")
		}
	})
}

func storageFold(t *T, turn int, summary string) fakeFn {
	return func(k int, body any) any {
		return bashCall(fmt.Sprintf("barec fold %s/transcript.json %d - <<'EOF'\n%s\nEOF", t.lastSession(), turn,
			summary))
	}
}

func TestStorageFoldingAgainReplacesTheSummary(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{}`,
			`{'tool_calls': [['bash', {'command': 'echo three'}]]}`, `{}`, `{'content': 'ok'}`)
		f.on(1, storageFold(t, 1, "first summary"))
		f.on(3, storageFold(t, 3, "second summary"))
		t.exitIs(t.barecIn(opts{env: []string{barecOnPath()}}, "-p", "do it", "--api-base", f.base), 0)
		sent := f.request(4)
		t.expect(strings.HasSuffix(content(sent, 1), "do it\n"), "the first message ends with the task")
		t.eq(content(sent, 2), "[summary of turns 1-3]\nsecond summary")
		t.lacks(dump(sent), "first summary")
		t.eq(jstr(message(sent, 3), "role"), "assistant")
		t.expect(strings.HasPrefix(content(sent, 4), "fold: "), "fold says what it did: "+content(sent, 4))
	})
}

func TestStorageFoldRefusesATranscriptWithTextAfterIt(t *testing.T) {
	run(t, func(t *T) {
		path := t.path("transcript.json")
		t.write(path, `{"items": [{"role": "user", "content": "[harness] turn 1 | x"}]} trailing`)
		r := t.barecIn(opts{input: in("s")}, "fold", path, "1", "-")
		t.exitIs(r, 1)
		t.contains(r.err, "is not a transcript (invalid JSON at line 1 column")
	})
}
