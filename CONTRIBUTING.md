# Contributing to ClusterDeck

Thanks for your interest in ClusterDeck! Bug reports, ideas and pull requests are welcome.

## Reporting a bug or asking for a feature

Open an [issue](https://github.com/AOTHMEN/clusterdeck/issues) with:

- what you did, what you expected and what happened;
- the ClusterDeck version (image tag or chart version), the Kubernetes and Cluster API versions;
- relevant logs (`kubectl -n clusterdeck logs deploy/clusterdeck`), with secrets removed.

Issues are answered on a best-effort basis, usually within a week.

**Security issues must not be reported in public issues:** follow [SECURITY.md](SECURITY.md).

## Development setup

Requirements: Go (version in [go.mod](go.mod)), Docker, and for a full lab [kind](https://kind.sigs.k8s.io/), `clusterctl` and Helm.

```sh
make build      # build bin/capi-dashboard
make demo       # run the UI with simulated data, no cluster needed (http://localhost:8080)
make run        # run against the clusters of your kubeconfig
make vet test   # static checks and unit tests
```

See the [README](README.md) for the architecture and the lab targets (`make lab-up`, `make hub-up`).

## Pull requests

1. Fork the repository and create a branch from `main`.
2. Keep each pull request focused on one change; describe what it does and why.
3. **Add or update tests** for new functionality and bug fixes (Go tests next to the code, `*_test.go`).
   Changes to the Helm chart must pass `helm lint --strict charts/clusterdeck`.
4. Make sure the checks pass locally:
   ```sh
   gofmt -l .        # must print nothing
   go vet ./...
   go test ./...
   ```
5. Update the documentation (README, chart README, `values.yaml` comments) when behavior or options change.
6. Open the pull request. The CI runs the Go tests, the chart checks, a real installation on kind and CodeQL;
   a maintainer reviews it before merging.

## Coding guidelines

- Standard Go style (`gofmt`), no new dependency without a good reason.
- The web UI is plain HTML/CSS/JavaScript in [web/](web/), embedded in the binary: no build step.
- Never log or return secrets (kubeconfigs, tokens, passwords).
- User-visible text, code and documentation are in English.

## Commits and versions

- Write clear commit messages: a short summary line, then the details if needed.
  The commit subjects since the previous tag become the changelog of a release.
- Versions follow [Semantic Versioning](https://semver.org/); a tag `vX.Y.Z` publishes a release
  (`vX.Y.Z-beta.N` for a pre-release). Release notes are on the [releases page](https://github.com/AOTHMEN/clusterdeck/releases).

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
