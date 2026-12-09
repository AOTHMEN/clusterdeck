package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/hub"
)

// The journal records the changes with what they did and their result, and shows each user what they may see.
func TestAuditJournal(t *testing.T) {
	roles, _ := ParseEnvRoles("group:ops dev operator\ngroup:readers dev viewer\ngroup:prd-team prd viewer")
	reg := hub.NewRegistry(&hub.MemoryStore{}, func() {})
	if err := reg.Register(context.Background(), hub.Spec{Name: "dev", Env: "dev", Source: "demo", Context: "dev"}); err != nil {
		t.Fatal(err)
	}
	j := audit.New(context.Background(), nil, audit.Options{})
	s := New(reg, NewHub(), fstest.MapFS{}, Options{Auth: Auth{Mode: "proxy", AdminUsers: []string{"boss@corp.io"}, EnvRoles: roles}, Audit: j})
	call := func(method, path, email, groups, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", groups)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	pause := "/api/m/dev/clusters/default/dev-cluster/pause"

	if code, out := call("POST", pause, "alice@corp.io", "ops", `{"paused":true}`); code != 200 {
		t.Fatalf("pause: %d %v", code, out)
	}
	call("POST", pause, "alice@corp.io", "ops", `{"paused":false}`)
	if code, _ := call("POST", pause, "bob@corp.io", "readers", `{"paused":true}`); code != 403 {
		t.Fatalf("viewer paused: %d", code)
	}
	call("POST", "/api/m/dev/clusters/default/dev-cluster/scale", "alice@corp.io", "ops", `{"target":{"kind":"MachineDeployment","name":"nope"},"replicas":3}`)

	list := func(email, groups, query string) []audit.Entry {
		_, out := call("GET", "/api/audit"+query, email, groups, "")
		b, _ := json.Marshal(out["entries"])
		var e []audit.Entry
		_ = json.Unmarshal(b, &e)
		return e
	}
	got := list("bob@corp.io", "readers", "?cluster=dev-cluster")
	if len(got) != 4 {
		t.Fatalf("entries seen by a viewer of dev: %d %+v", len(got), got)
	}
	scale, denied, resume, paused := got[0], got[1], got[2], got[3]
	if paused.Action != "Pause" || paused.User != "alice@corp.io" || paused.Result != audit.OK || paused.Management != "dev" || paused.Env != "dev" ||
		paused.Namespace != "default" || paused.Role != "operator on environment dev" || paused.Source != "proxy" {
		t.Errorf("pause entry %+v", paused)
	}
	if resume.Action != "Resume" {
		t.Errorf("resume entry %+v", resume)
	}
	if denied.Result != audit.Denied || denied.User != "bob@corp.io" {
		t.Errorf("denied entry %+v", denied)
	}
	if scale.Action != "Scale" || scale.Details != "MachineDeployment nope → 3 replicas" || scale.Result != audit.Error || scale.Message == "" {
		t.Errorf("scale entry %+v", scale)
	}
	// No role on dev: nothing. Hub administrator: everything.
	if got := list("carol@corp.io", "prd-team", ""); len(got) != 0 {
		t.Errorf("a user without role on dev sees %d entries", len(got))
	}
	if got := list("boss@corp.io", "", ""); len(got) != 4 {
		t.Errorf("hub admin sees %d entries", len(got))
	}
}
