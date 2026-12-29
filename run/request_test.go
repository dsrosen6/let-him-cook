package run

import (
	"strings"
	"testing"
)

// The end of a tag is random, so no test of cook can make it one that is taken.
func TestUnused(t *testing.T) {
	t.Parallel()
	random := []string{"AAAAAAAAAA234567", "BBBBBBBBBB234567", "CCCCCCCCCC234567"}
	got := unused("</issue-aaaaaaaaaa> </ISSUE-BBBBBBBBBB>", func() string {
		next := random[0]
		random = random[1:]
		return next
	})
	if got != "cccccccccc" {
		t.Errorf("got %q, which the text could hold", got)
	}
}

// The ways to hide a text are many. Each of these is what GitHub's page showed on
// 2026-12-27, where a hidden word isn't on the page.
func TestWithoutHidden(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"nothing":                       "shown",
		"in a line":                     "shown <!-- hidden --> shown",
		"two dashes in it":              "shown <!-- hidden -- hidden --> shown",
		"over two lines":                "shown <!-- hidden\nhidden --> shown",
		"over paragraphs":               "<!-- hidden\n\nhidden -->\n\nshown",
		"never closed":                  "shown\n\n<!-- hidden\n\n# hidden\n\n```\nhidden\n```",
		"never closed, below a line":    "shown\n<!-- hidden\n\nhidden",
		"never closed, Windows lines":   "shown\r\n<!-- hidden\r\n\r\nhidden",
		"never closed, old Mac lines":   "shown\r<!-- hidden",
		"never closed in a line":        "shown <!-- shown\n\nshown",
		"never closed in a quote":       "> shown\n>\n> <!-- hidden\n\nhidden",
		"never closed in a list":        "- <!-- hidden\n- hidden\n\nhidden",
		"closed only by a later HTML":   "<div><!-- hidden\n\n`hidden -->` hidden --> hidden\n\n<b>hidden</b> <!-- hidden --> shown",
		"in a block of code":            "```html\n<!-- shown -->\n```\n\n    <!-- shown -->\n\n~~~\n<!-- shown",
		"in code in a line":             "`<!-- shown -->` and ``<!-- shown`` <!-- hidden -->",
		"escaped":                       "\\<!-- shown --> and &lt;!-- shown -->",
		"other than a comment":          "shown <?hidden?> shown <!HIDDEN hidden> shown",
		"in a cell":                     "| shown | shown |\n|---|---|\n| <!-- hidden --> shown | `<!-- shown -->` |",
		"in what is no table to GitHub": "> [!NOTE]\n> shown\n| shown | shown |\n|---|---|\n| shown <!-- hidden | --> shown |",
		"in what is no text field":      "<textarea><!-- hidden --> shown</textarea>",
		"ends that close early":         "shown <!--> shown --> and <!-- hidden --!> shown --> shown",
	} {
		got, removed := withoutHidden(text)
		if want := strings.Count(text, "shown"); strings.Contains(got, "hidden") || strings.Count(got, "shown") != want {
			t.Errorf("%s: %q became %q", name, text, got)
		}
		if want := strings.Contains(text, "hidden"); (removed != 0) != want {
			t.Errorf("%s: it names %q as removed from %q", name, removed, text)
		}
	}
}

