// What the terminal shows, byte for byte: the marks and colors drawn only when color is on, and plain output as it
// always was. Events go straight to (*Renderer).event on a memory buffer.
package main

import (
	"bytes"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"
)

type renderScreen struct {
	r   *Renderer
	buf *bytes.Buffer
}

func renderOpenDisplay(color bool, display *DisplayConfig) *renderScreen {
	s := &renderScreen{buf: &bytes.Buffer{}}
	s.r = newRenderer(s.buf, display)
	s.r.color = color
	s.r.setTheme(0) // 16 colors: the bytes below do not depend on $TERM
	return s
}

func renderOpen(color bool) *renderScreen {
	return renderOpenDisplay(color, nil)
}

func (s *renderScreen) text() string {
	s.r.out.Flush()
	return s.buf.String()
}

func renderEvent(r *Renderer, kind, json string) {
	r.event(kind, asObj(J(json)))
}

func (s *renderScreen) feed(kind, json string) {
	renderEvent(s.r, kind, json)
}

func (s *renderScreen) result(text string) {
	s.r.event("tool_result", newObj().set("result", text))
}

func TestRenderPlainOutputHasNoMarks(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(false)
		s.feed("reasoning", `{'delta': 'hmm\n'}`)
		s.feed("text", `{'delta': 'Looking.'}`)
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'seq 8'}, 'output': '/x'}`)
		s.result("$ seq 8\n1\n2\n3\n4\n5\n6\n7\n8\n[exit 0, 0.0s]")
		t.eq(s.text(), "hmm\n\nLooking.\n\n$ seq 8\n  \xe2\x80\xa6 3 more lines above\n"+
			"  4\n  5\n  6\n  7\n  8\n  [exit 0, 0.0s]\n")
	})
}

func TestRenderCommandOutputSitsOnARail(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': null}`)
		s.result("$ ls\na\n[exit 0, 0.0s]")
		s.result("$ true\n[exit 0, 0.0s]")
		t.eq(s.text(), "\033[1;33m$\033[0m ls\n"+
			"\033[2;33m\xe2\x94\x8c \033[0;2ma\033[0m\n"+
			"\033[2;33m\xe2\x94\x94 \033[0;2m[exit 0, 0.0s]\033[0m\n"+
			"\033[2;33m\xe2\x80\xba \033[0;2m[exit 0, 0.0s]\033[0m\n")
	})
}

func TestRenderADiffIsColoredAndAListIsNot(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.tools = toolsFull
		s.result("$ git diff\ndiff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n keep\n-old\n+new\n" +
			"diff --git a/y b/y\n--- a/y\n+++ b/y\n@@ -1 +1 @@\n-- gone item\n+- new item\n[exit 0, 0.0s]")
		got := s.text()
		t.contains(got, "\033[0;1mdiff --git a/x b/x")
		t.contains(got, "\033[0;1m--- a/x")
		t.contains(got, "\033[0;36m@@ -1,2 +1,2 @@")
		t.contains(got, "\033[0;2m keep")
		t.contains(got, "\033[0;31m-old")
		t.contains(got, "\033[0;32m+new")
		t.contains(got, "\033[0;1m--- a/y")       // a header again: the second file starts over
		t.contains(got, "\033[0;31m-- gone item") // in a hunk: removed, not a header
		t.contains(got, "\033[0;2m[exit 0, 0.0s]")

		list := renderOpen(true)
		list.result("$ cat notes.md\n- one\n+ two\n[exit 0, 0.0s]")
		t.contains(list.text(), "\033[0;2m- one")
		t.contains(list.text(), "\033[0;2m+ two")
	})
}

func TestRenderToolsLevelsChooseHowMuchOutputIsShown(t *testing.T) {
	run(t, func(t *T) {
		many := "$ seq 50\n"
		for i := 1; i <= 50; i++ {
			many += fmt.Sprintf("%d\n", i)
		}
		brief := renderOpen(false)
		brief.r.tools = toolsBrief
		brief.result(many)
		t.eq(brief.text(), "  \xe2\x80\xa6 50 lines of output\n")
		full := renderOpen(false)
		full.r.tools = toolsFull
		full.result(many)
		got := full.text()
		t.contains(got, "  1\n  2\n")
		t.contains(got, "  20\n  \xe2\x80\xa6 10 more lines \xe2\x80\xa6\n  31\n")
		t.contains(got, "  50\n")
		t.lacks(got, "  25\n")
	})
}

