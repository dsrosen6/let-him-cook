// Package job reads job files and keeps the approved copy of them.
package job

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// Folder is where a repo keeps its job files.
const Folder = ".claude/let-him-cook"

// Files holds the text of job files by their path under Folder.
type Files map[string]string

// Repo is what the job files of a repo say.
type Repo struct {
	Base       string
	Checks     []string
	FullChecks []string
	// Hosts are the internet hosts that sessions and checks may reach.
	Hosts  []string
	Env    map[string]string
	Labels Labels
	Jobs   []Job // by name
}

// Labels are the names of the labels on GitHub.
type Labels struct {
	Ready, InProgress, Waiting string
}

// Job is one issue job.
type Job struct {
	Name string
	// Lift names the hard limits that a person lifted for this job.
	Lift []string
	// Locked are files and folders, from the top of the repo, that a person keeps this job
	// from changing.
	Locked []string
	// MaxOpenPullRequests is 0 when there is no limit.
	MaxOpenPullRequests int
	Build, Review       Model
	FixRounds           int
	SessionTime         time.Duration
	SessionUSD          float64
	ChecksLimit         time.Duration
	KeepLogsDays        int
	Schedule            []Start
	Instructions        string
}

// Model is what a session runs with.
type Model struct {
	Name, Effort string
}

// Start is one entry of a job's schedule.
type Start struct {
	// At is a time in systemd's format. Read doesn't check it, because only
	// systemd can.
	At string
	// Stop is a time such as 07:00, or empty when there is none.
	Stop           string
	Max5h, MaxWeek int // percent
}

// CIWorkflows is the one hard limit that can be lifted.
const CIWorkflows = "ci-workflows"

// settings are the parsed job files of a repo, before they are checked.
type settings struct {
	repo map[string]any
	jobs map[string]map[string]any // by name
}

// translation turns settings of one format into the next one. It changes only
// what was parsed, never a file.
type translation func(*settings) error

// translations holds one entry for each format older than the newest. The first
// one translates format 1 into format 2.
var translations []translation

// Read reads the job files of a repo. Its error names every problem.
func Read(files Files) (Repo, error) { return read(files, translations) }

