package main

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/token"
)

// removal is what a person types while something is removed.
type removal struct {
	runs  string // about runs that go on
	save  string // about work, when cook is run in a clone
	paths []string
	yes   string // in place of the code, or of the yes for cook uninstall
	first func() // before that
}

func (a *removal) answer(said string) string {
	last := func() {
		if a.first != nil {
			a.first()
		}
	}
	switch match := codePrompt.FindStringSubmatch(said); {
	case strings.HasSuffix(said, "Anything else changes nothing: "):
		return a.runs + "\n"
	case strings.HasSuffix(said, "? [Y/n] "):
		return a.save + "\n"
	case strings.HasSuffix(said, "To go on without that, type nothing: "):
		path := ""
		if len(a.paths) > 0 {
			path, a.paths = a.paths[0], a.paths[1:]
		}
		return path + "\n"
	case strings.HasSuffix(said, "Remove cook? [y/N] "):
		last()
		if a.yes != "" {
			return a.yes
		}
		return "y\n"
	case match != nil:
		last()
		if a.yes != "" {
			return a.yes
		}
		return match[1] + "\n"
	}
	return ""
}

// deleteJob commits that the job's folder is gone.
func (c clone) deleteJob() {
	c.t.Helper()
	c.git("rm", "-qr", jobFiles+"/jobs")
	c.commit()
}

// remove runs cook apply or cook uninstall in the clone, in a terminal.
func (c clone) remove(command string, a removal) (string, error) {
	c.t.Helper()
	return c.removeFrom(c.dir, command, a)
}

func (c clone) removeFrom(dir, command string, a removal) (string, error) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), filepath.Join(c.madeUpServer.dir, "bin", "cook"), command)
	cmd.Dir, cmd.Env = dir, c.env
	return converse(c.t, cmd, a.answer)
}

func (c clone) mustRemove(command string, a removal) string {
	c.t.Helper()
	out, err := c.remove(command, a)
	if err != nil {
		c.t.Fatalf("cook %s: %v\n%s", command, err, out)
	}
	return out
}

func (c clone) userUnits() []string {
	return namesIn(c.t, filepath.Join(c.home(), ".config/systemd/user"))
}

// wantJob checks that all of the job is there, or nothing of it.
func (c clone) wantJob(there bool) {
	c.t.Helper()
	ofRepo := slices.DeleteFunc(c.userUnits(), func(name string) bool { return !strings.Contains(name, "-owner-repo-") })
	if (len(ofRepo) > 0) != there {
		c.t.Errorf("the units of the job are %q", ofRepo)
	}
	if _, err := os.Stat(c.state("approved.json")); (err == nil) != there {
		c.t.Errorf("the approved copy is there: %v, want %v", err == nil, there)
	}
	if _, err := os.Stat(c.state("")); !there && !os.IsNotExist(err) {
		c.t.Errorf("the server still keeps %q of the repo", namesIn(c.t, c.state("")))
	}
}

// saved returns the branches with unfinished work in a clone.
func (r runnable) savedIn(dir string) []string {
	return strings.Fields(r.hub.git(dir, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/unfinished"))
}

func TestApplyRemovesAJobWhoseFolderIsGone(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]string{"the job's folder": jobFiles + "/jobs", "all job files": ".claude"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.mustRun("builds", "12")
			r.git("remote", "set-url", "origin", "https://github.com/owner/other.git")
			r.mustApply()
			r.git("remote", "set-url", "origin", "https://github.com/Owner/Repo.git")
			others := func() (all []string) {
				for _, path := range []string{".config/systemd/user", ".local/state/let-him-cook"} {
					_ = filepath.WalkDir(filepath.Join(r.home(), path), func(path string, entry fs.DirEntry, err error) error {
						if err == nil && !entry.IsDir() && !strings.Contains(path, "owner/repo") && !strings.Contains(path, "owner-repo") {
							all = append(all, path+"\n"+r.left(strings.TrimPrefix(path, r.madeUpServer.dir)))
						}
						return err
					})
				}
				return all
			}
			before, left := others(), r.hub.branches()

			r.git("rm", "-qr", files)
			if out, err := r.piped(""); err != nil || !strings.Contains(out, "Nothing to apply") {
				t.Errorf("a change that isn't committed was taken over (%v):\n%s", err, out)
			}
			r.commit()
			out, err := r.piped("")
			if err == nil {
				t.Error("cook apply removed the job without a terminal")
			}
			contains(t, out, "no terminal to type the code in")
			out, err = r.remove("apply", removal{yes: "AAAAAA\n"})
			if err == nil {
				t.Error("cook apply removed the job without the code")
			}
			contains(t, out, "nothing was removed, because that wasn't the code")
			r.wantJob(true)
			if on := r.isOn(); len(on) == 0 {
				t.Error("the schedule is off, although nothing was removed")
			}

			out = r.mustRemove("apply", removal{})
			contains(t, out, "The last commit here, on main, has no job any more.",
				"timers of Owner/Repo, its approved copy, logs and records", "These stay:",
				"pull requests, branches and labels", "The job files that the repo still has", "The App also stays installed", "Removed.")
			lacks(t, out, "only on this server", "LOST", "No other repo has a job here")
			r.wantJob(false)
			if on := r.isOn(); len(on) > 0 {
				t.Errorf("these are still on: %q", on)
			}
			if after := others(); !slices.Equal(before, after) {
				t.Errorf("what other repos have or share was\n%s\nand is\n%s", before, after)
			}
			if after := r.hub.branches(); !slices.Equal(after, left) || len(r.hub.openPulls()) != 1 {
				t.Errorf("GitHub has the branches %q, want %q", after, left)
			}
			if out, err := r.remove("apply", removal{}); err == nil || strings.Contains(out, "removes") {
				t.Errorf("cook apply had something to do again:\n%s", out)
			}
			r.wantJob(false)
		})
	}
}

