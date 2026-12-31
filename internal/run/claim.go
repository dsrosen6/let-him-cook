package run

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"golang.org/x/sys/unix"
)

// errClaimed means that another run has the issue or pull request.
var errClaimed = errors.New("a run has it already")

// Claim keeps every other run off one issue or pull request, until it is closed or
// the last process that has it ends. GitHub numbers the two together.
type Claim struct{ file *os.File }

// holder is what a claim's file says about the run that has it.
type holder struct {
	Run string `json:"run"`
	// PID is 0 until the process that carries out the run is ready to be stopped.
	PID int `json:"pid"`
}

func claimPath(home, repo string, number int) string {
	return filepath.Join(job.StateFolder(home, repo), "claims", strconv.Itoa(number))
}

// takeClaim returns errClaimed when another run has it.
func takeClaim(home, repo string, number int) (*Claim, error) {
	return lockFile(claimPath(home, repo, number))
}

// lockFile makes the file if there is none, empties it and locks it. It returns
// errClaimed when somebody else has the lock.
func lockFile(path string) (*Claim, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// A lock of this kind belongs to the open file. So a process can hand it to
	// another one, and holderOf can look at it without taking it for a moment.
	err = unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK})
	if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
		err = errClaimed
	}
	c := &Claim{file}
	if err == nil {
		err = file.Truncate(0) // a killed run is still in it
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return c, nil
}

// ClaimHandedIn is the claim that a process got from the one that started it, as an
// open file.
func ClaimHandedIn(fd uintptr) *Claim {
	unix.CloseOnExec(int(fd)) // no command of the run may keep it
	return &Claim{os.NewFile(fd, "claim")}
}

// hold writes down which run has the claim.
func (c *Claim) hold(h holder) error {
	text, err := json.Marshal(h)
	if err != nil {
		return err
	}
	if err := c.file.Truncate(0); err != nil {
		return err
	}
	_, err = c.file.WriteAt(text, 0)
	return err
}

// Close ends this process's part in the claim.
func (c *Claim) Close() error { return c.file.Close() }

// holderOf returns the run that has the claim on an issue or pull request, if there
// is one. The holder is empty while a person is still being asked.
func holderOf(home, repo string, number int) (h holder, claimed bool, err error) {
	file, err := os.Open(claimPath(home, repo, number))
	if errors.Is(err, fs.ErrNotExist) {
		return holder{}, false, nil
	}
	if err != nil {
		return holder{}, false, err
	}
	defer file.Close()
	if locked, err := isLocked(file); err != nil || !locked {
		return holder{}, false, err
	}
	text, err := io.ReadAll(file)
	if err != nil {
		return holder{}, false, err
	}
	if json.Unmarshal(text, &h) != nil {
		h = holder{} // it is being written at this moment
	}
	return h, true, nil
}

// isLocked says whether somebody has the lock of lockFile, without taking it.
func isLocked(file *os.File) (bool, error) {
	lock := unix.Flock_t{Type: unix.F_WRLCK}
	if err := unix.FcntlFlock(file.Fd(), unix.F_OFD_GETLK, &lock); err != nil {
		return false, fmt.Errorf("looking at the lock %s: %w", file.Name(), err)
	}
	return lock.Type != unix.F_UNLCK, nil
}
