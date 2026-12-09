#!/usr/bin/env bash
# Hub cluster of the local lab, exposed like in a company:
#   - kind cluster "capi-hub" with ports 80/443 of this machine mapped to the ingress controller
#   - cert-manager + a local CA (ClusterIssuer "capi-lab-ca")
#   - Traefik (Ingress controller)
#   - the CAPI Console at https://capi.localhost, with:
#       AUTH=local (default): built-in accounts, user "admin" with a generated password, plus
#                             "Sign in with Dex" (the console's own single sign-on)
#       AUTH=proxy          : oauth2-proxy in front of the console, signing in with Dex only
#   - an OpenLDAP directory (image built from hack/ldap: users alice, bob, carol, dave and groups team-dev, ops,
#     capi-admins), standing for a company's Active Directory / LDAP
#   - Dex, the OIDC provider of the lab, standing for ADFS / Keycloak / Entra ID: it signs users in against the
#     LDAP directory, and also has two static accounts (admin@capi.lab and viewer@capi.lab)
# Idempotent. Secrets (OIDC client, cookie, user passwords) are generated once and kept in the cluster.
set -euo pipefail
cd "$(dirname "$0")/.."
HUB=${HUB:-capi-hub}
AUTH=${AUTH:-local}
case "$AUTH" in local|proxy) ;; *) echo "AUTH must be local or proxy" >&2; exit 1 ;; esac
K="kubectl --context kind-$HUB"
LAB_DIR=${LAB_DIR:-$HOME/.capi-lab}
mkdir -p "$LAB_DIR"
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT
step() { printf '\n\033[1;36m==> [hub] %s\033[0m\n' "$*"; }
rand() { openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c "${1:-24}"; }

step "kind cluster $HUB (ports 80/443 → ingress)"
if kind get clusters | grep -qx "$HUB" && ! docker port "$HUB-control-plane" 30443/tcp >/dev/null 2>&1; then
  echo "The existing $HUB cluster has no 80/443 port mapping (created before the Ingress setup)."
  echo "Delete it first (its registrations are recreated by make lab-up):  kind delete cluster --name $HUB"
  exit 1
fi
if ! kind get clusters | grep -qx "$HUB"; then
  cat > "$TMP/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraPortMappings:
      # Traefik NodePorts, published on this machine.
      - { containerPort: 30080, hostPort: 80, listenAddress: "127.0.0.1" }
      - { containerPort: 30443, hostPort: 443, listenAddress: "127.0.0.1" }
YAML
  kind create cluster --name "$HUB" --config "$TMP/kind.yaml"
fi

step "cert-manager + local CA"
helm repo add jetstack https://charts.jetstack.io >/dev/null 2>&1 || true
helm repo add traefik https://traefik.github.io/charts >/dev/null 2>&1 || true
helm repo add dex https://charts.dexidp.io >/dev/null 2>&1 || true
helm repo update >/dev/null
helm upgrade --install cert-manager jetstack/cert-manager --kube-context "kind-$HUB" -n cert-manager --create-namespace \
  --version v1.21.3 --set crds.enabled=true --wait
$K apply -f - <<'YAML'
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: { name: selfsigned }
spec: { selfSigned: {} }
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: { name: capi-lab-ca, namespace: cert-manager }
spec:
  isCA: true
  commonName: CAPI lab CA
  secretName: capi-lab-ca
  duration: 87600h # 10 years
  privateKey: { algorithm: ECDSA, size: 256 }
  issuerRef: { name: selfsigned, kind: ClusterIssuer }
---
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: { name: capi-lab-ca }
spec: { ca: { secretName: capi-lab-ca } }
YAML
$K -n cert-manager wait --for=condition=Ready certificate/capi-lab-ca --timeout=60s
$K -n cert-manager get secret capi-lab-ca -o jsonpath='{.data.ca\.crt}' | base64 -d > "$LAB_DIR/ca.crt"

step "Traefik (Ingress controller)"
helm upgrade --install traefik traefik/traefik --kube-context "kind-$HUB" -n traefik --create-namespace --version 43.1.0 --wait \
  --set service.spec.type=NodePort \
  --set ports.web.nodePort=30080 --set ports.websecure.nodePort=30443 \
  --set ports.web.http.redirections.entryPoint.to=websecure \
  --set ports.web.http.redirections.entryPoint.scheme=https \
  --set ports.web.http.redirections.entryPoint.permanent=true

