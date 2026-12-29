# Each version of cook says itself what it needs

`cook update` replaces one version with another, and only the other one knows which job units, which root rule and which settings it has. So the program that runs the update starts the other one with a hidden command, `cook updating STEP`: `about` prints as JSON what that version is and needs on this server, `test` attacks the job unit with it, and `timers` writes its timers. An undo does the same with the older version.

The new version is started only after its checksum matched the one in the plugin, and it doesn't replace anything until it passed.

Root parts change only while nothing uses them. A run starts the job unit many times, with the program that it began with, and one version's program in another version's unit is a pair that nobody tested. Whatever uses the job units shares a lock, and the update takes it alone. A second lock is a gate that keeps new runs from starting meanwhile. An update without root parts needs neither, because each run has its own copy of its programs.

## Considered options

- **The running version decides.** It would need a description of every other version in the download, in a format that both know, which is the same promise with more parts.
- **Turn the schedule off during an update.** Simpler than a gate, but start times that come meanwhile would be lost, and an update that is killed would leave the schedule off.
- **Install each version in a folder of its own and switch a link.** The timers name the program's real path, so every update would have to rewrite them before it takes effect, for each repo.

## Consequences

- The steps, their names and the fields of `about` stay for as long as an older version can update to a newer one. Fields are only added.
- A shift and a list start the new program in their own place between two runs, with the same arguments. So those two hidden commands and their files have to stay readable in both directions too.
- An older `cook` can't tell what a much newer one changed beyond that. What it can check is the test of the job unit and the approved copies.
