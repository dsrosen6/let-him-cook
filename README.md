# let-him-cook

A Claude Code plugin that builds ready issues on a schedule, on your own Linux server, and opens a reviewed pull request for each. You merge.

It needs Linux with systemd 257 or newer, such as Ubuntu 26.04, Claude Code installed the native way, and a repo on github.com that you can write to. Install the plugin on the server, from a shell:

```sh
claude plugin marketplace add dsrosen6/skills
claude plugin install let-him-cook@dsrosen6
```

Then start Claude Code in a clone of the repo and type:

```
/let-him-cook:setup
```

It reads the repo, asks what a person has to decide, installs the program `cook`, and goes with you to a first pull request. Nothing changes before you say yes to the whole plan, and only you turn the schedule on. [Setting up](#setting-up) has the steps, [Updating](#updating) and [Removing it](#removing-it) what comes later.

## How it works

`cook install` is the first command on a server. It creates the job account and the job unit, which is the restricted place where sessions and checks run, and then attacks the unit from inside to show that the rest of the server is out of reach. It also installs one polkit rule, which lets your account start and stop job units without a password. It needs polkit and systemd 257 or newer, shows every root command first, and can be run again.

Along with a start, the rule can't keep your account from cancelling whatever else systemd has queued at that moment (`systemctl --job-mode=flush`), because polkit isn't told. [ADR 0004](docs/adr/0004-root-makes-the-folder-a-run-is-handed-in.md) has the details.

The job unit also mounts the server's `/usr`, `/etc`, `/opt`, `/bin`, `/sbin`, `/lib` and `/lib64`, read-only, because installed tools need them. On most servers the last four are links into `/usr`. So a session can read every file there that all accounts on the server can read, such as the `.env` of an app in `/opt`, and what it reads could end up in a public pull request. Keep secrets there readable only by the accounts that need them.

`cook install` lists the files there that all accounts can read and whose names suggest a secret, such as `.env`, `*.key` or `secrets.yml`, each with the command that closes it off. It changes none of them, and goes on whatever it finds. It looks only at names, never into a file, so a file with another name can still hold a secret, and a listed one may hold none. Run it again after you install something there. It also names folders that your account can't look into although a session can open files in them.

Its only way to the internet is a proxy in `cook`, which lets HTTPS through to the hosts that were granted by exact name, and to `api.anthropic.com` for sessions. It refuses any name that leads to the server or its local network. One thing it can't see is which site a session asks for inside an encrypted connection. Some companies serve many sites from the same machines, so a granted host can open more than its name says: through `proxy.golang.org`, a session can also get pages of `www.google.com`. [ADR 0005](docs/adr/0005-the-proxy-checks-the-name-in-the-tls-greeting.md) has the details.

`cook install` then asks for two secrets, which can only be typed in a terminal. The key and the token are never shown. Each is checked before it is saved, in a file that only your account can read. Run it in a clone of the repo.

| Secret, one per server | How to get it | How it is checked | Who gets it |
|---|---|---|---|
| The Client ID and private key of a GitHub App | A link that `cook install` prints opens GitHub's page for a new App with everything filled in | GitHub has to accept the key. Then the App has to be installed on the repo with the permissions below. | Only the runner |
| The Claude token | `claude setup-token` | Claude Code asks the smallest model for one word | Each session, from systemd. The checks that the runner starts don't get it. |

`cook app` and `cook token claude` replace one later. The Claude token lasts a year, and Claude Code doesn't say when one ends, so `cook` counts from the day that you enter it and shows that date. From 14 days before it, `cook status` says so, and there is [a message](#hearing-that-something-needs-you). A session can read the Claude token and could send it to any host that you grant.

Everything that the runner does on GitHub comes from the App's bot, such as `let-him-cook-you[bot]`: branches, pull requests, comments, labels and issues. You create the App once and install it on each repo that has a job. It needs no webhook, and these permissions for the repo:

| Permission | What for |
|---|---|
| Contents, read and write | Fetching, pushing branches and deleting them |
| Issues, read and write | Reading issues, comments, labels, "blocked by", and the issue about a broken job |
| Pull requests, read and write | Opening pull requests, reading what is said on them, and changing their text |
| Metadata, read | GitHub adds it to every App |
| Workflows, read and write | Once a job has `lift = ["ci-workflows"]`. Without that, it can still be needed when such a file changes on the base branch, as below. |

- **The key** lets whoever has it work as the bot on every repo that the App is installed on, and it doesn't end by itself. So the runner only makes tokens with it. Each is good for one repo and for the permissions above, ends after an hour, and is never saved. A run that takes longer gets new ones. Workflows is in a token only for a push that changes such a file, or that GitHub refused without it. Whatever remote or login you use for git, the runner fetches and pushes over HTTPS with its own.
- **Another repo on the same server:** install the App on it too, on GitHub, and run `cook install` in a clone of it. That checks the installation and asks for nothing again.
- **A repo of an organization:** its owners can install the App, and so can admins of the repo, unless the owners turned that off. Anyone else can ask for it on the App's installation page. An App that belongs to you has to be public for that ("Advanced" in its settings), which only means that others can install it too. An App that belongs to the organization can stay private, but then works only on the organization's repos. To create one there, put `/organizations/NAME` before `/settings` in the printed link.
- **One App per server:** `cook app` replaces it for every repo there. So when the repos belong to several owners, the App has to be public.
- **A permission that is added later** counts once whoever installed the App accepts it on GitHub.

[ADR 0006](docs/adr/0006-the-runner-works-on-github-as-an-app.md) has the reasons.

`cook apply`, run in a clone, reads the job files in the last commit under `.claude/let-him-cook/`, shows what changed since the approved copy, and updates that copy after a printed code is typed back. It also writes the job's start times as timers of your own systemd, which doesn't turn them on: `cook resume` does. When the last commit has no job any more, it [removes the job](#removing-it) from the server.

Inside, the program can also give a run a workspace: a copy of the repo at one commit, in the job unit. The session's commits come back to the runner's own clone as a git bundle, and changes that were never committed come as a separate commit that is never published. The runner never runs git in a workspace, because the git settings and hooks there belong to the session.

`cook run 12`, run in a clone, builds issue 12 and opens a pull request for it. It takes a copy of the issue and the newest commit of the base branch from GitHub, has a session build it in a workspace of its own, pushes the work as a new branch, and opens a pull request that starts with `Closes #12`. Your clone isn't used, the settings are those of the approved copy, and the issue needs no `ready` and may be assigned to anyone. The session and all else that touches its workspace run in the job unit.

The run goes on in the background, and the terminal only follows it: Ctrl-C or closing the terminal doesn't end the run. It is an ordinary process of your account, so a reboot does end it, and so does whatever ends all processes of the terminal's service. The issue is then as it was, and `cook status 12` says how to start the run again.

| Command, in a clone | What it does |
|---|---|
| `cook status` | Explains the whole job, as [below](#what-the-job-is-doing) |
| `cook status 12` | Shows the runs of issue or pull request 12: the step that one is at, or how it ended and what to do. For a number that waits in a list, as below, it shows the list and what comes before the number. It asks GitHub nothing. |
| `cook logs 12` | Prints their full logs: what the run said, what its sessions were asked, each message of theirs as a line of JSON, and what the checks printed |
| `cook stop 12` | Ends the run, keeps its work, and hands the issue or pull request to a person. Also drops finished work that waits to be pushed, and takes a number that waits off its list. |
| `cook stop --list 12` | Ends the whole list that 12 is in: its current run, as `cook stop` does, and nothing more of it starts. |

`cook run 12` refuses an issue that is closed, is being built, or has an open pull request that would close it or that the runner opened for it. It asks before it builds one that is blocked by an open issue or split into sub-issues.

`cook run 64 71 62` works through a list, one run after another, in the order given and never two at once. Each run is like one of `cook run 64`, and the numbers of pull requests that the runner opened work too.

- **Before the first run,** it asks all its questions and names every number that is refused, such as that of a closed issue, one that is given twice, or one that waits in another list. Nothing starts until the list is right.
- **In the background:** the whole list goes on after Ctrl-C or when the terminal is closed. A reboot ends it, and nothing starts it again by itself.
- **At its turn,** each number is looked at again. One that can't be built any more, or that raises a question which nobody was asked, is skipped, and the list says why. So does `cook status` with that number. When GitHub can't be reached, also after two more tries, the list ends.
- **When a run fails** or hands its issue to a person, the next one starts. The list ends when no other run could work either: the job is broken, as below, Claude can't be reached or is at a real usage limit, or finished work can't be pushed.
- **At the end,** one line for each number says how it ended, with the link of its pull request. `cook run` fails when a number didn't get what it was for.

A run that is started on its own, or by the schedule, can still go beside a list.

`cook run` without a number shows what would be picked next, with the reason if that is a pull request: new comments, a conflict with the base branch, or the check that fails once it is merged. It also gives one reason and the smallest fix for everything else that is waiting. It starts nothing and changes nothing on GitHub. The schedule makes the same choice. Pull requests with new comments that were handed over with `ready` come first, then those with a conflict or with checks that fail once they are merged, and then ready issues, each lowest number first. A conflict or such a merge waits until nothing has been merged into the base branch for 30 minutes. `cook run` runs no checks for this, and says which pull requests still have to be tested. An issue or a pull request counts as ready when the account that last added `ready` is a person with write access. These issues are passed over:

- one that a run has already, or that has an open pull request which would close it or which the runner opened for it
- one that is blocked by an open issue, split into sub-issues, or assigned to anyone
- one whose title or text was edited after `ready` was added, by anyone but a person with write access. `cook run` only says so. A scheduled start takes `ready` off, adds `waiting` and comments with who edited it and when. Adding `ready` again accepts the new text.
- every issue, but no pull request, while as many pull requests that the runner opened are open as `max_open_pull_requests` says

Each `[[schedule]]` entry in `job.toml` is a timer in `~/.config/systemd/user`. `cook resume` turns them on and `cook pause` turns them off, and `cook apply` leaves them as they are: off for a new job, and on with the new times for one whose schedule is on. They start the `cook` that `cook apply` was run with, so keep it in the same place, or run `cook apply` again. When lingering is off for your account, nothing would start while you aren't logged in, and `cook apply` and `cook resume` print the command that turns it on.

| Command, in a clone | What it does |
|---|---|
| `cook rehearse` | Shows that a start time could start work, and what it would pick, without starting any |
| `cook pause` | Starts no more scheduled runs, also after a reboot. The scheduled run that is going finishes. |
| `cook pause --now` | Ends that run too. Its issue or pull request stays as it was, without a comment, and a new run takes it once the schedule is on again. |
| `cook resume` | Turns scheduled runs on and shows the next start. As long as no run in the repo has opened a pull request that was reviewed, it says so and asks first. Missed starts aren't made up for. |

Neither kind of pause touches a run that was started by hand. `cook pause` names those that are going and the lists, and `cook stop 12` ends one. `cook run 12` works while the job is paused.

A shift can also be busy without a run: it tests a pull request merged with the base branch, runs the checks of a broken job again, reads the usage, pushes finished work, or waits for `cook update`. `cook pause` then says which and doesn't wait for it. It ends by itself, and no run starts after it. `cook pause --now` ends it at once and leaves nothing behind. The next start after `cook resume` tests that merge again.

`cook rehearse` has systemd start the job the way a timer does, and the terminal follows it. It works while the job is paused, and while a shift is going it says so and starts nothing. It checks:

- Claude Code, the Claude token, and the GitHub App with its permissions
- the repo with its labels and base branch, a push that is only a dry run of a new branch, and write access to issues, by saving a label unchanged
- the job unit, with the same attacks as `cook install`
- a stand-in session, which spends no usage, and one very short real session that reads the usage. Being over a usage limit is no failure, but a reading that can't be made is.
- `checks` on the base branch. A pass on the same commit from before counts, and `full_checks` aren't run.

What fails is shown with its cause and its fix, and the checks that don't depend on it still go on. Write access to pull requests shows only in a trial run, such as `cook run 12`, because there is no way to test it without opening one. So does a rule of the repo that refuses a push.

A rehearsal works on no issue or pull request and leaves nothing on GitHub. Ctrl-C or closing the terminal ends it, unlike a run, and it cleans up first. A start time that comes meanwhile waits until it has ended. The server keeps the result of the last one, and `cook status` shows it.


A start time sets off a shift, which takes one run after another:

- It ends when nothing is left, when the entry's `max_5h` or `max_week` is reached, or when its `stop` has passed, which is the first such time after the start. No new run starts then, but the current one finishes.
- `stop` doesn't turn the schedule off: the next start time sets off a new shift. So the last start time decides when the schedule really stops, and it has to come before `stop`. One at or after `stop` goes on until `stop` of the next day.
- There is never more than one shift of a job. An entry that starts during one puts its own `stop`, `max_5h` and `max_week` in force from the next run on. Of two in the same minute, the later one in the file wins. A run started by hand can go beside a shift.
- With nothing to do, it ends without a Claude session. A start that was missed, such as while the server was off, isn't made up for.
- Once the text of an issue is copied, a scheduled run checks again that it can be picked. So an edit by an outsider in the last moment is noticed too. The same goes for a pull request and its comments.
- When a run ends and its work is still the next, such as when GitHub can't be told how it ended, the shift ends. It also ends as soon as the job is broken, as below. The next start tries again. A pull request that was handed over again during its run is new work, so the shift goes on with that. A conflict or a test of a merge that still has to wait doesn't keep a shift going, and a later start looks again.
- `cook status` shows why the last start ended, with the work that it left and what that waits for. It says "Nothing is left to do." only if there was none, beside what waits on a person.

`max_5h` and `max_week` say at which percentage of the 5-hour window and of the week no new scheduled run starts, so that enough is left for your own work. The figures are for the whole Claude account, whatever else uses it.

- **Where they come from:** Claude Code reports them during every session, and the server keeps the last ones for all repos in `~/.local/state/let-him-cook/usage.json`. Before a shift's first run, and only when some work could start, which a conflict that still has to wait can't, one very short session with the model of `build` makes a reading. It runs in the job unit, outside the repo.
- **A model with a weekly limit of its own:** `max_week` counts for that too, for the models of `build` and `review`, once Claude Code has reported one. Most models have none.
- **At a limit:** nothing starts until the window resets, and no new reading is made before that, unless a start has a higher limit than the last reading. The job isn't broken then, so no issue says so. The journal does, with the time of the reset.
- **Without a reading** no scheduled run starts. Claude Code doesn't document these figures, so a new version may leave them out.
- **What isn't held back:** finished work that waits to be pushed, and runs that you start. Runs of the schedule that answer comments or resolve a conflict are held back like builds. `cook run 12` first shows the last figures with their age, and starts no session for them.

A run that reaches a real usage limit ends, the shift ends too, and the issue or pull request stays as it was. That isn't a try. That goes for a build, for a reply to comments and for a conflict. When the next run of the same issue or pull request ends that way too, it is handed to a person. When a session ends without a word, a reading shows whether that was at a limit. If none can be made, the run and the shift end, and that isn't a try either.

What the shifts and the crash reporter did is in `journalctl --user -u 'let-him-cook-*'`. `cook status` shows how the last start ended, and `cook status 12` shows the runs.

A job is broken when it can't work until a person fixes something other than an issue or pull request. One issue on GitHub then says so, with the label `waiting`:

| Cause | When the issue opens |
|---|---|
| `checks` or `full_checks` fail on the base branch, the job unit fails its test or doesn't start, the Claude token is refused, the GitHub App can't be used or lacks a permission, a label or the base branch is gone, a new Claude Code fails the stand-in session, or GitHub refuses the push of finished work | At once |
| The runner crashes, is killed or runs out of time | The second time without a start in between that worked |
| Anything else, such as the network, a fault of the Claude API or a reading of the usage that can't be made | When no start has worked for a full day |

- The issue says what kind of thing happened and the smallest fix, and names the job, a label or the base branch. Output, paths, hosts and accounts stay on the server, in the journal.
- Each start time tries again what failed. Until that works, no session starts and no issue changes its labels. The runner then comments on its issue, closes it, and goes on with the shift. If a person closes it while the job is still broken, the next start opens it again.
- No issue opens while the job is paused, when the approved copy can't be read, or when GitHub Issues is off. A GitHub App that can't write issues can't report itself either: its key is refused, it isn't installed on the repo or is suspended, or it lacks that permission. All of these are in the journal and `cook status`, and all but a paused job are in [a message](#hearing-that-something-needs-you), if you chose to get them.
- A run by hand reports nothing, because `cook run` says it in the terminal.

Work that passed its checks and reviews isn't built twice. The server keeps it until all of it is on GitHub, also through a reboot or a lost network. When GitHub refuses the push, such as because of a rule of the repo, or can't be reached:

- Each start tries only that again, before anything else. No new session begins until it works, also not for another issue or by hand. `cook run 12` tries it at once.
- `cook stop 12` drops the work. The issue goes to a person, and a branch that is on GitHub without a pull request is deleted. `cook unfinished` still lists the work.
- Before a later push, the runner looks again at what it looks at before every push: the hard limits as they are approved now, and the Claude token. It also drops the work if the issue was closed or, for a scheduled run, lost `ready`. If the issue's text changed, the pull request says so.
- A later push to a pull request is dropped if somebody closed or assigned it. If somebody pushed to it, a new run starts from there.
- The runner first looks at what GitHub has already. So a connection that ends halfway makes no second branch, pull request or comment.

When the runner can't say itself what happened, systemd starts a crash reporter, which is one more unit of the job. On a server that had a schedule before there was one, run `cook apply` once more to get it.

Each start time cleans up first, also when nothing is left to build. That uses no Claude session:

| What | When it is deleted |
|---|---|
| What a run left that was killed, such as by a reboot: its job units, workspaces and programs, and old lock files of git in the runner's own clone | At once, also when a run is started by hand. What its session made is kept as unfinished work. |
| The branch of a pull request that the runner opened | Once the pull request is merged or closed. The branch stays when it doesn't end where the pull request did, such as after a later push, and for as long as another open pull request comes from it or goes into it. |
| The logs of a run | `keep_logs_days` after the run ended, but not while its pull request is open |
| Unfinished work | 30 days after the run ended, whatever `keep_logs_days` says, but not while the pull request that it continued is open or it still waits to be pushed |

An issue that is still open once its pull request is closed gets the label `waiting`, unless it is marked `ready` again or has another open pull request. All of this happens once for each pull request, so a branch that you restore or a label that you take off stays that way. Only branches that a record on this server names are deleted, and no record ever is. Without a schedule that is on, nothing is cleaned up.

A lock on the server keeps two runs off the same issue. The label `in_progress` only shows that, and `waiting` comes off for as long as the issue is built. When a run is killed or can't reach GitHub at its end, the next start, run or `cook stop` of the repo puts the labels right. It never touches an `in_progress` label that no run put on.

The logs and one short record of each run are kept for each repo in `~/.local/state/let-him-cook/repos/`, where only your account can read them. Fields are only ever added to a record, and a reader ignores what it doesn't know, so an older `cook` can read those of a newer one. A log holds at most 256 MiB of what sessions and checks print.

Before every session, `cook` attacks both job units from inside, as `cook install` does. If anything is in reach that must not be, no session starts, and the message says what was reached and how to fix it. A run also keeps the `cook` and the Claude Code that it started with, as hard links where possible, so updating or deleting either doesn't affect it. In the unit, those two come first on `PATH`, before the usual system folders or the `PATH` in the repo's `env`.

The repo's `checks` decide whether that goes on. They run on the base branch before any session starts, and a check that fails there twice ends the run, because then the job is broken. A pass is remembered for that commit. After the build they run on what the session committed. A check that fails there is tried once more, for which the whole list runs again. If it then passes, the run goes on, and the pull request names the check below the line. If it fails again, the session gets two tries to repair it, and each repair is checked the same way. A check that ran out of time goes to the session at once. `full_checks` run once after the review, with two tries of their own, after which `checks` run again too. If the work never passes, no pull request opens, and `cook run` names the check and shows the end of what it printed. When that isn't all, it also names the `cook logs` command and what to look for there, which is different each time that a check runs. Each command runs with `sh -c` in a fresh copy of the repo, so the list has to install what it needs, and `checks_limit` covers the whole list, anew each time that it runs. Which checks run comes from the approved copy, so a session can't change that.

The job unit has one cache that lasts from one round of checks to the next, and from one run to the next. Go's build cache, Go's modules and npm's packages are in it for every repo, so a round downloads only the modules and packages that no earlier one did.

- **A session can change what is in it**, and later checks and sessions then use that, also those of other runs. This is accepted. Go compares a module with `go.sum` when it downloads it, and not each time that it uses it, so a changed module can go unnoticed. The checks that GitHub runs on a pull request don't use this cache.
- **A Go tool that is started with `go run tool@version`** is kept there too, and the same holds for it. No `go.sum` covers it, so Go also needs `sum.golang.org` in `hosts`.
- **Another place:** `GOMODCACHE` or `npm_config_cache` in the repo's `env` comes before what the unit sets.
- **Modules and packages stay** until `cook uninstall` deletes the cache.

Once `checks` pass, a new session reviews the change, with the model and effort of `review`. It gets the same copy of the issue and the builder's answer, but not the builder's conversation, and works in a copy that is thrown away. It answers with the form in `internal/prompt/reviewer.schema.json`, where each finding is `must fix` or `minor`. While a must-fix finding is open and `fix_rounds` has one left, the findings go back to the builder's session, which marks each as fixed, rejected or left. Then `checks` and another new reviewer follow. A fix that changes nothing ends this. One that never passes `checks`, or ends with a question, a blocker or rewritten commits, is dropped. The last version that passed goes on, and the issue hears nothing of it. A repair for `full_checks` also gets a new reviewer, but no fix round after it. Findings that stay open are listed in the pull request. So are the decisions and skipped steps that a reviewer added, until a later reviewer says that they are settled or that the builder now names them itself. When two reviewers in a row leave no answer that can be read, the run goes on, and the pull request says that this wasn't reviewed.

When a run ends without a pull request for a reason that lies in the issue or the work, the issue says why in a comment that also names the next step:

| What happened | Labels | Next step in the comment |
|---|---|---|
| A check never passes, a session fails twice, or the work breaks a hard limit | `ready` comes off, `waiting` goes on | Add `ready` to have it built again |
| Two runs in a row reach a usage limit of Claude | `ready` comes off, `waiting` goes on | Add `ready` to have it built again |
| The run was ended with `cook stop` | `ready` comes off, `waiting` goes on | Add `ready` to have it built again |
| The session has a question | `ready` comes off, `waiting` goes on | Answer in a new comment, then add `ready` |
| The session names another open issue of the repo that has to be done first | `ready` stays | Finish that issue. The runner has filled it in under "blocked by". |

A blocker that is closed or doesn't exist isn't accepted, and the issue goes to a person instead. After anything else, such as a lost network, a first usage limit, a sign-in that ended, `cook pause --now`, a broken job or a shutdown, the issue stays as it is. That isn't a try, so a later start builds it like any other. The comments hold no output, and the runner takes the home folder and the workspace's path out of them. What a session writes in its question can still name something else on the server.

Closing the issue cancels a run. `cook` looks before each review, so a cancelled run spends nothing on one, and again before it publishes or comments. For a scheduled run, taking `ready` off does the same. A cancelled run changes nothing on the issue.

`cook unfinished`, run in a clone, lists the work of runs that never reached a pull request, with commands that bring it into the clone as branches. A first try that failed, a fix that was dropped and changes that were never committed have branches of their own.

The labels say whose turn it is on a pull request that the runner opened, as on an issue:

| Label | Whose turn it is |
|---|---|
| `ready` | The runner's. Add it once you have finished commenting. The next start takes all new comments in one run. |
| `in_progress` | A run has it. `ready` stays beside it, so that a run which is interrupted or killed loses nothing. |
| `waiting` | Yours. The runner puts it on at the end of a run, also after a reply without a commit, a question or giving up. |

A comment alone starts nothing. `cook status` then lists the pull request under "Waits on a person" and says that it has new comments. You don't have to take `waiting` off: `ready` wins, and the next start does it. `cook run 105` with the pull request's number answers the comments at once, without the label. A new session gets the issue, the pull request's title and text, the new comments and the change so far. The comments before that and the runner's replies are there as background.

| The comment | What happens |
|---|---|
| Asks a question | A reply, and no commit |
| Clearly asks for a change | The change is made, checked and reviewed like a first build, with its fix rounds, and pushed on top |
| Answers a numbered decision | The decision leaves the pull request's text. The code changes only when the answer asks for that. The others keep their numbers, and no number is used twice. |
| Could mean either | A reply that asks |

- **What counts:** a comment or submitted review by a person with write access, when everyone who edited it is one too. The runner knows its own comments by the bot's account, and those of other bots don't count. A bare approval says nothing, so nothing answers it.
- **When `ready` counts:** under the same rule as on an issue, so when a person with write access added it last. Taking it off during a scheduled run that answers comments cancels that run. A run takes `ready` off at its end, unless a person added it again meanwhile, such as for another comment.
- **`ready` with nothing to do:** without a new comment, a conflict or checks that fail on the merge, the next start takes it off and says so in a comment.
- **What is new:** one reply answers all comments, and its hidden tag names them. A comment that no such tag names is new, so the server has nothing to remember. Editing a comment that was answered doesn't make it new.
- **What is left out:** a pull request's title and text once somebody without write access or a bot edited them, and the issue's if that happened after the build began. Comments on the issue don't count once the pull request is open. The session is told of each.
- **Keeping the runner away:** assign the pull request to anyone. `cook run 105` still works then, and asks first. Assigning or closing it while a run has it cancels the run, and nothing is pushed.
- **Pushing to the branch yourself:** your commits stay. If they arrive during a run, it drops its work and starts again from yours, twice at most.
- **Your own changes to the text:** a change to the code has the text written again, and only the open decisions and findings stay word for word. So put a note that has to stay in a comment, and link another issue in the sidebar, under "Development".
- **When it can't go on:** nothing is pushed, the unfinished work is kept, and a comment says why. Adding `ready` has the same tried again, with or without a new comment, and so does `cook run 105`. What isn't a try, such as a first usage limit, leaves no comment and leaves `ready` on, and a later start takes it again.

Only pull requests that the runner opened are continued: they are by its bot, have its hidden tag with the issue's number, and have their branch in the repo itself. The checks run on the base branch first here too, so a broken base branch also holds back replies.

A conflict with the base branch also continues a pull request, without a comment and without anyone adding `ready`. So does a merge that git makes without a conflict and that fails `checks`, such as when two pull requests each add migration 12. Otherwise, a branch that is only behind is left alone.

- **When:** once the newest commit of the base branch is 30 minutes old, so that a round of merges is over. `cook run 105` doesn't wait, and neither does a run for comments that were handed over. When there is both, one run takes care of the comment and the conflict, or of the comment and a merge that is known to fail.
- **The test of a merge:** once the base branch has moved, a start merges it into each open pull request on the server and runs `checks` on the result. That uses no Claude session, and on GitHub it changes only the labels `ready` and `waiting`, as below. Comments that were handed over and conflicts go first, and new issues come after it. Each merge is tested once, until either branch moves again. A check that fails is tried once more. When `checks` fail on the base branch too, the job is broken, and no pull request is continued. `cook run 105` tests the merge itself if no start did. When a run or the shift is stopped during the test, the next start tests it again. `cook status` names the pull request that a shift is testing. A pull request that is assigned to anyone isn't tested, and neither is any without `checks`.
- **The labels:** the runner puts `ready` in the place of `waiting` as soon as a start finds a conflict that it is going to resolve, or `checks` that fail on the merge, because it has the turn there. The run puts `waiting` back at its end, also when it gives up or has a question. A run that isn't a try leaves `ready` on, because a later start takes the same work again. When no run is needed any more, such as after a push or because the next test passes, or when somebody is assigned, the next start puts `waiting` back. Each start corrects both labels of every open pull request that the runner opened, also when a person took one off or GitHub didn't take a change. Removing the job puts `waiting` back too.
- **Comments that nobody handed over** stay unanswered in such a run, because the runner added `ready` itself. The session sees them only as background and is told to do nothing that they ask for. To hand them over while the runner's `ready` is on, take it off and add it again.
- **How:** the runner starts `git merge` in the workspace, and a session finishes it and commits it as a merge. When the two sides want different things, it asks. The checks and a new reviewer follow, who looks at how the conflict was resolved. For a merge that failed `checks`, the session gets the check and the end of its output. The merge goes on top of the branch. Nothing is rebased or force-pushed.
- **After that:** a short comment says that the conflict is resolved or that the checks pass, and its hidden tag names the conflict or the merge. When the run can't go on, a comment says why, as above. The schedule then leaves that conflict or merge alone, also when more is merged or pushed. Adding `ready`, `cook run 105`, or merging the base branch yourself changes that.
- **Changes to `.github/workflows`, to the job's own files and to locked files** that come from the base branch don't count as the job's, as long as each file ends up as the base branch has it, or as git merges it by itself. Any other change there is refused, as below.
- **The permission Workflows:** GitHub can refuse a push from an App without it, also when the change to a workflow file is only merged. The runner then tries once more with the permission, if the App has it. If not, a comment on the pull request says so, and you merge the base branch yourself or give the App the permission.

Only pull requests that go into the repo's base branch are looked at in this way.

A pull request starts with what a person has to decide, and leaves out what is empty:

| Part | What is in it |
|---|---|
| First line | `Closes #12`, or `Part of #12` when the builder or the last reviewer says that something is missing |
| Needs your decision | That the work wasn't reviewed, what is missing, and the numbered decisions. "Yes" to one keeps what was built. |
| Choices made | Small choices of the builder's. One that a reviewer calls a decision moves up. |
| Unresolved review findings | Those that must be fixed first |
| How to try it | From a checkout of the branch |
| Below the line | The models, the number of reviews, the checks that passed, a note when the issue's title, text or comments changed since the run started, and steps that the repo's docs ask for and the job skipped |

It gets the label `waiting`, which makes way for `ready` while the runner has the turn, as above, and `ready` and `in_progress` come off the issue. The commits are made again before they are pushed: they are by the bot, with the App's owner and Claude as co-authors, and hold nothing of the job account. An App of an organization has no person to name. The addresses are the ones that GitHub gives accounts for commits (`@users.noreply.github.com`). A `Signed-off-by` line gets the bot's name too, so if your repo asks for a person's sign-off, that has to come from whoever merges.

Mentions, closing words and HTML in a session's text do nothing on GitHub, also in the title and in commit messages. The runner takes the home folder and the workspace's path out of these texts. It can't recognize other output or names from the server there, so the prompts ask sessions to leave them out. Texts that are too long for GitHub are cut.

Before anything goes to GitHub, the runner looks for the Claude token in it: in every commit with its message, and in every text. It also refuses a change to the job's own files, and one to `.github/workflows` unless the approved copy has `lift = ["ci-workflows"]`. This counts for every commit, so a change that a later commit undoes is refused too.

**When a workflow file changes on the base branch during a run,** GitHub can refuse the finished work, although it changes no such file itself. The runner then pushes it with the App's permission Workflows. Without that permission the work waits, no new session starts, and the issue about the broken job says what to do: give the App write access to Workflows and accept it for the repo. The next start pushes the work, without a session. The permission lifts no limit, because the runner looks for the job's own changes before every push.

A person can lock more files and folders for a job, with an optional line in its `job.toml`:

```toml
locked = ["scripts/release.sh", ".claude/settings.json", ".claude/settings.local.json", ".claude/hooks"]
```

- **What to lock:** the scripts that workflows run, above all those that get a secret, and Claude Code's settings and hooks, which can start commands in your own sessions.
- **A path** starts at the top of the repo, and a folder stands for all that is in it. It may name something that isn't there yet. Patterns such as `*.sh` aren't accepted. Upper and lower case don't count, so `.claude/hooks` locks `.claude/Hooks` too. Of a link, only the link itself is locked, and not what it leads to.
- **A change to one** is refused in the same way, and the builder's prompt names them. A lift doesn't open what is locked, such as one of the workflow files.
- **What comes from the base branch** when a conflict is resolved doesn't count, as for workflow files.

If anything is found, nothing is published, the work stays on the server, and the issue or pull request gets a fixed comment that says why. This finds the token only as it is written, not a disguised copy, and it doesn't see what a session sends straight to an allowed host.

The session is Claude Code with the model and effort of `build`. It gets the builder's text from `internal/prompt/builder.md`, which ends with the job's `instructions.md`, and has to answer with the form in `internal/prompt/builder.schema.json`. Inside the job unit it may use every tool without asking, because the unit is what holds it back. `cook` goes by the answer and the commits, not by the exit code. A session that crashes other than at a usage limit, leaves no readable answer, says that it built something without a commit, or reaches the time or the cost in `session_limit` fails, and a run gets one more try after its first failure. That one starts from the base branch again, and what the first try made is kept on the server. Only a session that was repairing a failed check or fixing findings goes on where it was.

When the version of Claude Code on the server isn't the one that last worked, `cook run` first makes a stand-in session: the real Claude Code in the job unit, against an imitation of the Claude API that `cook` carries, and signed in with a made-up token. It spends no usage. A scheduled start does so before its reading of the usage. If it fails, no real session starts, and the issue stays as it is. Only when the job is broken by a refused Claude token does Claude Code run outside the unit: each start asks the smallest model for one word, as `cook token claude` does.

The copy of the issue holds only text that somebody with write access stands behind. The issue's own title and text are always in it, because a person chose it to be built. Around it come the comments, the parent issue and the issues it mentions, as far as everyone who wrote or edited them is a person with write access to the repo and not a bot. Text that GitHub doesn't show to whoever reads the page is removed from all of it: HTML comments, link definitions and footnotes that nothing uses, table cells beyond the last column, the content of tags such as `<video>`, tags and attributes that GitHub drops, the words after the language of a code block, and invisible characters. Titles that show only under the pointer, tiny images and formulas in the background's color stay, because they are on the page. The session is told which kinds were left out or removed and which are hard to see, without the text itself. When an earlier pull request for the issue was closed without being merged, the copy also holds the comments on it, by the same rule: those on the pull request, reviews, and their comments on lines. It gets images as files, and the tags around the copied text have names that no text can know in advance.

## Setting up

`/let-him-cook:setup`, typed in Claude Code in a clone of the repo, finds out what a job needs to know and what would get in its way. It reads the repo, GitHub and the server first, and asks only what it can't look up. Then it writes the job files, installs `cook`, and goes with you through your own terminal, a rehearsal and a first pull request to turning the schedule on. The job files of [todomux](https://github.com/dsrosen6/todomux/tree/main/.claude/let-him-cook) are a working example.

1. **It stops when the job can't work there,** and says why: no Linux with systemd 257 or newer, Claude Code not installed the native way, or a repo that isn't on github.com, is archived, or that you can't write to.
2. **It shows the facts in one list,** each with its source, for you to correct in one reply.
3. **It raises each clash by itself,** with a recommended choice: change the rule, work around it in the job's instructions or settings, or leave it.
4. **It asks two questions:** when to work, in plain words, and how you want to hear that something needs you.
5. **It shows the whole job:** every setting in plain words, what the job can never do, what no limit covers, and each file, label and commit exactly as it will be. One yes writes them, in the way that the repo works: a push to the base branch or a pull request. A no changes nothing.
6. **It suggests changes to GitHub settings one by one,** such as a rule for the base branch. Each needs a yes of its own.
7. **It downloads `cook`** to `~/.local/bin/cook`, in the version of the plugin, and checks it against the checksum in the plugin.
8. **You type one line in your own terminal:** `cook install`, `cook apply` and `cook notify`, one after another. So no password, key or token goes through the conversation. When something stops that line, such as an App that an owner still has to install, the same line goes on from there. Setup then shows when the Claude token ends and asks whether the test message arrived.
9. **It runs `cook rehearse`,** and explains what fails with the exact fix.
10. **It helps you choose a small first issue,** or drafts one, and starts `cook run` on it after a yes. That trial run has passed once a reviewed pull request is open.
11. **You turn the schedule on** with `cook resume`. Setup never does.

You can stop anywhere. Typed again, `/let-him-cook:setup` looks at what is done and goes on with the rest, or [shows what differs](#running-setup-again) once the job has worked. As long as the schedule is off and no run has opened a reviewed pull request, `cook status` says that the trial run is still to come.

**Another program called `cook`** always stays as it is. When one is at `~/.local/bin/cook`, setup stops and asks you to move it. When another one comes first on your `PATH`, setup says so, with the line that changes the order, and goes on with the whole path. A `cook` of this project that is on the server already is used where it is, also when it is another version, which `cook update` can change.

`plugin/skills/setup/read-job.py` reads the files before that yes, because there is no `cook` on the server yet. It refuses what `cook apply` would refuse, names settings that the files leave at their default, and shows in which hours of the next week new work can start.

Setup runs the checks once, in a fresh clone in a temporary folder. `plugin/skills/setup/try-checks.py` does that much as the job unit would: with the usual `PATH`, an empty home folder, the umask 0077 and without Docker. It also lists the internet hosts that the checks ask for. A command that takes over an hour is ended and named. It needs `python3`, and it isn't the job unit: `cook rehearse` shows whether the checks pass there.

### Running setup again

On a repo whose job works, `/let-him-cook:setup` leaves alone what is right:

1. **It starts with what is wrong or was reported:** what `cook status` says needs you, and steps that recent pull requests went without. When one command fixes it, setup names that command and stops there.
2. **It compares the job files with the repo as it is now,** without running the checks: new checks in the docs or CI, steps and tools that a build can't use, points in `instructions.md` that no longer hold, files to lock, and settings that an update added, with their defaults. The schedule, models and limits are your choice, so it doesn't question them.
3. **It raises each difference by itself.** One that you leave gets a dated comment in `repo.toml`, and comes up again only when the rule behind it has changed.
4. **It shows the diff, and one yes writes it.** You run `cook apply` yourself, and then setup runs `cook rehearse`.

When nothing differs, it says that nothing had to change.

## What the job is doing

`cook status`, run in a clone, says what the job is doing, when it starts next, and why it isn't doing more. It starts no session and changes nothing about the job or on GitHub.

- **State:** whether the job is working, rehearsing, idle, paused or broken, why the last start ended, how the last rehearsal ended, and the next start
- **What is going on now:** each run with its step, each list, a rehearsal, and what a shift does that is no run, such as the test of pull request 105 merged with the base branch
- **What needs you:** each problem with the smallest fix, as a command when there is one. Examples are a broken job, job files in the last commit that differ from the approved copy, finished work that waits to be pushed, a list that ended before every number had its turn, a Claude token that ends within 14 days, a message that couldn't be sent, and a removal that stopped partway.
- **Steps that the job skips:** those that the repo's docs ask for and the newest finished work went without
- **Usage:** the last figures with their age, and which start times they hold back
- **From GitHub:** what waits on a person, what is next and for which reason, and why other work isn't picked. What the runner takes by itself, now or later, doesn't count as waiting on a person, even if it has the label `waiting`. A pull request whose merge still has to be tested does, because you can also merge it without the test. `cook status` then says that the next start tests it. With `ready`, such as because `checks` failed on an earlier merge, it is only passed over. A pull request with comments that nobody handed over waits on a person, and so does one with `ready` and nothing to do. For each, `cook status` says what to do. One that is assigned, or that a run gave up on, waits on a person too. While the job is paused, it says that `cook resume` is needed in the place of when a start takes something.

When GitHub can't be reached or the approved copy is damaged, it shows the rest and says what it couldn't read. It exits with 0 whenever it could show the job, also when that is broken.

## Hearing that something needs you

`cook notify` asks how you want to hear it, saves that on the server for every repo there, and sends a test message. Without a choice, nothing is sent.

| Command | How messages reach you |
|---|---|
| `cook notify none` | Not at all. `cook status` shows what needs you. |
| `cook notify github` | Through GitHub's own emails. `cook` sends nothing, and says how to set them up. |
| `cook notify ntfy` | As a push message through [ntfy.sh](https://ntfy.sh), with a random topic that it prints for the app. Whoever knows the topic can read the messages, and so can the operator of ntfy.sh. |
| `cook notify command '…'` | Through a command of your own, which gets the message as text on its input |

There is one message when:

- a pull request opens, or a follow-up finishes
- an issue or pull request gets a question or is given up on, or an issue is handed back because an outsider edited it
- the job breaks, and when it works again. There is none while it is paused, and none about a rehearsal.
- the Claude token ends within 14 days. The key of the GitHub App doesn't end, and the runner renews what it makes with it.
- work has been ready for three days, and usage limits or stop times have kept all of it from starting. The next such message comes only after some work has started.

A message has the repo, the number, the title and a link. The title of an issue is left out when somebody without write access may have written it.

GitHub's emails need "All Activity" in each repo's "Watch" menu, so they come for everything else there too. They can't tell you about the end of the Claude token or about work that is held back, and not that the job is broken while the App or GitHub Issues doesn't work.

This command posts to a webhook of Slack, with `jq` and `curl` installed:

```sh
cook notify command 'jq -Rs "{text: .}" | curl -fsS --json @- https://hooks.slack.com/services/…'
```

Your command runs with `sh`, as your account, for two minutes at most. It gets `PATH` as it is when you choose, and a few variables such as `HOME`. `cook` never hands it the Claude token, or the App's key or tokens. Like every program that you run, it could still read the files that your account can.

A message that can't be sent stops nothing. `cook status` shows it for a week. When it certainly reached nobody, such as without a network, the next start or run sends it again. When it may have arrived, such as when your command failed, it isn't sent again. So no event is sent twice, also after a reboot.

## Updating

| Command | What it does |
|---|---|
| `cook update`, anywhere | Updates the plugin, shows what is new and which settings were added, and asks. Then it puts the plugin's version of `cook` in place. |
| `cook update --undo`, anywhere | Goes back to the version from before the last update. Only one is kept, and an undo uses it up. The plugin stays as it is. |

Updating the plugin alone, as Claude Code can do by itself, changes nothing in scheduled work. `cook status` then says that a version is waiting.

1. **The download has to match the checksum in the plugin.** The two come from different places: the release's page and the `release` branch.
2. **The new version is tried before it takes over.** It has to read every approved copy and pass the test of the job unit. If it can't, nothing changes. `--undo` does the same with the older version, and names the setting in the way when an approved copy has one that the older version doesn't know. What a newer version wrote down about runs, an older one still reads.
3. **A run that is going keeps its version.** The shift or the list that it belongs to goes on with the new one from its next run. A schedule stays on or off.
4. **Some versions change a part that needs root,** which is a job unit or the root rule. Then each root command is shown before the question. After a yes, no new run starts, and the update lists what is going and waits for it: runs, rehearsals, and what a shift does that is no run, such as the test of a merge. Meanwhile `cook run` and `cook rehearse` start nothing. Ctrl-C calls the update off while it waits. If the new parts don't pass the test, the old ones are put back.

It replaces the file that the timers start, so your account has to be able to write in its folder, such as `~/.local/bin`. A `cook` that you built yourself with the version of a release is offered the released one.

If an update was killed halfway, run it again.

## Removing it

| Command | What it removes |
|---|---|
| `cook apply`, in a clone, once a commit has deleted the job's folder | The job: its timers, approved copy, logs, records and the runner's own clone. The jobs of other repos and what they share stay. |
| `cook uninstall`, anywhere | Everything: each job, the units, the root rule, the job account, the App's key, the Claude token, the choice of `cook notify`, the cache and the program. It needs no plugin and no complete installation, so it also clears one that stopped halfway, and it can be run again after an error. |

Both ask before they change anything:

1. If a run, a list, a shift or a rehearsal is going, they ask whether to wait for its end (`w`) or to end it now (`e`). `w` waits for the whole list. `e` ends the current run, which keeps its work and leaves its issue as it was, and nothing more of the list starts. Both turn the schedule off first, and it stays off until `cook resume` if you then stop. Any other answer changes nothing.
2. They list unfinished work, finished work that waits to be pushed, and what runs left out of their pull requests, such as changes that were never committed. They offer to save it as the branches that `cook unfinished` names. That needs no network, and changes no branch that is there. `cook uninstall` asks for the path of a clone when it isn't run in one of that repo. Answers to comments that wait to be sent have no commits, so no branch can hold them.
3. They say what goes and what stays, and name the work that would be lost. `cook uninstall` also shows each command that needs root. Then `cook apply` wants a code typed back, and `cook uninstall` a yes.

Pull requests, branches, labels and the job files in the repo stay. So does lingering, because other things may rely on it, and what the server's log says about `cook`. Only where the runner put `ready` on a pull request itself does `waiting` take its place. A `ready` that a person added stays. After a job was removed, the server also keeps empty folders with the names of its runs, which only root can delete, and the cache that all jobs share. `cook uninstall` deletes both.

Deleting a key or token on the server doesn't revoke it. `cook uninstall` ends with links to the pages where you delete the App or its key, uninstall it from your repos, and revoke the Claude token.

A job that gets another name, or that is removed while the repo has others, loses only its timers. The records, logs and unfinished work belong to the repo and stay.

## Working on it

| Command | What it does |
|---|---|
| `make build` | Builds `cook`, which is one file |
| `make test` | The everyday tests. They need no root, no GitHub App and no Claude usage. |
| `make systemd-test` | Installs the real job unit and real timers in an LXD container, attacks the unit and has stand-in sessions in it, then deletes the container. It copies your Claude Code there without a login, and never touches your own systemd. |
| `make prompt-test` | A trial of the prompts with real sessions, which spend Claude usage. It asks before it starts. |
| `make scratch-test` | The tests in `e2e/on_github_test.go` on the real GitHub, in a private scratch repo that they empty |
| `make release` | Runs `make scratch-test` on the newest commit of `main`, and pushes its version tag only if it passes |
| `make vet` | `go vet` and `shellcheck` |

| Folder | What is in it |
|---|---|
| `main.go` | The command `cook`. It has to stay at the root, because the plugin knows `cook` by that path, which Go writes into the program. |
| `internal/` | Every package of `cook`, with its own tests. `internal/cmd` has the commands, and `internal/run` what a run does. |
| `e2e/` | The tests that run `cook` as a person would, and their stand-ins |
| `plugin/` | The Claude Code plugin, which is all that the `release` branch gets |

The systemd tests need the internet. Docker's firewall rules can keep LXD containers on the same machine offline. These two commands let them through until a reboot:

```sh
sudo iptables -I DOCKER-USER -i lxdbr0 -j ACCEPT
sudo iptables -I DOCKER-USER -o lxdbr0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
```

CI runs the everyday tests, the systemd tests and `make vet` on every push. The everyday tests run twice, with the umasks 0022 and 0077, because the job unit has 0077. For each, four machines share those in `e2e`, which take the longest: `scripts/test-part.sh 1/4` runs what the first of them does. The systemd tests run on GitHub's own Ubuntu 26.04 machine. It also runs them once a week with the newest Claude Code, because an update of it can break something when nothing was pushed.

Run `make prompt-test` when the wording of a prompt in `internal/prompt/` or the default model setting changes, and only then. It needs a server on which `cook install` has run, and Go outside your home folder, because the job unit can't see in there. A builder builds an issue of a made-up repo, and a reviewer then reads another change to it, with planted faults. The builder fixes what it finds, and a second reviewer reads the fix. It keeps each session's message, answer and change in a new folder under `~/.local/state/let-him-cook/prompt-tests/`, where `report.md` lists the planted faults and what the reviewers found. It doesn't say whether that is good enough: a person or an agent reads it and decides. CI never runs it. The made-up repo and its default models are in `internal/prompttest/`.

Most tests are in `e2e` and run `cook` as a person would, with stand-ins for what is outside it: a fake `claude` (`claude_test.go`), a fake GitHub with a local git repo and an App of its own (`github_test.go`, `app_github_test.go`), a fake ntfy (`notify_test.go`), a plain process for the job unit, an imitation of your own systemd that never starts anything by itself (`shift_test.go`), and a clock that the test sets. The fake GitHub fails any test in which it receives a merge, an approval, a force-push, a push to the base branch, a request for a token that is good for more than the runner needs, or a request that it doesn't know.

The stand-ins are the test program itself. Under the race detector they are a second build of it without that, because each start then takes a quarter of the time, and a run starts dozens. `cook` and the tests keep the race detector. When a test has ended, nothing that it started may still run (`e2e/leftover_test.go`). Whatever stays fails the test, unless the test killed a runner, whose job unit goes on as it would with systemd.

A setting in the job unit comes with an attack in `internal/jobunit/attacks.go` that fails without it, and a line in `TestSystemdRunInAWeakenedUnit` that shows so.

The tests of `cook update` publish stand-in releases on the fake GitHub: the test program with a version, other job units or a setting that it doesn't know written after its end (`e2e/release_program_test.go`). One version of `cook` has another one take the steps of an update, as [ADR 0007](docs/adr/0007-each-version-says-what-it-needs.md) says, so those steps have to stay. A new optional setting is read with `has` in `internal/job/job.go`, so that `cook update` can name it.

`plugin/skills/setup/get-cook.py` repeats how `cook update` checks a download, because it runs before there is a `cook`. Its test gives it stand-in releases and a `cook` built like a released one.

Setup's `read-job.py` repeats the rules of `internal/job/job.go`. A new setting needs a line there, an optional one also in `OPTIONAL` with its default, and one in `plugin/skills/setup/job-files.md` and in `internal/job/testdata/saved`, and the tests in `e2e/setup_test.go` compare them.

What `cook` makes of each state of an issue, a pull request, a run or the job is in [docs/states.md](docs/states.md). A new kind of work or a new state needs a row there and in `e2e/states_test.go`, or a test fails.

The vocabulary is in [GLOSSARY.md](GLOSSARY.md) and the decisions are in [docs/adr](docs/adr).

### Releasing

The plugin is the folder `plugin`, and the version in its manifest is also the version of `cook`. To release, raise that version on `main` and run `make release` on the newest commit of `main`:

1. It says whether the prompts or the default models of the prompt test changed since the last release, whether the weekly runs with the newest Claude Code are on, and how GitHub's checks of the commit ended. If those failed, it stops. When the prompts changed, it asks whether somebody read a prompt test of them, so that `make prompt-test` can come first.
2. It runs `make scratch-test`. A test that fails or is skipped, or a file that changes meanwhile, ends it without a tag.
3. It pushes the tag `v` plus the version. GitHub Actions then runs every other test, publishes the downloads if all pass, and moves the `release` branch, which holds the plugin with their checksums.

It names what it doesn't test on your server, before and after. Those are the everyday tests, the systemd tests, the downloads and the comparison with earlier releases, which all run on GitHub once the tag is there.

From the second release on, the workflow also runs `scripts/earlier-releases.sh`. It has this version read the job files in `internal/job/testdata/saved` and `.claude/let-him-cook` as each earlier release had them, and runs the tests named `TestSystemdUpdateFromARelease…`, which find the downloads of the release before in the folder `$COOK_RELEASE_BEFORE`. If one of them doesn't run and pass, nothing is published. To run them in the container, set that variable for `scripts/systemd-tests.sh`. Before the second release it says that there is nothing to compare with.

`scripts/release.sh build` and then `scripts/release.sh dry-run` show the result without publishing.

#### The scratch repo

The tests in `e2e/on_github_test.go` run on the fake GitHub with the everyday tests, and on the real one with `make scratch-test`. They expect the same from both, so one that fails only there shows where the fake one is wrong. Two causes are GitHub's own: its lists can be some seconds behind, and it sometimes answers 500. Then run `make scratch-test` again. All other tests need what only a fake can do, such as another person, a fault or another time.

They close every issue and pull request in the scratch repo, delete its branches and overwrite `main`, before and after each test. They refuse a repo that is public or doesn't have the topic `let-him-cook-scratch`. To make one:

1. Create a private repo with a README, so that it has the branch `main`, and add the topic `let-him-cook-scratch`.
2. Install the GitHub App that `cook` has on this server on it.
3. Open an issue with the title `Attached image`, and drop a PNG or another image into its text. GitHub's API can't attach one, so this issue stays.
4. Create a fine-grained token for only this repo, with read and write access to Contents, Issues, Pull requests and Workflows. The tests use it as the person who opens issues and comments.
5. Put both into `~/.config/let-him-cook/scratch.json`, and run `chmod 600` on it:

```json
{"repo": "you/scratch", "token": "github_pat_…"}
```

Nothing of this belongs in the settings of this repo on GitHub.
