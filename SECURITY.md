# Security policy

Tagmark is a security tool, so we hold it to a higher bar: it must never become one more place your secrets leak.

## Reporting a vulnerability

Please do not open a public issue for a security vulnerability.

- **Preferred:** report privately via GitHub Security Advisories at <https://github.com/tagmark-dev/tagmark-probe/security/advisories/new>.
- **Email:** **security@tagmark.dev** with a description, steps to reproduce, and the affected version or commit SHA.

We aim to acknowledge reports within 2 business days and to share a fix timeline within 7. We'll credit you in the release notes unless you'd rather not be named.

## In scope

- The `tagmark-probe` Go program and composite GitHub Action in this repository.
- Any way a model API key, gateway path, canary URL, or route response could leak into CI logs or be sent to Tagmark's API or an unintended host.
- Any bypass of redirect refusal, HTTPS enforcement, or the `max-requests` spend cap.

## Commitments

- Zero third-party Go dependencies (standard library only); no other GitHub Action runs in the job.
- Each model key goes only to the `https` route listed for it, with redirects refused, and never to Tagmark.
- Route responses are discarded unread; logs never print a canary, key, or gateway path.

## Supported versions

Until 1.0, only the latest release receives security fixes. Pin the action to a full commit SHA you have reviewed.
