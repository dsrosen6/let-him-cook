package run

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	"golang.org/x/net/html"
)

// shownTags are the tags that GitHub keeps. Of any other it shows only the content.
var shownTags = setOf(`a abbr b bdo blockquote br caption cite code dd del details dfn div dl dt em
	figcaption figure h1 h2 h3 h4 h5 h6 h7 h8 hr i img ins kbd li mark ol p picture pre q rp rt ruby
	s samp small source span strike strong sub summary sup table tbody td tfoot th thead time tr tt ul var wbr`)

// emptiedTags are those of which GitHub doesn't show the content either.
var emptiedTags = setOf("audio math noscript svg video")

// writtenTags are those that GitHub shows as text, so what is in them is Markdown or
// HTML like any other.
var writtenTags = regexp.MustCompile(`(?i)<(/?(?:title|textarea|style|xmp|iframe|noembed|noframes|script|plaintext)(?:[\s>]|/>))`)

func setOf(words string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(words) {
		set[word] = true
	}
	return set
}

// tag is one in the text.
type tag struct {
	start, stop int
	name        string
	kind        html.TokenType
}

// hideHTML hides comments, and what GitHub drops of tags.
func (c *cleaning) hideHTML(r *reading) {
	r.html = writtenTags.ReplaceAll(r.html, []byte(" $1"))
	// A browser looks for the end of a comment also in later paragraphs, but finds it
	// only in HTML.
	tags := c.readHTML(r.html, 0, true)
	for _, t := range tags {
		c.hideInTag(r, t)
	}
	// The same goes for the end of a tag. But there GitHub's own tags, such as those of
	// a link, come in between, so each part is also read by itself.
	for _, part := range r.htmlParts {
		for _, t := range c.readHTML(r.html[part.Start:part.Stop], part.Start, false) {
			c.hideInTag(r, t)
		}
	}
	c.hideContent(r.doc, tags)
}

