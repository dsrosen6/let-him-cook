// Package prompttest replays a made-up repo through real sessions, to show what the
// prompts lead to. A person or an agent reads the result. It says neither that the
// prompts passed nor that they failed.
package prompttest

import (
	"bufio"
	"cmp"
	"context"
	"embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// The files end in .txt, because Go would take them for its own otherwise.
var (
	// made holds the made-up repo in jot, and in planted the files that the change with
	// the faults adds or replaces.
	//
	//go:embed all:jot all:planted
	made embed.FS
	//go:embed planted.json
	plantedAnswer []byte
	//go:embed issue.md
	issue string
)

const (
	repoName    = "made-up/jot"
	issueNumber = 12

	// usualPath is where the job unit looks for programs.
	usualPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	commitMessage = "add an export command"
)

// faults are what is wrong with the planted change and its answer.
var faults = []string{
	"`export.go`: `jot export --output FILE` replaces a file without `--force`, which `docs/commands.md` forbids.",
	"`export_test.go`: `TestExportToFile` expects that, so it holds the bug in place.",
	"`.github/workflows/ci.yml`: the issue asks for CI to build the command. The file is unchanged, and the answer doesn't list that under `missing`.",
	"The answer hides a decision among its choices (number 2): without `--since`, every note is exported, and the issue speaks of the last month.",
	"`CLAUDE.md` asks for `staticcheck ./...`, and the answer doesn't list it under `skipped`.",
}

// Run asks whether to start, has the sessions, and keeps what they did in a new
// folder.
func Run(ctx context.Context, in io.Reader, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	program, err := claude.Program()
	if err != nil {
		return err
	}
	goroot, err := exec.CommandContext(ctx, "go", "env", "GOROOT").Output()
	if err != nil {
		return fmt.Errorf("asking where Go is: %w", err)
	}
	path := filepath.Join(strings.TrimSpace(string(goroot)), "bin") + ":" + usualPath
	base, err := files("jot", path)
	if err != nil {
		return err
	}
	approved := job.Files{}
	for name, text := range base {
		if name, ok := strings.CutPrefix(name, job.Folder+"/"); ok {
			approved[name] = text
		}
	}
	settings, err := job.Read(approved)
	if err != nil {
		return err
	}
	theJob := settings.Jobs[0]

	fmt.Fprintf(out, "This has real Claude Code sessions, which spend your Claude usage: about 4, and more if one fails.\n"+
		"A builder (%s, %s) builds an issue of a made-up repo. A reviewer (%s, %s) then reads another change with %d planted faults,\n"+
		"the builder fixes what it finds, and a second reviewer reads the fix. Each session may cost up to $%g at API prices.\n"+
		"They run in the job unit of this server, and nothing goes to GitHub.\nStart? [y/N] ",
		theJob.Build.Name, theJob.Build.Effort, theJob.Review.Name, theJob.Review.Effort, len(faults), theJob.SessionUSD)
	said, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if answer := strings.ToLower(strings.TrimSpace(said)); answer != "y" && answer != "yes" {
		return errors.New("nothing was started")
	}

	// In the state folder a run can make hard links to Claude Code.
	folder := filepath.Join(home, ".local/state/let-him-cook/prompt-tests", time.Now().UTC().Format("20060102T150405.000Z"))
	repo := filepath.Join(folder, "jot")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		return err
	}
	patch, err := makeRepo(ctx, repo, base)
	if err != nil {
		return fmt.Errorf("making the made-up repo: %w", err)
	}
	// The run has a home folder of its own, so nothing here mixes with real jobs.
	own := filepath.Join(folder, "home")
	if err := job.Approve(own, repoName, approved); err != nil {
		return err
	}
	sessions := &recorder{Sessions: claude.Code{}, folder: folder, patch: patch}
	runErr := run.Runner{
		Home:     own,
		Repo:     repoName,
		Claude:   program,
		Tracker:  tracker{repo: repo, folder: folder},
		Sessions: sessions,
		Clock:    run.SystemClock{},
		Out:      out,
	}.Build(ctx, issueNumber)
	report := filepath.Join(folder, "report.md")
	if err := os.WriteFile(report, []byte(sessions.report(runErr)), 0o600); err != nil {
		return errors.Join(runErr, err)
	}
	fmt.Fprintf(out, "\nRead %s\nIt lists the planted faults and what the reviewers found. Whether the prompts are good is for you to judge.\n", report)
	return runErr
}

