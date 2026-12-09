package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/hub"
)

// The kubectl shell follows the roles, and every command is audited (demo mode: simulated answers).
func TestShellRoles(t *testing.T) {
	roles, _ := ParseEnvRoles("group:ops dev operator\ngroup:readers dev viewer\ngroup:admins dev admin")
	reg := hub.NewRegistry(&hub.MemoryStore{}, func() {})
	if err := reg.Register(context.Background(), hub.Spec{Name: "dev", Env: "dev", Source: "demo", Context: "dev"}); err != nil {
		t.Fatal(err)
	}
	j := audit.New(context.Background(), nil, audit.Options{})
	var mu sync.Mutex
	var entries []audit.Entry
	j.OnRecord(func(e audit.Entry) { mu.Lock(); entries = append(entries, e); mu.Unlock() })
	s := New(reg, NewHub(), fstest.MapFS{}, Options{Demo: true, Auth: Auth{Mode: "proxy", EnvRoles: roles}, Audit: j})
	post := func(path, groups string, body map[string]string) (int, map[string]any) {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		r.Header.Set("X-Forwarded-Email", "someone@corp.io")
		r.Header.Set("X-Forwarded-Groups", groups)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	run := func(path, groups, cmd string) (int, map[string]any) {
		return post(path, groups, map[string]string{"command": cmd})
	}
	mgmt, wl := "/api/m/dev/shell", "/api/m/dev/clusters/default/dev-cluster/shell"

	code, out := run(wl, "readers", "kubectl get nodes")
	if code != 200 {
		t.Fatalf("viewer get nodes: %d %v", code, out)
	}
	if res, _ := out["result"].(map[string]any); !strings.Contains(res["stdout"].(string), "NAME") || out["level"] != "read" {
		t.Fatalf("get nodes: %v", out)
	}
	if code, out := run(mgmt, "readers", "get clusters -A"); code != 200 || !strings.Contains(out["result"].(map[string]any)["stdout"].(string), "dev-cluster") {
		t.Fatalf("viewer get clusters: %d %v", code, out)
	}
	for _, c := range []struct {
		path, groups, cmd string
		want              int
	}{
		{wl, "readers", "delete pod x", 403},
		{wl, "readers", "logs -n payments api-1", 403},
		{wl, "readers", "logs -n kube-system etcd-1", 200},
		{wl, "ops", "logs -n payments api-1", 200},
		{wl, "ops", "get secrets -A", 403},
		{wl, "admins", "get secrets -A", 200},
		{wl, "admins", "config view", 403},
		{wl, "admins", "get pods | grep x", 403},
		{wl, "", "get pods", 403}, // no role at all
	} {
		if got, out := run(c.path, c.groups, c.cmd); got != c.want {
			t.Errorf("%s: %q: %d, want %d (%v)", c.groups, c.cmd, got, c.want, out)
		}
	}
	// Tab completion: resource types and names, Secrets only for admins, not audited.
	items := func(path, groups string, body map[string]string) []string {
		code, out := post(path+"/complete", groups, body)
		if code != 200 {
			t.Fatalf("complete %v: %d %v", body, code, out)
		}
		var l []string
		for _, v := range out["items"].([]any) {
			l = append(l, v.(string))
		}
		return l
	}
	if l := items(mgmt, "readers", map[string]string{"kind": "resources"}); !strings.Contains(strings.Join(l, " "), "clusters.cluster.x-k8s.io") {
		t.Errorf("resources: %v", l)
	}
	if l := items(mgmt, "readers", map[string]string{"kind": "names", "resource": "clusters"}); !strings.Contains(strings.Join(l, " "), "dev-cluster") {
		t.Errorf("cluster names: %v", l)
	}
	if l := items(wl, "readers", map[string]string{"kind": "names", "resource": "nodes"}); len(l) == 0 || strings.Contains(l[0], " ") {
		t.Errorf("node names: %v", l)
	}
	if l := items(wl, "readers", map[string]string{"kind": "names", "resource": "secrets"}); len(l) != 0 {
		t.Errorf("secrets for a viewer: %v", l)
	}
	if code, _ := post(wl+"/complete", "readers", map[string]string{"kind": "names", "resource": "pods; rm"}); code != 400 {
		t.Errorf("bad resource: %d", code)
	}

	mu.Lock()
	defer mu.Unlock()
	denied := 0
	for _, e := range entries {
		if e.Action != "kubectl" {
			t.Errorf("audit action %q", e.Action)
		}
		if e.Result == audit.Denied {
			denied++
		}
	}
	if len(entries) != 10 || denied != 5 { // the user without any role is refused before (management cluster not found)
		t.Errorf("audit: %d entries, %d denied", len(entries), denied)
	}
}