$K create namespace capi-dashboard --dry-run=client -o yaml | $K apply -f - >/dev/null
step "secrets (generated once)"
$K create namespace capi-dashboard --dry-run=client -o yaml | $K apply -f -
if ! $K -n capi-dashboard get secret capi-dashboard-oauth2-proxy >/dev/null 2>&1; then
  $K -n capi-dashboard create secret generic capi-dashboard-oauth2-proxy \
    --from-literal=OAUTH2_PROXY_CLIENT_ID=capi-dashboard \
    --from-literal=OAUTH2_PROXY_CLIENT_SECRET="$(rand 32)" \
    --from-literal=OAUTH2_PROXY_COOKIE_SECRET="$(openssl rand -base64 32 | tr -- '+/' '-_')"
fi
if ! $K -n capi-dashboard get secret capi-lab-users >/dev/null 2>&1; then
  $K -n capi-dashboard create secret generic capi-lab-users \
    --from-literal=admin="$(rand 16)" --from-literal=viewer="$(rand 16)"
fi
CLIENT_SECRET=$($K -n capi-dashboard get secret capi-dashboard-oauth2-proxy -o jsonpath='{.data.OAUTH2_PROXY_CLIENT_SECRET}' | base64 -d)
ADMIN_PW=$($K -n capi-dashboard get secret capi-lab-users -o jsonpath='{.data.admin}' | base64 -d)
VIEWER_PW=$($K -n capi-dashboard get secret capi-lab-users -o jsonpath='{.data.viewer}' | base64 -d)

step "OpenLDAP (the lab's company directory)"
$K create namespace ldap --dry-run=client -o yaml | $K apply -f - >/dev/null
if ! $K -n ldap get secret ldap-users >/dev/null 2>&1; then
  $K -n ldap create secret generic ldap-users \
    --from-literal=LDAP_ADMIN_PASSWORD="$(rand 24)" --from-literal=LDAP_BIND_PASSWORD="$(rand 24)" \
    --from-literal=LDAP_PASSWORD_ALICE="$(rand 12)" --from-literal=LDAP_PASSWORD_BOB="$(rand 12)" \
    --from-literal=LDAP_PASSWORD_CAROL="$(rand 12)" --from-literal=LDAP_PASSWORD_DAVE="$(rand 12)"
fi
LDAP_BIND_PW=$($K -n ldap get secret ldap-users -o jsonpath='{.data.LDAP_BIND_PASSWORD}' | base64 -d)
docker build -q -t capi-lab-ldap:latest hack/ldap >/dev/null
kind load docker-image capi-lab-ldap:latest --name "$HUB" >/dev/null
$K apply -f hack/ldap/ldap.yaml >/dev/null
# The directory is seeded at start: restart it to pick up a new image or new users.
$K -n ldap rollout restart deploy/ldap >/dev/null && $K -n ldap rollout status deploy/ldap --timeout=120s
bcrypt() { htpasswd -bnBC 10 "" "$1" | tr -d ':\n' | sed 's/^\$2y/$2a/'; }

step "Dex (OIDC directory of the lab)"
# Login page branded like the dashboard: templates in deploy/dex-theme override Dex's defaults.
$K create namespace dex --dry-run=client -o yaml | $K apply -f - >/dev/null
$K -n dex create configmap dex-theme --from-file=deploy/dex-theme --dry-run=client -o yaml | $K apply -f - >/dev/null
cat > "$TMP/dex.yaml" <<YAML
volumes:
  - { name: theme, configMap: { name: dex-theme } }
volumeMounts:
  - { name: theme, mountPath: /srv/dex/web/templates/header.html, subPath: header.html }
  - { name: theme, mountPath: /srv/dex/web/templates/footer.html, subPath: footer.html }
  - { name: theme, mountPath: /srv/dex/web/templates/password.html, subPath: password.html }
  - { name: theme, mountPath: /srv/dex/web/templates/login.html, subPath: login.html }
