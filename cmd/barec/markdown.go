// The reply's Markdown as terminal lines: goldmark parses, the walk here draws. Marks give way to what they mean:
// bold, italic, a colored code span, bullets, a rail beside code and quotes, a table in columns. A line too long for
// a terminal of known width breaks between words and keeps its indent; code and tables are left to the terminal.
// Without color the structure stays and the styles go.
package main

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	maxDepth  = 32 // deeper nesting is drawn at this depth
	codeRail  = "▎ "
	quoteRail = "│ "
	bullet    = "• "
	hrMax     = 80
	maxSGR    = 64 // a longer style is drawn as plain rather than trusted
)

// MdLook is how a reply is drawn.
type MdLook struct {
	color              bool
	accent, rail, base string // SGR parameters; base "" leaves the terminal's own color
	mark               string // what starts every line, or ""
	width              int    // columns beside the mark; 0: lines are not wrapped
}

type mdContainer struct {
	quote     bool   // a quote, else a list item
	marker    string // an item's bullet or number, until its first line has shown it
	hasMarker bool
	width     int  // the room the marker takes: the item's next lines are indented by it
	tight     bool // the item's list is tight: no blank line between its blocks
}

type mdList struct {
	tight bool
	next  int // the number of the next item; 0 for a bulleted list
}

type mdRow struct {
	cells []string
	head  bool
}

type mdState struct {
	src   []byte
	out   []byte
	look  *MdLook
	c     []mdContainer
	lists []mdList
	col0  bool // at the start of a line
	col   int  // columns drawn on this line, after the reply's mark
	// the last space on this line, where it can still break: out is not shown until the reply's block is whole
	hasBrk                                         bool
	brk                                            int    // its offset in out
	brkCol                                         int    // the columns before it
	brkSGR                                         string // the style there
	any                                            bool   // something has been drawn
	fresh                                          bool   // in a container that has drawn nothing yet: no blank line first
	codeBlock                                      bool
	bold, italic, underline, strike, code, heading int
	sgr                                            string // the style the terminal has now
	// a link: what it says, to leave out an address that only repeats it
	linkText strings.Builder
	href     string
	autolink bool
	inLink   int
	// a table, drawn when it ends
	rows     []mdRow
	cell     strings.Builder
	inCell   bool
	trimNext bool // after a task's box: the space that follows it is the marker's
}

// ---- styles ---------------------------------------------------------------------------------------------------------
// The terminal's style is remembered only to skip repeating it.

func (m *mdState) styleNow(force bool) {
	if !m.look.color {
		return
	}
	hue := m.look.base
	if m.heading > 0 || m.code > 0 {
		hue = m.look.accent // an accent keeps its own color, not the reply's
	}
	want := "0"
	if m.bold > 0 || m.heading > 0 {
		want += ";1"
	}
	if m.italic > 0 {
		want += ";3"
	}
	if m.underline > 0 {
		want += ";4"
	}
	if m.strike > 0 {
		want += ";9"
	}
	if hue != "" {
		want += ";" + hue
	}
	if len(want) >= maxSGR {
		want = "0"
	}
	if !force && want == m.sgr {
		return
	}
	if want == "0" && (m.sgr == "" || m.sgr == "0") {
		m.sgr = "0"
		return
	}
	m.out = append(m.out, "\033["+want+"m"...)
	m.sgr = want
}

func (m *mdState) colored(color, s string) {
	if m.look.color {
		m.out = append(m.out, "\033[0;"+color+"m"+s+"\033[0m"...)
	} else {
		m.out = append(m.out, s...)
	}
	m.sgr = "0"
	m.col += utf8Len(s)
	m.wrapIfOver()
}

// ---- lines ----------------------------------------------------------------------------------------------------------

