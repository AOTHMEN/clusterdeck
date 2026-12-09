package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

type receiver struct {
	mu     sync.Mutex
	bodies []map[string]any
	srv    *httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("not JSON: %s", b)
		}
		r.mu.Lock()
		r.bodies = append(r.bodies, m)
		r.mu.Unlock()
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) wait(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		got := len(r.bodies)
		r.mu.Unlock()
		if got >= n {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // nothing more should come
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bodies) != n {
		t.Fatalf("got %d messages, want %d: %v", len(r.bodies), n, r.bodies)
	}
	out := r.bodies
	r.bodies = nil
	return out
}

type fakeSource struct {
	list []core.ClusterSummary
	errs map[string]string
}

func (f *fakeSource) Clusters() ([]core.ClusterSummary, map[string]string) { return f.list, f.errs }
func (f *fakeSource) Envs() map[string]string                              { return map[string]string{"dev": "development"} }

func days(d int) *int { return &d }

func TestWatcher(t *testing.T) {
	rec := newReceiver(t)
	n := New(Config{Sinks: []Sink{&Webhook{URL: rec.srv.URL}}, ConsoleURL: "https://capi.example.com/"})
	src := &fakeSource{list: []core.ClusterSummary{
		{Management: "dev", Namespace: "ns", Name: "a", Health: "Healthy", CertificatesDaysLeft: days(200)},
		{Management: "dev", Namespace: "ns", Name: "b", Health: "Degraded"}, // already Degraded at start: not repeated
	}}
	w := NewWatcher(n, src)
	w.Poll()
	rec.wait(t, 0)

	// a turns Degraded: notified only after Hold polls.
	src.list[0].Health, src.list[0].Message = "Degraded", "Machine x is not ready"
	w.Poll()
	rec.wait(t, 0)
	w.Poll()
	got := rec.wait(t, 1)
	if got[0]["kind"] != "cluster.degraded" || got[0]["cluster"] != "a" || got[0]["env"] != "development" ||
		got[0]["link"] != "https://capi.example.com/#/m/dev/clusters/ns/a" || got[0]["text"] != "Machine x is not ready" {
		t.Fatalf("degraded: %v", got[0])
	}
	w.Poll()
	rec.wait(t, 0) // once

	// Progressing then Healthy: one recovery, for a and for b.
	src.list[0].Health = "Progressing"
	w.Poll()
	rec.wait(t, 0)
	src.list[0].Health, src.list[1].Health = "Healthy", "Healthy"
	w.Poll()
	got = rec.wait(t, 2)
	for _, g := range got {
		if g["kind"] != "cluster.recovered" {
			t.Fatalf("recovered: %v", g)
		}
	}

	// Certificates: 30 days, then 29 (nothing), then 6, then renewed and 30 again.
	for _, step := range []struct {
		days int
		want string
	}{{30, "certificates.expiring"}, {29, ""}, {6, "certificates.expiring"}, {0, "certificates.expired"}, {365, ""}, {25, "certificates.expiring"}} {
		src.list[0].CertificatesDaysLeft = days(step.days)
		w.Poll()
		if step.want == "" {
			rec.wait(t, 0)
			continue
		}
		g := rec.wait(t, 1)[0]
		if g["kind"] != step.want || g["category"] != CatCertificates {
			t.Fatalf("%d days: %v", step.days, g)
		}
	}

	// Management cluster unreachable: its clusters are kept; notified after Hold polls; then back.
	src.errs = map[string]string{"dev": "connection refused"}
	saved := src.list
	src.list = nil
	w.Poll()
	rec.wait(t, 0)
	w.Poll()
	if g := rec.wait(t, 1)[0]; g["kind"] != "management.unreachable" || g["link"] != "https://capi.example.com/#/managements/dev" {
		t.Fatalf("unreachable: %v", g)
	}
	src.errs, src.list = nil, saved
	w.Poll()
	if g := rec.wait(t, 1)[0]; g["kind"] != "management.recovered" {
		t.Fatalf("recovered: %v", g)
	}
	if len(w.clusters) != 2 {
		t.Fatalf("clusters forgotten while the management cluster was down: %v", w.clusters)
	}

	// Health only by default: the audit hook stays silent.
	AuditHook(n)(audit.Entry{User: "alice", Action: "Scale", Result: audit.OK})
	rec.wait(t, 0)
}

