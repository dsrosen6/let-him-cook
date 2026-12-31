package jobunit

import (
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

const (
	// MaxUnitName is the length of the longest name that systemd accepts.
	MaxUnitName = 255
	// Account is the job account.
	Account = "let-him-cook"
	// RulePath is where the root rule is installed.
	RulePath = "/etc/polkit-1/rules.d/50-let-him-cook.rules"
)

// State holds what the job units need on the server. It belongs to root, and so
// do the names in it: systemd follows links there as root. It is a variable only
// because the everyday tests have no root.
var State = "/var/lib/let-him-cook"

// The other places on the server are variables for the same reason.
var (
	// UnitFolder is where the units are installed.
	UnitFolder = "/etc/systemd/system"
	// Cache is what the job units have as their cache. systemd makes it.
	Cache = "/var/cache/let-him-cook"
	// SystemFolders are the folders of the server that the job units mount, read-only.
	// What every account can read there, a session can read.
	SystemFolders = []string{"/usr", "/etc", "/bin", "/sbin", "/lib", "/lib64", "/opt"}
)

// Root is the empty folder that the job units start from.
func Root() string { return filepath.Join(State, "root") }

// Handover holds a folder for each run, in which the runner hands in files.
func Handover() string { return filepath.Join(State, "handover") }

// Inside is where a run's folder is inside the job unit. It is a variable only
// because the everyday tests have no mounts.
var Inside = func(run string) string { return "/run/let-him-cook" }

// credential is the name under which systemd hands a session the Claude token.
const credential = "claude-token"

// TokenPath is the file with the Claude token. The maintainer's account can
// change what is in it, but can't put a link in its place.
func TokenPath() string { return filepath.Join(State, credential) }

// TokenEndPath is the file with the day on which the Claude token ends, such as
// 2027-12-27. Claude Code doesn't tell, so it is counted from when it was entered.
func TokenEndPath(home string) string {
	return filepath.Join(job.ServerFolder(home), "claude-token-end")
}

// Kind is what a job unit is for. Both kinds have the same restrictions.
type Kind string

const (
	// Session is for Claude Code. Only this kind gets the Claude token.
	Session Kind = "session"
	// Check is for the repo's checks.
	Check Kind = "check"
)

// Kinds lists every kind.
func Kinds() []Kind { return []Kind{Session, Check} }

// Unit returns the name of the kind's unit for a run.
func (k Kind) Unit(run string) (string, error) {
	name := "let-him-cook-" + string(k) + "@" + run + ".service"
	if !runName.MatchString(run) {
		return "", fmt.Errorf("the run %q can't be part of a unit's name", run)
	}
	if len(name) > MaxUnitName {
		return "", fmt.Errorf("the unit's name %s is longer than systemd allows; use a shorter name for the job", name)
	}
	return name, nil
}

// folderUnitOf returns the name of the unit that makes a run's folder.
func folderUnitOf(run string) string { return "let-him-cook-folder@" + run + ".service" }

// runPattern is what the root rule accepts as a run. A run's name becomes the
// name of a folder, so it can't be "..".
const runPattern = `[A-Za-z0-9:_][A-Za-z0-9:_.-]*`

var runName = regexp.MustCompile("^" + runPattern + "$")

// RunName returns the name of a run of a job, which is unlike that of any run of
// another job.
func RunName(owner, repo, job, run string) (string, error) {
	return JoinName(owner, repo, job, run)
}

// JoinName joins names into a part of a unit's name that no other names give.
func JoinName(parts ...string) (string, error) {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		// A hyphen separates the parts, so escape leaves none inside one.
		if part == "" || strings.Contains(part, "/") {
			return "", errors.New("the owner, repo, job and run each need a name without a slash")
		}
		escaped[i] = escape(part)
	}
	return strings.Join(escaped, "-"), nil
}

// escape writes what a part can't have as an underscore and two hex digits. It
// isn't what systemd-escape does, because that puts in backslashes, and systemd
// 259.5 can't start a unit with a backslash in its StateDirectory=.
func escape(text string) string {
	var b strings.Builder
	for i := range len(text) {
		c := text[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	return b.String()
}

//go:embed job-unit.service
var jobUnit string

//go:embed folder.service
var folderUnit string

//go:embed polkit.rules
var rule string

// Added ends the text of every job unit. It is there only because the tests of cook
// update need a version with other units.
var Added string

// UnitFile is a systemd unit to install.
type UnitFile struct{ Name, Text string }

// UnitFiles returns the units for the maintainer with this user number.
func UnitFiles(maintainer int) []UnitFile {
	var files []UnitFile
	for _, kind := range Kinds() {
		token := ""
		if kind == Session {
			token = "LoadCredential=" + credential + ":" + TokenPath() + "\n"
		}
		files = append(files, UnitFile{
			Name: "let-him-cook-" + string(kind) + "@.service",
			Text: strings.NewReplacer("{{kind}}", string(kind), "{{state}}", State, "{{token}}\n", token).Replace(jobUnit) + Added,
		})
	}
	return append(files, UnitFile{
		Name: "let-him-cook-folder@.service",
		Text: strings.NewReplacer("{{maintainer}}", strconv.Itoa(maintainer), "{{state}}", State).Replace(folderUnit),
	})
}

// Rule returns the polkit rule that lets the maintainer's account start and stop
// job units.
func Rule(account string) (string, error) {
	quoted, err := json.Marshal(account)
	if err != nil {
		return "", fmt.Errorf("writing the account's name into the rule: %w", err)
	}
	return strings.NewReplacer("{{maintainer}}", string(quoted), "{{run}}", runPattern).Replace(rule), nil
}