// linePrefix is what starts a line: the reply's mark, a rail for each quote, an item's marker on its first line and
// its indent after.
func (m *mdState) linePrefix() {
	m.hasBrk = false
	if m.look.mark != "" {
		base := m.look.base
		if base == "" {
			base = "0"
		}
		m.colored(base, m.look.mark)
	}
	m.col = 0 // the look's width is what is left beside the mark
	for i := range m.c {
		c := &m.c[i]
		switch {
		case c.quote:
			m.colored(m.look.rail, quoteRail)
		case c.hasMarker:
			m.colored(m.look.accent, c.marker)
			c.hasMarker = false
		default:
			m.out = append(m.out, blanks(c.width)...)
			m.col += c.width
		}
	}
	if m.codeBlock {
		m.colored(m.look.rail, codeRail)
	}
	m.col0 = false
}

func (m *mdState) lineStart() {
	m.linePrefix()
	m.styleNow(true)
}

func (m *mdState) newline() {
	if m.look.color && m.sgr != "0" && m.sgr != "" {
		m.out = append(m.out, "\033[0m"...)
	}
	m.sgr = "0"
	m.out = append(m.out, '\n')
	m.col0 = true
	m.col = 0
	m.hasBrk = false
}

// wrapIfOver: the line is too long and has a space to break at: what follows that space moves to a line of its own,
// in the style it had there. A word longer than the line is left to the terminal.
func (m *mdState) wrapIfOver() {
	if !m.hasBrk || m.look.width <= 0 || m.col <= m.look.width {
		return
	}
	tail := string(m.out[m.brk+1:])
	now, then := m.sgr, m.brkSGR
	moved := m.col - m.brkCol - 1
	m.out = m.out[:m.brk]
	m.sgr = then
	m.newline()
	m.linePrefix()
	if m.look.color && then != "0" {
		m.out = append(m.out, "\033["+then+"m"...)
	}
	m.out = append(m.out, tail...)
	m.sgr = now
	m.col += moved
}

// putRun is text of one line. Code keeps its lines as written: a break would change what is copied from it.
func (m *mdState) putRun(s string) {
	for i := range len(s) {
		if s[i] == ' ' && !m.codeBlock {
			m.hasBrk = true
			m.brk = len(m.out)
			m.brkCol = m.col
			m.brkSGR = m.sgr
		}
		m.out = append(m.out, s[i])
		if s[i]&0xC0 != 0x80 {
			m.col++
		}
		if s[i] != ' ' {
			m.wrapIfOver()
		}
	}
}

// blankLine carries only the quotes' rails, so a quote reads as one piece.
func (m *mdState) blankLine() {
	for _, c := range m.c {
		if c.quote {
			m.colored(m.look.rail, "│")
		}
	}
	m.out = append(m.out, '\n')
}

func (m *mdState) put(s string) {
	if m.inCell {
		m.cell.WriteString(s)
		return
	}
	if m.inLink > 0 {
		m.linkText.WriteString(s)
	}
	for s != "" {
		line, rest, nl := strings.Cut(s, "\n")
		if line != "" {
			if m.col0 {
				m.lineStart()
			}
			m.putRun(line)
			m.any = true
			m.fresh = false
		}
		if !nl {
			break
		}
		if m.col0 {
			m.lineStart() // an empty line of code keeps its rail
		}
		m.newline()
		s = rest
	}
}

// gap comes before a block: its own line, and a blank line unless it opens its container or sits in a tight list.
func (m *mdState) gap() {
	if !m.col0 {
		m.newline()
	}
	if !m.any || m.fresh {
		return
	}
	if n := len(m.c); n > 0 && !m.c[n-1].quote && m.c[n-1].tight {
		return
	}
	m.blankLine()
}

// push returns whether the container was taken: past maxDepth it is drawn at that depth.
func (m *mdState) push(c mdContainer) bool {
	if len(m.c) == maxDepth {
		return false
	}
	c.width = utf8Len(c.marker)
	m.c = append(m.c, c)
	m.fresh = true
	return true
}

func (m *mdState) pop() {
	n := len(m.c)
	if n == 0 {
		return
	}
	if m.c[n-1].hasMarker && m.col0 { // an empty item still shows its marker
		m.lineStart()
		m.newline()
	}
	m.c = m.c[:n-1]
	m.fresh = false
}

