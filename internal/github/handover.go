package github

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// found is an issue as the REST API has it, which also calls a pull request one.
type found struct {
	ID     int64  `json:"id"`
	State  string `json:"state"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

func (r Repo) find(ctx context.Context, number int) (found, error) {
	var issue found
	err := r.call(ctx, http.MethodGet, fmt.Sprintf("/issues/%d", number), nil, &issue)
	if answered(err, http.StatusNotFound, http.StatusGone) {
		err = fmt.Errorf("%w: %w", run.ErrNoAccess, err)
	}
	return issue, err
}

// answered says whether GitHub refused a request with one of these statuses.
func answered(err error, statuses ...int) bool {
	refused, ok := errors.AsType[*refusal](err)
	return ok && slices.Contains(statuses, refused.status)
}

// State returns the state of an issue as it is now.
func (r Repo) State(ctx context.Context, number int) (run.State, error) {
	issue, err := r.reporting().find(ctx, number)
	state := run.State{Open: issue.State == "open"}
	for _, label := range issue.Labels {
		state.Labels = append(state.Labels, label.Name)
	}
	return state, err
}

// AddLabel adds a label to an issue.
func (r Repo) AddLabel(ctx context.Context, number int, name string) error {
	send := map[string][]string{"labels": {name}}
	if err := r.call(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/labels", number), send, new(jsontext.Value)); err != nil {
		return fmt.Errorf("adding the label %s: %w", name, err)
	}
	return nil
}

// RemoveLabel takes a label off an issue, if it is there.
func (r Repo) RemoveLabel(ctx context.Context, number int, name string) error {
	err := r.call(ctx, http.MethodDelete, fmt.Sprintf("/issues/%d/labels/%s", number, url.PathEscape(name)), nil, new(jsontext.Value))
	if err != nil && !answered(err, http.StatusNotFound) {
		return fmt.Errorf("taking off the label %s: %w", name, err)
	}
	return nil
}

// AddBlocker marks an issue as blocked by another open issue of the repo.
func (r Repo) AddBlocker(ctx context.Context, number, blocker int) error {
	if blocker == number {
		return run.ErrCannotBlock
	}
	issue, err := r.find(ctx, blocker)
	if errors.Is(err, run.ErrNoAccess) {
		return run.ErrCannotBlock
	}
	if err != nil {
		return err
	}
	if issue.State != "open" || issue.PullRequest != nil {
		return run.ErrCannotBlock
	}
	path := fmt.Sprintf("/issues/%d/dependencies/blocked_by", number)
	var already []found
	// GitHub allows 50 for one issue.
	if err := r.call(ctx, http.MethodGet, path+"?per_page=100", nil, &already); err != nil {
		return err
	}
	if slices.ContainsFunc(already, func(f found) bool { return f.ID == issue.ID }) {
		return nil
	}
	err = r.call(ctx, http.MethodPost, path, map[string]int64{"issue_id": issue.ID}, new(jsontext.Value))
	if answered(err, http.StatusUnprocessableEntity) { // such as when the two would wait for each other
		return fmt.Errorf("%w: %w", run.ErrCannotBlock, err)
	}
	return err
}
