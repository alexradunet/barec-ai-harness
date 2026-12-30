// What the agent does, as lines of a scrolling terminal: the reply as it streams, each command and the end of its
// output, context edits and retries. Used by headless runs (on stderr) and by the interactive session.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	shownLines = 6  // of a command's output; the whole of it is in log/outputs
	fullHead   = 20 // /tools full: the start of a long output, and its end
	fullTail   = 20
)

// Palette is one color per role, as SGR parameters, so that a reply and a command's run are told apart at a glance:
// what you sent, the Markdown accents of a reply, its rails, the diff's added and removed lines, the reply's own text
// and mark, and a command with its output.
type Palette [nRoles]string

// 256-color indexes follow hax, which picked them to read on a dark and on a light background.
var palettes = []Palette{
	{"95", "36", "2;36", "32", "31", "34", "33"},                                     // 16 colors
	{"38;5;173", "38;5;37", "38;5;66", "38;5;34", "38;5;160", "38;5;75", "38;5;185"}, // 256, dark background
	{"38;5;130", "38;5;30", "38;5;66", "38;5;28", "38;5;124", "38;5;25", "38;5;100"}, // 256, light background
}

const (
	railFirst = "┌ "
	railMid   = "│ "
	railLast  = "└ "
	railOne   = "› "
	thinkMark = "┊ " // outside the interactive display
	replyMark = "❯ " // outside the interactive display
	userMark  = "▌"  // outside the interactive display
)

const (
	toolsBrief = iota // how much of a command's output is shown
	toolsTail
	toolsFull
)

// What was shown last, so that one blank line separates what the person sent, thinking, the reply, each command.
const (
	blockNone = iota
	blockUser
	blockThink
	blockText
	blockTool
	blockToolDone
	blockNote
)

// ControlFilter is stripFeed's place in a text that comes in pieces; zero at its start.
type ControlFilter struct {
	state, tail int  // cf* below; bytes the UTF-8 character still needs
	c2          bool // 0xc2 came: a C1 control or a character, as the next byte says
}

// Renderer draws on one output.
type Renderer struct {
	out          *bufio.Writer
	fd           int // of out when it is a file, else -1
	display      *DisplayConfig
	palette      Palette
	color        bool
	midline      bool
	thinking     bool
	interactive  bool // the margin-aligned scrolling REPL, not another front end
	said         bool // reply text was shown since this was last cleared
	theme        int  // the palette when color is on: 16 colors, 256 on dark, 256 on light
	themeAuto    bool // may OSC 11 choose dark/light
	wide         bool // whether the 256-color palettes exist
	tools        int  // tools*; only what the person sees: the model's copy is whole
	showThinking bool
	live         bool   // may draw the working row, which is erased before the next output
	animate      bool   // the working row spins and counts the seconds; stop ends that
	busy         string // the working row on screen, or ""
	busySince    float64
	block        int    // block*
	fresh        bool   // the block has shown nothing yet: blank lines it starts with are dropped
	newlines     int    // at the end of what was shown; 2 or more: a blank line is already there
	markdown     bool   // the reply is drawn from its Markdown, a block at a time
	md           []byte // reply text not drawn yet: the block still coming
	held         string // raw text not shown yet: spaces and the word still coming after them
	col          int    // columns of raw text shown on this line
	mdScan       int    // in md: the start of the first line not looked at
	mdFence      byte   // in a fenced code block: its character, ` or ~
	mdFenceLen   int
	mdBlank      bool // the last line looked at was blank
	mdDrawing    bool
	filter       ControlFilter // of the raw reply or thinking being streamed
}

func lightBackgroundEnv() bool {
	fgbg := os.Getenv("COLORFGBG")
	return strings.HasSuffix(fgbg, ";7") || strings.HasSuffix(fgbg, ";15")
}

