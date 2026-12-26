---
name: guild-sdlc
description: Follow the Guild repository software delivery workflow. Use for every Guild change that needs a branch, commit, pull request, review, merge, branch sync, or worktree cleanup. Use when the user asks to push, merge, fix, or ship code and expects pull-request discipline.
---

# Guild SDLC

Every change reaches `develop` and `master` through a pull request. Do not
commit or merge directly on `develop` or `master`.

## 1. Choose a task worktree

Read `AGENTS.md` and the relevant docs before editing.

Check concurrent work first:

```bash
git fetch origin
git worktree list
git status --short --branch
git log --oneline -5
```

Create the task branch in an isolated worktree from the intended base, usually
`origin/develop`:

```bash
git worktree add -b <task-branch> <worktree-path> origin/develop
cd <worktree-path>
```

If the task already has a worktree, use it. Edit, test, and commit there. If
the base changes, move the task branch onto the new base. Preserve other
sessions' work in the starting worktree.

## 2. Make and verify the change

Keep the change inside the relevant domain concept. Update its domain document
in the same commit when a rule or concept changes.

Use the project checks:

- Run the smallest relevant test first.
- Run the broader check suite when the change touches shared behavior.
- Check `git diff` for personal identifiers, installation details, and stale
  or historical wording in documents and comments.
- For any change that affects the user interface, deploy the branch to the dev
  installation and open the deployed origin. Record a browser video there that
  shows the cursor moving and performing the changed actions. Move the cursor
  quickly between targets, and keep the recording short. Do not use a mocked
  preview page or fixture data. Use real sign-in and real data. Remove test
  data and revoke test sessions after the recording. Attach the recording to
  the pull request so it is visible inline, not only as a bare link. If native
  upload is unavailable, embed an animated preview and link the full video.
- Keep the proof recordings current. When a UI change makes an earlier
  recording obsolete, replace or delete it. The pull request must show only
  recordings that match the current deployed UI. Remove obsolete proof
  sections from the pull request and delete obsolete proof releases or
  attachments.
- Do not commit credentials, hostnames, addresses, or deployment values of a
  particular installation.

Commit on the task branch with a clear message.

## 3. Open a pull request

Push the task branch and open a PR to `develop`:

```bash
git push -u origin <task-branch>
gh pr create --base develop --head <task-branch> --title "<title>" --body "<body>"
```

The PR body states the change, its verification, and any unsupported edge.

## 4. Wait for checks and merge

Wait for all required checks. Codex review is required only on release
promotion PRs (`release/X.Y.Z` to `master`, see `guild-release`), not on
regular PRs to `develop`. Do not merge while a required check is pending or
failing.

Merge through the PR only:

```bash
gh pr merge <number> --merge
```

Record the merge commit. Verify that the PR state is `MERGED`.

## 5. Sync local branches

After merge, update local `develop` from `origin/develop`.

Enter the worktree that checks out local `develop`. Check its branch and
working tree before a hard reset. Inspect local commits that are not on origin.
Preserve them on a named branch so another session can recover them.

```bash
cd <develop-worktree>
git status --short --branch
git fetch origin
git branch -f preserve/local-develop-<shortsha> <sha>
git reset --hard origin/develop
```

Use the same PR rule for `master`. Stable releases use the `guild-release`
skill. Development deployments use the `guild-dev-deploy` skill.

## 6. Retire the task branch

Remove the worktree only after the branch is merged and the worktree is clean.
Remove temporary files and symlinks that you created. Keep other worktrees and
untracked user files intact.
