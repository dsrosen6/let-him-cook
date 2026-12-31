package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"golang.org/x/sys/unix"
)

// cook update has three locks for the whole server. The first is there as long as it is
// at work. The second is the gate: it is closed from when the root parts are to change
// until they have, and no run or rehearsal starts meanwhile. The third is shared by
// whatever uses the job units, and changing them takes it alone.
func updatePath(home string) string { return filepath.Join(job.ServerFolder(home), "update.lock") }
func gatePath(home string) string   { return filepath.Join(job.ServerFolder(home), "gate.lock") }
func unitsPath(home string) string  { return filepath.Join(job.ServerFolder(home), "units.lock") }

// errUpdating means that cook update has the gate closed.
var errUpdating = errors.New("cook update is changing the parts of cook that need root, or waits for the runs that are going before it does")

// BeginUpdate keeps every other cook update from starting, until the claim is closed.
func BeginUpdate(home string) (*Claim, error) {
	claim, err := lockFile(updatePath(home))
	if errors.Is(err, errClaimed) {
		return nil, errors.New("another cook update is going already, in another terminal, so nothing was changed")
	}
	return claim, err
}

// NotUpdating returns an error while a cook update is going.
func NotUpdating(home string) error {
	going, err := isLockedAt(updatePath(home))
	if err == nil && going {
		err = errors.New("a cook update is going, in another terminal, so nothing was changed; try again once it has ended")
	}
	return err
}

// Hold keeps the job units and the root rule as they are for as long as something uses
// them. The lock belongs to the open file, so a process can hand it to another one.
type Hold struct{ file *os.File }

// Close ends this process's part in the hold, if there is one.
func (h *Hold) Close() {
	if h != nil {
		h.file.Close()
	}
}

// takeHold returns errUpdating while the gate is closed.
func takeHold(home string) (*Hold, error) {
	if closed, err := isLockedAt(gatePath(home)); err != nil {
		return nil, err
	} else if closed {
		return nil, errUpdating
	}
	file, err := openLock(unitsPath(home))
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) { // the gate was closed since
			err = errUpdating
		}
		return nil, err
	}
	return &Hold{file}, nil
}

func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

// awaitHold waits until the gate is open.
func (r Runner) awaitHold(ctx context.Context) (*Hold, error) {
	for said := false; ; {
		hold, err := takeHold(r.Home)
		if !errors.Is(err, errUpdating) {
			return hold, err
		}
		if !said {
			said = true
			fmt.Fprintf(r.Out, "Waiting, because %v.\n", err)
			if r.Scheduled { // it is a shift
				defer r.noteApart(Apart{What: "waiting until cook update has changed the parts of cook that need root", Waits: true})()
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lookAgain):
		}
	}
}

// holdByHand is a hold for what a person starts, who is told to try again.
func (r Runner) holdByHand() (*Hold, error) {
	hold, err := takeHold(r.Home)
	if errors.Is(err, errUpdating) {
		return nil, fmt.Errorf("nothing was started, because %w; try again once that has ended", err)
	}
	if err != nil {
		return nil, err
	}
	// The job units may be those of the new version by now.
	if _, is := replacement(); is {
		hold.Close()
		return nil, errors.New("nothing was started, because cook was updated in the meantime; run the same command again")
	}
	return hold, nil
}

// KeepHold takes over the hold that a process got from the one that started it, as an
// open file. It ends with the process.
func KeepHold(fd uintptr) { unix.CloseOnExec(int(fd)) } // no command of the run may keep it

// startedFrom is where the file of this program was at first. Later the answer would
// follow a file that was moved aside.
var startedFrom, errStartedFrom = os.Executable()

// replacement returns the program that was put in the place of the one that runs here.
func replacement() (program string, is bool) {
	if errStartedFrom != nil {
		return "", false
	}
	this, err := os.Stat("/proc/self/exe") // also when its file is gone
	if err != nil {
		return "", false
	}
	there, err := os.Stat(startedFrom)
	return startedFrom, err == nil && there.Mode().IsRegular() && !os.SameFile(this, there)
}

// goOnAs makes this process the one of another program, with the same arguments. It
// returns only when that fails.
func goOnAs(program string) error {
	// A cook stop that comes before the other program is ready for it would end that. What
	// is ignored stays so for it.
	signal.Ignore(stopSignal)
	return syscall.Exec(program, append([]string{"cook"}, os.Args[1:]...), os.Environ())
}

