// Sessions: what the first message carries, continuing and forking, and the commands around them. What barec puts in
// a first message is held to the recordings in tests/golden/context.
package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

func sessionsFirstMessage(f *fakeChat, k int) string {
	return content(f.request(k), 1)
}

func sessionsSkill(t *T, root, name, front string) {
	t.write(fmt.Sprintf("%s/%s/SKILL.md", root, name), fmt.Sprintf("---\n%s\n---\nBody of %s.\n", front, name))
}

func sessionsWriteAt(t *T, dir, rel, text string) {
	t.write(pathJoin(dir, rel), text)
}

// A git repository with instructions at its root and in a subfolder, skills, and the person's own files.
func sessionsProject(t *T) string {
	t.Helper()
	repo := t.path("repo")
	mkdirP(pathJoin(repo, "pkg/deep"), 0o755)
	t.exitIs(t.runIn(opts{}, "git", "init", "-q", repo), 0)
	sessionsWriteAt(t, repo, "AGENTS.md", "\n# Root rules\nUse tabs. Ünïcode ✓\n\n")
	sessionsWriteAt(t, repo, "CLAUDE.md", "not read: AGENTS.md comes first\n")
	sessionsWriteAt(t, repo, "pkg/CLAUDE.md", "Package rules.\n")
	sessionsSkill(t, pathJoin(repo, ".agents/skills"), "deploy",
		"name: deploy\ndescription: >\n  Ship   the thing\n  to production")
	sessionsSkill(t, pathJoin(repo, ".barec/skills"), "hidden",
		"name: hidden\ndescription: 'not offered'\ndisable-model-invocation: true")
	sessionsWriteAt(t, t.home, "AGENTS.md", "Always answer briefly.\n")
	sessionsWriteAt(t, t.home, "SOUL.md", "\nBlunt, brief, no flattery.\n")
	sessionsWriteAt(t, t.home, "memory/MEMORY.md", "- [Tabs](tabs.md): the repo uses tabs\n")
	sessionsSkill(t, pathJoin(t.home, "skills"), "notes", "description: \"Keep notes\"")
	return repo
}

func sessionsRecordedContext(t *T, name string) string {
	t.Helper()
	return t.golden(fmt.Sprintf("context/%s.txt", name)) + "go\n"
}

func sessionsConfig(d string) any {
	return jsonLoadFile(pathJoin(d, "config.json"))
}

// The lines of text that are not empty, as strtok(text, "\n") gave them.
func sessionsLines(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == '\n' })
}

// ---- where files live -----------------------------------------------------------------------------------------------

func TestSessionsXdgFoldersHoldConfigAndStateApart(t *testing.T) {
	run(t, func(t *T) {
		config, state, nohome := t.path("cfg"), t.path("st"), t.path("nohome")
		sessionsWriteAt(t, config, "barec/AGENTS.md", "Always answer briefly.\n")
		sessionsWriteAt(t, config, "barec/skills/notes/SKILL.md", "---\ndescription: \"Keep notes\"\n---\nBody\n")
		f := t.fake(`{'content': 'ok'}`)
		o := opts{env: []string{"BAREC_HOME", "XDG_CONFIG_HOME=" + config, "XDG_STATE_HOME=" + state,
			"HOME=" + nohome}}
		t.exitIs(t.barecIn(o, "-p", "go", "--api-base", f.base), 0)
		first := content(f.request(0), -1)
		t.contains(first, fmt.Sprintf("<user_instructions path=\"%s/barec/AGENTS.md\">", config))
		t.contains(first, fmt.Sprintf("%s/barec/skills/notes/SKILL.md", config))
		sessions := fmt.Sprintf("%s/barec/sessions", state)
		names := t.names(sessions)
		t.require(names != "" && !strings.Contains(names, ","), "one session in the state folder")
		t.expect(isFile(fmt.Sprintf("%s/%s/transcript.json", sessions, names)), "the transcript is in the state folder")
		t.expect(!pathExists(fmt.Sprintf("%s/barec/sessions", config)), "no sessions in the config folder")
		t.expect(!pathExists(nohome), "the home folder is not made")
		t.contains(t.barecIn(o, "skills").out, "notes")
	})
}

// ---- the vault ------------------------------------------------------------------------------------------------------

// Everything a vault can hold, in dir, each naming who it is from.
func sessionsFillVault(t *T, dir, who string) {
	sessionsWriteAt(t, dir, "SOUL.md", fmt.Sprintf("Persona of %s.\n", who))
	sessionsWriteAt(t, dir, "AGENTS.md", fmt.Sprintf("Rules of %s.\n", who))
	sessionsWriteAt(t, dir, "memory/MEMORY.md", fmt.Sprintf("- of %s\n", who))
	sessionsSkill(t, pathJoin(dir, "skills"), "journal", fmt.Sprintf("description: \"Skill of %s\"", who))
}

