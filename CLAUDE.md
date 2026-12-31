## Agent skills

### Issue tracker

Issues live in this repo's GitHub Issues, `dsrosen6/let-him-cook`, through the `gh` CLI. The spec is dsrosen6/skills#25. See `docs/agents/issue-tracker.md`.

### Triage labels

The five default labels: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

### States

`docs/states.md` lists what `cook` makes of each state. A new kind of work or a new state needs a row there and in `e2e/states_test.go`. Check such a change against labels, pause, stop, status, rehearse, update and uninstall too.

## Making a change

- **Simplest version that works.** Prefer it over a more general one.
- **Where code goes:** packages in `internal/`, tests that run `cook` as a person would in `e2e/`. `main.go` is the only Go file at the root, and has to stay there.
- **Hard limits of the runner:** it never merges, and it never opens an interactive session.
- **One pull request for each issue,** from the latest `origin/main`. Nothing reaches `main` another way. Its title is a conventional commit, because the squash merge makes it the commit on `main`.
- **The maintainer alone** merges, applies job files (`cook apply`) and runs `make release`. Leave these three to them.
- **The text of a pull request** starts with the choices that the maintainer has to make, if there are any, each with a recommendation. The rest says what was tested and what wasn't.
- **Two open pull requests that pass can still break `main` together.** Before saying that they can be merged together, merge both locally and run `make vet` on the result.
- **A bug in `cook` that its reviewer and CI both missed** gets a test that fails without the fix.
- **Read the output of `cook status` for lines that contradict each other.** Bugs often show there first.
- **This repo is public.** Name no private repo or client in issues, docs, commits or pull requests.
