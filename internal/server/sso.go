package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"capi-dashboard/internal/audit"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Built-in single sign-on (AUTH_MODE=local with OIDC_ISSUER): a "Sign in with SSO" button on the sign-in page,
// next to the built-in accounts. The console itself is the OpenID Connect client (authorization code flow with
// PKCE, state and nonce); no oauth2-proxy is needed. The ID token is verified (signature, issuer, audience,
// expiry, nonce), then the user name, e-mail and groups are kept in a signed session cookie. Roles are not
// stored: they are computed at every request from ADMIN_*, VIEWER_* and ENV_ROLES (see Auth.external), so a
// change of these settings applies at once; a change of groups in the directory applies at the next sign-in.

// SSO configures the identity provider.
type SSO struct {
	Name         string // shown on the button: "Sign in with <Name>"
	Issuer       string // the "iss" of the ID tokens, and the base of the URLs the browser is sent to
	InternalURL  string // optional: base URL the console uses to reach the issuer (e.g. a cluster-internal Service)
	ClientID     string
	ClientSecret string
	RedirectURL  string // optional: https://<console>/auth/sso/callback, derived from the request when empty
	Scopes       []string
	UserClaim    string // optional: claim with the user name (default: email, preferred_username, name, sub)
	GroupsClaim  string // default "groups"
	// AutoRedirect: the sign-in page sends straight to the identity provider (the built-in accounts stay
	// reachable at /login?local=1, e.g. for the break-glass admin).
	AutoRedirect bool
	HTTPClient   *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

const (
	ssoFlowCookie  = "capi_sso_flow"
	ssoFlowTTL     = 10 * time.Minute
	ssoMaxCookie   = 3800 // browsers keep cookies up to ~4 KB
	ssoCallback    = "/auth/sso/callback"
	ssoStart       = "/auth/sso/login"
	sealSSOFlow    = "sso-flow"
	sealSSOSession = "sso-session"
)

// ssoFlow is kept in a short-lived signed cookie between the redirect to the identity provider and its answer.
type ssoFlow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Redirect string `json:"r"`
	Return   string `json:"rd,omitempty"`
}

// ssoClaims is the session of a directory user.
type ssoClaims struct {
	User   string   `json:"u"`
	Email  string   `json:"m,omitempty"`
	Groups []string `json:"g,omitempty"`
}

// ctx carries the HTTP client used to reach the identity provider (custom CA, timeouts).
func (c *SSO) ctx(ctx context.Context) context.Context {
	if c.HTTPClient == nil {
		return ctx
	}
	return oidc.ClientContext(context.WithValue(ctx, oauth2.HTTPClient, c.HTTPClient), c.HTTPClient)
}

// init discovers the identity provider on first use (and again after a failure: it may start after the console).
func (c *SSO) init() (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.provider != nil {
		return c.provider, c.verifier, nil
	}
	issuer := strings.TrimSuffix(c.Issuer, "/")
	base := issuer
	if c.InternalURL != "" {
		base = strings.TrimSuffix(c.InternalURL, "/")
	}
	ctx, cancel := context.WithTimeout(c.ctx(context.Background()), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, nil, err
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("identity provider unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("identity provider discovery: %s", resp.Status)
	}
	var pc oidc.ProviderConfig
	if err := json.NewDecoder(resp.Body).Decode(&pc); err != nil {
		return nil, nil, fmt.Errorf("identity provider discovery: %w", err)
	}
	if strings.TrimSuffix(pc.IssuerURL, "/") != issuer {
		return nil, nil, fmt.Errorf("identity provider discovery: issuer %q, expected %q (OIDC_ISSUER)", pc.IssuerURL, c.Issuer)
	}
	// The browser goes to the public authorization endpoint; the console calls the others through the
	// internal URL.
	if c.InternalURL != "" {
		for _, u := range []*string{&pc.TokenURL, &pc.JWKSURL, &pc.UserInfoURL} {
			if rest, ok := strings.CutPrefix(*u, issuer); ok {
				*u = base + rest
			}
		}
	}
	// Background context: the key set is fetched again later (key rotation), after this request ended.
	c.provider = pc.NewProvider(c.ctx(context.Background()))
	c.verifier = c.provider.Verifier(&oidc.Config{ClientID: c.ClientID})
	log.Printf("auth: single sign-on with %s (%s)", c.Name, issuer)
	return c.provider, c.verifier, nil
}

func (c *SSO) oauth2(p *oidc.Provider, redirect string) *oauth2.Config {
	return &oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: p.Endpoint(),
		RedirectURL: redirect, Scopes: c.Scopes}
}

