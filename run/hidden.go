package run

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

// markdown reads a text the way GitHub does, as far as it decides what is HTML. The
// second reading has no tables, because GitHub sees fewer of them than goldmark,
// and where a cell ends can decide what is a comment.
var markdown = []parser.Parser{newMarkdown(extension.Table), newMarkdown()}

func newMarkdown(extensions ...goldmark.Extender) parser.Parser {
	return goldmark.New(goldmark.WithExtensions(extensions...), goldmark.WithParserOptions(
		parser.WithBlockParsers(util.Prioritized(extension.NewFootnoteBlockParser(), 999)),
	)).Parser()
}

// withoutHidden returns a text without the HTML comments that GitHub doesn't show
// on the page, and whether there were any. One that shows, such as in a code block,
// stays. Where the two readings differ, the comment goes.
func withoutHidden(written string) (string, bool) {
	// GitHub ends a line at each of these, and goldmark only at the last.
	source := []byte(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(written))
	hidden := make([]bool, len(source))
	for _, m := range markdown {
		findHidden(m, source, hidden)
	}
	var shown []byte
	for i, c := range source {
		if !hidden[i] {
			shown = append(shown, c)
		}
	}
	return string(shown), len(shown) < len(source)
}

// findHidden marks the bytes of a text that are in an HTML comment.
func findHidden(m parser.Parser, source []byte, hidden []bool) {
	// What Markdown passes on as HTML stays in its place, and the rest is blank. A
	// browser looks for the end of a comment also in later paragraphs, but finds it
	// only in HTML.
	page := bytes.Repeat([]byte(" "), len(source))
	pass := func(lines ...text.Segment) {
		for _, line := range lines {
			copy(page[line.Start:line.Stop], source[line.Start:line.Stop])
		}
	}
	// The walk can't fail, because the function doesn't.
	_ = ast.Walk(m.Parse(text.NewReader(source)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch n := n.(type) {
			case *ast.HTMLBlock:
				pass(n.Lines().Sliced(0, n.Lines().Len())...)
				if n.HasClosure() {
					pass(n.ClosureLine)
				}
			case *ast.RawHTML:
				pass(n.Segments.Sliced(0, n.Segments.Len())...)
			}
		}
		return ast.WalkContinue, nil
	})

	tokens := html.NewTokenizer(bytes.NewReader(page))
	for at := 0; ; {
		kind := tokens.Next()
		end := at + len(tokens.Raw())
		if kind == html.CommentToken || kind == html.DoctypeToken {
			for i := at; i < end; i++ {
				hidden[i] = true
			}
		}
		if kind == html.ErrorToken { // the end
			return
		}
		at = end
		// GitHub shows tags such as <textarea> as text, so what follows is HTML.
		tokens.NextIsNotRawText()
	}
}