func read(files Files, translations []translation) (Repo, error) {
	var problems []string
	report := func(file, format string, args ...any) {
		problems = append(problems, path.Join(Folder, file)+": "+Printable(fmt.Sprintf(format, args...)))
	}
	parse := func(file string) map[string]any {
		var values map[string]any
		if _, err := toml.Decode(files[file], &values); err != nil {
			if failed, ok := errors.AsType[toml.ParseError](err); ok {
				report(file, "line %d can't be read as TOML: %s; correct that line", failed.Position.Line, failed.Message)
			} else {
				report(file, "it can't be read as TOML: %v; correct it", err)
			}
			return nil
		}
		if values == nil {
			values = map[string]any{}
		}
		return values
	}

	const repoFile = "repo.toml"
	if _, found := files[repoFile]; !found {
		report(repoFile, "the file is missing; add it")
		return Repo{}, problemsError(problems)
	}
	parsed := settings{repo: parse(repoFile), jobs: map[string]map[string]any{}}
	if parsed.repo == nil {
		return Repo{}, problemsError(problems)
	}

	// The format decides how everything else is read, so it comes first.
	top := &table{file: path.Join(Folder, repoFile), values: parsed.repo, problems: &problems}
	newest := len(translations) + 1
	format := top.take("format", "a whole number from 1", fmt.Sprintf("format = %d", newest),
		func(n int64) bool { return n >= 1 })
	if format > int64(newest) {
		report(repoFile, "format is %d, and this cook reads formats up to %d; install a newer cook", format, newest)
	}
	if len(problems) > 0 {
		return Repo{}, problemsError(problems)
	}

	names := map[string]bool{}
	for _, file := range slices.Sorted(maps.Keys(files)) {
		if !utf8.ValidString(files[file]) {
			report(file, "it has bytes that aren't UTF-8 text; save it as UTF-8")
			continue
		}
		if file == repoFile {
			continue
		}
		parts := strings.Split(file, "/")
		if len(parts) != 3 || parts[0] != "jobs" || (parts[2] != "job.toml" && parts[2] != "instructions.md") {
			report(file, "cook reads no file with this name; correct the name, or move the file out of %s", Folder)
			continue
		}
		name := parts[1]
		if !jobName.MatchString(name) {
			report(file, "%q can't be the name of a job; rename the folder to letters, digits, and . _ - inside", name)
			continue
		}
		names[name] = true
		if parts[2] == "job.toml" {
			if values := parse(file); values != nil {
				parsed.jobs[name] = values
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		folder := path.Join("jobs", name)
		if _, found := files[folder+"/job.toml"]; !found {
			report(folder+"/job.toml", "the file is missing; add it, or remove the folder")
		}
		if _, found := files[folder+"/instructions.md"]; !found {
			report(folder+"/instructions.md", "the file is missing; add it, even if it is empty")
		}
	}

	for _, translate := range translations[format-1:] {
		if err := translate(&parsed); err != nil {
			return Repo{}, fmt.Errorf("translating the job files from format %d: %w", format, err)
		}
	}

	repo := readRepo(top)
	for _, name := range slices.Sorted(maps.Keys(parsed.jobs)) {
		file := path.Join(Folder, "jobs", name, "job.toml")
		job := readJob(&table{file: file, values: parsed.jobs[name], problems: &problems})
		job.Name = name
		job.Instructions = files[path.Join("jobs", name, "instructions.md")]
		repo.Jobs = append(repo.Jobs, job)
	}
	if len(problems) > 0 {
		return Repo{}, problemsError(problems)
	}
	return repo, nil
}

func problemsError(problems []string) error {
	return errors.New("the job files can't be used:\n  " + strings.Join(problems, "\n  "))
}

var (
	jobName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// hostName is an exact name with a dot. Its last part starts with a letter,
	// so neither an IP address nor localhost, which would be the server itself,
	// is one.
	hostName  = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)
	modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\[\]-]*$`)
	clock     = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

func readRepo(t *table) Repo {
	t.take("tracker", `"github"`, `tracker = "github"`, func(s string) bool { return s == "github" })
	repo := Repo{
		Base:       t.take("base", "the name of a branch", `base = "main"`, branchName),
		Checks:     t.list("checks", "a command", `checks = ["go test ./..."], or checks = [] for none`, filled),
		FullChecks: t.list("full_checks", "a command", `full_checks = ["make e2e"], or full_checks = [] for none`, filled),
		Hosts: t.list("hosts", "an exact host name in lower case, without https:// or a port",
			`hosts = ["proxy.golang.org", "storage.googleapis.com"], or hosts = [] for none. `+
				"A Go repo often needs both of these hosts, but anyone can store files on storage.googleapis.com, "+
				"so granting it gives a session more reach than Go packages", hostName.MatchString),
		Env: map[string]string{},
	}

	env := t.inner("env", " in env", "env = {}")
	for _, name := range slices.Sorted(maps.Keys(env.values)) {
		switch {
		case !envName.MatchString(name):
			env.problem("%s in env can't be the name of a variable; use letters, digits and _", name)
		case strings.HasPrefix(name, "ANTHROPIC_"), strings.HasPrefix(name, "CLAUDE_"):
			env.problem("%s in env isn't allowed, because it could change how Claude Code signs in or works; remove it", name)
		default:
			repo.Env[name] = env.take(name, "text", name+` = "value"`,
				func(s string) bool { return !strings.ContainsRune(s, 0) })
		}
	}

	labels := t.inner("labels", " in [labels]",
		`labels = { ready = "ready-for-agent", in_progress = "in-progress", waiting = "needs-maintainer" }`)
	label := func(name, example string) string {
		return labels.take(name, "the name of a label", fmt.Sprintf("%s = %q", name, example), filled)
	}
	repo.Labels = Labels{
		Ready:      label("ready", "ready-for-agent"),
		InProgress: label("in_progress", "in-progress"),
		Waiting:    label("waiting", "needs-maintainer"),
	}
	labels.done()
	// GitHub ignores case in the name of a label.
	same := func(a, b string) bool { return a != "" && strings.EqualFold(a, b) }
	if l := repo.Labels; same(l.Ready, l.InProgress) || same(l.Ready, l.Waiting) || same(l.InProgress, l.Waiting) {
		labels.problem("ready, in_progress and waiting in [labels] have to be three labels; change the one that is used twice")
	}

	t.done()
	return repo
}

func readJob(t *table) Job {
	kind := t.take("kind", `"issue"`, `kind = "issue"`, func(s string) bool { return s == "issue" || s == "open" })
	if kind == "open" {
		// An open job has other settings, so nothing else in it can be judged.
		t.problem(`kind is "open", and open jobs aren't supported yet; use kind = "issue" or remove the job`)
		return Job{}
	}

	job := Job{
		Lift: t.list("lift", `"`+CIWorkflows+`"`, `lift = [], or lift = ["`+CIWorkflows+`"]`,
			func(s string) bool { return s == CIWorkflows }),
		MaxOpenPullRequests: readMaxOpen(t),
		Build:               readModel(t, "build", "medium"),
		Review:              readModel(t, "review", "high"),
		FixRounds:           t.whole("fix_rounds", 0, math.MaxInt32, 1),
		ChecksLimit:         t.duration("checks_limit", "30m"),
		KeepLogsDays:        t.whole("keep_logs_days", 1, math.MaxInt32, 30),
	}

	if t.has("locked") {
		for _, item := range t.list("locked", "the path of a file or folder from the top of the repo, without . or .. in it, and without * or ?",
			`locked = [".claude/settings.json", "scripts"]`, lockable) {
			job.Locked = append(job.Locked, strings.TrimSuffix(item, "/"))
		}
	}

	limit := t.inner("session_limit", " in session_limit", `session_limit = { time = "2h", usd = 25 }`)
	job.SessionTime = limit.duration("time", "2h")
	if usd, whole := limit.values["usd"].(int64); whole {
		limit.values["usd"] = float64(usd)
	}
	job.SessionUSD = limit.take("usd", "a number above 0", "usd = 25",
		func(n float64) bool { return n > 0 && !math.IsInf(n, 0) })
	limit.done()

	job.Schedule = readSchedule(t)
	t.done()
	return job
}

