package job

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// The files as the spec shows them.
const repoToml = `# A clash that was left stays here as a comment.
format = 1
tracker = "github"
base = "main"
checks = ["go vet ./...", "go test ./..."]
full_checks = []
hosts = ["proxy.golang.org", "sum.golang.org"]
env = {}

[labels]
ready = "ready-for-agent"
in_progress = "in-progress"
waiting = "needs-maintainer"
`

const jobToml = `kind = "issue"
lift = []                     # or ["ci-workflows"]
max_open_pull_requests = 5    # or "none"
build = { model = "opus", effort = "medium" }
review = { model = "opus", effort = "high" }
fix_rounds = 1
session_limit = { time = "2h", usd = 25 }
checks_limit = "30m"
keep_logs_days = 30

[[schedule]]
start = "*:0/15"
stop = "none"
max_5h = 60
max_week = 75
`

const jobFile = "jobs/build-issues/job.toml"

func example() Files {
	return Files{"repo.toml": repoToml, jobFile: jobToml, "jobs/build-issues/instructions.md": "Be brief.\n"}
}

func TestReadTheSpecsExample(t *testing.T) {
	got, err := Read(example())
	if err != nil {
		t.Fatal(err)
	}
	want := Repo{
		Base:   "main",
		Checks: []string{"go vet ./...", "go test ./..."},
		Hosts:  []string{"proxy.golang.org", "sum.golang.org"},
		Env:    map[string]string{},
		Labels: Labels{"ready-for-agent", "in-progress", "needs-maintainer"},
		Jobs: []Job{{
			Name:                "build-issues",
			MaxOpenPullRequests: 5,
			Build:               Model{"opus", "medium"},
			Review:              Model{"opus", "high"},
			FixRounds:           1,
			SessionTime:         2 * time.Hour,
			SessionUSD:          25,
			ChecksLimit:         30 * time.Minute,
			KeepLogsDays:        30,
			Schedule:            []Start{{At: "*:0/15", Max5h: 60, MaxWeek: 75}},
			Instructions:        "Be brief.\n",
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestReadOtherValues(t *testing.T) {
	files := example()
	files["repo.toml"] = strings.NewReplacer(
		`env = {}`, `env = { PATH = "/opt/x:/usr/bin", EMPTY = "" }`).Replace(repoToml)
	files[jobFile] = strings.NewReplacer(
		`lift = []`, `lift = ["ci-workflows"]`+"\n"+`locked = [".claude/settings.json", "scripts/", "app/[id]"]`,
		`= 5 `, `= "none" `,
		`usd = 25`, `usd = 2.5`,
		`stop = "none"`, `stop = "07:00"`).Replace(jobToml)
	files["jobs/docs/job.toml"] = strings.Split(jobToml, "[[schedule]]")[0] + "schedule = []\n"
	files["jobs/docs/instructions.md"] = ""
	repo, err := Read(files)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"PATH": "/opt/x:/usr/bin", "EMPTY": ""}; !maps.Equal(repo.Env, want) {
		t.Errorf("env is %v", repo.Env)
	}
	job := repo.Jobs[0]
	if len(job.Lift) != 1 || job.MaxOpenPullRequests != 0 || job.SessionUSD != 2.5 || job.Schedule[0].Stop != "07:00" {
		t.Errorf("got %+v", job)
	}
	if want := []string{".claude/settings.json", "scripts", "app/[id]"}; !slices.Equal(job.Locked, want) {
		t.Errorf("locked is %q, want %q", job.Locked, want)
	}
	if len(repo.Jobs) != 2 || len(repo.Jobs[1].Schedule) != 0 {
		t.Errorf("a job without a start: %+v", repo.Jobs)
	}
}

// A path that never matches a file would lock nothing, and nobody would notice.
func TestReadReportsPathsThatCannotBeLocked(t *testing.T) {
	for _, path := range []string{"", " ", "/", ".", "./", "./a", "..", "../a", "a/../b", "/etc", "a//b", "a//", "*.sh", "a/?", " a", "a\\nb", "\\u202e"} {
		files := example()
		files[jobFile] = `locked = ["` + path + `"]` + "\n" + jobToml
		fails(t, files, 1, Folder+"/"+jobFile+": locked has ", "the path of a file or folder from the top of the repo")
	}
	files := example()
	files[jobFile] = "locked = \"scripts\"\n" + jobToml
	fails(t, files, 1, `locked is "scripts", but it has to be a list`)
}

// Taking out any one setting has to be reported by its name and file, with a
// line to add.
func TestReadReportsEachMissingSetting(t *testing.T) {
	settings := map[string][]string{
		"repo.toml": {"format", "tracker", "base", "checks", "full_checks", "hosts", "env", "ready", "in_progress", "waiting"},
		jobFile: {"kind", "lift", "max_open_pull_requests", "build", "review", "fix_rounds", "session_limit",
			"checks_limit", "keep_logs_days", "start", "stop", "max_5h", "max_week"},
	}
	for file, names := range settings {
		for _, name := range names {
			t.Run(name, func(t *testing.T) {
				files := example()
				var kept []string
				for line := range strings.Lines(files[file]) {
					if !strings.HasPrefix(line, name+" =") {
						kept = append(kept, line)
					}
				}
				files[file] = strings.Join(kept, "")
				fails(t, files, 1, Folder+"/"+file+": "+name, "is missing; add "+name+" = ")
			})
		}
	}

	t.Run("inside an inline table", func(t *testing.T) {
		files := example()
		files[jobFile] = strings.NewReplacer(`model = "opus", effort = "high"`, `model = "opus"`, `time = "2h", `, ``).Replace(jobToml)
		fails(t, files, 2, "effort in review is missing; add effort", "time in session_limit is missing; add time")
	})
	t.Run("whole tables", func(t *testing.T) {
		files := example()
		files["repo.toml"] = strings.Split(repoToml, "[labels]")[0]
		files[jobFile] = strings.Split(jobToml, "[[schedule]]")[0]
		fails(t, files, 2, "labels is missing; add labels = {", "schedule is missing; add [[schedule]]")
	})
}

func TestReadReportsBadSettings(t *testing.T) {
	tests := []struct {
		name, file, old, new string
		want                 string
	}{
		{"unknown", "repo.toml", "[labels]", "colour = 1\n[labels]", "colour isn't a setting that cook knows; correct its name or remove it"},
		{"unknown label", "repo.toml", "ready = ", "done = \"x\"\nready = ", "done in [labels] isn't a setting"},
		{"unknown in a job", jobFile, "fix_rounds", "x = 1\nfix_rounds", "x isn't a setting"},
		{"unknown in a table", jobFile, "usd = 25", "usd = 25, tokens = 1", "tokens in session_limit isn't a setting"},
		{"unknown in the schedule", jobFile, "max_5h", "days = 1\nmax_5h", "days in [[schedule]] number 1 isn't a setting"},
		{"upper case", "repo.toml", "env = {}", "env = {}\nBase = \"x\"", "Base isn't a setting"},
		{"not TOML", "repo.toml", `base = "main"`, "base = main", "line 4 can't be read as TOML"},
		{"twice", jobFile, "fix_rounds = 1", "fix_rounds = 1\nfix_rounds = 2", "line 7 can't be read as TOML"},

		{"format as text", "repo.toml", "format = 1", `format = "1"`, `format is "1", but it has to be a whole number`},
		{"format zero", "repo.toml", "format = 1", `format = 0`, `format is 0, but`},
		{"tracker", "repo.toml", `"github"`, `"gitlab"`, `tracker is "gitlab", but it has to be "github"`},
		{"base with a range", "repo.toml", `"main"`, `"a..b"`, `base is "a..b"`},
		{"base as an option", "repo.toml", `"main"`, `"--force"`, `base is "--force"`},
		{"empty base", "repo.toml", `"main"`, `""`, `base is "", but it has to be the name of a branch; write for example base = "main"`},
		{"check that isn't text", "repo.toml", `"go vet ./..."`, `1`, "checks has 1 in it"},
		{"empty check", "repo.toml", `"go vet ./..."`, `" "`, `checks has " " in it`},
		{"checks as text", "repo.toml", `full_checks = []`, `full_checks = "make"`, `full_checks is "make", but it has to be a list`},
		{"host with a scheme", "repo.toml", "proxy.golang.org", "https://proxy.golang.org", `hosts has "https://proxy.golang.org" in it`},
		{"host with a port", "repo.toml", "proxy.golang.org", "proxy.golang.org:443", "hosts has"},
		{"any host", "repo.toml", "proxy.golang.org", "*.golang.org", "hosts has"},
		{"host by address", "repo.toml", "proxy.golang.org", "127.0.0.1", "hosts has"},
		{"the server itself", "repo.toml", "proxy.golang.org", "localhost", "hosts has"},
		{"env that isn't text", "repo.toml", "env = {}", "env = { CI = true }", `CI in env is true, but it has to be text`},
		{"env with a bad name", "repo.toml", "env = {}", `env = { "A=B" = "x" }`, "can't be the name of a variable"},
		{"env for the API", "repo.toml", "env = {}", `env = { ANTHROPIC_API_KEY = "x" }`, "ANTHROPIC_API_KEY in env isn't allowed"},
		{"env for Claude Code", "repo.toml", "env = {}", `env = { CLAUDE_CONFIG_DIR = "x" }`, "CLAUDE_CONFIG_DIR in env isn't allowed"},
		{"label used twice", "repo.toml", `"in-progress"`, `"Ready-For-Agent"`, "have to be three labels"},

		{"open job", jobFile, `kind = "issue"`, `kind = "open"`, "open jobs aren't supported yet"},
		{"other kind", jobFile, `kind = "issue"`, `kind = "build"`, `kind is "build", but it has to be "issue"`},
		{"other limit", jobFile, `lift = []`, `lift = ["merge"]`, `lift has "merge" in it`},
		{"no pull requests", jobFile, "= 5 ", "= 0 ", "max_open_pull_requests is 0"},
		{"pull requests as text", jobFile, "= 5 ", `= "five" `, `whole number from 1, or "none"`},
		{"effort", jobFile, `"medium"`, `"huge"`, `effort in build is "huge", but it has to be one of low, medium, high, xhigh, max`},
		{"model as an option", jobFile, `{ model = "opus", effort = "high"`, `{ model = "--help", effort = "high"`, "model in review"},
		{"model as text", jobFile, `build = { model = "opus", effort = "medium" }`, `build = "opus"`, `build is "opus", but it has to be a table`},
		{"fix rounds", jobFile, "fix_rounds = 1", "fix_rounds = -1", "fix_rounds is -1, but it has to be a whole number from 0"},
		{"half a round", jobFile, "fix_rounds = 1", "fix_rounds = 1.5", "fix_rounds is 1.5"},
		{"time without a unit", jobFile, `"2h"`, `"2"`, `time in session_limit is "2"`},
		{"no time", jobFile, `"30m"`, `"0m"`, `checks_limit is "0m"`},
		{"no money", jobFile, "usd = 25", "usd = 0", "usd in session_limit is 0"},
		{"no limit on money", jobFile, "usd = 25", "usd = inf", "usd in session_limit is"},
		{"money that isn't a number", jobFile, "usd = 25", "usd = nan", "usd in session_limit is NaN"},
		{"days", jobFile, "= 30", "= 0", "keep_logs_days is 0"},
		{"empty start", jobFile, `"*:0/15"`, `""`, `start in [[schedule]] number 1 is ""`},
		{"stop", jobFile, `stop = "none"`, `stop = "7:00"`, `stop in [[schedule]] number 1 is "7:00"`},
		{"stop past midnight", jobFile, `stop = "none"`, `stop = "24:00"`, "stop in"},
		{"more than all", jobFile, "max_5h = 60", "max_5h = 101", "max_5h in [[schedule]] number 1 is 101, but it has to be a whole number from 1 to 100"},
		{"nothing", jobFile, "max_week = 75", "max_week = 0", "max_week in"},
		{"a character that a terminal acts on", "repo.toml", `"github"`, `"\u001b[2J\u202e"`, `tracker is "\x1b[2J\u202e"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := example()
			if !strings.Contains(files[tt.file], tt.old) {
				t.Fatalf("%q isn't in the example", tt.old)
			}
			files[tt.file] = strings.Replace(files[tt.file], tt.old, tt.new, 1)
			fails(t, files, 1, Folder+"/"+tt.file+": ", tt.want)
		})
	}
}

// Go's proxy redirects some downloads to storage.googleapis.com, where anyone can
// store files.
func TestTheExampleForHostsSaysWhatItGrants(t *testing.T) {
	const line = `hosts = ["proxy.golang.org", "sum.golang.org"]`
	for name, wrong := range map[string]string{
		"missing":     "",
		"not a list":  `hosts = "proxy.golang.org"`,
		"a wrong one": `hosts = ["https://proxy.golang.org"]`,
	} {
		t.Run(name, func(t *testing.T) {
			files := example()
			files["repo.toml"] = strings.Replace(repoToml, line, wrong, 1)
			fails(t, files, 1, `hosts = ["proxy.golang.org", "storage.googleapis.com"], or hosts = [] for none. `,
				"A Go repo often needs both",
				"anyone can store files on storage.googleapis.com, so granting it gives a session more reach than Go packages")
		})
	}
}

func TestReadReportsBadFiles(t *testing.T) {
	const instructions = "jobs/build-issues/instructions.md"
	tests := []struct {
		name   string
		change func(Files)
		want   string
	}{
		{"no repo.toml", func(f Files) { delete(f, "repo.toml") }, "repo.toml: the file is missing"},
		{"no job.toml", func(f Files) { delete(f, jobFile) }, jobFile + ": the file is missing"},
		{"no instructions.md", func(f Files) { delete(f, instructions) }, instructions + ": the file is missing"},
		{"instructions that aren't text", func(f Files) { f[instructions] = "\xff" }, instructions + ": it has bytes that aren't UTF-8"},
		{"unread file", func(f Files) { f["jobs/build-issues/notes.md"] = "" }, "notes.md: cook reads no file with this name"},
		{"unread file at the top", func(f Files) { f["job.toml"] = "" }, "job.toml: cook reads no file with this name"},
		{"job name", func(f Files) { f["jobs/a b/job.toml"] = jobToml }, "can't be the name of a job"},
		{"job name that goes up", func(f Files) { f["jobs/../job.toml"] = jobToml }, "can't be the name of a job"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := example()
			tt.change(files)
			fails(t, files, 1, tt.want)
		})
	}
}

func TestReadReportsEveryProblemAtOnce(t *testing.T) {
	files := example()
	files["repo.toml"] = strings.Replace(repoToml, `"main"`, "1", 1)
	files[jobFile] = strings.Replace(jobToml, "fix_rounds = 1", "rounds = 1", 1)
	fails(t, files, 3, "base is 1", "fix_rounds is missing", "rounds isn't a setting")
}

// What a newer format looks like isn't known, so nothing else is reported.
func TestReadAsksForANewerCook(t *testing.T) {
	files := example()
	files["repo.toml"] = "format = 2\nbranch = \"main\"\n"
	files["jobs/build-issues/new-file"] = ""
	fails(t, files, 1, "format is 2, and this cook reads formats up to 1; install a newer cook")
}

func TestReadTranslatesAnOlderFormat(t *testing.T) {
	// A made-up format 2, in which the branch was called trunk before.
	renames := []translation{func(s *settings) error {
		s.repo["base"] = s.repo["trunk"]
		delete(s.repo, "trunk")
		return nil
	}}
	files := example()
	files["repo.toml"] = strings.Replace(repoToml, "base =", "trunk =", 1)
	before := maps.Clone(files)
	repo, err := read(files, renames)
	if err != nil {
		t.Fatal(err)
	}
	if repo.Base != "main" {
		t.Errorf("base is %q", repo.Base)
	}
	if !maps.Equal(files, before) {
		t.Error("the files were changed")
	}

	files["repo.toml"] = strings.Replace(repoToml, "format = 1", "format = 2", 1)
	if _, err := read(files, renames); err != nil {
		t.Errorf("the newest format was translated: %v", err)
	}

	files["repo.toml"] = repoToml
	impossible := []translation{func(*settings) error { return errors.New("set base first") }}
	if _, err := read(files, impossible); err == nil || !strings.Contains(err.Error(), "set base first") {
		t.Errorf("a translation that failed gave: %v", err)
	}
}

func TestRepoName(t *testing.T) {
	for remote, want := range map[string]string{
		"https://github.com/owner/repo.git":              "owner/repo",
		"https://github.com/Owner/my.repo/":              "Owner/my.repo",
		"https://user:secret@github.com/owner/repo":      "owner/repo",
		"git@github.com:owner/repo.git":                  "owner/repo",
		"ssh://git@github.com/owner/repo.git":            "owner/repo",
		"https://gitlab.com/owner/repo":                  "",
		"https://user:secret@example.com/github.com/a/b": "",
		"https://github.com/owner/..":                    "",
		"https://github.com/../repo":                     "",
		"https://github.com/owner/repo/more":             "",
		"/srv/github.com/owner/repo":                     "",
	} {
		got, err := RepoName(remote)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("RepoName(%q) = %q, %v; want %q", remote, got, err, want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("the error shows a password: %v", err)
		}
	}
}

// fails checks that reading reports exactly count problems, with these parts.
func fails(t *testing.T, files Files, count int, parts ...string) {
	t.Helper()
	_, err := Read(files)
	if err == nil {
		t.Fatal("the files were accepted")
	}
	if got := strings.Count(err.Error(), "\n"); got != count {
		t.Errorf("%d problems, want %d", got, count)
	}
	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q is missing from:\n%v", part, err)
		}
	}
}
