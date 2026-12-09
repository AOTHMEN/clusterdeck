# ClusterDeck

[![CI](https://github.com/AOTHMEN/clusterdeck/actions/workflows/ci.yaml/badge.svg)](https://github.com/AOTHMEN/clusterdeck/actions/workflows/ci.yaml)
[![Release](https://img.shields.io/github/v/release/AOTHMEN/clusterdeck?include_prereleases&sort=semver)](https://github.com/AOTHMEN/clusterdeck/releases)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/AOTHMEN/clusterdeck/badge)](https://scorecard.dev/viewer/?uri=github.com/AOTHMEN/clusterdeck)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/17930/badge)](https://www.bestpractices.dev/projects/17930)
[![Coverage](https://codecov.io/gh/AOTHMEN/clusterdeck/graph/badge.svg)](https://codecov.io/gh/AOTHMEN/clusterdeck)
[![SLSA 3](https://slsa.dev/images/gh-badge-level3.svg)](https://slsa.dev)
[![License](https://img.shields.io/github/license/AOTHMEN/clusterdeck)](https://github.com/AOTHMEN/clusterdeck/blob/main/LICENSE)

Web console for [Cluster API](https://cluster-api.sigs.k8s.io): every management cluster and its workload clusters in one place.

- **Health** of every cluster, machine and control plane, with the resource tree of Cluster API objects
- **Creation** from ClusterClasses (Docker, AWS…), scaling, Kubernetes upgrades, network plugin (CNI) install and upgrade
- **Troubleshooting**: detects the problem (ImagePullBackOff, OOMKilled, Pending pods, NotReady nodes, CNI, DNS, webhooks, certificates…) and gives the cause, the fix and the commands
- **kubectl shell** in the browser (aliases, completion), **Node debug** (crictl, journalctl on a node), etcd checks and snapshots (S3 or volume)
- **Access**: built-in accounts or SSO (OpenID Connect), roles per environment, audit journal, alerts (Slack, Teams, webhook)

## Install

```sh
helm install clusterdeck oci://ghcr.io/aothmen/charts/clusterdeck \
  --namespace capi-dashboard --create-namespace
helm test clusterdeck -n capi-dashboard
```

Open it and sign in:

```sh
kubectl -n capi-dashboard port-forward svc/clusterdeck 8080:80   # then http://localhost:8080
kubectl -n capi-dashboard get secret capi-dashboard-initial-admin -o jsonpath='{.data.password}' | base64 -d
```

User `admin`, with that password. Change it after signing in: the Secret is then deleted.

## Where to install it

| | Values | Management clusters |
|---|---|---|
| **Separate hub** (recommended with several management clusters) | defaults | registered from the UI: *Management > Register*, with a token from [`deploy/spoke-rbac.yaml`](https://github.com/AOTHMEN/clusterdeck/blob/main/deploy/spoke-rbac.yaml) |
| **Inside a Cluster API management cluster** | `manageInCluster.enabled=true` | that cluster is managed at once as `in-cluster`; others can still be registered |

A separate hub keeps working, and alerting, when a management cluster goes down.

## Examples

HTTPS with an Ingress and cert-manager:

```yaml
ingress:
  enabled: true
  className: nginx
  host: capi.example.com
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt
```

Single sign-on (Entra ID, Keycloak, Okta, Google, Dex…), redirect URI `https://<host>/auth/sso/callback`:

```sh
kubectl -n capi-dashboard create secret generic clusterdeck-sso --from-literal=OIDC_CLIENT_SECRET=<secret>
```

```yaml
sso:
  enabled: true
  name: Keycloak
  issuer: https://keycloak.example.com/realms/platform
  clientID: clusterdeck
  existingSecret: clusterdeck-sso
auth:
  adminGroups: [platform-admins]
  viewerGroups: [developers]
```

## Values

| Key | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/aothmen/clusterdeck` | Image of the console |
| `image.tag` | appVersion | Image tag |
| `auth.mode` | `local` | `local`: built-in accounts (+ optional SSO button). `proxy`: identity from a reverse proxy (oauth2-proxy) |
| `auth.sessionTTL` | `12h` | Session lifetime |
| `auth.adminUsers` / `auth.adminGroups` | `[]` | Hub administrators from the directory |
| `auth.viewerUsers` / `auth.viewerGroups` | `[]` | Viewers from the directory |
| `auth.envRoles` | `""` | Roles per environment, one per line: `group:<g> <env\|*> <viewer\|operator\|admin>` |
| `sso.enabled` | `false` | OpenID Connect sign-in |
| `sso.issuer` / `sso.clientID` | `""` | OIDC issuer URL and client ID |
| `sso.existingSecret` | `""` | Secret with the key `OIDC_CLIENT_SECRET` |
| `notify.existingSecret` | `""` | Secret with `NOTIFY_SLACK_WEBHOOK_URL`, `NOTIFY_TEAMS_WEBHOOK_URL`, `NOTIFY_WEBHOOK_URL`… |
| `backup.existingSecret` | `""` | Secret with `BACKUP_S3_ENDPOINT`, `BACKUP_S3_BUCKET`, `BACKUP_S3_ACCESS_KEY`… for etcd snapshots |
| `backup.persistence.enabled` | `false` | Store etcd snapshots in a PersistentVolume instead of S3 |
| `readOnly` | `false` | Everybody read-only, whatever their role |
| `tokenRotation` | `true` | Short-lived tokens (7 days, renewed) for registered management clusters |
| `auditRetentionDays` | `90` | Days of audit journal kept (0: everything) |
| `manageInCluster.enabled` | `false` | Manage the cluster the console runs in (Cluster API management cluster) |
| `manageInCluster.etcdChecks` | `true` | Allow etcd checks there (pods/exec in kube-system) |
| `nodeDebug.image` / `nodeDebug.namespace` | `busybox:1.37` / `kube-system` | Pod used by Node debug on workload clusters |
| `ingress.enabled` | `false` | Expose the console; always over HTTPS |
| `ingress.host` | `capi.example.com` | Host name |
| `ingress.tls.secretName` | `clusterdeck-tls` | TLS Secret (or created by cert-manager) |
| `service.type` / `service.port` | `ClusterIP` / `80` | Service |
| `resources` | 20m / 64Mi, limit 256Mi | Resources of the pod |
| `extraEnv` / `extraEnvFrom` | `[]` | Other environment variables |

All values, with comments: [`values.yaml`](https://github.com/AOTHMEN/clusterdeck/blob/main/charts/clusterdeck/values.yaml).

## Security

- The image runs as non-root on a read-only file system, with every capability dropped.
- Image and chart are signed with cosign (keyless, GitHub Actions). To check them:

```sh
cosign verify ghcr.io/aothmen/clusterdeck:<version> \
  --certificate-identity-regexp '^https://github.com/AOTHMEN/clusterdeck/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

- Every release is scanned by Trivy and fails on critical vulnerabilities.

## Links

- Source, issues and documentation: <https://github.com/AOTHMEN/clusterdeck>
- License: Apache-2.0