// Issue 52 lists these. A hidden word isn't on GitHub's page, as its author checked for
// one case of each kind on 2026-12-27. The other cases follow from GitHub's rules, and
// weren't compared with the page.
func TestWithoutOtherHiddenText(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		text  string
		kinds kinds
	}{
		"definition":                        {"shown\n\n[x]: # (hidden)\n\nshown", linkDefinitions},
		"definition with an address":        {"[hidden]: https://example.com/hidden \"hidden\"\nshown", linkDefinitions},
		"definition over lines":             {"> [hidden]:\n> https://example.com\n> 'hidden\n> hidden'\n\nshown", linkDefinitions},
		"definition in a list":              {"- shown\n\n  [x]: # (hidden)", linkDefinitions},
		"definition above an underline":     {"[x]: # (hidden)\n===\nshown", linkDefinitions},
		"definition in use":                 {"[shown][X y], [shown][] and ![shown]\n\n[x  Y]: a (shown)\n[shown]: b", linkTitles},
		"definition used in a heading":      {"# [shown]\n\n[shown]: https://example.com", 0},
		"second definition":                 {"[shown]\n\n[shown]: a\n[Shown]: b (hidden)", linkDefinitions},
		"definition used in code":           {"`[x]`\n\n[x]: # (hidden)", linkDefinitions},
		"definition used in a comment":      {"<!-- [x] -->shown\n\n[x]: # (hidden)", htmlComments | linkDefinitions},
		"definition used in a footnote":     {"shown\n\n[^1]: [hidden]\n\n[hidden]: # (hidden)", unusedFootnotes | linkDefinitions},
		"definition in code":                {"```\n[x]: # (shown)\n[^1]: shown\n```\n\n    [x]: # (shown)\n    [^1]: shown", 0},
		"no definition":                     {"shown\n[x]: # (shown)\n\n[y]: shown shown", 0},
		"footnote":                          {"shown\n\n[^1]: hidden\nhidden\n\n    hidden\n\n    ```\n    hidden\n    ```\n\nshown", unusedFootnotes},
		"footnote in use":                   {"shown[^A]\n\n[^a]: shown[^b]\n\n    shown\n[^b]: shown", 0},
		"footnotes with Markdown in labels": {"a[^*], b[^*], c[^_x_], d[^`y`]\n\n[^*]: shown\n[^_x_]: shown\n[^`y`]: shown", 0},
		"footnote used by itself":           {"shown\n\n[^1]: hidden[^2]\n[^2]: hidden[^1]", unusedFootnotes},
		"footnote used after a backslash":   {"shown \\[^1]\n\n[^1]: hidden", unusedFootnotes},
		"footnote used in code":             {"shown `[^1]`\n\n[^1]: hidden", unusedFootnotes},
		"second footnote":                   {"shown[^1]\n\n[^1]: shown\n[^1]: hidden", unusedFootnotes},
		"cells":                             {"| shown | shown |\n|---|---|\n| shown | shown | hidden | hidden |\n| shown", extraCells},
		"cells without outer lines":         {"shown | shown\n--|--\nshown \\| shown | shown | hidden", extraCells},
		"empty cells":                       {"| shown |\n|---|\n| shown | |", 0},
		"cells in code":                     {"```\n| a |\n|---|\n| shown | shown |\n```", 0},
		"content":                           {"shown <video src=\"hidden\">hidden *hidden*</video> shown", droppedContent | droppedTags},
		"content over paragraphs":           {"<video>\n\nhidden\n\n- hidden\n\n</video>\n\nshown", droppedContent | droppedTags},
		"content that never ends":           {"shown\n\n<video>\n\nhidden\n\n> hidden", droppedContent | droppedTags},
		"content that ends with its block":  {"shown <video>hidden\n\nshown\n\n> <video>\n>\n> hidden\n\nshown", droppedContent | droppedTags},
		"content that ends with a tag":      {"<div><span><video>hidden</span>shown</div>shown", droppedContent | droppedTags},
		"content in a cell":                 {"| shown | shown |\n|---|---|\n| <video>hidden</video> | shown |", droppedContent | droppedTags},
		"attributes":                        {"<a data-x=\"hidden\" href='shown' HREF=hidden hidden aria-label = \"hidden>\">shown</a>", droppedTags},
		"attributes over lines":             {"> <p\n> data-x=\"hidden\n> hidden\" align=\"center\">shown</p>", droppedTags},
		"attributes with a text for a size": {"<img width=\"hidden\" height=\"100\" alt=\"shown\" src=\"a.png\">", droppedTags},
		"attributes of an end":              {"<div>\nshown\n</div hidden=\"hidden\">\n\nshown", droppedTags},
		"attributes in later paragraphs":    {"<p data-x=\"hidden\n\nhidden\n\n<b title=\"\">shown</b>", droppedTags},
		"attributes after a link":           {"<p data-a=\"\n\n[hidden](u)\n\n<b data-x=\"> hidden\">shown</b>", droppedTags},
		"tag":                               {"<hidden text=\"hidden\">shown</hidden> <hidden/> shown", droppedTags},
		"tag that never ends":               {"shown\n\n<div hidden=\"hidden\n\nhidden", droppedTags},
		"tag in code":                       {"`<shown data-x=\"shown\">`\n\n```\n<shown shown>\n```", 0},
		"no hidden text":                    {"<details open><summary>shown</summary>shown</details> <template>shown</template>", droppedTags},
		"what a style hides":                {"<p style=\"display:none\" hidden=\"\">shown</p>", droppedTags},
		"tags that show as text":            {"<script data-x=\"shown\">shown</script> <style>shown</style> <textarea shown=\"<!-- hidden -->\">", htmlComments},
		"words after a language":            {"```go hidden hidden\nshown\n```\n\n~~~ shown hidden\nshown", codeWords},
		"language":                          {"```shown\nshown\n```", 0},
	} {
		got, found := withoutHidden(tt.text)
		if want := strings.Count(tt.text, "shown"); strings.Contains(strings.ToLower(got), "hidden") && name != "what a style hides" ||
			strings.Count(got, "shown") != want {
			t.Errorf("%s: %q became %q", name, tt.text, got)
		}
		if found != tt.kinds {
			t.Errorf("%s: it names %q in %q, want %q", name, found, tt.text, tt.kinds)
		}
	}
}

