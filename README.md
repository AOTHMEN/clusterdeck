<p align="center"><img src="docs/logo.svg" width="96" alt="ClusterDeck logo"></p>

# ClusterDeck

[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/clusterdeck)](https://artifacthub.io/packages/helm/clusterdeck/clusterdeck)
[![CI](https://github.com/AOTHMEN/clusterdeck/actions/workflows/ci.yaml/badge.svg)](https://github.com/AOTHMEN/clusterdeck/actions/workflows/ci.yaml)
[![Release](https://img.shields.io/github/v/release/AOTHMEN/clusterdeck?include_prereleases&sort=semver)](https://github.com/AOTHMEN/clusterdeck/releases)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/AOTHMEN/clusterdeck/badge)](https://scorecard.dev/viewer/?uri=github.com/AOTHMEN/clusterdeck)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/17930/badge)](https://www.bestpractices.dev/projects/17930)
[![Coverage](https://codecov.io/gh/AOTHMEN/clusterdeck/graph/badge.svg)](https://codecov.io/gh/AOTHMEN/clusterdeck)
[![SLSA 3](https://slsa.dev/images/gh-badge-level3.svg)](https://slsa.dev)
[![License](https://img.shields.io/github/license/AOTHMEN/clusterdeck)](LICENSE)

A web UI inspired by Argo CD for managing Kubernetes clusters with **Cluster API** (CAPI), written in **Go**.
It works as a **hub**: it watches **several CAPI management clusters** (the "spokes", where `clusterctl init` was run) in real time, shows all their workload clusters in one place and lets you act on them.
Everything ships in a single binary, including the web UI (`embed`).

| Troubleshoot: the problem, why, how to fix it | kubectl shell, with hints on the errors |
|---|---|
| [![Troubleshoot](docs/screenshots/troubleshoot.png)](docs/screenshots/troubleshoot.png) | [![kubectl shell](docs/screenshots/shell.png)](docs/screenshots/shell.png) |
| **Clusters of every management cluster** | **Create a cluster from a ClusterClass** |
| [![Clusters](docs/screenshots/clusters.png)](docs/screenshots/clusters.png) | [![Create a cluster](docs/screenshots/create.png)](docs/screenshots/create.png) |

More: [resource tree](docs/screenshots/cluster-tree.png), [nodes and Node debug](docs/screenshots/nodes.png), [management clusters](docs/screenshots/managements.png). All screenshots come from the demo mode (`make demo`): no real cluster.

## Hub and spokes

```
                 ┌──────────── hub (ClusterDeck) ─────────────┐
                 │  one connection + watch cache per spoke    │
                 └─────┬──────────────┬──────────────┬────────┘
          SA token     │              │              │
        ┌──────────────▼───┐ ┌────────▼─────────┐ ┌──▼───────────────┐
        │ management eu    │ │ management us    │ │ management lab   │
        │ (CAPI + clusters)│ │ (CAPI + clusters)│ │   (down? the hub │
        └──────────────────┘ └──────────────────┘ │   shows it)      │
                                                  └──────────────────┘
```

- Run the hub **outside** your management clusters (a small ops cluster, a VM, or your laptop): if a management cluster goes down, the hub keeps working and reports it, and the other management clusters are not affected.
- **Registering a management cluster** (UI → *Management clusters* → *Register*):
  - **From a kubeconfig context** (like `argocd cluster add`): your context is used once to create the `capi-dashboard-manager` ServiceAccount, ClusterRole and token in the `capi-dashboard` namespace of the management cluster; the hub only stores that token. You can also choose to use the context directly (local use).
  - **Server URL + token**: apply [`deploy/spoke-rbac.yaml`](deploy/spoke-rbac.yaml) on the management cluster and paste its URL, CA and token.
- **Where registrations are stored:** as Secrets in the hub's namespace when the hub runs in a pod (like Argo CD's cluster secrets), or in `~/.capi-dashboard/management-clusters.json` (mode `0600`) when it runs on a machine. On a machine, the current kubeconfig context is registered automatically on first start.

## Features

| View | What it shows |
|---|---|
| **Clusters** | Workload clusters of **every** management cluster, one tile each: management cluster, health, phase, version, ClusterClass, infrastructure provider, machines ready. Filter by management cluster, health and namespace, or search. |
| **Cluster detail** | Resource tree (Cluster → InfraCluster / ControlPlane / MachineDeployment → MachineSet → Machine → InfraMachine / KubeadmConfig), like Argo CD's application view. |
| **Resource panel** | Summary, conditions, **YAML** and **events** for each object. |
| **Cluster nodes** | Nodes and pods of the workload cluster (through the `<cluster>-kubeconfig` secret). |
| **Management clusters** | The hub's spokes: health of each management cluster, register / unregister. Detail page: API server (version, latency), nodes, each CAPI provider and cert-manager with their controllers and pods (restarts, CrashLoopBackOff…), ClusterClasses. A badge in the top bar shows how many are healthy. |
| **Management diagnostics** | Tabs on each management cluster: **etcd** (each member's health, the **leader**, quorum and fault tolerance, raft term/index and lag, DB size vs quota, alarms, advertised addresses that no longer match the node IP), **control plane pods** per node (flagged as stale when the node is NotReady), **API server** (`/readyz` checks, serving certificate expiry, live API servers), **leader election** (who leads each CAPI controller, cert-manager, kube-controller-manager, kube-scheduler; stale leases), **webhooks** (CAPI webhooks without a ready endpoint or CA bundle), recent **Warning events**. |
| **Workload etcd** | **etcd** tab on each workload cluster: the same view (leader, members, quorum and fault tolerance, raft term/index, DB size, alarms), read with `etcdctl` in its etcd pods through the cluster's kubeconfig (kubeadm stacked etcd; external or managed etcd is reported as such). |
| **Logs** | Log viewer for every controller and control plane pod: container, number of lines, previous (crashed) container, errors-only filter, text search, follow, download. Limited to the CAPI provider, cert-manager and kube-system namespaces of the management clusters. The same viewer shows the **pods of the workload clusters** (Logs buttons of the *Cluster nodes* and *etcd* tabs), read through their kubeconfig: kube-system (control plane, etcd) for every role, the other namespaces (the applications, whose logs may hold their data) for operators and admins. |
| **kubectl shell** | A **›_ kubectl** button on the management cluster page and on every cluster page opens a terminal: type a kubectl command, the hub runs it and shows its output. On a management cluster it runs with the hub's own credentials (so within the `capi-dashboard-manager` RBAC); on a workload cluster, with its kubeconfig. What each role may run, and what nobody may, is in [kubectl shell](#kubectl-shell). Every command is audited. |
| **Actions** | Scale (MachineDeployment / control plane), Kubernetes upgrade, pause/resume, download the kubeconfig, delete (confirmed by typing the name). |
| **Maintenance** | Replace a machine, automatic repair (MachineHealthCheck), control-plane certificates (expiry, renew, automatic renewal), [scheduled operations](#scheduled-operations). |
| **Metrics** | [CPU, memory and pods](#metrics-and-capacity) of each node and namespace, top pods, live usage chart, saturation warnings. |
| **Add-ons** | [Helm charts of a catalog](#add-ons) (metrics-server, cert-manager, Traefik, Argo CD…) installed, upgraded and removed per cluster. |
| **Backups** | [etcd snapshots](#etcd-backups) on demand or on a schedule, to S3 or a volume; download, guided restore. |
| **Create** | Pick the management cluster, then a form based on one of its **ClusterClasses** (variables included) or free-form YAML, with a server-side dry run. A management cluster without ClusterClass (fresh from `clusterctl init`) gets a [guided first step](#first-clusterclass). |

**Real time:** for each management cluster, the hub keeps a cache fed by *informers* (Kubernetes watches) on every `*.cluster.x-k8s.io` type and notifies the browser through Server-Sent Events on every change. Reads are served from these caches, and connections are made in the background, so an unreachable management cluster never slows down the others.

Clusters based on a ClusterClass (`spec.topology`) are changed **through the topology** (otherwise the controller reverts the change). Other clusters are changed directly on `KubeadmControlPlane` / `MachineDeployment`.
Works with CAPI `v1beta1` and `v1beta2`: objects are handled as `unstructured` through the dynamic client, with discovery of preferred versions. Infrastructure types (Docker, AWS, vSphere…) therefore don't need to be known at compile time.

## Getting started

### Full local lab in one command

```bash
make lab-up                           # hub + management clusters capi-mgmt-dev, capi-mgmt-recette, capi-mgmt-prd, registered in the hub
make lab-users                        # the initial admin password (AUTH=proxy: the Dex users)
make mgmt-add NAME=capi-mgmt-qa       # one more management cluster, registered in the hub (environment: name suffix, or ENV=…)
make mgmt-remove NAME=capi-mgmt-qa    # unregisters it, deletes its workload clusters and the cluster
make lab-down                         # deletes the whole lab (other kind clusters are kept)
```

Then open **https://capi.localhost**. The sign-in page offers two ways in (passwords: `make lab-users`):

- **Sign in with Dex**: single sign-on, as in a company. Dex (standing for ADFS, Keycloak or Entra ID) offers:
  - **Corporate directory (LDAP)**: an OpenLDAP directory standing for Active Directory, built from [`hack/ldap`](hack/ldap). Roles come from its groups:

    | User | LDAP group | Role in the console |
    |---|---|---|
    | `carol` | `capi-admins` | hub administrator |
    | `alice` | `team-dev` | `admin` on dev, `viewer` on recette, does not see prd |
    | `bob` | `ops` | `operator` everywhere |
    | `dave` | — | refused (no role) |

    Users and groups are in [`hack/ldap/users.txt`](hack/ldap/users.txt) (reseeded at every start of the directory: `make hub-up`), the group → role rules in the Secret `capi-dashboard-sso`.
  - **Email**: two static Dex accounts, `admin@capi.lab` (hub administrator) and `viewer@capi.lab`;
- a **built-in account**: `admin` with its generated password. Change it (top right, **Password**), then add users in the **Users** page.

To put the whole console behind the SSO instead, with no built-in accounts, run `AUTH=proxy make lab-up` (or `make hub-up AUTH=proxy` on an existing lab): **oauth2-proxy** then stands in front of the console. `make deploy` (local) and `make deploy AUTH=proxy` switch between the two modes.

What `make lab-up` builds, like a company setup:

| Cluster | Content |
|---|---|
| `capi-hub` | Traefik (Ingress, ports 80/443 of this machine), cert-manager with a local CA, **Dex** (the lab's OIDC directory), ClusterDeck (with `AUTH=proxy`: behind **oauth2-proxy**) |
| `capi-mgmt-*` | CAPI v1.14.4 (core, kubeadm, CAPD), cert-manager, the `quick-start` ClusterClass, the `capi-dashboard-manager` ServiceAccount of the hub |

- Certificates come from the lab CA (`~/.capi-lab/ca.crt`). To avoid the browser warning, trust it once:
  `sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ~/.capi-lab/ca.crt`
- `MGMTS="capi-mgmt-dev" make lab-up` creates only one management cluster (about 1.5 GB of RAM each).
- Requires docker, kind, kubectl, clusterctl, helm, htpasswd, openssl and python3. `make lab-up` can be run again: steps already done are skipped.

### Running the binary

Requirements: Go ≥ 1.26 (`brew install go`).

```bash
make run      # hub on your machine → http://127.0.0.1:8080 (registers the current kubeconfig context on first start)
make demo     # demo mode: 2 simulated management clusters + 1 unreachable one
```

Or directly: `go build -o bin/capi-dashboard . && ./bin/capi-dashboard`.

| Variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | HTTP port |
| `HOST` | `127.0.0.1` | Listen address (keep it local: with `AUTH_MODE=none`, anyone who reaches it is admin) |
| `AUTH_MODE` | `local` in a pod, `none` on a machine | `local`: built-in accounts and sign-in page · `proxy`: identity from oauth2-proxy headers · `none`: no authentication (see [Security](#security)) |
| `SESSION_TTL` | `12h` | Session lifetime with `AUTH_MODE=local` |
| `ADMIN_USERS` / `ADMIN_GROUPS` | — | `proxy` mode: comma-separated e-mails / directory groups with the **admin** role |
| `VIEWER_USERS` / `VIEWER_GROUPS` | — | `proxy` mode: **viewer** (read only) role on every environment |
| `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` | — | `local` mode: adds **Sign in with SSO** (OpenID Connect). Also `OIDC_NAME` (button label), `OIDC_SCOPES`, `OIDC_GROUPS_CLAIM`, `OIDC_USER_CLAIM`, `OIDC_REDIRECT_URL`, `OIDC_INTERNAL_URL`, `OIDC_CA_FILE` (see [`deploy/hub.yaml`](deploy/hub.yaml)) |
| `OIDC_AUTO_REDIRECT` | — | `1`: the sign-in page sends straight to the identity provider (no click; nothing to type when the user already has a session there). Built-in accounts: `/login?local=1` |
| `AUDIT_RETENTION_DAYS` | `90` | Days of [audit journal](#audit-journal) kept (`0`: forever) |
| `NOTIFY_SLACK_WEBHOOK_URL`, `NOTIFY_TEAMS_WEBHOOK_URL`, `NOTIFY_WEBHOOK_URL` | — | [Notification](#notifications) destinations (comma-separated lists) |
| `NOTIFY_EVENTS` | `health,certificates,schedule` | Events notified: `health`, `certificates`, `schedule`, `capacity`, `audit` |
| `NOTIFY_INTERVAL` | `30s` | How often the hub checks the health and certificates of the clusters for notifications (a Degraded cluster is reported after two checks) |
| `ADDON_CATALOG` | — | YAML file of the [add-ons](#add-ons) offered (same format as `CNI_CATALOG`); default: metrics-server, cert-manager, Traefik, Argo CD |
| `BACKUP_S3_ENDPOINT`, `BACKUP_S3_BUCKET`, `BACKUP_S3_ACCESS_KEY`, `BACKUP_S3_SECRET_KEY`, `BACKUP_S3_REGION`, `BACKUP_S3_PREFIX` | — | S3 storage of the [etcd snapshots](#etcd-backups) (region `us-east-1`, prefix `clusterdeck/etcd/` by default) |
| `BACKUP_DIR` | — | Or a directory for them (a PersistentVolume mounted in the hub) |
| `CONSOLE_URL` | — | Public URL of the console, for the links in the notifications |
| `PROVIDER_REPOS` | — | GitHub repositories of extra [providers](#provider-updates): `InfrastructureProvider/acme=acme/cluster-api-provider-acme,…` |
| `GITHUB_TOKEN` | — | Token for the GitHub API (60 anonymous requests per hour otherwise) |
| `CNI_CATALOG` | Calico, Cilium | File listing the CNI charts users may install, any version (see [Network plugins](#network-plugins-cni)) |
| `ENV_ROLES` | — | Single sign-on (`proxy` mode, or `local` with `OIDC_ISSUER`): roles per environment, one `<user or group:name> <env or *> <viewer\|operator\|admin>` per line |
| `LOGOUT_URL` | — | `proxy` mode: sign-out link shown in the UI (`/oauth2/sign_out` with oauth2-proxy) |
| `ALLOWED_HOSTS` | — | Accepted `Host` headers (default: `localhost` / `127.0.0.1` when local without auth) |
| `HEALTH_PORT` | — | Extra port serving `/healthz` only (kubelet probes when the UI listens on 127.0.0.1) |
| `TOKEN_ROTATION` | on | `off` to keep the registration tokens as they are |
| `READ_ONLY` | — | `1` to block every change |
| `DEMO` | — | `1` for demo mode |
| `KUBECONFIG` | `~/.kube/config` | Kubeconfig whose contexts can be registered (on a machine) |
| `CAPI_DASHBOARD_CONFIG` | `~/.capi-dashboard/management-clusters.json` | Registrations file (on a machine) |
| `POD_NAMESPACE` | namespace of the pod | Where registration Secrets are stored (in a pod) |
| `MANAGE_IN_CLUSTER` | — | `1` to also manage the cluster the hub runs in (in a pod) |

### CAPD (Docker) on macOS

A CAPD cluster's kubeconfig points to a Docker network IP that macOS cannot reach. For `DockerCluster` / `DevCluster` clusters, the console automatically replaces the address with the port published by the `<cluster>-lb` container (`docker port <cluster>-lb 6443/tcp`), as the CAPD docs recommend.

## Deploying the hub in a cluster

Deploy it on a cluster **separate** from your management clusters (often the "platform / ops" cluster that already runs Argo CD, monitoring…). Two manifests, pick one (both deploy the same Deployment: you can switch later, the registered management clusters are kept):

| | [`deploy/hub.yaml`](deploy/hub.yaml) — built-in accounts (+ optional SSO button) | [`deploy/hub-sso.yaml`](deploy/hub-sso.yaml) — SSO only |
|---|---|---|
| For | starting without an identity provider, then adding **Sign in with SSO** next to the accounts | companies that want every access through their directory (Entra ID, Keycloak, Google…) |
| Needs | nothing (SSO: an OIDC client in your directory) | an OIDC client in your directory |
| Users | created by admins in the **Users** page, and/or your directory (roles by e-mail or group) | your directory; roles by e-mail or group |
| Path | `Ingress ──▶ dashboard :8080` | `Ingress ──▶ oauth2-proxy :4180 ──▶ dashboard 127.0.0.1:8080` |

**Built-in accounts (`hub.yaml`)**, like Argo CD's `admin` account:

1. Adapt the Ingress host and its `cert-manager.io/cluster-issuer`, then `kubectl apply -f deploy/hub.yaml`.
2. Read the generated password of the `admin` user:
   `kubectl -n capi-dashboard get secret capi-dashboard-initial-admin -o jsonpath='{.data.password}' | base64 -d`
3. Sign in at `https://<host>`, change the password (**Password**, top right: the initial Secret is then deleted), and create the other accounts in **Users**.
4. Optional, **Sign in with SSO**: register an OIDC client in your directory with the redirect URI `https://<host>/auth/sso/callback`, then create the Secret `capi-dashboard-sso` (issuer, client, roles: command at the top of `deploy/hub.yaml`) and restart the pod. The built-in accounts keep working, e.g. as a break-glass `admin` when the directory is down. With `OIDC_AUTO_REDIRECT=1`, users go straight to the directory (the built-in sign-in form stays at `/login?local=1`).

**Which identity provider?** The console speaks OpenID Connect only:

| Your directory | What to do |
|---|---|
| Entra ID (Azure AD), Okta, Google, Keycloak, PingFederate… | Speaks OIDC: register an application, use its issuer. Entra ID: issuer `https://login.microsoftonline.com/<tenant>/v2.0`, `OIDC_SCOPES=openid profile email`, add a *groups claim* (groups come as object IDs: `group:<object-id>`). |
| Active Directory / LDAP on premises | Put an OIDC provider in front: ADFS (OIDC application group), Keycloak (user federation) or Dex (LDAP connector, as in the lab: [`hack/hub-up.sh`](hack/hub-up.sh)). For AD with Dex: `host: ad.corp.local:636`, `username: sAMAccountName`, user filter `(objectClass=person)`, group filter `(objectClass=group)`, `userMatchers: [{userAttr: DN, groupAttr: member}]`. |
| SAML only | Dex (SAML connector) or Keycloak in between. |

**Single sign-on (`hub-sso.yaml`):**

1. Register an OIDC client in your directory with the redirect URI `https://<host>/oauth2/callback`.
2. Create the client Secret (command at the top of `deploy/hub-sso.yaml`).
3. Adapt the two ConfigMaps: `capi-dashboard-oauth2-proxy` (provider and issuer, examples for Keycloak / Entra ID / Google in comments) and `capi-dashboard-auth` (who is admin / viewer), plus the Ingress host and its `cert-manager.io/cluster-issuer`.
4. `kubectl apply -f deploy/hub-sso.yaml`, and create the ConfigMap of the branded sign-in pages: `kubectl -n capi-dashboard create configmap capi-dashboard-oauth2-proxy-templates --from-file=deploy/oauth2-proxy-templates` (in the lab, `make deploy AUTH=proxy` does both).

Register the management clusters with **Server URL + token** and [`deploy/spoke-rbac.yaml`](deploy/spoke-rbac.yaml). The URL must be reachable **from the hub pod** (with kind: `https://<mgmt-cluster>-control-plane:6443`, not `127.0.0.1:<port>`).

The image is based on `distroless/static` (non-root, read-only root filesystem), with the hub's binary and kubectl (for the kubectl shell). The hub only needs a Role on Secrets in its own namespace. On each management cluster, the `capi-dashboard-manager` ClusterRole grants the CAPI groups (including `watch`), events, nodes, pods, namespaces and Deployments (status page), `get` on secrets (workload kubeconfigs), and read access for the diagnostics (pod logs, leases, webhook configurations, EndpointSlices). If RBAC forbids something, that check is skipped and the page says which permission is missing.

**etcd checks** use a separate Role, `capi-dashboard-manager-etcd`, in `kube-system` only. It grants `pods/exec`, so the hub can run read-only `etcdctl endpoint status`, `endpoint health` and `member list` inside each etcd static pod (kubeadm layout: `/etc/kubernetes/pki/etcd/healthcheck-client.*`). `pods/exec` is a powerful permission: delete that Role and RoleBinding to turn the etcd checks off. External or managed etcd (EKS, GKE, AKS…) is reported as "External".

To update the permissions of an already registered management cluster, apply [`deploy/spoke-rbac.yaml`](deploy/spoke-rbac.yaml) again (the token does not change).

### With Helm

The chart [`charts/clusterdeck`](charts/clusterdeck) is published as an OCI artifact with every release, signed with [cosign](https://github.com/sigstore/cosign) (keyless, GitHub OIDC), like the image:

```sh
VERSION=0.1.0-beta.8   # see https://github.com/AOTHMEN/clusterdeck/releases
helm install clusterdeck oci://ghcr.io/aothmen/charts/clusterdeck \
  --version $VERSION --namespace capi-dashboard --create-namespace
helm test clusterdeck -n capi-dashboard

# Optional: verify the signatures
cosign verify ghcr.io/aothmen/charts/clusterdeck:$VERSION \
  --certificate-identity-regexp '^https://github.com/AOTHMEN/clusterdeck/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# Optional: verify the SLSA level 3 provenance of the image (slsa-verifier)
slsa-verifier verify-image ghcr.io/aothmen/clusterdeck:$VERSION@$(crane digest ghcr.io/aothmen/clusterdeck:$VERSION) \
  --source-uri github.com/AOTHMEN/clusterdeck --source-tag v$VERSION
```

Main values (see [`values.yaml`](charts/clusterdeck/values.yaml)): `auth.mode` (`local` or `proxy`), `sso.*` (client secret from `sso.existingSecret`), `ingress.*`, `manageInCluster.enabled` (manage the CAPI of the hub's own cluster), `readOnly`, `backup.persistence.*`, `openshift.enabled` (OpenShift: UID from the SCC and a Route, see the [chart README](charts/clusterdeck/README.md#openshift)).

**Validation**: every push runs `go test`, `helm lint --strict`, [kubeconform](https://github.com/yannh/kubeconform) on the rendered manifests, then installs the chart in a kind cluster and runs `helm test` and an upgrade. A tag `vX.Y.Z` builds the multi-arch image (SBOM, provenance), scans it with Trivy, signs it, generates its SLSA level 3 provenance, and publishes the chart.

## First ClusterClass

Cluster API creates clusters from a **ClusterClass**, and `clusterctl init` installs none. When a management cluster has no ClusterClass, **Create a cluster** (and the ClusterClasses section of the management cluster page) explains what a ClusterClass is and offers a catalog of ready-to-use ones, matched to the infrastructure providers installed:

| ClusterClass | Infrastructure | For |
|---|---|---|
| `quick-start` | Docker (CAPD) | a first try, development and demos: the nodes are containers on the host of the management cluster |
| `aws-quick-start` | AWS EC2 (CAPA) | real clusters on AWS ([details](#clusters-on-aws-clusterclass-aws-quick-start)); also installs the AWS cloud controller manager (needs `clusterctl init --addon helm`) |

It also lists the **ClusterClasses each installed infrastructure provider publishes with its release** (Azure, vSphere, OpenStack, Google Cloud, AWS EKS…), read from GitHub for the installed version (files `clusterclass-*.yaml` and `cluster-template-*clusterclass*.yaml` of the [clusterctl provider contract](https://cluster-api.sigs.k8s.io/clusterctl/provider-contract)). The console keeps the ClusterClass and the templates it references (not the Cluster of a cluster template, nor its other objects), shows what it creates, and asks for its `${VARIABLES}` like `clusterctl generate` does. These files are maintained by the providers, not tested by ClusterDeck. The other known infrastructures (Azure, Google Cloud, vSphere, OpenStack, Metal3, Nutanix, Proxmox, Hetzner…) are listed with the `clusterctl init` command that installs their provider. Without access to GitHub (air-gapped hub), only the built-in entries are offered; `GITHUB_TOKEN` raises GitHub's limit of 60 requests per hour.

An admin of the environment installs one in a namespace with a click (audited); the creation form then opens with it, and offers **＋ Add a ClusterClass from the catalog** for another infrastructure later. The console never overwrites another ClusterClass: installing in a namespace that holds a ClusterClass (or templates) of the same name for another infrastructure is refused. When a provider is missing, the catalog says so and gives the `clusterctl` commands to run. The console also recommends the Cluster API Add-on Provider for Helm, with which it installs the network plugin of each new cluster. Your own ClusterClasses, applied with `kubectl`, are offered the same way.

**ClusterTopology.** Clusters are created from a ClusterClass only with the feature gate `ClusterTopology` of Cluster API, on by default since v1.15 (before, `CLUSTER_TOPOLOGY=true clusterctl init`). When it is off, the catalog and the creation form say so, with the command to turn it on.

## Network plugins (CNI)

A ClusterClass usually installs no network plugin: without one the nodes stay `NotReady` and pods such as CoreDNS stay `Pending`. Users **choose the CNI and its version** when they create a cluster (**Network plugin (CNI)**), or later on a cluster that has none (the console detects it: **Install a CNI…**, admins of the environment).

**Any published version, with the [Cluster API Add-on Provider for Helm](https://github.com/kubernetes-sigs/cluster-api-addon-provider-helm) (CAAPH)** — install it once per management cluster: `clusterctl init --addon helm` (the lab does it in `make mgmt-add`).

- The console has a **catalog** of charts, without versions: Calico (`tigera-operator` chart) and Cilium by default; replace it with your own file with `CNI_CATALOG` (YAML list of `name`, `displayName`, `description`, `repoURL`, `chartName`, `namespace`, `releaseName`, `valuesTemplate`, `crdChart`, `companions`, `default`).
  - `crdChart`: a chart of the same repository holding the CRDs, released with the same versions; installed too (HelmChartProxy `cni-<cluster>-crds`) when the repository publishes it for the chosen version. Helm keeps a release in one Secret, so this only works for CRDs under 1 MiB in all.
  - `companions`: further charts installed with every version, each with a fixed `version` and its own `valuesTemplate` (HelmChartProxy `cni-<cluster>-<companion>`). A companion that needs CRDs created by the CNI's operator fails at first; CAAPH retries it until they exist.
  - Calico uses this: from v3.32 `tigera-operator` no longer bundles its CRDs, and Calico's CRD chart is over 1.5 MiB, too big for a Helm release. So the console installs the operator alone (it creates its CRDs, `manageCRDs`) and a `resources` companion, the generic chart [`bedag/raw`](https://github.com/bedag/helm-charts/tree/main/charts/raw) 2.0.2, renders the `Installation` (cluster pod CIDR, VXLAN) and the `APIServer`. Works with every Calico version, older ones included.
- The versions are read from the chart's Helm repository (`index.yaml`, cached one hour, stable versions only): a new release appears in the list without anyone updating the console. The hub pod needs HTTPS access to the repositories.
- Choosing *Calico v3.33.1* for cluster `web` applies the cluster's own `HelmChartProxy` objects (`cni-web`, `cni-web-resources`), which select it by the label `capi-dashboard.io/cni-cluster: web`; the Cluster also gets the label `capi-dashboard.io/cni: calico` and the annotation `capi-dashboard.io/cni-version: v3.33.1`. CAAPH installs the chart, with values rendered for the cluster (Calico uses the cluster's own pod CIDR). **Preview YAML** shows every object.
- **Upgrade**: the cluster page shows its network plugin and version; **Upgrade…** (admins of the environment) lists the newer published versions, with a warning when minor versions are skipped. The console applies the cluster's proxies with the new version: CAAPH runs `helm upgrade` in place, the plugin's pods restart one node at a time. Going back to an older version, or replacing the plugin of a running cluster (Calico → Cilium), is refused. A proxy per cluster is what makes this possible: with a proxy shared per version, moving a cluster to another proxy would uninstall its release first.
- Clusters whose CNI was installed by the first console versions (a proxy `cni-calico-v3-33-1` shared per namespace and version, label `capi-dashboard.io/cni-version`) keep working, but cannot be upgraded from the console.
- Deleting a cluster makes it the owner of its proxies: Kubernetes deletes them once the cluster is gone (deleting them at once would make CAAPH uninstall the releases while the cluster is torn down, and a `helm uninstall` whose cluster disappears midway can hang).

**Fixed versions chosen by the platform team, with ClusterResourceSets** (no add-on provider, no access to the Helm repositories: air-gapped sites). The console also lists the `ClusterResourceSet`s labelled `capi-dashboard.io/addon: cni` of the cluster's namespace; choosing one puts the labels of its `clusterSelector` on the Cluster, and Cluster API applies its manifest once:

```yaml
apiVersion: addons.cluster.x-k8s.io/v1beta2
kind: ClusterResourceSet
metadata:
  name: cni-calico
  namespace: default                      # applies to the clusters of this namespace only
  labels: { capi-dashboard.io/addon: cni }
  annotations:
    capi-dashboard.io/display-name: "Calico v3.33.1"
    capi-dashboard.io/pod-cidr: "192.168.0.0/16"   # pod CIDR the manifest expects, set in the form
    capi-dashboard.io/default: "true"
spec:
  strategy: ApplyOnce
  clusterSelector: { matchLabels: { cni: calico } }
  resources: [{ kind: ConfigMap, name: cni-calico }]
```

[`hack/cni-offer.sh <context> [namespace]`](hack/cni-offer.sh) creates such offers for Calico and Cilium (`CALICO_VERSION`, `CILIUM_VERSION`). Flannel does not work on CAPD: it needs the `bridge` CNI plugin, absent from the `kindest/node` images.

## Security

**Authentication.** Three modes (`AUTH_MODE`):

- `local` (default in a pod): **built-in accounts**. The dashboard serves its own sign-in page. Passwords are hashed with bcrypt and stored in the Secret `capi-dashboard-users`; sessions are HMAC-signed `HttpOnly`, `Secure`, `SameSite=Lax` cookies (`SESSION_TTL`, 12 h), signed with a key kept in the Secret `capi-dashboard-session`, so they survive restarts. On first start the `admin` account gets a random password, stored in the Secret `capi-dashboard-initial-admin` until it is changed. Passwords generated or set by an admin are **temporary**: the user is asked to change theirs. Changing a password, resetting it or disabling an account ends its sessions. After 10 wrong passwords in 15 minutes an account refuses sign-ins until the 15 minutes are over. There is always at least one enabled admin, and nobody can disable or delete their own account. **Lost every admin password?** `kubectl -n capi-dashboard delete secret capi-dashboard-users` and restart the pod: a new `admin` account and initial password are generated (the other accounts are lost).
  With `OIDC_ISSUER` set, the sign-in page also shows **Sign in with SSO**: the console itself is the OpenID Connect client (authorization code flow with PKCE, `state` and `nonce`; the ID token's signature, issuer, audience and expiry are verified). The user name, verified e-mail and groups are kept in the signed session cookie; the roles are computed at every request from `ADMIN_*`, `VIEWER_*` and `ENV_ROLES`, so changing them applies at once (a change of groups in the directory, at the next sign-in). A directory user matching none of them cannot sign in. Directory users have no password in the console and are not listed in **Users**; a directory user is never confused with a built-in account of the same name.
- `proxy`: **single sign-on only**, behind an **oauth2-proxy sidecar** that signs users in against the company directory (OIDC). The dashboard only listens on `127.0.0.1`, so it cannot be reached without the proxy and the identity headers cannot be forged from the network.
- `none` (default on a machine): no authentication, for local use on `127.0.0.1` only.

**Roles, per environment.** Each management cluster has an **environment** (`env`: dev, recette, prd…), set when it is registered or later by a hub administrator (management cluster page, **edit**). A user has a **default role** and, optionally, a different role on some environments:

| Role | On the management clusters of the environment |
|---|---|
| `none` | hidden (lists, filters, API: 404) |
| `viewer` | read everything (status, diagnostics, logs; in the workload clusters, the logs of kube-system only); read-only kubectl commands |
| `operator` | + scale, upgrade, pause / resume clusters; kubectl scale, rollout, cordon, uncordon, drain, label, annotate |
| `admin` | + create and delete clusters, apply YAML, download kubeconfigs, rotate the hub's token; every non-interactive kubectl command, Secrets included |
| hub administrator | `admin` everywhere, + users, register / unregister management clusters, change their environment |

For example: `alice` default `none`, `dev: admin`, `recette: viewer` (she does not even see prd); `bob` default `viewer`, `recette: operator`, `prd: operator`. Actions the user's role does not allow are hidden in the UI and refused by the API.

- **Built-in accounts:** hub administrators set each account's roles in the **Users** page (**Roles**). The default role `admin` makes a hub administrator. A per-environment role replaces the default one, so it can also lower it (`prd: none`). Changes apply at once.
- **Single sign-on** (`proxy` mode, or **Sign in with SSO** in `local` mode): `ADMIN_USERS` / `ADMIN_GROUPS` are hub administrators, `VIEWER_USERS` / `VIEWER_GROUPS` viewers of every environment, and `ENV_ROLES` gives roles per environment to users and directory groups, one `<user or group:name> <env or *> <role>` per line (example in [`deploy/hub-sso.yaml`](deploy/hub-sso.yaml)). Several matching lines add up: the strongest role wins. A user matching nothing is refused (in `proxy` mode only, with no `VIEWER_*` nor `ENV_ROLES` at all, every user is a viewer).

Every change, allowed or denied, sign-ins (including failed ones), kubeconfig downloads and account changes are written to the **audit journal** (see [Audit journal](#audit-journal)) and to the log (`kubectl -n capi-dashboard logs deploy/capi-dashboard -c capi-dashboard | grep audit:`). Anyone allowed to read Secrets, `port-forward` or `exec` in the hub's namespace can bypass the authentication: keep that namespace for platform admins.

**Token rotation.** The hub never keeps the long-lived token it was registered with:

1. within a minute of registration it asks the management cluster for a **short-lived token** (TokenRequest API, 7 days) for its `capi-dashboard-manager` ServiceAccount, checks it, switches to it and **deletes the long-lived token Secret**;
2. it renews the token at half-life (every ~3.5 days). A failure is shown on the management cluster page and retried hourly; an alert appears when the token expires in less than 48 h;
3. **Rotate token** on the management cluster page (admins) forces a rotation;
4. **emergency revocation**: every token of the hub is bound to the Secret `capi-dashboard-manager-binding` of the management cluster. `kubectl -n capi-dashboard delete secret capi-dashboard-manager-binding` revokes them all at once (then re-apply `spoke-rbac.yaml` and register the cluster again).

Tokens are stored in the hub's Secrets (or its `0600` registrations file locally) and never sent to the browser.

**Other protections:** HTTPS through the Ingress; secure, `SameSite=Lax` session cookies (12 h); every state-changing request must be `application/json` (blocks cross-site forged requests); without authentication only `localhost` / `127.0.0.1` `Host` headers are accepted (DNS rebinding); `READ_ONLY=1` disables every action.

## Clusters on AWS (ClusterClass aws-quick-start)

[deploy/clusterclasses/aws](deploy/clusterclasses/aws) holds a ClusterClass for AWS EC2 (Cluster API Provider AWS, kubeadm control plane): once applied on a management cluster, the **New cluster** form offers it, with its variables.

| Variable | Default | |
|---|---|---|
| `region` | `eu-west-3` | AWS region of the cluster (a management cluster can create clusters in several regions) |
| `sshKeyName` | `default` | EC2 key pair of the region |
| `controlPlaneMachineType`, `workerMachineType` | `t3.large` | instance types |
| `rootVolumeSize` | `40` | root disk, GiB |
| `availabilityZones` | `1` | new VPC: zones used, one NAT gateway each (1 for a test, 3 for production) |
| `vpcCidr` | `10.0.0.0/16` | new VPC: its range |
| `existingVpcId`, `existingSubnetIds` | empty | an existing VPC and its subnets (`["subnet-…", …]`): CAPA then never creates nor deletes network resources |
| `apiLoadBalancerScheme` | `internet-facing` | `internal`: API server reachable from the VPC and connected networks only (the console must run there) |
| `amiId` | empty | empty: the AMI CAPA publishes for the Kubernetes version (`clusterawsadm ami list`); or your own |

Setup, once per AWS account and management cluster:

```bash
export AWS_REGION=eu-west-3 AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…
clusterawsadm bootstrap iam create-cloudformation-stack          # IAM roles and instance profiles
aws ec2 create-key-pair --key-name default --query KeyMaterial --output text > ~/.ssh/capi-aws.pem
export AWS_B64ENCODED_CREDENTIALS=$(clusterawsadm bootstrap credentials encode-as-profile)
clusterctl init --infrastructure aws --addon helm                 # CAPA, and the Add-on Provider for Helm
kubectl apply -f deploy/clusterclasses/aws/                       # the ClusterClass and the cloud controller manager
```

- **Cloud controller manager.** The nodes run with `cloud-provider: external`: [aws-ccm.yaml](deploy/clusterclasses/aws/aws-ccm.yaml), a HelmChartProxy, installs the AWS cloud controller manager in every cluster labelled `capi-dashboard.io/cloud-provider=aws`, the label the console sets on the clusters of this class (annotation `capi-dashboard.io/cluster-labels` of the ClusterClass, a mechanism any ClusterClass can use). Its image follows the minor version of the cluster (a table in the file, to extend with new Kubernetes minors). Without it the nodes keep the taint `node.cloudprovider.kubernetes.io/uninitialized`: the Troubleshoot tab says so.
- **Pod network.** The security groups allow the CNI traffic between the nodes: Calico VXLAN (how the console installs Calico), BGP and IP-in-IP, Cilium VXLAN and health checks.
- **Namespace.** The files use `default`; a HelmChartProxy only selects the clusters of its own namespace: apply them in each namespace where AWS clusters are created.
- **Versions.** The version list of the form is not the list of AMIs: check that CAPA publishes one for the version in the region, or give `amiId`.
- **Cost** of a test cluster (1 control plane + 2 workers t3.large, 1 NAT gateway, 1 NLB): about 5 to 6 USD a day. Delete the cluster from the console when done: CAPA deletes what it created (never delete the management cluster first).
- The files were checked against the CRDs of CAPA v2.13 and Cluster API v1.15 (fields, types, patch paths), and the values template of the cloud controller manager rendered with the chart; they have not been run on an AWS account yet.

## Troubleshooting

The **Troubleshoot** tab of a cluster reads it and recognises the usual failures; for each one it says **what is wrong, on which objects, why it happens, how to fix it**, and gives the kubectl commands (for the object found: `kubectl logs api-7d9c5b8f6-x2k4p -n shop --previous`…), which open in the kubectl terminal with one click, ready to edit and run.

- **What is read.** The Cluster API objects of the cluster that are not healthy (on the management cluster), then, through the kubeconfig of the cluster: nodes, pods, Warning events of the last hour, services and their endpoint slices, volume claims, network policies. Read-only: viewers may run it.
- **What is recognised** (about 50 rules, [internal/troubleshoot/rules.go](internal/troubleshoot/rules.go)): images (tag not found, registry credentials, rate limit, registry unreachable), containers (CrashLoopBackOff with the exit code, OOMKilled, missing Secret / ConfigMap, command not found, liveness / readiness probes), scheduling (not enough CPU / memory, taints, affinity, unbound volume), storage (mount, multi-attach, PVC pending), network (CNI not ready, pod IPs exhausted, CNI agent down, CoreDNS down, Service without pods or without Ready pods, default-deny NetworkPolicies, connection refused / timeout), nodes (NotReady and why, runtime, disk / memory / PID pressure, evictions, cordoned, pods stuck Terminating), API and admission (expired or untrusted certificates, webhook down, quota, Pod Security, RBAC, Unauthorized, etcd), Cluster API (paused, waiting for infrastructure, bootstrap or control plane, machine without node, remediation), and an unreachable API server.
- **In the kubectl terminal** too: the output of each command goes through the same rules (`kubectl get pods` showing `CrashLoopBackOff`, a `describe` with `FailedScheduling … Insufficient memory`, an error `failed calling webhook`…) and the explanation appears under it.
- The console suggests, it does not fix by itself: the commands that change something run only when someone runs them, with their role and in the audit journal.
- API: `GET /api/m/{m}/clusters/{ns}/{name}/troubleshoot`.

### Node debug

What happens **inside a node** (crictl, journalctl…): the **🩺 Node debug** button of each node (Cluster nodes tab) runs a check on it, as `kubectl debug node` does, in one click: the console creates a short-lived privileged pod on that node (host PID and network, the node's file system in `/host`), runs the check in a chroot of the node, shows the output, and deletes the pod (always, even on error; 90 s at most).

- **Checks**: containers (`crictl ps -a`), pod sandboxes (`crictl pods`), images, kubelet logs (`journalctl -u kubelet`), containerd logs, services (`systemctl status`), disk (`df`, what fills `/var/lib/containerd`), memory / CPU, network (interfaces, routes, iptables, listening ports), kernel messages (`dmesg`: OOM kills), kubeadm certificates, cloud-init (bootstrap of the machine); or a command of your own.
- The output goes through the troubleshooting rules too (a kubelet log with `cni plugin not initialized`, `CrashLoopBackOff`…: explanation and commands under it).
- **Admins only** (the pod is root on the node), refused in `READ_ONLY` mode, every run in the audit journal (action `Node debug`, the node and the command). Workload clusters only.
- `NODE_DEBUG_IMAGE` (default `busybox:1.37`: it only needs `chroot`; a copy in your registry for clusters without Internet access), `NODE_DEBUG_NAMESPACE` (default `kube-system`: its Pod Security level must allow privileged pods). API: `GET …/clusters/{ns}/{name}/nodedebug` (the checks), `POST …/clusters/{ns}/{name}/nodes/{node}/debug` body `{"check": "kubelet"}` or `{"check": "custom", "command": "crictl logs --tail 50 <id>"}`.

## kubectl shell

The **›_ kubectl** button (management cluster page, cluster page) opens a terminal panel. Each command is sent to the hub, which runs `kubectl` once (30 s at most, 1 MiB of output) and returns its output; quick commands, the history (↑ ↓, kept in the browser) and `clear` / Ctrl+L help. It is **not a system shell**: there is no bash in the image, the command line is split into arguments (quotes are honoured) and kubectl is started directly, with a kubeconfig written to a private temporary directory and a minimal environment (none of the console's variables). `| grep [-i] [-v] [-E] text` is applied to the output by the browser; any other shell operator is refused.

- **As in a terminal.** Type `kubectl get pods -A`, or `k get pods -A`: `k` is an alias, as are `kg`, `kd`, `kgp`, `kgn`, `kl`; `alias kgd='kubectl get deploy -A'` adds one (kept in the browser), `alias` lists them, `unalias` removes one, `help` sums it up. **Tab** completes the commands and subcommands, the resource types (those of the cluster, CRDs included), the names of the objects (`k get pods api<Tab>`, `k logs <Tab>`, `k describe deploy/<Tab>`), the namespaces after `-n`, the output formats after `-o` and the flags; when several choices remain they are listed, Tab / Shift+Tab cycles them and Enter picks one. Ctrl+C clears the line. The names are asked to the cluster (`kubectl get <type> -o name`, with the same role checks, so no Secret names for non-admins; not audited) and kept 30 s.

- **Which credentials.** A management cluster: the hub's own ServiceAccount token, so the `capi-dashboard-manager` ClusterRole applies (CAPI objects, events, nodes, pods, logs…; not the rest of the cluster). A workload cluster: its kubeconfig (`<cluster>-kubeconfig`), which is cluster-admin, so the console's roles are what limits users there.
- **What each role may run.** `viewer`: get, describe, logs, top, events, explain, api-resources, version, cluster-info, auth, rollout status / history; in the workload clusters, the logs of kube-system only (as in the Logs panel). `operator`: + scale, rollout, cordon, uncordon, drain, label, annotate. `admin`: every other command (apply, create, delete, patch, replace, set, taint, exec without a terminal, run, debug…). **Secrets** (any argument containing "secret") and `--raw` need `admin`. `READ_ONLY=1` makes everybody a viewer.
- **What nobody may run.** Flags that would change the credentials or the cluster (`--kubeconfig`, `--context`, `--server`, `--token`, `--as`…), read or write files of the hub (`-f` other than an http(s) URL, `-k`, `--from-file`, `cp`, `kustomize`), show the credentials (`config`) or verbose logs (`-v`), and interactive or long-running commands (`edit`, `attach`, `exec -it`, `port-forward`, `proxy`, `logs -f`, `get -w`). The panel says why.
- **Audit.** Every command, refused ones included, is in the audit journal (action `kubectl`, the command line, the result).
- **Image.** The image ships kubectl, rebuilt from the upstream source with the current Go toolchain and patched dependencies ([build/kubectl](build/kubectl), version pinned in its `go.mod`). Running the binary on a machine, the kubectl of the `PATH` is used, or `KUBECTL=/path/to/kubectl`. In demo mode a few read commands are simulated.

## Audit journal

The console records **who did what, where, when, and with which result**: creating, scaling, upgrading, pausing and deleting clusters, installing or upgrading a CNI, applying YAML (the objects applied), registering management clusters, token rotations, kubeconfig downloads, user administration, sign-ins and sign-outs (built-in accounts and SSO). Each entry has the user (and how they signed in: `local`, `sso`, `proxy`), their role on the environment, their IP address, the management cluster and workload cluster, the details (`MachineDeployment md-0 → 3 replicas`, `v1.34.0 → v1.35.8`, `calico v3.31.7 → v3.33.1`…) and the result (`ok`, `error` with the message, `denied`). Dry runs are not recorded.

- **Where to read it**: the **Audit** page (filters by user, cluster, result) and the **History** tab of a cluster. Hub administrators see everything; other users see the changes on the management clusters of the environments they can read (sign-ins and hub administration are for hub administrators only). API: `GET /api/audit?management=&namespace=&cluster=&user=&limit=`.
- **Where it is kept**: in a cluster, in Secrets `capi-dashboard-audit-<YYYYMMDD>[-<n>]` of the hub's namespace (one per day, a new part past ~900 KiB; the hub already has the rights on its Secrets, and Secrets keep the journal from those who can only read ConfigMaps); on a machine, in `~/.capi-dashboard/audit/<YYYYMMDD>.jsonl`; in demo mode, in memory. The last 10,000 entries are reloaded at start-up.
- **Retention**: `AUDIT_RETENTION_DAYS` (default 90; `0` keeps everything).
- Every entry is also written to the log (`audit: Scale [MachineDeployment md-0 → 3 replicas] on dev/team/web by alice@corp.io (operator on environment dev) from 10.0.0.7: OK`), for a SIEM.

## Provider updates

The **Provider updates** tab of a management cluster lists its providers installed by `clusterctl` (the `Provider` objects: core, bootstrap, control plane, infrastructure, add-on, IPAM), their version, the newest patch of the same minor version and the newest release published on GitHub (pre-releases excepted, cached one hour), with a status: *Up to date*, *Patch available*, *New version*.

It then gives the commands to run, ready to copy: `clusterctl upgrade plan` (checks the API contracts) and `clusterctl upgrade apply` with the exact targets, `--core capi-system/cluster-api:v1.14.6 --bootstrap … --infrastructure …`: the patch releases only, and the latest releases (the providers of one repository, such as core, kubeadm and docker, move together). The console does not run it: `clusterctl` replaces the CRDs, webhooks and RBAC of the providers, rights the ServiceAccount of the hub on the management cluster does not have and should not get. Known providers: those of Cluster API, CAAPH, AWS, Azure, GCP, vSphere, OpenStack, Metal3, KubeVirt, IBM Cloud, Nutanix, Proxmox, Hetzner, DigitalOcean, OCI, BYOH, RKE2, Talos, k0smotron, IPAM in-cluster; others with `PROVIDER_REPOS`. API: `GET /api/m/{m}/providers/updates`.

## Notifications

The hub sends a message to **Slack** (incoming webhook), **Microsoft Teams** (a workflow "When a Teams webhook request is received": Adaptive Card) or **any webhook** (JSON: `kind`, `category`, `severity`, `title`, `text`, `management`, `env`, `namespace`, `cluster`, `link`, `time`) when:

| Category (`NOTIFY_EVENTS`) | Events |
|---|---|
| `health` (default) | A cluster turns **Degraded** (for two polls in a row: 30 s apart), then is **Healthy again**; a management cluster is **unreachable** (two polls), then reachable again. Clusters being created (Progressing) or deleted are not notified. |
| `certificates` (default) | Control-plane certificates expire in **30, 7, 1 days**, or **have expired** (once per threshold; renewing them resets the thresholds). |
| `schedule` (default) | A [scheduled operation](#scheduled-operations) waits for approval, is approved, starts, is done, fails or expires; a scheduled etcd snapshot fails. |
| `capacity` | A node of a workload cluster is saturated (CPU or memory ≥ 90 % used or requested, or a pressure condition) for two polls 5 minutes apart, then back to normal. Opt-in: it reads every Healthy or Degraded workload cluster through its kubeconfig. |
| `audit` | Every change of the [audit journal](#audit-journal) (who, what, where, result), sign-ins and kubeconfig downloads excepted. |

Configure it with the optional Secret `capi-dashboard-notify` (see the top of `deploy/hub.yaml`): the URLs of the webhooks are secrets and are never shown in the UI nor written to the log. A restart does not repeat the messages already sent: the first poll only records the current state. Hub administrators see the destinations, the last delivery of each one (or its error) and a **Send a test** button at the top of the **Audit** page (`GET /api/notifications`, `POST /api/notifications/test`). Failed deliveries are retried 3 times.

## Add-ons

The **Add-ons** tab of a cluster lists its Helm releases (its CNI, the add-ons of the catalog, any other `HelmChartProxy` that selects it) with their state (`deployed`, `failed`, revision), read from the `HelmReleaseProxy` objects of the [Cluster API Add-on Provider for Helm](https://github.com/kubernetes-sigs/cluster-api-addon-provider-helm) (CAAPH). Administrators of the environment install an add-on of the catalog in any version published in its Helm repository, with its values (YAML, a Go template rendered by CAAPH for the cluster: `{{ .Cluster.metadata.name }}`…), upgrade it (newer versions or new values, `helm upgrade` in place; downgrades refused) and uninstall it (`helm uninstall`).

Like the CNI, each add-on gets its own `HelmChartProxy` `addon-<cluster>-<add-on>`, which selects the cluster by the label `addons.capi-dashboard.io/<add-on>=<cluster>`; when the cluster is deleted, the proxies become its children and are garbage-collected with it. **The catalog is edited in the UI** by hub administrators (**＋ Add to the catalog**, **Edit…**, **Remove**, **Reset…** in the Add-ons tab of any cluster): any chart of a Helm repository (the URL of `helm repo add`, https; OCI registries are not supported), with its short name (used in labels, it cannot change afterwards), display name, category, description, namespace, release name and default values. The hub reads the repository before saving: the chart must publish a stable version. The catalog is offered on every management cluster and kept in the Secret `capi-dashboard-addon-catalog` of the hub's namespace (`~/.capi-dashboard/addon-catalog.json` locally); every change is in the [audit journal](#audit-journal). An add-on removed from the catalog keeps running where it is installed and can still be uninstalled. API: `POST /api/addons/catalog`, `PUT|DELETE /api/addons/catalog/{addon}`, `POST /api/addons/catalog/reset`, `GET /api/addons/catalog/info`.

Built-in catalog (until it is edited): **Metrics Server** (with `--kubelet-insecure-tls`: kubeadm's kubelets serve self-signed certificates), **cert-manager** (CRDs included), **Traefik** (NodePort by default), **Argo CD**. `ADDON_CATALOG` replaces the built-in one (YAML list: `name`, `displayName`, `description`, `category`, `repoURL`, `chartName`, `namespace`, `releaseName`, `valuesTemplate`). API: `GET /api/addons/catalog`, `GET|POST /api/m/{m}/clusters/{ns}/{name}/addons`, `DELETE …/addons/{addon}`.

## Metrics and capacity

The **Metrics** tab of a cluster reads its nodes and pods through its kubeconfig, and the usage from its Metrics Server (install it from the **Add-ons** tab): for the cluster, CPU and memory used and requested against what the nodes can give (allocatable), pods against their capacity; for each node, a bar of usage with a tick at the requests (the scheduler places pods on requests: a node whose requests are full takes no more pods, however idle it is), its pressure conditions; usage per namespace, top pods; a live chart of the cluster's CPU and memory usage while the tab is open (every 15 s). Nodes at 90 % or more (usage or requests) are flagged, and the `capacity` [notifications](#notifications) report them. Without the Metrics Server, capacity and requests are still shown. API: `GET /api/m/{m}/clusters/{ns}/{name}/metrics`.

## Scheduled operations

Operators schedule a **Kubernetes upgrade** or a **scale** (control plane or a MachineDeployment) of a cluster for a **maintenance window** (start, length up to 7 days, within 90 days), with a note (reason, change ticket) — from the **Maintenance** tab of the cluster.

- **Approval**: an administrator of the environment approves or rejects it, and cannot approve their own request (four eyes); an administrator's own requests are approved at once. The **Schedule** page lists every operation the user can see, with a badge for those waiting for their approval.
- **Run**: in its window, once approved, the hub applies it as soon as the cluster is **Healthy**, not paused and no other operation of the cluster is rolling out; it then follows the rollout until the cluster is Healthy with the change (every machine on the new version, or the replicas ready): **done**; not Healthy after 3 hours: **failed**. An operation that could not start before the end of its window (not approved, cluster not Healthy) **expires**. The requester or an administrator can cancel it before it runs.
- Every step is in the [audit journal](#audit-journal) (the run itself as user `scheduler`, "requested by … approved by …") and sent to the [notifications](#notifications) (`schedule`: the requests waiting for approval reach the administrators' channel).
- Kept in the Secret `capi-dashboard-schedule` of the hub's namespace (in a cluster) or `~/.capi-dashboard/schedule.json`; finished operations are kept 90 days.

API: `GET /api/schedule?management=&namespace=&cluster=`, `POST /api/m/{m}/clusters/{ns}/{name}/schedule` (`{"kind": "upgrade"|"scale", "version", "target", "replicas", "start", "end", "note"}`), `POST /api/schedule/{id}/approve`, `…/reject` (`{"reason"}`), `…/cancel`.

## etcd backups

The **Backups** tab of a cluster takes **snapshots of its etcd** (kubeadm control plane, stacked etcd), on demand or automatically (every 6 h, 12 h, day, week…, the last *n* kept; set on the Cluster by the annotations `backup.capi-dashboard.io/interval` and `backup.capi-dashboard.io/keep`), and keeps them in an **S3 bucket** (AWS S3 or any S3-compatible storage: Ceph RGW, SeaweedFS, Scaleway, OVH…; Signature V4, path-style) or a **directory** (`BACKUP_DIR`, a PersistentVolume of the hub). Configure it with the optional Secret `capi-dashboard-backup` (see the top of `deploy/hub.yaml`).

- **How**: like the KubeadmControlPlane controller, the hub opens a port-forward to an etcd pod through the workload cluster's API server, authenticates with a client certificate signed by the cluster's etcd CA (Secret `<cluster>-etcd` on the management cluster; valid one hour, never stored), and reads the snapshot from etcd's HTTP gateway (`/v3/maintenance/snapshot`). Nothing is installed in the workload cluster. The snapshot goes to a temporary file (the `/tmp` emptyDir of the hub's pod), its SHA-256 (appended by etcd) is checked, then it is uploaded.
- **Who**: a snapshot holds the whole state of the cluster, Secrets included: taking, downloading, deleting snapshots and setting their schedule are for **administrators** of the environment, and audited; viewers and operators see the list.
- **Restore**: rewriting etcd stops the API server and loses every change made since the snapshot, so the console does not do it: **Restore…** gives the procedure for the cluster (pause it, scale the control plane to one machine, `etcdutl snapshot restore` on the node with the etcd image, resume, scale back), with the snapshot to download.
- Scheduled snapshots are checked every 5 minutes (two clusters at a time); a failure is audited, notified (`schedule`) and retried after 30 minutes.

API: `GET|POST /api/m/{m}/clusters/{ns}/{name}/backups`, `GET|DELETE …/backups/{file}`, `POST …/backups/policy` (`{"interval": "24h", "keep": 7}`; `""` turns it off).

## Architecture

```
main.go                 Entry point, configuration, embedded web UI
internal/hub/           Hub: registry of management clusters, stores (Secrets / file), ServiceAccount registration, token rotation
internal/core/          Business logic: summaries, tree, scale/upgrade/pause/delete/apply, management status (Client interface)
internal/kube/          Client for one management cluster: discovery, informers (cache + watch), dynamic client, workload clusters
internal/mock/          Simulated client for demo mode (emulates the CAPI controllers)
internal/health/        Argo CD-style health computation
internal/notify/        Notifications (Slack, Teams, webhook) and the watchers of health, certificates and capacity
internal/schedule/      Scheduled operations: maintenance windows, approval, run and follow-up
internal/backup/        etcd snapshots: S3 (Signature V4) or directory storage, schedule and retention
internal/shell/         kubectl shell: command checks per role, run without a system shell
deploy/clusterclasses/  ClusterClasses offered in the create form (aws: CAPA)
internal/troubleshoot/  troubleshooting: rules of the known failures, analysis of a cluster and of kubectl output
internal/server/        REST API, Server-Sent Events, authentication / roles / audit, built-in SSO (OIDC), Host/CSRF protections
internal/audit/         Audit journal: entries in memory, persisted per day (Secrets of the hub's namespace, or files)
internal/accounts/      Built-in accounts: bcrypt passwords, signed sessions, initial admin, brute-force protection
hack/                   Local lab: hub (Traefik, cert-manager, Dex, oauth2-proxy) and management clusters
hack/cni-offer.sh       Offers fixed versions of Calico and Cilium on a management cluster (ClusterResourceSets)
hack/ldap/              Lab OpenLDAP directory (image, users and groups), standing for Active Directory
internal/u/             Accessors for untyped objects
web/                    UI (HTML/CSS/JS, no build step)
deploy/hub.yaml         Hub deployment with built-in accounts (AUTH_MODE=local) and optional SSO button, Ingress (HTTPS)
deploy/hub-sso.yaml     Hub deployment with single sign-on: oauth2-proxy sidecar, roles, Ingress (HTTPS)
deploy/spoke-rbac.yaml  ServiceAccount + ClusterRole + token to apply on each management cluster
deploy/dex-theme/       Lab sign-in page (Dex templates in the ClusterDeck look), mounted by hack/hub-up.sh
deploy/oauth2-proxy-templates/  oauth2-proxy sign-in and error pages in the ClusterDeck look (ConfigMap created by make deploy)
```

API:
- Built-in accounts (`AUTH_MODE=local`): `GET /login`, `GET /api/login-info`, `GET /auth/sso/login` and `/auth/sso/callback` (with `OIDC_ISSUER`), `POST /api/login`, `POST /api/logout`, `POST /api/account/password`, admins: `GET|POST /api/users`, `PATCH|DELETE /api/users/{u}`, `POST /api/users/{u}/password`.
- Workload clusters: `GET /api/m/{m}/clusters/{ns}/{name}/workload` (nodes, pods), `GET /api/m/{m}/clusters/{ns}/{name}/etcd`.
- Hub: `GET /api/info` (with the signed-in user), `GET /api/managements`, `POST /api/managements`, `GET|PATCH|DELETE /api/managements/{m}` (PATCH: `{"env": "prd"}`), `POST /api/managements/{m}/rotate`, `GET /api/clusters` (all management clusters), `GET /api/stream` (SSE).
- Diagnostics and logs: `GET /api/managements/{m}` (status + diagnostics), `GET /api/managements/{m}/logs?namespace=&pod=&container=&tail=&previous=1`; pods of a workload cluster: `GET /api/m/{m}/clusters/{ns}/{name}/logs?namespace=&pod=&container=&tail=&previous=1`.
- Per management cluster `{m}`: `GET /api/m/{m}/clusters/{ns}/{name}/tree`, `…/workload`, `…/kubeconfig`, `POST …/scale`, `…/upgrade`, `…/pause`, `…/cni` (`{"name", "version"}`: install or upgrade), `DELETE /api/m/{m}/clusters/{ns}/{name}`, `GET /api/m/{m}/object`, `…/events`, `…/clusterclasses`, `…/providers`, `…/cni-proxy?name=&version=&namespace=&cluster=`, `POST /api/m/{m}/apply`.
- kubectl shell: `POST /api/m/{m}/shell` (management cluster), `POST /api/m/{m}/clusters/{ns}/{name}/shell` (workload cluster), body `{"command": "get pods -A"}`; Tab completion: `POST …/shell/complete`, body `{"kind": "resources"}` or `{"kind": "names", "resource": "pods", "namespace": "kube-system"}`.
- Audit journal: `GET /api/audit?management=&namespace=&cluster=&user=&limit=`.
- Notifications (hub administrators): `GET /api/notifications`, `POST /api/notifications/test`.
- Provider updates: `GET /api/m/{m}/providers/updates`.
- Add-ons, metrics, scheduled operations, etcd backups: see the sections above.

## Roadmap

- Per-user permissions on the management clusters themselves (Kubernetes impersonation) and per-management-cluster roles
- Several hub replicas (high availability)
- `clusterctl move`
- Unit tests for the health computation and the tree

## Contributing

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE).