// With other jobs or a new name, the repo's records and work stay.
func TestApplyRemovesWhatARenamedJobLeaves(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.refusePushes()
	contains(t, r.at(0, "builds"), "The job is broken, and issue 500 says so.")
	r.git("mv", jobFiles+"/jobs/build-issues", jobFiles+"/jobs/nightly")
	r.commit()
	contains(t, r.mustApply(), "This removes build-issues", "Issue 500 still reports a job as broken that is gone.", "job nightly is off")
	for _, folder := range []string{"starts", "broken"} {
		if names := namesIn(t, r.state(folder)); len(names) > 0 {
			t.Errorf("%s still has %q", folder, names)
		}
	}
	// It also finishes what an earlier cook apply couldn't.
	for _, file := range []string{"starts/build-issues.json", "broken/build-issues.json", "broken/build-issues.json.lock"} {
		if err := os.WriteFile(r.state(file), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := r.piped(""); err != nil || !strings.Contains(out, "Nothing to apply") {
		t.Errorf("cook apply: %v\n%s", err, out)
	}
	for _, folder := range []string{"starts", "broken"} {
		if names := namesIn(t, r.state(folder)); len(names) > 0 {
			t.Errorf("%s has %q again", folder, names)
		}
	}
	for _, unit := range r.userUnits() {
		if strings.Contains(unit, "build_2dissues") {
			t.Errorf("the unit %s is still there", unit)
		}
	}
	r.waiting(1)
	contains(t, r.must("status", "12"), "no new session begins until it works")
}

// withWork has unfinished work for issue 12 from two tries, and finished work for issue 13
// that waits to be pushed.
func withWork(t *testing.T) runnable {
	t.Helper()
	r := newScheduled(t)
	r.mustFail("crashes")
	r.hub.addIssue(13, "Another", "")
	r.hub.refusePushes()
	r.setClock(startOfTests.Add(time.Hour))
	r.mustFailOn("builds", "13")
	r.waiting(1)
	return r
}

var workOfWithWork = []string{
	"unfinished/12-20261227T120000Z-first-try/work", "unfinished/12-20261227T120000Z/work", "unfinished/13-20261227T130000Z/work",
}

func TestRemovalOffersToSaveWork(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := withWork(t)
			r.deleteJob()
			listed := []string{"This work of ", "Issue 12, from the run of 2026-12-27 12:00:00",
				"Issue 13, from the run of 2026-12-27 13:00:00, finished and waiting to be pushed", "cook run 13"}
			out, err := r.remove(command, removal{save: "n", yes: "no\n"})
			if err == nil {
				t.Error("it went on without the last word")
			}
			_, lost, _ := strings.Cut(out, "is LOST then:")
			contains(t, out, listed...)
			contains(t, lost, "Issue 12, from the run", "Issue 13, from the run")
			r.wantJob(true)
			if got := r.savedIn(r.dir); len(got) > 0 {
				t.Errorf("the branches %q were saved after a no", got)
			}

			r.env = append(r.env, "STANDIN_GITHUB=http://127.0.0.1:1") // it all works without the network
			out = r.mustRemove(command, removal{})
			contains(t, out, listed...)
			lacks(t, out, "LOST")
			r.wantJob(false)
			if got := r.savedIn(r.dir); !slices.Equal(got, workOfWithWork) {
				t.Errorf("the branches are %q, want %q\n%s", got, workOfWithWork, out)
			}
			if got := r.hub.git(r.dir, "for-each-ref", "refs/let-him-cook"); got != "" {
				t.Errorf("the clone still has the refs\n%s", got)
			}
			// All that the branches need is in the clone, also after git tidied up.
			r.git("gc", "-q", "--prune=now")
			r.git("fsck", "--strict")
			if got := r.hub.git(r.dir, "log", "-1", "--format=%s", workOfWithWork[2]); got != "build it" {
				t.Errorf("the work ends with %q", got)
			}
		})
	}
}

