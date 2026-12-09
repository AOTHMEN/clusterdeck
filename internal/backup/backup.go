// Package backup takes snapshots of the etcd of workload clusters, on demand or on a schedule set per cluster, and
// keeps them in a directory (a PersistentVolume of the hub) or an S3 bucket.
package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

// Annotations of a Cluster: automatic snapshots every <interval>, the last <keep> scheduled ones kept.
const (
	IntervalAnnotation = "backup.capi-dashboard.io/interval"
	KeepAnnotation     = "backup.capi-dashboard.io/keep"
	DefaultKeep        = 7
)

// Snapshotter streams the etcd snapshot of a workload cluster.
type Snapshotter func(ctx context.Context, management, namespace, name string, w io.Writer) (*core.SnapshotInfo, error)

// Backup is a stored snapshot of a cluster.
type Backup struct {
	Key     string    `json:"key"`
	Name    string    `json:"name"` // 20261208T013000Z-manual.db
	Time    time.Time `json:"time"`
	Size    int64     `json:"size"`
	Trigger string    `json:"trigger"` // manual, scheduled
}

// Manager takes, lists and prunes the snapshots.
type Manager struct {
	Store    Store
	Prefix   string // "capi-console/etcd/"
	snap     Snapshotter
	journal  *audit.Journal
	TempDir  string
	OnFailed func(c core.ClusterSummary, err error) // a scheduled snapshot failed (notifications)
	EnvOf    func(management string) string         // environment of a management cluster (audit entries)

	mu      sync.Mutex
	running map[string]bool
	last    map[string]time.Time // last scheduled attempt, by cluster
}

func New(store Store, prefix string, snap Snapshotter, journal *audit.Journal) *Manager {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &Manager{Store: store, Prefix: prefix, snap: snap, journal: journal, running: map[string]bool{}, last: map[string]time.Time{}}
}

var segment = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

func (m *Manager) clusterPrefix(management, ns, name string) (string, error) {
	if !segment.MatchString(ns) || !segment.MatchString(name) || strings.ContainsAny(management, "/\\") || management == "" || strings.Contains(management, "..") {
		return "", core.BadRequest("Invalid cluster")
	}
	return m.Prefix + management + "/" + ns + "/" + name + "/", nil
}

var fileName = regexp.MustCompile(`^(\d{8}T\d{6}Z)-(manual|scheduled)\.db$`)