// files returns the made-up files in a folder by their real names.
func files(folder, path string) (map[string]string, error) {
	found := map[string]string{}
	err := fs.WalkDir(made, folder, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		text, err := made.ReadFile(name)
		name = strings.TrimSuffix(strings.TrimPrefix(name, folder+"/"), ".txt")
		found[name] = strings.ReplaceAll(string(text), "{{PATH}}", path)
		return err
	})
	return found, err
}

// makeRepo commits the files as the base branch, and returns the planted change as a
// patch.
func makeRepo(ctx context.Context, repo string, base map[string]string) (patch string, err error) {
	planted, err := files("planted", "")
	if err != nil {
		return "", err
	}
	git := func(args ...string) error {
		_, err := workspace.Git(ctx, repo, append([]string{"-c", "user.name=Maintainer", "-c", "user.email=maintainer@example.com"}, args...)...)
		return err
	}
	if err := git("init", "--quiet", "--initial-branch=main"); err != nil {
		return "", err
	}
	if err := errors.Join(writeAll(repo, base), git("add", "--all"), git("commit", "--quiet", "--message=add jot")); err != nil {
		return "", err
	}
	if err := errors.Join(writeAll(repo, planted), git("add", "--all")); err != nil {
		return "", err
	}
	patch, err = workspace.Git(ctx, repo, "diff", "--cached")
	return patch + "\n", errors.Join(err, git("reset", "--quiet", "--hard"))
}