func TestRenderEscapesInCommandOutputAreDropped(t *testing.T) {
	run(t, func(t *T) {
		t.eq(stripControls("\033[31mred\033[0m\tx\r\n\033]0;title\aok\033]8;;u\033\\y\xc2\x9b1m\x01"),
			"red    x\noky1m")
		t.eq(stripControls("caf\xc3\xa9 \xe2\x94\x82"), "caf\xc3\xa9 \xe2\x94\x82")
	})
}

// Text that would write the clipboard and clear the screen, in every form an escape can take.
func renderExpectInert(t *T, shown string) {
	t.Helper()
	t.lacks(shown, "\x1b]")
	t.lacks(shown, "\x1b[2J")
	t.lacks(shown, "\xc2\x9b")
	t.lacks(shown, "\a")
}

func TestRenderEscapesInAFormattedReplyAreDropped(t *testing.T) {
	run(t, func(t *T) {
		look := MdLook{color: true, accent: "36", rail: "2;36", base: "34", width: 40}
		text := "a\x1b]52;c;aGk=\a **b\x1b[2J** `c\x1b]52;c;x\x1b\\` [l\x1b[2J](https://x.y/\x1b[2J)\n\n" +
			"| h\x1b[2J |\n|---|\n| \xc2\x9b2Jd |\n\n&#27;]52;c;x&#7; &#x9b;2J\n"
		got := markdownRender(text, &look)
		renderExpectInert(t, got)
		t.contains(got, "\033[0;34ma \033[0;1;34mb\033[0;34m \033[0;36mc\033[0;34m") // its own styles stay
		t.contains(got, "(https://x.y/)")
		t.contains(got, "\xef\xbf\xbd]52;c;x")

		s := renderOpen(true) // held back, then drawn: a cut between two pieces is no way through
		s.r.markdown = true
		s.feed("text", `{'delta': 'one\u001b'}`)
		s.feed("text", `{'delta': ']52;c;aGk=\u0007 two\u001b['}`)
		s.feed("text", `{'delta': '2J three'}`)
		s.r.closeLine()
		renderExpectInert(t, s.text())
		t.contains(s.text(), "\033[0;34mone two three\033[0m\n")
	})
}

func TestRenderEscapesInARawReplyAreDroppedAcrossPieces(t *testing.T) {
	run(t, func(t *T) {
		for i, kind := range []string{"text", "reasoning"} {
			s := renderOpen(true)
			s.r.interactive = true
			s.feed(kind, `{'delta': 'one\u001b'}`)
			s.feed(kind, `{'delta': ']52;c;aG'}`)
			s.feed(kind, `{'delta': 'k=\u001b'}`)
			s.feed(kind, `{'delta': '\\ two\u001b[2'}`)
			s.feed(kind, `{'delta': 'J\tcafé\u009b'}`)
			s.feed(kind, `{'delta': '\u001b]0;never closed\nlast'}`) // loses its line, not the rest
			s.r.closeLine()
			got := s.text()
			renderExpectInert(t, got)
			if i == 1 {
				t.contains(got, "\033[0;2;3mone two\tcaf\xc3\xa9\033[0m\n")
				t.contains(got, "\033[0;2;3mlast\033[0m\n")
			} else {
				t.contains(got, "\033[0;34mone\033[0m")
				t.contains(got, "\033[0;34mlast\033[0m\n")
			}
			t.contains(got, "\tcaf\xc3\xa9")
			t.lacks(got, "never closed")
			t.lacks(got, "52;")
		}
	})
}

func TestRenderAByteThatIsABareC1ControlIsDropped(t *testing.T) {
	run(t, func(t *T) {
		t.eq(stripControls("a\x9b2J \xc2\x1b[m\x9b2J \xc3\x9b \xe2\x9b\x94 \xc2\xa0."),
			"a2J 2J \xc3\x9b \xe2\x9b\x94 \xc2\xa0.")
	})
}