func (r *Renderer) setTheme(theme int) {
	if theme < 0 || theme >= len(palettes) {
		theme = 0
	}
	r.theme = theme
	r.palette = palettes[theme]
	if r.display == nil {
		return
	}
	for role, sgr := range r.display.colors {
		if sgr != "" {
			r.palette[role] = sgr
		}
	}
}

// newRenderer draws on out; display may be nil.
func newRenderer(out io.Writer, display *DisplayConfig) *Renderer {
	r := &Renderer{out: bufio.NewWriterSize(out, 65536), fd: -1, display: display}
	if f, ok := out.(*os.File); ok {
		r.fd = int(f.Fd())
	}
	tty := r.fd >= 0 && isatty(r.fd)
	term, colorterm := os.Getenv("TERM"), os.Getenv("COLORTERM")
	_, noColor := os.LookupEnv("NO_COLOR")
	r.wide = strings.Contains(term, "256color") || colorterm != ""
	r.color = tty && !noColor && term != "" && term != "dumb"
	r.themeAuto = display == nil || display.theme == displayThemeAuto
	theme := 0
	if r.wide {
		switch {
		case display != nil && display.theme == displayThemeDark:
			theme = 1
		case display != nil && display.theme == displayThemeLight:
			theme = 2
		case lightBackgroundEnv():
			theme = 2
		default:
			theme = 1
		}
	}
	r.setTheme(theme)
	r.tools = toolsTail
	r.showThinking = true
	r.markdown = tty // a person reads it; a pipe or a file gets the text as written
	return r
}

func oscHex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

const (
	osc11Invalid    = -1
	osc11Incomplete = 0
	osc11Dark       = 1
	osc11Light      = 2
)

// osc11Theme parses one xterm background reply, including a partial one. Components may have 1-4 hex digits; both
// BEL and ST terminators are accepted. used is its length when a complete reply returns dark or light. The luma
// threshold is middle gray.
func osc11Theme(data []byte) (theme, used int) {
	const prefix = "\x1b]11;rgb:"
	at := 0
	for ; at < len(prefix); at++ {
		if at == len(data) {
			return osc11Incomplete, 0
		}
		if data[at] != prefix[at] {
			return osc11Invalid, 0
		}
	}
	var rgb [3]uint64
	for i := range 3 {
		var value uint64
		digits := 0
		for at < len(data) && digits < 4 && oscHex(data[at]) >= 0 {
			value = value*16 + uint64(oscHex(data[at]))
			at++
			digits++
		}
		if at < len(data) && oscHex(data[at]) >= 0 {
			return osc11Invalid, 0
		}
		if digits == 0 {
			if at == len(data) {
				return osc11Incomplete, 0
			}
			return osc11Invalid, 0
		}
		if at == len(data) {
			return osc11Incomplete, 0
		}
		if i < 2 {
			if data[at] != '/' {
				return osc11Invalid, 0
			}
			at++
		}
		rgb[i] = value * 65535 / (uint64(1)<<(4*digits) - 1)
	}
	if data[at] == '\a' {
		at++
	} else {
		if data[at] != '\x1b' {
			return osc11Invalid, 0
		}
		at++
		if at == len(data) {
			return osc11Incomplete, 0
		}
		if data[at] != '\\' {
			return osc11Invalid, 0
		}
		at++
	}
	if luma := (2126*rgb[0] + 7152*rgb[1] + 722*rgb[2]) / 10000; luma >= 32768 {
		return osc11Light, at
	}
	return osc11Dark, at
}

func (r *Renderer) write(text string) {
	for text != "" {
		line, rest, nl := strings.Cut(text, "\n")
		r.out.WriteString(line)
		r.midline = line != ""
		if !nl {
			break
		}
		r.out.WriteByte('\n')
		r.midline = false
		text = rest
	}
}

// ---- the working row ------------------------------------------------------------------------------------------------
// It has no newline: the next output takes its place. While a server's first byte is awaited nothing else happens to
// animate from, so a goroutine of its own redraws the row. It draws only while the row is up, and the row is taken
// down under the same lock before anything else is written.

