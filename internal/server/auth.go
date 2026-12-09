package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"capi-dashboard/internal/accounts"
	"capi-dashboard/internal/core"
)

// Roles, from the weakest to the strongest. They apply per environment (the "env" of a management cluster):
//
//	none    : the management clusters of the environment are hidden
//	viewer  : read only
//	operator: + scale, upgrade, pause / resume clusters
//	admin   : + create and delete clusters, download kubeconfigs, rotate the hub's token
//
// A hub administrator (role admin of the account in local mode, ADMIN_USERS / ADMIN_GROUPS in proxy mode) is
// admin on every environment, and also manages the users and the registered management clusters.
const (
	RoleNone     = accounts.RoleNone
	RoleViewer   = accounts.RoleViewer
	RoleOperator = accounts.RoleOperator
	RoleAdmin    = accounts.RoleAdmin
)

// Auth configures who may use the UI.
//
// Mode "none": no authentication, everyone is admin (local use: the server only listens on 127.0.0.1).
// Mode "local": built-in accounts (user name + password, roles stored with the account), sign-in page served
// by the dashboard itself: nothing else to install. See internal/accounts. Optionally, a "Sign in with SSO"
// button too (OpenID Connect, see sso.go): directory users then get their roles from ADMIN_*, VIEWER_* and
// ENV_ROLES, like in proxy mode.
// Mode "proxy": the identity comes from an authenticating reverse proxy (oauth2-proxy) through the
// X-Forwarded-Email / -User / -Preferred-Username / -Groups headers. ONLY safe when the dashboard cannot be
// reached without the proxy: run oauth2-proxy as a sidecar and listen on 127.0.0.1 (see deploy/hub-sso.yaml).
type Auth struct {
	Mode         string
	AdminUsers   []string // hub administrators: e-mails or user names (case-insensitive)
	AdminGroups  []string
	ViewerUsers  []string // viewers of every environment. With ViewerGroups and EnvRoles empty: every user
	ViewerGroups []string
	EnvRoles     []EnvRole // per-environment roles of users and groups (proxy mode)
	LogoutURL    string
	Local        *accounts.Manager // mode "local"
	SSO          *SSO              // mode "local": optional "Sign in with SSO" (OpenID Connect)
}

// EnvRole gives a role on an environment ("*": every environment) to a user or a group (proxy mode).
type EnvRole struct {
	Subject string // e-mail / user name, or "group:<name>"
	Env     string
	Role    string
}

// ParseEnvRoles reads ENV_ROLES: one "<subject> <env> <role>" per line ("#" comments), e.g.
//
//	group:team-dev   dev      admin
//	group:ops        *        operator
//	jane@corp.io     prd      viewer
func ParseEnvRoles(v string) ([]EnvRole, error) {
	var out []EnvRole
	for i, line := range strings.Split(v, "\n") {
		if j := strings.Index(line, "#"); j >= 0 {
			line = line[:j]
		}
		f := strings.Fields(strings.ReplaceAll(line, ",", " "))
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return nil, fmt.Errorf("ENV_ROLES line %d: expected \"<user or group:name> <env or *> <role>\", got %q", i+1, strings.TrimSpace(line))
		}
		role := strings.ToLower(f[2])
		if role == RoleNone || accounts.Level(role) < 0 {
			return nil, fmt.Errorf("ENV_ROLES line %d: unknown role %q (viewer, operator or admin)", i+1, f[2])
		}
		out = append(out, EnvRole{Subject: f[0], Env: strings.ToLower(f[1]), Role: role})
	}
	return out, nil
}