func randomString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// consoleRoute: where to go after sign-in, only a hash route of the console (no open redirect).
var consoleRoute = regexp.MustCompile(`^#/[\w\-./%]*$`)

// ssoStartHandler sends the browser to the identity provider.
func (s *Server) ssoStartHandler(w http.ResponseWriter, r *http.Request) {
	a := s.opts.Auth
	p, _, err := a.SSO.init()
	if err != nil {
		log.Printf("auth: single sign-on: %v", err)
		loginError(w, r, "Single sign-on is unavailable: the identity provider cannot be reached. Try again, or sign in with an account.")
		return
	}
	redirect := a.SSO.RedirectURL
	if redirect == "" {
		scheme := "http"
		if secureRequest(r) {
			scheme = "https"
		}
		redirect = scheme + "://" + r.Host + ssoCallback
	}
	f := ssoFlow{State: randomString(), Nonce: randomString(), Verifier: oauth2.GenerateVerifier(), Redirect: redirect}
	if rd := r.URL.Query().Get("rd"); consoleRoute.MatchString(rd) {
		f.Return = rd
	}
	sealed, err := a.Local.Seal(sealSSOFlow, f, ssoFlowTTL)
	if err != nil {
		loginError(w, r, "Single sign-on failed: "+err.Error())
		return
	}
	// SameSite Lax: the cookie comes back with the top-level redirect from the identity provider.
	http.SetCookie(w, &http.Cookie{Name: ssoFlowCookie, Value: sealed, Path: "/auth/sso/", HttpOnly: true,
		Secure: secureRequest(r), SameSite: http.SameSiteLaxMode, MaxAge: int(ssoFlowTTL / time.Second)})
	http.Redirect(w, r, a.SSO.oauth2(p, redirect).AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)), http.StatusFound)
}

// ssoCallbackHandler receives the answer of the identity provider, checks it and opens the session.
func (s *Server) ssoCallbackHandler(w http.ResponseWriter, r *http.Request) {
	a := s.opts.Auth
	q := r.URL.Query()
	var f ssoFlow
	c, err := r.Cookie(ssoFlowCookie)
	http.SetCookie(w, &http.Cookie{Name: ssoFlowCookie, Value: "", Path: "/auth/sso/", HttpOnly: true, Secure: secureRequest(r),
		SameSite: http.SameSiteLaxMode, MaxAge: -1})
	switch {
	case q.Get("error") != "":
		msg := firstNonEmpty(q.Get("error_description"), q.Get("error"))
		s.record(r, nil, audit.Entry{User: "?", Source: "sso", Action: "Sign-in", Result: audit.Denied, Message: "identity provider: " + msg})
		loginError(w, r, "The identity provider refused the sign-in: "+msg)
		return
	case err != nil || !a.Local.Open(sealSSOFlow, c.Value, &f):
		loginError(w, r, "The single sign-on took too long or was started in another browser: try again.")
		return
	case subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 || q.Get("code") == "":
		s.record(r, nil, audit.Entry{User: "?", Source: "sso", Action: "Sign-in", Result: audit.Denied, Message: "invalid state"})
		loginError(w, r, "Invalid single sign-on answer: try again.")
		return
	}

	claims, err := a.SSO.exchange(r.Context(), q.Get("code"), f)
	if err != nil {
		s.record(r, nil, audit.Entry{User: "?", Source: "sso", Action: "Sign-in", Result: audit.Error, Message: err.Error()})
		loginError(w, r, "Single sign-on failed: "+err.Error())
		return
	}
	id, err := a.external(claims.User, claims.Email, claims.Groups, true)
	if err != nil {
		s.record(r, nil, audit.Entry{User: claims.User, Source: "sso", Action: "Sign-in", Result: audit.Denied,
			Message: fmt.Sprintf("no role (groups %v)", claims.Groups)})
		loginError(w, r, "Your account "+claims.User+" has no role in the CAPI Console: ask an administrator to give you one.")
		return
	}
	token, err := a.Local.Seal(sealSSOSession, claims, a.Local.TTL())
	if err == nil && len(token) > ssoMaxCookie {
		// Too many groups for a cookie: keep only those the roles refer to.
		claims.Groups = a.referencedGroups(claims.Groups)
		token, err = a.Local.Seal(sealSSOSession, claims, a.Local.TTL())
	}
	if err != nil || len(token) > ssoMaxCookie {
		loginError(w, r, "Single sign-on failed: the session does not fit in a cookie.")
		return
	}
	s.record(r, nil, audit.Entry{User: id.User, Source: "sso", Role: describeRoles(id), Action: "Sign-in"})
	s.setSession(w, r, token)
	http.Redirect(w, r, "/"+f.Return, http.StatusFound)
}

