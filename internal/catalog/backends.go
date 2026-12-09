package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	secretName = "capi-dashboard-addon-catalog"
	dataKey    = "catalog.json"
)

// SecretStore keeps the catalog in the Secret capi-dashboard-addon-catalog of the hub's namespace.
type SecretStore struct {
	Client    kubernetes.Interface
	Namespace string
}

func (s *SecretStore) Describe() string { return "Secret " + s.Namespace + "/" + secretName }

func (s *SecretStore) Load(ctx context.Context) (*Doc, error) {
	sec, err := s.Client.CoreV1().Secrets(s.Namespace).Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	b := sec.Data[dataKey]
	if len(b) == 0 {
		return nil, nil
	}
	var d Doc
	return &d, json.Unmarshal(b, &d)
}

func (s *SecretStore) Save(ctx context.Context, d *Doc) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	secrets := s.Client.CoreV1().Secrets(s.Namespace)
	sec, err := secrets.Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: s.Namespace,
			Labels: map[string]string{"capi-dashboard.io/secret-type": "addon-catalog"}}, Data: map[string][]byte{dataKey: b}}, metav1.CreateOptions{})
		return err
	} else if err != nil {
		return err
	}
	if sec.Data == nil {
		sec.Data = map[string][]byte{}
	}
	sec.Data[dataKey] = b
	_, err = secrets.Update(ctx, sec, metav1.UpdateOptions{})
	return err
}

// FileStore keeps the catalog in a JSON file (local use).
type FileStore struct{ Path string }

func (f *FileStore) Describe() string { return f.Path }

func (f *FileStore) Load(context.Context) (*Doc, error) {
	b, err := os.ReadFile(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var d Doc
	return &d, json.Unmarshal(b, &d)
}

func (f *FileStore) Save(_ context.Context, d *Doc) error {
	b, err := json.MarshalIndent(d, "", "  ")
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