var spin struct {
	mu   sync.Mutex
	r    *Renderer
	stop chan struct{}
	done chan struct{}
}

var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const (
	frameS       = 0.08
	showElapsedS = 10 // a short wait needs no clock
)

// drawBusy draws the row as it is now; with the lock held.
func (r *Renderer) drawBusy() {
	now := monoS()
	took := int(now - r.busySince)
	elapsed := ""
	if took >= 60 {
		elapsed = fmt.Sprintf(" %dm %02ds", took/60, took%60)
	} else if took >= showElapsedS {
		elapsed = fmt.Sprintf(" %ds", took)
	}
	fmt.Fprintf(r.out, "\r\033[2m%s %s%s\033[0m\033[K", frames[int64(now/frameS)%10], r.busy, elapsed)
	r.out.Flush()
}

func spinLoop(stop, done chan struct{}) {
	tick := time.NewTicker(time.Duration(frameS * float64(time.Second)))
	defer tick.Stop()
	defer close(done)
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			spin.mu.Lock()
			if spin.r != nil && spin.r.busy != "" {
				spin.r.drawBusy()
			}
			spin.mu.Unlock()
		}
	}
}

func spinStart(r *Renderer) {
	spin.mu.Lock()
	defer spin.mu.Unlock()
	spin.r = r
	if spin.stop == nil {
		spin.stop, spin.done = make(chan struct{}), make(chan struct{})
		go spinLoop(spin.stop, spin.done)
	}
}

// stop ends the working row's animation and shows what was held back.
func (r *Renderer) stop() {
	spin.mu.Lock()
	stop, done := spin.stop, spin.done
	spin.stop, spin.done = nil, nil
	if spin.r == r {
		spin.r = nil
	}
	spin.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	if len(r.md) > 0 || r.held != "" {
		r.closeLine() // stopping must not drop the last held-back text
	}
	r.md = nil
}

func (r *Renderer) unbusy() {
	if r.busy == "" {
		return
	}
	spin.mu.Lock()
	r.out.WriteString("\r\033[K")
	r.busy = ""
	spin.mu.Unlock()
}

// showBusy puts up the working row saying label.
func (r *Renderer) showBusy(label string) {
	if !r.live || !r.color || r.midline || r.busy == label {
		return
	}
	if r.busy == "" && r.block != blockTool {
		r.pad() // where the next block will start
	}
	if r.animate {
		spinStart(r)
	}
	spin.mu.Lock()
	if r.busy != "" && !r.animate {
		r.out.WriteString("\r\033[K")
	}
	if r.busy == "" {
		r.busySince = monoS() // working, then thinking: one wait, one clock
	}
	r.busy = label
	if r.animate {
		r.drawBusy()
	} else {
		fmt.Fprintf(r.out, "\033[2m%s\033[0m", label)
	}
	r.out.Flush()
	spin.mu.Unlock()
}

func (r *Renderer) closeLine() {
	r.markdownFlush()
	r.unbusy()
	r.rawFlush()
	if r.midline {
		if r.color && r.thinking {
			r.out.WriteString("\033[0m\n")
		} else {
			r.out.WriteString("\n")
		}
		r.newlines = 1
	}
	r.midline, r.thinking = false, false
	r.col = 0
	r.out.Flush()
}

func (r *Renderer) dim(text string) {
	r.closeLine()
	clean := stripControls(text) // a server's error, a title
	if r.color {
		r.out.WriteString("\033[2m")
	}
	r.write(clean)
	if r.color {
		r.out.WriteString("\033[0m")
	}
	r.out.WriteByte('\n')
	r.midline = false
	r.shown()
	r.out.Flush()
}

// shown: a line was written past the renderer.
func (r *Renderer) shown() {
	r.newlines = 1
}

// pad leaves one blank line, unless one is there.
func (r *Renderer) pad() {
	r.unbusy()
	r.closeLine()
	if r.newlines == 1 {
		r.out.WriteByte('\n')
	}
	if r.newlines != 0 {
		r.newlines = 2
	}
	r.out.Flush()
}

