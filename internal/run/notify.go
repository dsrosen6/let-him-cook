package run

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/notify"
)

const (
	// tokenWarning is how many days before its end the Claude token is warned about.
	tokenWarning = 14
	// heldDays is after how many days a message says that no ready work could start.
	heldDays = 3
)

// messages has what was said about the repo, and serverMessages what belongs to no repo.
func (r Runner) messages() notify.Box {
	return notify.Box(filepath.Join(job.StateFolder(r.Home, r.Repo), "messages"))
}

func (r Runner) serverMessages() notify.Box {
	return notify.Box(filepath.Join(job.ServerFolder(r.Home), "messages"))
}

// tell keeps a message about an event, for the next sendMessages. An event that there
// was a message about gets no other one, also after a restart. Nothing fails over it.
func (r Runner) tell(ctx context.Context, event string, m notify.Message) {
	r.tellIn(ctx, r.messages(), event, m)
}

func (r Runner) tellIn(ctx context.Context, box notify.Box, event string, m notify.Message) {
	choice, err := notify.Read(r.Home)
	if err == nil && choice.Sends() {
		err = box.Put(context.WithoutCancel(ctx), event, m, r.Clock.Now())
	}
	if err != nil {
		fmt.Fprintf(r.Out, "There is no message that says %q: %v\n", m.Headline, err)
	}
}

// sendMessages sends what waits. What fails is in cook status, and nothing else depends
// on it.
func (r Runner) sendMessages(ctx context.Context) {
	choice, err := notify.Read(r.Home)
	if err == nil {
		err = errors.Join(
			r.messages().Send(ctx, choice, r.Ntfy, r.Clock.Now),
			r.serverMessages().Send(ctx, choice, r.Ntfy, r.Clock.Now),
		)
	}
	if err != nil {
		fmt.Fprintf(r.Out, "A message couldn't be sent, which changes nothing else: %v\n", err)
	}
}

// runEvent is the end of a run, of which there is one at most, however often its work is
// published again.
func runEvent(run string) string { return "run-" + run }

// tellHandedOver says that an issue or a pull request waits for a person.
func (r Runner) tellHandedOver(ctx context.Context, e ending) {
	if errors.Is(e.err, errStopped) {
		return // the person did that
	}
	k := r.kept
	m := notify.Message{Link: k.Continues}
	if !k.FollowUp {
		m.Link = r.Tracker.Address(k.Number)
	}
	if k.titleCounts {
		m.Text = k.Title
	}
	switch {
	case e.question:
		m.Headline = fmt.Sprintf("There is a question on %s of %s", k.work(), r.Repo)
	case k.FollowUp:
		m.Headline = fmt.Sprintf("The runner gave up on pull request %d of %s", k.Number, r.Repo)
	default:
		m.Headline = fmt.Sprintf("The runner gave up on issue %d of %s", k.Number, r.Repo)
	}
	r.tell(ctx, runEvent(k.Run), m)
}

// tellAnswered says that a follow-up is finished.
func (r Runner) tellAnswered(ctx context.Context, title, address string) {
	m := notify.Message{Headline: fmt.Sprintf("Pull request %d of %s has an answer to its comments", r.kept.Number, r.Repo), Link: address}
	if r.kept.OnlyConflict {
		m.Headline = fmt.Sprintf("The conflict of pull request %d of %s is resolved", r.kept.Number, r.Repo)
	}
	if r.kept.OnlyConflict && r.kept.FailedMerge {
		m.Headline = fmt.Sprintf("The merge of pull request %d of %s with the base branch is repaired", r.kept.Number, r.Repo)
	}
	if r.kept.titleCounts {
		m.Text = title
	}
	r.tell(ctx, runEvent(r.kept.Run), m)
}

// tellEdited says that an issue was handed back because an outsider edited it. They may
// have written its title.
func (r Runner) tellEdited(ctx context.Context, number int, edit Edit) {
	r.tell(ctx, fmt.Sprintf("edited-%d-%d", number, edit.At.Unix()), notify.Message{
		Headline: fmt.Sprintf("Issue %d of %s was edited by somebody without write access after it was marked ready", number, r.Repo),
		Link:     r.Tracker.Address(number),
	})
}

func brokenEvent(jobName string, t trouble) string {
	return fmt.Sprintf("broken-%s-%d", jobName, t.Since.Unix())
}

// tellBroken says that the job is broken, once until it works again. Like the issue about
// it, the message holds nothing that was printed.
func (r Runner) tellBroken(ctx context.Context, jobName string, t trouble) {
	repo, _, _ := r.approved() // without it, no name from there is in the text
	what, fix := t.explain(repo)
	m := notify.Message{
		Headline: fmt.Sprintf("The job %s of %s is broken", jobName, r.Repo),
		Text:     strings.ReplaceAll(what+"\nTo fix it: "+fix, "`", ""),
	}
	if t.Issue != 0 {
		m.Headline += fmt.Sprintf(", see issue %d", t.Issue)
		m.Link = r.Tracker.Address(t.Issue)
	}
	r.tell(ctx, brokenEvent(jobName, t), m)
}

// tellWorks says that the job works again, if there was a message that it doesn't.
func (r Runner) tellWorks(ctx context.Context, jobName string, t trouble) {
	if !r.messages().Has(brokenEvent(jobName, t)) {
		return
	}
	m := notify.Message{Headline: fmt.Sprintf("The job %s of %s works again", jobName, r.Repo)}
	if t.Issue != 0 {
		m.Link = r.Tracker.Address(t.Issue)
	}
	r.tell(ctx, fmt.Sprintf("works-%s-%d", jobName, t.Since.Unix()), m)
}