func sessionsSetVault(t *T, value string) {
	sessionsWriteAt(t, t.home, "config.json", fmt.Sprintf("{\"model\": \"from-config\", \"vault\": \"%s\"}", value))
}

func TestSessionsVaultDirIsTheConfigFolderWhenNoneIsSet(t *testing.T) {
	run(t, func(t *T) {
		t.eq(vaultDir(), t.home) // run sets BAREC_HOME to t.home
		sessionsWriteAt(t, t.home, "config.json", "{\"vault\": null}")
		t.eq(vaultDir(), t.home)
	})
}

func TestSessionsVaultMovesWhatIsWrittenForEverySessionAndNothingElse(t *testing.T) {
	run(t, func(t *T) {
		vault := t.path("elsewhere/Vault")
		sessionsFillVault(t, vault, "the vault")
		sessionsFillVault(t, t.home, "the config folder")
		sessionsSetVault(t, vault)
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
		first := sessionsFirstMessage(f, 0)
		for _, want := range []string{
			fmt.Sprintf("<persona path=\"%s/SOUL.md\">\nPersona of the vault.\n</persona>", vault),
			fmt.Sprintf("<user_instructions path=\"%s/AGENTS.md\">\nRules of the vault.\n</user_instructions>", vault),
			fmt.Sprintf("<memory path=\"%s/memory/MEMORY.md\">\n- of the vault\n</memory>", vault),
			fmt.Sprintf("- journal: Skill of the vault (%s/skills/journal/SKILL.md)", vault),
		} {
			t.contains(first, want)
		}
		t.lacks(first, "of the config folder")
		t.eq(jstr(f.request(0), "model"), "from-config")
		d := t.lastSession()
		t.require(d != "", "a session")
		// sessions do not carry the machine's vault with them
		t.expect(jobj(sessionsConfig(d), "vault") == nil, "no vault in the session's config")
		// they are in the vault (below), not the state folder
		t.eq(t.names(pathJoin(t.home, "sessions")), "")
	})
}

// ---- sessions in the vault: one folder per machine ------------------------------------------------------------------

// A vault at <tmp>/Vault, and this process (and the barec it runs) on the machine called host.
func sessionsVaultOn(t *T, host string) string {
	vault := t.path("Vault")
	mkdirP(vault, 0o755)
	sessionsSetVault(t, vault)
	os.Setenv("BAREC_HOST", host)
	return vault
}

// Every file under dir with its contents, to see that nothing there changed.
func sessionsSnapshot(t *T, dir string) string {
	return t.runIn(opts{}, "sh", "-c", "cd \"$0\" && find . -type f | sort | xargs -I{} sh -c 'echo {}; cat {}'",
		dir).out
}

func TestSessionsAVaultKeepsEachMachinesSessionsInAFolderOfItsOwn(t *testing.T) {
	run(t, func(t *T) {
		vault := sessionsVaultOn(t, "laptop")
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
		d := t.lastSession()
		t.require(d != "", "a session")
		t.expect(strings.HasPrefix(d, fmt.Sprintf("%s/sessions/laptop/", vault)), "the session is in laptop's folder")
		st, err := os.Stat(pathDir(d))
		t.expect(err == nil && st.Mode().Perm()&0o77 == 0, "the machine's folder is the person's alone")
		os.Unsetenv("BAREC_HOST") // else the hostname, up to its first dot
		host, err := os.Hostname()
		t.require(err == nil, "a host name")
		host, _, _ = strings.Cut(host, ".")
		t.eq(sessionsDir(), fmt.Sprintf("%s/sessions/%s", vault, host))
	})
}

func TestSessionsAHostNameThatCannotNameAFolderStopsBarec(t *testing.T) {
	run(t, func(t *T) {
		sessionsVaultOn(t, "laptop")
		for _, bad := range []string{"a/b", ".hidden", ".."} {
			os.Setenv("BAREC_HOST", bad)
			r := t.barec("-p", "go", "--api-base", "http://127.0.0.1:1/v1")
			t.exitIs(r, 1)
			t.contains(r.err, "BAREC_HOST")
			t.contains(r.err, bad)
		}
		os.Unsetenv("BAREC_HOST")
		sessionsWriteAt(t, t.home, "config.json", "{}") // without a vault the name is not used
		os.Setenv("BAREC_HOST", "a/b")
		t.exitIs(t.barec("sessions"), 0)
	})
}

