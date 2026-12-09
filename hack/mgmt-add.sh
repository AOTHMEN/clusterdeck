#!/usr/bin/env bash
# Creates a CAPI management cluster (kind, 1 control plane, Docker provider CAPD), installs Cluster API and the
# "quick-start" ClusterClass, then registers it in the hub with a dedicated ServiceAccount token.
# Idempotent: steps already done are skipped.   Usage: [ENV=<env>] hack/mgmt-add.sh <name>
# ENV is the environment used for access rights (default: the name's suffix, e.g. capi-mgmt-prd → prd).
set -euo pipefail
cd "$(dirname "$0")/.."

MGMT=${1:?usage: $0 <management-cluster-name>}
HUB=${HUB:-capi-hub}
DEFAULT_ENV=$(printf '%s' "$MGMT" | sed -nE 's/.*-(dev|test|qa|recette|staging|preprod|prd|prod)$/\1/p')
ENV=${ENV:-$DEFAULT_ENV}
CAPI_VERSION=${CAPI_VERSION:-v1.14.4}
CAAPH_VERSION=${CAAPH_VERSION:-v0.6.6}   # Cluster API Add-on Provider for Helm (contract v1beta2)
WL_K8S_VERSION=${WL_K8S_VERSION:-v1.34.0}   # only used to render the ClusterClass templates

step() { printf '\n\033[1;36m==> [%s] %s\033[0m\n' "$MGMT" "$*"; }
[[ "$MGMT" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] || { echo "invalid name: lowercase letters, digits, dashes"; exit 1; }
kind get clusters | grep -qx "$HUB" || { echo "hub cluster $HUB not found: run make lab-up first"; exit 1; }
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

step "kind cluster (1 control plane)"
if ! kind get clusters | grep -qx "$MGMT"; then
  cat > "$TMP/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      # CAPD creates the workload cluster nodes as Docker containers.
      - hostPath: /var/run/docker.sock
        containerPath: /var/run/docker.sock
YAML
  kind create cluster --name "$MGMT" --config "$TMP/kind.yaml"
fi

step "Cluster API $CAPI_VERSION"
if ! kubectl --context "kind-$MGMT" get providers -A 2>/dev/null | grep -q cluster-api; then
  CLUSTER_TOPOLOGY=true EXP_MACHINE_POOL=true clusterctl init --kubeconfig-context "kind-$MGMT" \
    --core "cluster-api:$CAPI_VERSION" --bootstrap "kubeadm:$CAPI_VERSION" \
    --control-plane "kubeadm:$CAPI_VERSION" --infrastructure "docker:$CAPI_VERSION" --wait-providers
fi
# The "quick-start" ClusterClass: render the development flavor and keep everything except the Cluster itself.
# (clusterctl leaves the ClusterClass out of its output once it exists.)
if ! kubectl --context "kind-$MGMT" get clusterclass quick-start >/dev/null 2>&1; then
  clusterctl generate cluster tmpl --kubeconfig-context "kind-$MGMT" --flavor development \
    --kubernetes-version "$WL_K8S_VERSION" > "$TMP/dev.yaml"
  python3 - "$TMP/dev.yaml" > "$TMP/clusterclass.yaml" <<'PY'
import re, sys
docs = open(sys.argv[1]).read().split("\n---\n")
print("\n---\n".join(d for d in docs if not re.search(r"^kind: Cluster$", d, re.M)))
PY
  kubectl --context "kind-$MGMT" apply -f "$TMP/clusterclass.yaml"
fi

step "Cluster API Add-on Provider for Helm $CAAPH_VERSION (CNIs chosen by users)"
# The quick-start ClusterClass installs no CNI: users pick Calico or Cilium, and their version, in the console,
# and this provider installs the chart. (hack/cni-offer.sh offers fixed versions with ClusterResourceSets instead.)
if ! kubectl --context "kind-$MGMT" get providers -A 2>/dev/null | grep -q addon-helm; then
  clusterctl init --kubeconfig-context "kind-$MGMT" --addon "helm:$CAAPH_VERSION" --wait-providers
fi

step "ServiceAccount for the hub"
kubectl --context "kind-$MGMT" apply -f deploy/spoke-rbac.yaml
TOKEN=""
for _ in $(seq 1 30); do
  TOKEN=$(kubectl --context "kind-$MGMT" -n capi-dashboard get secret capi-dashboard-manager-token -o jsonpath='{.data.token}' 2>/dev/null | base64 -d)
  [[ -n "$TOKEN" ]] && break; sleep 1
done
CA=$(kubectl --context "kind-$MGMT" -n capi-dashboard get secret capi-dashboard-manager-token -o jsonpath='{.data.ca\.crt}' | base64 -d)

step "register in the hub $HUB"
# Written directly as a registration Secret of the hub (the hub's API requires a signed-in admin).
# The hub replaces this long-lived token by short-lived ones within a minute (token rotation).
HK="kubectl --context kind-$HUB -n capi-dashboard"
if $HK get secret "mgmt-$MGMT" >/dev/null 2>&1; then
  echo "already registered"
else
  python3 -c 'import json,sys,datetime; print(json.dumps({"name":sys.argv[1],"env":sys.argv[4],"source":"token","server":"https://"+sys.argv[1]+"-control-plane:6443","caData":sys.argv[2],"token":sys.argv[3],"added":datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}))' \
    "$MGMT" "$CA" "$TOKEN" "$ENV" > "$TMP/config.json"
  $HK create secret generic "mgmt-$MGMT" --from-file=config="$TMP/config.json"
  $HK label secret "mgmt-$MGMT" capi-dashboard.io/secret-type=management-cluster
  # From the hub pod, the management cluster API is reached through the kind Docker network.
  $HK rollout restart deploy/capi-dashboard >/dev/null
  $HK rollout status deploy/capi-dashboard --timeout=120s
  echo "registered"
fi
