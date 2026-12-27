package job

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

// table is one TOML table while it is read. What was read is taken out, so
// what is left at the end is unknown.
type table struct {
	file     string
	place    string // where the table is in the file, such as " in [labels]"
	values   map[string]any
	problems *[]string
	// absent means that the table itself was reported, so what it lacks isn't.
	absent bool
}

func (t *table) problem(format string, args ...any) {
	if !t.absent {
		*t.problems = append(*t.problems, t.file+": "+Printable(fmt.Sprintf(format, args...)))
	}
}

// take returns a required setting. The rule says what is accepted, and the
// example is a line that could go in the file.
func (t *table) take[T any](name, rule, example string, accept func(T) bool) T {
	var none T
	raw, found := t.values[name]
	delete(t.values, name)
	if !found {
		t.problem("%s%s is missing; add %s", name, t.place, example)
		return none
	}
	value, right := raw.(T)
	if !right || !accept(value) {
		t.problem("%s%s is %s, but it has to be %s; write for example %s", name, t.place, shown(raw), rule, example)
		return none
	}
	return value
}

func (t *table) list(name, rule, example string, accept func(string) bool) []string {
	var items []string
	for _, raw := range t.take(name, "a list", example, anything[[]any]) {
		item, right := raw.(string)
		if !right || !accept(item) {
			t.problem("%s%s has %s in it, but each entry has to be %s; write for example %s",
				name, t.place, shown(raw), rule, example)
			continue
		}
		items = append(items, item)
	}
	return items
}

func (t *table) inner(name, place, example string) *table {
	before := len(*t.problems)
	values := t.take(name, "a table", example, anything[map[string]any])
	return &table{t.file, place, values, t.problems, t.absent || len(*t.problems) > before}
}

// done reports every setting that nothing took.
func (t *table) done() {
	for _, name := range slices.Sorted(maps.Keys(t.values)) {
		t.problem("%s%s isn't a setting that cook knows; correct its name or remove it", name, t.place)
	}
}

func anything[T any](T) bool { return true }

func filled(s string) bool { return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) }

func shown(value any) string {
	switch value := value.(type) {
	case string:
		return fmt.Sprintf("%q", value)
	case map[string]any, []map[string]any:
		return "a table"
	case []any:
		return "a list"
	default:
		return fmt.Sprint(value)
	}
}

// Printable writes out the characters that a terminal would act on or not show.
// Without it, text in a job file could hide a change from the person who reads it.
func Printable(text string) string {
	var out strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			out.WriteRune(r)
			continue
		}
		quoted := fmt.Sprintf("%+q", r)
		out.WriteString(quoted[1 : len(quoted)-1])
	}
	return out.String()
}
