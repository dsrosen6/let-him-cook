package run

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// markdown reads a text the way GitHub does, as far as it decides what is HTML. The
// second reading has no tables, because GitHub sees fewer of them than goldmark,
// and where a cell ends can decide what is a comment.
var markdown = []parser.Parser{newMarkdown(extension.Table), newMarkdown()}

func newMarkdown(extensions ...goldmark.Extender) parser.Parser {
	return goldmark.New(goldmark.WithExtensions(extensions...), goldmark.WithParserOptions(
		parser.WithBlockParsers(util.Prioritized(footnotes{extension.NewFootnoteBlockParser()}, 999)),
	)).Parser()
}

// kinds is a set of ways in which a text on GitHub is easy to miss.
type kinds uint

const (
	// These aren't on the page, and are removed.
	htmlComments kinds = 1 << iota
	linkDefinitions
	unusedFootnotes
	extraCells
	droppedContent
	droppedTags
	codeWords
	invisibles
	// These are on the page, and stay.
	linkTitles
	otherTitles
	tinyImages
	faintFormulas

	removable = linkTitles - 1
)

var kindNames = []string{
	"HTML comments", "link definitions", "footnotes", "cells beyond the last column of a table",
	"text inside dropped tags", "tag names or attributes", "words after the language of a code block", "invisible characters",
	"link titles", "titles of something other than a link", "tiny images", "formulas in the background's color",
}