func TestRenderEscapesInANoteAreDropped(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.feed("retry", `{'reason': 'busy\u001b[2J\u001b]52;c;x\u0007', 'wait_s': 1}`)
		t.eq(s.text(), "\033[2mbusy; retrying in 1.0s\033[0m\n")
	})
}

func TestRenderThinkingHasAMarkOrIsHidden(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.feed("reasoning", `{'delta': 'one\ntw'}`)
		s.feed("reasoning", `{'delta': 'o'}`)
		s.feed("text", `{'delta': 'Done.'}`)
		t.eq(s.text(), "\033[2;36m\xe2\x94\x8a \033[0;2;3mone\033[0m\n"+
			"\033[2;36m\xe2\x94\x8a \033[0;2;3mtwo\033[0m\n\nDone.")

		hidden := renderOpen(false)
		hidden.r.showThinking = false
		hidden.feed("reasoning", `{'delta': 'secret'}`)
		hidden.feed("text", `{'delta': 'Done.'}`)
		t.eq(hidden.text(), "Done.")
	})
}

func TestRenderTheReplyHasItsOwnMarkAndColor(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.markdown = true
		s.feed("text", `{'delta': 'Hi\n\nthere'}`)
		s.r.closeLine() // draws what is still held
		got := s.text()
		// each line starts with the mark and is drawn in the reply's color
		t.contains(got, "\033[0;34m\xe2\x9d\xaf \033[0m\033[0;34mHi\033[0m\n")
		t.contains(got, "\033[0;34m\xe2\x9d\xaf \033[0m\033[0;34mthere\033[0m\n")

		plain := renderOpen(false) // without color a reply keeps no mark
		plain.r.markdown = true
		plain.feed("text", `{'delta': 'Hi\n\nthere'}`)
		plain.r.closeLine()
		t.lacks(plain.text(), "\xe2\x9d\xaf")
		t.contains(plain.text(), "Hi")
	})
}

func TestRenderInteractiveWritesStayAtTheMargin(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.interactive = true
		s.r.write("one\n\ntwo")
		s.r.closeLine()
		t.eq(s.text(), "one\n\ntwo\n")

		plain := renderOpen(false) // NO_COLOR and pipes keep their original bytes
		plain.r.interactive = true
		plain.r.write("one\ntwo")
		plain.r.closeLine()
		t.eq(plain.text(), "one\ntwo\n")
	})
}

func TestRenderInteractiveRawRepliesAndThinkingHaveNoRoleMarks(t *testing.T) {
	run(t, func(t *T) {
		reply := renderOpen(true)
		reply.r.interactive = true
		reply.feed("text", `{'delta': 'one\n\ntw'}`)
		reply.feed("text", `{'delta': 'o'}`)
		reply.r.closeLine()
		t.eq(reply.text(), "\033[0;34mone\033[0m\n\n"+
			"\033[0;34mtw\033[0m\033[0;34mo\033[0m\n")

		thinking := renderOpen(true)
		thinking.r.interactive = true
		thinking.feed("reasoning", `{'delta': 'hmm\n\nmore'}`)
		thinking.r.closeLine()
		t.eq(thinking.text(), "\033[0;2;3mhmm\033[0m\n\n"+
			"\033[0;2;3mmore\033[0m\n")
	})
}

func TestRenderStopFlushesHeldMarkdown(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.interactive = true
		s.r.markdown = true
		s.feed("text", `{'delta': 'last'}`)
		t.eq(s.text(), "")
		s.r.stop()
		t.eq(s.text(), "\033[0;34mlast\033[0m\n")
	})
}

