# Your first contribution to Keploy

This file used to be the Hacktoberfest 2023 guide (`HACKTOBERFEST2023`
issues, a 2023 banner). This page is no longer seasonal. Keep the
filename so old links still land here, and use the page as the short
checklist for a first pull request.

The longer notes are in
[`.github/CONTRIBUTING.md`](.github/CONTRIBUTING.md). The
[code of conduct](CODE_OF_CONDUCT.md) applies to every contribution.

## Pick something small

- [Good first issues](https://github.com/keploy/keploy/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22)
  on `keploy/keploy`.
- A bug you can reproduce, a missing test, or a docs fix in this
  repository or in [`keploy/docs`](https://github.com/keploy/docs).
- Read open pull requests for that area before you start. Do not open a
  second pull request for work someone else already has up.

Open a GitHub issue first for anything larger than a typo or a small fix.

## Checks every pull request has to pass

A pull request needs all of these. Missing one is why otherwise-fine
changes sit red.

### 1. Developer Certificate of Origin

Every commit needs a `Signed-off-by` trailer with your real name and a
reachable email (the same identity `git config` uses for the author):

```bash
git commit -s -m "docs: describe the first-contribution checklist"
```

`-s` / `--signoff` adds the trailer. The text you are agreeing to is the
[Developer Certificate of Origin](https://developercertificate.org/).
The DCO check reads the trailer; it does not accept a signature added
only in the pull-request description.

### 2. Contributor License Agreement

The CLA is
[`.github/CLA.md`](.github/CLA.md). The
[CLA Assistant workflow](.github/workflows/cla.yml) comments on the pull
request. Sign by commenting this sentence, including the period:

```text
I have read the CLA Document and I hereby sign the CLA.
```

The email on your commits must be linked to the GitHub account that
posted the signing comment. If you fix the email or the comment,
comment `recheck` so the check runs again.

### 3. Lint

CI runs golangci-lint (pinned at v2.14.0 — earlier builds cannot read
this Go version's export data; use the same version) and fails on any
issue on a line your change adds or edits. Check the same lines the
same way CI does, from your branch against upstream `main` (your fork's
`origin/main` may be stale; add upstream once with
`git remote add upstream https://github.com/keploy/keploy.git` and
`git fetch upstream`):

```bash
golangci-lint run --new-from-merge-base=upstream/main
```

### 4. Tests, including end-to-end when the change crosses a boundary

For the package you touched:

```bash
go test ./path/to/package
```

Build the CLI the way CI's non-race build does:

```bash
go build -tags=viper_bind_struct -o keploy .
```

Unit tests cover pure logic. Behaviour that crosses record, replay, the
proxy, or a sample app is covered by an end-to-end sample and its script
under `.github/workflows/test_workflow_scripts/`. The decision tree for
that is the `keploy-e2e-test` skill at
[`.claude/skills/keploy-e2e-test/SKILL.md`](.claude/skills/keploy-e2e-test/SKILL.md):
run an existing sample unchanged when it already covers the behaviour,
extend it when it almost does, and add a new sample only as a last
resort. A docs-only or comment-only change does not need a new
pipeline; say that in the pull-request template.

## One convention to follow: Conventional Commits

This is a repo convention, not a CI gate: no check turns a pull request
red over it, but the local commitizen hook (`.pre-commit-config.yaml`)
expects it. This repo uses
[Conventional Commits](https://www.conventionalcommits.org/)
(`.cz.toml`, type `cz_conventional_commits`). The subject is
`type(scope): what changed`, for example `fix(replay): ...` or
`docs: ...`. Types in use include `feat`, `fix`, `docs`, `test`,
`refactor`, and `chore`. Put a blank line after the subject and a short
paragraph on why the change exists, then the `Signed-off-by` trailer.

Fill in [`.github/PULL_REQUEST_TEMPLATE.md`](.github/PULL_REQUEST_TEMPLATE.md)
when you open the pull request. Say what changed, why, and how you tested
it.

## Where to ask

Questions go to [https://keploy.io/slack](https://keploy.io/slack). That
redirect is the current invite. Do not copy an old `join.slack.com`
token out of an older revision of this file.

## A short history

Keploy started as an open-source project in December 2021. Hacktoberfest
2022 brought a large wave of contributions, and this file was written for
Hacktoberfest 2023. Seasonal labels from those years are not how to find
work now. Use the good-first-issue link above.
