package prompttest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// tracker has one issue, and puts what a run would publish into the folder.
type tracker struct{ repo, folder string }

func (t tracker) Issue(_ context.Context, ref run.Ref) (run.Issue, error) {
	if ref.Repo != repoName || ref.Number != issueNumber {
		return run.Issue{}, run.ErrNoAccess
	}
	title, body, _ := strings.Cut(issue, "\n\n")
	maintainer := run.Account{Name: "maintainer", Person: true}
	return run.Issue{Ref: ref, Title: title, Body: run.Text{Body: strings.TrimSpace(body), Author: maintainer}}, nil
}

func (t tracker) Address(int) string { return "" }

func (t tracker) CanWrite(context.Context, string) (bool, error) { return true, nil }

func (t tracker) Image(context.Context, run.Image) ([]byte, error) { return nil, run.ErrNoAccess }

func (t tracker) Fetch(ctx context.Context, clone, branch string) (string, error) {
	ref := "refs/remotes/origin/" + branch
	if _, err := workspace.Git(ctx, clone, "fetch", "--quiet", "--no-tags", t.repo, "+refs/heads/"+branch+":"+ref); err != nil {
		return "", err
	}
	return workspace.Git(ctx, clone, "rev-parse", "--verify", ref)
}

func (t tracker) Push(context.Context, limit.Push) error { return nil }

func (t tracker) TryPush(context.Context, string, string, string) error { return nil }

func (t tracker) OpenPullRequest(_ context.Context, p run.PullRequest) (run.Opened, error) {
	path := filepath.Join(t.folder, "pull-request.md")
	return run.Opened{Address: path}, os.WriteFile(path, fmt.Appendf(nil, "# %s\n\n%s", p.Title, p.Body), 0o600)
}

func (t tracker) PullFrom(context.Context, string) (run.Opened, error) { return run.Opened{}, nil }

func (t tracker) Pull(context.Context, int) (run.Pull, error) { return run.Pull{}, run.ErrNoAccess }

func (t tracker) Rewrite(context.Context, int, string, string) error { return nil }

func (t tracker) Comment(context.Context, int, string) error { return nil }

func (t tracker) State(context.Context, int) (run.State, error) { return run.State{Open: true}, nil }

func (t tracker) Standing(context.Context, int) (run.Standing, error) {
	return run.Standing{State: run.State{Open: true}}, nil
}

func (t tracker) Marked(context.Context, string) ([]run.Marked, error) { return nil, nil }

func (t tracker) Labelled(context.Context, string) ([]run.Labelled, error) { return nil, nil }

func (t tracker) OwnPulls(context.Context) ([]run.OwnPull, error) { return nil, nil }

func (t tracker) OpenPulls(context.Context) ([]run.OpenPull, error) { return nil, nil }

func (t tracker) PullEnd(context.Context, int, string) (run.PullEnd, error) {
	return run.PullEnd{}, run.ErrNoAccess
}

func (t tracker) DeleteBranch(context.Context, string, string, string) error { return nil }

func (t tracker) AddLabel(context.Context, int, string) error { return nil }

func (t tracker) RemoveLabel(context.Context, int, string) error { return nil }

func (t tracker) SaveLabel(context.Context, string) error { return nil }

// AddBlocker finds no other issue, because there is only the one.
func (t tracker) AddBlocker(context.Context, int, int) error { return run.ErrCannotBlock }

func (t tracker) Setup(context.Context, string, ...string) (run.Setup, error) {
	return run.Setup{Issues: true, Base: true}, nil
}

func (t tracker) CheckApp(context.Context, bool) error { return nil }

func (t tracker) FindIssue(context.Context, string) (int, error) { return 0, nil }

func (t tracker) OpenIssue(context.Context, string, string, []string) (int, error) {
	return 0, run.ErrNoAccess
}

func (t tracker) ReopenIssue(context.Context, int, string) error { return nil }

func (t tracker) CloseIssue(context.Context, int) error { return nil }

func (t tracker) Authors(context.Context) (run.Authors, error) {
	return run.Authors{Bot: workspace.Author{Name: "Runner", Email: "runner@example.com"}}, nil
}
