#!/usr/bin/env bash
# Deletes the local lab: every management cluster registered in the hub (with its CAPD workload clusters),
# then the hub. Other kind clusters on this machine are not touched.
set -euo pipefail
cd "$(dirname "$0")/.."
HUB=${HUB:-capi-hub}
MGMTS=${MGMTS:-}
if [[ -z "$MGMTS" ]]; then
  # The management clusters are the ones registered in the hub (Secrets mgmt-<name>).
  MGMTS=$(kubectl --context "kind-$HUB" -n capi-dashboard get secrets -l capi-dashboard.io/secret-type=management-cluster \
    -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | tr ' ' '\n' | sed 's/^mgmt-//')
fi
for m in $MGMTS; do
  kind get clusters | grep -qx "$m" && HUB="$HUB" ./hack/mgmt-remove.sh "$m"
done
kind delete cluster --name "$HUB"
