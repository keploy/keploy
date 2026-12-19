# Contribution map: which repository owns what

**Audience**: prospective contributors deciding where a change belongs.
Keploy is one product spread over public and private repositories;
this page maps the split so a fix lands where it can actually be
reviewed and shipped. For the code layout inside this repository,
see the architecture guide (`architecture.md` in this folder, landing
separately in #5706); for build and commit mechanics, see `AGENTS.md`
in the repository root and
`.github/CONTRIBUTING.md`.

## The repositories

| Repository                                                                  | What lives there                                                                                                                                                                                        | Public contributions                                                                                                                                                             |
| --------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `keploy/keploy`                                                             | The open-source CLI: record/test verbs, agent, proxy, matchers, OSS protocol parsers, on-disk formats.                                                                                                  | Yes — most fixes and features start here.                                                                                                                                        |
| `keploy/integrations`                                                       | Additional protocol parsers, private to Keploy. Fetched only in CI and downstream builds, never in a clean clone's module graph.                                                                        | No — private. If your bug is in a private parser, file the issue in `keploy/keploy` against the observable behaviour (wrong mock, decode failure) and maintainers will route it. |
| `keploy/enterprise`                                                         | The commercial build: wider platform interceptors (native macOS/Windows capture), enterprise hooks, hosted features. Built on this repository's interfaces ("thin hooks" register into `cli/provider`). | No — private. Behaviour that exists only there is reported the same way: observable symptom in `keploy/keploy`, routed by maintainers.                                           |
| `keploy/docs`                                                               | The documentation site (Docusaurus). Current-version pages live in `versioned_docs/version-4.0.0/`; archived versions are historical.                                                                   | Yes. Follow that repository's `STYLE.md` and land feature docs in the current version only.                                                                                      |
| `keploy/samples-go`, `samples-python`, `samples-typescript`, `samples-java` | Minimal sample applications per language, used by this repository's CI matrix for end-to-end record/replay.                                                                                             | Yes — new samples and fixes welcome; a behaviour change without sample coverage is hard to verify (see below).                                                                   |
| `keploy/go-sdk`, `java-sdk`, `typescript-sdk`, `python-sdk`                 | Test-framework integrations shipped per ecosystem (for example the Go `keploytest` helpers).                                                                                                            | Yes, per repository. Version pins in docs must match a released SDK version.                                                                                                     |

## Where verification lives

- Pure logic (matchers, decoders, codecs, config resolution):
  table-driven unit tests next to the code.
- Anything crossing a process/network boundary: the sample apps and
  the scripts in `.github/workflows/test_workflow_scripts/`. CI
  records with one binary and replays with another in both
  directions, so a mock-format change must stay compatible with the
  last released binary or be gated — see the CI section of
  `AGENTS.md` before changing on-disk formats.
- Fuzz targets live beside their decoders (`Fuzz*` tests); crashes
  from untrusted input are security reports first — follow
  `SECURITY.md`, do not open a public issue with a reproducer.


## Before you open the PR

- `git commit -s` on every commit (DCO sign-off for your real name
  and email), Conventional Commits with a body paragraph — the
  hook enforces this locally, CI's DCO check enforces it remotely.
- Search open PRs and issues for the same symptom first: this
  codebase attracts parallel attempts at popular fixes, and a
  duplicate PR helps no one. If an open PR exists and is stuck,
  comment with what you verified instead of opening a rival.
- One concern per PR. Maintainers merge in waves; small, fully
  tested PRs land, large bundled ones wait for the split.
- Not sure where a change belongs? Ask on Slack (linked from
  `.github/CONTRIBUTING.md`) before writing it — a two-line answer
  there beats a refactor in the wrong repository.

## Private builds, editions, and paired CI

The sections below describe distributions and CI plumbing that
contributors cannot run directly. They are reference for reviewers
and for anyone wondering why CI behaved a certain way; the
maintainer-facing details there can change independently of the
contributor guidance above.

### Editions: why the same command behaves differently

One codebase, several distributions. The binary reports its edition
in the version string (`3.x.y+oss` in this build, tagged from
`utils.Edition`, which downstream distributions override at startup).
Editions widen behaviour through registration points in this
repository rather than forks of it — for example native-command
support is a predicate in `cli/provider/hooks.go` that the
enterprise build widens from its own `init()` via
`RegisterNativeCommandSupport`. Concretely, for this open-source
build:

- Native capture works on **Linux only** (eBPF). On macOS and Windows
  you run your app in Docker and attach Keploy to its containers;
  the enterprise build adds userspace interceptors for those
  platforms. The full matrix is in `AGENTS.md` ("Build, run, lint,
  test") — read it before reporting "record does nothing on my Mac"
  as a bug.
- Some parsers are absent: CI fetches `keploy/integrations` with a
  deploy key and generates `pkg/agent/proxy/extraparsers.go`, so a
  clean clone compiles and tests green without them. If a protocol
  misbehaves only in maintainer CI, suspect the private side first.

### Cross-repository changes

Most work is single-repository. When a public change needs a private
counterpart (a new hook in `keploy`, its implementation in
`keploy/integrations` or `keploy/enterprise`):

1. Land the public side first: the interface, the registration
   point, and tests that exercise it with a fake. Public CI must
   stay green without the private code.
2. Pair the branches for CI — for `keploy/integrations` counterparts,
   add an `Integration-Ref: <branch>` line to the public PR body.
   The `setup-private-parsers` action resolves the ref in that order
   (explicit `Integration-Ref:` line, then same-named head branch,
   then `vars.INTEGRATION_REF`, then `main`). Without it, CI tests
   your public branch against the private `main`, which may not
   have the counterpart yet. Two limits to know:

   - **Fork PRs cannot pair.** CI fetches the private parsers only
     for same-repository PRs and pushes to `main` —
     `prepare_and_run.yml` skips `setup-private-parsers` when the
     PR head is a fork, so an `Integration-Ref:` line there is
     ignored. Ask a maintainer to run the paired check instead,
     for example by pushing your branch into `keploy/keploy` or
     opening the pairing from a same-repository branch.
   - **A pairing can silently fall back.** If the named ref does
     not exist or its fetch fails, the action moves on to the next
     candidate and ultimately builds against `main`. Before
     treating a pairing as verified, check the `Config Git & Fetch`
     step log for `Fetched integrations@<ref>` and confirm it is
     the ref you named.

   `keploy/enterprise` counterparts are **not** paired by
   `Integration-Ref:` — that mechanism selects a
   `keploy/integrations` ref only. Enterprise verification runs in
   the enterprise repository's own CI, driven by maintainers;
   describe the public-side contract in the PR body so the
   enterprise side can be exercised against it.

3. Never commit a private repository's code, traces, or test
   fixtures into a public repository to "show the fix" — describe
   the behaviour and link the private change by reference only, and
   scrub any recorded traffic (see `.github/CONTRIBUTING.md` and the
   `keploy-pr-workflow` notes in `AGENTS.md`).