// readHTML returns the tags in a part of the text that starts at a byte of it. In the
// whole text it also hides comments, and a tag that never ends.
func (c *cleaning) readHTML(page []byte, at int, whole bool) []tag {
	var tags []tag
	tokens := html.NewTokenizer(bytes.NewReader(page))
	for {
		kind := tokens.Next()
		end := at + len(tokens.Raw())
		switch kind {
		case html.CommentToken, html.DoctypeToken:
			if whole {
				c.hide(at, end, htmlComments)
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := tokens.TagName()
			tags = append(tags, tag{at, end, string(name), kind})
		case html.ErrorToken:
			if whole {
				c.hide(at, len(c.source), droppedTags)
			}
			return tags
		}
		at = end
		// GitHub shows tags such as <textarea> as text, so what follows is HTML.
		tokens.NextIsNotRawText()
	}
}

// hideInTag hides a tag that GitHub drops, or the attributes that it drops or that
// nobody sees.
func (c *cleaning) hideInTag(r *reading, t tag) {
	if !shownTags[t.name] {
		c.hide(t.start, t.stop, droppedTags)
		return
	}
	seen := map[string]bool{}
	for _, a := range attributes(r.html[t.start:t.stop], len(t.name)) {
		// Of two with one name, a browser takes the first.
		if t.kind == html.EndTagToken || seen[a.name] || !shows(t.name, a.name, a.value) {
			c.hide(t.start+a.start, t.start+a.stop, droppedTags)
		}
		if t.kind == html.EndTagToken || seen[a.name] {
			continue
		}
		seen[a.name] = true
		switch {
		case a.name == "title" && strings.TrimSpace(a.value) != "":
			kind := otherTitles
			if t.name == "a" {
				kind = linkTitles
			}
			r.hardToSee = append(r.hardToSee, sight{t.start, kind})
		case t.name == "img" && (a.name == "width" || a.name == "height") && isTiny(a.value):
			r.hardToSee = append(r.hardToSee, sight{t.start, tinyImages})
		}
	}
}

// attribute is one of a tag, at its place there with the space before it.
type attribute struct {
	start, stop int
	name, value string
}

// attributes reads those of a tag the way a browser does. The name of the tag has so
// many bytes.
func attributes(tag []byte, name int) []attribute {
	const space = " \t\n\f\r"
	at := 1 + name
	if bytes.HasPrefix(tag, []byte("</")) {
		at++
	}
	end := len(tag) - 1 // before the >
	skip := func(while func(b byte) bool) {
		for at < end && while(tag[at]) {
			at++
		}
	}
	isSpace := func(b byte) bool { return strings.IndexByte(space, b) >= 0 }
	var all []attribute
	for {
		a := attribute{start: at}
		skip(func(b byte) bool { return isSpace(b) || b == '/' })
		if at >= end {
			return all
		}
		from := at
		at++ // an = here belongs to the name
		skip(func(b byte) bool { return !isSpace(b) && b != '/' && b != '=' })
		a.name, a.stop = strings.ToLower(string(tag[from:at])), at
		skip(isSpace)
		if at < end && tag[at] == '=' {
			at++
			skip(isSpace)
			from = at
			if at < end && (tag[at] == '"' || tag[at] == '\'') {
				quote := tag[at]
				at++
				skip(func(b byte) bool { return b != quote })
				a.value = string(tag[from+1 : at])
				at = min(at+1, end)
			} else {
				skip(func(b byte) bool { return !isSpace(b) })
				a.value = string(tag[from:at])
			}
			a.value = html.UnescapeString(a.value)
			a.stop = at
		} else {
			at = a.stop
		}
		all = append(all, a)
	}
}

var (
	// textAttributes hold text that is on the page or under the pointer, or an address.
	textAttributes = setOf("a.href img.src img.alt source.srcset")
	// lookAttributes change how something looks. They stay only with a value that can't
	// be a text.
	lookAttributes = setOf("align border colspan height open reversed rowspan start type valign width")
	lookValue      = regexp.MustCompile(`(?i)^(?:\d{1,5}(?:\.\d{1,5})?(?:%|px|em)?|left|right|center|justify|top|middle|bottom|baseline|[ai]|)$`)
	themes         = regexp.MustCompile(`(?i)^\s*\(\s*prefers-color-scheme\s*:\s*(?:dark|light)\s*\)\s*$`)
)

func shows(tag, name, value string) bool {
	switch {
	case name == "title", textAttributes[tag+"."+name]:
		return true
	case tag == "source" && name == "media":
		return themes.MatchString(value)
	}
	return lookAttributes[name] && lookValue.MatchString(value)
}

var leadingNumber = regexp.MustCompile(`^\s*\+?(\d+)(?:\.\d*)?(%?)`)

// isTiny says whether an image with this width or height is too small to see.
func isTiny(size string) bool {
	found := leadingNumber.FindStringSubmatch(size)
	if found == nil {
		return false
	}
	least := 10
	if found[2] == "%" { // of a page that is some hundred pixels wide
		least = 2
	}
	n, err := strconv.Atoi(found[1])
	return err == nil && n < least
}

// hideContent hides what is in a tag of which GitHub doesn't show the content. Where
// such a tag ends without an end tag depends on what is around it, so a parser decides
// that. It gets the page with a mark after each tag in place of the text there.
func (c *cleaning) hideContent(doc ast.Node, tags []tag) {
	first := slices.IndexFunc(tags, func(t tag) bool { return emptiedTags[t.name] && t.kind != html.EndTagToken })
	if first < 0 {
		return
	}
	var page strings.Builder
	var marks []int // the byte of the text that each stands for
	add := func(written string, at int) {
		fmt.Fprintf(&page, "%s %d ", written, len(marks))
		marks = append(marks, at)
	}
	add("<body>", 0)
	next, last := 0, 0
	addTags := func(until int) {
		for ; next < len(tags) && tags[next].start < until; next++ {
			t := tags[next]
			switch t.kind {
			case html.EndTagToken:
				add("</"+t.name+">", t.start)
			case html.SelfClosingTagToken:
				add("<"+t.name+"/>", t.stop)
			default:
				add("<"+t.name+">", t.stop)
			}
		}
	}
	walk(doc, func(n ast.Node, entering bool) {
		open, end := blockTags(n)
		if entering {
			addTags(last)
			if open != "" {
				add(open, last)
			}
			last = max(last, lastByte(n))
			return
		}
		if n.Type() != ast.TypeInline {
			addTags(last)
		}
		if end != "" {
			add(end, last)
		}
	})
	addTags(len(c.source))
	marks = append(marks, len(c.source))

	root, err := html.ParseWithOptions(strings.NewReader(page.String()), html.ParseOptionEnableScripting(false))
	if err != nil { // nested too deeply
		c.hide(tags[first].start, len(c.source), droppedContent)
		return
	}
	var look func(n *html.Node, emptied bool)
	look = func(n *html.Node, emptied bool) {
		if n.Type == html.TextNode && emptied {
			for _, word := range strings.Fields(n.Data) {
				if i, err := strconv.Atoi(word); err == nil {
					c.hide(marks[i], marks[i+1], droppedContent)
				}
			}
		}
		emptied = emptied || n.Type == html.ElementNode && emptiedTags[n.Data]
		for child := range n.ChildNodes() {
			look(child, emptied)
		}
	}
	look(root, false)
}

// blockTags are those around a block on the page. A row of a table is one by itself.
func blockTags(n ast.Node) (open, end string) {
	switch n.(type) {
	case *ast.Paragraph:
		return "<p>", "</p>"
	case *ast.Heading:
		return "<h1>", "</h1>"
	case *ast.Blockquote:
		return "<blockquote>", "</blockquote>"
	case *ast.List:
		return "<ul>", "</ul>"
	case *ast.ListItem:
		return "<li>", "</li>"
	case *extast.TableCell:
		return "<table><tr><td>", "</td></tr></table>"
	}
	return "", ""
}
