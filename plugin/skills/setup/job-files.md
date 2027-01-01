# The job files

Three files under `.claude/let-him-cook/`. The values here are the defaults or examples: put in what was settled. Every setting stays, also with an empty value, such as `locked = []`. Write comments for whoever reads the file in a year: why a value is what it is, with the times that were measured.

`repo.toml`:

```toml
# What let-him-cook (https://github.com/dsrosen6/let-him-cook) has to know about
# this repo. A change counts once it is on main and `cook apply` has accepted it.
format = 1
tracker = "github"
base = "main"

# checks run after each change, and full_checks once, after the review: the race
# detector takes about 12 minutes.
checks = ["go vet ./...", "go test ./..."]
full_checks = ["go test -race ./..."]

# For the modules in go.mod.
hosts = ["proxy.golang.org", "storage.googleapis.com"]

# Go isn't on the usual PATH.
env = { PATH = "/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" }

# Left as it is on 2026-12-27: CLAUDE.md asks for a screenshot after each change to a
# page. Builds can't make one, so nobody has seen a page before the pull request.

[labels]
ready = "ready-for-agent"
in_progress = "in-progress"
waiting = "needs-maintainer"
```

`jobs/build-issues/job.toml`:

```toml
kind = "issue"
lift = []
# Scripts that workflows run, and what Claude Code starts in the maintainer's own sessions.
locked = ["scripts/release.sh", ".claude/settings.json", ".claude/settings.local.json", ".claude/hooks"]
max_open_pull_requests = 5
build = { model = "opus", effort = "medium" }
review = { model = "opus", effort = "high" }
fix_rounds = 1
session_limit = { time = "2h", usd = 25 }
# For checks and for full_checks, each as a whole.
checks_limit = "30m"
keep_logs_days = 30

[[schedule]]
start = "*:0/15"
stop = "none"
max_5h = 60
max_week = 75
```

`checks_limit` is 30 minutes, or twice what the slower of the two sets took if that is more.

`jobs/build-issues/instructions.md` holds only what differs for a build from what the repo's docs say, one point each, with what to do in its place. Leave out what a build is told anyway: that it can't push, use `gh`, close issues, or change workflow files, the job files and what is in `locked`. When a hook or a workflow tests the titles of pull requests, add the rule and the command with which a build can test its `title`. With nothing to say, the file is empty. An example:

```markdown
This repo's docs also cover work done by hand. In this run, these points differ:

- **Skip `./install.sh` and the look at the running app.** Neither is in reach. Cover what changed with a test, and say under `how_to_try` what to look at.
```

## Schedules

Each `[[schedule]]` has start times in systemd's format, one stop time and two usage limits. A start time sets off a **shift**: one issue after another, until nothing is left, a limit is reached or the stop time passes.

- **Repeat the start times,** every 15 minutes unless the person wants something else. A shift with nothing to do ends at once and costs nothing, and an issue that is marked ready later waits for the next start. So "at night" is a start every 15 minutes from 22:00 to 05:45, not one start at 22:00.
- **End the start times before the stop time.** The stop time counts from each start: it is the first time after that start that the clock shows it. A start at 22:00 with `stop = "22:00"` goes on until 22:00 the next day. For 8:00 to 22:00, the last start is 21:45: `*-*-* 08..21:00/15`.
- **Over midnight,** list the hours: `*-*-* 22,23,00..05:00/15` with `stop = "06:00"`. Days, as in `Mon..Fri`, are those of the start, so the hours after midnight need an entry of their own when only some nights count.
- **Other limits at other hours** take one entry each. A start puts its own stop time and limits in force, also during a shift of another entry, so keep the hours apart.
- **Never on a schedule** is `schedule = []`. Runs are then started by hand.
