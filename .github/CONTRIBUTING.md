# Contributing to Keploy

Thank you for your interest in Keploy and for taking the time to contribute to this project. 🙌 Keploy is a project by developers for developers and there are a lot of ways you can contribute.

If you don't know where to start contributing, ask on [Slack](https://keploy.io/slack).

The short checklist (CLA, DCO, Conventional Commits, and when to add an
end-to-end test) is [HACKTOBERFEST_GUIDE.md](../HACKTOBERFEST_GUIDE.md).
The filename is historical; the page is the first-contribution guide.

## Code of conduct

Contributors are expected to adhere to the [Code of Conduct](../CODE_OF_CONDUCT.md).

## Prerequisites for the contributors

Contributors should have knowledge of git, go, and markdown for most projects since the project work heavily depends on them.
We encourage Contributors to set up Keploy for local development and play around with the code and tests to get more comfortable with the project.

Sections

- <a name="contributing"> General Contribution Flow</a>
  - <a name="#commit-signing">Developer Certificate of Origin</a>
- <a name="contributing-keploy">Keploy Contribution Flow</a>
  - <a name="keploy-server">Keploy Server</a>
  - <a name="keploy-docs">Keploy Documentation</a>

# <a name="contributing">General Contribution Flow</a>

## <a name="commit-signing">Signing-off on Commits (Developer Certificate of Origin)</a>

To contribute to this project, you must agree to the Developer Certificate of
Origin (DCO) for each commit you make. The DCO is a simple statement that you,
as a contributor, have the legal right to make the contribution.

See the [DCO](https://developercertificate.org) file for the full text of what you must agree to
and how it works [here](https://github.com/probot/dco#how-it-works).
To signify that you agree to the DCO for contributions, you simply add a line to each of your
git commit messages:

```
Signed-off-by: Jane Smith <jane.smith@example.com>
```

In most cases, you can add this signoff to your commit automatically with the
`-s` or `--signoff` flag to `git commit`. You must use your real name and a reachable email
address (sorry, no pseudonyms or anonymous contributions). An example of signing off on a commit:

```
$ git commit -s -m "my commit message w/signoff"
```

To ensure all your commits are signed, you may choose to add this alias to your global `.gitconfig`:

_~/.gitconfig_

```
[alias]
  amend = commit -s --amend
  cm = commit -s -m
  commit = commit -s
```

# How to contribute

We encourage contributions from the community.

A pull request is mergeable only when all of the following are true:

1. **DCO.** Every commit is created with `git commit -s`, so the message
   ends with `Signed-off-by: Your Name <you@example.com>` using the name
   and email from `git config`. See the section above.
2. **CLA.** You comment on the pull request with
   `I have read the CLA Document and I hereby sign the CLA.` (the period
   is part of the sentence). The document is [CLA.md](CLA.md). The check
   is [`.github/workflows/cla.yml`](workflows/cla.yml). Comment `recheck`
   after you fix a failed signature.
3. **Lint.** CI runs golangci-lint and fails on any issue on a line your
   change adds or edits. CI pins golangci-lint **v2.14.0** — earlier
   builds cannot read this Go version's export data (see
   [`.github/workflows/golangci-lint.yml`](workflows/golangci-lint.yml)),
   so use the same version locally. Run the same check CI runs, from
   your branch against the upstream base (your fork's `origin/main` may
   be stale — fetch upstream first):
   `git fetch upstream` (add it once with
   `git remote add upstream https://github.com/keploy/keploy.git`), then
   `golangci-lint run --new-from-merge-base=upstream/main`.
4. **Tests.** `go test` the packages you changed. When the change crosses
   record, replay, the proxy, or a sample app, follow the `keploy-e2e-test`
   skill (`.claude/skills/keploy-e2e-test/SKILL.md`): run an existing
   end-to-end sample unchanged when it already covers the behaviour,
   extend it when it almost does, and add a new sample only as a last
   resort. Docs-only changes do not need one; say so in the
   pull-request template.

By convention (no CI check enforces it; the local commitizen hook in
`.pre-commit-config.yaml` expects it), commits use Conventional Commits:
the subject is `type(scope): summary` (`feat`, `fix`, `docs`, `test`,
`refactor`, `chore`, …), then a blank line and a short body saying why.
`.cz.toml` pins `cz_conventional_commits`.

**Create a [GitHub issue](https://github.com/keploy/keploy/issues) for any changes beyond typos and small fixes.**

We review GitHub issues and PRs on a regular schedule.

To ensure that each change is relevant and properly peer reviewed, please adhere to best practices for open-source contributions.
This means that if you are outside the Keploy organization, you must fork the repository and create PRs from branches on your own fork.
The README in GitHub's [first-contributions repo](https://github.com/firstcontributions/first-contributions) provides an example.

## Clone the repository and make your change

1. Fork the repository

<br/>

2. Clone the repository with the following command. Replace the <GITHUB_USERNAME> with your username

```sh
git clone https://github.com/<GITHUB_USERNAME>/keploy.git
```

<br/>

3. Go into the directory containing the project and edit the changes.

Merging a pull request makes the change part of `main`, available for a
subsequent release — releases publish from version tags
([`.github/workflows/release.yml`](workflows/release.yml)), so a merge
alone does not publish a CLI build. Documentation site changes belong
in [keploy/docs](https://github.com/keploy/docs) and publish to
[https://keploy.io](https://keploy.io) from that repository.

## <a name="contributing-keploy">Keploy Contribution Flow</a>

Keploy is written in `Go` (Golang) and leverages Go Modules. Relevant coding style guidelines are the [Go Code Review Comments](https://code.google.com/p/go-wiki/wiki/CodeReviewComments) and the _Formatting and style_ section of Peter Bourgon's [Go: Best
Practices for Production Environments](https://peter.bourgon.org/go-in-production/#formatting-and-style).

There are many ways in which you can contribute to Keploy.

### <a name="keploy-server">Keploy Server</a>

#### Report a Bug

Report all issues through GitHub Issues using the [Report a Bug](https://github.com/keploy/keploy/issues/new?assignees=&labels=&template=bug_report.md&title=) template.
To help resolve your issue as quickly as possible, read the template and provide all the requested information.

#### Feature request

We welcome all feature requests, whether it's to add new functionality to an existing extension or to offer an idea for a brand new extension.
File your feature request through GitHub Issues using the [Feature Request](https://github.com/keploy/keploy/issues/new?assignees=&labels=&template=feature_request.md&title=) template.

#### Close a Bug

We welcome contributions that help make keploy bug free & improve the experience of our users. You can also find issues tagged [Good First Issues](https://github.com/keploy/keploy/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22).

### <a name="keploy-docs">Keploy Documentation</a>

The Keploy documentation site uses Docusaurus 2, which is a static website generator, you can make changes locally without previewing them in the browser.

In the process of shipping features quickly, we may forget to keep our docs up to date. You can help by suggesting improvements to our documentation using the [Documentation Improvement](https://github.com/keploy/docs/issues) template.

Please refer to [Keploy Docs Contributing Guide](https://github.com/keploy/docs/blob/main/CONTRIBUTING.md#-how-to-set-up-the-docs-website-locally) for setting up your development environment and the follow [Keploy Style Guide](https://github.com/keploy/docs/blob/main/STYLE.md).

# Contact

Feel free to join [Slack](https://keploy.io/slack) to start a conversation with us.
