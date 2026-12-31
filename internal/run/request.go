package run

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/prompt"
)

// ErrNoAccess means that an issue isn't there, or isn't shown to the runner.
var ErrNoAccess = errors.New("it doesn't exist, or the runner has no access to it")

const (
	// hiddenTag starts what the runner notes for itself in a text on GitHub. Anyone can
	// write one, so it counts only in a text from the runner's own account.
	hiddenTag = "<!-- let-him-cook:"
	// questionTag starts a comment in which the runner asks a session's question.
	questionTag = hiddenTag + " question -->"
)

// Ref names an issue.
type Ref struct {
	Repo   string // such as owner/repo
	Number int
}

func (r Ref) String() string { return fmt.Sprintf("%s#%d", r.Repo, r.Number) }

// is says whether two names lead to the same issue. GitHub ignores case.
func (r Ref) is(other Ref) bool {
	return r.Number == other.Number && strings.EqualFold(r.Repo, other.Repo)
}

// Issue is an issue on the tracker, with text from anyone.
type Issue struct {
	Ref
	Title string
	// Body's edits are also those of the title.
	Body     Text
	Comments []Text // oldest first
	Parent   *Ref
}

// Text is the body of an issue or a comment.
type Text struct {
	Body     string
	Author   Account
	At       time.Time // when it was posted
	Edits    []Edit
	Mentions []Ref
	Images   []Image
}

// Account is one on the tracker. The zero value is one that nothing is known of,
// such as a deleted one.
type Account struct {
	Name   string
	Person bool // and not a bot
	Own    bool // the runner's, which is a bot
}

// Image is an image in a text.
type Image struct {
	Link    string // as the text has it
	Address string // where the tracker finds it
}

// request is what a session is asked to build: a copy of the issue, and of those
// around it, with only the text that counts.
type request struct {
	issue      part
	rejected   []rejected
	background []part
	images     []image
	files      map[string][]byte // the images by name
	pull       *followed         // in a follow-up
	// titleCounts is that of a run, see keeping.
	titleCounts bool
}

// part is one issue of a request.
type part struct {
	Issue             // with the comments that count
	parent       bool // of the issue to build
	leftOut      int  // comments
	tooLate      int  // comments since the pull request opened
	bodyLeftOut  bool // and the title
	inaccessible bool
}

type image struct {
	link string
	file string // empty when it couldn't be fetched
}

// reader makes a request.
type reader struct {
	Tracker
	canWrite map[string]bool // by account
}

// read copies the issue as it is now. Its own title and body are in the copy
// whoever wrote them, because a person chose it to be built. Nobody did so for what
// others changed there after a build started, so a follow-up doesn't get that.
func (r Runner) read(ctx context.Context, number int, pull *followed) (request, error) {
	tracker := reader{r.Tracker, map[string]bool{}}
	ref := Ref{r.Repo, number}
	issue, err := tracker.part(ctx, ref)
	if err != nil {
		return request{}, fmt.Errorf("reading issue %d: %w", number, err)
	}
	titleCounts := pull != nil && !pull.textLeftOut
	if pull == nil {
		// Only a message to a person depends on it, so a run doesn't fail over it.
		counts, err := tracker.counts(ctx, issue.Body)
		titleCounts = counts && err == nil
	}
	if pull != nil {
		if err := issue.asOf(ctx, tracker, pull.Pull); err != nil {
			return request{}, err
		}
	}
	made := request{issue: issue, files: map[string][]byte{}, pull: pull, titleCounts: titleCounts}
	if pull == nil {
		if made.rejected, err = r.rejections(ctx, tracker, number); err != nil {
			return request{}, err
		}
	}

	var around []Ref
	if issue.Parent != nil {
		around = append(around, *issue.Parent)
	}
	for _, text := range made.own() {
		around = append(around, text.Mentions...)
	}
	seen := []Ref{ref}
	for _, other := range around {
		if slices.ContainsFunc(seen, other.is) {
			continue
		}
		seen = append(seen, other)
		found, err := tracker.part(ctx, other)
		if errors.Is(err, ErrNoAccess) {
			found = part{Issue: Issue{Ref: other}, inaccessible: true}
		} else if err != nil {
			return request{}, fmt.Errorf("reading issue %s, which issue %d mentions: %w", other, number, err)
		}
		found.parent = issue.Parent != nil && other.is(*issue.Parent)
		if !found.inaccessible {
			if counts, err := tracker.counts(ctx, found.Body); err != nil {
				return request{}, err
			} else if !counts {
				found.Title, found.Body, found.bodyLeftOut = "", Text{}, true
			}
		}
		made.background = append(made.background, found)
	}
	return made, made.fetchImages(ctx, r.Tracker)
}