// Saving twice makes nothing twice.
func TestRemovalKeepsBranchesOfTheMaintainer(t *testing.T) {
	t.Parallel()
	r := withWork(t)
	r.deleteJob()
	r.git("branch", workOfWithWork[2])
	theirs := r.hub.git(r.dir, "rev-parse", workOfWithWork[2])
	want := append(slices.Clone(workOfWithWork), "unfinished/13-20261227T130000Z-2/work")
	slices.Sort(want)
	for _, yes := range []string{"no\n", ""} {
		out, err := r.remove("apply", removal{yes: yes})
		if (err == nil) != (yes == "") {
			t.Fatalf("cook apply: %v\n%s", err, out)
		}
		contains(t, out, "Saved the branch unfinished/13-20261227T130000Z-2/work")
		if got := r.savedIn(r.dir); !slices.Equal(got, want) {
			t.Errorf("the branches are %q, want %q", got, want)
		}
	}
	if now := r.hub.git(r.dir, "rev-parse", workOfWithWork[2]); now != theirs {
		t.Errorf("the maintainer's branch went from %s to %s", theirs, now)
	}
	r.wantJob(false)
}

// cook unfinished doesn't list it, because the rest of the run's work is in a pull request.
func TestRemovalOffersWhatAPullRequestLeftOut(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.mustRun("builds and leaves a change", "12")
			r.hub.addIssue(13, "Another", "")
			r.setClock(startOfTests.Add(time.Hour))
			r.mustRun("builds", "13") // which leaves nothing out
			r.deleteJob()
			out := r.mustRemove(command, removal{})
			contains(t, out, "Issue 12, from the run of 2026-12-27 12:00:00, what isn't in its pull request")
			lacks(t, out, "Issue 13, from the run", "LOST")
			if got := r.savedIn(r.dir); !slices.Equal(got, []string{"unfinished/12-20261227T120000Z/unfinished"}) {
				t.Errorf("the branches are %q\n%s", got, out)
			}
			r.wantJob(false)
		})
	}
}

func TestRemovalNamesAnswersThatWaitToBeSent(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	r.hub.commentOnPull(comments("Add more.")...)
	r.answers(map[string]any{"reply": "Done."})
	r.hub.refusePushes()
	r.mustFailOn("continues", "100")
	r.waiting(1)
	r.deleteJob()
	out := r.mustRemove("apply", removal{})
	_, lost, _ := strings.Cut(out, "is LOST then:")
	contains(t, lost, "The answers to the comments on pull request 100")
	lacks(t, lost, "from the run of")
	if got := r.savedIn(r.dir); len(got) != 1 {
		t.Errorf("the branches are %q\n%s", got, out)
	}
}

// Its pull request is open, so nothing of it is lost.
func TestRemovalNamesLabelsThatGitHubRefused(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.fail("label", 100)
	if out, err := r.run("builds", "12"); err == nil {
		t.Errorf("cook run succeeded:\n%s", out)
	}
	r.waiting(1)
	r.deleteJob()
	out := r.mustRemove("apply", removal{})
	contains(t, out, "The labels of issue 12 and its pull request, which is open.")
	lacks(t, out, "LOST", "The answers to")
}