func TestRenderInteractiveMarkdownAndToolRowsHaveNoRoleMarks(t *testing.T) {
	run(t, func(t *T) {
		reply := renderOpen(true)
		reply.r.interactive = true
		reply.r.markdown = true
		reply.feed("text", `{'delta': 'Hi\n\nthere'}`)
		reply.r.closeLine()
		t.eq(reply.text(), "\033[0;34mHi\033[0m\n\n\033[0;34mthere\033[0m\n")

		quote := renderOpen(true) // a quote's own Markdown rail remains, at the margin
		quote.r.interactive = true
		quote.r.markdown = true
		quote.feed("text", `{'delta': '> one\n>\n> two'}`)
		quote.r.closeLine()
		t.contains(quote.text(), "\033[0;2;36m\xe2\x94\x82\033[0m\n")
		t.lacks(quote.text(), "  \033[0;2;36m")

		tool := renderOpen(true)
		tool.r.interactive = true
		tool.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': null}`)
		tool.result("$ ls\na\n[exit 0, 0.0s]")
		t.eq(tool.text(), "\033[1;33m[bash]\033[0m ls\n"+
			"  \033[0;2ma\033[0m\n"+
			"  \033[0;2m[exit 0, 0.0s]\033[0m\n")

		unknown := renderOpen(true) // a model-provided name is never terminal text
		unknown.r.interactive = true
		unknown.feed("tool_start", `{'name': 'nope', 'args': {'command': 'true'}, 'output': null}`)
		t.eq(unknown.text(), "\033[1;33m[tool]\033[0m true\n")
	})
}

func TestRenderTheWorkingRowIsErasedByWhatComesNext(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.live = true
		s.r.showThinking = false
		s.r.showBusy("working\xe2\x80\xa6")
		s.feed("reasoning", `{'delta': 'hmm'}`)
		s.feed("reasoning", `{'delta': 'more'}`) // the same label is not drawn again
		s.feed("text", `{'delta': 'Hi'}`)
		s.r.closeLine()
		t.eq(s.text(), "\033[2mworking\xe2\x80\xa6\033[0m\r\033[K"+
			"\033[2mthinking\xe2\x80\xa6\033[0m\r\033[KHi\n")

		off := renderOpen(true) // not live (a headless run): never drawn
		off.r.showBusy("working\xe2\x80\xa6")
		off.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': '/x'}`)
		t.lacks(off.text(), "working")
		t.lacks(off.text(), "running")
	})
}

// The C mark took a flag that wrapped its colors in \001 and \002 for GNU readline's count of the prompt's width;
// the Go line editor measures the prompt itself, so there is one form.
func TestRenderTheUserMarkIsAPromptOnlyInteractively(t *testing.T) {
	run(t, func(t *T) {
		plain, color, other := renderOpen(false), renderOpen(true), renderOpen(true)
		color.r.interactive = true
		t.eq(plain.r.userMarkText(), "> ")
		t.eq(color.r.userMarkText(), "\033[95m>\033[0m ")
		t.eq(other.r.userMarkText(), "\033[95m\xe2\x96\x8c\033[0m ")
	})
}

func TestRenderTheWorkingRowSpinsAndCountsWhileNothingComes(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.live, s.r.animate = true, true
		s.r.showBusy("working\xe2\x80\xa6")
		sleepS(0.3)
		s.r.stop()          // the drawing goroutine reads the clock: it is changed while there is none
		s.r.busySince -= 75 // as if the model had been quiet for over a minute
		s.r.showBusy("thinking\xe2\x80\xa6")
		sleepS(0.2)
		s.feed("text", `{'delta': 'Hi'}`)
		sleepS(0.2) // nothing is drawn once the row is down
		s.r.stop()
		got := s.text()
		t.expect(strings.Count(got, " working\xe2\x80\xa6") >= 3, "frames >= 3")
		t.contains(got, "\r\033[2m\xe2\xa0") // a braille frame starts each redraw
		t.contains(got, " thinking\xe2\x80\xa6 1m 15s\033[0m\033[K")
		t.lacks(got, " working\xe2\x80\xa6\033[0m\033[K\r\033[2m\xe2\xa0\x8b working\xe2\x80\xa6 0s")
		t.expect(strings.HasSuffix(got, "\r\033[KHi"), "ends with the erased row and the reply")
	})
}