func TestSessionsAnotherMachinesSessionIsListedAndCarriedOnInACopyHere(t *testing.T) {
	run(t, func(t *T) {
		vault := sessionsVaultOn(t, "desktop")
		f := t.fake(`{'content': 'on the desktop'}`, `{'content': 'on the laptop'}`, `{'content': 'again'}`)
		t.exitIs(t.barec("-p", "begun on the desktop", "--api-base", f.base), 0)
		there := t.lastSession()
		t.require(there != "", "a session")
		before := sessionsSnapshot(t, there)
		// open on the desktop: a lock synced from there means nothing
		lock, err := os.OpenFile(pathJoin(there, lockFile), os.O_RDWR, 0)
		t.require(err == nil, "the lock opens")
		defer lock.Close()
		t.require(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil, "the lock is taken")
		os.Setenv("BAREC_HOST", "laptop")
		listed := t.barec("sessions")
		t.contains(listed.out, "begun on the desktop  (desktop)")
		t.exitIs(t.barec("-p", "and on the laptop", "-c"), 0)
		here := t.lastSession()
		t.require(here != "", "a session here")
		t.expect(strings.HasPrefix(here, fmt.Sprintf("%s/sessions/laptop/", vault)), "the copy is in laptop's folder")
		state, err := stateLoad(here)
		t.require(state != nil && err == nil, "the copy's state loads")
		t.eq(jstr(state, "continues"), pathBase(there))
		t.expect(!jgetTruthy(state, "title") || !strings.Contains(jstr(state, "title"), "(branch)"),
			"the copy is not titled as a branch")
		t.contains(dump(f.request(1)), "begun on the desktop")
		t.eq(sessionsSnapshot(t, there), before) // nothing written there, not even a lock taken
		// the copy is where the conversation is now: listed in place of the desktop's, and continued again
		listed = t.barec("sessions")
		t.lacks(listed.out, "(desktop)")
		t.contains(listed.out, pathBase(here))
		t.exitIs(t.barec("-p", "once more", "--resume", pathBase(there)), 0)
		t.intEq(len(t.sessions()), 1)
		t.contains(dump(f.request(2)), "and on the laptop")
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	})
}

