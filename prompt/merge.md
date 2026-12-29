These files have conflicts:

{{FILES}}

Finish the merge so that what each side meant still holds. `git log --merge -p` shows the commits behind the conflicts. Look beyond the marked lines too: code that merged cleanly can still be wrong now, such as a call to something the other side renamed. Change only what the merge needs, then commit it as a merge. A file that the runner won't publish has to end up as `{{BASE}}` has it, as a whole.

When the two sides want different things and you would have to pick one, use `question`.
