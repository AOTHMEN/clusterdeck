package kube

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"capi-dashboard/internal/core"
)

// EtcdSnapshot streams a snapshot of the etcd of a workload cluster (kubeadm, stacked etcd) to w, the way the
// KubeadmControlPlane controller reaches etcd: a port-forward to an etcd pod through the workload cluster's API
// server, and a client certificate signed by the cluster's etcd CA (Secret <cluster>-etcd on the management
// cluster), valid one hour and never stored. The snapshot is read from etcd's HTTP gateway
// (POST /v3/maintenance/snapshot), so no etcd client library and nothing installed in the workload cluster.
func (c *Client) EtcdSnapshot(ctx context.Context, ns, name string, w io.Writer) (*core.SnapshotInfo, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	sec, err := s.kube.CoreV1().Secrets(ns).Get(ctx, name+"-etcd", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("etcd CA of the cluster (Secret %s/%s-etcd): %w", ns, name, err)
	}
	clientCert, caPool, err := etcdClientCert(sec.Data["tls.crt"], sec.Data["tls.key"])
	if err != nil {
		return nil, err
	}

	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 0 // the snapshot streams for as long as it takes
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	pods, err := cs.CoreV1().Pods("kube-system").List(lctx, metav1.ListOptions{LabelSelector: "component=etcd"})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("connecting to the workload cluster (%s): %w", cfg.Host, err)
	}
	var pod *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				pod = p
			}
		}
		if pod != nil {
			break
		}
	}
	if pod == nil {
		return nil, errors.New("no running etcd pod in kube-system (component=etcd): the cluster is not a kubeadm cluster with stacked etcd, or etcd is down")
	}

	// Port-forward to the etcd pod (host network: its 127.0.0.1:2379).
	rt, upgrader, err := spdy.RoundTripperFor(cfg)
	if err != nil {
		return nil, err
	}
	u := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace("kube-system").Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: rt}, http.MethodPost, u)
	stop, ready := make(chan struct{}), make(chan struct{})
	defer close(stop)
	pf, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:2379"}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return nil, err
	}
	pfErr := make(chan error, 1)
	go func() { pfErr <- pf.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-pfErr:
		return nil, fmt.Errorf("port-forward to %s: %w", pod.Name, err)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(20 * time.Second):
		return nil, fmt.Errorf("port-forward to %s: timeout", pod.Name)
	}
	ports, err := pf.GetPorts()
	if err != nil || len(ports) == 0 {
		return nil, fmt.Errorf("port-forward to %s: %v", pod.Name, err)
	}

	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{clientCert}, RootCAs: caPool, ServerName: "localhost"}}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("https://127.0.0.1:%d/v3/maintenance/snapshot", ports[0].Local), bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("etcd snapshot (%s): %w", pod.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("etcd snapshot (%s): %s %s", pod.Name, resp.Status, bytes.TrimSpace(b))
	}
	// The gateway streams one JSON object per chunk: {"result":{"remaining_bytes":"…","blob":"<base64>"}}.
	info := &core.SnapshotInfo{Member: pod.Spec.NodeName}
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Result *struct {
				Header struct {
					Revision string `json:"revision"`
				} `json:"header"`
				Remaining string `json:"remaining_bytes"`
				Blob      string `json:"blob"`
				Version   string `json:"version"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("etcd snapshot (%s): reading the stream: %w", pod.Name, err)
		}
		if msg.Error != nil {
			return nil, fmt.Errorf("etcd snapshot (%s): %s", pod.Name, msg.Error.Message)
		}
		if msg.Result == nil {
			continue
		}
		if msg.Result.Header.Revision != "" {
			info.Revision, _ = strconv.ParseInt(msg.Result.Header.Revision, 10, 64)
		}
		if msg.Result.Version != "" {
			info.Version = msg.Result.Version
		}
		blob, err := base64.StdEncoding.DecodeString(msg.Result.Blob)
		if err != nil {
			return nil, fmt.Errorf("etcd snapshot: %w", err)
		}
		n, err := w.Write(blob)
		info.Size += int64(n)
		if err != nil {
			return nil, err
		}
	}
	if info.Size == 0 {
		return nil, fmt.Errorf("etcd snapshot (%s): empty", pod.Name)
	}
	for _, ct := range pod.Spec.Containers {
		if ct.Name == "etcd" && info.Version == "" {
			info.Version = imageTag(ct.Image)
		}
	}
	return info, nil
}

// etcdClientCert signs a short-lived client certificate with the etcd CA of a cluster.
func etcdClientCert(caPEM, caKeyPEM []byte) (tls.Certificate, *x509.CertPool, error) {
	caBlock, _ := pem.Decode(caPEM)
	keyBlock, _ := pem.Decode(caKeyPEM)
	if caBlock == nil || keyBlock == nil {
		return tls.Certificate{}, nil, errors.New("etcd CA: tls.crt / tls.key missing or not PEM")
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	var caKey any
	if caKey, err = x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err != nil {
		if caKey, err = x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err != nil {
			if caKey, err = x509.ParseECPrivateKey(keyBlock.Bytes); err != nil {
				return tls.Certificate{}, nil, fmt.Errorf("etcd CA key: %w", err)
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "capi-console-etcd-backup"},
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool, nil
}