// ---- text -----------------------------------------------------------------------------------------------------------

func (m *mdState) putCodepoint(cp uint64) {
	if cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF) {
		cp = 0xFFFD
	}
	// "&#27;" is an escape the filter in markdownRender could not see
	if (cp < 0x20 && cp != '\n' && cp != '\t') || (cp >= 0x7F && cp < 0xA0) {
		cp = 0xFFFD
	}
	m.put(string(rune(cp)))
}

// The entities a model writes; any other stays as it was written.
var mdEntities = map[string]string{"&amp;": "&", "&lt;": "<", "&gt;": ">", "&quot;": "\"", "&apos;": "'",
	"&nbsp;": " ", "&mdash;": "—", "&ndash;": "–", "&hellip;": "…", "&copy;": "©"}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// entityLen is the length of the entity s starts with, 0 when it starts with none.
func entityLen(s string) int {
	i, most := 1, 48
	accept := isAlnum
	if strings.HasPrefix(s, "&#x") || strings.HasPrefix(s, "&#X") {
		i, most, accept = 3, 6, func(c byte) bool { return oscHex(c) >= 0 }
	} else if strings.HasPrefix(s, "&#") {
		i, most, accept = 2, 7, func(c byte) bool { return c >= '0' && c <= '9' }
	}
	from := i
	for i < len(s) && i-from < most && accept(s[i]) {
		i++
	}
	if i == from || i >= len(s) || s[i] != ';' {
		return 0
	}
	return i + 1
}

func (m *mdState) putEntity(s string) {
	if len(s) > 3 && s[1] == '#' {
		digits, base := s[2:len(s)-1], 10
		if digits[0] == 'x' || digits[0] == 'X' {
			digits, base = digits[1:], 16
		}
		cp, _ := strconv.ParseUint(digits, base, 32)
		m.putCodepoint(cp)
		return
	}
	if plain, ok := mdEntities[s]; ok {
		m.put(plain)
		return
	}
	m.put(s)
}

func isPunct(c byte) bool {
	return c >= '!' && c <= '/' || c >= ':' && c <= '@' || c >= '[' && c <= '`' || c >= '{' && c <= '~'
}

// putText is ordinary text: goldmark leaves backslash escapes and entities in it as they were written.
func (m *mdState) putText(s string) {
	from := 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			m.put(s[from:i])
			from = i + 1
			i++
		case s[i] == '&':
			if n := entityLen(s[i:]); n > 0 {
				m.put(s[from:i])
				m.putEntity(s[i : i+n])
				from = i + n
				i += n - 1
			}
		}
	}
	m.put(s[from:])
}

// ---- tables ---------------------------------------------------------------------------------------------------------

func (m *mdState) tableDraw(align []east.Alignment) {
	ncols := len(align)
	w := make([]int, ncols)
	for _, row := range m.rows {
		for c, cell := range row.cells {
			if c < ncols {
				w[c] = max(w[c], utf8Len(cell))
			}
		}
	}
	for _, row := range m.rows {
		head := 0
		if row.head {
			head = 1
		}
		for c := range ncols {
			cell := ""
			if c < len(row.cells) {
				cell = row.cells[c]
			}
			if c > 0 {
				m.colored(m.look.rail, " │ ")
			}
			pad, left := w[c]-utf8Len(cell), 0
			switch align[c] {
			case east.AlignRight:
				left = pad
			case east.AlignCenter:
				left = pad / 2
			}
			if m.col0 {
				m.lineStart()
			}
			m.out = append(m.out, blanks(left)...)
			m.bold += head
			m.styleNow(false)
			m.out = append(m.out, cell...)
			m.bold -= head
			m.styleNow(false)
			if c+1 < ncols {
				m.out = append(m.out, blanks(pad-left)...)
			}
		}
		m.newline()
		if row.head {
			m.lineStart()
			var strip strings.Builder
			for c := range ncols {
				if c > 0 {
					strip.WriteString("─┼─")
				}
				strip.WriteString(strings.Repeat("─", w[c]))
			}
			m.colored(m.look.rail, strip.String())
			m.newline()
		}
	}
	m.any = true
	m.fresh = false
	m.rows = nil
}