// beginBlock: a block of another kind (or another command, or note) starts after a blank line.
func (r *Renderer) beginBlock(kind int) {
	r.unbusy()
	if r.block == kind && kind != blockTool && kind != blockNote {
		return
	}
	r.closeLine()
	if r.block != blockNone {
		r.pad()
	}
	r.block = kind
	r.fresh = true
	r.filter = ControlFilter{} // a sequence left open does not go on in another block
}

// userMarkText is what starts a line the person typed.
func (r *Renderer) userMarkText() string {
	if !r.color {
		return "> "
	}
	mark := userMark
	if r.interactive {
		mark = ">"
	}
	return fmt.Sprintf("\033[%sm%s\033[0m ", r.palette[roleUser], mark)
}

func kfmt(n float64) string {
	switch {
	case n >= 1e6:
		return fmt.Sprintf("%.1fM", n/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fK", n/1e3)
	}
	return fmt.Sprintf("%d", int64(n))
}

// editNote is what a context edit did: "120 → 40 items".
func editNote(data *Obj) string {
	return fmt.Sprintf("%d → %d items", int(jnum(data, "items_before", 0)), int(jnum(data, "items_after", 0)))
}

// ---- text from outside ----------------------------------------------------------------------------------------------
// What the model, a server or a command wrote must not drive the terminal: an escape sequence in it could write the
// clipboard, clear the screen or break the lines drawn around it.

const (
	cfText = iota
	cfEsc
	cfCSI
	cfString
)

// filterText takes a byte outside an escape sequence. C1 controls go in both their forms, the UTF-8 one (0xc2, then
// 0x80-0x9f) and the bare byte, so a byte that continues no character is dropped and 0xc2 waits for the one after
// it.
func (f *ControlFilter) filterText(c byte, out *[]byte) {
	tail, afterC2 := c >= 0x80 && c < 0xc0, f.c2
	f.c2 = false
	switch {
	case afterC2 && tail:
		if c < 0xa0 {
			return
		}
		*out = append(*out, 0xc2)
	case tail:
		if f.tail == 0 {
			return
		}
		f.tail--
	default:
		switch {
		case c >= 0xf0:
			f.tail = 3
		case c >= 0xe0:
			f.tail = 2
		case c > 0xc2:
			f.tail = 1
		default:
			f.tail = 0
		}
		f.c2 = c == 0xc2
		if f.c2 || (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
			return
		}
	}
	*out = append(*out, c)
}

// stripFeed adds text to out without its control sequences and characters; newlines and tabs stay. f, zero to begin
// with, carries a sequence cut between two pieces. A newline ends any sequence: what follows is harmless without the
// start, and an unfinished one must not hide the rest of the text.
func (f *ControlFilter) stripFeed(text []byte, out *[]byte) {
	for _, c := range text {
		switch {
		case c == 0x1b: // also in a sequence: ESC \ is how a string ends
			*f = ControlFilter{state: cfEsc}
		case c == '\n' || f.state == cfText || (f.state != cfString && c >= 0x80):
			f.state = cfText
			f.filterText(c, out)
		case f.state == cfEsc:
			if c == '[' {
				f.state = cfCSI
			} else if c != 0 && strings.IndexByte("]PX^_", c) >= 0 { // OSC, DCS, SOS, PM, APC
				f.state = cfString
			} else if c >= 0x30 { // below: an intermediate byte, more comes
				f.state = cfText
			}
		case f.state == cfCSI:
			if c >= 0x40 {
				f.state = cfText
			}
		case c == '\a':
			f.state = cfText
		}
	}
}

// stripControls passes a whole text through the filter, for a line of its own: tabs become spaces, so that its width
// can be counted.
func stripControls(s string) string {
	var f ControlFilter
	var clean []byte
	f.stripFeed([]byte(s), &clean)
	return strings.ReplaceAll(string(clean), "\t", "    ")
}

// ---- diffs: a display-only guess at bash output, as hax's diff_line_classify ----------------------------------------

const (
	linePlain = iota
	lineHeader
	lineHunk
	lineAdd
	lineDel
	lineNote = -1 // a note of what was left out
)

func hunkHeader(line string) bool {
	return strings.HasPrefix(line, "@@ -") && strings.Contains(line[4:], " +") && strings.Contains(line[4:], " @@")
}

// isDiff: only output with a hunk header or a git file header is a diff: a list of "- item" lines is not.
func isDiff(lines []string) bool {
	for _, line := range lines {
		if hunkHeader(line) || strings.HasPrefix(line, "diff --git ") {
			return true
		}
	}
	return false
}

var diffHeads = []string{"--- ", "+++ ", "index ", "new file", "deleted file", "similarity ", "rename ", "old mode",
	"new mode"}

func classify(line string, inHunk *bool) int {
	if strings.HasPrefix(line, "diff --git ") {
		*inHunk = false
		return lineHeader
	}
	if hunkHeader(line) {
		*inHunk = true
		return lineHunk
	}
	if !*inHunk {
		for _, head := range diffHeads {
			if strings.HasPrefix(line, head) {
				return lineHeader
			}
		}
		return linePlain
	}
	switch {
	case strings.HasPrefix(line, "+"):
		return lineAdd
	case strings.HasPrefix(line, "-"):
		return lineDel
	case strings.HasPrefix(line, "\\"):
		return lineHunk
	case line != "" && line[0] != ' ':
		*inHunk = false // past the hunk: "[exit 0, 0.1s]"
	}
	return linePlain
}

// ---- streaming ------------------------------------------------------------------------------------------------------

func (r *Renderer) columns() int {
	return termColumns(r.fd)
}

// mdDraw draws the first n bytes of the held-back reply text. Each piece is a whole Markdown document, so it starts
// where no block of the one before can go on.
func (r *Renderer) mdDraw(n int) {
	text := string(r.md[:n])
	r.md = append(r.md[:0], r.md[n:]...)
	r.mdScan = max(r.mdScan-n, 0)
	cols := r.columns()
	look := MdLook{color: r.color, accent: r.palette[roleChrome], rail: r.palette[roleRail], width: cols}
	if r.color {
		look.base = r.palette[roleReply]
		if !r.interactive {
			look.mark = replyMark
		}
	}
	if reserved := utf8Len(look.mark); cols > reserved {
		look.width = cols - reserved // the mark takes the first columns
	}
	out := markdownRender(text, &look)
	if out == "" {
		return
	}
	r.mdDrawing = true // what beginBlock closes is the line before, not the rest of this text
	r.beginBlock(blockText)
	if !r.fresh {
		r.pad()
	}
	r.mdDrawing = false
	r.fresh = false
	r.out.WriteString(out)
	r.midline = false
	r.newlines = 1
	r.out.Flush()
}

// markdownFlush draws the reply text held back, if any.
func (r *Renderer) markdownFlush() {
	if r.mdDrawing {
		return
	}
	if len(r.md) > 0 {
		r.mdDraw(len(r.md))
	}
	r.mdScan = 0
	r.mdFence = 0
	r.mdBlank = false
}

// mdFenceLine: a fence line opens or closes a code block: up to three spaces, then three or more ` or ~.
func (r *Renderer) mdFenceLine(line []byte) {
	i := 0
	for i < 3 && i < len(line) && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return
	}
	c, run := line[i], 0
	for i+run < len(line) && line[i+run] == c {
		run++
	}
	if run < 3 {
		return
	}
	if r.mdFence == 0 {
		r.mdFence, r.mdFenceLen = c, run
		return
	}
	if c != r.mdFence || run < r.mdFenceLen {
		return
	}
	if len(bytes.Trim(line[i+run:], " \t\r")) == 0 {
		r.mdFence = 0
	}
}