// List: the snapshots of a cluster, newest first.
func (m *Manager) List(ctx context.Context, management, ns, name string) ([]Backup, error) {
	prefix, err := m.clusterPrefix(management, ns, name)
	if err != nil {
		return nil, err
	}
	objs, err := m.Store.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := []Backup{}
	for _, o := range objs {
		n := strings.TrimPrefix(o.Key, prefix)
		mm := fileName.FindStringSubmatch(n)
		if mm == nil {
			continue
		}
		t, _ := time.Parse("20060102T150405Z", mm[1])
		out = append(out, Backup{Key: o.Key, Name: n, Time: t, Size: o.Size, Trigger: mm[2]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// Open returns a snapshot of a cluster by file name.
func (m *Manager) Open(ctx context.Context, management, ns, name, file string) (io.ReadCloser, int64, error) {
	prefix, err := m.clusterPrefix(management, ns, name)
	if err != nil {
		return nil, 0, err
	}
	if !fileName.MatchString(file) {
		return nil, 0, core.BadRequest("Invalid snapshot name")
	}
	rc, size, err := m.Store.Get(ctx, prefix+file)
	if errors.Is(err, ErrNotFound) {
		return nil, 0, &core.HTTPError{Code: 404, Msg: "Snapshot not found"}
	}
	return rc, size, err
}

// Delete removes a snapshot of a cluster.
func (m *Manager) Delete(ctx context.Context, management, ns, name, file string) error {
	prefix, err := m.clusterPrefix(management, ns, name)
	if err != nil {
		return err
	}
	if !fileName.MatchString(file) {
		return core.BadRequest("Invalid snapshot name")
	}
	if err := m.Store.Delete(ctx, prefix+file); errors.Is(err, ErrNotFound) {
		return &core.HTTPError{Code: 404, Msg: "Snapshot not found"}
	} else {
		return err
	}
}

// Take snapshots the etcd of a cluster, checks it (etcd appends the SHA-256 of the database) and stores it.
func (m *Manager) Take(ctx context.Context, management, ns, name, trigger string) (*Backup, *core.SnapshotInfo, error) {
	prefix, err := m.clusterPrefix(management, ns, name)
	if err != nil {
		return nil, nil, err
	}
	key := management + "/" + ns + "/" + name
	m.mu.Lock()
	if m.running[key] {
		m.mu.Unlock()
		return nil, nil, core.BadRequest("A snapshot of %s/%s is already being taken", ns, name)
	}
	m.running[key] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.running, key)
		m.mu.Unlock()
	}()

	f, err := os.CreateTemp(m.TempDir, "etcd-*.db")
	if err != nil {
		return nil, nil, fmt.Errorf("temporary file: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	sctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	start := time.Now().UTC()
	info, err := m.snap(sctx, management, ns, name, f)
	if err != nil {
		return nil, nil, err
	}
	size, sum, err := verify(f)
	if err != nil {
		return nil, info, err
	}
	b := &Backup{Name: start.Format("20060102T150405Z") + "-" + trigger + ".db", Time: start, Size: size, Trigger: trigger}
	b.Key = prefix + b.Name
	if err := m.Store.Put(sctx, b.Key, f, size, sum); err != nil {
		return nil, info, fmt.Errorf("storing the snapshot: %w", err)
	}
	return b, info, nil
}

// verify checks the trailing SHA-256 of an etcd snapshot, and returns its size and the SHA-256 of the whole file.
func verify(f *os.File) (int64, string, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	size := st.Size()
	if size < 32+4096 {
		return 0, "", fmt.Errorf("snapshot too small (%d bytes)", size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	data, whole := sha256.New(), sha256.New()
	if _, err := io.CopyN(io.MultiWriter(data, whole), f, size-32); err != nil {
		return 0, "", err
	}
	tail := make([]byte, 32)
	if _, err := io.ReadFull(f, tail); err != nil {
		return 0, "", err
	}
	whole.Write(tail)
	if !bytes.Equal(data.Sum(nil), tail) {
		return 0, "", errors.New("the snapshot is corrupted: its SHA-256 does not match")
	}
	return size, hex.EncodeToString(whole.Sum(nil)), nil
}

// Policy of a cluster, from its annotations.
type Policy struct {
	Interval time.Duration `json:"-"`
	Every    string        `json:"interval,omitempty"` // "24h"
	Keep     int           `json:"keep,omitempty"`
}

func PolicyOf(annotations map[string]string) Policy {
	p := Policy{Keep: DefaultKeep}
	if d, err := time.ParseDuration(annotations[IntervalAnnotation]); err == nil && d >= time.Hour {
		p.Interval, p.Every = d, annotations[IntervalAnnotation]
	}
	if v := annotations[KeepAnnotation]; v != "" {
		var n int
		if _, err := fmt.Sscan(v, &n); err == nil && n > 0 {
			p.Keep = n
		}
	}
	return p
}

// Run takes the scheduled snapshots: every 5 minutes, the clusters whose newest scheduled snapshot is older than
// their interval get a new one (two at a time); the scheduled snapshots past keep are deleted.
func (m *Manager) Run(ctx context.Context, clusters func() []core.ClusterSummary, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.Tick(ctx, clusters())
	}
}

func (m *Manager) Tick(ctx context.Context, list []core.ClusterSummary) {
	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	for _, c := range list {
		p := PolicyOf(c.Annotations)
		if p.Interval == 0 || c.Deleting || c.Health == "Progressing" && c.ControlPlane.Ready == 0 {
			continue
		}
		key := c.Management + "/" + c.Namespace + "/" + c.Name
		m.mu.Lock()
		recent := time.Since(m.last[key]) < 30*time.Minute // a failed attempt is retried after 30 minutes
		m.mu.Unlock()
		if recent {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			list, err := m.List(ctx, c.Management, c.Namespace, c.Name)
			if err != nil {
				log.Printf("backup: %s: %v", key, err)
				return
			}
			var scheduled []Backup
			for _, b := range list {
				if b.Trigger == "scheduled" {
					scheduled = append(scheduled, b)
				}
			}
			if len(scheduled) > 0 && time.Since(scheduled[0].Time) < p.Interval {
				return
			}
			m.mu.Lock()
			m.last[key] = time.Now()
			m.mu.Unlock()
			b, info, err := m.Take(ctx, c.Management, c.Namespace, c.Name, "scheduled")
			e := audit.Entry{User: "scheduler", Source: "backup", Role: "every " + p.Every + ", keep " + fmt.Sprint(p.Keep),
				Management: c.Management, Namespace: c.Namespace, Cluster: c.Name, Action: "Scheduled etcd snapshot"}
			if m.EnvOf != nil {
				e.Env = m.EnvOf(c.Management)
			}
			if err != nil {
				e.Result, e.Message = audit.Error, err.Error()
				m.journal.Record(e)
				if m.OnFailed != nil {
					m.OnFailed(c, err)
				}
				return
			}
			e.Details = fmt.Sprintf("%s, %.1f MiB, member %s", b.Name, float64(b.Size)/(1<<20), info.Member)
			m.journal.Record(e)
			scheduled = append([]Backup{*b}, scheduled...)
			for _, old := range scheduled[min(p.Keep, len(scheduled)):] {
				if err := m.Store.Delete(ctx, old.Key); err != nil {
					log.Printf("backup: deleting %s: %v", old.Key, err)
				}
			}
		}()
	}
	wg.Wait()
}
