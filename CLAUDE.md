## Agent skills

### Issue tracker

Issues live in this repo's GitHub Issues, `dsrosen6/let-him-cook`, through the `gh` CLI. The spec is dsrosen6/skills#25. See `docs/agents/issue-tracker.md`.

### Triage labels

The five default labels: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.

### States

`docs/states.md` lists what `cook` makes of each state. A new kind of work or a new state needs a row there and in `states_test.go`.