func TestSessionsASessionWrittenToOnItsOwnMachineSinceItsCopyIsCopiedAgain(t *testing.T) {
	run(t, func(t *T) {
		sessionsVaultOn(t, "desktop")
		f := t.fake(`{'content': 'one'}`, `{'content': 'two'}`, `{'content': 'three'}`, `{'content': 'four'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		there := t.lastSession()
		os.Setenv("BAREC_HOST", "laptop")
		t.exitIs(t.barec("-p", "second", "-c"), 0)
		os.Setenv("BAREC_HOST", "desktop")
		t.exitIs(t.barec("-p", "third on the desktop", "--resume", pathBase(there)), 0)
		os.Setenv("BAREC_HOST", "laptop")
		listed := t.barec("sessions")
		t.contains(listed.out, "(desktop)")
		t.exitIs(t.barec("-p", "fourth", "-c"), 0)
		t.intEq(len(t.sessions()), 2)
		t.contains(dump(f.request(3)), "third on the desktop")
	})
}

func TestSessionsAnotherMachinesSessionIsNotDeletedFromHere(t *testing.T) {
	run(t, func(t *T) {
		sessionsVaultOn(t, "desktop")
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
		there := t.lastSession()
		os.Setenv("BAREC_HOST", "laptop")
		r := t.barec("sessions", "rm", pathBase(there), "-y")
		t.exitIs(r, 1)
		t.contains(r.err, "is desktop's: delete it there")
		t.expect(isDir(there), "the session is still there")
	})
}

func TestSessionsVaultMayStartAtTheHomeFolder(t *testing.T) {
	run(t, func(t *T) {
		home := t.path("me")
		vault := pathJoin(home, "Vault")
		mkdirP(vault, 0o755)
		os.Setenv("HOME", home)
		sessionsSetVault(t, "~/Vault")
		t.eq(vaultDir(), vault)
	})
}

func TestSessionsVaultThatCannotBeUsedStopsBarec(t *testing.T) {
	run(t, func(t *T) {
		file, gone := t.path("a-file"), t.path("gone")
		t.write(file, "not a folder\n")
		for _, missing := range []string{gone, file} {
			sessionsSetVault(t, missing)
			r := t.barec("-p", "go", "--api-base", "http://127.0.0.1:1/v1")
			t.exitIs(r, 1)
			t.contains(r.err, missing)
			t.contains(r.err, "does not exist")
		}
		for _, malformed := range []string{"\"relative/Vault\"", "\"\"", "\"~other/Vault\"", "7"} {
			sessionsWriteAt(t, t.home, "config.json", fmt.Sprintf("{\"vault\": %s}", malformed))
			r := t.barec("-p", "go", "--api-base", "http://127.0.0.1:1/v1")
			t.exitIs(r, 1)
			t.contains(r.err, "\"vault\" must be a folder's absolute path")
		}
		t.expect(t.lastSession() == "", "no session was made")
	})
}

func TestSessionsCommandsAreToldTheVault(t *testing.T) {
	run(t, func(t *T) {
		vault := t.path("elsewhere/Vault")
		mkdirP(vault, 0o755)
		for i, want := range []string{t.home, vault} {
			if i > 0 {
				sessionsSetVault(t, vault)
			}
			f := t.fake(`{'tool_calls': [['bash', {'command': 'echo [$BAREC_VAULT]'}]]}`, `{'content': 'ok'}`)
			o := opts{env: []string{"BAREC_VAULT=/inherited"}}
			t.exitIs(t.barecIn(o, "-p", "go", "--api-base", f.base), 0)
			t.contains(jsonDump(f.request(1), 0), fmt.Sprintf("[%s]", want))
		}
	})
}

func TestSessionsAProjectSkillReplacesOneOfTheVault(t *testing.T) {
	run(t, func(t *T) {
		repo, vault := sessionsProject(t), t.path("elsewhere/Vault")
		skills := pathJoin(vault, "skills")
		sessionsSkill(t, skills, "deploy", "description: \"Wrong global deploy\"")
		sessionsSkill(t, skills, "journal", "description: \"Write in the journal\"")
		t.trust(repo, fmt.Sprintf("{'vault': '%s'}", vault))
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barecIn(opts{cwd: repo}, "-p", "go", "--api-base", f.base), 0)
		first := sessionsFirstMessage(f, 0)
		t.contains(first,
			fmt.Sprintf("- deploy: Ship the thing to production (%s/.agents/skills/deploy/SKILL.md)", repo))
		t.contains(first, fmt.Sprintf("- journal: Write in the journal (%s/journal/SKILL.md)", skills))
		t.lacks(first, "Wrong global deploy")
	})
}

// ---- the first message ----------------------------------------------------------------------------------------------

func TestSessionsContextBlockIsRecordedInATrustedProject(t *testing.T) {
	run(t, func(t *T) {
		repo := sessionsProject(t)
		t.trust(repo, "")
		f := t.fake(`{'content': 'ok'}`)
		r := t.barecIn(opts{cwd: pathJoin(repo, "pkg/deep")}, "-p", "go", "--api-base", f.base)
		t.exitIs(r, 0)
		text := sessionsFirstMessage(f, 0)
		t.eq(text, sessionsRecordedContext(t, "project_deep"))
		mine := fmt.Sprintf("<user_instructions path=\"%s/AGENTS.md\">\nAlways answer briefly.\n</user_instructions>",
			t.home)
		root := fmt.Sprintf("<project_instructions path=\"%s/AGENTS.md\">\n# Root rules\nUse tabs. Ünïcode "+
			"✓\n</project_", repo)
		pkg := fmt.Sprintf("<project_instructions path=\"%s/pkg/CLAUDE.md\">", repo)
		git := fmt.Sprintf("git repository: %s", repo)
		deploy := fmt.Sprintf("- deploy: Ship the thing to production (%s/.agents/skills/deploy/SKILL.md)", repo)
		soul := fmt.Sprintf("<persona path=\"%s/SOUL.md\">\nBlunt, brief, no flattery.\n</persona>", t.home)
		memory := fmt.Sprintf("<memory path=\"%s/memory/MEMORY.md\">\n- [Tabs](tabs.md)", t.home)
		t.contains(text, soul)
		t.contains(text, memory)
		t.expect(strings.Index(text, soul) < strings.Index(text, mine) &&
			strings.Index(text, pkg) < strings.Index(text, memory), "persona, instructions, then memory")
		t.contains(text, mine)
		t.contains(text, root)
		t.contains(text, pkg)
		t.lacks(text, "not read")
		t.contains(text, git)
		t.contains(text, deploy)
		t.contains(text, "- notes: Keep notes")
		t.lacks(text, "hidden")
		t.lacks(r.err, "not trusted")
		t.expect(jobj(sessionsConfig(t.lastSession()), "project_instructions") == true,
			"the session's config says the project's instructions were loaded")
	})
}

func TestSessionsUntrustedFolderKeepsItsInstructionsOut(t *testing.T) {
	run(t, func(t *T) {
		repo := sessionsProject(t)
		f := t.fake(`{'content': 'ok'}`)
		r := t.barecIn(opts{cwd: repo}, "-p", "go", "--api-base", f.base)
		t.exitIs(r, 0)
		t.expect(strings.HasPrefix(r.err, "This folder is not trusted, so its AGENTS.md and project skills are left "+
			"out. To load them, run `barec` here once and trust the folder.\n"), "the note about trust comes first")
		t.eq(sessionsFirstMessage(f, 0), sessionsRecordedContext(t, "project_untrusted"))
		t.lacks(sessionsFirstMessage(f, 0), "Root rules")
		t.contains(sessionsFirstMessage(f, 0), "<persona path=") // the person's own files load in any folder
		t.contains(sessionsFirstMessage(f, 0), "<memory path=")
		t.contains(sessionsFirstMessage(f, 0), "- notes: Keep notes")
		t.expect(jobj(sessionsConfig(t.lastSession()), "project_instructions") == false,
			"the session's config says the project's instructions were left out")
	})
}

func TestSessionsPlainFolderGetsTheEnvironmentOnly(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		work := t.path("plain")
		mkdirP(work, 0o755)
		r := t.barecIn(opts{cwd: work}, "-p", "go", "--api-base", f.base)
		t.exitIs(r, 0)
		t.eq(sessionsFirstMessage(f, 0), sessionsRecordedContext(t, "plain"))
		t.lacks(r.err, "not trusted")
	})
}

func TestSessionsLongInstructionsAreCutAsRecorded(t *testing.T) {
	run(t, func(t *T) {
		sessionsWriteAt(t, t.home, "AGENTS.md", strings.Repeat("\xc3\xa9", 41000))
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "go", "--api-base", f.base), 0)
		t.eq(sessionsFirstMessage(f, 0), sessionsRecordedContext(t, "long"))
		t.contains(sessionsFirstMessage(f, 0),
			fmt.Sprintf("\xe2\x80\xa6[truncated; full file: %s/AGENTS.md]", t.home))
	})
}

func TestSessionsATaskThatStartsWithASlashIsSentAsTyped(t *testing.T) {
	run(t, func(t *T) {
		repo := sessionsProject(t)
		t.trust(repo, "")
		for _, typed := range []string{"/review only the tests", "/notes do it"} {
			f := t.fake(`{'content': 'ok'}`)
			t.exitIs(t.barecIn(opts{cwd: repo}, "-p", typed, "--api-base", f.base), 0)
			_, after, found := strings.Cut(sessionsFirstMessage(f, 0), "</context>\n\n")
			t.require(found, "the context block ends before the task")
			t.eq(after, typed+"\n")
		}
	})
}

// ---- continuing -----------------------------------------------------------------------------------------------------

func TestSessionsContinueSendsTheNextMessageToTheLatestSession(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`, `{'content': 'first answer'}`,
			`{'content': 'second answer'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		r := t.barec("-p", "and then?", "-c", "--json")
		t.exitIs(r, 0)
		d := t.lastSession()
		t.require(d != "", "a session")
		lines := sessionsLines(r.out)
		t.require(len(lines) >= 2, "at least two lines of JSON")
		first, last := jsonLoose(lines[0]), jsonLoose(lines[len(lines)-1])
		t.expect(jobj(first, "resumed") == true, "the first line says the session was resumed")
		t.eq(jstr(first, "id"), pathBase(d))
		t.eq(jstr(last, "status"), "done")
		t.eq(jstr(last, "summary"), "second answer")
		sent := f.request(2)
		t.eq(roles(sent), "system,user,assistant,tool,user,assistant,user,user")
		t.jsonEq(message(sent, -1), `{'role': 'user', 'content': 'and then?'}`)
		meta := t.state(d)
		t.eq(jstr(meta, "status"), "done")
		t.intEq(int(jnum(meta, "turn", 0)), 3)
		t.intEq(int(jnum(meta, "model_calls", 0)), 3)
	})
}

func TestSessionsContinueWithoutAnEarlierSessionStartsOne(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		r := t.barec("-p", "x", "-c", "--api-base", f.base)
		t.exitIs(r, 0)
		t.contains(r.err, "No earlier session in this directory; starting a new one.")
		t.intEq(len(t.sessions()), 1)
	})
}

func TestSessionsResumeByPrefixKeepsTheAddress(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a'}`, `{'content': 'b'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		d, elsewhere := t.lastSession(), t.path("elsewhere")
		t.require(len(pathBase(d)) >= 17, "a session")
		prefix := pathBase(d)[:17]
		mkdirP(elsewhere, 0o755)
		r := t.barecIn(opts{cwd: elsewhere}, "-p", "more", "--resume", prefix, "--api-base", t.closedBase(), "--model",
			"other")
		t.exitIs(r, 0)
		t.contains(r.err, "Ignored for a resumed session: --api-base.")
		t.eq(r.out, "b\n")
		t.eq(jstr(f.request(1), "model"), "other")
		r = t.barec("-p", "more", "--resume", "nope")
		t.exitIs(r, 64)
		t.contains(r.err, "No single session matches 'nope' (see `barec sessions --all`).")
	})
}

func sessionsHiddenInSessions(t *T) bool {
	return strings.Contains(", "+t.names(pathJoin(t.home, "sessions")), ", .")
}

func TestSessionsForkGoesOnInACopy(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a'}`, `{'content': 'b'}`)
		t.exitIs(t.barec("-p", "first words", "--api-base", f.base), 0)
		old := t.lastSession()
		oldTranscript := pathJoin(old, "transcript.json")
		before := t.read(oldTranscript)
		sleepS(1.1) // session ids have one-second stamps
		t.exitIs(t.barec("-p", "more", "-c", "--fork"), 0)
		forked := t.lastSession()
		t.require(forked != "" && forked != old, "a new session")
		t.eq(t.read(oldTranscript), before)
		var said []string
		for _, item := range jeach(jobj(jsonLoadFile(pathJoin(forked, "transcript.json")), "items")) {
			if jstr(item, "role") == "assistant" {
				said = append(said, jstr(item, "content"))
			}
		}
		t.eq(strings.Join(said, ","), "a,b")
		newState, oldState := t.state(forked), t.state(old)
		t.eq(jstr(newState, "title"), "first words (branch)")
		t.eq(jstr(sessionsConfig(forked), "api_base"), f.base)
		t.intEq(int(jnum(newState, "turn", 0)), 2)
		t.intEq(int(jnum(oldState, "turn", 0)), 1)
		t.eq(t.names(forked), "config.json, lock, log, state.json, transcript.json")
		t.expect(jstr(newState, "session_id") != jstr(oldState, "session_id"), "the copy has an id of its own")
		t.expect(!sessionsHiddenInSessions(t), "nothing half-made is left behind")
	})
}

