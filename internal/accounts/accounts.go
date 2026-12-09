package accounts

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"capi-dashboard/internal/core"
)

// Roles, from the weakest to the strongest (see internal/server/auth.go). The role of an account is its
// default on every environment; "admin" makes it a hub administrator.
const (
	RoleNone     = "none"
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"

	// BootstrapUser is the admin account created on first start, with a random password.
	BootstrapUser = "admin"

	minPassword = 8
	maxPassword = 72 // bcrypt limit
	bcryptCost  = 12

	// Brute-force protection: after maxFailures wrong passwords for an account within failWindow,
	// the account refuses sign-ins until the window ends.
	maxFailures = 10
	failWindow  = 15 * time.Minute
)

var validUsername = regexp.MustCompile(`^[a-z0-9][a-z0-9._@-]{0,62}$`)

// Level orders the roles: none (or empty) 0, viewer 1, operator 2, admin 3, unknown -1.
func Level(role string) int {
	switch role {
	case RoleNone, "":
		return 0
	case RoleViewer:
		return 1
	case RoleOperator:
		return 2
	case RoleAdmin:
		return 3
	}
	return -1
}

var validEnv = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// User is a stored account.
type User struct {
	Username string `json:"username"`
	Hash     string `json:"hash"` // bcrypt
	Role     string `json:"role"` // admin (hub administrator) | operator | viewer | none: default on every environment
	// Envs overrides the role on some environments, e.g. {"dev": "admin", "prd": "none"} ("" = no environment).
	Envs     map[string]string `json:"envs,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
	// Temporary: the password was generated or set by an admin; the user is asked to change it.
	Temporary bool `json:"temporary,omitempty"`
	// Generation is bumped when the password changes or the account is disabled: older sessions become invalid.
	Generation      int    `json:"generation"`
	Created         string `json:"created,omitempty"`
	PasswordChanged string `json:"passwordChanged,omitempty"`
	LastLogin       string `json:"lastLogin,omitempty"`
}

// View is a user as shown in the UI (never the hash).
type View struct {
	Username        string            `json:"username"`
	Role            string            `json:"role"`
	Envs            map[string]string `json:"envs"`
	Disabled        bool              `json:"disabled"`
	Temporary       bool              `json:"temporary"`
	Created         string            `json:"created,omitempty"`
	PasswordChanged string            `json:"passwordChanged,omitempty"`
	LastLogin       string            `json:"lastLogin,omitempty"`
}

func (u *User) view() View {
	envs := map[string]string{}
	for k, v := range u.Envs {
		envs[k] = v
	}
	return View{Username: u.Username, Role: u.Role, Envs: envs, Disabled: u.Disabled, Temporary: u.Temporary,
		Created: u.Created, PasswordChanged: u.PasswordChanged, LastLogin: u.LastLogin}
}

type failure struct {
	count int
	first time.Time
}

// Manager authenticates users and manages the accounts. The accounts are loaded at start and every change
// is written through to the store (one hub replica).
type Manager struct {
	store Store
	ttl   time.Duration
	key   []byte
	now   func() time.Time

	mu    sync.Mutex
	users map[string]*User
	fails map[string]*failure
}

// Bootstrap is returned by New when the initial admin account was just created.
type Bootstrap struct {
	Password string // the generated password
	Hint     string // how an operator reads it
}

// New loads the accounts. With no account at all, it creates the "admin" account with a random password,
// stored apart (Secret capi-dashboard-initial-admin) so the operator can read it.
func New(ctx context.Context, store Store, ttl time.Duration) (*Manager, *Bootstrap, error) {
	key, err := store.SessionKey(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("session key: %w", err)
	}
	users, err := store.LoadUsers(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("accounts: %w", err)
	}
	m := &Manager{store: store, ttl: ttl, key: key, now: time.Now, users: map[string]*User{}, fails: map[string]*failure{}}
	for i := range users {
		u := users[i]
		m.users[u.Username] = &u
	}
	if len(m.users) > 0 {
		return m, nil, nil
	}
	pw := GeneratePassword()
	hash, err := hashPassword(pw)
	if err != nil {
		return nil, nil, err
	}
	now := m.stamp()
	m.users[BootstrapUser] = &User{Username: BootstrapUser, Hash: hash, Role: RoleAdmin, Temporary: true, Created: now, PasswordChanged: now}
	if err := store.SetInitialPassword(ctx, pw); err != nil {
		return nil, nil, fmt.Errorf("initial admin password: %w", err)
	}
	if err := m.save(ctx); err != nil {
		return nil, nil, err
	}
	return m, &Bootstrap{Password: pw, Hint: store.InitialPasswordHint()}, nil
}

func (m *Manager) stamp() string { return m.now().UTC().Format(time.RFC3339) }

// TTL is the session lifetime.
func (m *Manager) TTL() time.Duration { return m.ttl }

// Describe tells where the accounts are stored.
func (m *Manager) Describe() string { return m.store.Describe() }

// HasInitialPassword: the generated admin password was not changed yet (shown on the sign-in page).
func (m *Manager) HasInitialPassword(ctx context.Context) bool {
	return m.store.HasInitialPassword(ctx)
}

func (m *Manager) InitialPasswordHint() string { return m.store.InitialPasswordHint() }

// save writes all the accounts (called with m.mu held, or before m is shared).
func (m *Manager) save(ctx context.Context) error {
	list := make([]User, 0, len(m.users))
	for _, u := range m.users {
		list = append(list, *u)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Username < list[j].Username })
	return m.store.SaveUsers(ctx, list)
}

// ---------------- passwords ----------------

// GeneratePassword returns a random 20-character password (letters and digits, ~119 bits).
func GeneratePassword() string {
	const chars = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 20)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(chars))))
		b[i] = chars[n.Int64()]
	}
	return string(b)
}

func checkPassword(p string) error {
	switch {
	case len(p) < minPassword:
		return core.BadRequest("The password must have at least %d characters", minPassword)
	case len(p) > maxPassword:
		return core.BadRequest("The password must have at most %d bytes", maxPassword)
	}
	return nil
}

func hashPassword(p string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(p), bcryptCost)
	return string(b), err
}

// dummyHash makes a sign-in with an unknown user take as long as with a known one.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("capi-console-dummy-password"), bcryptCost)

// ---------------- sign-in ----------------

var errInvalid = &core.HTTPError{Code: http.StatusUnauthorized, Msg: "Invalid username or password"}

// Login checks a username and password, and returns the session token of the user.
func (m *Manager) Login(ctx context.Context, username, password string) (string, *User, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	m.mu.Lock()
	if f := m.fails[username]; f != nil && f.count >= maxFailures && m.now().Sub(f.first) < failWindow {
		wait := failWindow - m.now().Sub(f.first)
		m.mu.Unlock()
		return "", nil, &core.HTTPError{Code: http.StatusTooManyRequests,
			Msg: fmt.Sprintf("Too many failed sign-ins for this account: try again in %d minute(s)", int(wait.Minutes())+1)}
	}
	u := m.users[username]
	hash := dummyHash
	var snapshot User
	if u != nil {
		snapshot = *u
		hash = []byte(u.Hash)
	}
	m.mu.Unlock()

	// bcrypt outside the lock: it is slow on purpose.
	ok := bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil && u != nil && !snapshot.Disabled

	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok {
		f := m.fails[username]
		if f == nil || m.now().Sub(f.first) >= failWindow {
			f = &failure{first: m.now()}
			m.fails[username] = f
		}
		f.count++
		return "", nil, errInvalid
	}
	delete(m.fails, username)
	if u = m.users[username]; u == nil {
		return "", nil, errInvalid
	}
	u.LastLogin = m.stamp()
	if err := m.save(ctx); err != nil {
		return "", nil, err
	}
	c := *u
	return m.sign(&c), &c, nil
}

// ---------------- sessions ----------------

type claims struct {
	User       string `json:"u"`
	Generation int    `json:"g"`
	Expires    int64  `json:"e"`
}

// sign returns "<payload>.<hmac>", both base64url.
func (m *Manager) sign(u *User) string {
	p, _ := json.Marshal(claims{User: u.Username, Generation: u.Generation, Expires: m.now().Add(m.ttl).Unix()})
	payload := base64.RawURLEncoding.EncodeToString(p)
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.mac(payload))
}

func (m *Manager) mac(payload string) []byte {
	h := hmac.New(sha256.New, m.key)
	h.Write([]byte("capi-console-session:" + payload))
	return h.Sum(nil)
}

// Session returns the (current) account of a session token, or nil when the token is invalid, expired,
// or the account was disabled, deleted or its password changed since.
func (m *Manager) Session(token string) *User {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok {
		return nil
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, m.mac(payload)) {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil
	}
	var c claims
	if json.Unmarshal(raw, &c) != nil || m.now().Unix() >= c.Expires {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[c.User]
	if u == nil || u.Disabled || u.Generation != c.Generation {
		return nil
	}
	out := *u
	return &out
}

// ---------------- other signed values ----------------

// Seal signs v (JSON) with the session key, valid for ttl: "<payload>.<hmac>". purpose separates the uses (a
// value sealed for one purpose never opens for another, nor as a session of a built-in account).
func (m *Manager) Seal(purpose string, v any, ttl time.Duration) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	p, _ := json.Marshal(struct {
		V json.RawMessage `json:"v"`
		E int64           `json:"e"`
	}{body, m.now().Add(ttl).Unix()})
	payload := base64.RawURLEncoding.EncodeToString(p)
	return payload + "." + base64.RawURLEncoding.EncodeToString(m.purposeMAC(purpose, payload)), nil
}

// Open checks a value sealed for purpose and decodes it into v. False when invalid or expired.
func (m *Manager) Open(purpose, token string, v any) bool {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, m.purposeMAC(purpose, payload)) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return false
	}
	var c struct {
		V json.RawMessage `json:"v"`
		E int64           `json:"e"`
	}
	if json.Unmarshal(raw, &c) != nil || m.now().Unix() >= c.E {
		return false
	}
	return json.Unmarshal(c.V, v) == nil
}

func (m *Manager) purposeMAC(purpose, payload string) []byte {
	h := hmac.New(sha256.New, m.key)
	h.Write([]byte("capi-console-sealed/" + purpose + ":" + payload))
	return h.Sum(nil)
}

// ---------------- own account ----------------

// ChangePassword changes the password of the signed-in user (current password required) and returns a new
// session token: other sessions of the user end. Changing the bootstrap admin's password deletes the
// initial password Secret.
func (m *Manager) ChangePassword(ctx context.Context, username, current, next string) (string, error) {
	if err := checkPassword(next); err != nil {
		return "", err
	}
	if current == next {
		return "", core.BadRequest("The new password must differ from the current one")
	}
	m.mu.Lock()
	u := m.users[username]
	if u == nil {
		m.mu.Unlock()
		return "", errInvalid
	}
	hash := u.Hash
	m.mu.Unlock()
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(current)) != nil {
		return "", &core.HTTPError{Code: http.StatusForbidden, Msg: "The current password is incorrect"}
	}
	newHash, err := hashPassword(next)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if u = m.users[username]; u == nil {
		return "", errInvalid
	}
	u.Hash, u.Temporary, u.PasswordChanged = newHash, false, m.stamp()
	u.Generation++
	if err := m.save(ctx); err != nil {
		return "", err
	}
	if username == BootstrapUser {
		_ = m.store.DeleteInitialPassword(ctx)
	}
	c := *u
	return m.sign(&c), nil
}

// ---------------- administration ----------------

func (m *Manager) List() []View {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]View, 0, len(m.users))
	for _, u := range m.users {
		out = append(out, u.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func checkRole(r string) error {
	if r == "" || Level(r) < 0 {
		return core.BadRequest("Unknown role %q (admin, operator, viewer or none)", r)
	}
	return nil
}

// checkEnvs validates per-environment roles (an environment cannot make someone a hub administrator: "admin"
// there only covers that environment's clusters).
func checkEnvs(envs map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for env, role := range envs {
		env = strings.ToLower(strings.TrimSpace(env))
		if env != "" && !validEnv.MatchString(env) {
			return nil, core.BadRequest("Invalid environment %q", env)
		}
		if err := checkRole(role); err != nil {
			return nil, err
		}
		out[env] = role
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// Create adds an account. An empty password generates one; it is returned once, and is temporary.
func (m *Manager) Create(ctx context.Context, username, role string, envs map[string]string, password string) (View, string, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !validUsername.MatchString(username) {
		return View{}, "", core.BadRequest("Invalid username: lowercase letters, digits and . _ @ - (max 63)")
	}
	if err := checkRole(role); err != nil {
		return View{}, "", err
	}
	envs, err := checkEnvs(envs)
	if err != nil {
		return View{}, "", err
	}
	generated := ""
	if password == "" {
		password = GeneratePassword()
		generated = password
	} else if err := checkPassword(password); err != nil {
		return View{}, "", err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return View{}, "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.users[username] != nil {
		return View{}, "", &core.HTTPError{Code: http.StatusConflict, Msg: "User " + username + " already exists"}
	}
	now := m.stamp()
	u := &User{Username: username, Hash: hash, Role: role, Envs: envs, Temporary: true, Created: now, PasswordChanged: now}
	m.users[username] = u
	if err := m.save(ctx); err != nil {
		delete(m.users, username)
		return View{}, "", err
	}
	return u.view(), generated, nil
}

// enabledAdmins counts the admins that can sign in, after applying change to a copy of user name.
func (m *Manager) enabledAdminsAfter(name string, change func(*User) bool) int {
	n := 0
	for _, u := range m.users {
		c := *u
		keep := true
		if u.Username == name {
			keep = change(&c)
		}
		if keep && c.Role == RoleAdmin && !c.Disabled {
			n++
		}
	}
	return n
}

var errLastAdmin = &core.HTTPError{Code: http.StatusConflict, Msg: "At least one enabled admin account must remain"}

// Update changes the role, the per-environment roles and/or the disabled flag of an account.
// Disabling ends its sessions.
func (m *Manager) Update(ctx context.Context, actor, username string, role *string, envs *map[string]string, disabled *bool) (View, error) {
	if role != nil {
		if err := checkRole(*role); err != nil {
			return View{}, err
		}
	}
	var newEnvs map[string]string
	if envs != nil {
		var err error
		if newEnvs, err = checkEnvs(*envs); err != nil {
			return View{}, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[username]
	if u == nil {
		return View{}, core.ErrNotFound
	}
	if disabled != nil && *disabled && username == actor {
		return View{}, core.BadRequest("You cannot disable your own account")
	}
	apply := func(c *User) bool {
		if role != nil {
			c.Role = *role
		}
		if envs != nil {
			c.Envs = newEnvs
		}
		if disabled != nil {
			c.Disabled = *disabled
		}
		return true
	}
	if m.enabledAdminsAfter(username, apply) == 0 {
		return View{}, errLastAdmin
	}
	before := *u
	apply(u)
	if disabled != nil && *disabled && !before.Disabled {
		u.Generation++
	}
	if err := m.save(ctx); err != nil {
		*u = before
		return View{}, err
	}
	return u.view(), nil
}

// ResetPassword sets a new temporary password (generated when empty, then returned once) and ends the
// account's sessions.
func (m *Manager) ResetPassword(ctx context.Context, username, password string) (string, error) {
	generated := ""
	if password == "" {
		password = GeneratePassword()
		generated = password
	} else if err := checkPassword(password); err != nil {
		return "", err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[username]
	if u == nil {
		return "", core.ErrNotFound
	}
	before := *u
	u.Hash, u.Temporary, u.PasswordChanged = hash, true, m.stamp()
	u.Generation++
	delete(m.fails, username)
	if err := m.save(ctx); err != nil {
		*u = before
		return "", err
	}
	return generated, nil
}

// Delete removes an account (not your own, not the last admin).
func (m *Manager) Delete(ctx context.Context, actor, username string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[username]
	if u == nil {
		return core.ErrNotFound
	}
	if username == actor {
		return core.BadRequest("You cannot delete your own account")
	}
	if m.enabledAdminsAfter(username, func(*User) bool { return false }) == 0 {
		return errLastAdmin
	}
	delete(m.users, username)
	if err := m.save(ctx); err != nil {
		m.users[username] = u
		return err
	}
	if username == BootstrapUser {
		_ = m.store.DeleteInitialPassword(ctx)
	}
	return nil
}
