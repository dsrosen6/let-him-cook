# jot

Keeps short notes in one JSON file, `notes.json` in the current folder or the file in `JOT_FILE`.

```sh
jot add buy milk
jot list
jot export --since 2026-12-01 --output notes.csv
```

`jot export` prints CSV, or writes the file that you name. It replaces a file only with `--force`.

The rules for commands are in [docs/commands.md](docs/commands.md).