func (m *mdState) tableRow(row ast.Node, head bool) {
	cells := []string{}
	for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
		m.cell.Reset()
		m.inCell = true
		m.inlines(cell)
		m.inCell = false
		cells = append(cells, strStrip(m.cell.String()))
	}
	m.rows = append(m.rows, mdRow{cells, head})
}

// codePipes is where the code spans of one line, src[at:end], hold a "|" that no backslash comes before.
func codePipes(src []byte, at, end int) []int {
	var pipes []int
	for at < end {
		if src[at] == '\\' {
			at += 2 // what it escapes opens no span
			continue
		}
		if src[at] != '`' {
			at++
			continue
		}
		run := at
		for at < end && src[at] == '`' {
			at++
		}
		fence := src[run:at]
		closing := -1 // a run of the same length ends the span
		for i := at; i < end && closing < 0; i++ {
			if src[i] != '`' {
				continue
			}
			j := i
			for j < end && src[j] == '`' {
				j++
			}
			if j-i == len(fence) {
				closing = i
			}
			i = j
		}
		if closing < 0 {
			continue // no span: the marks are text
		}
		for i := at; i < closing; i++ {
			if src[i] == '|' && src[i-1] != '\\' {
				pipes = append(pipes, i)
			}
		}
		at = closing + len(fence)
	}
	return pipes
}

// tablePipes: md4c kept a code span in a table's cell whole, whatever it held; goldmark, as the specification has
// it, ends the cell at a "|" inside the span and so loses the row's last cells. A backslash before such a "|" keeps
// the cell whole and is not drawn. Returns the text to parse again, or nil when no table has one.
func tablePipes(src []byte, doc ast.Node) []byte {
	var pipes []int
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		switch n.(type) {
		case *east.TableHeader, *east.TableRow:
		default:
			return ast.WalkContinue, nil
		}
		for cell := n.FirstChild(); entering && cell != nil; cell = cell.NextSibling() {
			if cell.Lines().Len() == 0 {
				continue
			}
			in := cell.Lines().At(0).Start // somewhere in the row's line
			end := bytes.IndexByte(src[in:], '\n')
			if end < 0 {
				end = len(src) - in
			}
			pipes = append(pipes, codePipes(src, bytes.LastIndexByte(src[:in], '\n')+1, in+end)...)
			break
		}
		return ast.WalkSkipChildren, nil
	})
	if len(pipes) == 0 {
		return nil
	}
	escaped, from := make([]byte, 0, len(src)+len(pipes)), 0
	for _, at := range pipes {
		escaped = append(append(escaped, src[from:at]...), '\\')
		from = at
	}
	return append(escaped, src[from:]...)
}

// ---- spans ----------------------------------------------------------------------------------------------------------

func (m *mdState) restyle() {
	if !m.inCell && !m.col0 {
		m.styleNow(false)
	}
}

// styled draws a span's children with one more of a style.
func (m *mdState) styled(counter *int, n ast.Node) {
	*counter++
	m.restyle()
	m.inlines(n)
	*counter--
	m.restyle()
}

func (m *mdState) codeSpan(n ast.Node) {
	if !m.look.color {
		m.put("`")
	}
	m.code++
	m.restyle()
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if t, ok := c.(*ast.Text); ok {
			m.put(strings.ReplaceAll(string(t.Segment.Value(m.src)), "\n", " "))
		}
	}
	m.code--
	if !m.look.color {
		m.put("`")
	}
	m.restyle()
}

// link draws what a link says and, unless that only repeats it, its address after.
func (m *mdState) link(href string, autolink bool, say func()) {
	if m.inLink == 0 {
		m.href, m.autolink = href, autolink
		m.linkText.Reset()
	}
	m.inLink++
	m.underline++
	m.restyle()
	say()
	m.underline--
	m.inLink--
	said := m.linkText.String()
	if m.inLink == 0 && !m.autolink && m.href != "" && m.href != said &&
		!(strings.HasPrefix(m.href, "mailto:") && m.href[7:] == said) {
		if m.inCell {
			fmt.Fprintf(&m.cell, " (%s)", m.href)
		} else {
			m.styleNow(false)
			m.put(" ")
			m.colored("2", "("+m.href+")")
		}
	}
	m.restyle()
}