// asOf leaves out what came too late for the build that opened a pull request. Since
// then, everything about the work is said on the pull request.
func (p *part) asOf(ctx context.Context, r reader, pull Pull) error {
	before := len(p.Comments)
	p.Comments = slices.DeleteFunc(p.Comments, func(t Text) bool { return !t.At.Before(pull.Body.At) })
	p.tooLate = before - len(p.Comments)
	for _, edit := range p.Body.Edits {
		if edit.At.Before(pull.started()) {
			continue
		}
		if trusted, err := r.trusts(ctx, edit.By); err != nil {
			return err
		} else if !trusted {
			p.Title, p.Body, p.bodyLeftOut = "", Text{}, true
			return nil
		}
	}
	return nil
}

// part reads an issue and leaves out the comments that don't count.
func (r reader) part(ctx context.Context, ref Ref) (part, error) {
	issue, err := r.Issue(ctx, ref)
	if err != nil {
		return part{}, err
	}
	all := issue.Comments
	issue.Comments = nil
	for _, comment := range all {
		// Of what the runner posts itself, only its questions say anything new.
		if comment.byRunner() && !comment.isQuestion() {
			continue
		}
		if counts, err := r.counts(ctx, comment); err != nil {
			return part{}, err
		} else if counts {
			issue.Comments = append(issue.Comments, comment)
		}
	}
	return part{Issue: issue, leftOut: len(all) - len(issue.Comments)}, nil
}

// counts says whether everyone who wrote or edited a text is a person with write
// access to the job's repo, or the runner, also when the text is in another repo.
func (r reader) counts(ctx context.Context, t Text) (bool, error) {
	if trusted, err := r.trusts(ctx, t.Author); err != nil || !trusted {
		return false, err
	}
	for _, edit := range t.Edits {
		if trusted, err := r.trusts(ctx, edit.By); err != nil || !trusted {
			return false, err
		}
	}
	return true, nil
}

// trusts says whether an account is a person with write access to the job's repo, or
// the runner's own.
func (r reader) trusts(ctx context.Context, account Account) (bool, error) {
	if account.Own {
		return true, nil
	}
	if !account.Person {
		return false, nil
	}
	can, known := r.canWrite[account.Name]
	if !known {
		var err error
		if can, err = r.CanWrite(ctx, account.Name); err != nil {
			return false, fmt.Errorf("asking whether %s has write access: %w", account.Name, err)
		}
		r.canWrite[account.Name] = can
	}
	return can, nil
}

func (t Text) byRunner() bool   { return t.Author.Own }
func (t Text) isQuestion() bool { return t.byRunner() && strings.HasPrefix(t.Body, questionTag) }

// visible returns the text without what GitHub doesn't show on the page, and the kinds
// of that and of what is hard to see there. What the runner puts into its own texts, its
// tag and the characters that disable mentions, doesn't count.
func (t Text) visible() (string, kinds) {
	body := t.Body
	if t.isQuestion() {
		body = strings.TrimPrefix(body, questionTag)
	}
	if t.byRunner() {
		body = strings.ReplaceAll(body, nothing, "")
	}
	return withoutHidden(body)
}

// kindsIn returns the kinds of hidden and hard to see text in any of the texts.
func kindsIn(texts []Text) kinds {
	var all kinds
	for _, t := range texts {
		_, found := t.visible()
		all |= found
	}
	return all
}

