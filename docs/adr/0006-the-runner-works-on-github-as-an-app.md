# The runner works on GitHub as a GitHub App

Everything the runner does on GitHub comes from the bot of a GitHub App: branches, pull requests, comments, labels and issues. Each person creates an App of their own once, and installs it on the repos that they have jobs for. The [spec](https://github.com/dsrosen6/skills/issues/25) had the runner use the maintainer's own account with a fine-grained token. Then nobody could see who wrote a comment, the maintainer or the runner, and the runner itself could tell only by a hidden tag, which anyone can copy.

The runner now recognises its own texts by their author, so whatever comes from the maintainer's account is the maintainer's. Hidden tags stay only where they say something that the author doesn't: which issue a pull request was built for, which comments a reply answers, that a comment is a question, the last number of a decision, and which job an issue reports.

The App's private key never leaves the runner's process and one file of the maintainer's account. The runner makes tokens with it that end after an hour, for one repo and only with the permissions that the runner uses. It keeps them in memory, renews them before they end, and hands git one through a file descriptor. One for changing CI workflow files is made only for a push that does so, by the job or by merging the base branch.

## Considered options

- **The maintainer's own account, as before.** No App to create, but it has the faults above.
- **A second user account.** It looks the same on GitHub, but it takes another email address and login, a seat in an organization, and a token that lasts long.
- **One App for everybody who uses `cook`.** Nobody would have to create one, but its key can write to every repo that it is installed on. So the key would need a service that hands out tokens, and each user would have to trust that.
- **One App per repo.** A key that leaks would reach one repo only. It is one more App to create for each repo, with the same key file on the same server.

## Consequences

- Creating the App takes some minutes in the browser. `cook install` prints a link that fills in the form, and checks the key, the installation and the permissions.
- The key doesn't end by itself and works for every repo that the App is installed on. A key that leaked has to be deleted in the App's settings on GitHub.
- A new App can only be installed on the account that it belongs to. For a repo of an organization, it either belongs to the organization or is made public. The organization's owners can install it, and so can admins of the repo, because the App asks for no permission of the organization and none to administer the repo. The owners can turn that off for admins.
- A server has one App. When its repos belong to several owners, the App has to be public.
- When the runner comes to need another permission, whoever installed the App has to accept it.
- Commits are by the bot. The person that the App belongs to is their co-author, and so is Claude. An App of an organization names no person. A `Signed-off-by` line is the bot's too, so a repo that wants a person's sign-off needs that from whoever merges.
- Pull requests and comments that the runner made under the maintainer's account before this aren't recognised as its own. A fine-grained token from then is no longer used, so its file on the server and the token on GitHub should be deleted.