func readMaxOpen(t *table) int {
	const name, example = "max_open_pull_requests", `max_open_pull_requests = 5`
	if t.values[name] == "none" {
		delete(t.values, name)
		return 0
	}
	return int(t.take(name, `a whole number from 1, or "none"`, example,
		func(n int64) bool { return n >= 1 && n <= math.MaxInt32 }))
}

func readModel(t *table, name, effort string) Model {
	efforts := []string{"low", "medium", "high", "xhigh", "max"}
	inner := t.inner(name, " in "+name, fmt.Sprintf(`%s = { model = "opus", effort = %q }`, name, effort))
	model := Model{
		Name: inner.take("model", "the name of a model", `model = "opus"`, modelName.MatchString),
		Effort: inner.take("effort", "one of "+strings.Join(efforts, ", "), fmt.Sprintf("effort = %q", effort),
			func(s string) bool { return slices.Contains(efforts, s) }),
	}
	inner.done()
	return model
}

func readSchedule(t *table) []Start {
	const example = `[[schedule]] at the end of the file, with start, stop, max_5h and max_week under it`
	// An empty list and a list of inline tables arrive as other types than
	// [[schedule]] does.
	if list, ok := t.values["schedule"].([]any); ok {
		tables := []map[string]any{}
		for _, item := range list {
			if entry, ok := item.(map[string]any); ok {
				tables = append(tables, entry)
			}
		}
		if len(tables) == len(list) {
			t.values["schedule"] = tables
		}
	}
	var starts []Start
	for i, values := range t.take("schedule", "a list of tables", example, anything[[]map[string]any]) {
		entry := &table{file: t.file, place: EntryPlace(i), values: values, problems: t.problems, absent: t.absent, known: t.known}
		start := Start{
			At: entry.take("start", "a time in systemd's format", `start = "*:0/15"`, filled),
			Stop: entry.take("stop", `a time such as "07:00", or "none"`, `stop = "none"`,
				func(s string) bool { return s == "none" || clock.MatchString(s) }),
			Max5h:   entry.whole("max_5h", 1, 100, 60),
			MaxWeek: entry.whole("max_week", 1, 100, 75),
		}
		if start.Stop == "none" {
			start.Stop = ""
		}
		entry.done()
		starts = append(starts, start)
	}
	return starts
}

// EntryPlace names an entry of the schedule in a message.
func EntryPlace(i int) string { return fmt.Sprintf(" in [[schedule]] number %d", i+1) }

func (t *table) whole(name string, low, high int64, example int) int {
	rule := fmt.Sprintf("a whole number from %d", low)
	if high < math.MaxInt32 {
		rule += fmt.Sprintf(" to %d", high)
	}
	return int(t.take(name, rule, fmt.Sprintf("%s = %d", name, example),
		func(n int64) bool { return n >= low && n <= high }))
}

func (t *table) duration(name, example string) time.Duration {
	text := t.take(name, "a length of time above zero", fmt.Sprintf("%s = %q", name, example), func(s string) bool {
		d, err := time.ParseDuration(s)
		return err == nil && d > 0
	})
	d, _ := time.ParseDuration(text) // checked above, or empty and reported
	return d
}

// lockable keeps out what would never match a file in git, so that nobody relies on it.
func lockable(s string) bool {
	name := strings.TrimSuffix(s, "/")
	return Printable(s) == s && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\t\n*?") &&
		name != "" && name != "." && path.Clean(name) == name && !path.IsAbs(name) &&
		name != ".." && !strings.HasPrefix(name, "../")
}

// branchName keeps out what git refuses in the name of a branch.
func branchName(s string) bool {
	return Printable(s) == s && s != "" && !strings.ContainsAny(s, " \t\n~^:?*[\\") &&
		!strings.HasPrefix(s, "-") && !strings.HasPrefix(s, "/") && !strings.HasSuffix(s, "/") &&
		!strings.HasSuffix(s, ".") && !strings.HasSuffix(s, ".lock") &&
		!strings.Contains(s, "..") && !strings.Contains(s, "//") && !strings.Contains(s, "@{")
}