// Identity of the user behind a request.
type Identity struct {
	User   string   `json:"user"`
	Email  string   `json:"email,omitempty"`
	Groups []string `json:"groups"`
	// Role is shown in the UI: "admin" for a hub administrator, else the default role on the environments.
	Role string `json:"role"`
	// HubAdmin: every right, including users and the registration of management clusters.
	HubAdmin bool `json:"hubAdmin"`
	// Default is the role on the environments not listed in Envs.
	Default string            `json:"default"`
	Envs    map[string]string `json:"envs"`
	// Temporary: local account whose password was generated or set by an admin (the UI asks to change it).
	Temporary bool `json:"temporary,omitempty"`
	// SSO: signed in through the built-in single sign-on of local mode (no password in the console).
	SSO bool `json:"sso,omitempty"`
}

// On returns the role of the user on an environment ("" = management clusters with no environment).
func (id *Identity) On(env string) string {
	if id.HubAdmin {
		return RoleAdmin
	}
	if r, ok := id.Envs[env]; ok {
		return r
	}
	if id.Default == "" {
		return RoleNone
	}
	return id.Default
}

// Can tells whether the user has at least role on env.
func (id *Identity) Can(env, role string) bool {
	return accounts.Level(id.On(env)) >= accounts.Level(role)
}

// CanAnywhere tells whether the user has at least role on some environment.
func (id *Identity) CanAnywhere(role string) bool {
	if id.HubAdmin || accounts.Level(id.Default) >= accounts.Level(role) {
		return true
	}
	for _, r := range id.Envs {
		if accounts.Level(r) >= accounts.Level(role) {
			return true
		}
	}
	return false
}

func newIdentity(user string) *Identity {
	return &Identity{User: user, Groups: []string{}, Envs: map[string]string{}, Default: RoleNone}
}

type ctxKey struct{}

func identityOf(r *http.Request) *Identity {
	if id, ok := r.Context().Value(ctxKey{}).(*Identity); ok {
		return id
	}
	return newIdentity("anonymous")
}

func (id *Identity) finish() {
	id.Role = id.Default
	if id.HubAdmin {
		id.Role, id.Default = RoleAdmin, RoleAdmin
	}
}

// identify returns the identity of the request, or an HTTP error (401: not authenticated, 403: no role).
func (a Auth) identify(r *http.Request) (*Identity, error) {
	switch a.Mode {
	case "local":
		if u := a.session(r); u != nil {
			id := newIdentity(u.Username)
			id.Temporary = u.Temporary
			id.HubAdmin = u.Role == RoleAdmin
			id.Default = u.Role
			for env, role := range u.Envs {
				id.Envs[env] = role
			}
			id.finish()
			return id, nil
		}
		if c := a.ssoSession(r); c != nil {
			return a.external(c.User, c.Email, c.Groups, true)
		}
		return nil, &core.HTTPError{Code: http.StatusUnauthorized, Msg: "Not signed in"}
	case "proxy":
	default:
		id := newIdentity("local")
		id.HubAdmin = true
		id.finish()
		return id, nil
	}
	email := strings.TrimSpace(r.Header.Get("X-Forwarded-Email"))
	// Readable name first: X-Forwarded-User is often an opaque subject ID (Dex, Entra ID).
	user := firstNonEmpty(strings.TrimSpace(r.Header.Get("X-Forwarded-Preferred-Username")), email, strings.TrimSpace(r.Header.Get("X-Forwarded-User")))
	var groups []string
	for _, g := range strings.Split(r.Header.Get("X-Forwarded-Groups"), ",") {
		if g = strings.TrimSpace(g); g != "" {
			groups = append(groups, g)
		}
	}
	if user == "" {
		return nil, &core.HTTPError{Code: http.StatusUnauthorized, Msg: "Not authenticated"}
	}
	return a.external(user, email, groups, false)
}

