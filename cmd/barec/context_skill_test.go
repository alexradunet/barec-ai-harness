// The context skill built into the binary, and `barec fold`, which the model runs through the bash tool.
package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
)

func contextSkillWrite(t *T, root, name, front string) {
	t.Helper()
	t.write(fmt.Sprintf("%s/%s/SKILL.md", root, name), fmt.Sprintf("---\n%s\n---\nBody of %s.\n", front, name))
}

func contextSkillSameFile(a, b string) bool {
	x, errA := readFile(a)
	y, errB := readFile(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

func TestContextSkillTheContextSkillIsBuiltInAndWrittenWhereTheModelCanReadIt(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("skills")
		t.exitIs(r, 0)
		t.contains(r.out, "context  Keep transcript.json small by folding finished turns")
		t.contains(r.out, "(built in)")
		path := pathJoin(t.home, "builtin-skills/context/SKILL.md")
		source := t.rootPath("skills/context/SKILL.md")
		t.expect(contextSkillSameFile(path, source), "the skill is written as it is in the repository")
		t.write(path, "stale")
		t.exitIs(t.barec("skills"), 0)
		t.expect(contextSkillSameFile(path, source), "a stale copy is replaced")
	})
}

func TestContextSkillTheMemorySkillIsBuiltInBesideIt(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("skills")
		t.exitIs(r, 0)
		t.contains(r.out, "memory  Keep what later sessions will need in your memory folder")
		path := pathJoin(t.home, "builtin-skills/memory/SKILL.md")
		t.expect(contextSkillSameFile(path, t.rootPath("skills/memory/SKILL.md")),
			"the skill is written as it is in the repository")
	})
}

func TestContextSkillABuiltInSkillThatCannotBeWrittenIsNotListed(t *testing.T) {
	run(t, func(t *T) {
		if os.Geteuid() == 0 { // root can write into a read-only folder
			return
		}
		folder := pathJoin(t.home, "builtin-skills")
		mkdirP(folder, 0o755)
		os.Chmod(folder, 0o555)
		f := t.fake(`{'content': 'ok'}`)
		r := t.barec("-p", "hi", "--api-base", f.base)
		os.Chmod(folder, 0o755)
		t.exitIs(r, 0)
		t.lacks(content(f.request(0), 1), "builtin-skills")
		t.lacks(content(f.request(0), 1), "<skills>")
		at := strings.Index(r.err, "barec: cannot write ")
		t.require(at >= 0, "barec says what it could not write")
		said := r.err[at:]
		t.contains(said, "builtin-skills/context/SKILL.md: Permission denied")
		// once, however often skills are looked for
		t.expect(!strings.Contains(said[1:], "barec: cannot write "), "it is said once")
	})
}

func TestContextSkillASkillNamedContextReplacesTheBuiltInOne(t *testing.T) {
	run(t, func(t *T) {
		mine := pathJoin(t.home, "skills")
		contextSkillWrite(t, mine, "context", "name: context\ndescription: my own folding")
		f := t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "hi", "--api-base", f.base), 0)
		first := content(f.request(0), 1)
		t.contains(first, fmt.Sprintf("- context: my own folding (%s/context/SKILL.md)", mine))
		t.lacks(first, "builtin-skills/context")
		t.lacks(t.barec("skills").out, "builtin-skills/context")
		contextSkillWrite(t, mine, "context", "name: context\ndescription: off\ndisable-model-invocation: true")
		f = t.fake(`{'content': 'ok'}`)
		t.exitIs(t.barec("-p", "hi", "--api-base", f.base), 0)
		t.lacks(content(f.request(0), 1), "- context:")
	})
}

func TestContextSkillFoldPutsASummaryInPlaceOfTheFinishedTurns(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{'tool_calls': [['bash', {'command': 'echo one'}]]}`,
			`{'tool_calls': [['bash', {'command': 'echo two'}]]}`, `{}`, `{'content': 'ok'}`)
		f.on(2, func(k int, body any) any {
			return bashCall(fmt.Sprintf("barec fold %s/transcript.json 2 - <<'EOF'\n"+
				"hello.txt holds hello; left: nothing\nEOF", t.lastSession()))
		})
		t.exitIs(t.barecIn(opts{env: []string{barecOnPath()}}, "-p", "do it", "--api-base", f.base), 0)
		sent := f.request(3)
		t.eq(roles(sent), "system,user,user,assistant,tool,user,user")
		t.expect(strings.HasSuffix(content(sent, 1), "do it\n"), "the first message ends with the task")
		t.eq(content(sent, 2), "[summary of turns 1-2]\nhello.txt holds hello; left: nothing")
		t.expect(strings.HasPrefix(content(sent, 4), "fold: 7 -> 2 items"), "fold says what it did: "+content(sent, 4))
		t.expect(strings.HasPrefix(content(sent, 5), "[harness] loaded your edited transcript.json (7 -> 2 items"),
			"the harness says it loaded the edit: "+content(sent, 5))
		t.expect(strings.HasPrefix(content(sent, 6), "[harness] turn 3 | "), "the status line: "+content(sent, 6))
	})
}

func TestContextSkillFoldRefusesATurnWithoutAStatusLine(t *testing.T) {
	run(t, func(t *T) {
		f := t.fake(`{}`, `{'content': 'ok'}`)
		f.on(0, func(k int, body any) any {
			return bashCall(fmt.Sprintf("echo x | barec fold %s/transcript.json 7 -", t.lastSession()))
		})
		t.exitIs(t.barecIn(opts{env: []string{barecOnPath()}}, "-p", "do it", "--api-base", f.base), 0)
		sent := f.request(1)
		t.contains(content(sent, -2), "barec fold: no status line for turn 7")
		t.lacks(dump(jobj(sent, "messages")), "loaded your edited")
	})
}

func TestContextSkillFoldWantsATranscriptATurnAndASummary(t *testing.T) {
	run(t, func(t *T) {
		path := t.path("transcript.json")
		t.write(path, `{"items": [{"role": "user", "content": "task"}, `+
			`{"role": "user", "content": "[harness] turn 1 | x"}]}`)
		s, blank := opts{input: in("s")}, opts{input: in(" \n")}
		t.intEq(t.barecIn(s, "fold", path, "one", "-").status, 64)
		r := t.barecIn(blank, "fold", path, "1", "-")
		t.exitIs(r, 1)
		t.contains(r.err, "the summary (-) is empty")
		r = t.barecIn(s, "fold", path, "1", "-")
		t.exitIs(r, 0)
		t.contains(r.out, "fold: 2 -> 2 items")
		items := jeach(jobj(jsonLoadFile(path), "items"))
		t.require(len(items) == 2, "two items are left")
		t.eq(jstr(items[0], "content"), "task")
		t.eq(jstr(items[1], "content"), "[summary of turns 1-1]\ns")
	})
}