// mdFeed: reply text is held back until its block is whole: a blank line, then a line that starts at the margin,
// outside a code block. Then all before that line is drawn.
func (r *Renderer) mdFeed(delta string) {
	if strings.Trim(delta, " \t\r\n") != "" {
		r.said = true
	}
	r.md = append(r.md, delta...)
	cut := 0
	for {
		at := r.mdScan
		if at < len(r.md) && r.mdBlank && r.mdFence == 0 && strings.IndexByte(" \t\r\n", r.md[at]) < 0 {
			cut = at
		}
		nl := bytes.IndexByte(r.md[at:], '\n')
		if nl < 0 {
			break
		}
		line := r.md[at : at+nl]
		r.mdFenceLine(line)
		r.mdBlank = len(bytes.TrimLeft(line, " \t\r")) == 0
		r.mdScan = at + nl + 1
	}
	if cut > 0 {
		r.mdDraw(cut)
	}
}

func (r *Renderer) rawWrite(text string, thinking bool) {
	if text == "" {
		return
	}
	replyColor := !thinking && r.color && r.interactive
	if replyColor {
		fmt.Fprintf(r.out, "\033[0;%sm", r.palette[roleReply])
	}
	r.out.WriteString(text)
	if replyColor {
		r.out.WriteString("\033[0m")
	}
}

