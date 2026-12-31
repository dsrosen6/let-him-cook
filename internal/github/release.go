package github

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// source is the repo that cook itself is released from.
const source = "dsrosen6/let-him-cook"

// maxProgram bounds a download, which has less than 20 MB.
const maxProgram = 256 << 20

// slow is for downloads. Whoever waits for one can end it.
var slow = &http.Client{Timeout: 30 * time.Minute}

// Release is a published version of cook.
type Release struct {
	Tag   string `json:"tag_name"` // such as v1.2.3
	Notes string `json:"body"`
	Draft bool   `json:"draft"`
}

// ReleasesPage is where a person reads what is new.
func (s Server) ReleasesPage() string { return s.Git + "/" + source + "/releases" }

// Releases returns the newest releases of cook. They are public, so this needs no App.
func (s Server) Releases(ctx context.Context) ([]Release, error) {
	response, err := get(ctx, client, s.API+"/repos/"+source+"/releases?per_page=100", "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var all []Release
	if err := json.UnmarshalRead(io.LimitReader(response.Body, maxAnswer), &all); err != nil {
		return nil, fmt.Errorf("reading GitHub's answer: %w", err)
	}
	return all, nil
}

// Download copies a file of the release with a tag to out. The caller has to compare it
// with a checksum from elsewhere.
func (s Server) Download(ctx context.Context, tag, name string, out io.Writer) error {
	response, err := get(ctx, slow, s.ReleasesPage()+"/download/"+tag+"/"+name, "application/octet-stream")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	n, err := io.Copy(out, io.LimitReader(response.Body, maxProgram))
	if err == nil && n == maxProgram {
		err = fmt.Errorf("it is larger than %d MB", maxProgram>>20)
	}
	return err
}

// get asks for something public, without a login.
func get(ctx context.Context, by *http.Client, address, accept string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", accept)
	request.Header.Set("User-Agent", "let-him-cook")
	response, err := by.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("%s answered %s", strings.TrimSuffix(address, "?per_page=100"), job.Printable(response.Status))
	}
	return response, nil
}
