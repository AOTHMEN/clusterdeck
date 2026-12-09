package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"capi-dashboard/internal/core"
)

func code(err error) int {
	var he *core.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	if errors.Is(err, core.ErrNotFound) {
		return 404
	}
	return 0
}

func setup(t *testing.T) (*Manager, *MemoryStore, string) {
	t.Helper()
	st := &MemoryStore{}
	m, boot, err := New(context.Background(), st, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if boot == nil || boot.Password == "" || !st.HasInitialPassword(context.Background()) {
		t.Fatal("expected a bootstrap admin")
	}
	return m, st, boot.Password
}

func TestBootstrapLoginAndPasswordChange(t *testing.T) {
	ctx := context.Background()
	m, st, pw := setup(t)

	// A second start keeps the accounts and creates no new password.
	if _, boot, _ := New(ctx, st, time.Hour); boot != nil {
		t.Fatal("bootstrap must happen once")
	}
	if _, _, err := m.Login(ctx, "admin", "wrong"); code(err) != 401 {
		t.Fatalf("wrong password: %v", err)
	}
	tok, u, err := m.Login(ctx, " ADMIN ", pw)
	if err != nil || u.Role != RoleAdmin || !u.Temporary {
		t.Fatalf("login: %v %+v", err, u)
	}
	if s := m.Session(tok); s == nil || s.Username != "admin" {
		t.Fatal("valid session refused")
	}
	if m.Session(tok+"x") != nil || m.Session("garbage") != nil {
		t.Fatal("tampered session accepted")
	}
	tok2, err := m.ChangePassword(ctx, "admin", pw, "a-new-password")
	if err != nil {
		t.Fatal(err)
	}
	if m.Session(tok) != nil {
		t.Fatal("old session must end after a password change")
	}
	if s := m.Session(tok2); s == nil || s.Temporary {
		t.Fatal("new session invalid or still temporary")
	}
	if st.HasInitialPassword(ctx) {
		t.Fatal("initial password must be deleted")
	}
}

func TestExpiry(t *testing.T) {
	m, _, pw := setup(t)
	tok, _, _ := m.Login(context.Background(), "admin", pw)
	m.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if m.Session(tok) != nil {
		t.Fatal("expired session accepted")
	}
}

func TestLockout(t *testing.T) {
	ctx := context.Background()
	m, _, pw := setup(t)
	for i := 0; i < maxFailures; i++ {
		_, _, _ = m.Login(ctx, "admin", "nope")
	}
	if _, _, err := m.Login(ctx, "admin", pw); code(err) != 429 {
		t.Fatalf("expected lockout, got %v", err)
	}
	m.now = func() time.Time { return time.Now().Add(failWindow + time.Second) }
	if _, _, err := m.Login(ctx, "admin", pw); err != nil {
		t.Fatalf("lockout must end: %v", err)
	}
}

func TestAdminGuards(t *testing.T) {
	ctx := context.Background()
	m, _, _ := setup(t)
	viewer, gen, err := m.Create(ctx, "Alice@corp.io", RoleViewer, map[string]string{"dev": RoleAdmin}, "")
	if err != nil || viewer.Username != "alice@corp.io" || gen == "" || viewer.Envs["dev"] != RoleAdmin {
		t.Fatalf("create: %v %+v", err, viewer)
	}
	if _, _, err := m.Create(ctx, "alice@corp.io", RoleViewer, nil, ""); code(err) != 409 {
		t.Fatal("duplicate accepted")
	}
	tok, _, err := m.Login(ctx, "alice@corp.io", gen)
	if err != nil {
		t.Fatal(err)
	}
	viewerRole, adminRole, yes := RoleViewer, RoleAdmin, true
	bad := map[string]string{"prd": "root"}
	if _, err := m.Update(ctx, "admin", "alice@corp.io", nil, &bad, nil); code(err) != 400 {
		t.Fatal("unknown env role accepted")
	}
	if _, err := m.Update(ctx, "admin", "admin", &viewerRole, nil, nil); code(err) != 409 {
		t.Fatal("last admin demoted")
	}
	if err := m.Delete(ctx, "admin", "admin"); code(err) != 400 {
		t.Fatal("self delete accepted")
	}
	if _, err := m.Update(ctx, "admin", "alice@corp.io", nil, nil, &yes); err != nil {
		t.Fatal(err)
	}
	if m.Session(tok) != nil {
		t.Fatal("disabled account keeps its session")
	}
	if _, _, err := m.Login(ctx, "alice@corp.io", gen); code(err) != 401 {
		t.Fatal("disabled account signed in")
	}
	no := false
	if _, err := m.Update(ctx, "admin", "alice@corp.io", &adminRole, nil, &no); err != nil {
		t.Fatal(err)
	}
	// Two admins now: alice may delete the bootstrap admin.
	if err := m.Delete(ctx, "alice@corp.io", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx, "x", "alice@corp.io"); code(err) != 409 {
		t.Fatal("last admin deleted")
	}
	if p, err := m.ResetPassword(ctx, "alice@corp.io", "short"); code(err) != 400 || p != "" {
		t.Fatal("short password accepted")
	}
}
