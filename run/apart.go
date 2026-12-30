package run

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/dsrosen6/let-him-cook/job"
)

// Apart is what a shift does in the job unit that is no run and has no record, such as
// the test of a merge. It can take as long as checks_limit. The shift looks whether the
// job is paused after each of these, and before it starts a run.
type Apart struct {
	What string `json:"what"` // goes on after "The shift is"; empty when there is none
	// Pull is the pull request whose merge with the base branch is tested, or 0.
	Pull int `json:"pull,omitzero"`
}

// apartPath is locked for as long as there is one, and says what it is.
func apartPath(home, repo string) string {
	return filepath.Join(job.StateFolder(home, repo), "apart")
}

// noteApart tells the other commands what the shift does, until done is called or this
// process ends. Nothing else depends on it.
func (r Runner) noteApart(a Apart) (done func()) {
	path := apartPath(r.Home, r.Repo)
	claim, err := lockFile(path)
	if err == nil {
		var text []byte
		if text, err = json.Marshal(a); err == nil {
			_, err = claim.file.WriteAt(text, 0)
		}
	}
	if err != nil {
		fmt.Fprintf(r.Out, "What the shift does now couldn't be written down for cook status and cook pause: %v\n", err)
	}
	return func() {
		if claim != nil {
			_ = os.Remove(path) // before the lock ends, so that it can't be that of another shift
			claim.Close()
		}
	}
}

// apartOf returns what a shift of a repo does now that is no run.
func apartOf(home, repo string) (a Apart, err error) {
	file, err := os.Open(apartPath(home, repo))
	if errors.Is(err, fs.ErrNotExist) {
		return Apart{}, nil
	}
	if err != nil {
		return Apart{}, err
	}
	defer file.Close()
	if locked, err := isLocked(file); err != nil || !locked {
		return Apart{}, err
	}
	text, err := io.ReadAll(file)
	if err != nil {
		return Apart{}, err
	}
	if json.Unmarshal(text, &a) != nil {
		return Apart{}, nil // it is being written at this moment
	}
	a.What = job.Printable(a.What)
	return a, nil
}