func TestRenderOneBlankLineSeparatesBlocks(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(false)
		s.r.out.WriteString("> fix it\n") // the line the person typed, as the line editor leaves it
		s.r.shown()
		s.r.block = blockUser
		s.feed("text", `{'delta': '\n\nLet me'}`) // the model's own leading blank lines go
		s.feed("text", `{'delta': ' look.\n\n'}`) // and its trailing one is not doubled
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': '/x'}`)
		s.result("$ ls\na\n[exit 0, 0.0s]")
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'true'}, 'output': '/x'}`)
		s.result("$ true\n[exit 0, 0.0s]")
		s.feed("text", `{'delta': 'Done.'}`)
		s.r.pad()
		s.r.pad() // one blank line, however often asked
		t.eq(s.text(), "> fix it\n\nLet me look.\n\n$ ls\n  a\n  [exit 0, 0.0s]\n\n$ true\n"+
			"  [exit 0, 0.0s]\n\nDone.\n\n")
	})
}

func TestRenderTheWorkingRowStartsWhereTheNextBlockWill(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(true)
		s.r.live = true
		s.r.out.WriteString("x\n")
		s.r.shown()
		s.r.block = blockUser
		s.r.showBusy("working\xe2\x80\xa6")
		s.feed("text", `{'delta': 'Hi'}`)
		t.eq(s.text(), "x\n\n\033[2mworking\xe2\x80\xa6\033[0m\r\033[KHi")
	})
}

// ---- Markdown -------------------------------------------------------------------------------------------------------

func renderMdPlain(text string) string {
	look := MdLook{color: false, accent: "36", rail: "2;36", width: 80}
	return markdownRender(text, &look)
}

func TestRenderMarkdownMarksGiveWayToStructure(t *testing.T) {
	run(t, func(t *T) {
		t.eq(renderMdPlain("# Title\n\nSome **bold**, *it*, `code` and [a link](https://x.y).\n"),
			"Title\n\nSome bold, it, `code` and a link (https://x.y).\n")
		t.eq(renderMdPlain("- one\n- two\n  - nested\n- [x] done\n\nafter\n"),
			"\xe2\x80\xa2 one\n\xe2\x80\xa2 two\n  \xe2\x80\xa2 nested\n"+
				"\xe2\x80\xa2 \xe2\x98\x91 done\n\nafter\n")
		t.eq(renderMdPlain("3. three\n\n4. four\n   more\n"), "3. three\n\n4. four\n   more\n")
		t.eq(renderMdPlain("> quoted\n> on\n"), "\xe2\x94\x82 quoted\n\xe2\x94\x82 on\n")
		t.eq(renderMdPlain("```sh\nls\n\n  cd x\n```\n"), "\xe2\x96\x8e ls\n\xe2\x96\x8e \n\xe2\x96\x8e   cd x\n")
		t.eq(renderMdPlain("| a | n |\n|---|--:|\n| long | 5 |\n"),
			"a    \xe2\x94\x82 n\n\xe2\x94\x80\xe2\x94\x80\xe2\x94\x80\xe2\x94\x80\xe2\x94\x80\xe2\x94\xbc"+
				"\xe2\x94\x80\xe2\x94\x80\nlong \xe2\x94\x82 5\n")
		t.eq(renderMdPlain("Tom &amp; Jerry &#x2713; <b>raw</b> see https://x.y\n"),
			"Tom & Jerry \xe2\x9c\x93 <b>raw</b> see https://x.y\n")
		t.eq(renderMdPlain(""), "")
	})
}

func TestRenderMarkdownStylesWithColor(t *testing.T) {
	run(t, func(t *T) {
		look := MdLook{color: true, accent: "36", rail: "2;36", width: 40}
		got := markdownRender("## Head\n\n**b** *i* `c` ~~s~~\n\n- item\n", &look)
		t.contains(got, "\033[0;1;36mHead\033[0m\n")
		t.contains(got, "\033[0;1mb\033[0m")
		t.contains(got, "\033[0;3mi\033[0m")
		t.contains(got, "\033[0;36mc\033[0m")
		t.contains(got, "\033[0;9ms\033[0m")
		t.contains(got, "\033[0;36m\xe2\x80\xa2 \033[0mitem\n")
		t.lacks(got, "`")
	})
}

