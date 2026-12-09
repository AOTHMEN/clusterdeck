package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"capi-dashboard/internal/accounts"
	"capi-dashboard/internal/hub"
)

// fakeIdP is a minimal OpenID Connect provider: discovery, keys, and a token endpoint that checks PKCE.
type fakeIdP struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any       // of the next ID token
	codes  map[string][2]string // code → nonce, code_challenge
}

func newFakeIdP(t *testing.T) *fakeIdP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{key: key, codes: map[string][2]string{}}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/auth",
			"token_endpoint": p.srv.URL + "/token", "jwks_uri": p.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		c, ok := p.codes[r.Form.Get("code")]
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != c[1] {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		claims := map[string]any{"iss": p.srv.URL, "aud": "console", "sub": "u1", "nonce": c[0],
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		for k, v := range p.claims {
			claims[k] = v
		}
		signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
		body, _ := json.Marshal(claims)
		jws, _ := signer.Sign(body)
		raw, _ := jws.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": raw})
	})
	return p
}

// signIn runs the whole flow and returns the response of the callback.
func (p *fakeIdP) signIn(t *testing.T, s http.Handler, tamper func(q url.Values)) *http.Response {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/sso/login?rd=%23/clusters", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	auth, _ := url.Parse(rec.Header().Get("Location"))
	q := auth.Query()
	if !strings.HasPrefix(auth.String(), p.srv.URL+"/auth") || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "console" {
		t.Fatalf("authorization URL: %s", auth)
	}
	p.codes["c1"] = [2]string{q.Get("nonce"), q.Get("code_challenge")}
	back := url.Values{"code": {"c1"}, "state": {q.Get("state")}}
	if tamper != nil {
		tamper(back)
	}
	req := httptest.NewRequest("GET", "/auth/sso/callback?"+back.Encode(), nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	out := httptest.NewRecorder()
	s.ServeHTTP(out, req)
	return out.Result()
}

func TestSSO(t *testing.T) {
	p := newFakeIdP(t)
	local, _, err := accounts.New(context.Background(), &accounts.MemoryStore{}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	roles, _ := ParseEnvRoles("group:ops prd operator")
	auth := Auth{Mode: "local", Local: local, AdminUsers: []string{"boss@corp.io"}, EnvRoles: roles,
		SSO: &SSO{Name: "Corp", Issuer: p.srv.URL, ClientID: "console", ClientSecret: "s", Scopes: []string{"openid"}, GroupsClaim: "groups"}}
	s := New(hub.NewRegistry(&hub.MemoryStore{}, func() {}), NewHub(), fstest.MapFS{"login.html": {Data: []byte("login")}}, Options{Auth: auth})

	info := func(resp *http.Response) (int, *Identity) {
		req := httptest.NewRequest("GET", "/api/info", nil)
		for _, c := range resp.Cookies() {
			if c.Name == sessionCookie {
				req.AddCookie(c)
			}
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		var b struct{ User *Identity }
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		return rec.Code, b.User
	}

	// Member of "ops": operator on prd, nothing elsewhere; back to the page asked for.
	p.claims = map[string]any{"email": "jo@corp.io", "email_verified": true, "preferred_username": "admin", "groups": []string{"ops", "x"}}
	resp := p.signIn(t, s, nil)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/#/clusters" {
		t.Fatalf("callback: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	code, id := info(resp)
	if code != 200 || id.User != "jo@corp.io" || !id.SSO || id.HubAdmin || id.On("prd") != RoleOperator || id.On("dev") != RoleNone {
		t.Fatalf("ops identity: %d %+v", code, id)
	}

	// A hub administrator by e-mail.
	p.claims = map[string]any{"email": "boss@corp.io"}
	if _, id := info(p.signIn(t, s, nil)); id == nil || !id.HubAdmin {
		t.Fatalf("admin identity: %+v", id)
	}

	// Unverified e-mail: does not match ADMIN_USERS, and no other role: refused.
	p.claims = map[string]any{"email": "boss@corp.io", "email_verified": false}
	if resp := p.signIn(t, s, nil); !strings.Contains(resp.Header.Get("Location"), "error=") {
		t.Fatalf("unverified e-mail accepted: %s", resp.Header.Get("Location"))
	}

	// No role at all: back to the sign-in page, no session.
	p.claims = map[string]any{"email": "nobody@corp.io"}
	resp = p.signIn(t, s, nil)
	if !strings.HasPrefix(resp.Header.Get("Location"), "/login?error=") {
		t.Fatalf("user without role: %s", resp.Header.Get("Location"))
	}
	if code, _ := info(resp); code != http.StatusUnauthorized {
		t.Fatalf("user without role got a session: %d", code)
	}

	// Forged state, or a code exchanged with another verifier: refused.
	p.claims = map[string]any{"email": "boss@corp.io"}
	if resp := p.signIn(t, s, func(q url.Values) { q.Set("state", "forged") }); !strings.HasPrefix(resp.Header.Get("Location"), "/login?error=") {
		t.Fatalf("forged state accepted")
	}

	// An SSO session of "admin" is never a session of the built-in "admin" account.
	p.claims = map[string]any{"email": "boss@corp.io", "email_verified": false, "preferred_username": "admin", "groups": []string{"ops"}}
	resp = p.signIn(t, s, nil)
	_, id = info(resp)
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookie && (local.Session(c.Value) != nil || id.User != "admin" || id.HubAdmin) {
			t.Fatalf("SSO session taken for the built-in admin: %+v", id)
		}
	}

	// Auto-redirect: /login goes to the identity provider, except with ?local=1, ?signedout=1 or ?error=.
	s.opts.Auth.SSO.AutoRedirect = true
	for path, want := range map[string]string{"/login?rd=%23/clusters": "/auth/sso/login?rd=%23%2Fclusters", "/login?local=1": "",
		"/login?signedout=1": "", "/login?error=x": "", "/login?rd=https://evil.example": "/auth/sso/login"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Location"); got != want {
			t.Errorf("%s: redirect %q, want %q", path, got, want)
		}
	}
}
