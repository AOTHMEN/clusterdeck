BIN := bin/capi-dashboard
IMG ?= capi-dashboard:latest
KIND_CLUSTER ?= capi-hub
# Always deploy to the hub cluster, never to whatever the current kubectl context is.
KUBECTL := kubectl --context kind-$(KIND_CLUSTER)
# Authentication of the hub: local (built-in accounts, deploy/hub.yaml) or proxy (oauth2-proxy + SSO, deploy/hub-sso.yaml).
AUTH ?= local
export AUTH

.PHONY: build run demo test vet image kind-load deploy lab-up lab-down mgmt-add mgmt-remove hub-up lab-users

build:
	go build -o $(BIN) .

run: build
	./$(BIN)

demo: build
	DEMO=1 ./$(BIN)

vet:
	go vet ./...

test:
	go test ./...

image:
	docker build -t $(IMG) .

kind-load: image
	kind load docker-image $(IMG) --name $(KIND_CLUSTER)

deploy: kind-load
ifeq ($(AUTH),proxy)
	$(KUBECTL) apply -f deploy/hub-sso.yaml
	$(KUBECTL) -n capi-dashboard create configmap capi-dashboard-oauth2-proxy-templates \
		--from-file=deploy/oauth2-proxy-templates --dry-run=client -o yaml | $(KUBECTL) apply -f -
else ifeq ($(AUTH),local)
	$(KUBECTL) apply -f deploy/hub.yaml
else
	$(error AUTH must be local or proxy)
endif
	$(KUBECTL) -n capi-dashboard rollout restart deploy/capi-dashboard
	$(KUBECTL) -n capi-dashboard rollout status deploy/capi-dashboard --timeout=120s

# Full local lab from scratch: hub cluster + CAPI management cluster + dashboard + registration.
lab-up:
	./hack/lab-up.sh

# Deletes the lab (hub, management and CAPD workload clusters).
lab-down:
	./hack/lab-down.sh

# Adds / removes one CAPI management cluster of the lab:  make mgmt-add NAME=capi-mgmt-prd
mgmt-add:
	@test -n "$(NAME)" || (echo "usage: make mgmt-add NAME=<name>"; exit 1)
	./hack/mgmt-add.sh $(NAME)

mgmt-remove:
	@test -n "$(NAME)" || (echo "usage: make mgmt-remove NAME=<name>"; exit 1)
	./hack/mgmt-remove.sh $(NAME)

# Hub only (kind + cert-manager + Traefik + Dex + dashboard behind oauth2-proxy at https://capi.localhost).
hub-up:
	./hack/hub-up.sh

# Lab users and their passwords.
lab-users:
ifeq ($(AUTH),local)
	@printf 'admin: '; $(KUBECTL) -n capi-dashboard get secret capi-dashboard-initial-admin -o jsonpath='{.data.password}' 2>/dev/null | base64 -d && echo || \
	  echo '(initial password already changed: sign in with yours, or ask an admin to reset it)'
	@echo 'Sign in with Dex:'
	@$(KUBECTL) -n capi-dashboard get secret capi-lab-users -o go-template='{{range $$k, $$v := .data}}  {{$$k}}@capi.lab: {{$$v | base64decode}}{{"\n"}}{{end}}' 2>/dev/null || true
	@echo 'Sign in with Dex, corporate directory (LDAP):'
	@$(KUBECTL) -n ldap get secret ldap-users -o go-template='{{range $$k, $$v := .data}}{{if ne $$k "LDAP_ADMIN_PASSWORD"}}{{if ne $$k "LDAP_BIND_PASSWORD"}}  {{slice $$k 14}}: {{$$v | base64decode}}{{"\n"}}{{end}}{{end}}{{end}}' 2>/dev/null || true
else
	@$(KUBECTL) -n capi-dashboard get secret capi-lab-users -o go-template='{{range $$k, $$v := .data}}{{$$k}}@capi.lab: {{$$v | base64decode}}{{"\n"}}{{end}}'
endif
