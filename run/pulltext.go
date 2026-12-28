package run

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The headings of a pull request's text. A follow-up finds its way by them, also in a
// text that an earlier version of this program wrote.
const (
	toDecide   = "## Needs your decision"
	choices    = "## Choices made"
	unresolved = "## Unresolved review findings"
	howToTry   = "## How to try it"

	someMissing = "Not everything was built"
	andDecide   = "To decide:"
	unreviewed  = "not reviewed, because no reviewer"
)

var (
	numberedItem = regexp.MustCompile(`^- \*\*(\d+)\.\*\* (.*)$`)
	// lastTag holds the highest number that a decision ever had, so that none gets the
	// number of one that is gone.
	lastTag = regexp.MustCompile(`\n` + hiddenTag + ` last decision (\d+) -->`)
)

// decision is one that the maintainer hasn't answered yet.
type decision struct {
	number int
	text   string
	lines  [2]int // where it starts and ends in the pull request's text
}

// written is what a pull request's text says.
type written struct {
	lines     []string
	decisions []decision
	missing   []string
	choices   []string
	open      []finding
	last      int // the highest number of a decision so far
	reviewed  bool
}

// readText finds the parts that a follow-up keeps. The runner wrote them, but a person
// can have changed anything since.
func readText(body string) written {
	body = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(body)
	w := written{lines: strings.Split(body, "\n"), reviewed: !strings.Contains(body, unreviewed)}
	if found := lastTag.FindStringSubmatch(body); found != nil {
		w.last, _ = strconv.Atoi(found[1])
	}
	// item returns the text of a list item, and the line after it.
	item := func(start int, text string) (string, int) {
		end := start + 1
		for end < len(w.lines) && (strings.HasPrefix(w.lines[end], "  ") || w.lines[end] == "") {
			end++
		}
		for w.lines[end-1] == "" {
			end--
		}
		for _, more := range w.lines[start+1 : end] {
			text += "\n" + strings.TrimPrefix(more, "  ")
		}
		return text, end
	}
	section, missing := "", false
	for i := 0; i < len(w.lines); i++ {
		line := w.lines[i]
		switch {
		case slices.Contains([]string{toDecide, choices, unresolved, howToTry, "---"}, line):
			section = line
		case section == toDecide && strings.HasPrefix(line, someMissing):
			missing = true
		case section == toDecide && line == andDecide:
			missing = false
		case section == toDecide && !missing:
			found := numberedItem.FindStringSubmatch(line)
			if found == nil {
				continue
			}
			number, err := strconv.Atoi(found[1])
			if err != nil {
				continue
			}
			text, end := item(i, found[2])
			w.decisions = append(w.decisions, decision{number, text, [2]int{i, end}})
			w.last = max(w.last, number)
			i = end - 1
		case (section == toDecide || section == choices) && strings.HasPrefix(line, "- "):
			text, end := item(i, line[2:])
			if section == toDecide {
				w.missing = append(w.missing, text)
			} else {
				w.choices = append(w.choices, text)
			}
			i = end - 1
		case section == unresolved && strings.HasPrefix(line, "```"):
			fence, _, _ := strings.Cut(line, "text")
			end := i + 1
			for end < len(w.lines) && w.lines[end] != fence {
				end++
			}
			severity := Minor
			if i >= 2 && w.lines[i-2] == "**Must fix:**" {
				severity = MustFix
			}
			w.open = append(w.open, finding{
				Finding: Finding{Severity: severity, Problem: strings.Join(w.lines[i+1:end], "\n")},
				number:  len(w.open) + 1, old: true,
			})
			i = end
		}
		if section == howToTry {
			break // what a session wrote there can look like anything
		}
	}
	return w
}

// left returns the decisions but for the settled ones.
func (w written) left(settled []int) []decision {
	return slices.DeleteFunc(slices.Clone(w.decisions), func(d decision) bool { return slices.Contains(settled, d.number) })
}

// without returns the text without the settled decisions, and with nothing else
// changed.
func (w written) without(settled []int) string {
	left := w.left(settled)
	if len(left) == len(w.decisions) {
		return strings.Join(w.lines, "\n")
	}
	lines := slices.Clone(w.lines)
	for _, d := range slices.Backward(w.decisions) {
		if slices.Contains(settled, d.number) {
			lines = slices.Delete(lines, d.lines[0], d.lines[1])
		}
	}
	start := slices.Index(lines, toDecide)
	end := start + 1
	for end < len(lines) && !strings.HasPrefix(lines[end], "## ") && lines[end] != "---" {
		end++
	}
	if len(left) == 0 {
		// Only what the runner puts above the decisions can still be there.
		rest := slices.DeleteFunc(slices.Clone(lines[start:end]), func(line string) bool { return line == andDecide })
		if strings.TrimSpace(strings.Join(rest[1:], "")) == "" {
			rest = nil
		} else {
			rest = append(strings.Split(strings.TrimRight(strings.Join(rest, "\n"), "\n"), "\n"), "")
		}
		lines = slices.Replace(lines, start, end, rest...)
	}
	return withLast(strings.Join(lines, "\n"), w.last)
}

// withLast notes the highest number of a decision, under the tag with the issue.
func withLast(body string, last int) string {
	body = lastTag.ReplaceAllString(body, "")
	at := builtFor.FindStringIndex(body)
	if last == 0 || at == nil {
		return body
	}
	return body[:at[1]] + fmt.Sprintf("\n%s last decision %d -->", hiddenTag, last) + body[at[1]:]
}
