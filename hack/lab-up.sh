#!/usr/bin/env bash
# Builds the local lab from scratch (idempotent):
#   - kind cluster "capi-hub": the CAPI Console (hub) behind oauth2-proxy + Dex, at https://capi.localhost (hack/hub-up.sh)
#   - one or more CAPI management clusters (hack/mgmt-add.sh), registered in the hub
# Requirements: docker, kind, kubectl, clusterctl, python3.
# Default: capi-mgmt-dev, capi-mgmt-recette, capi-mgmt-prd.  MGMTS="capi-mgmt-dev" make lab-up creates only one.
set -euo pipefail
cd "$(dirname "$0")/.."
HUB=${HUB:-capi-hub}
MGMTS=${MGMTS:-capi-mgmt-dev capi-mgmt-recette capi-mgmt-prd}

for bin in docker kind kubectl clusterctl helm htpasswd openssl python3; do
  command -v "$bin" >/dev/null || { echo "missing: $bin"; exit 1; }
done
docker info >/dev/null 2>&1 || { echo "Docker is not running"; exit 1; }

HUB="$HUB" ./hack/hub-up.sh

for m in $MGMTS; do HUB="$HUB" ./hack/mgmt-add.sh "$m"; done

printf '\n\033[1;36m==> Done\033[0m\n'
cat <<MSG
Management clusters: $MGMTS
Dashboard (hub)    : https://capi.localhost   (users: make lab-users)
Add / remove one   : make mgmt-add NAME=<name>  /  make mgmt-remove NAME=<name>
Delete everything  : make lab-down
MSG