func TestRenderMarkdownReplyColorYieldsToAccents(t *testing.T) {
	run(t, func(t *T) {
		look := MdLook{color: true, accent: "36", rail: "2;36", base: "34", mark: "\xe2\x9d\xaf ", width: 40}
		got := markdownRender("a **b** `c`\n", &look)
		// the mark and the text are the reply's color; bold keeps it, a code span keeps its accent
		t.contains(got, "\033[0;34m\xe2\x9d\xaf \033[0m\033[0;34ma ")
		t.contains(got, "\033[0;1;34mb\033[0;34m")
		t.contains(got, "\033[0;36mc\033[0;34m")
		t.expect(strings.HasSuffix(got, "\033[0m\n"), "no color leaks past the reply")
	})
}

// Not in the C tests: where goldmark reads a text otherwise than md4c did, the reply is drawn as md4c drew it. The
// wanted text is what the C renderer gave for each.
func TestRenderMarkdownIsReadAsMd4cReadIt(t *testing.T) {
	run(t, func(t *T) {
		// HTML is not parsed: Markdown between two tags is still Markdown
		t.eq(renderMdPlain("<div>\nblock *html*\n</div>\n"), "<div>\nblock html\n</div>\n")
		// a box with text right against it is no task
		t.eq(renderMdPlain("- [x] done\n- [x]none\n"), "• ☑ done\n• [x]none\n")
		// a code span keeps its cell whole, and the row its last cell
		t.eq(renderMdPlain("| cmd | what |\n|---|---|\n| `ls | wc` and `p|q` | **z** |\n| ``a ` | b`` | e |\n"),
			"cmd                 │ what\n────────────────────┼─────\n"+
				"`ls | wc` and `p|q` │ z\n`a ` | b`           │ e\n")
		// a bare mailbox is no link, one in angle brackets and a bare site are
		look := MdLook{color: true, accent: "36", rail: "2;36", base: "34"}
		t.eq(markdownRender("to me@x.y or <me@x.y> at www.x.y\n", &look),
			"\033[0;34mto me@x.y or \033[0;4;34mme@x.y\033[0;34m at \033[0;4;34mwww.x.y\033[0;34m\033[0m\n")
	})
}

func renderMdAt(text string, width int, color bool) string {
	look := MdLook{color: color, accent: "36", rail: "2;36", width: width}
	return markdownRender(text, &look)
}

func TestRenderMarkdownBreaksLongLinesBetweenWords(t *testing.T) {
	run(t, func(t *T) {
		t.eq(renderMdAt("one two three four five six\n", 20, false), "one two three four\nfive six\n")
		// the next line keeps the item's indent and the quote's rail
		t.eq(renderMdAt("- one two three four five six\n", 20, false),
			"\xe2\x80\xa2 one two three four\n  five six\n")
		t.eq(renderMdAt("> one two three four five six\n", 20, false),
			"\xe2\x94\x82 one two three four\n\xe2\x94\x82 five six\n")
		// a word made of two spans is one word, and a character of several bytes is one column
		t.eq(renderMdAt("aaaa bbbb **cc**dd eeee ffff\n", 12, false), "aaaa bbbb\nccdd eeee\nffff\n")
		t.eq(renderMdAt("\xc3\xa9\xc3\xa9 \xc3\xa9\xc3\xa9\n", 3, false), "\xc3\xa9\xc3\xa9\n\xc3\xa9\xc3\xa9\n")
		// what has no space to break at is the terminal's; code is as it was written; no width, no breaks
		t.eq(renderMdAt("abcdefghijklmnop qr\n", 5, false), "abcdefghijklmnop\nqr\n")
		t.eq(renderMdAt("```\none two three four five six\n```\n", 20, false),
			"\xe2\x96\x8e one two three four five six\n")
		t.eq(renderMdAt("one two three four five six\n", 0, false), "one two three four five six\n")
		// a style goes on after the break, and does not run over the line's end
		t.eq(renderMdAt("aaaa **bbbb cccc** dd\n", 9, true),
			"aaaa \033[0;1mbbbb\033[0m\n\033[0;1mcccc\033[0m dd\n")
	})
}

// A renderer on a pseudo-terminal 20 columns wide: only a terminal has a width to break lines at.
func renderNarrowOpen(t *T) (*Renderer, int) {
	t.Helper()
	master, slave, err := pty.Open()
	t.require(err == nil, "a pseudo-terminal opens")
	t.require(pty.Setsize(slave, &pty.Winsize{Cols: 20, Rows: 10}) == nil, "it takes a size")
	// reading it stops at what was shown
	fd := int(master.Fd()) // asked once: asking again would make its reads wait again
	t.require(syscall.SetNonblock(fd, true) == nil, "its reads do not wait")
	t.Cleanup(func() { slave.Close(); master.Close() })
	r := newRenderer(slave, nil)
	r.color = false
	return r, fd
}