func sessionsSlow(k int, body any) any {
	sleepS(3)
	return J(`{'content': 'late'}`)
}

func TestSessionsARunningSessionIsNotEnteredTwice(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a'}`, `{}`)
		f.on(1, sessionsSlow)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		busy := t.barecStart(opts{}, "-p", "long", "-c")
		f.wait(2, 10)
		second := t.barec("-p", "me too", "-c")
		t.exitIs(second, 75)
		t.contains(second.err, "is open in another barec; close it there first")
		t.exitIs(busy.wait(), 0)
		t.intEq(f.count(), 2)
	})
}

func TestSessionsASessionAnEarlierBarecWroteIsNamedAndLeftAlone(t *testing.T) {
	run(t, func(t *T) {
		d := pathJoin(t.home, "sessions/20260101-000000-abcdef")
		sessionsWriteAt(t, d, "journal.jsonl",
			fmt.Sprintf("{\"ts\": 2, \"kind\": \"state\", \"cwd\": \"%s\", \"turn\": 7}\n", t.tmp))
		sessionsWriteAt(t, d, "transcript.json", "{\"items\": []}")
		before := t.snapshot(d)
		r := t.barec("sessions")
		t.exitIs(r, 0)
		t.eq(r.out, "No sessions here yet.\n")
		r = t.barec("-p", "go on", "--resume", "20260101-000000-abcdef")
		t.exitIs(r, 1)
		t.contains(r.err, "session 20260101-000000-abcdef was written by an earlier barec (it has journal.jsonl and "+
			"no state.json)")
		t.eq(t.snapshot(d), before)
	})
}