func TestRemovalAsksAboutRunsThatGoOn(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		for _, scheduled := range []bool{true, false} {
			t.Run(fmt.Sprint(command, " scheduled ", scheduled), func(t *testing.T) {
				t.Parallel()
				r := newScheduled(t)
				r.deleteJob()
				going := "the run by hand of issue 12"
				if scheduled {
					going = "the scheduled run of issue 12"
					r.elapse("hangs", 1)
					r.waitFor("hanging")
				} else {
					byHand := r.hanging("hangs", "12")
					defer byHand.Wait()
				}
				process := r.process(12)
				for _, answer := range []string{"", "y", "n"} {
					out, err := r.remove(command, removal{runs: answer})
					if err == nil {
						t.Errorf("the answer %q was enough", answer)
					}
					contains(t, out, "Nothing can be removed while something goes on:", going, "nothing was changed")
				}
				if err := process.Signal(syscall.Signal(0)); err != nil {
					t.Errorf("the run was ended unasked: %v", err)
				}
				if len(r.isOn()) == 0 {
					t.Error("the schedule was turned off unasked")
				}
				r.wantJob(true)

				out := r.mustRemove(command, removal{runs: "e"})
				contains(t, out, going, "The schedule of", "is off now, whatever you answer next", "Nothing goes on any more.", "Issue 12, from the run of 2026-12-27 12:00:00")
				r.wantJob(false)
				r.wantReady()
				if got := r.savedIn(r.dir); !slices.Equal(got, []string{"unfinished/12-20261227T120000Z/work"}) {
					t.Errorf("the branches are %q\n%s", got, out)
				}
				if r.shiftIsGoing() {
					t.Error("the shift is still going")
				}
				r.nothingPublished()
			})
		}
	}
}

func TestRemovalWaitsForARun(t *testing.T) {
	t.Parallel()
	for _, scheduled := range []bool{true, false} {
		t.Run(fmt.Sprint("scheduled ", scheduled), func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.hub.addIssue(13, "Another", "") // which the schedule must not take any more
			r.deleteJob()
			reached, goOn := make(chan struct{}), make(chan struct{})
			r.hub.whenAsked(func() { close(reached); <-goOn; r.hub.whenAsked(nil) })
			if scheduled {
				r.elapse("builds", 1)
			} else {
				byHand := r.start("builds", "12")
				if err := byHand.Start(); err != nil {
					t.Fatal(err)
				}
				defer byHand.Wait()
			}
			<-reached
			go func() {
				eventuallyOff := func() bool { return len(namesIn(t, filepath.Join(r.madeUpServer.dir, "enabled"))) == 0 }
				comes(eventuallyOff)
				close(goOn)
			}()
			out := r.mustRemove("apply", removal{runs: "w"})
			contains(t, out, "Nothing goes on any more.", "Removed.")
			lacks(t, out, "only on this server")
			r.wantBuilt(12)
			r.wantJob(false)
		})
	}
}

// Killed runs are listed nowhere until something looks after them.
func TestRemovalKeepsTheWorkOfAKilledRun(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			byHand := r.hanging("hangs", "12")
			r.signal(12, syscall.SIGKILL)
			_ = byHand.Wait()
			r.deleteJob()
			out := r.mustRemove(command, removal{})
			contains(t, out, "Cleaned up after the interrupted run", "Issue 12, from the run of")
			if got := r.savedIn(r.dir); !slices.Equal(got, []string{"unfinished/12-20261227T120000Z/work"}) {
				t.Errorf("the branches are %q\n%s", got, out)
			}
			r.wantJob(false)
			r.noWorkspace()
			r.wantReady()
		})
	}
}

func TestRemovalAsksBeforeWorkIsDeletedThatCannotBeFetched(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			byHand := r.hanging("hangs", "12")
			r.signal(12, syscall.SIGKILL)
			_ = byHand.Wait()
			r.deleteJob()
			broken := r
			r.server("broken.bundle", "hello\n")
			broken.env = append(slices.Clone(r.env), "STANDIN_BUNDLE="+filepath.Join(r.madeUpServer.dir, "broken.bundle"))
			out, err := broken.remove(command, removal{yes: "no\n"})
			if err == nil {
				t.Error("it went on without the last word")
			}
			_, lost, _ := strings.Cut(out, "is LOST then:")
			contains(t, lost, "What the interrupted run 12-20261227T120000Z may have made")
			r.wantJob(true)

			// So once it can be fetched, it still is.
			out, err = r.remove(command, removal{yes: "no\n"})
			if err == nil {
				t.Error("it went on without the last word")
			}
			lacks(t, out, "LOST")
			contains(t, out, "Issue 12, from the run of")
			if got := r.savedIn(r.dir); !slices.Equal(got, []string{"unfinished/12-20261227T120000Z/work"}) {
				t.Errorf("the branches are %q\n%s", got, out)
			}
		})
	}
}