// The rest of a text stays as it was written, also around what is removed.
func TestWithoutHiddenKeepsTheRest(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"a\n\n[x]: # (b)\n\nc":                "a\n\n\n\nc",
		"| a | b |\n|---|---|\n| c | d | e |": "| a | b |\n|---|---|\n| c | d |",
		"```go b\nc\n```":                     "```go\nc\n```",
		`<a data-x="b" href="c">d</a>`:        `<a href="c">d</a>`,
		`<img src="a.png" width="50%" />`:     `<img src="a.png" width="50%" />`,
		"a <unknown>*b*</unknown> c":          "a *b* c",
		"a[^1]\n\n[^1]: b\n[^2]: c\n\nd":      "a[^1]\n\n[^1]: b\n\n\nd",
		`<picture><source media="(prefers-color-scheme: dark)" srcset="b.png"><img alt="c" src="d.png"></picture>`: `<picture><source media="(prefers-color-scheme: dark)" srcset="b.png"><img alt="c" src="d.png"></picture>`,
	} {
		if got, _ := withoutHidden(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}

func TestWithoutInvisibleCharacters(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ text, want string }{
		"zero width":             {"a\u200bb\ufeffc\u2060d", "abcd"},
		"soft hyphen":            {"a\u00adb", "ab"},
		"tag characters":         {"a\U000e0068\U000e0069b", "ab"},
		"variation selectors":    {"a\U000e0101\ufe01b\ufe0f", "ab"},
		"directions":             {"a\u202eb\u2066c", "abc"},
		"control characters":     {"a\x1b\x00b\tc\nd", "ab\tc\nd"},
		"fillers":                {"a\u3164b", "ab"},
		"in code":                {"`a\u200bb`\n\n```\na\u200bb\n```", "`ab`\n\n```\nab\n```"},
		"entities":               {"a&#8203;b&#x200B;c&ZeroWidthSpace;d&shy;e", "abcde"},
		"entities in a tag":      {"<b title=\"a&#8203;b\">c</b>", "<b title=\"ab\">c</b>"},
		"entities in code":       {"`&#8203;` \\&#8203;\n\n```\n&#8203;\n```", "`&#8203;` \\&#8203;\n\n```\n&#8203;\n```"},
		"other entities":         {"&amp; &nbsp; &#65; &unknown;", "&amp; &nbsp; &#65; &unknown;"},
		"emoji":                  {"👩\u200d💻 ❤\ufe0f\u200d🔥 1\ufe0f\u20e3", "👩\u200d💻 ❤\ufe0f\u200d🔥 1\ufe0f\u20e3"},
		"Persian":                {"می\u200cخواهم", "می\u200cخواهم"},
		"several between others": {"é\u200c\u200d\u200cé\ufe0f\ufe0f", "éé\ufe0f"},
	} {
		got, found := withoutHidden(tt.text)
		if got != tt.want {
			t.Errorf("%s: %q became %q, want %q", name, tt.text, got, tt.want)
		}
		if want := tt.text != tt.want; (found.removed() == invisibles) != want {
			t.Errorf("%s: it names %q in %q", name, found, tt.text)
		}
	}
}

func TestHardToSee(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]kinds{
		`[a](https://example.com "b")`:           linkTitles,
		"[a]\n\n[a]: https://example.com 'b'":    linkTitles,
		`<a title="b">a</a>`:                     linkTitles,
		`![a](a.png "b")`:                        otherTitles,
		`<abbr title="b">a</abbr>`:               otherTitles,
		`<a title="">a</a>`:                      0,
		"`[a](b \"c\")` and `<a title=\"b\">`":   0,
		`[a](https://example.com/b) ![c](d.png)`: 0,
		`<img width="1" height="1" src="a.png">`: tinyImages,
		`<img width="1%" src="a.png">`:           tinyImages,
		`<img width="5%" src="a.png">`:           0,
		`$\color{#ffff}{a}$`:                     faintFormulas,
		`$\color{#ffffff80}{a}$`:                 faintFormulas,
		`$\color{hsl(0,0%,100%)}{a}$`:            faintFormulas,
		`$\color{hsl(0,100%,50%)}{a}$`:           0,
		`<img height=0 src="a.png">`:             tinyImages,
		`<img width="100" src="a.png">`:          0,
		`<table width="1"></table>`:              0,
		`$\color{white}{\textsf{a}}$`:            faintFormulas,
		`$$\textcolor{#FFF}{a}$$`:                faintFormulas,
		"$`\\color{#0d1117}a`$":                  faintFormulas,
		`$\color[rgb]{1, 1, 1} a$`:               faintFormulas,
		`$\definecolor{x}{RGB}{250,250,250}$`:    faintFormulas,
		"```math\n\\color{white} a\n```":         faintFormulas,
		"```tex\n$\\color{white} a$\n```":        0,
		`\color{white} without a formula`:        0,
		`$\color{red}{a}$ $\color{#00ff00}{b}$`:  0,
	} {
		got, found := withoutHidden(text)
		if got != text || found != want {
			t.Errorf("%q became %q with %q, want %q", text, got, found, want)
		}
	}
}