// external computes the roles of a user authenticated by the company directory (oauth2-proxy headers, or the
// built-in single sign-on of local mode) from ADMIN_*, VIEWER_* and ENV_ROLES.
//
// With oauth2-proxy (sso false), when VIEWER_* and ENV_ROLES are all empty every user is a viewer: the proxy
// already chose who may sign in. With the built-in single sign-on (sso true) nobody gets a role by default:
// anyone with an account in the directory can complete the sign-in.
func (a Auth) external(user, email string, groups []string, sso bool) (*Identity, error) {
	id := newIdentity(user)
	id.Email, id.SSO = email, sso
	id.Groups = append(id.Groups, groups...)
	id.HubAdmin = a.matches(id, a.AdminUsers, a.AdminGroups)
	open := !sso && len(a.ViewerUsers) == 0 && len(a.ViewerGroups) == 0 && len(a.EnvRoles) == 0
	if open || a.matches(id, a.ViewerUsers, a.ViewerGroups) {
		id.Default = RoleViewer
	}
	// Per-environment roles: the strongest matching line wins ("*" raises the default role).
	for _, g := range a.EnvRoles {
		if !a.subjectMatches(id, g.Subject) {
			continue
		}
		if g.Env == "*" {
			if accounts.Level(g.Role) > accounts.Level(id.Default) {
				id.Default = g.Role
			}
			continue
		}
		if accounts.Level(g.Role) > accounts.Level(id.Envs[g.Env]) {
			id.Envs[g.Env] = g.Role
		}
	}
	// Roles of directory users only add up: an environment line never lowers the default ("*") role.
	for env, role := range id.Envs {
		if accounts.Level(role) < accounts.Level(id.Default) {
			id.Envs[env] = id.Default
		}
	}
	id.finish()
	if !id.CanAnywhere(RoleViewer) {
		return nil, &core.HTTPError{Code: http.StatusForbidden, Msg: "User " + id.User + " has no role in the CAPI Console (ask an administrator)"}
	}
	return id, nil
}

func (a Auth) subjectMatches(id *Identity, subject string) bool {
	if g, ok := strings.CutPrefix(subject, "group:"); ok {
		return a.matches(id, nil, []string{g})
	}
	return a.matches(id, []string{subject}, nil)
}

func (a Auth) matches(id *Identity, users, groups []string) bool {
	for _, u := range users {
		if strings.EqualFold(u, id.User) || (id.Email != "" && strings.EqualFold(u, id.Email)) {
			return true
		}
	}
	for _, g := range groups {
		for _, ug := range id.Groups {
			if strings.EqualFold(g, ug) {
				return true
			}
		}
	}
	return false
}

func withIdentity(r *http.Request, id *Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, id))
}

// requireHubAdmin refuses the request unless the user is a hub administrator and the UI is not read-only.
func (s *Server) requireHubAdmin(r *http.Request) error {
	if s.opts.ReadOnly {
		return &core.HTTPError{Code: 403, Msg: "The UI is read-only (READ_ONLY=1)"}
	}
	if id := identityOf(r); !id.HubAdmin {
		return &core.HTTPError{Code: 403, Msg: "Only hub administrators can do this"}
	}
	return nil
}

// requireOn checks the role of the user on the environment of a management cluster. Without any role there,
// the management cluster does not exist for the user (404).
func (s *Server) requireOn(r *http.Request, name, env, role string) error {
	id := identityOf(r)
	if !id.Can(env, RoleViewer) {
		return &core.HTTPError{Code: 404, Msg: fmt.Sprintf("Management cluster %q not found", name)}
	}
	if role != RoleViewer && s.opts.ReadOnly {
		return &core.HTTPError{Code: 403, Msg: "The UI is read-only (READ_ONLY=1)"}
	}
	if !id.Can(env, role) {
		return &core.HTTPError{Code: 403, Msg: fmt.Sprintf("Your role on %s (%s) does not allow this: %s required", envLabel(env), id.On(env), role)}
	}
	return nil
}

func envLabel(env string) string {
	if env == "" {
		return "management clusters without environment"
	}
	return "environment " + env
}

// SplitList parses a comma-separated environment variable.
func SplitList(v string) []string {
	out := []string{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
