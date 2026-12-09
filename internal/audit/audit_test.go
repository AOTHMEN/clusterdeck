package audit

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func entry(t time.Time, user, cluster string) Entry {
	return Entry{Time: t, User: user, Management: "dev", Namespace: "team", Cluster: cluster, Action: "Scale", Result: OK}
}

func TestSecretStore(t *testing.T) {
	ctx := context.Background()
	cs := fake.NewClientset()
	s := &SecretStore{Client: cs, Namespace: "capi-dashboard"}
	d1 := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	d2 := d1.Add(2 * time.Hour) // next day
	if err := s.Append(ctx, []Entry{entry(d1, "alice", "a"), entry(d2, "bob", "b")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Append(ctx, []Entry{entry(d2.Add(time.Minute), "carol", "c")}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load(ctx, 10)
	if err != nil || len(got) != 3 || got[0].User != "alice" || got[2].User != "carol" {
		t.Fatalf("load: %v %v", got, err)
	}
	if got, _ := s.Load(ctx, 2); len(got) != 2 || got[0].User != "bob" {
		t.Fatalf("load max 2: %v", got)
	}
	sec, err := cs.CoreV1().Secrets("capi-dashboard").Get(ctx, "capi-dashboard-audit-20261208", metav1.GetOptions{})
	if err != nil || strings.Count(string(sec.Data[dataKey]), "\n") != 2 {
		t.Fatalf("day secret: %v", err)
	}

	// A full day goes on in a second part.
	big := strings.Repeat("x", 400<<10)
	for i := range 3 {
		e := entry(d2.Add(time.Duration(i+2)*time.Minute), "dave", "d")
		e.Details = big
		if err := s.Append(ctx, []Entry{e}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cs.CoreV1().Secrets("capi-dashboard").Get(ctx, "capi-dashboard-audit-20261208-2", metav1.GetOptions{}); err != nil {
		t.Fatalf("second part: %v", err)
	}
	if got, _ := s.Load(ctx, 100); len(got) != 6 || got[5].User != "dave" {
		t.Fatalf("load across parts: %d", len(got))
	}

	// Retention: the days before 20261208 are deleted.
	if err := s.Prune(ctx, "20261208"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Load(ctx, 100); len(got) != 5 || got[0].User != "bob" {
		t.Fatalf("after prune: %v", len(got))
	}
}

func TestFileStore(t *testing.T) {
	ctx := context.Background()
	f := &FileStore{Dir: t.TempDir()}
	d1 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if err := f.Append(ctx, []Entry{entry(d1, "alice", "a"), entry(d1.AddDate(0, 0, 1), "bob", "b")}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Load(ctx, 10); len(got) != 2 || got[0].User != "alice" {
		t.Fatalf("load: %v", got)
	}
	_ = f.Prune(ctx, "20261208")
	if got, _ := f.Load(ctx, 10); len(got) != 1 || got[0].User != "bob" {
		t.Fatalf("after prune: %v", got)
	}
}

func TestJournal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &FileStore{Dir: t.TempDir()}
	j := New(ctx, f, Options{Keep: 3})
	for i := range 5 {
		j.Record(Entry{User: fmt.Sprint("u", i), Management: "dev", Namespace: "team", Cluster: fmt.Sprint("c", i%2), Action: "Scale"})
	}
	j.Record(Entry{User: "admin", Action: "Sign-in"}) // hub level
	all := j.List(Filter{})
	if len(all) != 3 || all[0].User != "admin" || all[0].Result != OK || all[0].Time.IsZero() {
		t.Fatalf("memory: %v", all)
	}
	if got := j.List(Filter{Cluster: "c0"}); len(got) != 1 || got[0].User != "u4" {
		t.Fatalf("by cluster: %v", got)
	}
	if got := j.List(Filter{Visible: func(e Entry) bool { return !e.HubLevel() }}); len(got) != 2 {
		t.Fatalf("visible: %v", got)
	}
	cancel()
	time.Sleep(100 * time.Millisecond) // the writer flushes on cancel
	j2 := New(context.Background(), f, Options{Keep: 100})
	if got := j2.List(Filter{}); len(got) != 6 {
		t.Fatalf("reloaded %d entries", len(got))
	}
}

func TestLogLine(t *testing.T) {
	l := logLine(Entry{Action: "Scale", Details: "md-0 → 3", Management: "dev", Namespace: "team", Cluster: "web", User: "alice", Role: "operator on dev", Result: Error, Message: "forbidden"})
	if l != "audit: Scale [md-0 → 3] on dev/team/web by alice (operator on dev): ERROR: forbidden" {
		t.Fatal(l)
	}
}