func TestSessionsModels(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake()
		f.models("data", "alpha", "beta")
		r := t.barec("--api-base", t.closedBase(), "models")
		t.exitIs(r, 1)
		t.eq(r.out, "")
		t.expect(strings.HasPrefix(r.err, fmt.Sprintf("Could not list the models at %s: ", t.closedBase())),
			"says where the models could not be listed: "+r.err)
		sessionsWriteAt(t, t.home, "config.json", fmt.Sprintf("{\"api_base\": \"%s\"}", f.base))
		r = t.barec("models")
		t.exitIs(r, 0)
		t.eq(r.out, "alpha\nbeta\n")
		r = t.barec("--api-base", t.closedBase(), "models") // the flag wins over the settings
		t.exitIs(r, 1)
		t.eq(r.out, "")
	})
}

// After the first four lines, which name the built-in context and memory skills.
func sessionsAfterBuiltins(text string) string {
	for i := 0; i < 4; i++ {
		_, rest, found := strings.Cut(text, "\n")
		if !found {
			return ""
		}
		text = rest
	}
	return text
}

func TestSessionsSkillsCommand(t *testing.T) {
	run(t, func(t *T) {
		repo := sessionsProject(t)
		there := opts{cwd: repo}
		r := t.barecIn(there, "skills")
		t.exitIs(r, 0)
		t.eq(sessionsAfterBuiltins(r.out), fmt.Sprintf("notes  Keep notes\n    %s/skills/notes/SKILL.md\n"+
			"This folder is not trusted, so its own skills are left out.\n", t.home))
		t.trust(repo, "")
		r = t.barecIn(there, "skills")
		t.exitIs(r, 0)
		t.contains(r.out,
			fmt.Sprintf("deploy  Ship the thing to production\n    %s/.agents/skills/deploy/SKILL.md\n", repo))
		t.contains(r.out, "hidden  not offered")
		t.lacks(r.out, "not trusted")
	})
}