// streamRaw: raw replies and reasoning stream at the margin in the interactive display.
func (r *Renderer) streamRaw(delta string, thinking bool) {
	for delta != "" {
		continuing := r.midline
		line, rest, nl := strings.Cut(delta, "\n")
		if !continuing && (line != "" || !r.interactive) && thinking && r.color {
			if r.interactive {
				r.out.WriteString("\033[0;2;3m")
			} else {
				fmt.Fprintf(r.out, "\033[%sm"+thinkMark+"\033[0;2;3m", r.palette[roleRail])
			}
		}
		r.rawWrite(line, thinking)
		r.midline = !nl
		if nl {
			if thinking && r.color && (continuing || line != "" || !r.interactive) {
				r.out.WriteString("\033[0m\n")
			} else {
				r.out.WriteByte('\n')
			}
		}
		delta = rest
	}
}

// rawWidth is the columns raw text has on a terminal, beside the thinking mark; 0 when not a terminal: nothing is
// wrapped.
func (r *Renderer) rawWidth(thinking bool) int {
	cols, mark := r.columns(), 0
	if thinking && r.color && !r.interactive {
		mark = utf8Len(thinkMark)
	}
	if cols > mark {
		return cols - mark
	}
	return 0
}

// heldOut: the held word goes to out: on the line as it is, or on the next one when it would cross the terminal's
// edge.
func (r *Renderer) heldOut(width int, out *strings.Builder) {
	if r.held == "" {
		return
	}
	word := strings.TrimLeft(r.held, " ")
	cols := utf8Len(r.held)
	if width > 0 && word != "" && r.col != 0 && r.col+cols > width {
		out.WriteByte('\n')
		out.WriteString(word)
		r.col = utf8Len(word)
	} else {
		out.WriteString(r.held)
		r.col += cols
	}
	r.held = ""
}

// wrapFeed: raw text is shown as it comes. Only the word still coming is held back, so that the terminal does not cut
// it at its edge: where it goes is known when it ends. Returns what can be shown now.
func (r *Renderer) wrapFeed(text string, width int) string {
	var out strings.Builder
	for i := range len(text) {
		c := text[i]
		if c == '\n' {
			r.heldOut(width, &out)
			out.WriteByte('\n')
			r.col = 0
			continue
		}
		if c == ' ' && r.held != "" && r.held[len(r.held)-1] != ' ' {
			r.heldOut(width, &out)
		}
		r.held += text[i : i+1] // a byte of a character: string(c) would encode it again
	}
	if width <= 0 {
		r.heldOut(width, &out)
	}
	return out.String()
}