// exchange trades the authorization code for tokens and returns the verified identity.
func (c *SSO) exchange(ctx context.Context, code string, f ssoFlow) (*ssoClaims, error) {
	p, verifier, err := c.init()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c.ctx(ctx), 20*time.Second)
	defer cancel()
	tok, err := c.oauth2(p, f.Redirect).Exchange(ctx, code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return nil, fmt.Errorf("code exchange: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, fmt.Errorf("no ID token in the answer (is the \"openid\" scope granted?)")
	}
	idt, err := verifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid ID token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(f.Nonce)) != 1 {
		return nil, fmt.Errorf("invalid ID token: nonce mismatch")
	}
	var all map[string]any
	if err := idt.Claims(&all); err != nil {
		return nil, err
	}
	str := func(k string) string { v, _ := all[k].(string); return strings.TrimSpace(v) }

	out := &ssoClaims{Email: str("email")}
	// An e-mail address the provider did not verify must not match ADMIN_USERS & co.
	if v, ok := all["email_verified"].(bool); ok && !v {
		out.Email = ""
	}
	if c.UserClaim != "" {
		out.User = str(c.UserClaim)
	} else {
		// E-mail first: it cannot be confused with a built-in account (Dex gives preferred_username "admin").
		out.User = firstNonEmpty(out.Email, str("preferred_username"), str("name"), idt.Subject)
	}
	if out.User == "" {
		return nil, fmt.Errorf("the ID token has no user name (claim %q)", c.UserClaim)
	}
	switch g := all[firstNonEmpty(c.GroupsClaim, "groups")].(type) {
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok && s != "" {
				out.Groups = append(out.Groups, s)
			}
		}
	case string:
		out.Groups = SplitList(g)
	}
	return out, nil
}

// ssoSession returns the directory user of the session cookie, or nil.
func (a Auth) ssoSession(r *http.Request) *ssoClaims {
	if a.SSO == nil || a.Local == nil {
		return nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	var out ssoClaims
	if !a.Local.Open(sealSSOSession, c.Value, &out) || out.User == "" {
		return nil
	}
	return &out
}

// referencedGroups keeps the groups named in ADMIN_GROUPS, VIEWER_GROUPS and ENV_ROLES.
func (a Auth) referencedGroups(groups []string) []string {
	var named []string
	named = append(append(named, a.AdminGroups...), a.ViewerGroups...)
	for _, e := range a.EnvRoles {
		if g, ok := strings.CutPrefix(e.Subject, "group:"); ok {
			named = append(named, g)
		}
	}
	var out []string
	for _, g := range groups {
		for _, n := range named {
			if strings.EqualFold(g, n) {
				out = append(out, g)
				break
			}
		}
	}
	return out
}

func describeRoles(id *Identity) string {
	if id.HubAdmin {
		return "hub admin"
	}
	parts := []string{"default " + id.Default}
	for env, role := range id.Envs {
		parts = append(parts, env+" "+role)
	}
	return strings.Join(parts, ", ")
}

// loginError goes back to the sign-in page with a message.
func loginError(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/login?error="+url.QueryEscape(msg), http.StatusFound)
}
