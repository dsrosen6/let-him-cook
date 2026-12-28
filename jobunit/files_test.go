package jobunit

import (
	"strings"
	"testing"
)

func TestRunNamesDoNotCollide(t *testing.T) {
	t.Parallel()
	seen := map[string][4]string{}
	for _, parts := range [][4]string{
		{"a-b", "c", "d", "1"},
		{"a", "b-c", "d", "1"},
		{"a", "b", "c-d", "1"},
		{"a", "b", "c", "d-1"},
		{"a-b-c", "d", "1", "1"},
		// A name that holds what a hyphen becomes.
		{`a\x2db`, "c", "d", "1"},
		{`a`, `b\x2dc`, "d", "1"},
		{"a_2db", "c", "d", "1"},
		{"a", "b_2dc", "d", "1"},
		{"a", "_2eb", "c", "d"},
		{"a", ".b", "c", "d"},
		{"a", `\x2eb`, "c", "d"},
	} {
		name, err := RunName(parts[0], parts[1], parts[2], parts[3])
		if err != nil {
			t.Fatalf("RunName(%q): %v", parts, err)
		}
		if other, taken := seen[name]; taken {
			t.Errorf("%q and %q are both %s", parts, other, name)
		}
		seen[name] = parts
		// systemd 259.5 can't start a unit with such a StateDirectory=.
		if strings.Contains(name, `\`) {
			t.Errorf("RunName(%q) = %s, which has a backslash", parts, name)
		}
		if _, err := Session.Unit(name); err != nil {
			t.Errorf("RunName(%q) = %s, which a unit can't have: %v", parts, name, err)
		}
	}
	for _, parts := range [][4]string{{"", "b", "c", "d"}, {"a", "b", "c", ""}, {"a", "b/c", "d", "e"}} {
		if name, err := RunName(parts[0], parts[1], parts[2], parts[3]); err == nil {
			t.Errorf("RunName(%q) = %s, want an error", parts, name)
		}
	}
}

func TestUnitRefusesNamesThatLeaveTheFolder(t *testing.T) {
	t.Parallel()
	for _, run := range []string{"", ".", "..", "../x", "a/b", "a b", "a\n", "é", `a\x2db`, strings.Repeat("a", 250)} {
		if name, err := Check.Unit(run); err == nil {
			t.Errorf("the run %q became the unit %s", run, name)
		}
	}
}

// Whatever is changed for one kind of unit has to reach the other.
func TestOnlyTheSessionUnitGetsTheToken(t *testing.T) {
	t.Parallel()
	files := UnitFiles(1000)
	session, check := files[0].Text, files[1].Text
	token := "LoadCredential=claude-token:/var/lib/let-him-cook/claude-token\n"
	if !strings.Contains(session, token) {
		t.Errorf("the unit for a session doesn't get the token:\n%s", session)
	}
	same := strings.ReplaceAll(strings.Replace(session, token, "", 1), "session,", "check,")
	same = strings.Replace(same, "for a session.", "for a check.", 1)
	if same != check {
		t.Errorf("the units differ in more than the token:\n%s\n%s", session, check)
	}
	for _, file := range files {
		if strings.Contains(file.Text, "{{") {
			t.Errorf("%s has a gap that wasn't filled:\n%s", file.Name, file.Text)
		}
	}
}
