// The command line and the installer.
package main

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

// env's PATH is the tests' own behind the stubs: cc and uname are not in /usr/bin everywhere.
func cliInstallSh(t *T, script, cwd string, env ...string) result {
	t.Helper()
	return t.runIn(opts{cwd: cwd, input: in(script), env: env, cleanEnv: true}, "/bin/sh")
}

func TestCliInstallShPipedDownloadsWhateverFolderItRunsIn(t *testing.T) {
	run(t, func(t *T) {
		// Under `curl | sh` the script is not in a checkout: a checkout that happens to be the cwd is not built.
		decoy := t.path("decoy")
		t.write(pathJoin(decoy, "go.mod"), "module decoy\n")
		t.write(pathJoin(decoy, "cmd/barec/main.go"), "package main\n")
		stubs := t.path("stubs")
		t.stub(stubs, "go", "echo BUILT-THE-DECOY")
		t.stub(stubs, "git", fmt.Sprintf("echo \"$@\" > %s/git-args; exit 1", t.tmp))
		path, home := fmt.Sprintf("PATH=%s:%s", stubs, os.Getenv("PATH")), "HOME="+t.tmp
		script, ok := t.readOk(t.rootPath("install.sh"))
		t.require(ok, "install.sh can be read")
		r := cliInstallSh(t, script, decoy, path, home, "BAREC_REF=v9.9.9")
		t.intEq(r.status, 1)
		t.lacks(r.out, "BUILT-THE-DECOY")
		t.contains(r.err, "could not download")
		t.contains(t.read(t.path("git-args")), "--branch v9.9.9")
	})
}

func TestCliInstallShCutShortRunsNothing(t *testing.T) {
	run(t, func(t *T) {
		script, ok := t.readOk(t.rootPath("install.sh"))
		t.require(ok, "install.sh can be read")
		stubs, ran := t.path("stubs"), t.path("ran")
		body := fmt.Sprintf("touch %s; exit 1", ran)
		t.stub(stubs, "git", body)
		t.stub(stubs, "curl", body)
		path, home := fmt.Sprintf("PATH=%s:%s", stubs, os.Getenv("PATH")), "HOME="+t.tmp
		for _, cut := range []int{len(script) / 3, len(script) / 2, len(script) - 20} {
			r := cliInstallSh(t, script[:cut], t.tmp, path, home)
			t.eq(r.out, "")
			t.expect(!pathExists(ran), "neither git nor curl ran")
		}
	})
}

func TestCliAFlagWithoutItsModeIsAUsageError(t *testing.T) {
	run(t, func(t *T) {
		cases := []struct {
			args []string
			why  string
		}{
			{[]string{"--json"}, "--json needs -p"},
			{[]string{"--json", "models"}, "--json needs -p"},
			{[]string{"-p", "x", "--fork"}, "--fork needs -c or --resume"},
			{[]string{"--resume"}, "argument --resume: expected a session ID"},
			{[]string{"--resume", "-p", "x"}, "argument --resume: expected a session ID"},
			{[]string{"-p", "x", "--fork-session", "-c"}, "unrecognized arguments: --fork-session"},
		}
		for _, c := range cases {
			r := t.barec(c.args...)
			t.intEq(r.status, 64)
			t.contains(r.err, c.why)
		}
		t.expect(!pathExists(pathJoin(t.home, "sessions")), "no session was made")
	})
}

func TestCliHelpListsNeitherDoctorNorGc(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("--help")
		t.exitIs(r, 0)
		for _, gone := range []string{"barec doctor", "barec gc", "--fork-session", "barec check", "barec trace"} {
			t.lacks(r.out, gone)
		}
		t.contains(r.out, "sessions [list|rm]")
	})
}

func TestCliAForkThatFailsIsAnErrorNotANewSession(t *testing.T) {
	run(t, func(t *T) {
		sessions := pathJoin(t.home, "sessions")
		broken := pathJoin(sessions, "20200101-000000-abcdef")
		t.write(pathJoin(broken, "journal.jsonl"), "")
		r := t.barec("-p", "go on", "--resume", "20200101-000000-abcdef", "--fork", "--api-base", t.closedBase())
		t.exitIs(r, 1)
		t.contains(r.err, "Could not fork session 20200101-000000-abcdef: session 20200101-000000-abcdef was written "+
			"by an earlier barec")
		t.eq(t.names(sessions), "20200101-000000-abcdef")
		t.eq(t.names(broken), "journal.jsonl") // left as it was
	})
}