func (m *mdState) inline(n ast.Node) {
	switch v := n.(type) {
	case *ast.Text:
		s := string(v.Segment.Value(m.src))
		if m.trimNext {
			s = strings.TrimLeft(s, " ")
			m.trimNext = false
		}
		if v.IsRaw() {
			m.put(s)
		} else {
			m.putText(s)
		}
		if v.HardLineBreak() || v.SoftLineBreak() {
			if m.inCell {
				m.put(" ")
			} else {
				m.put("\n")
			}
		}
	case *ast.String:
		m.put(string(v.Value))
	case *ast.CodeSpan:
		m.codeSpan(n)
	case *ast.Emphasis:
		if v.Level >= 2 {
			m.styled(&m.bold, n)
		} else {
			m.styled(&m.italic, n)
		}
	case *east.Strikethrough:
		m.styled(&m.strike, n)
	case *ast.Link:
		m.link(string(v.Destination), false, func() { m.inlines(n) })
	case *ast.Image:
		m.link(string(v.Destination), false, func() { m.inlines(n) })
	case *ast.AutoLink:
		m.link("", true, func() { m.put(string(v.Label(m.src))) })
	case *east.TaskCheckBox:
		if next, ok := n.NextSibling().(*ast.Text); ok && m.taskBox(n.Parent().Parent()) == nil {
			m.put(string(m.src[next.Segment.Start-3 : next.Segment.Start])) // no task after all: its text
			break
		}
		m.trimNext = true // drawn with the item's marker
	default:
		m.inlines(n)
	}
}

func (m *mdState) inlines(n ast.Node) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		m.inline(c)
	}
}

// ---- blocks ---------------------------------------------------------------------------------------------------------

func (m *mdState) blocks(n ast.Node) {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		m.block(c)
	}
}

func (m *mdState) endLine() {
	if !m.col0 {
		m.newline()
	}
}

// taskBox is the box of a task item, or nil. A box with text right against it ("[x]done") is none, as it was none
// to md4c: goldmark takes it for one.
func (m *mdState) taskBox(item ast.Node) *east.TaskCheckBox {
	first := item.FirstChild()
	if first == nil {
		return nil
	}
	box, _ := first.FirstChild().(*east.TaskCheckBox)
	if box == nil {
		return nil
	}
	if next, ok := box.NextSibling().(*ast.Text); ok {
		if at := next.Segment.Start; at >= 3 && m.src[at-1] == ']' {
			return nil
		}
	}
	return box
}

func (m *mdState) listItem(n ast.Node) {
	var l *mdList
	if len(m.lists) > 0 {
		l = &m.lists[len(m.lists)-1]
	}
	m.endLine()
	if l != nil && !l.tight && !m.fresh {
		m.blankLine()
	}
	marker := bullet
	if l != nil && l.next != 0 {
		marker = fmt.Sprintf("%d. ", l.next)
		l.next++
	}
	if box := m.taskBox(n); box != nil {
		if box.IsChecked {
			marker += "☑ "
		} else {
			marker += "☐ "
		}
	}
	pushed := m.push(mdContainer{marker: marker, hasMarker: true, tight: l == nil || l.tight})
	m.blocks(n)
	if !m.col0 && !(len(m.c) > 0 && m.c[len(m.c)-1].hasMarker) {
		m.newline()
	}
	if pushed {
		m.pop()
	}
}

func (m *mdState) lines(n ast.Node) {
	segments := n.Lines()
	for i := range segments.Len() {
		at := segments.At(i)
		m.put(string(at.Value(m.src)))
	}
}