// Gate is closed for new runs and rehearsals until it is opened.
type Gate struct {
	home  string
	claim *Claim
	alone *os.File // the lock of the job units, once nothing uses them
}

// CloseGate lets what is going end, and nothing new start.
func CloseGate(home string) (*Gate, error) {
	claim, err := lockFile(gatePath(home))
	if err != nil {
		return nil, fmt.Errorf("keeping new runs from starting: %w", err)
	}
	return &Gate{home: home, claim: claim}, nil
}

// Open lets runs start again.
func (g *Gate) Open() {
	if g.alone != nil {
		g.alone.Close()
	}
	g.claim.Close()
}

// AwaitIdle waits until nothing uses the job units any more, and says what it waits for.
// Active returns the job units that go, also those of a runner that was killed.
func (g *Gate) AwaitIdle(ctx context.Context, active func(context.Context) ([]string, error), out io.Writer) error {
	file, err := openLock(unitsPath(g.home))
	if err != nil {
		return err
	}
	g.alone = file
	const lookAtRuns = time.Second
	var told []string
	for idle, wait := false, lookAgain; ; {
		if !idle {
			err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if err != nil && !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
				return fmt.Errorf("locking %s: %w", file.Name(), err)
			}
			idle = err == nil
		}
		var users []unitUser
		if idle {
			users, err = strayUnits(ctx, active)
		} else {
			users, err = unitUsers(ctx, g.home)
			wait = lookAtRuns
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if idle && len(users) == 0 {
			return nil
		}
		told = sayUsers(out, told, users)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// sayUsers prints what is waited for, unless that is what was told before.
func sayUsers(out io.Writer, told []string, users []unitUser) []string {
	var names []string
	for _, u := range users {
		names = append(names, u.name)
	}
	if len(users) == 0 || slices.Equal(names, told) {
		return told
	}
	if told == nil {
		fmt.Fprintln(out, "No new run starts from now on. Waiting for the end of:")
	} else {
		fmt.Fprintln(out, "Still waiting for the end of:")
	}
	for _, u := range users {
		fmt.Fprintf(out, "  - %s%s\n", u.name, u.about)
	}
	return names
}

// unitUser is something that uses the job units.
type unitUser struct {
	name  string // the same until it ends
	about string // goes on after the name
}

// unitUsers returns the runs, the rehearsals and what else shifts do in all repos.
func unitUsers(ctx context.Context, home string) ([]unitUser, error) {
	repos, err := Repos(home)
	if err != nil {
		return nil, err
	}
	var users []unitUser
	for _, repo := range repos {
		g, err := GoingOn(ctx, home, repo)
		if err != nil {
			return nil, err
		}
		for _, r := range g.Runs {
			if r.Run == "" {
				continue // a person is still asked about it, and it won't start
			}
			by := "by hand"
			if r.Scheduled {
				by = "of the schedule"
			}
			about := ""
			if r.Step != "" {
				about = ", now at: " + job.Printable(r.Step)
			}
			users = append(users, unitUser{fmt.Sprintf("%s: the run %s of %s", repo, by, job.Printable(r.work().String())),
				about + fmt.Sprintf("\n    To end it, run in a clone of that repo: cook stop %d", r.Number)})
		}
		isRun := slices.ContainsFunc(g.Runs, func(r Record) bool { return r.Scheduled })
		if g.Apart.What != "" && !g.Apart.Waits && !isRun {
			users = append(users, unitUser{fmt.Sprintf("%s: the shift of the schedule, which is %s", repo, g.Apart.What),
				"\n    To end it, run in a clone of that repo: cook pause --now\n    That turns the schedule off too, until: cook resume"})
		}
		if g.Rehearsal {
			users = append(users, unitUser{name: repo + ": a rehearsal"})
		}
	}
	return users, nil
}

// strayUnits returns the job units that go while no runner has a hold.
func strayUnits(ctx context.Context, active func(context.Context) ([]string, error)) ([]unitUser, error) {
	units, err := active(ctx)
	if err != nil {
		return nil, err
	}
	var users []unitUser
	for _, unit := range units {
		if !strings.HasPrefix(unit, "let-him-cook-folder@") { // which goes with one of the others
			users = append(users, unitUser{"the job unit " + unit, ", which no run has any more\n    To end it: systemctl stop " + unit})
		}
	}
	return users, nil
}
