package schedule

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

type fakeRunner struct {
	c       *core.ClusterSummary
	applied []string
	fail    error
}

func (f *fakeRunner) Summary(_, _, _ string) (*core.ClusterSummary, error) {
	if f.c == nil {
		return nil, nil
	}
	c := *f.c
	return &c, nil
}
func (f *fakeRunner) Upgrade(_ context.Context, _, _, _, v string) (*core.Result, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	f.applied = append(f.applied, "upgrade "+v)
	return &core.Result{Message: "Topology updated to " + v}, nil
}
func (f *fakeRunner) Scale(_ context.Context, _, _, _ string, t core.Target, n int64) (*core.Result, error) {
	f.applied = append(f.applied, t.Name)
	return &core.Result{Message: "scaled"}, nil
}

func TestScheduler(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	r := &fakeRunner{c: &core.ClusterSummary{Name: "web", Health: "Healthy", Version: "v1.34.2", Versions: []string{"v1.34.2"}}}
	j := audit.New(context.Background(), nil, audit.Options{})
	store := &FileStore{Path: filepath.Join(t.TempDir(), "ops.json")}
	s := New(context.Background(), r, store, j)
	s.now = func() time.Time { return now }
	var changes []string
	s.OnChange = func(o Op) { changes = append(changes, o.Status) }

	base := Op{Kind: Upgrade, Management: "dev", Namespace: "team", Cluster: "web", Version: "v1.35.8", From: "v1.34.2",
		Start: now.Add(time.Hour), End: now.Add(3 * time.Hour), RequestedBy: "bob"}
	// Validation.
	for _, bad := range []func(o *Op){
		func(o *Op) { o.Version = "1.35" },
		func(o *Op) { o.End = now.Add(-time.Hour) },
		func(o *Op) { o.End = o.Start.Add(8 * 24 * time.Hour) },
		func(o *Op) { o.Kind = Scale },
	} {
		o := base
		bad(&o)
		if _, err := s.Create(o, false); err == nil {
			t.Fatalf("accepted: %+v", o)
		}
	}

	o, err := s.Create(base, false)
	if err != nil || o.Status != Pending {
		t.Fatalf("create: %+v %v", o, err)
	}
	if _, err := s.Approve(o.ID, "bob"); err == nil {
		t.Fatal("self-approval accepted")
	}
	if o, err = s.Approve(o.ID, "alice"); err != nil || o.Status != Approved || o.ApprovedBy != "alice" {
		t.Fatalf("approve: %+v %v", o, err)
	}

	// Before the window: nothing. In it, cluster Progressing: waits.
	s.Tick(context.Background())
	if len(r.applied) != 0 {
		t.Fatal("applied before its window")
	}
	now = now.Add(time.Hour + time.Minute)
	r.c.Health = "Progressing"
	s.Tick(context.Background())
	if g, _ := s.Get(o.ID); len(r.applied) != 0 || !strings.Contains(g.Message, "Healthy") {
		t.Fatalf("not waiting: %+v", g)
	}
	// Healthy: applied, audited.
	r.c.Health = "Healthy"
	s.Tick(context.Background())
	if g, _ := s.Get(o.ID); g.Status != Running || len(r.applied) != 1 {
		t.Fatalf("not running: %+v %v", g, r.applied)
	}
	if e := j.List(audit.Filter{})[0]; e.User != "scheduler" || e.Action != "Scheduled upgrade" || e.Details != "v1.34.2 → v1.35.8" || !strings.Contains(e.Role, "approved by alice") {
		t.Fatalf("audit: %+v", e)
	}
	// Still Healthy on the old version right after: not done. Rolled out: done.
	now = now.Add(2 * time.Minute)
	r.c.Health = "Progressing"
	s.Tick(context.Background())
	r.c.Health, r.c.Version, r.c.Versions = "Healthy", "v1.35.8", []string{"v1.35.8"}
	now = now.Add(10 * time.Minute)
	s.Tick(context.Background())
	if g, _ := s.Get(o.ID); g.Status != Done {
		t.Fatalf("not done: %+v", g)
	}

	// Persisted: reloaded by a new scheduler.
	s2 := New(context.Background(), r, store, j)
	if g, ok := s2.Get(o.ID); !ok || g.Status != Done {
		t.Fatalf("not persisted: %+v", g)
	}

	// An administrator's request is approved at once; a window that ends while pending expires; a failure fails.
	sc := Op{Kind: Scale, Management: "dev", Namespace: "team", Cluster: "web", Target: &core.Target{Kind: "MachineDeployment", Name: "md-0"}, Replicas: 3,
		Start: now, End: now.Add(time.Hour), RequestedBy: "alice"}
	a, _ := s.Create(sc, true)
	p, _ := s.Create(Op{Kind: Upgrade, Management: "dev", Namespace: "team", Cluster: "web", Version: "v1.36.0", Start: now, End: now.Add(30 * time.Minute), RequestedBy: "bob"}, false)
	if a.Status != Approved {
		t.Fatalf("admin request: %+v", a)
	}
	s.Tick(context.Background())
	if g, _ := s.Get(a.ID); g.Status != Running || r.applied[len(r.applied)-1] != "md-0" {
		t.Fatalf("scale: %+v", g)
	}
	r.c.Health = "Degraded"
	now = now.Add(31 * time.Minute)
	s.Tick(context.Background())
	if g, _ := s.Get(p.ID); g.Status != Expired || !strings.Contains(g.Message, "Not approved") {
		t.Fatalf("expired: %+v", g)
	}
	now = now.Add(4 * time.Hour)
	s.Tick(context.Background())
	if g, _ := s.Get(a.ID); g.Status != Failed {
		t.Fatalf("rollout limit: %+v", g)
	}

	f, _ := s.Create(Op{Kind: Upgrade, Management: "dev", Namespace: "team", Cluster: "web", Version: "v1.36.1", Start: now, End: now.Add(time.Hour), RequestedBy: "alice"}, true)
	r.c.Health, r.fail = "Healthy", errors.New("webhook denied")
	s.Tick(context.Background())
	if g, _ := s.Get(f.ID); g.Status != Failed || !strings.Contains(g.Message, "webhook denied") {
		t.Fatalf("failure: %+v", g)
	}
	if _, err := s.Cancel(f.ID, "alice"); err == nil {
		t.Fatal("cancelled a failed operation")
	}
	if len(changes) == 0 || changes[0] != Pending {
		t.Fatalf("changes: %v", changes)
	}
}
