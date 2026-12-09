package server

import (
	"net/http/httptest"
	"testing"
)

func TestProxyEnvRoles(t *testing.T) {
	roles, err := ParseEnvRoles(`
# team-dev owns dev, reads recette
group:team-dev  dev      admin
group:team-dev  recette  viewer
group:ops       *        operator
jane@corp.io    prd      viewer`)
	if err != nil || len(roles) != 4 {
		t.Fatalf("parse: %v %v", err, roles)
	}
	if _, err := ParseEnvRoles("group:x dev root"); err == nil {
		t.Fatal("unknown role accepted")
	}
	a := Auth{Mode: "proxy", AdminUsers: []string{"boss@corp.io"}, EnvRoles: roles}
	who := func(email, groups string) (*Identity, error) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Forwarded-Email", email)
		r.Header.Set("X-Forwarded-Groups", groups)
		return a.identify(r)
	}

	dev, _ := who("alice@corp.io", "team-dev")
	for env, want := range map[string]string{"dev": RoleAdmin, "recette": RoleViewer, "prd": RoleNone, "": RoleNone} {
		if got := dev.On(env); got != want {
			t.Errorf("team-dev on %q: %s, want %s", env, got, want)
		}
	}
	if dev.HubAdmin || !dev.Can("dev", RoleOperator) || dev.Can("prd", RoleViewer) {
		t.Errorf("team-dev rights wrong: %+v", dev)
	}

	// Several groups: the strongest role wins; "*" raises the default.
	both, _ := who("bob@corp.io", "team-dev,ops")
	if both.On("dev") != RoleAdmin || both.On("prd") != RoleOperator || both.On("recette") != RoleOperator {
		t.Errorf("dev+ops: %+v", both)
	}
	if jane, _ := who("jane@corp.io", ""); jane.On("prd") != RoleViewer || jane.On("dev") != RoleNone {
		t.Errorf("jane: %+v", jane)
	}
	if boss, _ := who("boss@corp.io", ""); !boss.HubAdmin || boss.On("anything") != RoleAdmin {
		t.Errorf("hub admin: %+v", boss)
	}
	// With ENV_ROLES set, an unknown user has no role (no implicit viewer).
	if _, err := who("nobody@corp.io", "marketing"); err == nil {
		t.Error("user without role accepted")
	}
	// Without any role configuration, everyone is a viewer (previous behaviour).
	a.EnvRoles = nil
	if v, err := who("nobody@corp.io", ""); err != nil || v.On("prd") != RoleViewer {
		t.Errorf("default viewer: %v %+v", err, v)
	}
}