config:
  issuer: https://dex.localhost/dex
  frontend: { issuer: CAPI Console, dir: /srv/dex/web }
  storage: { type: kubernetes, config: { inCluster: true } }
  oauth2: { skipApprovalScreen: true }
  enablePasswordDB: true
  # The company directory. For Active Directory: username sAMAccountName, objectClass user / group, and
  # usually ldaps on port 636 (see the README).
  connectors:
    - type: ldap
      id: ldap
      name: Corporate directory (LDAP)
      config:
        host: ldap.ldap.svc.cluster.local:389
        insecureNoSSL: true
        bindDN: cn=dex,ou=services,dc=capi,dc=lab
        bindPW: "$LDAP_BIND_PW"
        usernamePrompt: Username
        userSearch:
          baseDN: ou=people,dc=capi,dc=lab
          filter: "(objectClass=inetOrgPerson)"
          username: uid
          idAttr: uid
          emailAttr: mail
          nameAttr: cn
          preferredUsernameAttr: uid
        groupSearch:
          baseDN: ou=groups,dc=capi,dc=lab
          filter: "(objectClass=groupOfNames)"
          userMatchers: [{ userAttr: DN, groupAttr: member }]
          nameAttr: cn
  staticClients:
    - id: capi-dashboard
      name: CAPI Console
      secret: "$CLIENT_SECRET"
      # oauth2-proxy (AUTH=proxy), and the console's own single sign-on (AUTH=local).
      redirectURIs: ["https://capi.localhost/oauth2/callback", "https://capi.localhost/auth/sso/callback"]
  staticPasswords:
    - email: admin@capi.lab
      username: admin
      userID: 3d2c6c55-0d5c-4b5e-9c47-1a2b3c4d5e01
      hash: "$(bcrypt "$ADMIN_PW")"
    - email: viewer@capi.lab
      username: viewer
      userID: 3d2c6c55-0d5c-4b5e-9c47-1a2b3c4d5e02
      hash: "$(bcrypt "$VIEWER_PW")"
ingress:
  enabled: true
  className: traefik
  annotations: { cert-manager.io/cluster-issuer: capi-lab-ca }
  hosts:
    - host: dex.localhost
      paths: [{ path: /dex, pathType: Prefix }]
  tls:
    - { hosts: [dex.localhost], secretName: dex-tls }
YAML
helm upgrade --install dex dex/dex --kube-context "kind-$HUB" -n dex --create-namespace --version 0.26.0 -f "$TMP/dex.yaml" --wait
# Dex reads its config at start: restart it when the values changed.
$K -n dex rollout restart deploy/dex >/dev/null && $K -n dex rollout status deploy/dex --timeout=120s

if [ "$AUTH" = local ]; then
step "\"Sign in with Dex\" on the console's sign-in page"
# Read by deploy/hub.yaml (optional Secret capi-dashboard-sso). Roles by LDAP group; Dex's static users have no
# groups: roles by e-mail.
$K -n capi-dashboard create secret generic capi-dashboard-sso \
  --from-literal=OIDC_NAME=Dex \
  --from-literal=OIDC_ISSUER=https://dex.localhost/dex \
  --from-literal=OIDC_INTERNAL_URL=http://dex.dex.svc.cluster.local:5556/dex \
  --from-literal=OIDC_REDIRECT_URL=https://capi.localhost/auth/sso/callback \
  --from-literal=OIDC_CLIENT_ID=capi-dashboard \
  --from-literal=OIDC_CLIENT_SECRET="$CLIENT_SECRET" \
  --from-literal=ADMIN_USERS=admin@capi.lab \
  --from-literal=VIEWER_USERS=viewer@capi.lab \
  --from-literal=ADMIN_GROUPS=capi-admins \
  --from-literal=ENV_ROLES=$'group:team-dev dev admin\ngroup:team-dev recette viewer\ngroup:ops * operator' \
  --dry-run=client -o yaml | $K apply -f - >/dev/null
fi

step "CAPI Console ($AUTH authentication + Ingress)"
make deploy KIND_CLUSTER="$HUB" AUTH="$AUTH"
$K -n capi-dashboard wait --for=condition=Ready certificate/capi-dashboard-tls --timeout=60s 2>/dev/null || true

if [ "$AUTH" = proxy ]; then
cat <<MSG

Hub ready: https://capi.localhost (single sign-on through Dex)
  admin  : admin@capi.lab  / $ADMIN_PW
  viewer : viewer@capi.lab / $VIEWER_PW
  (passwords: make lab-users AUTH=proxy)
MSG
else
  INITIAL=""
  for _ in $(seq 1 30); do
    INITIAL=$($K -n capi-dashboard get secret capi-dashboard-initial-admin -o jsonpath='{.data.password}' 2>/dev/null | base64 -d) && [ -n "$INITIAL" ] && break
    sleep 1
  done
cat <<MSG

Hub ready: https://capi.localhost (built-in accounts + "Sign in with Dex")
  built-in : admin / ${INITIAL:-<already changed>}
             (initial password: make lab-users; change it after signing in, then add users in the Users page)
  Dex      : admin@capi.lab  / $ADMIN_PW   (hub admin)
             viewer@capi.lab / $VIEWER_PW   (viewer)
  LDAP     : alice (team-dev: admin on dev, viewer on recette), bob (ops: operator everywhere),
             carol (capi-admins: hub admin), dave (no group: refused)
             passwords: make lab-users
MSG
fi
cat <<MSG
The certificate comes from the lab CA ($LAB_DIR/ca.crt). To trust it on this Mac (no browser warning):
  sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain $LAB_DIR/ca.crt
MSG