func TestSessionsSkillsCommandSaysWhereToPutThem(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("skills")
		t.exitIs(r, 0)
		lines := sessionsLines(r.out)
		t.require(len(lines) >= 7, "at least seven lines")
		t.expect(strings.HasPrefix(lines[0], "context  Keep transcript.json small") &&
			strings.HasSuffix(lines[0], " (built in)"), "the context skill: "+lines[0])
		t.expect(strings.HasPrefix(lines[2], "memory  Keep what later sessions") &&
			strings.HasSuffix(lines[2], " (built in)"), "the memory skill: "+lines[2])
		t.eq(lines[1], fmt.Sprintf("    %s/builtin-skills/context/SKILL.md", t.home))
		t.eq(lines[3], fmt.Sprintf("    %s/builtin-skills/memory/SKILL.md", t.home))
		t.expect(strings.HasPrefix(lines[4], "No skills of your own. A skill is a directory with a SKILL.md"),
			"says there are none: "+lines[4])
		t.eq(lines[5], fmt.Sprintf("  %s/skills", t.home))
		t.expect(strings.HasPrefix(lines[len(lines)-1], "This folder is not trusted"),
			"ends with the note about trust: "+lines[len(lines)-1])
	})
}

func TestSessionsATranscriptEditedIntoABareListIsReadLikeAWrappedOne(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'first answer'}`, `{'content': 'second answer'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		path := pathJoin(t.lastSession(), "transcript.json")
		items := jeach(jobj(jsonLoadFile(path), "items"))
		items = append(items, J(`{'role': 'user', 'content': 'NOTE: added by hand'}`))
		t.write(path, jsonDump(items, 0))
		t.exitIs(t.barec("-p", "go on", "-c"), 0)
		sent := userTexts(f.request(1))
		t.contains(sent, "\n---\nNOTE: added by hand\n---\n")
		t.expect(strings.HasSuffix(sent, "\n---\ngo on"), "the new message comes last")
		t.lacks(sent, "could not be loaded")
		// an edit made while the session was closed is treated as any other edit
		t.contains(sent, "\n---\n[harness] loaded your edited transcript.json (3 -> 4 items).\n---\n")
	})
}

func TestSessionsALockThatCannotBeOpenedIsAnErrorNotABusySession(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a'}`, `{'content': 'b'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		lock := pathJoin(t.lastSession(), "lock")
		os.Remove(lock)
		mkdirP(lock, 0o755) // opening it for writing fails, and not because it is held
		r := t.barec("-p", "more", "-c")
		t.exitIs(r, 1)
		t.contains(r.err, fmt.Sprintf("barec: cannot open %s: ", lock))
		t.lacks(r.err, "another barec")
		t.intEq(f.count(), 1)
	})
}

func TestSessionsASessionWhoseTranscriptCannotBeReadIsNotOpenedEmpty(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a'}`, `{'content': 'b'}`)
		t.exitIs(t.barec("-p", "first", "--api-base", f.base), 0)
		d := t.lastSession()
		path := pathJoin(d, "transcript.json")
		t.write(path, "{broken")
		r := t.barec("-p", "more", "-c")
		t.exitIs(r, 1)
		t.contains(r.err, fmt.Sprintf("%s cannot be read (invalid JSON at line 1 column 3 (char 2))", path))
		t.contains(r.err, "log/transcript.last_good.json")
		t.intEq(f.count(), 1)
		forked := t.barec("-p", "more", "-c", "--fork")
		t.exitIs(forked, 1)
		t.contains(forked.err, fmt.Sprintf("Could not fork session %s: ", pathBase(d)))
		t.contains(forked.err, "cannot be read")
		t.eq(t.lastSession(), d)
		t.intEq(len(t.sessions()), 1)
		t.expect(!sessionsHiddenInSessions(t), "nothing half-made is left behind")
	})
}

