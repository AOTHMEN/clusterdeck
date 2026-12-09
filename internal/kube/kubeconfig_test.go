package kube

import (
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// The kubeconfig of the shell carries the hub's credentials inline, the projected token file included.
func TestKubeconfigOf(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("projected-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*rest.Config{
		{Host: "https://10.0.0.1:6443", BearerToken: "abc", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("CA")}},
		{Host: "https://10.0.0.1:6443", BearerTokenFile: tok, TLSClientConfig: rest.TLSClientConfig{CAData: []byte("CA")}},
	} {
		kc, err := kubeconfigOf(cfg)
		if err != nil {
			t.Fatal(err)
		}
		back, err := clientcmd.RESTConfigFromKubeConfig(kc)
		if err != nil {
			t.Fatal(err)
		}
		want := cfg.BearerToken
		if want == "" {
			want = "projected-token"
		}
		if back.Host != cfg.Host || back.BearerToken != want || string(back.CAData) != "CA" {
			t.Fatalf("round trip: %+v", back)
		}
	}
}