func TestSinks(t *testing.T) {
	rec := newReceiver(t)
	n := New(Config{Sinks: []Sink{&Slack{URL: rec.srv.URL}, &Teams{URL: rec.srv.URL}}, Categories: []string{CatAudit}})
	hook := AuditHook(n)
	hook(audit.Entry{User: "alice", Action: "Sign-in", Result: audit.OK}) // not notified
	hook(audit.Entry{User: "alice", Action: "Scale", Details: "md-0: 1 → 3", Management: "dev", Namespace: "ns", Cluster: "a", Result: audit.OK})
	got := rec.wait(t, 2)
	slack, _ := got[0]["text"].(string)
	if !strings.Contains(slack, "*alice: Scale on ns/a (dev)*") || !strings.Contains(slack, "md-0: 1 → 3") {
		t.Fatalf("slack: %v", got[0])
	}
	if got[1]["type"] != "message" || !strings.Contains(mustJSON(got[1]), "AdaptiveCard") || !strings.Contains(mustJSON(got[1]), "alice: Scale") {
		t.Fatalf("teams: %v", got[1])
	}
	st := n.Status()
	if !st.Enabled || len(st.Sinks) != 2 || strings.Contains(strings.Join(st.Sinks, " "), "http") || len(st.Last) != 2 || st.Last[0].Error != "" {
		t.Fatalf("status: %+v", st)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("NOTIFY_WEBHOOK_URL", "")
	t.Setenv("NOTIFY_SLACK_WEBHOOK_URL", "")
	t.Setenv("NOTIFY_TEAMS_WEBHOOK_URL", "")
	if n, err := FromEnv(); n != nil || err != nil {
		t.Fatalf("nothing configured: %v %v", n, err)
	}
	t.Setenv("NOTIFY_SLACK_WEBHOOK_URL", "ftp://secret-token@x")
	if _, err := FromEnv(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("bad URL: %v", err)
	}
	t.Setenv("NOTIFY_SLACK_WEBHOOK_URL", "https://hooks.slack.com/services/T/B/secret")
	t.Setenv("NOTIFY_EVENTS", "health, audit")
	n, err := FromEnv()
	if err != nil || !n.Wants(CatAudit) || n.Wants(CatCertificates) || n.Status().Sinks[0] != "Slack (hooks.slack.com)" {
		t.Fatalf("FromEnv: %v %+v", err, n.Status())
	}
	t.Setenv("NOTIFY_EVENTS", "everything")
	if _, err := FromEnv(); err == nil {
		t.Fatal("unknown category accepted")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

type fakeMetrics struct {
	fakeSource
	m *core.Metrics
}

func (f *fakeMetrics) Metrics(context.Context, string, string, string) (*core.Metrics, error) {
	return f.m, nil
}

func TestCapacityWatcher(t *testing.T) {
	rec := newReceiver(t)
	n := New(Config{Sinks: []Sink{&Webhook{URL: rec.srv.URL}}, Categories: []string{CatCapacity}})
	src := &fakeMetrics{fakeSource: fakeSource{list: []core.ClusterSummary{
		{Management: "dev", Namespace: "ns", Name: "a", Health: "Healthy"},
		{Management: "dev", Namespace: "ns", Name: "new", Health: "Progressing"}, // not read
	}}}
	sat := &core.Metrics{Nodes: []core.NodeMetrics{{Name: "w1"}}, Saturated: map[string]int{"w1": 95},
		Problems: []string{"Node w1: memory usage at 95% of allocatable"}}
	ok := &core.Metrics{Nodes: []core.NodeMetrics{{Name: "w1"}}, Saturated: map[string]int{}}
	w := NewCapacityWatcher(n, src)
	ctx := context.Background()
	src.m = sat
	w.Poll(ctx)
	rec.wait(t, 0)
	w.Poll(ctx)
	g := rec.wait(t, 1)[0]
	if g["kind"] != "node.saturated" || !strings.Contains(g["text"].(string), "memory usage at 95%") || g["cluster"] != "a" {
		t.Fatalf("saturated: %v", g)
	}
	w.Poll(ctx)
	rec.wait(t, 0)
	src.m = ok
	w.Poll(ctx)
	if g := rec.wait(t, 1)[0]; g["kind"] != "node.recovered" {
		t.Fatalf("recovered: %v", g)
	}
}
