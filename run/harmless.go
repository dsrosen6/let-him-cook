package run

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// A session's text goes to GitHub, which acts on some of it: a mention sends a
// message, and a closing word before a number closes that issue on a merge. A
// character without a width in the middle stops both and can't be seen.
const nothing = "\u200b"

var (
	// GitHub mentions nobody after a letter or a digit, as in an email address.
	mentions = regexp.MustCompile(`(^|[^\pL\pN])@([\pL\pN])`)
	// closings end before the number. What is in between can be a colon or Markdown.
	closings = regexp.MustCompile(`(?i)((?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)(?:&amp;|[^\pL\pN])*` +
		`(?:(?:[\w.-]+/[\w.-]+)?#|gh-|https?://[^\s/]+/[\w.-]+/[\w.-]+/(?:issues|pull)/))(\d)`)
	tagStart = regexp.MustCompile(`<([A-Za-z/!?])`)
	address  = regexp.MustCompile(`(?i)://|www\.`)
	entity   = regexp.MustCompile(`&#?\w+;`)
)

// plain disables mentions and closing words in a text that isn't Markdown, such as
// a commit message.
func plain(text string) string {
	text = closings.ReplaceAllString(text, "${1}"+nothing+"${2}")
	return mentions.ReplaceAllString(text, "${1}@"+nothing+"${2}")
}

// harmless disables mentions, closing words and HTML in Markdown. Code stays as it
// is, because GitHub acts on nothing in it and people copy it. A text that went
// through it before stays the same.
func harmless(written string) string {
	return outsideCode(withoutHTML(written), func(text string) string {
		// GitHub reads &#64; as @.
		return entity.ReplaceAllStringFunc(plain(text), func(found string) string {
			if found == "&lt;" || found == "&amp;" {
				return found
			}
			return "&amp;" + found[1:]
		})
	})
}

// withoutHTML has tags and comments show as text. Without them, other parts can turn
// out to be code or not, so it goes on until nothing is left to change.
func withoutHTML(written string) string {
	written = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(written)
	for {
		next := outsideCode(written, func(text string) string { return tagStart.ReplaceAllString(text, "&lt;${1}") })
		if next == written {
			return next
		}
		written = next
	}
}

// outsideCode changes each part of a Markdown text that isn't code. What only one of
// the readings takes for code counts as text.
func outsideCode(written string, change func(string) string) string {
	source := []byte(written)
	readings := make([]int, len(source)) // how many of them see code here
	for _, m := range markdown {
		for i, isCode := range codeIn(m, source) {
			if isCode {
				readings[i]++
			}
		}
	}
	isCode := func(i int) bool { return readings[i] == len(markdown) }
	var out strings.Builder
	for start := 0; start < len(source); {
		end := start + 1
		for end < len(source) && isCode(end) == isCode(start) {
			end++
		}
		if part := written[start:end]; isCode(start) {
			out.WriteString(part)
		} else {
			out.WriteString(change(part))
		}
		start = end
	}
	return out.String()
}

// codeIn marks the bytes that are in code.
func codeIn(m parser.Parser, source []byte) []bool {
	code := make([]bool, len(source))
	mark := func(lines ...text.Segment) {
		for _, line := range lines {
			for i := line.Start; i < line.Stop; i++ {
				code[i] = true
			}
		}
	}
	// Backticks belong to a bare address that they follow, and to math between dollar
	// signs. Then others in the same block begin and end the code.
	swallowed := map[ast.Node]bool{}
	trusted := map[ast.Node]int{} // where the last code of a block ends
	// The walk can't fail, because the function doesn't.
	_ = ast.Walk(m.Parse(text.NewReader(source)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.FencedCodeBlock:
			mark(n.Lines().Sliced(0, n.Lines().Len())...)
		case *ast.CodeBlock:
			mark(n.Lines().Sliced(0, n.Lines().Len())...)
		case *ast.CodeSpan:
			block := ast.Node(n)
			for block.Type() == ast.TypeInline {
				block = block.Parent()
			}
			first, ok := n.FirstChild().(*ast.Text)
			if !ok {
				return ast.WalkContinue, nil
			}
			from, found := trusted[block]
			if !found && block.Lines().Len() > 0 {
				from = block.Lines().At(0).Start
			}
			before := source[min(from, first.Segment.Start):first.Segment.Start]
			if bytes.Contains(before, []byte("$")) || address.Match(lastWord(before)) {
				swallowed[block] = true
			}
			if swallowed[block] {
				return ast.WalkContinue, nil
			}
			for child := n.FirstChild(); child != nil; child = child.NextSibling() {
				if part, ok := child.(*ast.Text); ok {
					mark(part.Segment)
					trusted[block] = part.Segment.Stop
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return code
}

// lastWord returns what is before the start of code, back to where an address would
// have to start. One space can be between the backtick and the code.
func lastWord(before []byte) []byte {
	const ends = " \t\n<"
	if n := len(before); n > 0 && before[n-1] != '`' {
		before = before[:n-1]
	}
	return before[bytes.LastIndexAny(before, ends)+1:]
}

// contained returns Markdown that can't take in what follows it, as a block of code
// that is never closed would. Such a text is shown the way it was written.
func contained(written string) string {
	const after = "after"
	source := []byte(withoutHTML(written) + "\n\n" + after)
	closed := !slices.ContainsFunc(markdown, func(m parser.Parser) bool {
		last, ok := m.Parse(text.NewReader(source)).LastChild().(*ast.Paragraph)
		return !ok || string(last.Lines().Value(source)) != after
	})
	if closed {
		return written
	}
	return fenced(written)
}

// fenced puts a text into a block of code.
func fenced(text string) string {
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	return fence + "text\n" + text + "\n" + fence
}

// shortened cuts a text that is longer than so many bytes.
func shortened(text string, most int) string {
	if len(text) <= most {
		return text
	}
	for most > 0 && !utf8.RuneStart(text[most]) {
		most--
	}
	return text[:most] + " … (shortened)"
}
