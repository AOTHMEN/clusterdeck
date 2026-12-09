package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Spec is a registered management cluster, as persisted by the hub.
type Spec struct {
	Name   string `json:"name"`
	Source string `json:"source"` // "token" | "kubeconfig" | "in-cluster" | "demo"
	// Env is the environment of the management cluster (dev, recette, prd…): access rights are given per environment.
	Env string `json:"env,omitempty"`
	// Source "kubeconfig": a context of the hub's local kubeconfig (no secret stored).
	Context string `json:"context,omitempty"`
	// Source "token": API server URL, CA bundle (PEM) and bearer token of a ServiceAccount.
	Server   string `json:"server,omitempty"`
	CAData   string `json:"caData,omitempty"`
	Token    string `json:"token,omitempty"`
	Insecure bool   `json:"insecure,omitempty"`
	Added    string `json:"added,omitempty"`
	// Token rotation: expiry of the current (short-lived) token, last rotation, last rotation error.
	TokenExpiry   string `json:"tokenExpiry,omitempty"`
	TokenRotated  string `json:"tokenRotated,omitempty"`
	RotationError string `json:"rotationError,omitempty"`
}

// Store persists the registered management clusters.
type Store interface {
	List() ([]Spec, error)
	Put(Spec) error
	Delete(name string) error
	Describe() string
}

// ---------------- file store (hub running on a machine) ----------------

// FileStore keeps registrations in a JSON file readable only by the owner (it contains tokens).
type FileStore struct {
	mu   sync.Mutex
	Path string
}

func DefaultFilePath() string {
	if p := os.Getenv("CAPI_DASHBOARD_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".capi-dashboard", "management-clusters.json")
}

func (f *FileStore) Describe() string { return "file " + f.Path }

func (f *FileStore) List() ([]Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.read()
}

func (f *FileStore) read() ([]Spec, error) {
	b, err := os.ReadFile(f.Path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var specs []Spec
	if err := json.Unmarshal(b, &specs); err != nil {
		return nil, fmt.Errorf("%s: %w", f.Path, err)
	}
	return specs, nil
}

func (f *FileStore) write(specs []Spec) error {
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	b, err := json.MarshalIndent(specs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
		return err
	}
	tmp := f.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}

func (f *FileStore) Put(s Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	specs, err := f.read()
	if err != nil {
		return err
	}
	out := []Spec{s}
	for _, x := range specs {
		if x.Name != s.Name {
			out = append(out, x)
		}
	}
	return f.write(out)
}

func (f *FileStore) Delete(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	specs, err := f.read()
	if err != nil {
		return err
	}
	out := []Spec{}
	for _, x := range specs {
		if x.Name != name {
			out = append(out, x)
		}
	}
	return f.write(out)
}

// ---------------- Secret store (hub running in a pod, like Argo CD) ----------------

const (
	secretLabel  = "capi-dashboard.io/secret-type"
	secretType   = "management-cluster"
	secretPrefix = "mgmt-"
)

// SecretStore keeps each registration in a Secret of the hub's namespace.
type SecretStore struct {
	Client    kubernetes.Interface
	Namespace string
}

func (s *SecretStore) Describe() string { return "secrets in namespace " + s.Namespace }

func (s *SecretStore) List() ([]Spec, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := s.Client.CoreV1().Secrets(s.Namespace).List(ctx, metav1.ListOptions{LabelSelector: secretLabel + "=" + secretType})
	if err != nil {
		return nil, err
	}
	var out []Spec
	for _, sec := range list.Items {
		var spec Spec
		if err := json.Unmarshal(sec.Data["config"], &spec); err != nil {
			continue
		}
		out = append(out, spec)
	}
	return out, nil
}

func (s *SecretStore) Put(spec Spec) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretPrefix + spec.Name, Namespace: s.Namespace, Labels: map[string]string{secretLabel: secretType}},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"config": b},
	}
	_, err = s.Client.CoreV1().Secrets(s.Namespace).Create(ctx, sec, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = s.Client.CoreV1().Secrets(s.Namespace).Update(ctx, sec, metav1.UpdateOptions{})
	}
	return err
}

func (s *SecretStore) Delete(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := s.Client.CoreV1().Secrets(s.Namespace).Delete(ctx, secretPrefix+name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// ---------------- memory store (demo) ----------------

type MemoryStore struct {
	mu    sync.Mutex
	specs map[string]Spec
}

func (m *MemoryStore) Describe() string { return "memory (demo, not persisted)" }
func (m *MemoryStore) List() ([]Spec, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Spec
	for _, s := range m.specs {
		out = append(out, s)
	}
	return out, nil
}
func (m *MemoryStore) Put(s Spec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.specs == nil {
		m.specs = map[string]Spec{}
	}
	m.specs[s.Name] = s
	return nil
}
func (m *MemoryStore) Delete(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.specs, name)
	return nil
}