func TestRemovalDeletesAWorkspaceThatCannotBeFetched(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	byHand := r.hanging("hangs", "12")
	r.signal(12, syscall.SIGKILL)
	_ = byHand.Wait()
	r.deleteJob()
	r.server("broken.bundle", "hello\n")
	r.env = append(r.env, "STANDIN_BUNDLE="+filepath.Join(r.madeUpServer.dir, "broken.bundle"))
	contains(t, r.mustRemove("apply", removal{}), "LOST", "Removed.")
	r.wantJob(false)
	r.noWorkspace()
}

// listFor makes a scheduled job without its folder, and the issues 64, 71 and 62.
func listFor(t *testing.T) runnable {
	t.Helper()
	r := newScheduled(t)
	for _, number := range []int{64, 71, 62} {
		r.hub.addIssue(number, "One of a list", "")
	}
	r.deleteJob()
	return r
}

// startsList starts a list in the background, and returns what waits until its terminal
// is done with it.
func (r runnable) startsList(claude string) (wait func()) {
	r.t.Helper()
	cmd := r.start(claude, "64", "71", "62")
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	return func() { _ = cmd.Wait() }
}

// betweenRuns starts a list and holds it once the run of 64 is over and that of 71 isn't
// started yet.
func (r runnable) betweenRuns() (goOn, wait func()) {
	r.t.Helper()
	reached, gone := make(chan struct{}), make(chan struct{})
	looks := 0 // the first is before the list starts
	r.hub.whenStood(func(number int) {
		if number == 71 {
			if looks++; looks == 2 {
				close(reached)
				<-gone
			}
		}
	})
	wait = r.startsList("builds")
	<-reached
	return sync.OnceFunc(func() { close(gone) }), wait
}

func TestRemovalAsksAboutAList(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		for _, between := range []bool{false, true} {
			for _, answer := range []string{"w", "e"} {
				t.Run(fmt.Sprint(command, " between ", between, " ", answer), func(t *testing.T) {
					t.Parallel()
					r := listFor(t)
					want := []string{"Nothing can be removed while something goes on:", "the list 64 71 62 of cook run, in which these still wait: 71, 62"}
					goOn, wait := func() {}, func() {}
					if between {
						goOn, wait = r.betweenRuns()
					} else {
						want = append(want, "the run by hand of issue 64")
						if answer == "w" {
							reached, gone := make(chan struct{}), make(chan struct{})
							var once sync.Once
							r.hub.whenAsked(func() { once.Do(func() { close(reached); <-gone }) })
							goOn = sync.OnceFunc(func() { close(gone) })
							wait = r.startsList("builds")
							<-reached
						} else {
							wait = r.startsList("hangs")
							r.waitFor("hanging")
						}
					}
					defer wait()
					defer goOn()

					out, err := r.remove(command, removal{runs: "n"})
					if err == nil {
						t.Error("the answer n was enough")
					}
					contains(t, out, append(want, "nothing was changed")...)
					lacks(t, out, "a run of 71")
					if !between {
						lacks(t, out, "between two runs")
					}
					if len(r.commands("carry-out-list")) != 1 || len(r.isOn()) == 0 {
						t.Error("something was ended unasked")
					}
					r.wantJob(true)

					// The list is held until the answer is taken.
					taken := func() bool { return len(r.isOn()) == 0 }
					if answer == "e" {
						taken = func() bool {
							lists, _ := filepath.Glob(r.state("lists/*.json"))
							if len(lists) != 1 {
								return false
							}
							text, _ := os.ReadFile(lists[0])
							return strings.Contains(string(text), "ended for a removal")
						}
					}
					if between || answer == "w" {
						go func() { comes(taken); goOn() }()
					}
					out = r.mustRemove(command, removal{runs: answer})
					contains(t, out, append(want, "Nothing goes on any more.")...)
					lacks(t, out, "may still wait for an answer")
					r.wantJob(false)
					r.listIsOver()
					saved := r.savedIn(r.dir)
					switch {
					case answer == "w":
						lacks(t, out, "Nothing more of the list")
						r.wantBuilt(64, 71, 62)
					case between:
						contains(t, out, "Nothing more of the list 64 71 62 is started.")
						r.wantBuilt(64)
					default:
						contains(t, out, "Nothing more of the list 64 71 62 is started.", "Issue 64, from the run of")
						r.nothingPublished()
						if !slices.Equal(saved, []string{"unfinished/64-20261227T120000Z/work"}) {
							t.Errorf("the branches are %q\n%s", saved, out)
						}
					}
					if answer == "e" && r.sessions() != 1 {
						t.Errorf("%d sessions were started, want 1", r.sessions())
					}
				})
			}
		}
	}
}

