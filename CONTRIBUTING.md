# Contributing

Open a pull request against `main`. The README's [Development](README.md#development) section
says how to run the tests and where things are. Report security problems privately instead, as
[SECURITY.md](SECURITY.md) describes.

## Sign off your commits

Contributions are accepted under the project's [Apache 2.0 license](LICENSE) and the
[Developer Certificate of Origin](DCO) (DCO). The DCO is a short statement that you wrote the
change, or otherwise have the right to submit it. You keep your copyright, and there's nothing
separate to sign.

Read the [DCO](DCO), then certify it for each commit by adding a sign-off with `-s`:

```bash
git commit -s
```

That ends the commit message with your name and email address from Git's settings:

```text
Signed-off-by: Your Name <you@example.com>
```

- The sign-off's address must be the commit's author or committer address. The name and address
  become part of the public history; GitHub's `noreply` address is fine.
- If you pass on someone else's work, keep them as the author, keep any sign-off of theirs, and
  add your own.
- Only a person can sign off. If you used an AI tool, you're the one certifying the result. Credit
  the tool with a `Co-authored-by` line if you like, not a sign-off.

CI checks every commit in a pull request except merge commits. Commits already on `main` aren't
checked, but every other one needs a sign-off, even if it was made before the DCO was introduced.
The check is a reminder, not a safeguard: it runs the pull request's own copy of the script, so
look closely at changes to `.github/` before merging.

### Adding a missing sign-off

For the last commit:

```bash
git commit --amend -s --no-edit
```

For every commit on your branch, where `origin` is this repository:

```bash
git rebase --signoff origin/main
```

Both rewrite commits, so push with `git push --force-with-lease` afterwards. Only sign off other
people's commits if you can certify the DCO for them.
