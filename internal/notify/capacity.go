package notify

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"capi-dashboard/internal/core"
)

// CatCapacity: nodes of workload clusters saturated (CPU or memory ≥ 90 % used or requested, or a pressure
// condition), then back to normal. Opt-in: it reads every workload cluster through its kubeconfig.
const CatCapacity = "capacity"

// MetricsSource adds the metrics of a workload cluster to Source.
type MetricsSource interface {
	Source
	Metrics(ctx context.Context, management, namespace, name string) (*core.Metrics, error)
}

// CapacityWatcher polls the metrics of the healthy and degraded workload clusters and notifies saturated nodes.
type CapacityWatcher struct {
	n     *Notifier
	src   MetricsSource
	mu    sync.Mutex
	state map[string]*nodeState // management/namespace/cluster/node
}

type nodeState struct {
	polls    int
	notified bool
	seen     bool
}

func NewCapacityWatcher(n *Notifier, src MetricsSource) *CapacityWatcher {
	return &CapacityWatcher{n: n, src: src, state: map[string]*nodeState{}}
}

// Run polls every interval until ctx is done (nothing when the category is not wanted).
func (w *CapacityWatcher) Run(ctx context.Context, interval time.Duration) {
	if !w.n.Wants(CatCapacity) {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(StartupGrace):
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		w.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll reads the metrics of every cluster (4 at a time) and notifies the nodes saturated for Hold polls.
func (w *CapacityWatcher) Poll(ctx context.Context) {
	list, _ := w.src.Clusters()
	envs := w.src.Envs()
	w.mu.Lock()
	for _, st := range w.state {
		st.seen = false
	}
	w.mu.Unlock()
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, c := range list {
		if c.Deleting || (c.Health != "Healthy" && c.Health != "Degraded") {
			// Being created or unreachable: keep what is known of its nodes.
			w.mu.Lock()
			prefix := c.Management + "/" + c.Namespace + "/" + c.Name + "/"
			for k, st := range w.state {
				if strings.HasPrefix(k, prefix) {
					st.seen = true
				}
			}
			w.mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			m, err := w.src.Metrics(cctx, c.Management, c.Namespace, c.Name)
			prefix := c.Management + "/" + c.Namespace + "/" + c.Name + "/"
			w.mu.Lock()
			defer w.mu.Unlock()
			if err != nil {
				for k, st := range w.state {
					if strings.HasPrefix(k, prefix) {
						st.seen = true
					}
				}
				return
			}
			where := fmt.Sprintf("%s/%s on %s", c.Namespace, c.Name, c.Management)
			for _, n := range m.Nodes {
				key := prefix + n.Name
				st := w.state[key]
				if st == nil {
					st = &nodeState{}
					w.state[key] = st
				}
				st.seen = true
				base := Event{Category: CatCapacity, Management: c.Management, Env: envs[c.Management], Namespace: c.Namespace, Cluster: c.Name}
				if _, sat := m.Saturated[n.Name]; sat {
					st.polls++
					if st.polls >= Hold && !st.notified {
						st.notified = true
						var lines []string
						for _, p := range m.Problems {
							if strings.HasPrefix(p, "Node "+n.Name+":") {
								lines = append(lines, strings.TrimPrefix(p, "Node "+n.Name+": "))
							}
						}
						e := base
						e.Kind, e.Severity = "node.saturated", Warning
						e.Title = fmt.Sprintf("Node %s of cluster %s is saturated", n.Name, where)
						e.Text = strings.Join(lines, "; ") + ". Add workers (scale the MachineDeployment) or lower the requests of its pods."
						w.n.Notify(e)
					}
				} else {
					st.polls = 0
					if st.notified {
						st.notified = false
						e := base
						e.Kind, e.Severity = "node.recovered", Info
						e.Title = fmt.Sprintf("Node %s of cluster %s is no longer saturated", n.Name, where)
						w.n.Notify(e)
					}
				}
			}
		}()
	}
	wg.Wait()
	w.mu.Lock()
	for k, st := range w.state {
		if !st.seen {
			delete(w.state, k)
		}
	}
	w.mu.Unlock()
}
