package github

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// AddLabel adds a label to an issue or a pull request.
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
	if refused, ok := errors.AsType[*refusal](err); ok && refused.status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("taking off the label %s: %w", name, err)
	}
	return nil
}