func TestRemovalStopsWhenAListStartsMeanwhile(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := listFor(t)
			goOn, wait := func() {}, func() {}
			out, err := r.remove(command, removal{first: func() { goOn, wait = r.betweenRuns() }})
			if err == nil {
				t.Error("it was removed beneath a list")
			}
			contains(t, out, "nothing was removed, but the schedule is off until cook resume: a list of runs of", "started in the meantime")
			r.wantJob(true)
			if root := r.asRoot(); root != "" {
				t.Errorf("root commands ran:\n%s", root)
			}
			goOn()
			wait()
			r.wantBuilt(64, 71, 62) // because the approved copy is back
		})
	}
}

// Its questions are open while the job goes, and a list that isn't started is seen nowhere.
func TestAListDoesNotStartAfterARemoval(t *testing.T) {
	t.Parallel()
	r := listFor(t)
	r.changeIssue(71, func(i *fakeIssue) { i.subIssues = 2 })
	cmd := r.start("builds", "64", "71")
	said, err := converse(t, cmd, func(said string) string {
		if !strings.HasSuffix(said, "[y/N] ") {
			return ""
		}
		r.mustRemove("apply", removal{})
		return "y\n"
	})
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, said, "has no approved job files")
	r.wantJob(false)
	r.nothingPublished()
}

func TestRemovalStopsWhenARunStartsMeanwhile(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.deleteJob()
			var byHand *exec.Cmd
			out, err := r.remove(command, removal{first: func() { byHand = r.hanging("hangs", "12") }})
			if err == nil {
				t.Error("it was removed beneath a run")
			}
			contains(t, out, "nothing was removed, but the schedule is off until cook resume: a run of", "started in the meantime")
			r.wantJob(true)
			if on := r.isOn(); len(on) > 0 {
				t.Errorf("these are still on: %q", on)
			}
			r.must("stop", "12")
			_ = byHand.Wait()
			if root := r.asRoot(); root != "" {
				t.Errorf("root commands ran:\n%s", root)
			}
		})
	}
}

// machine returns every path on the made-up server, but for what the stand-ins note.
func (s madeUpServer) machine() []string {
	s.t.Helper()
	var all []string
	if err := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		path, err = filepath.Rel(s.dir, path)
		if err != nil {
			return err
		}
		for _, noted := range []string{"clone", "enabled", "active", "workspaces", "credentials"} {
			if path == noted {
				return fs.SkipDir
			}
		}
		for _, noted := range []string{"*.pid", "*.lock", "*.log", "claude.*", "check.*", "order", "review*", "stand-in.*"} {
			if match, _ := filepath.Match(noted, path); match {
				return nil
			}
		}
		all = append(all, path)
		return nil
	}); err != nil {
		s.t.Fatal(err)
	}
	return all
}

