#!/usr/bin/env bash
# Offers network plugins (CNI) on a management cluster: the CAPI Console lets users pick one when they create a
# cluster (or install one later on a cluster that has none). Cluster API standard: one ClusterResourceSet per
# CNI, labelled capi-dashboard.io/addon=cni, with its manifest in a ConfigMap. A Cluster labelled cni=<name>
# gets the CNI installed by Cluster API, once (strategy ApplyOnce).
#
#   hack/cni-offer.sh <kube-context> [namespace]     (namespace of the clusters, default "default":
#                                                      a ClusterResourceSet only applies to its own namespace)
#
# Offered here: Calico (default, pod CIDR 192.168.0.0/16) and Cilium (IPAM "kubernetes": any pod CIDR).
# Flannel is not offered: it needs the "bridge" CNI plugin, which the CAPD node images (kindest/node) lack.
set -euo pipefail
CTX=${1:?usage: $0 <kube-context> [namespace]}
NS=${2:-default}
CALICO_VERSION=${CALICO_VERSION:-v3.33.1}
CILIUM_VERSION=${CILIUM_VERSION:-1.20.5}
CACHE=${LAB_DIR:-$HOME/.capi-lab}/cni
mkdir -p "$CACHE"
K=(kubectl --context "$CTX")

# Manifests, downloaded / rendered once.
[ -s "$CACHE/calico-$CALICO_VERSION.yaml" ] ||
  curl -sfL -o "$CACHE/calico-$CALICO_VERSION.yaml" "https://raw.githubusercontent.com/projectcalico/calico/$CALICO_VERSION/manifests/calico.yaml"
if [ ! -s "$CACHE/cilium-$CILIUM_VERSION.yaml" ]; then
  helm repo add cilium https://helm.cilium.io >/dev/null 2>&1 || true
  helm repo update cilium >/dev/null
  # IPAM "kubernetes": pods get addresses from the node's podCIDR (any cluster pod CIDR works). Hubble off: its
  # TLS certificates would be generated once here and shared by every cluster.
  helm template cilium cilium/cilium --version "$CILIUM_VERSION" --namespace kube-system \
    --set ipam.mode=kubernetes --set operator.replicas=1 --set hubble.enabled=false > "$CACHE/cilium-$CILIUM_VERSION.yaml"
fi

offer() { # <name> <display name> <manifest> <description> <pod CIDR or ""> <default true|false>
  local name=$1 display=$2 file=$3 desc=$4 cidr=$5 def=$6
  # Server-side apply: the manifests are too big for the last-applied annotation of a client-side apply.
  "${K[@]}" -n "$NS" create configmap "cni-$name" --from-file="$name.yaml=$file" --dry-run=client -o yaml |
    "${K[@]}" apply --server-side --force-conflicts -f - >/dev/null
  "${K[@]}" apply --server-side --force-conflicts -f - >/dev/null <<YAML
apiVersion: addons.cluster.x-k8s.io/v1beta2
kind: ClusterResourceSet
metadata:
  name: cni-$name
  namespace: $NS
  labels: { capi-dashboard.io/addon: cni }
  annotations:
    capi-dashboard.io/display-name: "$display"
    capi-dashboard.io/description: "$desc"
    capi-dashboard.io/pod-cidr: "$cidr"
    capi-dashboard.io/default: "$def"
spec:
  strategy: ApplyOnce
  clusterSelector:
    matchLabels: { cni: $name }
  resources:
    - { kind: ConfigMap, name: cni-$name }
YAML
  echo "  $display → label cni=$name"
}

echo "CNIs offered on $CTX (namespace $NS):"
offer calico "Calico $CALICO_VERSION" "$CACHE/calico-$CALICO_VERSION.yaml" \
  "Calico: routing and network policies. Pod CIDR 192.168.0.0/16." "192.168.0.0/16" true
offer cilium "Cilium $CILIUM_VERSION" "$CACHE/cilium-$CILIUM_VERSION.yaml" \
  "Cilium (eBPF): network policies up to layer 7. Works with any pod CIDR." "" false
