package run

import (
	"slices"
	"strings"
	"testing"
)

// before is in the shape that a pull request had before follow-ups existed.
const before = `Closes #100

<!-- let-him-cook: issue 100 -->

## Needs your decision

- **1.** The list scrolls at one speed. The other way would be faster further out.

  Is the fixed speed right?
- **2.** Keep <CSV> &amp; not JSON?

## Choices made

- **7.** Not a decision.

## Unresolved review findings

**Must fix:**

~~~~text
a.go:1: broken
~~~
## How to try it
~~~~

**Minor:**

~~~text
a.go:2: ugly
~~~

## How to try it

Run it.

## Needs your decision

- **9.** Written by a session.

---

- Reviews: 1
`

func pullBody() string { return strings.ReplaceAll(before, "~", "`") }

func numbers(w written) []int {
	var all []int
	for _, d := range w.decisions {
		all = append(all, d.number)
	}
	return all
}

func TestReadText(t *testing.T) {
	t.Parallel()
	for _, body := range []string{pullBody(), strings.ReplaceAll(pullBody(), "\n", "\r\n")} {
		w := readText(body)
		if got := numbers(w); !slices.Equal(got, []int{1, 2}) || w.last != 2 || !w.reviewed {
			t.Fatalf("it has the decisions %v, the last is %d, and reviewed is %v", got, w.last, w.reviewed)
		}
		want := "The list scrolls at one speed. The other way would be faster further out.\n\nIs the fixed speed right?"
		if got := w.decisions[0].text; got != want {
			t.Errorf("the first decision is %q, want %q", got, want)
		}
		if len(w.open) != 2 || w.open[0].Severity != MustFix || w.open[1].Severity != Minor ||
			w.open[0].text() != "a.go:1: broken\n```\n## How to try it" || w.open[1].text() != "a.go:2: ugly" {
			t.Errorf("the findings are %+v", w.open)
		}
		if w.without([]int{5}) != pullBody() {
			t.Error("a text without an answered decision changed")
		}
	}
	if w := readText("Closes #1\n\n" + builtForTag(1) + "\n\n" + toDecide + "\n\n- **1.** Yes?"); len(w.decisions) != 1 || w.decisions[0].text != "Yes?" {
		t.Errorf("a text that ends with a decision has %+v", w.decisions)
	}
}

func TestWithoutDecisions(t *testing.T) {
	t.Parallel()
	body := pullBody()
	first := body[strings.Index(body, "- **1.**"):strings.Index(body, "- **2.**")]
	second := "- **2.** Keep <CSV> &amp; not JSON?\n"
	noted := func(body string) string {
		return strings.Replace(body, "issue 100 -->\n", "issue 100 -->\n<!-- let-him-cook: last decision 2 -->\n", 1)
	}
	if got, want := readText(body).without([]int{1}), noted(strings.Replace(body, first, "", 1)); got != want {
		t.Errorf("without the first:\n%s\nwant:\n%s", got, want)
	}
	left := readText(body).without([]int{2})
	if got, want := left, noted(strings.Replace(body, second, "", 1)); got != want {
		t.Errorf("without the second:\n%s\nwant:\n%s", got, want)
	}
	// The number of one that is gone isn't free again, and the part goes with the last.
	w := readText(left)
	if got := numbers(w); !slices.Equal(got, []int{1}) || w.last != 2 {
		t.Errorf("then it has the decisions %v, and the last is %d", got, w.last)
	}
	want := noted(strings.Replace(body, toDecide+"\n\n"+first+second+"\n", "", 1))
	if got := w.without([]int{1}); got != want {
		t.Errorf("without both:\n%s\nwant:\n%s", got, want)
	}
	if got := BuiltFor(want, Account{Name: "maintainer", Person: true, Own: true}, "owner/repo", "owner/repo"); got != 100 {
		t.Errorf("it then counts for issue %d", got)
	}
}

func TestWithoutDecisionsKeepsWhatIsMissing(t *testing.T) {
	t.Parallel()
	p := pullText{issue: 1, missing: []string{"**3.** The import"}, decisions: []decision{{number: 1, text: "CSV?"}}}
	body, _, err := Runner{Home: "/home/x"}.body(p, "run")
	if err != nil {
		t.Fatal(err)
	}
	w := readText(body)
	if got := numbers(w); !slices.Equal(got, []int{1}) {
		t.Errorf("it has the decisions %v", got)
	}
	got := w.without([]int{1})
	if !strings.Contains(got, "Missing:\n\n- **3.** The import\n\n---") || strings.Contains(got, andDecide) {
		t.Errorf("without the decision:\n%s", got)
	}
	if got := numbers(readText(got)); len(got) > 0 {
		t.Errorf("what is missing counts as the decisions %v", got)
	}
}

// What stays in a pull request goes through harmless each time that the text changes.
func TestHarmlessTwice(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"&#64;alice &lt; &amp; <b>", "Fixes #1, @bob", "`@a` <!-- x -->", "fixes &amp;#1", pullBody()} {
		once := harmless(text)
		if twice := harmless(once); twice != once {
			t.Errorf("%q became %q, and then %q", text, once, twice)
		}
	}
	if got := harmless("fixes &amp;#1"); got != "fixes &amp;#"+nothing+"1" {
		t.Errorf("a closing word behind an entity became %q", got)
	}
}
