package run

import (
	"strings"
	"testing"
)

func TestHarmless(t *testing.T) {
	t.Parallel()
	const z = "\u200b"
	tests := []struct{ name, text, want string }{
		{"mention", "Ask @alice, (@org/team) and @b", "Ask @" + z + "alice, (@" + z + "org/team) and @" + z + "b"},
		{"email", "a@example.com", "a@example.com"},
		{"every closing word", "close #1 closes #1 closed #1 fix #1 fixes #1 fixed #1 resolve #1 resolves #1 RESOLVED #1",
			strings.ReplaceAll("close #1 closes #1 closed #1 fix #1 fixes #1 fixed #1 resolve #1 resolves #1 RESOLVED #1", "#1", "#"+z+"1")},
		{"other ways to name an issue", "Fixes: #1, fixes o/r#1, fixes GH-1, fixes **#1**, fixes https://github.com/o/r/issues/1",
			"Fixes: #" + z + "1, fixes o/r#" + z + "1, fixes GH-" + z + "1, fixes **#" + z + "1**, fixes https://github.com/o/r/issues/" + z + "1"},
		{"over two lines", "Fixes\n#1", "Fixes\n#" + z + "1"},
		{"a plain reference", "See #1. The fix is in #2", "See #1. The fix is in #2"},
		{"code", "`@a` and\n\n```\n@a fixes #1 <b>\n```\n\n    @a &amp;", "`@a` and\n\n```\n@a fixes #1 <b>\n```\n\n    @a &amp;"},
		{"not code", "\\`@a\\` ``@a`", "\\`@" + z + "a\\` ``@" + z + "a`"},
		{"code after an address", "https://a.b/`1 @a` `@a`\n\n`https://a.b/` `@a`", "https://a.b/`1 @" + z + "a` `@" + z + "a`\n\n`https://a.b/` `@a`"},
		{"code in math", "$a `@a` $ and\n\n`$HOME` `@a`", "$a `@" + z + "a` $ and\n\n`$HOME` `@a`"},
		{"HTML", "<b>x</b> 1 < 2 <!-- x -->", "&lt;b>x&lt;/b> 1 < 2 &lt;!-- x -->"},
		{"entities", "&#64;alice &commat;alice &lt;", "&amp;#64;alice &amp;commat;alice &lt;"},
		// As HTML, the first fence is none, so what follows only looks like code.
		{"code only while a tag is one", "<div>\n```\nx\n\n```\n@alice <b>\n```", "&lt;div>\n```\nx\n\n```\n@" + z + "alice &lt;b>\n```"},
	}
	for _, tt := range tests {
		if got := harmless(tt.text); got != tt.want {
			t.Errorf("%s: %q became %q, want %q", tt.name, tt.text, got, tt.want)
		}
	}
}

func TestContained(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"Run it.": true, "```sh\nrun\n```": true, "1. a\n2. b": true, "| a |\n|---|\n| b |": true, "<details>\n\ntext": true,
		"```sh\nrun": false, "~~~\nrun\n```": false, "a\n\n````\n```": false,
	} {
		if got := contained(text) == text; got != want {
			t.Errorf("%q can stand as it is: %v, want %v", text, got, want)
		}
	}
}

func TestBuiltFor(t *testing.T) {
	t.Parallel()
	own := Account{Name: "cook[bot]", Own: true}
	body := "Closes #12\n\n" + builtForTag(12) + "\n\n## Choices made\n"
	tests := []struct {
		name, body string
		author     Account
		headRepo   string
		want       int
	}{
		{"the runner's", body, own, "Owner/repo", 12},
		{"edited on the page", strings.ReplaceAll(body, "\n", "\r\n"), own, "owner/repo", 12},
		{"by a person", body, Account{Name: "colleague", Person: true}, "owner/repo", 0},
		{"by another bot", body, Account{Name: "other[bot]"}, "owner/repo", 0},
		{"from a fork", body, own, "fork/repo", 0},
		{"from a fork that is gone", body, own, "", 0},
		{"without the tag", "Closes #12\n", own, "owner/repo", 0},
		{"a quote of the tag", "Closes #12\n\nThe runner writes " + builtForTag(12), own, "owner/repo", 0},
		{"another tag of the runner's", "x\n\n" + questionTag, own, "owner/repo", 0},
	}
	for _, tt := range tests {
		if got := BuiltFor(tt.body, tt.author, tt.headRepo, "owner/repo"); got != tt.want {
			t.Errorf("%s: it counts for issue %d, want %d", tt.name, got, tt.want)
		}
	}
}
