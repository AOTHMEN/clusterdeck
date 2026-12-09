package server

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"capi-dashboard/internal/accounts"
	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

// Built-in accounts (AUTH_MODE=local): sign-in page, session cookie, own password, user administration.

const sessionCookie = "capi_session"

func (a Auth) session(r *http.Request) *accounts.User {
	if a.Local == nil {
		return nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	return a.Local.Session(c.Value)
}

// secureRequest: the browser reached us over HTTPS (directly, or through a TLS-terminating Ingress).
func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: secureRequest(r),
		SameSite: http.SameSiteLaxMode, MaxAge: int(s.opts.Auth.Local.TTL() / time.Second)})
}

func clearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: secureRequest(r),
		SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// clientIP is for the audit log only (X-Forwarded-For can be forged, it is never used for decisions).
func clientIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(strings.Split(f, ",")[0])
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// servePublic handles the requests allowed without a session in local mode. It returns true when it answered.
func (s *Server) servePublic(w http.ResponseWriter, r *http.Request) bool {
	a := s.opts.Auth
	switch {
	case r.Method == http.MethodGet && (r.URL.Path == "/login" || r.URL.Path == "/login.html"):
		if a.session(r) != nil || a.ssoSession(r) != nil {
			http.Redirect(w, r, "/", http.StatusFound)
			return true
		}
		// Straight to the identity provider, except: built-in accounts asked for (?local=1), just signed out
		// (else the provider's session would sign the user in again at once), or an error to show.
		if q := r.URL.Query(); a.SSO != nil && a.SSO.AutoRedirect && q.Get("local") == "" && q.Get("signedout") == "" && q.Get("error") == "" {
			to := ssoStart
			if rd := q.Get("rd"); consoleRoute.MatchString(rd) {
				to += "?rd=" + url.QueryEscape(rd)
			}
			http.Redirect(w, r, to, http.StatusFound)
			return true
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFileFS(w, r, s.static, "login.html")
		return true

	case r.Method == http.MethodGet && r.URL.Path == "/api/login-info":
		info := map[string]any{"authMode": "local", "initialAdmin": a.Local.HasInitialPassword(r.Context())}
		if info["initialAdmin"] == true {
			info["initialAdminUser"] = accounts.BootstrapUser
			info["initialAdminHint"] = a.Local.InitialPasswordHint()
		}
		if a.SSO != nil {
			info["sso"] = map[string]string{"name": a.SSO.Name}
		}
		info["sessionTTL"] = a.Local.TTL().String()
		s.json(func(*http.Request) (any, error) { return info, nil })(w, r)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/api/login":
		s.json(func(r *http.Request) (any, error) {
			var b struct{ Username, Password string }
			if err := decode(r, &b); err != nil {
				return nil, err
			}
			token, u, err := a.Local.Login(r.Context(), b.Username, b.Password)
			if err != nil {
				s.record(r, nil, audit.Entry{User: b.Username, Source: "local", Action: "Sign-in", Result: audit.Denied, Message: err.Error()})
				return nil, err
			}
			s.record(r, nil, audit.Entry{User: u.Username, Source: "local", Role: u.Role, Action: "Sign-in"})
			s.setSession(w, r, token)
			return map[string]any{"user": u.Username, "role": u.Role, "temporary": u.Temporary}, nil
		})(w, r)
		return true

	case a.SSO != nil && r.Method == http.MethodGet && r.URL.Path == ssoStart:
		s.ssoStartHandler(w, r)
		return true

	case a.SSO != nil && r.Method == http.MethodGet && r.URL.Path == ssoCallback:
		s.ssoCallbackHandler(w, r)
		return true

	case r.Method == http.MethodPost && r.URL.Path == "/api/logout":
		if u := a.session(r); u != nil {
			s.record(r, nil, audit.Entry{User: u.Username, Source: "local", Action: "Sign-out"})
		} else if c := a.ssoSession(r); c != nil {
			s.record(r, nil, audit.Entry{User: c.User, Source: "sso", Action: "Sign-out"})
		}
		clearSession(w, r)
		s.json(func(*http.Request) (any, error) { return core.Result{Message: "Signed out"}, nil })(w, r)
		return true
	}
	return false
}

// localRoutes registers the account routes (local mode only).
func (s *Server) localRoutes() {
	m, local := s.mux, s.opts.Auth.Local

	// Any signed-in user: change their own password. The session is renewed (others end).
	m.HandleFunc("POST /api/account/password", func(w http.ResponseWriter, r *http.Request) {
		s.json(func(r *http.Request) (any, error) {
			var b struct{ Current, New string }
			if err := decode(r, &b); err != nil {
				return nil, err
			}
			id := identityOf(r)
			if id.SSO {
				return nil, core.BadRequest("Your password is managed by your company directory, not by the CAPI Console")
			}
			token, err := local.ChangePassword(r.Context(), id.User, b.Current, b.New)
			if err != nil {
				s.record(r, id, audit.Entry{Action: "Change own password", Result: audit.Error, Message: err.Error()})
				return nil, err
			}
			s.record(r, id, audit.Entry{Action: "Change own password"})
			s.setSession(w, r, token)
			return core.Result{Message: "Password changed"}, nil
		})(w, r)
	})

	// Admins: user administration. Not subject to READ_ONLY (which is about the clusters).
	m.HandleFunc("GET /api/users", s.userAdmin(false, func(r *http.Request) (any, error) { return local.List(), nil }))
	m.HandleFunc("POST /api/users", s.userAdmin(true, func(r *http.Request) (any, error) {
		var b struct {
			Username, Role, Password string
			Envs                     map[string]string
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		noteAudit(r, "user %s, role %s%s", b.Username, b.Role, envRolesNote(b.Envs))
		v, generated, err := local.Create(r.Context(), b.Username, b.Role, b.Envs, b.Password)
		if err != nil {
			return nil, err
		}
		return map[string]any{"user": v, "password": generated, "message": "User " + v.Username + " created"}, nil
	}))
	m.HandleFunc("PATCH /api/users/{u}", s.userAdmin(true, func(r *http.Request) (any, error) {
		var b struct {
			Role     *string            `json:"role"`
			Envs     *map[string]string `json:"envs"`
			Disabled *bool              `json:"disabled"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		var parts []string
		if b.Role != nil {
			parts = append(parts, "role "+*b.Role)
		}
		if b.Envs != nil {
			parts = append(parts, strings.TrimPrefix(envRolesNote(*b.Envs), ", "))
		}
		if b.Disabled != nil {
			parts = append(parts, map[bool]string{true: "disabled", false: "enabled"}[*b.Disabled])
		}
		noteAudit(r, "user %s: %s", r.PathValue("u"), strings.Join(parts, ", "))
		return local.Update(r.Context(), actor(identityOf(r)), r.PathValue("u"), b.Role, b.Envs, b.Disabled)
	}))
	m.HandleFunc("POST /api/users/{u}/password", s.userAdmin(true, func(r *http.Request) (any, error) {
		var b struct{ Password string }
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		generated, err := local.ResetPassword(r.Context(), r.PathValue("u"), b.Password)
		if err != nil {
			return nil, err
		}
		return map[string]any{"password": generated, "message": "Password of " + r.PathValue("u") + " reset"}, nil
	}))
	m.HandleFunc("DELETE /api/users/{u}", s.userAdmin(true, func(r *http.Request) (any, error) {
		if err := local.Delete(r.Context(), actor(identityOf(r)), r.PathValue("u")); err != nil {
			return nil, err
		}
		return core.Result{Message: "User " + r.PathValue("u") + " deleted"}, nil
	}))
}

// userAdmin: admins only; changes are written to the audit log.
func (s *Server) userAdmin(change bool, fn func(*http.Request) (any, error)) http.HandlerFunc {
	return s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		r, n := withNote(r)
		if !id.HubAdmin {
			err := &core.HTTPError{Code: http.StatusForbidden, Msg: "Only hub administrators manage users"}
			if change {
				s.recordChange(r, id, n, id.Role, "", err, nil)
			}
			return nil, err
		}
		out, err := fn(r)
		if change {
			s.recordChange(r, id, n, id.Role, "", err, out)
		}
		return out, err
	})
}

// actor names the user for the "not yourself" checks of the user administration: a directory user is never
// one of the built-in accounts, even with the same name.
func actor(id *Identity) string {
	if id.SSO {
		return "sso:" + id.User
	}
	return id.User
}