// rawFlush: the end of a block: the last word has no space after it to send it out.
func (r *Renderer) rawFlush() {
	var out strings.Builder
	r.heldOut(r.rawWidth(r.thinking), &out)
	r.streamRaw(out.String(), r.thinking)
}

// streamClean shows what is left of a raw piece without its control sequences: also when stderr is a file or a pipe,
// as with a command's output, because a log of the run is read in a terminal later. The bytes as written are in the
// session.
func (r *Renderer) streamClean(piece string, thinking bool) {
	if r.fresh {
		piece = strings.TrimLeft(piece, "\n") // the blank line is the renderer's
	}
	if piece == "" {
		return
	}
	r.fresh = false
	if !thinking {
		r.said = true
	}
	r.thinking = thinking
	text := r.wrapFeed(piece, r.rawWidth(thinking))
	if text == "" {
		return
	}
	trailing := len(text) - len(strings.TrimRight(text, "\n"))
	if trailing == len(text) {
		r.newlines += trailing
	} else {
		r.newlines = trailing
	}
	r.streamRaw(text, thinking)
	if r.midline {
		r.newlines = 0
	}
	r.out.Flush()
}

func (r *Renderer) streamPiece(delta string, thinking bool) {
	if delta == "" {
		return
	}
	if !thinking && r.markdown {
		r.mdFeed(delta)
		return
	}
	if thinking {
		r.markdownFlush() // the reply so far comes before it
	}
	if thinking && !r.showThinking {
		r.showBusy("thinking…")
		return
	}
	kind := blockText
	if thinking {
		kind = blockThink
	}
	r.beginBlock(kind)
	var clean []byte
	r.filter.stripFeed([]byte(delta), &clean)
	r.streamClean(string(clean), thinking)
}

// ---- a command's output ---------------------------------------------------------------------------------------------

type outRow struct {
	text string
	kind int // line*
}