func TestUninstallLeavesNothing(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	before := i.machine()
	if out, err := i.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	i.mustApply()
	r := runnable{clone: i.clone, hub: i.hub}
	r.mustResume()
	r.hub.addIssue(12, "Export the list", "")
	r.mustRun("builds", "12")
	for path, text := range map[string]string{
		r.state("github-token"): "github_pat_old\n",
		filepath.Join(r.home(), ".config/systemd/user", shiftUnit+".d/own.conf"):                 "[Service]\nNice=5\n",
		filepath.Join(r.home(), ".config/systemd/user/let-him-cook-start-gone-repo-job@1.timer"): "[Timer]\n",
		filepath.Join(r.madeUpServer.dir, "let-him-cook-session@12.service.d/own.conf"):          "[Service]\nNice=5\n",
		filepath.Join(r.madeUpServer.dir, "cache/go/module"):                                     "x\n",
		filepath.Join(r.home(), ".local/state/let-him-cook/prompt-tests/one/result"):             "x\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	installed := r.asRoot()

	out, err := r.remove("uninstall", removal{yes: "\n"})
	if err == nil {
		t.Error("cook uninstall went on without a yes")
	}
	contains(t, out, "nothing was removed, because the answer wasn't yes")
	r.wantJob(true)
	if r.asRoot() != installed || len(r.isOn()) == 0 {
		t.Errorf("something changed without a yes:\n%s", r.asRoot())
	}

	out = r.mustRemove("uninstall", removal{})
	shown, _, _ := strings.Cut(out, "Remove cook? [y/N]")
	ran := strings.Split(strings.TrimSpace(strings.TrimPrefix(r.asRoot(), installed)), "\n")
	for _, command := range ran {
		contains(t, shown, "  sudo "+command)
	}
	// Without the units, nobody may be able to use the rule.
	if ran[0] != "rm -f "+jobunit.RulePath || ran[1] != "systemctl reload-or-restart polkit.service" {
		t.Errorf("the rule doesn't go first: %q", ran)
	}
	cook := filepath.Join(r.madeUpServer.dir, "bin/cook")
	contains(t, shown, "The program "+cook, "These stay:", "pull requests, branches and labels", "The job files in each repo", "Lingering")

	want := slices.DeleteFunc(before, func(path string) bool { return path == "bin/cook" })
	if after := r.machine(); !slices.Equal(after, want) {
		t.Errorf("the server has\n%s\nand had without cook\n%s", strings.Join(after, "\n"), strings.Join(want, "\n"))
	}
	if on := r.isOn(); len(on) > 0 {
		t.Errorf("these are still on: %q", on)
	}

	block, _ := pem.Decode([]byte(appsKey().text))
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(public)
	_, end, _ := strings.Cut(out, "cook is removed from this server.")
	contains(t, end, "The GitHub App cook-of-maintainer", r.hub.url+"/settings/apps/cook-of-maintainer\n", "Delete GitHub App",
		"SHA256:"+base64.StdEncoding.EncodeToString(sum[:]), r.hub.url+"/settings/installations\n",
		r.hub.url+"/organizations/owner/settings/installations", "https://claude.ai/settings/claude-code", "/settings/personal-access-tokens",
		"Lingering is left as it is", "loginctl disable-linger ")
	lacks(t, out, inKey(), madeUpToken, "github_pat_old")
}

// It needs no part of the installation: no clone, App, unit, account or job.
func TestUninstallWorksAfterAnInstallationThatStoppedHalfway(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(i installation){
		"nothing was installed": func(installation) {},
		"only the account": func(i installation) {
			i.server("account", "let-him-cook:x:999:999:let-him-cook job account:/nonexistent:/usr/sbin/nologin\n")
		},
		"only units": func(i installation) { i.installUnits() },
		"units that don't hold": func(i installation) {
			i.env = append(i.env, "STANDIN_UNIT=")
			if _, err := i.install("y\n"); err == nil {
				t.Error("cook install accepted an open job unit")
			}
		},
		"a damaged App and approved copy": func(i installation) {
			i.mustApply()
			for _, path := range []string{token.AppPath(i.home()), i.state("approved.json")} {
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		},
		"no job units under a job": func(i installation) { i.mustApply() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := newInstall(t, "259", "holds")
			want := slices.DeleteFunc(i.machine(), func(path string) bool { return path == "bin/cook" })
			prepare(i)
			out, err := i.removeFrom(i.home(), "uninstall", removal{})
			if err != nil {
				t.Fatalf("cook uninstall: %v\n%s", err, out)
			}
			if after := i.machine(); !slices.Equal(after, want) {
				t.Errorf("the server has\n%s\nand had without cook\n%s", strings.Join(after, "\n"), strings.Join(want, "\n"))
			}
			contains(t, out, i.hub.url+"/settings/apps", i.hub.url+"/settings/installations", "https://claude.ai/settings/claude-code")
		})
	}
}

// server writes a file of the made-up server.
func (s madeUpServer) server(name, text string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(text), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func TestUninstallGoesOnAfterAFailure(t *testing.T) {
	t.Parallel()
	r := withWork(t)
	failing := r
	failing.env = append(slices.Clone(r.env), "STANDIN_RM="+"state")
	out, err := failing.remove("uninstall", removal{save: "n"})
	if err == nil {
		t.Error("a root command failed, and cook uninstall went on")
	}
	contains(t, out, "Device or resource busy", "fix that and run cook uninstall again")
	r.waiting(1)
	contains(t, r.mustRemove("uninstall", removal{}), "cook is removed from this server.")
	if got := r.savedIn(r.dir); !slices.Equal(got, workOfWithWork) {
		t.Errorf("the branches are %q, want %q", got, workOfWithWork)
	}
	r.wantJob(false)
}

func TestUninstallAsksForACloneOfEachRepo(t *testing.T) {
	t.Parallel()
	r := withWork(t)
	elsewhere := t.TempDir()
	out, err := r.removeFrom(elsewhere, "uninstall", removal{yes: "n\n"})
	if err == nil {
		t.Error("cook uninstall went on without a yes")
	}
	contains(t, out, "type the path of a clone of owner/repo", "LOST")

	other := t.TempDir()
	r.hub.git(other, "init", "-q")
	r.hub.git(other, "remote", "add", "origin", "https://github.com/owner/other.git")
	out, err = r.removeFrom(elsewhere, "uninstall", removal{paths: []string{"nowhere", other, r.dir}})
	if err != nil {
		t.Fatalf("cook uninstall: %v\n%s", err, out)
	}
	contains(t, out, "nowhere can't be used", other+" is a clone of owner/other.")
	lacks(t, strings.TrimPrefix(out, "LOST"), "LOST")
	if got := r.savedIn(r.dir); !slices.Equal(got, workOfWithWork) {
		t.Errorf("the branches are %q, want %q", got, workOfWithWork)
	}
}

func TestUninstallLeavesWhatIsNotCooks(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	account := "let-him-cook:x:1001:1001:A person:/home/let-him-cook:/bin/bash\n"
	i.server("account", account)
	i.server("group", "let-him-cook:x:1001:\n")
	contains(t, i.mustRemove("uninstall", removal{}), "The account let-him-cook, because cook didn't make it.")
	if i.saved(filepath.Join(i.madeUpServer.dir, "account")) != account || i.saved(filepath.Join(i.madeUpServer.dir, "group")) == "" {
		t.Error("the account or its group is gone")
	}
}

func TestUninstallLeavesAGroupWithoutTheAccount(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	const group = "let-him-cook:x:999:\n"
	i.server("group", group)
	contains(t, i.mustRemove("uninstall", removal{}), "If it was cook: sudo groupdel let-him-cook")
	if i.saved(filepath.Join(i.madeUpServer.dir, "group")) != group {
		t.Error("the group is gone")
	}
}

// A person can have put cook's folders and the program elsewhere, with links to them.
func TestUninstallFollowsLinks(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	elsewhere := t.TempDir()
	units, state := filepath.Join(r.home(), ".config/systemd/user"), filepath.Join(r.home(), ".local/state/let-him-cook")
	for name, path := range map[string]string{"units": units, "state": state, "bin": filepath.Join(r.madeUpServer.dir, "bin")} {
		target := filepath.Join(elsewhere, name)
		if err := errors.Join(os.Rename(path, target), os.Symlink(target, path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(units, "own.service"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := r.mustRemove("uninstall", removal{})
	contains(t, out, filepath.Join(elsewhere, "state")+" and "+state, "cook is removed from this server.", "Lingering is left as it is")
	if names := namesIn(t, elsewhere); !slices.Equal(names, []string{"bin", "units"}) {
		t.Errorf("there are still %q", names)
	}
	if names := r.userUnits(); !slices.Equal(names, []string{"own.service"}) {
		t.Errorf("the link to the units, or what is there, is wrong: %q", names)
	}
	if _, err := os.Lstat(state); !os.IsNotExist(err) {
		t.Errorf("the link %s is still there", state)
	}
	if _, err := os.Lstat(filepath.Join(elsewhere, "bin/cook")); !os.IsNotExist(err) {
		t.Error("the program is still there")
	}
}

// The links are needed most when something is left.
func TestUninstallEndsWithTheLinksWhenTheProgramStays(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	out, err := r.remove("uninstall", removal{first: func() {
		// Then a folder has its name, which can't be deleted like a file.
		cook := filepath.Join(r.madeUpServer.dir, "bin/cook")
		if err := errors.Join(os.Remove(cook), os.MkdirAll(filepath.Join(cook, "full"), 0o700)); err != nil {
			t.Error(err)
		}
	}})
	if err == nil {
		t.Error("the program couldn't be deleted, and cook uninstall says nothing")
	}
	contains(t, out, "all but the program is removed", "delete that file by hand", "https://claude.ai/settings/claude-code")
	lacks(t, out, "cook is removed from this server.")
}

func TestUninstallDeletesTheGroupThatUserdelLeaves(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	if out, err := i.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	i.env = append(i.env, "STANDIN_USERDEL=leaves the group")
	contains(t, i.mustRemove("uninstall", removal{}), "sudo groupdel let-him-cook   (only if the group is still there by then)", "$ sudo groupdel let-him-cook")
	if i.saved(filepath.Join(i.madeUpServer.dir, "group")) != "" {
		t.Error("the group is still there")
	}
}
