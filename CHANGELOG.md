# Changelog

All notable changes to ClusterDeck. Versions follow [Semantic Versioning](https://semver.org/);
each version is a Git tag and a [GitHub release](https://github.com/AOTHMEN/clusterdeck/releases).

## v0.1.0 (2026-12-16)

First stable version: the content of v0.1.0-beta.8. The chart installs without `--devel`.

## v0.1.0-beta.8 (2026-12-10)

- **First ClusterClass, guided**: a management cluster without ClusterClass gets a catalog of ready-to-use ones
  (Docker `quick-start`, AWS `aws-quick-start`) matched to its infrastructure providers, installed with one click,
  with the `clusterctl` commands to run when a provider is missing.
- The catalog also offers the ClusterClasses each installed provider publishes with its release (Azure, vSphere,
  OpenStack, GCP, AWS EKS…), with a review of what they create and their variables; another ClusterClass is never
  overwritten. "Add a ClusterClass" in the creation form, for another infrastructure; the other known infrastructures
  are listed with the command that installs their provider.
- The feature gate ClusterTopology (needed for ClusterClasses, on by default since Cluster API v1.15) is checked.
- Helm chart: `openshift.enabled` (UID from the OpenShift SCC, Route over HTTPS).
- Image based on distroless Debian 13 (no known vulnerability in the base image).
- Install commands of the documentation work while only pre-releases exist (`--devel`, explicit versions).

## v0.1.0-beta.7 (2026-12-10)

- Helm chart README: project badges (CI, OpenSSF Scorecard and Best Practices, coverage, SLSA), shown on Artifact Hub.

## v0.1.0-beta.6 (2026-12-10)

- OpenSSF Best Practices, test coverage (Codecov) and SLSA level 3 provenance of the image and release files.
- CONTRIBUTING.md.

## v0.1.0-beta.5 (2026-12-09)

- Security: kubectl rebuilt from the upstream source with Go 1.27.5 and patched `golang.org/x/net`,
  `golang.org/x/text` and `go.opentelemetry.io/otel` (fixes the vulnerabilities reported by image scanners).
- `golang.org/x/net` updated in the console.
- Faster multi-arch builds (cross-compilation instead of emulation).

## v0.1.0-beta.4 (2026-12-09)

- Security: dependencies pinned, least-privilege workflow tokens, Dependabot, CodeQL, SECURITY.md, signed release assets.
- Screenshots, README badges, OpenSSF Scorecard, changelog on Artifact Hub.

## v0.1.0-beta.3 (2026-12-09)

- Product renamed to ClusterDeck (repository, image, chart, UI).

## v0.1.0-beta.2 (2026-12-09)

- Helm chart: README, values schema, Artifact Hub links and metadata.

## v0.1.0-beta (2026-12-09)

- First public pre-release: multi-cluster Cluster API hub, ClusterClass-based creation, troubleshooting,
  kubectl shell, audit journal, scheduled operations, etcd backups, Helm chart.
- kubectl v1.35.12 in the image (fixes CVE-2025-68121).
