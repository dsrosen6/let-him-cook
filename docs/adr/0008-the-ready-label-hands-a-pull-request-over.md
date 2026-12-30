# The ready label hands a pull request over

A label says whose turn it is on a pull request, the same way as on an issue: `ready` is the runner's turn, `in_progress` that of a run, and `waiting` a person's. A person who has finished commenting adds `ready`, and the next start takes all new comments in one run. A comment alone starts nothing. Decided on 2026-12-29.

This departs from the [spec](https://github.com/dsrosen6/skills/issues/25), which had a comment be enough to continue a pull request, without a label or a keyword (story 41), and `waiting` always be on the pull request. A start could then take the first of several comments while the maintainer was still writing the next. The label also said that a person had the turn when the next start was about to take it.

Conflicts and merges that fail the checks stay automatic. The runner then puts `ready` on by itself, so the label still says who has the turn. GitHub names who added a label, so the runner tells its own `ready` from a person's, and its own hands over no comment.

`ready` stays on beside `in_progress`, as on an issue, and comes off when a run has settled what was handed over. So a run that is interrupted, killed or at a usage limit leaves the pull request handed over, and the server keeps no record of whose turn it is.

## Considered options

- **A comment is enough, as before.** Nobody has to remember a label, but it has the faults above.
- **A keyword in the comment.** It shows neither in the list of pull requests nor whose turn it is, and issues have the label already.
- **A label of its own for the runner's conflicts.** It would tell the two kinds of `ready` apart at a glance. It is one more label to create in every repo, and the event on GitHub says the same.
- **`ready` comes off when a run starts.** Only one of the labels would be on at a time. A killed run would then need a record on the server to put it back, and an issue works the other way.
- **`ready` with nothing to do stays on,** with a reason in `cook status`. It would look as if the runner had the turn, and nothing would ever end that.

## Consequences

- Whoever comments and forgets the label gets no answer. `cook status` lists the pull request under "Waits on a person" and says that `ready` hands it over. That also covers comments from before this version.
- The runner takes `ready` off a pull request with nothing to do, and says so in a comment.
- GitHub notes nothing when a label is added that is there. So while the runner's own `ready` is on, a person hands comments over by taking it off and adding it again.
- Each start corrects both labels on every open pull request that the runner opened, so one that a person takes off comes back. Assigning the pull request is the way to keep the runner away.
- After a run gave up, `ready` alone has the same comments, conflict or merge tried again.