func TestCliOnlyTheAnswerOnStdoutKeepsItsEscapes(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'a\u001b[2Jb'}`, `{'error': 400, 'payload': {'error': {'message': `+
			`'no\u001b]52;c;x\u0007pe'}}}`)
		r := t.barec("-p", "x", "--api-base", f.base)
		t.exitIs(r, 0)
		t.eq(r.out, "a\x1b[2Jb\n") // a script gets the model's bytes
		t.lacks(r.err, "\x1b")
		t.contains(r.err, "ab")
		r = t.barec("-p", "x", "--api-base", f.base)
		t.exitIs(r, 1)
		t.contains(r.err, "nope")
		t.lacks(r.err, "\x1b")
	})
}

func TestCliSessionsRmNeedsAnIdAndExportIsGone(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("sessions", "rm", "-y")
		t.intEq(r.status, 64)
		t.contains(r.err, "usage: barec sessions [list|rm]")
		r = t.barec("sessions", "export", "x")
		t.intEq(r.status, 64)
		t.contains(r.err, "usage: barec sessions [list|rm]")
	})
}

func TestCliSessionsRmLeavesASessionTheModelWorksIn(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		r := t.barec("-p", "x", "--api-base", f.base)
		t.exitIs(r, 0)
		d := t.lastSession()
		t.require(d != "", "a session was made")
		id := pathBase(d)
		held, err := os.Open(pathJoin(d, "lock"))
		t.require(err == nil && syscall.Flock(int(held.Fd()), syscall.LOCK_EX) == nil, "the lock is taken")
		r = t.barec("sessions", "rm", id, "-y")
		t.exitIs(r, 75)
		t.contains(r.err, fmt.Sprintf("session %s is open in another barec", id))
		t.expect(isDir(d), "the session is still there")
		held.Close()
		r = t.barec("sessions", "rm", id, "-y")
		t.exitIs(r, 0)
		t.expect(!pathExists(d), "the session is gone")
	})
}

func TestCliSessionsRmWithoutAnAnswerSaysNothingWasDeleted(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "x", "--api-base", f.base), 0)
		d := t.lastSession()
		t.require(d != "", "a session was made")
		r := t.barec("sessions", "rm", pathBase(d))
		t.exitIs(r, 1)
		t.contains(r.err, "Nothing was deleted")
		t.contains(r.err, "-y")
		t.expect(isDir(d), "the session is still there")
		t.exitIs(t.barecIn(opts{input: in("y\n")}, "sessions", "rm", pathBase(d)), 0)
		t.expect(!pathExists(d), "the session is gone")
	})
}

func TestCliFoldWithoutStatusLinesSaysWhatItNeeds(t *testing.T) {
	run(t, func(t *T) {
		path := t.path("transcript.json")
		const text = `{"items": [{"role": "user", "content": "task"}, {"role": "assistant", "content": "done"}]}`
		t.write(path, text)
		r := t.barecIn(opts{input: in("s")}, "fold", path, "1", "-")
		t.exitIs(r, 1)
		t.contains(r.err, "no status line for turn 1")
		t.contains(r.err, "it needs status_line on in the session's config.json")
		t.eq(t.read(path), text)
	})
}

func TestCliACountThatIsNotANumberIsAUsageError(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("sessions", "--limit", "ten")
		t.intEq(r.status, 64)
		t.contains(r.err, "usage: barec sessions")
		r = t.barec("sessions", "--limit", "5x")
		t.intEq(r.status, 64)
		t.contains(r.err, "usage: barec sessions")
		t.intEq(t.barec("sessions", "--limit", "5").status, 0)
	})
}

func TestCliSessionsListKeepsATitleSEscapeSequencesOffTheTerminal(t *testing.T) {
	run(t, func(t *T) {
		// a title is the first words of a message: what it holds must not drive the terminal that lists it
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("--api-base", f.base, "-p", "\x1b]52;c;ZXZpbA==\x07hello there"), 0)
		r := t.barec("sessions")
		t.intEq(r.status, 0)
		t.contains(r.out, "hello there")
		t.lacks(r.out, "\x1b")
	})
}
