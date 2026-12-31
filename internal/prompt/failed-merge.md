Git sees no conflict between the two, but the runner ran the checks on the merge and this one {{HOW}}:

    {{COMMAND}}

The end of its output is below. The same check passes on `{{BASE}}` alone.

<output>
{{OUTPUT}}
</output>

Finish the merge so that the checks pass and what each side meant still holds. `git log -p HEAD..MERGE_HEAD` shows what is new on `{{BASE}}`. Both sides may have done the same thing apart, such as adding a migration with the same number. Then change what this pull request adds, and not what `{{BASE}}` has. Change only what the merge needs, then commit it as a merge. A file that the runner won't publish has to end up as `{{BASE}}` has it, as a whole.

When the two sides want different things and you would have to pick one, use `question`.
