package core

import (
	"fmt"

	"capi-dashboard/internal/health"
)

var severity = map[string]int{health.Healthy: 0, health.Suspended: 1, health.Unknown: 2, health.Progressing: 3, health.Missing: 4, health.Degraded: 5}

// Worst returns the most severe state.
func Worst(states ...string) string {
	out := health.Healthy
	for _, s := range states {
		if severity[s] > severity[out] {
			out = s
		}
	}
	return out
}

// ControllerHealth computes the health of a controller Deployment.
func ControllerHealth(desired, ready, updated int32, available bool, crashing bool) string {
	switch {
	case crashing:
		return health.Degraded
	case desired == 0:
		return health.Suspended
	case ready >= desired && updated >= desired && available:
		return health.Healthy
	case updated < desired:
		return health.Progressing
	case ready == 0:
		return health.Degraded
	default:
		return health.Progressing
	}
}

// FinalizeManagement aggregates node and component health and lists the problems.
func FinalizeManagement(m *Management) {
	if m.Problems == nil {
		m.Problems = []string{}
	}
	if m.Nodes == nil {
		m.Nodes = []WorkloadNode{}
	}
	if m.Components == nil {
		m.Components = []Component{}
	}
	if m.ControlPlane == nil {
		m.ControlPlane = []ControlPlanePod{}
	}
	if m.Leaders == nil {
		m.Leaders = []Leader{}
	}
	if m.Webhooks == nil {
		m.Webhooks = []Webhook{}
	}
	if m.Warnings == nil {
		m.Warnings = []Event{}
	}
	states := []string{}
	for _, n := range m.Nodes {
		if !n.Ready {
			states = append(states, health.Degraded)
			m.Problems = append(m.Problems, fmt.Sprintf("Node %s is not ready", n.Name))
		}
	}
	for i := range m.Components {
		c := &m.Components[i]
		if len(c.Controllers) == 0 {
			c.Health = health.Missing
			c.Message = "no controller found in namespace " + c.Namespace
		} else {
			hs := []string{}
			for _, ctl := range c.Controllers {
				hs = append(hs, ctl.Health)
				if ctl.Health != health.Healthy {
					msg := fmt.Sprintf("%s/%s: %d/%d ready", c.Namespace, ctl.Name, ctl.Ready, ctl.Desired)
					for _, p := range ctl.Pods {
						if p.Reason != "" {
							msg += fmt.Sprintf(" (%s: %s)", p.Name, p.Reason)
							break
						}
					}
					if c.Message == "" {
						c.Message = msg
					}
				}
			}
			c.Health = Worst(hs...)
		}
		if c.Health != health.Healthy {
			m.Problems = append(m.Problems, fmt.Sprintf("%s (%s): %s", c.Name, c.Type, c.Message))
		}
		states = append(states, c.Health)
	}
	states = append(states, diagnosticsProblems(m)...)
	if m.Health == "" {
		m.Health = Worst(states...)
	}
}

// diagnosticsProblems turns the deep diagnostics (API server, control plane, etcd, leaders, webhooks) into problems.
func diagnosticsProblems(m *Management) []string {
	states := []string{}
	bad := func(format string, a ...any) {
		states = append(states, health.Degraded)
		m.Problems = append(m.Problems, fmt.Sprintf(format, a...))
	}
	if a := m.APIServer; a != nil {
		if a.Error == "" && !a.Ready {
			failed := []string{}
			for _, c := range a.Checks {
				if !c.OK {
					failed = append(failed, c.Name)
				}
			}
			bad("API server not ready: failed checks %v", failed)
		}
		switch {
		case a.CertNotAfter == "":
		case a.CertDaysLeft < 0:
			bad("API server certificate EXPIRED on %s", a.CertNotAfter)
		case a.CertDaysLeft < 7:
			bad("API server certificate expires in %d day(s)", a.CertDaysLeft)
		case a.CertDaysLeft < 30:
			m.Problems = append(m.Problems, fmt.Sprintf("API server certificate expires in %d days: plan its renewal", a.CertDaysLeft))
		}
		if a.Instances > 0 && a.LiveInstances < a.Instances {
			bad("Only %d of %d API servers are live (identity lease renewed)", a.LiveInstances, a.Instances)
		}
	}
	for _, p := range m.ControlPlane {
		// Pods of a NotReady node are already reported with their node.
		if !p.Ready && !p.Stale {
			reason := p.Reason
			if reason == "" {
				reason = "not ready"
			}
			bad("Control plane: %s on %s is %s", p.Component, p.Node, reason)
		}
	}
	if e := m.Etcd; e != nil && e.Visible {
		problems, notes := e.Assess()
		for _, p := range problems {
			bad("%s", p)
		}
		m.Problems = append(m.Problems, notes...)
		states = append(states, e.Health)
	}
	for _, l := range m.Leaders {
		if l.Stale {
			bad("No active leader for %s (lease %s/%s not renewed)", l.Component, l.Namespace, l.Lease)
		}
	}
	for _, w := range m.Webhooks {
		if w.Health != health.Healthy {
			states = append(states, w.Health)
			m.Problems = append(m.Problems, fmt.Sprintf("Webhook %s: %s", w.Name, w.Message))
		}
	}
	return states
}

// Assess sets the health of an etcd cluster and returns its problems (they degrade it) and notes (they do not).
// Used for management and workload clusters.
func (e *Etcd) Assess() (problems, notes []string) {
	if len(e.Members) == 0 {
		if e.Message != "" {
			notes = append(notes, "etcd: "+e.Message)
		}
		e.Health = health.Unknown
		return
	}
	e.Health = health.Healthy
	bad := func(format string, a ...any) {
		problems = append(problems, fmt.Sprintf(format, a...))
		e.Health = health.Degraded
	}
	if e.Healthy < e.Quorum {
		bad("etcd has LOST QUORUM: %d of %d members healthy (%d needed)", e.Healthy, len(e.Members), e.Quorum)
	} else if e.Healthy < len(e.Members) {
		bad("etcd: %d of %d members healthy, fault tolerance %d", e.Healthy, len(e.Members), e.FaultTolerance)
	}
	if e.Leader == "" {
		bad("etcd has no leader")
	}
	for _, mb := range e.Members {
		if !mb.Healthy && mb.Error != "" {
			notes = append(notes, fmt.Sprintf("etcd member %s: %s", mb.Name, mb.Error))
		}
		for _, a := range mb.Alarms {
			bad("etcd member %s has alarm %s", mb.Name, a)
		}
		if mb.DBQuota > 0 && mb.DBSize*100/mb.DBQuota >= 80 {
			bad("etcd member %s database is %d%% of its quota", mb.Name, mb.DBSize*100/mb.DBQuota)
		}
		for _, w := range mb.Warnings {
			notes = append(notes, fmt.Sprintf("etcd member %s: %s", mb.Name, w))
		}
	}
	return
}