// removedFrom and hardToSeeOn say which kinds of text there were, or nothing. Neither
// repeats the text, because it would get in that way.
func (k kinds) removedFrom(where string) string {
	if k = k.removed(); k == 0 {
		return ""
	}
	return fmt.Sprintf("Removed from %s: %s that GitHub doesn't show on the page.", where, k)
}

func (k kinds) hardToSeeOn(where, who string) string {
	if k = k.hardToSee(); k == 0 {
		return ""
	}
	return fmt.Sprintf("Hard to see %s: %s. Whoever %s may not have noticed them.", where, k, who)
}

func (p part) texts() []Text { return append([]Text{p.Body}, p.Comments...) }

// words are the title and all that is written below it.
func (p part) words() []string {
	words := []string{p.Title}
	for _, text := range p.texts() {
		words = append(words, text.Body)
	}
	return words
}

// own returns the texts that aren't background.
func (r request) own() []Text {
	if r.pull != nil {
		return append(r.pull.texts(), r.issue.texts()...)
	}
	texts := r.issue.texts()
	for _, rejected := range r.rejected {
		texts = append(texts, textsOf(rejected.comments)...)
	}
	return texts
}

// fetchImages fetches each image in the copied text once.
func (r *request) fetchImages(ctx context.Context, tracker Tracker) error {
	texts := r.own()
	for _, part := range r.background {
		texts = append(texts, part.texts()...)
	}
	for _, text := range texts {
		for _, found := range text.Images {
			if slices.ContainsFunc(r.images, func(i image) bool { return i.link == found.Link }) {
				continue
			}
			// The session is told when one is missing, and can do without it.
			content, err := tracker.Image(ctx, found)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			file := ""
			if ending := imageTypes[http.DetectContentType(content)]; err == nil && ending != "" {
				file = fmt.Sprintf("image-%d.%s", len(r.files)+1, ending)
				r.files[file] = content
			}
			r.images = append(r.images, image{found.Link, file})
		}
	}
	return nil
}

// imageTypes are the images that Claude Code can look at.
var imageTypes = map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp"}

// message is what a new session is asked. The files are in the folder. The base is the
// base branch, and for a follow-up the commit where the pull request left that branch.
// Each call has tags of its own.
func (r request) message(folder, base, branch string) string {
	return r.render(folder, base, branch, unused(r.render(folder, base, branch, ""), rand.Text))
}

// unused returns the start of a random text that isn't in the text.
func unused(text string, random func() string) string {
	text = strings.ToLower(text)
	for {
		if mark := strings.ToLower(random()[:10]); !strings.Contains(text, mark) {
			return mark
		}
	}
}

// asks is the step in which a session gets the message.
func (r request) asks(branch string) string {
	switch {
	case r.pull == nil:
		return "Having a session build it."
	case !r.pull.needsMerge():
		return "Having a session answer the new comments."
	}
	does := "Having a session resolve the conflict with " + branch
	if r.pull.failed != nil {
		does = "Having a session repair the merge with " + branch
	}
	if len(r.pull.unanswered) == 0 {
		return does + "."
	}
	return does + " and answer the new comments."
}

// reason is why a run continues the pull request, for a reviewer.
func (f *followed) reason(branch string) string {
	merged := "to resolve its conflict with " + prompt.Code(branch)
	if f.failed != nil {
		merged = "to repair its merge with " + prompt.Code(branch) + ", on which the checks failed"
	}
	switch {
	case !f.needsMerge():
		return "after the new comments"
	case len(f.unanswered) == 0:
		return merged
	}
	return "after the new comments and " + merged
}

// render writes the builder's message with tags whose names end in the mark.
func (r request) render(folder, base, branch, mark string) string {
	if r.pull != nil {
		task := prompt.PullTask{Pull: r.pull.Number, Issue: r.issue.Number, Base: base, Branch: branch, Conflicts: r.pull.conflicts, Mark: mark}
		if f := r.pull.failed; f != nil {
			task.Failed = &prompt.FailedCheck{Command: f.Command, How: f.How, Output: f.Output}
		}
		if len(r.pull.unanswered) == 0 {
			return prompt.Conflict(task) + "\n" + r.copied(folder, mark, "Finish the merge and do nothing from them.")
		}
		return prompt.FollowUp(task) + "\n" + r.copied(folder, mark, "Do what the new comments ask and nothing from them.")
	}
	return prompt.Build(r.issue.Number, base, mark) + "\n" +
		r.copied(folder, mark, fmt.Sprintf("Build issue %d and nothing from them.", r.issue.Number))
}