// tokenEnd returns the day on which the Claude token ends, if that is soon. The App's key
// doesn't end, and what the runner makes with it renews itself.
func (r Runner) tokenEnd() (day string, soon bool, err error) {
	text, err := os.ReadFile(jobunit.TokenEndPath(r.Home))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil // it was entered before there was such a file
	}
	if err != nil {
		return "", false, err
	}
	day = strings.TrimSpace(string(text))
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return "", false, fmt.Errorf("reading %s: %w", jobunit.TokenEndPath(r.Home), err)
	}
	return day, r.Clock.Now().AddDate(0, 0, tokenWarning).Format(time.DateOnly) >= day, nil
}

// tellTokenEnds warns about the end of the Claude token, once for the server.
func (r Runner) tellTokenEnds(ctx context.Context) {
	day, soon, err := r.tokenEnd()
	if err != nil {
		fmt.Fprintf(r.Out, "It isn't known when the Claude token ends: %v\n", err)
	}
	if err != nil || !soon || r.Clock.Now().Format(time.DateOnly) >= day { // then the job is broken
		return
	}
	r.tellIn(ctx, r.serverMessages(), "claude-token-"+day, notify.Message{
		Headline: "The Claude token of the server with the job of " + r.Repo + " ends on " + day,
		Text:     "No session can sign in after that. Replace it on the server with: cook token claude",
	})
}

// holding is kept from the first start at which nothing of the ready work could start.
type holding struct {
	Since time.Time `json:"since"`
}

func (r Runner) heldPath() string { return filepath.Join(job.StateFolder(r.Home, r.Repo), "held.json") }

// notHeld notes that work starts, or that there is none.
func (r Runner) notHeld() {
	if err := removeIfThere(r.heldPath()); err != nil {
		fmt.Fprintf(r.Out, "Since when work is held back isn't up to date: %v\n", err)
	}
}

// held notes that a usage limit or the stop time kept all ready work from starting, and
// says so once that has gone on for days. The next is what would have started.
func (r Runner) held(ctx context.Context, next Work) {
	var h holding
	text, err := os.ReadFile(r.heldPath())
	if err == nil {
		err = json.Unmarshal(text, &h)
	}
	if err != nil || h.Since.IsZero() { // it is the first, or damaged
		h.Since = r.Clock.Now().UTC()
		if text, err = json.Marshal(h); err == nil {
			err = job.Keep(r.heldPath(), text)
		}
		if err != nil {
			fmt.Fprintf(r.Out, "That work is held back couldn't be written down: %v\n", err)
		}
		return
	}
	if !daysAfter(heldDays, r.Clock.Now(), h.Since) {
		return
	}
	r.tell(ctx, fmt.Sprintf("held-%d", h.Since.Unix()), notify.Message{
		Headline: fmt.Sprintf("No ready work of %s could start for %d days", r.Repo, heldDays),
		Text: fmt.Sprintf("Usage limits or stop times hold it back. Next would be %s. To start it now, run on the server: cook run %d",
			next, next.Number),
		Link: r.Tracker.Address(next.Number),
	})
	r.sendMessages(ctx)
}

// lookIfHeld returns what a start leaves whose stop time passed before it looked for work
// again. That holds work back only if nothing was started for this start.
func (r Runner) lookIfHeld(ctx context.Context, jobName string, started bool) Choice {
	if _, err := r.approvedJob(jobName); err != nil {
		return Choice{}
	}
	if paused, err := r.paused(ctx, jobName); err != nil || paused {
		return Choice{}
	}
	choice, err := r.Pick(ctx)
	switch {
	case err != nil:
		fmt.Fprintf(r.Out, "Whether that holds back any work isn't known: %v\n", err)
	case started:
	case choice.Next.Number == 0:
		r.notHeld()
	default:
		r.held(ctx, choice.Next)
	}
	return choice
}

// tokenEnds adds to an overview that the Claude token ends soon.
func (r Runner) tokenEnds(o *Overview) {
	day, soon, err := r.tokenEnd()
	if err != nil {
		o.unread("When the Claude token ends", err)
	}
	if err != nil || !soon {
		return
	}
	what := fmt.Sprintf("The Claude token ends on %s. No session can sign in after that.", day)
	if r.Clock.Now().Format(time.DateOnly) >= day {
		what = fmt.Sprintf("The Claude token ended on %s, so no session can sign in.", day)
	}
	o.Problems = append(o.Problems, Problem{what, "cook token claude"})
}

// unsent adds the messages that weren't sent.
func (r Runner) unsent(o *Overview) {
	const most = 5
	choice, err := notify.Read(r.Home)
	if err != nil {
		o.Problems = append(o.Problems, ProblemOf(err))
		return
	}
	if !choice.Sends() {
		return
	}
	var failed []notify.Entry
	for _, box := range []notify.Box{r.serverMessages(), r.messages()} {
		entries, err := box.Failed(r.Clock.Now())
		if err != nil {
			o.unread("Which messages weren't sent", err)
		}
		failed = append(failed, entries...)
	}
	if len(failed) == 0 {
		return
	}
	slices.SortStableFunc(failed, func(a, b notify.Entry) int { return b.At.Compare(a.At) })
	what := "These messages to you weren't sent, or may not have arrived:"
	for _, e := range failed[:min(most, len(failed))] {
		what += fmt.Sprintf("\n- %s: %s", e.At.Local().Format(clockTime), e.Headline)
		if e.Link != "" {
			what += " (" + e.Link + ")"
		}
		what += "\n  " + e.Outcome()
	}
	if more := len(failed) - most; more > 0 {
		what += fmt.Sprintf("\n- and %d older ones", more)
	}
	o.Problems = append(o.Problems, Problem{what, "To try it out or to choose another way, run: cook notify"})
}
