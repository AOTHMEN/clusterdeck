#!/usr/bin/env bash
# Unregisters a management cluster from the hub, deletes the CAPD workload clusters it created, then the
# management kind cluster itself.   Usage: hack/mgmt-remove.sh <name>
set -euo pipefail
MGMT=${1:?usage: $0 <management-cluster-name>}
HUB=${HUB:-capi-hub}

if kind get clusters | grep -qx "$HUB"; then
  # Unregister: delete the hub's registration Secret, then restart the hub so it drops the connection.
  if kubectl --context "kind-$HUB" -n capi-dashboard delete secret "mgmt-$MGMT" 2>/dev/null; then
    kubectl --context "kind-$HUB" -n capi-dashboard rollout restart deploy/capi-dashboard >/dev/null
  fi
fi
# Workload clusters created by CAPD are Docker containers: delete the ones this management cluster owns.
for c in $(kubectl --context "kind-$MGMT" get clusters.cluster.x-k8s.io -A -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
  echo "workload cluster: $c"
  kind delete cluster --name "$c"
done
kind delete cluster --name "$MGMT"
