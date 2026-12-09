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

// Troubleshoot is read-only (viewers), Node debug is for admins only and audited (demo mode: simulated).
func TestTroubleshootAndNodeDebug(t *testing.T) {
	roles, _ := ParseEnvRoles("group:ops dev operator\ngroup:readers dev viewer\ngroup:admins dev admin")
	reg := hub.NewRegistry(&hub.MemoryStore{}, func() {})
	if err := reg.Register(context.Background(), hub.Spec{Name: "dev", Env: "dev", Source: "demo", Context: "dev"}); err != nil {
		t.Fatal(err)
	}
	j := audit.New(context.Background(), nil, audit.Options{})
	var mu sync.Mutex
	var entries []audit.Entry
	j.OnRecord(func(e audit.Entry) { mu.Lock(); entries = append(entries, e); mu.Unlock() })
	s := New(reg, NewHub(), fstest.MapFS{}, Options{Demo: true, Auth: Auth{Mode: "proxy", EnvRoles: roles}, Audit: j, NodeDebugImage: "busybox:1.37", NodeDebugNamespace: "kube-system"})
	call := func(method, path, groups, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Forwarded-Email", "someone@corp.io")
		r.Header.Set("X-Forwarded-Groups", groups)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	base := "/api/m/dev/clusters/default/dev-cluster"
	code, out := call("GET", base+"/troubleshoot", "readers", "")
	if code != 200 || len(out["findings"].([]any)) < 4 {
		t.Fatalf("troubleshoot: %d %v", code, out)
	}
	_, w := call("GET", base+"/workload", "readers", "")
	node := w["nodes"].([]any)[0].(map[string]any)["name"].(string)
	if code, out := call("GET", base+"/nodedebug", "readers", ""); code != 200 || len(out["checks"].([]any)) < 10 {
		t.Fatalf("checks: %d %v", code, out)
	}
	for _, c := range []struct {
		groups, body string
		want         int
	}{
		{"readers", `{"check":"kubelet"}`, 403},
		{"ops", `{"check":"kubelet"}`, 403},
		{"admins", `{"check":"nope"}`, 400},
		{"admins", `{"check":"custom","command":"  "}`, 400},
		{"admins", `{"check":"kubelet"}`, 200},
		{"admins", `{"check":"custom","command":"uname -a"}`, 200},
	} {
		code, out := call("POST", base+"/nodes/"+node+"/debug", c.groups, c.body)
		if code != c.want {
			t.Errorf("%s %s: %d, want %d (%v)", c.groups, c.body, code, c.want, out)
		}
		if code == 200 && c.body == `{"check":"kubelet"}` {
			if res := out["result"].(map[string]any); !res["removed"].(bool) || len(out["hints"].([]any)) == 0 {
				t.Errorf("kubelet: %v", out)
			}
		}
	}
	if code, _ := call("POST", base+"/nodes/Bad_Node/debug", "admins", `{"check":"kubelet"}`); code != 400 {
		t.Errorf("bad node name: %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, e := range entries {
		if e.Action == "Node debug" {
			n++
		}
	}
	if n != 5 { // the 2 runs, the 2 bad requests and the bad node name; the refused roles stop before (no right)
		t.Errorf("audit: %d Node debug entries: %+v", n, entries)
	}
}