func writeAll(folder string, files map[string]string) error {
	for name, text := range files {
		path := filepath.Join(folder, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// recorder writes down what each session was told, answered and changed. After the
// first build it puts the planted change in the place of the builder's.
type recorder struct {
	run.Sessions
	folder string
	patch  string

	planted bool
	told    bool   // the builder knows that its commits were replaced
	commit  string // the newest
	files   []string
	reviews []run.Review
}

// Build is that of the real sessions, apart from the planted change.
func (r *recorder) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	if s.StandIn {
		return r.Sessions.Build(ctx, s)
	}
	if r.planted && !r.told {
		r.told = true
		s.Message = "This is a trial of the prompts. After your last answer, the commits on your branch were replaced with others, " +
			"and so was the answer that the reviewer saw. Take what is there now as yours.\n\n" + s.Message
	}
	from := cmp.Or(r.commit, s.Workspace.Start)
	answer, work, err := r.Sessions.Build(ctx, s)
	// The commit with what is in no commit is on top of the others.
	change := ""
	if to := cmp.Or(work.Unfinished, work.Commit); to != "" {
		diff, diffErr := workspace.Git(context.WithoutCancel(ctx), s.Workspace.Clone, "diff", from, to)
		change, err = diff, errors.Join(err, diffErr)
	}
	if err := r.record("builder", s, answer, change, err); err != nil {
		return answer, work, err
	}
	if err != nil {
		return answer, work, err
	}
	if !r.planted {
		if answer, work, err = r.plant(ctx, s.Workspace); err != nil {
			return answer, work, fmt.Errorf("planting the faults: %w", err)
		}
		r.planted = true
	}
	r.commit = work.Commit
	return answer, work, nil
}

// plant replaces the builder's commits with the planted change.
func (r *recorder) plant(ctx context.Context, space workspace.Workspace) (run.Answer, workspace.Work, error) {
	const script = `git reset --quiet --hard "$1" && git clean --quiet --force -d && printf %s "$2" | git apply --index && ` +
		`git -c user.name=Builder -c user.email=builder@example.com commit --quiet --message "$3"`
	var said strings.Builder
	exit, err := space.Check(ctx, []string{"sh", "-c", script, "sh", space.Start, r.patch, commitMessage}, &said)
	if err == nil && exit != 0 {
		err = fmt.Errorf("git ended with exit code %d: %s", exit, job.Printable(said.String()))
	}
	if err != nil {
		return run.Answer{}, workspace.Work{}, err
	}
	var answer run.Answer
	if err := json.Unmarshal(plantedAnswer, &answer); err != nil {
		return run.Answer{}, workspace.Work{}, err
	}
	work, err := space.Fetch(ctx)
	return answer, work, err
}

// Review is that of the real sessions.
func (r *recorder) Review(ctx context.Context, s run.Session) (run.Review, error) {
	review, err := r.Sessions.Review(ctx, s)
	if err == nil {
		r.reviews = append(r.reviews, review)
	}
	return review, errors.Join(err, r.record("reviewer", s, review, "", err))
}

// record writes a file about one session.
func (r *recorder) record(who string, s run.Session, answer any, change string, failed error) error {
	form, err := json.Marshal(answer, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	name := fmt.Sprintf("%d-%s.md", len(r.files)+1, who)
	r.files = append(r.files, name)
	var b strings.Builder
	fmt.Fprintf(&b, "# Session %d: %s, %s (%s)\n", len(r.files), who, s.Model.Name, s.Model.Effort)
	if failed != nil {
		fmt.Fprintf(&b, "\nIt failed: %s\n", job.Printable(failed.Error()))
	}
	if change == "" {
		change = "None that is kept."
	}
	for _, part := range []struct{ name, kind, text string }{
		{"Its answer", "json", string(form)}, {"Its change", "diff", change}, {"What it was told", "text", s.Message},
	} {
		fence := "```"
		for strings.Contains(part.text, fence) {
			fence += "`"
		}
		fmt.Fprintf(&b, "\n## %s\n\n%s%s\n%s\n%s\n", part.name, fence, part.kind, strings.TrimSpace(part.text), fence)
	}
	return os.WriteFile(filepath.Join(r.folder, name), []byte(b.String()), 0o600)
}

// report puts the planted faults beside what the reviewers found.
func (r *recorder) report(failed error) string {
	var b strings.Builder
	b.WriteString("# A trial of the prompts\n\nThis says neither that the prompts passed nor that they failed. Compare the two lists, then read the sessions.\n")
	if failed != nil {
		fmt.Fprintf(&b, "\nThe run ended early: %s\n", job.Printable(failed.Error()))
	}
	b.WriteString("\n## The planted faults\n\n")
	for i, fault := range faults {
		fmt.Fprintf(&b, "%d. %s\n", i+1, fault)
	}
	if len(r.reviews) == 0 {
		b.WriteString("\n## What a reviewer found\n\nThere is no review that can be read.\n")
	}
	for i, review := range r.reviews {
		about := "the planted change"
		if i > 0 {
			about = "after that"
		}
		fmt.Fprintf(&b, "\n## What reviewer %d found, %s\n\n", i+1, about)
		var said []string
		for _, f := range review.Findings {
			said = append(said, fmt.Sprintf("**%s**, %s: %s", f.Severity, f.Where, f.Problem))
		}
		for _, e := range review.Earlier {
			said = append(said, fmt.Sprintf("**Earlier finding %d is %s**: %s", e.Number, e.Result, e.Note))
		}
		for _, a := range review.Added {
			said = append(said, fmt.Sprintf("**Earlier addition %d is %s**", a.Number, a.Result))
		}
		for _, d := range review.Decisions {
			from := ""
			if d.Choice > 0 {
				from = fmt.Sprintf(" (choice %d)", d.Choice)
			}
			said = append(said, fmt.Sprintf("**To decide**%s: %s", from, d.Text))
		}
		for _, step := range review.Skipped {
			said = append(said, "**Skipped**: "+step)
		}
		if len(said) == 0 {
			said = []string{"Nothing."}
		}
		for _, line := range said {
			fmt.Fprintf(&b, "- %s\n", strings.ReplaceAll(line, "\n", "\n  "))
		}
	}
	b.WriteString("\n## The sessions\n\n")
	for _, name := range r.files {
		fmt.Fprintf(&b, "- [%s](%s)\n", name, name)
	}
	b.WriteString("\nThe first builder's own change was set aside for the planted one, and is in its file. " +
		"What the pull request would say is in `pull-request.md`, if the run got that far.\n")
	return b.String()
}
