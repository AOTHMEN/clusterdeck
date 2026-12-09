package notify

import (
	"context"
	"fmt"
	"strings"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

// Source lists the workload clusters of every management cluster, with the unreachable management clusters
// (hub.Registry.Clusters), and the environment of each management cluster (hub.Registry.Envs).
type Source interface {
	Clusters() ([]core.ClusterSummary, map[string]string)
	Envs() map[string]string
}

// Hold: polls a state must last before it is notified (a cluster Degraded for a moment, a management cluster
// missing one poll, are not worth a message).
const Hold = 2

// certificate levels: 30 days, 7 days, 1 day, expired.
var certLevels = []struct {
	days     int
	severity string
}{{30, Warning}, {7, Warning}, {1, Critical}, {0, Critical}}

func certLevel(days *int) int {
	if days == nil {
		return 0
	}
	l := 0
	for i, c := range certLevels {
		if *days <= c.days {
			l = i + 1
		}
	}
	return l
}

type clusterState struct {
	health   string
	degraded int  // consecutive polls Degraded
	notified bool // "Degraded" was notified (or the cluster was already Degraded when the watcher started)
	cert     int  // certificate level reached
}

type mgmtState struct {
	down     int
	notified bool
}

// Watcher compares the clusters between two polls and notifies the changes worth a message.
type Watcher struct {
	n        *Notifier
	src      Source
	started  bool
	clusters map[string]*clusterState
	mgmts    map[string]*mgmtState
}

func NewWatcher(n *Notifier, src Source) *Watcher {
	return &Watcher{n: n, src: src, clusters: map[string]*clusterState{}, mgmts: map[string]*mgmtState{}}
}

// StartupGrace: the caches of the management clusters fill up after a start; the first poll waits for them,
// or every management cluster would look unreachable, then back.
var StartupGrace = 90 * time.Second

// Run polls every interval until ctx is done.
func (w *Watcher) Run(ctx context.Context, interval time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(StartupGrace):
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		w.Poll()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll runs one comparison. The first one only records the current state: a restart of the console does not
// repeat the messages already sent.
func (w *Watcher) Poll() {
	list, errs := w.src.Clusters()
	envs := w.src.Envs()
	first := !w.started
	w.started = true

	for m, msg := range errs {
		st := w.mgmts[m]
		if st == nil {
			st = &mgmtState{}
			w.mgmts[m] = st
		}
		st.down++
		if first {
			st.notified = true
		}
		if st.down >= Hold && !st.notified {
			st.notified = true
			w.n.Notify(Event{Kind: "management.unreachable", Category: CatHealth, Severity: Critical, Management: m, Env: envs[m],
				Title: fmt.Sprintf("Management cluster %s is unreachable", m),
				Text:  "Its workload clusters are not watched until it is back: " + msg})
		}
	}
	for m, st := range w.mgmts {
		if _, down := errs[m]; down {
			continue
		}
		if st.notified && !first {
			w.n.Notify(Event{Kind: "management.recovered", Category: CatHealth, Severity: Info, Management: m, Env: envs[m],
				Title: fmt.Sprintf("Management cluster %s is reachable again", m)})
		}
		delete(w.mgmts, m)
	}

	seen := map[string]bool{}
	for _, c := range list {
		if c.Deleting {
			continue
		}
		key := c.Management + "/" + c.Namespace + "/" + c.Name
		seen[key] = true
		st := w.clusters[key]
		if st == nil {
			st = &clusterState{cert: certLevel(c.CertificatesDaysLeft)}
			w.clusters[key] = st
			if first && c.Health == "Degraded" {
				st.notified = true
			}
		}
		base := Event{Category: CatHealth, Management: c.Management, Env: envs[c.Management], Namespace: c.Namespace, Cluster: c.Name}
		where := fmt.Sprintf("%s/%s on %s", c.Namespace, c.Name, c.Management)

		if c.Health == "Degraded" {
			st.degraded++
			if st.degraded >= Hold && !st.notified {
				st.notified = true
				e := base
				e.Kind, e.Severity = "cluster.degraded", Critical
				e.Title = "Cluster " + where + " is Degraded"
				e.Text = c.Message
				w.n.Notify(e)
			}
		} else {
			st.degraded = 0
			if c.Health == "Healthy" && st.notified {
				st.notified = false
				e := base
				e.Kind, e.Severity = "cluster.recovered", Info
				e.Title = "Cluster " + where + " is Healthy again"
				w.n.Notify(e)
			}
		}
		st.health = c.Health

		if l := certLevel(c.CertificatesDaysLeft); l > st.cert {
			st.cert = l
			e := base
			e.Category, e.Kind, e.Severity = CatCertificates, "certificates.expiring", certLevels[l-1].severity
			if *c.CertificatesDaysLeft <= 0 {
				e.Kind = "certificates.expired"
				e.Title = "Certificates of cluster " + where + " have expired"
				e.Text = "The API server rejects its clients. Renew them from the Maintenance tab of the cluster."
			} else {
				e.Title = fmt.Sprintf("Certificates of cluster %s expire in %d day(s)", where, *c.CertificatesDaysLeft)
				e.Text = "Expiry " + c.CertificatesExpiry + ". Renew them, or turn on the automatic renewal, from the Maintenance tab of the cluster."
			}
			w.n.Notify(e)
		} else if l < st.cert {
			st.cert = l // renewed: the thresholds count again
		}
	}
	// Forget the clusters that are gone (or being deleted), but not those of an unreachable management cluster.
	for key := range w.clusters {
		m := key[:strings.Index(key, "/")]
		if _, down := errs[m]; !seen[key] && !down {
			delete(w.clusters, key)
		}
	}
}

// AuditHook returns the audit journal callback that notifies the changes (category audit): every entry but the
// sign-ins and sign-outs, and the kubeconfig downloads.
func AuditHook(n *Notifier) func(audit.Entry) {
	return func(a audit.Entry) {
		if !n.Wants(CatAudit) || a.Action == "Sign-in" || a.Action == "Sign-out" || a.Action == "Download kubeconfig" ||
			a.Action == "Test notifications" {
			return
		}
		e := Event{Kind: "audit", Category: CatAudit, Severity: Info, Management: a.Management, Env: a.Env,
			Namespace: a.Namespace, Cluster: a.Cluster, Time: a.Time}
		switch a.Result {
		case audit.Denied:
			e.Severity = Warning
		case audit.Error:
			e.Severity = Warning
		}
		user := a.User
		if user == "" {
			user = "anonymous"
		}
		e.Title = fmt.Sprintf("%s: %s", user, a.Action)
		if a.Cluster != "" {
			e.Title += fmt.Sprintf(" on %s/%s (%s)", a.Namespace, a.Cluster, a.Management)
		} else if a.Management != "" {
			e.Title += " on " + a.Management
		}
		var parts []string
		if a.Details != "" {
			parts = append(parts, a.Details)
		}
		if a.Result != audit.OK && a.Result != "" {
			parts = append(parts, a.Result+": "+a.Message)
		}
		e.Text = strings.Join(parts, "\n")
		n.Notify(e)
	}
}
