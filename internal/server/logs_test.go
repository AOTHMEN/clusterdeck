package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"capi-dashboard/internal/hub"
)

// Logs of a workload cluster's pods: viewers read kube-system only, operators every namespace.
func TestWorkloadLogsRoles(t *testing.T) {
	roles, _ := ParseEnvRoles("group:ops dev operator\ngroup:readers dev viewer")
	reg := hub.NewRegistry(&hub.MemoryStore{}, func() {})
	if err := reg.Register(context.Background(), hub.Spec{Name: "dev", Env: "dev", Source: "demo", Context: "dev"}); err != nil {
		t.Fatal(err)
	}
	s := New(reg, NewHub(), fstest.MapFS{}, Options{Auth: Auth{Mode: "proxy", EnvRoles: roles}})
	get := func(groups, ns, pod string) int {
		r := httptest.NewRequest("GET", "/api/m/dev/clusters/default/dev-cluster/logs?namespace="+ns+"&pod="+pod, nil)
		r.Header.Set("X-Forwarded-Email", "someone@corp.io")
		r.Header.Set("X-Forwarded-Groups", groups)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		return rec.Code
	}
	for _, c := range []struct {
		groups, ns string
		want       int
	}{
		{"readers", "kube-system", 200},
		{"readers", "payments", 403},
		{"ops", "payments", 200},
		{"", "kube-system", 403}, // no role at all
	} {
		if got := get(c.groups, c.ns, "coredns-6d4b75cb6d-a1b2c"); got != c.want {
			t.Errorf("%s reading %s: %d, want %d", c.groups, c.ns, got, c.want)
		}
	}
	if got := get("readers", "", ""); got != 400 {
		t.Errorf("no pod: %d", got)
	}
}