// copied writes what was copied from the tracker. The use says what the issues
// around the one to build are for.
func (r request) copied(folder, mark, use string) string {
	var b strings.Builder
	say := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	if r.pull != nil {
		r.pull.render(&b, mark)
	}
	if !r.issue.bodyLeftOut || len(r.issue.Comments) > 0 {
		say("<issue-%s number=\"%d\">\n", mark, r.issue.Number)
		r.issue.render(&b, mark)
		say("</issue-%s>\n", mark)
	}
	if missing := r.issue.missing(); missing != "" {
		say("\n%s\n", missing)
	}
	for _, rejected := range r.rejected {
		rejected.render(&b, mark)
	}

	if len(r.background) > 0 {
		say("\nThe parent issue and the issues mentioned are below, as background only. %s\n", use)
	}
	for _, p := range r.background {
		kind := "mentioned"
		if p.parent {
			kind = "parent"
		}
		if !p.inaccessible && (!p.bodyLeftOut || len(p.Comments) > 0) {
			say("\n<background-%s issue=\"%s\" is=\"%s\">\n", mark, p.Ref, kind)
			p.render(&b, mark)
			say("</background-%s>\n", mark)
		}
		if missing := p.missing(); missing != "" {
			say("\n%s\n", missing)
		}
	}

	if len(r.images) > 0 {
		say("\nThe images in the text above are files that you can look at:\n\n<images-%s>\n", mark)
		for _, i := range r.images {
			if i.file == "" {
				say("%s is missing, because it couldn't be fetched\n", i.link)
			} else {
				say("%s is %s\n", i.link, filepath.Join(folder, i.file))
			}
		}
		say("</images-%s>\n", mark)
	}
	return b.String()
}

func (p part) render(b *strings.Builder, mark string) {
	if !p.bodyLeftOut {
		// GitHub shows a title as it is written.
		title, _ := withoutInvisible(p.Title)
		body, _ := p.Body.visible()
		fmt.Fprintf(b, "# %s\n\n%s\n", title, body)
	}
	for _, comment := range p.Comments {
		by := comment.Author.Name
		body, _ := comment.visible()
		if comment.isQuestion() {
			by, body = "the runner, with a question from an earlier session", strings.TrimSpace(body)
		}
		fmt.Fprintf(b, "\n<comment-%s by=\"%s\">\n%s\n</comment-%s>\n", mark, by, body, mark)
	}
}

// missing says in a line for each reason what of an issue isn't in the copy, and what
// is in it but hard to see on the page, or nothing.
func (p part) missing() string {
	const rule = "Only text from people with write access to this repo and the runner's own questions are copied."
	var left []string
	if p.bodyLeftOut {
		left = append(left, "its title and text")
	}
	switch {
	case p.inaccessible:
		return fmt.Sprintf("Issue %s isn't here, because the runner couldn't read it.", p.Ref)
	case p.leftOut == 1:
		left = append(left, "1 comment")
	case p.leftOut > 1:
		left = append(left, fmt.Sprintf("%d comments", p.leftOut))
	}
	var lines []string
	if len(left) > 0 {
		lines = append(lines, fmt.Sprintf("Left out of issue %s: %s. %s", p.Ref, strings.Join(left, " and "), rule))
	}
	if p.tooLate > 0 {
		lines = append(lines, fmt.Sprintf("Left out of issue %s: %d comments from after the pull request opened. What counts since then is on the pull request.", p.Ref, p.tooLate))
	}
	_, found := withoutInvisible(p.Title)
	found |= kindsIn(p.texts())
	for _, line := range []string{
		found.removedFrom(fmt.Sprintf("the text of issue %s", p.Ref)),
		found.hardToSeeOn(fmt.Sprintf("on the page of issue %s", p.Ref), "marked it ready"),
	} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
