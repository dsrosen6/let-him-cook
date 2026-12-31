# States

What `cook` makes of each state that an issue, a pull request, a run, a shift or the job can be in. The table `states` in `e2e/states_test.go` has the same rows and checks each with the job on and with it paused.

**When you add a kind of work, a way for a run to end, a cause of a broken job, a reason to pass work over, or something that a shift does apart from its runs:** add a row here and there. `TestEveryStateHasARow` and `TestStatesAreInTheDocs` fail until you do.

## Rules

- Nothing is both waiting on a person and next or passed over.
- What the runner takes by itself, now or later, doesn't wait on a person. The exception is a pull request whose merge isn't tested yet: a person can merge it without the test, so it does, and its reason says who tests it when.
- The labels say whose turn it is, the same way on an issue and a pull request: `ready` is the runner's, `in progress` is that of a run, which `ready` stays beside, and `waiting` is a person's.
- Whatever has the label `waiting` is under "Waits on a person". The only exception is a pull request that a person has just handed over: `ready` wins, and the next start takes `waiting` off.
- A new comment starts nothing without `ready` from a person with write access. The `ready` that the runner put on for a conflict or a failed merge doesn't hand over a comment either.
- `ready` never stays without a reason that `cook status` gives. On a pull request with nothing to do, the next start takes it off and comments.
- Whatever is next or passed over has a reason, and `cook run` without a number gives the same one as `cook status`.
- Only what a start is going to take by itself is to be waited for. While the job is paused, nothing says "wait" or that a start tries again, but that `cook resume` is needed.
- The start that is named for work is the first one that no usage limit holds back, and `cook status` says so when it holds back the ones before it. A limit that resets before a start doesn't hold that one back. When the next start of every `[[schedule]]` entry is held back, no start is named.
- No command waits for more than a few seconds without saying what for.
- Why the last start ended names all that `cook status` then has as next or passed over, and every test of a merge that a later start makes. "Nothing is left to do." means that there is none of that.

## Why a start ended

`cook status` shows the reason until the next start, so it says how things were at the end of that start: work "was left". It stays true when the job is paused after that, or once the time has come. What only waits on a person, such as a pull request to merge, isn't named.

| Why the work was not taken | It was left |
|---|---|
| a usage limit, the stop time or an end from outside came first | for a later start |
| something was just merged, for a conflict, a failed merge or a test of a merge | for a start at a time or later, 30 minutes after that merge |
| a run by hand has it | to a run that was going already |
| `max_open_pull_requests` is reached | until fewer pull requests are open |
| an open issue blocks it, it is split, it is assigned, or it has a pull request | because of that |
| an outsider added `ready` or edited it | until a person adds `ready` or accepts the edit |

- When a start ends because it found nothing to take, "Nothing else is left to do." follows what it left.
- A usage limit, the stop time or an end from outside comes first in the reason, and what was left follows. An end from outside goes by the last look at GitHub, so before the first one it names nothing.
- When a run changed nothing, the start fails, and names that work and the rest.
- Any other failure says only what failed, because that holds up all work. So does a pause, which waits for `cook resume`.

## The table

The labels have their names from `[labels]` in `repo.toml`. "Both" is a comment on GitHub and a message through `cook notify`. While the job is paused, there is no next start, and the rest stays the same.

### An issue

| State | Labels on GitHub | `cook status` and `cook run` | The next start | `cook pause`, `cook pause --now`, `cook stop N` | Comment or message |
|---|---|---|---|---|---|
| ready | `ready` | next, or passed over because it comes after other work | builds it | no effect on it | none |
| ready, but not for the schedule | `ready` | passed over, with the reason: added by an outsider, edited, blocked, split, assigned | passes it over, and hands an edited one to a person | no effect on it | both, for an edited one |
| ready, with too many pull requests | `ready` | passed over, because of `max_open_pull_requests` or its own pull request | passes it over | no effect on it | none |
| ready, and the stop time came | `ready` | next, and the last start left it for a later one | builds it | no effect on it | none |
| ready, and a usage limit holds back only the next starts | `ready` | next, with the first start that no limit holds back | passes it over, and that first one builds it | no effect on it | none |
| handed over | `waiting` | waits on a person | nothing | no effect on it | both |
| cancelled | as a person left them | nothing | nothing | no effect on it | none |
| stopped | `waiting` | waits on a person | nothing | no effect on it | comment |

### A run that settled nothing

| State | Labels on GitHub | `cook status` and `cook run` | The next start | `cook pause`, `cook pause --now`, `cook stop N` | Comment or message |
|---|---|---|---|---|---|
| interrupted | as before the run | next, if it was ready | takes it again | no effect on it | none |
| failed | as before the run | next, if it was ready, and why the last start failed | takes it again | no effect on it | none, or that the job is broken |
| killed | `in progress` until a run, a start or `cook stop` corrects that | what needs you | corrects the labels | `cook stop` corrects the labels | none |
| at a usage limit of Claude | as before the run | next, held back by the limit | takes it again after the reset | no effect on it | none |
| at a usage limit of Claude, by hand | as before the run | nothing, if it wasn't ready | nothing, if it wasn't ready | no effect on it | none |
| finished work waits | as before the run | what needs you, and nothing new starts until it is pushed | pushes it | `cook stop` drops it | issue and message that the job is broken |