func (k kinds) String() string {
	var names []string
	for i, name := range kindNames {
		if k&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	return inWords(names)
}

// inWords joins names as a sentence does.
func inWords(names []string) string {
	if n := len(names); n > 1 {
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return strings.Join(names, "")
}

func (k kinds) removed() kinds   { return k & removable }
func (k kinds) hardToSee() kinds { return k &^ removable }

// cleaning finds what of a text isn't on GitHub's page.
type cleaning struct {
	source []byte
	hidden []bool // by byte
	found  kinds
}

// withoutHidden returns a text without what GitHub doesn't show on the page, and
// which kinds of that and of what is hard to see there were in it. What shows, such as
// a comment in a block of code, stays. Where the two readings differ, it goes.
func withoutHidden(written string) (string, kinds) {
	// GitHub ends a line at each of these, and goldmark only at the last.
	source := []byte(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(written))
	c := &cleaning{source: source, hidden: make([]bool, len(source))}
	var readings []*reading
	for _, m := range markdown {
		r := read(m, source)
		readings = append(readings, r)
		c.hideHTML(r)
		for _, cells := range r.extraCells {
			c.hide(cells.Start, cells.Stop, extraCells)
		}
		for _, words := range r.codeWords {
			c.hide(words.Start, words.Stop, codeWords)
		}
	}
	// What only hidden text uses is hidden too, so these come last.
	for _, r := range readings {
		c.hideUnused(r)
	}
	c.hideInvisible(readings)
	for _, r := range readings {
		for _, s := range r.hardToSee {
			if !c.hidden[s.at] {
				c.found |= s.kind
			}
		}
	}
	c.findFormulas(readings)

	var shown []byte
	for i, b := range source {
		if !c.hidden[i] {
			shown = append(shown, b)
		}
	}
	return string(shown), c.found
}

// hide marks a part of the text. Blank space alone is nothing to tell about.
func (c *cleaning) hide(from, to int, kind kinds) {
	for i := from; i < to; i++ {
		if !c.hidden[i] && !util.IsSpace(c.source[i]) {
			c.found |= kind
		}
		c.hidden[i] = true
	}
}

// reading is what one parser makes of a text.
type reading struct {
	doc         ast.Node
	html        []byte         // what Markdown passes on as HTML, in its place, and the rest blank
	htmlParts   []text.Segment // each part of that by itself
	words       []byte         // the text outside code and HTML, in the same way
	code        []bool         // by byte
	math        []text.Segment // blocks of code that GitHub shows as a formula
	extraCells  []text.Segment
	codeWords   []text.Segment
	footnotes   []definition
	definitions []definition
	uses        []use // of link definitions
	hardToSee   []sight
}

// definition is a footnote or a link definition.
type definition struct {
	text.Segment
	label string
}

type use struct {
	at    int
	label string
}

type sight struct {
	at   int
	kind kinds
}

func read(m parser.Parser, source []byte) *reading {
	r := &reading{
		doc:  m.Parse(text.NewReader(source)),
		html: bytes.Repeat([]byte(" "), len(source)), words: bytes.Repeat([]byte(" "), len(source)),
		code: codeIn(m, source),
	}
	pass := func(lines []text.Segment) {
		if len(lines) == 0 {
			return
		}
		for _, line := range lines {
			copy(r.html[line.Start:line.Stop], source[line.Start:line.Stop])
		}
		r.htmlParts = append(r.htmlParts, text.NewSegment(lines[0].Start, lines[len(lines)-1].Stop))
	}
	link := func(at int, title []byte, by *ast.ReferenceLink, kind kinds) {
		if by != nil {
			r.uses = append(r.uses, use{at, util.ToLinkReference(by.Value)})
		}
		if len(bytes.TrimSpace(title)) > 0 {
			r.hardToSee = append(r.hardToSee, sight{at, kind})
		}
	}
	walk(r.doc, func(n ast.Node, entering bool) {
		if !entering {
			return
		}
		switch n := n.(type) {
		case *ast.HTMLBlock:
			lines := n.Lines().Sliced(0, n.Lines().Len())
			if n.HasClosure() {
				lines = append(lines[:len(lines):len(lines)], n.ClosureLine)
			}
			pass(lines)
		case *ast.RawHTML:
			pass(n.Segments.Sliced(0, n.Segments.Len()))
		case *ast.Text:
			if _, inCode := n.Parent().(*ast.CodeSpan); !inCode {
				copy(r.words[n.Segment.Start:n.Segment.Stop], source[n.Segment.Start:n.Segment.Stop])
			}
		case *ast.Link:
			link(n.Pos(), n.Title, n.Reference, linkTitles)
		case *ast.Image:
			link(n.Pos(), n.Title, n.Reference, otherTitles)
		case *ast.LinkReferenceDefinition:
			lines := n.Lines()
			whole := text.NewSegment(lines.At(0).Start, lines.At(lines.Len()-1).Stop)
			r.definitions = append(r.definitions, definition{whole, util.ToLinkReference(n.Label)})
		case *extast.Footnote:
			r.footnotes = append(r.footnotes, footnoteOf(n, source))
		case *extast.TableRow:
			if cells := beyond(source, n.Pos(), len(n.Alignments)); cells.Start < cells.Stop {
				r.extraCells = append(r.extraCells, cells)
			}
		case *ast.FencedCodeBlock:
			if n.Info == nil {
				return
			}
			info := n.Info.Segment
			language := info.Value(source)
			if end := bytes.IndexFunc(language, unicode.IsSpace); end >= 0 {
				r.codeWords = append(r.codeWords, info.WithStart(info.Start+end))
				language = language[:end]
			}
			if lines := n.Lines(); string(language) == "math" && lines.Len() > 0 {
				r.math = append(r.math, text.NewSegment(lines.At(0).Start, lines.At(lines.Len()-1).Stop))
			}
		}
	})
	return r
}

// walk calls the function for each node, and again after what is in it.
func walk(n ast.Node, visit func(n ast.Node, entering bool)) {
	// The walk can't fail, because the function doesn't.
	_ = ast.Walk(n, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		visit(n, entering)
		return ast.WalkContinue, nil
	})
}

// beyond returns what a row of a table, which starts at a byte of the text, has after
// its last column.
func beyond(source []byte, start, columns int) text.Segment {
	line := source[start:]
	if end := bytes.IndexByte(line, '\n'); end >= 0 {
		line = line[:end]
	}
	stop := start + len(bytes.TrimRight(line, " \t"))
	at := start + len(line) - len(bytes.TrimLeft(line, " \t"))
	if at < stop && source[at] == '|' {
		at++
	}
	for ; at < stop; at++ {
		switch source[at] {
		case '\\': // before a character that doesn't end the cell
			at++
		case '|':
			if columns--; columns == 0 && len(bytes.Trim(source[at:stop], "| \t")) > 0 {
				return text.NewSegment(at+1, stop)
			}
		}
	}
	return text.NewSegment(stop, stop)
}

// footnotes has goldmark's footnotes start where GitHub's do, and notes where each
// starts and ends.
type footnotes struct{ parser.BlockParser }

const (
	footnoteStart = "start"
	footnoteEnd   = "end"
)

var footnoteLabel = regexp.MustCompile(`^\[\^[^\]\s\x00]+\]:`)

func (f footnotes) Open(parent ast.Node, reader text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	at := pc.BlockOffset()
	if at < 0 || !footnoteLabel.Match(line[at:]) {
		return nil, parser.NoChildren
	}
	n, state := f.BlockParser.Open(parent, reader, pc)
	if n != nil {
		n.SetAttributeString(footnoteStart, segment.Start-segment.Padding+at)
		n.SetAttributeString(footnoteEnd, segment.Stop)
	}
	return n, state
}

func (f footnotes) Continue(n ast.Node, reader text.Reader, pc parser.Context) parser.State {
	_, segment := reader.PeekLine()
	state := f.BlockParser.Continue(n, reader, pc)
	if state&parser.Continue != 0 {
		n.SetAttributeString(footnoteEnd, segment.Stop)
	}
	return state
}

func footnoteOf(n *extast.Footnote, source []byte) definition {
	at := func(name string) int {
		value, _ := n.AttributeString(name)
		place, _ := value.(int)
		return place
	}
	start, end := at(footnoteStart), at(footnoteEnd)
	// A paragraph can go on without the footnote's indent.
	walk(n, func(n ast.Node, entering bool) {
		if entering {
			end = max(end, lastByte(n))
		}
	})
	end = start + len(bytes.TrimRight(source[start:end], " \t\n"))
	return definition{text.NewSegment(start, end), util.ToLinkReference(n.Ref)}
}

// lastByte is where the lines of a block end, or 0.
func lastByte(n ast.Node) int {
	if n.Type() != ast.TypeBlock || n.Lines() == nil || n.Lines().Len() == 0 {
		return 0
	}
	end := n.Lines().At(n.Lines().Len() - 1).Stop
	if block, ok := n.(*ast.HTMLBlock); ok && block.HasClosure() {
		end = max(end, block.ClosureLine.Stop)
	}
	return end
}

var footnoteUse = regexp.MustCompile(`(\\*)\[\^([^\[\]\s]+)\]`)

// hideUnused hides the footnotes and link definitions that nothing on the page uses.
// When two have the same label, only the first is used.
func (c *cleaning) hideUnused(r *reading) {
	var uses []use
	// The label can hold what is Markdown elsewhere, such as a *, so only what is around
	// it has to be plain text.
	for _, m := range footnoteUse.FindAllSubmatchIndex(c.source, -1) {
		start, label, end := m[3], c.source[m[4]:m[5]], m[5]
		isPlain := r.words[start] == '[' && r.words[start+1] == '^' && r.words[end] == ']'
		if backslashes := m[3] - m[2]; isPlain && backslashes%2 == 0 {
			uses = append(uses, use{start, util.ToLinkReference(label)})
		}
	}
	// A footnote counts as unused until something outside such footnotes uses it.
	// Then what it uses itself counts too.
	unused := firstOnes(r.footnotes)
	inUnused := make([]bool, len(c.source))
	fill := func(d definition, value bool) {
		for i := d.Start; i < d.Stop; i++ {
			inUnused[i] = value
		}
	}
	for _, d := range r.footnotes {
		fill(d, true)
	}
	for queue := uses; len(queue) > 0; {
		var later []use
		again := false
		for _, u := range queue {
			if c.hidden[u.at] {
				continue
			}
			if inUnused[u.at] {
				later = append(later, u)
			} else if d, ok := unused[u.label]; ok {
				delete(unused, u.label)
				fill(d, false)
				again = true
			}
		}
		if queue = later; !again {
			break
		}
	}
	for _, d := range r.footnotes {
		if inUnused[d.Start] {
			c.hide(d.Start, d.Stop, unusedFootnotes)
		}
	}

	first := firstOnes(r.definitions)
	used := map[int]bool{}
	for _, u := range r.uses {
		if d, ok := first[u.label]; ok && !c.hidden[u.at] {
			used[d.Start] = true
		}
	}
	for _, d := range r.definitions {
		if !used[d.Start] {
			c.hide(d.Start, d.Stop, linkDefinitions)
		}
	}
}

func firstOnes(all []definition) map[string]definition {
	first := map[string]definition{}
	for _, d := range all {
		if other, ok := first[d.label]; !ok || d.Start < other.Start {
			first[d.label] = d
		}
	}
	return first
}
