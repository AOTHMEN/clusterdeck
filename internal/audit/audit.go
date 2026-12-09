// Package audit keeps the journal of the actions done through the console: who did what, on which cluster, when,
// and with which result. Entries are kept in memory for the UI and persisted (Secrets of the hub's namespace in a
// cluster, files otherwise), so that the journal survives restarts. Each entry is also written to the log.
package audit

import (
	"context"
	"encoding/json"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Results of an action.
const (
	OK     = "ok"
	Error  = "error"
	Denied = "denied"
)

// Entry is one action.
type Entry struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user"`
	Source string    `json:"source,omitempty"` // how the user signed in: local, sso, proxy
	Role   string    `json:"role,omitempty"`   // role of the user for this action
	IP     string    `json:"ip,omitempty"`
	// Where: a management cluster and its environment; a workload cluster (namespace/name) when it applies.
	Management string `json:"management,omitempty"`
	Env        string `json:"env,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	Cluster    string `json:"cluster,omitempty"`
	Action     string `json:"action"`            // "Scale", "Delete cluster", "Sign-in"…
	Details    string `json:"details,omitempty"` // what exactly: "MachineDeployment md-0 → 3 replicas"
	Result     string `json:"result"`            // ok, error, denied
	Message    string `json:"message,omitempty"` // the answer: result message or error
}

// HubLevel: an action on the hub itself (sign-ins, users, registration of management clusters), not on a
// management cluster.
func (e Entry) HubLevel() bool { return e.Management == "" }

// Backend persists the journal.
type Backend interface {
	// Append adds entries (in time order) to the persisted journal.
	Append(ctx context.Context, entries []Entry) error
	// Load returns the most recent persisted entries, at most max, oldest first.
	Load(ctx context.Context, max int) ([]Entry, error)
	// Prune deletes the entries of the days before day (YYYYMMDD).
	Prune(ctx context.Context, day string) error
}

// Journal records entries: kept in memory (the most recent Keep) and written to the backend in the background.
type Journal struct {
	backend   Backend
	keep      int
	retention time.Duration

	mu      sync.Mutex
	entries []Entry // oldest first
	pending []Entry
	wake    chan struct{}
	hook    func(Entry)
}

// OnRecord calls f with every new entry, synchronously (f must not block). Set it before serving requests.
func (j *Journal) OnRecord(f func(Entry)) {
	if j != nil {
		j.mu.Lock()
		j.hook = f
		j.mu.Unlock()
	}
}

// Options of a journal.
type Options struct {
	Keep      int           // entries kept in memory and returned to the UI (default 10000)
	Retention time.Duration // persisted entries older than this are deleted (default 90 days; < 0: never)
}

// New loads the recent entries of the backend and starts the writer. backend may be nil (memory only).
func New(ctx context.Context, backend Backend, o Options) *Journal {
	if o.Keep <= 0 {
		o.Keep = 10000
	}
	if o.Retention == 0 {
		o.Retention = 90 * 24 * time.Hour
	}
	j := &Journal{backend: backend, keep: o.Keep, retention: o.Retention, wake: make(chan struct{}, 1)}
	if backend != nil {
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if old, err := backend.Load(lctx, o.Keep); err != nil {
			log.Printf("audit: cannot load the journal: %v", err)
		} else {
			j.entries = old
		}
		cancel()
		go j.run(ctx)
	}
	return j
}

// Record adds an entry: time filled in when missing, written to the log at once and to the backend shortly after.
func (j *Journal) Record(e Entry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.Time = e.Time.UTC().Truncate(time.Millisecond)
	if e.Result == "" {
		e.Result = OK
	}
	log.Print(logLine(e))
	if j == nil {
		return
	}
	j.mu.Lock()
	j.entries = append(j.entries, e)
	if len(j.entries) > j.keep {
		j.entries = append([]Entry(nil), j.entries[len(j.entries)-j.keep:]...)
	}
	if j.backend != nil {
		j.pending = append(j.pending, e)
	}
	hook := j.hook
	j.mu.Unlock()
	if hook != nil {
		hook(e)
	}
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func logLine(e Entry) string {
	var b strings.Builder
	b.WriteString("audit: " + e.Action)
	if e.Details != "" {
		b.WriteString(" [" + e.Details + "]")
	}
	if e.Cluster != "" {
		b.WriteString(" on " + e.Management + "/" + e.Namespace + "/" + e.Cluster)
	} else if e.Management != "" {
		b.WriteString(" on " + e.Management)
	}
	b.WriteString(" by " + e.User)
	if e.Role != "" {
		b.WriteString(" (" + e.Role + ")")
	}
	if e.IP != "" {
		b.WriteString(" from " + e.IP)
	}
	b.WriteString(": " + strings.ToUpper(e.Result))
	if e.Result != OK && e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// Filter selects entries; empty fields match everything.
type Filter struct {
	Management, Namespace, Cluster, User string
	// Visible: entries the requester may see.
	Visible func(Entry) bool
	Limit   int // default 500
}

// List returns the matching entries, newest first.
func (j *Journal) List(f Filter) []Entry {
	if f.Limit <= 0 {
		f.Limit = 500
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	out := []Entry{}
	for i := len(j.entries) - 1; i >= 0 && len(out) < f.Limit; i-- {
		e := j.entries[i]
		if (f.Management == "" || e.Management == f.Management) && (f.Namespace == "" || e.Namespace == f.Namespace) &&
			(f.Cluster == "" || e.Cluster == f.Cluster) && (f.User == "" || strings.EqualFold(e.User, f.User)) &&
			(f.Visible == nil || f.Visible(e)) {
			out = append(out, e)
		}
	}
	return out
}

// run writes the pending entries every few seconds, and prunes the old days once a day.
func (j *Journal) run(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	j.prune(ctx)
	for {
		select {
		case <-ctx.Done():
			j.flush(context.Background())
			return
		case <-j.wake:
			select { // batch the entries of a burst; on shutdown, write them at once
			case <-time.After(2 * time.Second):
				j.flush(ctx)
			case <-ctx.Done():
				j.flush(context.Background())
				return
			}
		case <-tick.C:
			j.flush(ctx)
			j.prune(ctx)
		}
	}
}

func (j *Journal) flush(ctx context.Context) {
	j.mu.Lock()
	batch := j.pending
	j.pending = nil
	j.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := j.backend.Append(wctx, batch); err != nil {
		log.Printf("audit: cannot persist %d entries (kept for a retry): %v", len(batch), err)
		j.mu.Lock()
		j.pending = append(batch, j.pending...)
		if len(j.pending) > j.keep { // the backend is down for long: keep the memory bounded
			j.pending = j.pending[len(j.pending)-j.keep:]
		}
		j.mu.Unlock()
	}
}

func (j *Journal) prune(ctx context.Context) {
	if j.retention < 0 {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := j.backend.Prune(pctx, Day(time.Now().Add(-j.retention))); err != nil {
		log.Printf("audit: cannot delete the old entries: %v", err)
	}
}

// Day is the persistence key of a time: YYYYMMDD (UTC).
func Day(t time.Time) string { return t.UTC().Format("20060102") }

// byDay groups entries by day, in day order.
func byDay(entries []Entry) ([]string, map[string][]Entry) {
	m := map[string][]Entry{}
	for _, e := range entries {
		d := Day(e.Time)
		m[d] = append(m[d], e)
	}
	days := make([]string, 0, len(m))
	for d := range m {
		days = append(days, d)
	}
	sort.Strings(days)
	return days, m
}

// encode returns entries as JSON lines.
func encode(entries []Entry) []byte {
	var b []byte
	for _, e := range entries {
		line, _ := json.Marshal(e)
		b = append(append(b, line...), '\n')
	}
	return b
}

// decode reads JSON lines, skipping the invalid ones.
func decode(b []byte) []Entry {
	var out []Entry
	for _, line := range strings.Split(string(b), "\n") {
		var e Entry
		if strings.TrimSpace(line) != "" && json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}
