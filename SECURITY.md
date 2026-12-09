# Security policy

## Supported versions

ClusterDeck is in beta: security fixes go into the latest release only. Please upgrade to it before reporting.

## Reporting a vulnerability

Please do **not** open a public issue. Report it privately through GitHub:
[Security > Report a vulnerability](https://github.com/AOTHMEN/clusterdeck/security/advisories/new).

Include what is affected (version, configuration), how to reproduce it and its impact. You will get an answer
within 7 days; once fixed, the vulnerability is published as a GitHub security advisory, with credit if you wish.

## What ClusterDeck does to stay secure

- Image and Helm chart signed with cosign (keyless, GitHub Actions), with an SBOM and SLSA level 3 build provenance ([slsa-github-generator](https://github.com/slsa-framework/slsa-github-generator)).
- Every release scanned by Trivy, and blocked on critical vulnerabilities.
- Dependencies pinned and updated by Dependabot; code analysed by CodeQL; practices rated by OpenSSF Scorecard.
- The console runs as non-root on a read-only file system, every capability dropped. Admin actions are audited.
