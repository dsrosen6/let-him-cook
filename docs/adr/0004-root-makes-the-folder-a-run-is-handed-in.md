# Root makes the folder a run is handed in

The runner hands a run its program, command and socket in a folder that systemd mounts into the job unit. systemd follows a link in the path of a mount as root, so a folder under the maintainer's home would let that account mount what only root can reach. Each run's folder is therefore made by root, in `/var/lib/let-him-cook/handover`, where the maintainer's account can fill a folder but can't add, move or replace one. The Claude token's file is in a folder of root's for the same reason.

The job unit can't make that folder itself, because systemd sets up the mounts before any command of the unit runs, also one that runs as root. So both job units pull in a third template, `let-him-cook-folder@`, which makes the folder and waits until the runner has filled it. The root rule doesn't allow starting it alone.

## Considered options

- **Keep the folder in the home folder and check it for links.** The link can be put there between the check and the mount.
- **Mount the home folder with `nosymfollow`.** systemd follows links itself before it mounts.
- **Mount the folder that holds all runs' folders.** Links then lead nowhere, but each run sees the others' commands and sockets.
- **`StateDirectory=` for the folder.** When the owner doesn't match, systemd gives everything inside to the new owner, including hard links to someone else's files.

## Consequences

- An empty folder stays behind for each run's name, as its workspace does. Only root can delete either.
- The root rule must never be installed without the units it names. A caller may describe a unit of their own under any free name, with any command as root, and systemd asks the rule about a plain start of that name. `cook install` puts the units there first, and the rule also refuses systemd's message for such a unit.
- polkit is told the unit and the action, not the job mode. With `--job-mode=flush`, a start that the rule allows also cancels every other job that systemd has queued at that moment.