### A pull request of cook's

| State | Labels on GitHub | `cook status` and `cook run` | The next start | `cook pause`, `cook pause --now`, `cook stop N` | Comment or message |
|---|---|---|---|---|---|
| opened | `waiting` | waits on a person | nothing | no effect on it | message |
| closed, and its issue is open | `waiting` on the issue | the issue waits on a person | nothing | no effect on it | none |
| with a comment that nobody handed over | `waiting` | waits on a person, and adding `ready` hands it over | nothing | no effect on it | none |
| with a comment that was handed over | `ready`, and `waiting` until the next start | next | takes all new comments in one run | no effect on it | none |
| with a comment that was handed over, and it is assigned | `ready` | passed over, because it is assigned | nothing | no effect on it | none |
| with a comment, and marked ready by an outsider | `waiting` and `ready` | waits on a person, with who added `ready` | nothing | no effect on it | none |
| ready, with nothing to do | `ready`, and `waiting` after the next start | waits on a person, with what `ready` is for | takes `ready` off and comments | no effect on it | comment |
| answered | `waiting` | waits on a person | nothing | no effect on it | both |
| its merge isn't tested | `waiting`, because it can be merged without the test | waits on a person | tests the merge | no effect on it | none |
| its merge isn't tested, and an issue is ready | the same | it waits on a person, and the issue is next, after the test | tests the merge, then builds the issue | no effect on it | none |
| its merge isn't tested, and something was just merged | the same | waits on a person | tests it once those have passed | no effect on it | none |
| its merge isn't tested, something was just merged, and a comment that nobody handed over | the same | waits on a person, because of the comment | tests it once those have passed | no effect on it | none |
| with a conflict, and something was just merged | `ready` once a start saw it | passed over, for up to 30 minutes | resolves it once those have passed | no effect on it | none |
| with a conflict, and a comment that nobody handed over | `ready`, from the runner | next, and the run doesn't answer the comment | resolves the conflict only | no effect on it | none |
| its merge fails the checks | `ready` | next | repairs it | no effect on it | none |
| its merge failed the checks, and the base branch moved since | `ready` | passed over | tests the merge again | no effect on it | none |
| its merge fails the checks, and it is assigned | `waiting` after the next start | waits on a person | puts `waiting` in the place of `ready` | no effect on it | none |
| its merge failed the checks, and a push fixed that | `waiting` after the next start | waits on a person | puts `waiting` in the place of `ready` | no effect on it | none |

### The job

| State | Labels on GitHub | `cook status` and `cook run` | The next start | `cook pause`, `cook pause --now`, `cook stop N` | Comment or message |
|---|---|---|---|---|---|
| a label is gone | as they are | the next start would fail, and work waits until that is fixed | fails, and the job is broken | no effect on it | issue and message |
| a part of cook is missing | as they are | what needs you, and work waits until that is fixed | fails | no effect on it | issue and message |

### What goes on

| State | Labels on GitHub | `cook status` and `cook run` | The next start | `cook pause`, `cook pause --now`, `cook stop N` | Comment or message |
|---|---|---|---|---|---|
| a scheduled run | `in progress`, beside `ready` | going on now | waits for the end of the shift | it finishes; ends, and the next start takes it; ends, and it waits on a person | at its end |
| a scheduled run of a pull request | `in progress`, beside `ready` | going on now | waits for the end of the shift | it finishes; ends, and the next start takes it; ends, and it waits on a person | at its end |
| a run by hand | `in progress` | going on now | can go beside it | it goes on; it goes on; ends, and it waits on a person | at its end |
| a run by hand, and a start finds nothing else | `in progress` | going on now, and the start left it to that run | can go beside it | it goes on; it goes on; ends, and it waits on a person | at its end |
| a list | `in progress` on the current one | going on now, and the rest waits in the list | can go beside it | it goes on; it goes on; takes a number off, or ends it all with `--list` | at the end of each run |
| a test of a merge | `waiting` | going on now, and the pull request waits on a person | waits for the end of the shift | it finishes, and no run follows; ends; says that it is no run | none |
| a new try of what failed | as they are | going on now, and the job is broken | waits for the end of the shift | the same | a message once the job works |
| a reading of the usage | as they are | going on now | waits for the end of the shift | the same | none |
| a push of finished work | as they are | going on now, as a run | waits for the end of the shift | it finishes, and no run follows; ends as soon as the push does; ends, and it waits on a person | message |
| an update of cook | as they are | going on now, and work waits for it | waits for the update | no run follows; ends the shift; no effect on it | none |
| a rehearsal | as they are | going on now | waits for its end | it finishes; ends; no effect on it | none |