// ---- ported from Freehand and hax: trust, skills and session folders ------------------------------------------------

func TestSessionsLookingAtAFolderRunsNothingFromIt(t *testing.T) {
	run(t, func(t *T) {
		// git would run the command core.fsmonitor names, from the repository's own .git/config
		repo, ran := sessionsProject(t), t.path("fsmonitor-ran")
		command := fmt.Sprintf("touch %s; false", ran)
		t.exitIs(t.runIn(opts{}, "git", "-C", repo, "config", "core.fsmonitor", command), 0)
		f := t.fake(`{'content': 'ok'}`)
		there := opts{cwd: repo}
		t.exitIs(t.barecIn(there, "-p", "go", "--api-base", f.base), 0)
		t.exitIs(t.barecIn(there, "skills"), 0)
		t.exitIs(t.barecIn(there, "sessions"), 0)
		t.expect(!pathExists(ran), "the repository's fsmonitor command did not run")
	})
}

func TestSessionsATrustEntryThatIsNeitherAnswerIsNotTrust(t *testing.T) {
	run(t, func(t *T) {
		for _, value := range []string{"'yes'", "'Trusted'", "true", "1", "{'trusted': true}", "null"} {
			t.settings(fmt.Sprintf("{'projects': {'%s': %s}}", t.tmp, value))
			t.intEq(trustLevel(t.tmp), -1)
		}
		t.settings("{'projects': 'trusted'}")
		t.expect(trustLevel(t.tmp) != 1, "projects that is not an object trusts nothing")
		t.trust(t.tmp, "")
		t.intEq(trustLevel(t.tmp), 1)
	})
}

func TestSessionsFrontMatterIsReadAsPeopleWriteIt(t *testing.T) {
	run(t, func(t *T) {
		mine := pathJoin(t.home, "skills")
		sessionsSkill(t, mine, "crlf", "name: crlf\r\ndescription: Windows line ends\r")
		sessionsSkill(t, mine, "quoted", "description: 'it: has a colon'\n# description: a comment")
		sessionsSkill(t, mine, "block", "description: |-\n  first\n  second\nother: x")
		sessionsSkill(t, mine, "off-yes", "description: hidden one\ndisable-model-invocation: Yes")
		sessionsSkill(t, mine, "off-quoted", "description: hidden two\ndisable-model-invocation: \"true\"")
		sessionsSkill(t, mine, "on", "description: shown\ndisable-model-invocation: false")
		t.write(pathJoin(mine, "bare/SKILL.md"), "No front matter at all.\n")
		mkdirP(pathJoin(mine, "empty-folder"), 0o755)
		text := contextBlock(t.tmp, false)
		t.contains(text, "\n- crlf: Windows line ends (")
		t.contains(text, "\n- quoted: it: has a colon (")
		t.contains(text, "\n- block: first second (")
		t.contains(text, "\n- on: shown (")
		t.contains(text, "bare/SKILL.md")
		t.lacks(text, "hidden one")
		t.lacks(text, "hidden two")
		t.lacks(text, "empty-folder")
	})
}

func TestSessionsASessionWithABrokenStateDoesNotHideTheOthers(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "the healthy one", "--api-base", f.base), 0)
		for i, state := range []string{"", "{", "[]", "\"x\"", "{\"turn\": \"many\", \"cwd\": 5}"} {
			t.write(pathJoin(t.home, fmt.Sprintf("sessions/20260101-00000%d-abcdef/state.json", i)), state)
		}
		r := t.barec("sessions", "--all")
		t.exitIs(r, 0)
		t.contains(r.out, "the healthy one")
	})
}

func TestSessionsDeletingASessionFollowsNoLinkOutOfIt(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "x", "--api-base", f.base), 0)
		d, outside, kept := t.lastSession(), t.path("outside"), t.path("outside/kept.txt")
		t.write(kept, "mine")
		t.require(os.Symlink(outside, pathJoin(d, "log/link")) == nil, "the link is made")
		t.exitIs(t.barec("sessions", "rm", pathBase(d), "-y"), 0)
		t.expect(!pathExists(d), "the session is gone")
		t.eq(t.read(kept), "mine")
	})
}
