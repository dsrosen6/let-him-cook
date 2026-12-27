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
		if want := strings.Contains(text, "hidden"); removed != want {
			t.Errorf("%s: it says %t about removing something from %q", name, removed, text)
		}
	}
}
