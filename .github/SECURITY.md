# Security Policy

## Reporting a vulnerability

Please do not report security vulnerabilities through public GitHub issues, pull
requests, or discussions.

To report a security issue, please use [g.co/vulnz](https://g.co/vulnz). We use
g.co/vulnz for our intake, and do coordination and disclosure here on GitHub
using GitHub Security Advisories to privately discuss and fix the issue.

When you report, please include:

- the Scion version (`scion version`) and release channel (stable, preview, or
  nightly) you tested;
- the affected component (CLI, Hub, Runtime Broker, `sciontool`, a harness, or
  a deployment chart or module);
- reproduction steps or a proof of concept, and the impact you observed.

## Supported versions

Security fixes land on `main` first and reach the release channels through the
normal release process described in
[docs/release-process.md](https://github.com/GoogleCloudPlatform/scion/blob/main/docs/release-process.md):

| Channel | Receives security fixes |
| ------- | ----------------------- |
| Stable: latest release | Yes |
| Preview or release candidate: latest release | Yes |
| Nightly: latest build from `main` | Yes |
| Older releases in any channel | No, please upgrade to the latest release |

Please check that an issue reproduces on the latest release of your channel (or
a current nightly) before reporting it.