func (m *mdState) block(n ast.Node) {
	switch v := n.(type) {
	case *ast.Blockquote:
		m.gap()
		pushed := m.push(mdContainer{quote: true})
		m.blocks(n)
		m.endLine()
		if pushed {
			m.pop()
		}
	case *ast.List:
		m.gap()
		next := 0
		if v.IsOrdered() {
			next = v.Start
		}
		m.lists = append(m.lists, mdList{v.IsTight, next})
		m.fresh = true // the first item follows its list without a blank line
		m.blocks(n)
		m.lists = m.lists[:len(m.lists)-1]
		m.fresh = false
	case *ast.ListItem:
		m.listItem(n)
	case *ast.ThematicBreak:
		m.gap()
		m.lineStart()
		width := hrMax
		if m.look.width > 0 && m.look.width < hrMax {
			width = m.look.width
		}
		m.colored(m.look.rail, strings.Repeat("─", max(width-2*len(m.c), 0)))
		m.newline()
		m.any = true
		m.fresh = false
	case *ast.Heading:
		m.gap()
		m.heading++
		m.inlines(n)
		m.heading--
		m.endLine()
	case *ast.FencedCodeBlock, *ast.CodeBlock:
		m.gap()
		m.codeBlock = true
		m.lines(n)
		m.endLine()
		m.codeBlock = false
	case *ast.Paragraph:
		m.gap()
		m.inlines(n)
		m.endLine()
	case *ast.TextBlock: // a tight item's text
		m.endLine()
		m.inlines(n)
		m.endLine()
	case *east.Table:
		m.gap()
		for row := n.FirstChild(); row != nil; row = row.NextSibling() {
			_, head := row.(*east.TableHeader)
			m.tableRow(row, head)
		}
		m.tableDraw(v.Alignments)
	default:
		m.blocks(n)
	}
}

// mdNewParser is goldmark set up as md4c was. HTML is not parsed (MD_FLAG_NOHTML): a tag is text as it was written,
// and Markdown between two tags is still Markdown. A bare address of a site is a link, one of a mailbox is not.
func mdNewParser() parser.Parser {
	core := parser.NewParser(
		parser.WithBlockParsers(
			util.Prioritized(parser.NewSetextHeadingParser(), 100),
			util.Prioritized(parser.NewThematicBreakParser(), 200),
			util.Prioritized(parser.NewListParser(), 300),
			util.Prioritized(parser.NewListItemParser(), 400),
			util.Prioritized(parser.NewCodeBlockParser(), 500),
			util.Prioritized(parser.NewATXHeadingParser(), 600),
			util.Prioritized(parser.NewFencedCodeBlockParser(), 700),
			util.Prioritized(parser.NewBlockquoteParser(), 800),
			util.Prioritized(parser.NewParagraphParser(), 1000)),
		parser.WithInlineParsers(
			util.Prioritized(parser.NewCodeSpanParser(), 100),
			util.Prioritized(parser.NewLinkParser(), 200),
			util.Prioritized(parser.NewAutoLinkParser(), 300),
			util.Prioritized(parser.NewEmphasisParser(), 500)),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...))
	noEmail := regexp.MustCompile(`[^\s\S]`) // matches nothing
	return goldmark.New(goldmark.WithParser(core), goldmark.WithExtensions(extension.Table, extension.Strikethrough,
		extension.TaskList, extension.NewLinkify(extension.WithLinkifyEmailRegexp(noEmail)))).Parser()
}

var mdParser = mdNewParser()

// markdownRender is text as lines for a terminal.
func markdownRender(source string, look *MdLook) string {
	var filter ControlFilter
	var clean []byte // before the parse: only the styles added here reach the terminal
	filter.stripFeed([]byte(source), &clean)
	doc := mdParser.Parse(text.NewReader(clean))
	if escaped := tablePipes(clean, doc); escaped != nil {
		clean = escaped
		doc = mdParser.Parse(text.NewReader(clean))
	}
	m := &mdState{src: clean, look: look, col0: true, fresh: true, sgr: "0"}
	m.blocks(doc)
	m.endLine()
	return string(m.out)
}