func (r *Renderer) showRow(row outRow, at, n, width int) {
	cut := utf8Clip(row.text, width)
	style := "2"
	switch row.kind {
	case lineAdd:
		style = r.palette[roleAdd]
	case lineDel:
		style = r.palette[roleDel]
	case lineHunk:
		style = r.palette[roleChrome]
	case lineHeader:
		style = "1"
	}
	switch {
	case !r.color:
		fmt.Fprintf(r.out, "  %s\n", cut)
	case r.interactive:
		fmt.Fprintf(r.out, "  \033[0;%sm%s\033[0m\n", style, cut)
	default:
		rail := railMid
		switch {
		case n == 1:
			rail = railOne
		case at == 0:
			rail = railFirst
		case at+1 == n:
			rail = railLast
		}
		fmt.Fprintf(r.out, "\033[2;%sm%s\033[0;%sm%s\033[0m\n", r.palette[roleTool], rail, style, cut)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (r *Renderer) showResult(result string) {
	r.closeLine()
	// the model's copy starts with "$ command": the person has just seen that line
	body := result
	if strings.HasPrefix(body, "$ ") {
		_, body, _ = strings.Cut(body, "\n")
	}
	var lines []string
	if clean := stripControls(body); clean != "" {
		lines = strings.Split(strings.TrimSuffix(clean, "\n"), "\n")
	}
	n := len(lines)
	kinds := make([]int, n)
	diff, inHunk := r.color && isDiff(lines), false
	for i := range lines {
		if diff {
			kinds[i] = classify(lines[i], &inHunk)
		}
	}
	// which lines: the end of the output, or in full its start and end, or none
	head, skip := 0, 0
	switch {
	case r.tools == toolsBrief:
		skip = n
	case r.tools == toolsTail:
		skip = max(n-shownLines, 0)
	case !diff && n > fullHead+fullTail:
		head, skip = fullHead, n-fullHead-fullTail
	}
	var rows []outRow
	for i := range head {
		rows = append(rows, outRow{lines[i], kinds[i]})
	}
	switch {
	case skip > 0 && r.tools == toolsBrief:
		rows = append(rows, outRow{fmt.Sprintf("… %d line%s of output", skip, plural(skip)), lineNote})
	case skip > 0 && head > 0:
		rows = append(rows, outRow{fmt.Sprintf("… %d more line%s …", skip, plural(skip)), lineNote})
	case skip > 0:
		rows = append(rows, outRow{fmt.Sprintf("… %d more line%s above", skip, plural(skip)), lineNote})
	}
	for i := head + skip; i < n; i++ {
		rows = append(rows, outRow{lines[i], kinds[i]})
	}
	cols := 0
	if r.color {
		cols = r.columns()
	}
	width := 200
	if available := cols - 2; cols > 22 && available > 0 && available < 200 {
		width = available
	}
	for i, row := range rows {
		r.showRow(row, i, len(rows), width)
	}
	if len(rows) > 0 {
		r.shown()
	}
	r.out.Flush()
}

func (r *Renderer) toolStart(data *Obj) {
	r.beginBlock(blockTool)
	raw, ok := jstrOk(data.get("args"), "command")
	if !ok {
		raw = jsonDump(data.get("args"), 0)
	}
	text, rest, more := strings.Cut(stripControls(raw), "\n")
	more = more && rest != "" || more
	cut, tail := utf8Clip(text, 200), ""
	if more {
		tail = " …"
	}
	switch {
	case r.color && r.interactive:
		label := "tool"
		if jstr(data, "name") == "bash" {
			label = "bash"
		}
		fmt.Fprintf(r.out, "\033[1;%sm[%s]\033[0m %s%s\n", r.palette[roleTool], label, cut, tail)
	case r.color:
		fmt.Fprintf(r.out, "\033[1;%sm$\033[0m %s%s\n", r.palette[roleTool], cut, tail)
	default:
		fmt.Fprintf(r.out, "$ %s%s\n", cut, tail)
	}
	r.shown()
	r.out.Flush()
	if output := data.get("output"); output != nil && !isNull(output) {
		r.showBusy("running…")
	}
}

// event draws one thing the agent reports: it is an Agent's observer.
func (r *Renderer) event(kind string, data *Obj) {
	switch kind {
	case "text", "reasoning":
		r.streamPiece(jstr(data, "delta"), kind == "reasoning")
	case "tool_start":
		r.toolStart(data)
	case "tool_result":
		r.showResult(jstr(data, "result"))
		r.block = blockToolDone
		r.showBusy("working…") // the model is called again with what the command said
	case "transcript_edit":
		r.beginBlock(blockNote)
		r.dim("context edited: " + editNote(data))
		r.showBusy("working…")
	case "retry":
		reason, ok := jstrOk(data, "reason")
		if !ok {
			reason = "the call failed"
		}
		r.beginBlock(blockNote)
		r.dim(fmt.Sprintf("%s; retrying in %.1fs", reason, jnum(data, "wait_s", 0)))
		r.showBusy("working…")
	}
}

// statusText is the line under a finished turn: model, context used, tokens of the session.
func statusText(a *Agent) string {
	in, last := float64(a.metaInt("input_tokens")), float64(a.metaInt("last_context_tokens"))
	window := jnum(a.cfg, "context_window", 0)
	cached := ""
	if in > 0 {
		cached = fmt.Sprintf(" (%.0f%% cached)", 100*float64(a.metaInt("cached_tokens"))/in)
	}
	used := kfmt(last)
	if window > 0 {
		used = fmt.Sprintf("%s/%s (%.0f%%)", kfmt(last), kfmt(window), 100*last/window)
	}
	model := jstr(a.cfg, "model")
	if strings.HasPrefix(model, "/") {
		model = pathBase(model) // a server may name its model by its file
	}
	return fmt.Sprintf("%s · context %s · session in %s%s out %s", model, used, kfmt(in), cached,
		kfmt(float64(a.metaInt("output_tokens"))))
}