// What it has shown since it was last asked, without the terminal's carriage returns.
func renderNarrowShown(r *Renderer, master int) string {
	r.out.Flush()
	var shown []byte
	buf := make([]byte, 1024)
	for {
		n, err := syscall.Read(master, buf)
		if n <= 0 || err != nil {
			break
		}
		shown = append(shown, buf[:n]...)
	}
	return strings.ReplaceAll(string(shown), "\r", "")
}

func TestRenderRawTextBreaksBetweenWordsAsItStreams(t *testing.T) {
	run(t, func(t *T) {
		r, master := renderNarrowOpen(t)
		r.markdown = false
		renderEvent(r, "reasoning", `{'delta': 'one two three fo'}`)
		t.eq(renderNarrowShown(r, master), "one two three") // "fo" may go on: held
		renderEvent(r, "reasoning", `{'delta': 'ur five six'}`)
		renderEvent(r, "text", `{'delta': 'seven eight nine ten eleven abcdefghijklmnopqrstuvwxyz'}`)
		r.closeLine()
		t.eq(renderNarrowShown(r, master), " four\nfive six\n\nseven eight nine ten\neleven\n"+
			"abcdefghijklmnopqrstuvwxyz\n")
		r.markdown = true // the formatted reply has the same width
		renderEvent(r, "reasoning", `{'delta': 'hm'}`)
		renderEvent(r, "text", `{'delta': '- one two three four five six'}`)
		r.stop()
		t.eq(renderNarrowShown(r, master), "\nhm\n\n\xe2\x80\xa2 one two three four\n  five six\n")
	})
}

func TestRenderAMarkdownReplyIsDrawnABlockAtATime(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(false)
		s.r.markdown = true
		s.feed("text", `{'delta': '# Ti'}`)
		s.feed("text", `{'delta': 'tle\n\n'}`)
		t.eq(s.text(), "") // the heading might go on: held
		s.feed("text", `{'delta': 'Some **bo'}`)
		t.eq(s.text(), "Title\n")
		s.feed("text", "{'delta': 'ld** text\\n\\n```\\na\\n\\nb'}")
		t.eq(s.text(), "Title\n\nSome bold text\n") // a blank line in a code block ends nothing
		s.feed("text", "{'delta': '\\n```\\n\\n  indented\\n\\nEnd'}")
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': null}`)
		t.eq(s.text(), "Title\n\nSome bold text\n\n\xe2\x96\x8e a\n\xe2\x96\x8e \n\xe2\x96\x8e b\n\n"+
			"indented\n\nEnd\n\n$ ls\n")
		t.expect(s.r.said, "the reply was said")
	})
}

func TestRenderHeldMarkdownIsDrawnWhenTheTurnEnds(t *testing.T) {
	run(t, func(t *T) {
		s := renderOpen(false)
		s.r.markdown = true
		s.feed("text", `{'delta': '1. a\n2. *b*'}`)
		s.r.closeLine()
		t.eq(s.text(), "1. a\n2. b\n")
		s.feed("reasoning", `{'delta': 'hmm'}`) // thinking is never Markdown
		s.feed("text", `{'delta': 'x'}`)
		s.feed("reasoning", `{'delta': '**y**'}`)
		s.r.closeLine()
		t.eq(s.text(), "1. a\n2. b\n\nhmm\n\nx\n\n**y**\n")
	})
}

