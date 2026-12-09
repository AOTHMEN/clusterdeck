package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	got, err := Split(`kubectl get pods -n kube-system -o 'jsonpath={.items[*].metadata.name}' -l "app=a b"`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"get", "pods", "-n", "kube-system", "-o", "jsonpath={.items[*].metadata.name}", "-l", "app=a b"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", got)
	}
	if got, err := Split("k get nodes"); err != nil || strings.Join(got, " ") != "get nodes" {
		t.Fatalf("alias k: %q %v", got, err)
	}
	for _, bad := range []string{"get pods | grep x", "get pods; rm -rf /", "get pods > /tmp/x", "get $(whoami)", "get 'pods", "", "kubectl", "k"} {
		if _, err := Split(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestCheck(t *testing.T) {
	cases := []struct {
		cmd   string
		level Level
		ok    bool
	}{
		{"get pods -A", Read, true},
		{"get pods -owide", Read, true},
		{"-n kube-system get pods", Read, true},
		{"describe node n1", Read, true},
		{"rollout status deploy/x", Read, true},
		{"rollout restart deploy/x", Read, false},
		{"rollout restart deploy/x", Operate, true},
		{"scale deploy/x --replicas=2", Operate, true},
		{"delete pod x", Operate, false},
		{"delete pod x", Admin, true},
		{"apply -f https://example.com/m.yaml", Admin, true},
		{"apply -f /var/run/secrets/kubernetes.io/serviceaccount/token", Admin, false},
		{"apply -k ./dir", Admin, false},
		{"create secret generic s --from-file=/etc/passwd", Admin, false},
		{"get secrets -A", Read, false},
		{"get secret s -o yaml", Operate, false},
		{"get secret s -o yaml", Admin, true},
		{"get --raw /api/v1/secrets", Operate, false},
		{"config view --raw", Admin, false},
		{"get pods --kubeconfig=/x", Admin, false},
		{"get pods --token abc", Admin, false},
		{"get pods --as system:admin", Admin, false},
		{"get pods -v=9", Admin, false},
		{"get pods -w", Admin, false},
		{"logs -f pod", Admin, false},
		{"exec -it pod -- sh", Admin, false},
		{"exec pod -i -- sh", Admin, false},
		{"exec pod -- ls /", Admin, true},
		{"edit deploy x", Admin, false},
		{"port-forward svc/x 80", Admin, false},
		{"cp pod:/etc/x /tmp/x", Admin, false},
		{"exec pod -- ls /", Operate, false},
	}
	for _, c := range cases {
		args, err := Split(c.cmd)
		if err == nil {
			_, err = Check(args, Policy{Level: c.level})
		}
		if (err == nil) != c.ok {
			t.Errorf("%q as %s: err=%v, want ok=%v", c.cmd, c.level, err, c.ok)
		}
	}
	// Viewers of a workload cluster read the logs of kube-system only.
	p := Policy{Level: Read, LogsNamespaces: []string{"kube-system"}}
	if _, err := Check([]string{"logs", "-n", "kube-system", "etcd-x"}, p); err != nil {
		t.Error(err)
	}
	if _, err := Check([]string{"logs", "-n", "payments", "api-x"}, p); err == nil {
		t.Error("logs of payments accepted for a viewer")
	}
	if pp, _ := Check([]string{"logs", "-nkube-system", "etcd-x"}, p); pp == nil || pp.Namespace != "kube-system" {
		t.Error("attached -n not parsed")
	}
}

// Run starts kubectl with the kubeconfig and a clean environment, and reports its exit code.
func TestRun(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\necho \"args: $*\"\necho \"kc: $(cat \"$KUBECONFIG\")\"\necho \"secret: ${HUB_SECRET:-none}\"\n[ \"$2\" = fail ] && { echo boom >&2; exit 3; }\nexit 0\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECTL", stub)
	t.Setenv("HUB_SECRET", "s3cr3t")
	res, err := Run(context.Background(), []byte("apiVersion: v1"), []string{"get", "pods"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "args: --request-timeout=25s get pods") || !strings.Contains(res.Stdout, "kc: apiVersion: v1") {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.Stdout, "secret: none") {
		t.Fatal("the console's environment leaked to kubectl")
	}
	res, err = Run(context.Background(), nil, []string{"fail"})
	if err != nil || res.ExitCode != 3 || !strings.Contains(res.Stderr, "boom") {
		t.Fatalf("%+v %v", res, err)
	}
}
