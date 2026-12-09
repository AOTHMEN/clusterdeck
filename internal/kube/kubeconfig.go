package kube

import (
	"context"
	"errors"
	"os"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ManagementKubeconfig is a kubeconfig with the credentials the hub uses for this management cluster (its
// ServiceAccount token, or the context it was registered from): what the kubectl shell runs with.
func (c *Client) ManagementKubeconfig(ctx context.Context) ([]byte, error) {
	cfg, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	return kubeconfigOf(cfg)
}

// kubeconfigOf writes a REST config as a kubeconfig, with its credentials inline.
func kubeconfigOf(cfg *rest.Config) ([]byte, error) {
	cluster := &clientcmdapi.Cluster{Server: cfg.Host, InsecureSkipTLSVerify: cfg.Insecure, TLSServerName: cfg.ServerName,
		CertificateAuthorityData: cfg.CAData, CertificateAuthority: cfg.CAFile, ProxyURL: ""}
	if cfg.Proxy != nil {
		return nil, errors.New("this management cluster is reached through a custom proxy: the shell is not available")
	}
	auth := &clientcmdapi.AuthInfo{Token: cfg.BearerToken, ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData,
		ClientCertificate: cfg.CertFile, ClientKey: cfg.KeyFile, Username: cfg.Username, Password: cfg.Password}
	if cfg.BearerTokenFile != "" && auth.Token == "" {
		tok, err := os.ReadFile(cfg.BearerTokenFile) // in-cluster: the projected ServiceAccount token
		if err != nil {
			return nil, err
		}
		auth.Token = string(tok)
	}
	if cfg.ExecProvider != nil {
		ep := *cfg.ExecProvider
		auth.Exec = &clientcmdapi.ExecConfig{Command: ep.Command, Args: ep.Args, APIVersion: ep.APIVersion, InstallHint: ep.InstallHint,
			ProvideClusterInfo: ep.ProvideClusterInfo, InteractiveMode: clientcmdapi.NeverExecInteractiveMode}
		for _, e := range ep.Env {
			auth.Exec.Env = append(auth.Exec.Env, clientcmdapi.ExecEnvVar{Name: e.Name, Value: e.Value})
		}
	}
	if cfg.AuthProvider != nil {
		auth.AuthProvider = cfg.AuthProvider
	}
	kc := clientcmdapi.NewConfig()
	kc.Clusters["c"] = cluster
	kc.AuthInfos["u"] = auth
	kc.Contexts["c"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	kc.CurrentContext = "c"
	return clientcmd.Write(*kc)
}
