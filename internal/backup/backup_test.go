package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

func snapshot(n int, corrupt bool) Snapshotter {
	return func(_ context.Context, _, _, _ string, w io.Writer) (*core.SnapshotInfo, error) {
		data := bytes.Repeat([]byte("etcd"), n)
		sum := sha256.Sum256(data)
		if corrupt {
			sum[0] ^= 1
		}
		k, err := w.Write(append(data, sum[:]...))
		return &core.SnapshotInfo{Member: "cp-1", Revision: 42, Size: int64(k)}, err
	}
}

func TestManagerDir(t *testing.T) {
	ctx := context.Background()
	j := audit.New(ctx, nil, audit.Options{})
	m := New(&DirStore{Dir: t.TempDir()}, "etcd", snapshot(5000, false), j)
	m.TempDir = t.TempDir()

	b, info, err := m.Take(ctx, "dev", "team", "web", "manual")
	if err != nil || info.Revision != 42 || b.Size != 20032 || !strings.HasPrefix(b.Key, "etcd/dev/team/web/") || !strings.HasSuffix(b.Name, "-manual.db") {
		t.Fatalf("take: %+v %+v %v", b, info, err)
	}
	list, err := m.List(ctx, "dev", "team", "web")
	if err != nil || len(list) != 1 || list[0].Name != b.Name || list[0].Trigger != "manual" {
		t.Fatalf("list: %+v %v", list, err)
	}
	rc, size, err := m.Open(ctx, "dev", "team", "web", b.Name)
	if err != nil || size != b.Size {
		t.Fatalf("open: %v", err)
	}
	rc.Close()
	if _, _, err := m.Open(ctx, "dev", "team", "web", "../../x.db"); err == nil {
		t.Fatal("path traversal accepted")
	}
	if _, err := m.clusterPrefix("dev", "..", "web"); err == nil {
		t.Fatal("bad namespace accepted")
	}

	// A corrupted snapshot is refused and not stored.
	bad := New(m.Store, "etcd", snapshot(5000, true), j)
	if _, _, err := bad.Take(ctx, "dev", "team", "web", "manual"); err == nil || !strings.Contains(err.Error(), "corrupted") {
		t.Fatalf("corrupted: %v", err)
	}

	// Scheduled: taken when due, the oldest scheduled pruned past keep; manual ones kept.
	c := core.ClusterSummary{Management: "dev", Namespace: "team", Name: "web", Health: "Healthy",
		Annotations: map[string]string{IntervalAnnotation: "1h", KeepAnnotation: "2"}}
	for i := 0; i < 3; i++ {
		m.last = map[string]time.Time{}
		// back-date the scheduled snapshots so that each tick is due
		m.Tick(ctx, []core.ClusterSummary{c})
		list, _ := m.List(ctx, "dev", "team", "web")
		for _, x := range list {
			if x.Trigger == "scheduled" && time.Since(x.Time) < time.Hour {
				rename(t, m, x, time.Duration(i+1)*2*time.Hour)
			}
		}
	}
	list, _ = m.List(ctx, "dev", "team", "web")
	var sched, manual int
	for _, x := range list {
		if x.Trigger == "scheduled" {
			sched++
		} else {
			manual++
		}
	}
	if sched != 2 || manual != 1 {
		t.Fatalf("retention: %d scheduled, %d manual: %+v", sched, manual, list)
	}
	if e := j.List(audit.Filter{})[0]; e.Action != "Scheduled etcd snapshot" || e.Result != audit.OK {
		t.Fatalf("audit: %+v", e)
	}
	if p := PolicyOf(map[string]string{IntervalAnnotation: "10m"}); p.Interval != 0 {
		t.Fatal("interval under one hour accepted")
	}
}

// rename back-dates a snapshot (its time is in its name).
func rename(t *testing.T, m *Manager, b Backup, ago time.Duration) {
	rc, size, err := m.Store.Get(context.Background(), b.Key)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	f, _ := writeTemp(t, data)
	name := b.Time.Add(-ago).Format("20060102T150405Z") + "-scheduled.db"
	if err := m.Store.Put(context.Background(), strings.TrimSuffix(b.Key, b.Name)+name, f, size, ""); err != nil {
		t.Fatal(err)
	}
	_ = m.Store.Delete(context.Background(), b.Key)
}

func TestS3Store(t *testing.T) {
	var mu sync.Mutex
	objs := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AK/") || !strings.Contains(auth, "/eu-west-3/s3/aws4_request") || r.Header.Get("x-amz-content-sha256") == "" {
			w.WriteHeader(403)
			fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>bad signature</Message></Error>`)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/bucket/")
		switch {
		case r.Method == http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			if sum := sha256.Sum256(b); fmt.Sprintf("%x", sum) != r.Header.Get("x-amz-content-sha256") {
				w.WriteHeader(400)
				return
			}
			objs[key] = b
		case r.Method == http.MethodGet && r.URL.Path == "/bucket":
			prefix := r.URL.Query().Get("prefix")
			var keys []string
			for k := range objs {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			fmt.Fprint(w, `<ListBucketResult>`)
			for _, k := range keys {
				fmt.Fprintf(w, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-12-08T01:00:00.000Z</LastModified></Contents>`, k, len(objs[k]))
			}
			fmt.Fprint(w, `<IsTruncated>false</IsTruncated></ListBucketResult>`)
		case r.Method == http.MethodGet:
			b, ok := objs[key]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Write(b)
		case r.Method == http.MethodDelete:
			delete(objs, key)
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	s3 := &S3Store{Endpoint: srv.URL, Region: "eu-west-3", Bucket: "bucket", AccessKey: "AK", SecretKey: "SK"}
	m := New(s3, "capi/etcd/", snapshot(3000, false), nil)
	m.TempDir = t.TempDir()
	b, _, err := m.Take(ctx, "dev", "team", "web", "manual")
	if err != nil {
		t.Fatal(err)
	}
	list, err := m.List(ctx, "dev", "team", "web")
	if err != nil || len(list) != 1 || list[0].Size != b.Size {
		t.Fatalf("list: %+v %v", list, err)
	}
	rc, _, err := m.Open(ctx, "dev", "team", "web", b.Name)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if int64(len(got)) != b.Size {
		t.Fatalf("get: %d bytes", len(got))
	}
	if err := m.Delete(ctx, "dev", "team", "web", b.Name); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Open(ctx, "dev", "team", "web", b.Name); err == nil {
		t.Fatal("deleted snapshot still there")
	}
	s3.SecretKey, s3.AccessKey = "SK", "other"
	if _, err := s3.List(ctx, "x"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("error: %v", err)
	}
}

// The signature is deterministic for a given time, and the URL is path-style. (The signature itself is checked
// against a real S3 implementation, MinIO, in the lab.)
func TestSignatureStable(t *testing.T) {
	s := &S3Store{Endpoint: "https://s3.amazonaws.com", Region: "us-east-1", Bucket: "examplebucket", AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", now: func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }}
	r1, _ := s.request(context.Background(), http.MethodGet, "test.txt", nil, nil, 0, emptySHA)
	r2, _ := s.request(context.Background(), http.MethodGet, "test.txt", nil, nil, 0, emptySHA)
	if r1.Header.Get("Authorization") != r2.Header.Get("Authorization") || r1.URL.String() != "https://s3.amazonaws.com/examplebucket/test.txt" {
		t.Fatalf("%s %s", r1.URL, r1.Header.Get("Authorization"))
	}
}

func writeTemp(t *testing.T, data []byte) (*os.File, error) {
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		return nil, err
	}
	_, err = f.Write(data)
	return f, err
}