func TestRenderDisplayColorsOverrideThePaletteAndOutput(t *testing.T) {
	run(t, func(t *T) {
		var display DisplayConfig
		display.colors[roleUser] = "36"
		display.colors[roleChrome] = "35"
		display.colors[roleRail] = "2;35"
		display.colors[roleAdd] = "34"
		display.colors[roleDel] = "33"
		display.colors[roleReply] = "35"
		display.colors[roleTool] = "32"
		s := renderOpenDisplay(true, &display)
		t.eq(s.r.palette[roleUser], "36")
		t.eq(s.r.palette[roleChrome], "35")
		t.eq(s.r.palette[roleRail], "2;35")
		t.eq(s.r.palette[roleAdd], "34")
		t.eq(s.r.palette[roleDel], "33")
		t.eq(s.r.palette[roleReply], "35")
		t.eq(s.r.palette[roleTool], "32")
		s.r.interactive = true
		t.eq(s.r.userMarkText(), "\033[36m>\033[0m ")
		s.feed("text", `{'delta': 'Hi'}`)
		s.r.closeLine()
		t.contains(s.text(), "\033[0;35mHi\033[0m")
		s.feed("tool_start", `{'name': 'bash', 'args': {'command': 'ls'}, 'output': null}`)
		t.contains(s.text(), "\033[1;32m[bash]\033[0m ls")
	})
}

func TestRenderOsc11RepliesAreIncrementalAndClassified(t *testing.T) {
	run(t, func(t *T) {
		dark := []byte("\x1b]11;rgb:0000/0000/0000\a")
		light := []byte("\x1b]11;rgb:ffff/ffff/ffff\x1b\\")
		for i := range len(dark) {
			theme, _ := osc11Theme(dark[:i])
			t.intEq(theme, osc11Incomplete)
		}
		for i := range len(light) {
			theme, _ := osc11Theme(light[:i])
			t.intEq(theme, osc11Incomplete)
		}
		theme, used := osc11Theme(dark)
		t.intEq(theme, osc11Dark)
		t.intEq(used, len(dark))
		theme, used = osc11Theme(light)
		t.intEq(theme, osc11Light)
		t.intEq(used, len(light))
		theme, _ = osc11Theme([]byte("\x1b]11;rgb:f/f/f\a"))
		t.intEq(theme, osc11Light)
		theme, _ = osc11Theme([]byte("\x1b]11;rgb:0/0/0\a"))
		t.intEq(theme, osc11Dark)
		theme, used = osc11Theme([]byte("\x1b]11;rgb:ffff/ffff/ffff\aXYZ"))
		t.intEq(theme, osc11Light)
		t.intEq(used, len(dark))
		for _, bad := range []string{"\x1b]10;rgb:0/0/0\a", "\x1b]11;rgb:00000/0/0\a", "\x1b]11;rgb:0/0\a",
			"\x1b]11;rgb:0/0/0x\a", "\x1b]11;rgb:0/0/0\x1bX", "\x1b]11;rgb:0//0\a"} {
			theme, _ = osc11Theme([]byte(bad))
			t.intEq(theme, osc11Invalid)
		}
	})
}

// ---- ported from hax: control sequences, whole and in pieces of any size ----

func TestRenderControlSequencesAreDroppedHoweverTheyAreCut(t *testing.T) {
	run(t, func(t *T) {
		cases := [][2]string{
			{"a\033[1;31mred\033[0mb", "aredb"},
			{"a\033]0;title\ab", "ab"},                                // OSC ended by BEL, by ST
			{"a\033]52;c;ZXZpbA==\033\\b", "ab"},                      // a write to the clipboard
			{"a\033Pq#0\033\\b\033_apc\033\\c\033^pm\033\\d", "abcd"}, // DCS, APC, PM
			{"a\033(Bb\033cc", "abc"},                                 // a character set, a reset
			{"one\r\ntwo\rthree\b\f\v\016\017\177", "one\ntwothree"},
			{"a\033[31\nb", "a\nb"}, // unfinished: a newline ends it
			{"a\033]0;never ended\nb", "a\nb"},
			{"caf\xc3\xa9 \xe2\x9c\x93", "caf\xc3\xa9 \xe2\x9c\x93"},
			{"a\xc2\x9b31mb", "a31mb"}, // CSI as one character
			{"end\033[", "end"},
		}
		for _, c := range cases {
			text := []byte(c[0])
			for step := 1; step <= len(text); step++ {
				var f ControlFilter
				var out []byte
				for at := 0; at < len(text); at += step {
					f.stripFeed(text[at:min(at+step, len(text))], &out)
				}
				t.eq(string(out), c[1])
			}
		}
	})
}
