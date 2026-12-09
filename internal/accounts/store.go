// Package accounts implements the built-in ("local") authentication of the CAPI Console: user accounts with
// bcrypt password hashes, signed session cookies and an initial admin account, like Argo CD's local users.
// It needs no identity provider: use it to start, and switch to AUTH_MODE=proxy (oauth2-proxy + your SSO)
// when a directory is available.
package accounts

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Store persists the accounts, the session signing key and the initial admin password.
type Store interface {
	LoadUsers(ctx context.Context) ([]User, error)
	SaveUsers(ctx context.Context, users []User) error
	// SessionKey returns the key that signs session cookies, created on first use (so sessions survive restarts).
	SessionKey(ctx context.Context) ([]byte, error)
	SetInitialPassword(ctx context.Context, password string) error
	DeleteInitialPassword(ctx context.Context) error
	HasInitialPassword(ctx context.Context) bool
	// InitialPasswordHint tells an operator where to read the initial admin password.
	InitialPasswordHint() string
	Describe() string
}

func randomKey() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

// ---------------- Kubernetes Secrets (hub running in a pod) ----------------

// Names of the Secrets kept in the hub's namespace.
const (
	UsersSecret        = "capi-dashboard-users"         // key users.json: the accounts (bcrypt hashes)
	SessionSecret      = "capi-dashboard-session"       // key key: HMAC key of the session cookies
	InitialAdminSecret = "capi-dashboard-initial-admin" // key password: deleted once the admin changed it
)

type SecretStore struct {
	Client    kubernetes.Interface
	Namespace string
}

func (s *SecretStore) Describe() string { return "Secret " + s.Namespace + "/" + UsersSecret }

func (s *SecretStore) InitialPasswordHint() string {
	return fmt.Sprintf("kubectl -n %s get secret %s -o jsonpath='{.data.password}' | base64 -d", s.Namespace, InitialAdminSecret)
}

func (s *SecretStore) secret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace,
			Labels: map[string]string{"app.kubernetes.io/part-of": "capi-dashboard", "capi-dashboard.io/secret-type": "auth"}},
		Type: corev1.SecretTypeOpaque, Data: data,
	}
}

func (s *SecretStore) LoadUsers(ctx context.Context) ([]User, error) {
	sec, err := s.Client.CoreV1().Secrets(s.Namespace).Get(ctx, UsersSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var users []User
	if b := sec.Data["users.json"]; len(b) > 0 {
		if err := json.Unmarshal(b, &users); err != nil {
			return nil, fmt.Errorf("secret %s: %w", UsersSecret, err)
		}
	}
	return users, nil
}

func (s *SecretStore) SaveUsers(ctx context.Context, users []User) error {
	b, err := json.MarshalIndent(users, "", "  ")
	if err != nil {
		return err
	}
	return s.put(ctx, UsersSecret, map[string][]byte{"users.json": b})
}

func (s *SecretStore) put(ctx context.Context, name string, data map[string][]byte) error {
	api := s.Client.CoreV1().Secrets(s.Namespace)
	cur, err := api.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, s.secret(name, data), metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	cur.Data = data
	_, err = api.Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

func (s *SecretStore) SessionKey(ctx context.Context) ([]byte, error) {
	api := s.Client.CoreV1().Secrets(s.Namespace)
	sec, err := api.Get(ctx, SessionSecret, metav1.GetOptions{})
	if err == nil && len(sec.Data["key"]) >= 32 {
		return sec.Data["key"], nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	key := randomKey()
	if err := s.put(ctx, SessionSecret, map[string][]byte{"key": key}); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *SecretStore) SetInitialPassword(ctx context.Context, password string) error {
	return s.put(ctx, InitialAdminSecret, map[string][]byte{"password": []byte(password)})
}

func (s *SecretStore) DeleteInitialPassword(ctx context.Context) error {
	err := s.Client.CoreV1().Secrets(s.Namespace).Delete(ctx, InitialAdminSecret, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *SecretStore) HasInitialPassword(ctx context.Context) bool {
	_, err := s.Client.CoreV1().Secrets(s.Namespace).Get(ctx, InitialAdminSecret, metav1.GetOptions{})
	return err == nil
}

// ---------------- files (hub running on a machine) ----------------

// FileStore keeps everything in a directory readable only by the owner.
type FileStore struct {
	Dir string
}

func (f *FileStore) path(name string) string { return filepath.Join(f.Dir, name) }
func (f *FileStore) Describe() string        { return "file " + f.path("users.json") }
func (f *FileStore) InitialPasswordHint() string {
	return "cat " + f.path("initial-admin-password")
}

func (f *FileStore) write(name string, b []byte) error {
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return err
	}
	tmp := f.path(name + ".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path(name))
}

func (f *FileStore) LoadUsers(context.Context) ([]User, error) {
	b, err := os.ReadFile(f.path("users.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var users []User
	if err := json.Unmarshal(b, &users); err != nil {
		return nil, fmt.Errorf("%s: %w", f.path("users.json"), err)
	}
	return users, nil
}

func (f *FileStore) SaveUsers(_ context.Context, users []User) error {
	b, err := json.MarshalIndent(users, "", "  ")
	if err != nil {
		return err
	}
	return f.write("users.json", b)
}

func (f *FileStore) SessionKey(context.Context) ([]byte, error) {
	if b, err := os.ReadFile(f.path("session.key")); err == nil && len(b) >= 32 {
		return b, nil
	}
	key := randomKey()
	return key, f.write("session.key", key)
}

func (f *FileStore) SetInitialPassword(_ context.Context, password string) error {
	return f.write("initial-admin-password", []byte(password+"\n"))
}

func (f *FileStore) DeleteInitialPassword(context.Context) error {
	err := os.Remove(f.path("initial-admin-password"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (f *FileStore) HasInitialPassword(context.Context) bool {
	_, err := os.Stat(f.path("initial-admin-password"))
	return err == nil
}

// ---------------- memory (demo mode, tests) ----------------

type MemoryStore struct {
	mu      sync.Mutex
	users   []User
	key     []byte
	initial string
}

func (m *MemoryStore) Describe() string            { return "memory" }
func (m *MemoryStore) InitialPasswordHint() string { return "see the hub log" }

func (m *MemoryStore) LoadUsers(context.Context) ([]User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]User(nil), m.users...), nil
}

func (m *MemoryStore) SaveUsers(_ context.Context, users []User) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users = append([]User(nil), users...)
	return nil
}

func (m *MemoryStore) SessionKey(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.key == nil {
		m.key = randomKey()
	}
	return m.key, nil
}

func (m *MemoryStore) SetInitialPassword(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initial = p
	return nil
}

func (m *MemoryStore) DeleteInitialPassword(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initial = ""
	return nil
}

func (m *MemoryStore) HasInitialPassword(context.Context) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initial != ""
}

// InitialPassword returns the generated admin password (demo mode prints it).
func (m *MemoryStore) InitialPassword() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.initial
}
