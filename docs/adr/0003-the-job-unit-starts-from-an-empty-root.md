# The job unit starts from an empty root

The job unit has an empty, root-owned folder as its root (`RootDirectory=`), and mounts into it only the system folders, the run's workspace, the repo's cache and what the runner hands in. Hiding paths one by one leaves whatever nobody thought of: on Ubuntu 26.04, `/run` alone holds about two dozen sockets that every account may use, and one of them, systemd-resolved's, looks up internet names for a session that has no network.

## Considered options

- **Hide known paths** with `InaccessiblePaths=` and `TemporaryFileSystem=`. Fewer moving parts, but a new service, a mounted disk or a home folder outside `/home` is in reach until somebody adds it.
- **An empty root with `TemporaryFileSystem=/`.** systemd 259 accepts it and ignores it, without an error.

## Consequences

- A tool has to be in `/usr` or `/opt` to exist inside. Programs installed as snaps don't.
- A kernel or systemd can ignore a setting silently, so each one is attacked, and an attack counts as stopped only on the exact refusal it expects.
