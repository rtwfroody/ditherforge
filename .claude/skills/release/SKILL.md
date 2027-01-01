---
name: release
description: Bump the ditherforge version (major, minor or patch, asked each time), commit it and push main to GitHub, which builds and publishes the GUI and CLI downloads. Only the user starts this, by typing /release.
argument-hint: "[major|minor|patch]"
disable-model-invocation: true
---

# Release ditherforge

Every push to `main` runs the "Build and Release" workflow
(`.github/workflows/release.yml`). It builds and tests on Linux, Windows and
macOS, then replaces the public `latest-gui` and `latest-cli` downloads, named
after `VersionSemver` in `internal/pipeline/version.go`. That constant is the
only place the version is set.

Typing `/release` is the user's approval for one plain `git push origin main`
in this run, and nothing more. Never force-push, and never push another branch
or a tag.

## 1. Check the starting point

```
git branch --show-current
git status --porcelain --untracked-files=no
git fetch origin main
git rev-list --left-right --count origin/main...main
git log --oneline origin/main..main
git show origin/main:internal/pipeline/version.go | grep 'VersionSemver ='
grep 'VersionSemver =' internal/pipeline/version.go
```

Stop and tell the user, without changing anything, if:

- the current branch is not `main`;
- a tracked file has uncommitted changes (untracked files are fine);
- `origin/main` has commits that local `main` lacks.

## 2. Ask for the version

If the user typed `major`, `minor` or `patch` after `/release`, use that and
don't ask.

Otherwise first list the commits that will be published, then ask with
AskUserQuestion which version to release. Work out the real numbers from the
current version and put them in the options, for example from 0.9.14:

- `Patch: 0.9.15`
- `Minor: 0.10.0`
- `Major: 1.0.0`

Say in the question that the answer publishes: how many commits go to GitHub,
and that the public downloads are replaced.

If local `version.go` is already ahead of the one on `origin/main` (an earlier
release stopped before its push), offer the version already there as the first
option. If it is chosen, skip the bump and its commit.

## 3. Bump and test

Edit only the number in `VersionSemver`. Then:

```
go build ./... && go test -timeout 15m ./...
```

Run it in the background, as it takes minutes. `TestCancellationLatency` can
fail when the computer is busy: rerun it alone before believing it.

If a test fails:

- It is listed as a known failure in `notes/TODO.md`: carry on, and mention it
  in the report. GitHub runs the same tests and will not publish if it fails
  there.
- Anything else: undo the bump (`git checkout -- internal/pipeline/version.go`),
  show the failure and stop.

## 4. Commit and push

```
git add internal/pipeline/version.go
git commit -F <msg>     # subject "Bump version to X.Y.Z"
git push origin main
```

The commit body is a sentence or two on what is new for users since the last
bump, followed by the usual attribution lines. If the push is rejected, stop
and report it: the commit stays local, and the next `/release` picks it up.

## 5. Watch the build

```
gh run list --workflow release.yml --commit "$(git rev-parse HEAD)" --json databaseId,status,url
gh run watch <databaseId> --exit-status
```

The run can take a few seconds to appear. Watch it in the background.

- It succeeds: check with `gh release view latest-gui` and
  `gh release view latest-cli` that the titles and file names carry the new
  version.
- It fails: show the failing job with `gh run view <databaseId> --log-failed`,
  and check with `gh release list` which downloads are public now. If a build
  or test job failed, the old ones are still up. Don't push a fix or rerun the
  job without asking.

## 6. Report

The version released, how many commits went out, the link to the run, whether
the downloads are up, and any known failure that was passed over.
