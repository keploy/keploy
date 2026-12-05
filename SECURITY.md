# Security Policy

## Supported versions

Security fixes land on `main` and in the latest release. Older releases are
not patched, so please reproduce on the latest release before reporting an
issue that may already be fixed.

| Version          | Supported          |
| ---------------- | ------------------ |
| latest release   | :white_check_mark: |
| `main`           | :white_check_mark: (development) |
| older releases   | :x:                |

## Reporting a vulnerability

Please report suspected vulnerabilities privately. Do not open a public
issue, and do not put exploit details in a pull request.

**Preferred: GitHub private vulnerability reporting.** Open
[Report a vulnerability](https://github.com/keploy/keploy/security/advisories/new).
Only the maintainers can see the report, and the advisory is where we
coordinate the fix and the disclosure.

**Email.** If you cannot use GitHub, write to hello@keploy.io with `SECURITY`
in the subject line. Ask for an encryption key in your first message and send
the sensitive details only after you have it.

Please include, when you can:

- the affected version (`keploy --version`) and platform;
- the command or configuration that triggers the issue;
- a minimal reproduction, and the impact you believe it has;
- whether you plan to publish, and on what timeline.

## What to expect

- We acknowledge a report within **3 business days**.
- We give an initial assessment (severity, affected versions, whether we
  accept it) within **10 business days**.
- We keep you updated at least every **14 days** until the report is closed.
- We credit you in the advisory and the release notes unless you ask us not
  to.

We are a small team and do not commit to a fixed fix date. We aim to ship a
fix for critical issues as soon as practical, and we agree the disclosure
date with you. If a fix takes longer than 90 days, we explain why and agree
next steps rather than let the report sit unanswered.

## Scope

In scope: the `keploy` CLI, the eBPF agent, the userspace proxy, the Docker
images this repository publishes, and the workflows in `.github/workflows`.

Out of scope: vulnerabilities in third-party dependencies (report them
upstream, and tell us if keploy is affected), scanner output without a
demonstrated impact, and issues that require a host that is already fully
compromised.

## Safe harbour

We will not pursue legal action for good-faith research that follows this
policy: test only against your own installation, do not access other users'
data, do not degrade the service, and give us a reasonable chance to fix the
issue before publishing.

## Bug bounty

There is no bug bounty programme. We are a small team trying to solve a big
problem, and we deeply appreciate responsible reports. We credit reporters in
the advisory and the release notes.
