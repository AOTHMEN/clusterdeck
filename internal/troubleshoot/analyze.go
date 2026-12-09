package troubleshoot

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// Snapshot: what the analysis reads from a workload cluster. Errors: the lists that could not be read.
type Snapshot struct {
	Nodes           []corev1.Node
	Pods            []corev1.Pod
	Events          []corev1.Event
	Services        []corev1.Service
	EndpointSlices  []discoveryv1.EndpointSlice
	PVCs            []corev1.PersistentVolumeClaim
	NetworkPolicies []networkingv1.NetworkPolicy
	Errors          []string
	// Unreachable: the error connecting to the cluster, if it could not be read at all.
	Unreachable string
}

// CAPIObject: a Cluster API object of the cluster that is not healthy (from the resource tree of the console).
type CAPIObject struct {
	Kind, Namespace, Name, Health, Message string
}

// Affected: one object with the problem, and what shows it.
type Affected struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Node      string `json:"node,omitempty"`
	Evidence  string `json:"evidence"`
}

// Finding: one problem found, the objects that have it, and how to fix it.
type Finding struct {
	Rule     string     `json:"rule"`
	Title    string     `json:"title"`
	Severity string     `json:"severity"`
	Category string     `json:"category"`
	Affected []Affected `json:"affected"`
	Total    int        `json:"total"` // objects affected (Affected keeps the first 20)
	Cause    string     `json:"cause"`
	Fix      []string   `json:"fix"`
	Commands []string   `json:"commands"` // for the first object affected
}

// Report: the findings, the most severe first, and what was checked.
type Report struct {
	Findings []Finding      `json:"findings"`
	Checked  map[string]int `json:"checked"`
	Errors   []string       `json:"errors,omitempty"`
	Time     string         `json:"time"`
}

// signal: an object, a reason, a message: what the rules are matched against.
type signal struct {
	Affected
	reason, container, workload, cluster string
}

func (r *Rule) matches(reason, msg string) bool {
	if len(r.Reasons) == 0 && r.Match == nil {
		return false
	}
	if len(r.Reasons) > 0 && !contains(r.Reasons, reason) {
		return false
	}
	return r.Match == nil || r.Match.MatchString(msg)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// ruleFor returns the first rule that explains (reason, message), or nil.
func ruleFor(reason, msg string) *Rule {
	for _, r := range Rules {
		if r.matches(reason, msg) {
			return r
		}
	}
	return nil
}

var cniPod = regexp.MustCompile(`^(calico-node|cilium|kube-flannel|weave-net|antrea-agent|kube-router|kube-proxy|canal)-[a-z0-9]{4,6}$`)

// Analyze finds the known problems in a cluster.
func Analyze(s *Snapshot, capi []CAPIObject, cluster string, now time.Time) *Report {
	var sigs []signal
	add := func(sg signal) { sigs = append(sigs, sg) }
	if s == nil {
		s = &Snapshot{}
	}
	if s.Unreachable != "" {
		reason := "ClusterUnreachable"
		if ruleFor("", s.Unreachable) != nil { // an expired certificate, Unauthorized…: the more precise rule
			reason = ""
		}
		add(signal{Affected: Affected{Kind: "Cluster", Name: cluster, Evidence: s.Unreachable}, reason: reason, cluster: cluster})
	}
	for _, o := range capi {
		add(signal{Affected: Affected{Kind: o.Kind, Namespace: o.Namespace, Name: o.Name, Evidence: strings.TrimSpace(o.Health + ": " + o.Message)},
			reason: "CAPIProblem", cluster: cluster})
	}

	// ---- nodes ----
	for _, n := range s.Nodes {
		obj := Affected{Kind: "Node", Name: n.Name, Node: n.Name}
		for _, c := range n.Status.Conditions {
			msg := strings.TrimSpace(c.Reason + ": " + c.Message)
			switch {
			case c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue:
				add(signal{Affected: with(obj, "NotReady · "+msg), reason: "NodeNotReady"})
			case c.Type == corev1.NodeMemoryPressure && c.Status == corev1.ConditionTrue:
				add(signal{Affected: with(obj, msg), reason: "NodeMemoryPressure"})
			case c.Type == corev1.NodeDiskPressure && c.Status == corev1.ConditionTrue:
				add(signal{Affected: with(obj, msg), reason: "NodeDiskPressure"})
			case c.Type == corev1.NodePIDPressure && c.Status == corev1.ConditionTrue:
				add(signal{Affected: with(obj, msg), reason: "NodePIDPressure"})
			case c.Type == corev1.NodeNetworkUnavailable && c.Status == corev1.ConditionTrue:
				add(signal{Affected: with(obj, "NetworkUnavailable · "+msg), reason: "NodeNetworkUnavailable"})
			}
		}
		for _, t := range n.Spec.Taints {
			if t.Key == "node.cloudprovider.kubernetes.io/uninitialized" && now.Sub(n.CreationTimestamp.Time) > 10*time.Minute {
				add(signal{Affected: with(obj, fmt.Sprintf("taint node.cloudprovider.kubernetes.io/uninitialized for %s, no providerID", age(now.Sub(n.CreationTimestamp.Time)))), reason: "NodeUninitialized"})
			}
		}
		if n.Spec.Unschedulable {
			add(signal{Affected: with(obj, "SchedulingDisabled (cordoned)"), reason: "NodeCordoned"})
		}
	}

	// ---- pods ----
	pods := map[string]*corev1.Pod{}
	dnsTotal, dnsReady := 0, 0
	for i := range s.Pods {
		p := &s.Pods[i]
		pods[p.Namespace+"/"+p.Name] = p
		obj := Affected{Kind: "Pod", Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName}
		wl := workloadOf(p)
		ready := podReady(p)
		if p.Namespace == "kube-system" && p.Labels["k8s-app"] == "kube-dns" && p.DeletionTimestamp == nil {
			dnsTotal++
			if ready {
				dnsReady++
			}
		}
		if p.DeletionTimestamp != nil {
			if now.Sub(p.DeletionTimestamp.Time) > 5*time.Minute {
				add(signal{Affected: with(obj, fmt.Sprintf("Terminating for %s", age(now.Sub(p.DeletionTimestamp.Time)))), reason: "PodTerminating", workload: wl})
			}
			continue
		}
		if p.Status.Phase == corev1.PodSucceeded {
			continue
		}
		if p.Status.Phase == corev1.PodFailed {
			if p.Status.Reason == "Evicted" {
				add(signal{Affected: with(obj, "Evicted · "+p.Status.Message), reason: "Evicted", workload: wl})
			}
			continue
		}
		if cniPod.MatchString(p.Name) && (p.Namespace == "kube-system" || strings.Contains(p.Namespace, "calico") || strings.Contains(p.Namespace, "cilium") || strings.Contains(p.Namespace, "flannel")) {
			if !ready && now.Sub(p.CreationTimestamp.Time) > 2*time.Minute {
				add(signal{Affected: with(obj, "not Ready on node "+p.Spec.NodeName+" · "+containerProblem(p)), reason: "CNIPodNotReady", workload: wl})
			}
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
				add(signal{Affected: with(obj, c.Message), reason: firstOf(c.Reason, "Unschedulable"), workload: wl})
			}
		}
		statuses := append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...)
		problem := false
		for _, cs := range statuses {
			sg := signal{Affected: obj, container: cs.Name, workload: wl}
			last := cs.LastTerminationState.Terminated
			switch {
			case cs.State.Terminated != nil && cs.State.Terminated.Reason == "OOMKilled",
				cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" && last != nil && last.Reason == "OOMKilled":
				sg.reason, sg.Evidence = "OOMKilled", fmt.Sprintf("container %s: OOMKilled (exit code 137), %d restarts", cs.Name, cs.RestartCount)
			case cs.State.Waiting != nil && cs.State.Waiting.Reason != "" && cs.State.Waiting.Reason != "ContainerCreating" && cs.State.Waiting.Reason != "PodInitializing":
				sg.reason = cs.State.Waiting.Reason
				sg.Evidence = fmt.Sprintf("container %s: %s · %s", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
				if last != nil {
					sg.Evidence += fmt.Sprintf(" · last exit code %d (%s)", last.ExitCode, firstOf(last.Reason, "Error"))
					if last.Message != "" {
						sg.Evidence += ": " + last.Message
					}
				}
			case cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 && cs.State.Terminated.Reason != "Completed":
				t := cs.State.Terminated
				sg.reason, sg.Evidence = firstOf(t.Reason, "Error"), fmt.Sprintf("container %s: exit code %d (%s) %s", cs.Name, t.ExitCode, t.Reason, t.Message)
			default:
				continue
			}
			sg.Evidence = strings.TrimSpace(strings.TrimRight(sg.Evidence, " ·"))
			problem = true
			add(sg)
		}
		if !problem && !ready && p.Status.Phase == corev1.PodRunning && now.Sub(p.CreationTimestamp.Time) > 2*time.Minute {
			add(signal{Affected: with(obj, "Running, not Ready ("+readyCount(p)+")"), reason: "PodNotReady", workload: wl})
		}
	}
	if dnsTotal == 0 && len(s.Pods) > 0 {
		add(signal{Affected: Affected{Kind: "Deployment", Namespace: "kube-system", Name: "coredns", Evidence: "no CoreDNS pod (k8s-app=kube-dns) in kube-system"}, reason: "DNSNotReady"})
	} else if dnsTotal > 0 && dnsReady == 0 {
		add(signal{Affected: Affected{Kind: "Deployment", Namespace: "kube-system", Name: "coredns", Evidence: fmt.Sprintf("0/%d CoreDNS pods Ready", dnsTotal)}, reason: "DNSNotReady"})
	}

	// ---- warning events of the last hour ----
	for _, e := range s.Events {
		if e.Type != corev1.EventTypeWarning || now.Sub(eventTime(e)) > time.Hour {
			continue
		}
		io := e.InvolvedObject
		obj := Affected{Kind: io.Kind, Namespace: io.Namespace, Name: io.Name, Evidence: e.Reason + " · " + e.Message}
		if e.Count > 1 {
			obj.Evidence += fmt.Sprintf(" (×%d)", e.Count)
		}
		sg := signal{Affected: obj, reason: e.Reason}
		if io.Kind == "Pod" {
			p := pods[io.Namespace+"/"+io.Name]
			if p == nil {
				continue // gone since
			}
			sg.Node, sg.workload = p.Spec.NodeName, workloadOf(p)
			if len(p.Spec.Containers) > 0 {
				sg.container = p.Spec.Containers[0].Name
			}
			if m := regexp.MustCompile(`container[= ]"?([a-z0-9-]+)`).FindStringSubmatch(e.Message); m != nil {
				sg.container = m[1]
			}
			if io.FieldPath != "" {
				if m := regexp.MustCompile(`spec\.(?:init)?[cC]ontainers\{(.+)\}`).FindStringSubmatch(io.FieldPath); m != nil {
					sg.container = m[1]
				}
			}
		}
		if io.Kind == "Node" {
			sg.Node = io.Name
		}
		add(sg)
	}

	// ---- services without endpoints ----
	ready := map[string]int{}
	for _, sl := range s.EndpointSlices {
		svc := sl.Labels[discoveryv1.LabelServiceName]
		for _, ep := range sl.Endpoints {
			if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
				ready[sl.Namespace+"/"+svc]++
			}
		}
	}
	for _, svc := range s.Services {
		if svc.Spec.Type == corev1.ServiceTypeExternalName || len(svc.Spec.Selector) == 0 || ready[svc.Namespace+"/"+svc.Name] > 0 {
			continue
		}
		sel := labels.SelectorFromSet(svc.Spec.Selector)
		matched := 0
		for _, p := range s.Pods {
			if p.Namespace == svc.Namespace && p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed && sel.Matches(labels.Set(p.Labels)) {
				matched++
			}
		}
		obj := Affected{Kind: "Service", Namespace: svc.Namespace, Name: svc.Name}
		if matched == 0 {
			add(signal{Affected: with(obj, "selector "+sel.String()+" matches no pod"), reason: "ServiceNoMatchingPods"})
		} else {
			add(signal{Affected: with(obj, fmt.Sprintf("selector %s matches %d pod(s), none Ready", sel.String(), matched)), reason: "ServiceNoReadyEndpoints"})
		}
	}

	// ---- volumes ----
	for _, c := range s.PVCs {
		if c.Status.Phase == corev1.ClaimPending && now.Sub(c.CreationTimestamp.Time) > 2*time.Minute {
			sc := "default StorageClass"
			if c.Spec.StorageClassName != nil {
				sc = "StorageClass " + *c.Spec.StorageClassName
			}
			add(signal{Affected: Affected{Kind: "PersistentVolumeClaim", Namespace: c.Namespace, Name: c.Name, Evidence: "Pending for " + age(now.Sub(c.CreationTimestamp.Time)) + " (" + sc + ")"}, reason: "PVCPending"})
		}
	}

	// ---- network policies that deny everything by default ----
	for _, np := range s.NetworkPolicies {
		if len(np.Spec.PodSelector.MatchLabels) > 0 || len(np.Spec.PodSelector.MatchExpressions) > 0 {
			continue
		}
		obj := Affected{Kind: "NetworkPolicy", Namespace: np.Namespace, Name: np.Name}
		for _, t := range np.Spec.PolicyTypes {
			if t == networkingv1.PolicyTypeIngress && len(np.Spec.Ingress) == 0 {
				add(signal{Affected: with(obj, "every pod of "+np.Namespace+": Ingress, no rule (deny all incoming)"), reason: "DefaultDenyIngress"})
			}
			if t == networkingv1.PolicyTypeEgress && len(np.Spec.Egress) == 0 {
				add(signal{Affected: with(obj, "every pod of "+np.Namespace+": Egress, no rule (deny all outgoing, DNS included)"), reason: "DefaultDenyEgress"})
			}
		}
		if len(np.Spec.PolicyTypes) == 0 && len(np.Spec.Ingress) == 0 { // no policyTypes: Ingress
			add(signal{Affected: with(obj, "every pod of "+np.Namespace+": no ingress rule (deny all incoming)"), reason: "DefaultDenyIngress"})
		}
	}

	rep := &Report{Findings: group(sigs), Errors: s.Errors, Time: now.UTC().Format(time.RFC3339),
		Checked: map[string]int{"nodes": len(s.Nodes), "pods": len(s.Pods), "events": len(s.Events), "services": len(s.Services),
			"volumes": len(s.PVCs), "networkPolicies": len(s.NetworkPolicies), "clusterApiObjects": len(capi)}}
	return rep
}

// group matches the signals to the rules and groups them by rule; a generic rule is dropped for an object that a
// specific rule explains, and the same object is listed once per rule.
func group(sigs []signal) []Finding {
	type hit struct {
		r  *Rule
		sg signal
	}
	var hits []hit
	specific := map[string]bool{}
	for _, sg := range sigs {
		r := ruleFor(sg.reason, sg.Evidence)
		if r == nil {
			continue
		}
		hits = append(hits, hit{r, sg})
		if !r.Generic {
			specific[sg.Kind+"/"+sg.Namespace+"/"+sg.Name] = true
		}
	}
	byRule := map[string]*Finding{}
	var order []string
	seen := map[string]bool{}
	for _, h := range hits {
		key := h.sg.Kind + "/" + h.sg.Namespace + "/" + h.sg.Name
		if h.r.Generic && specific[key] || seen[h.r.ID+"|"+key] {
			continue
		}
		seen[h.r.ID+"|"+key] = true
		f := byRule[h.r.ID]
		if f == nil {
			f = &Finding{Rule: h.r.ID, Title: h.r.Title, Severity: h.r.Severity, Category: h.r.Category, Cause: h.r.Cause,
				Fix: fill(h.r.Fix, h.sg), Commands: fill(h.r.Commands, h.sg), Affected: []Affected{}}
			byRule[h.r.ID] = f
			order = append(order, h.r.ID)
		}
		f.Total++
		if len(f.Affected) < 20 {
			a := h.sg.Affected
			if len(a.Evidence) > 600 {
				a.Evidence = a.Evidence[:600] + "…"
			}
			f.Affected = append(f.Affected, a)
		}
	}
	out := make([]Finding, 0, len(order))
	for _, id := range order {
		out = append(out, *byRule[id])
	}
	rank := map[string]int{Critical: 0, Warning: 1, Info: 2}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Severity] != rank[out[j].Severity] {
			return rank[out[i].Severity] < rank[out[j].Severity]
		}
		return out[i].Total > out[j].Total
	})
	return out
}

// fill replaces the placeholders of the commands with the object.
func fill(list []string, sg signal) []string {
	out := make([]string, 0, len(list))
	val := func(v, def string) string {
		if v == "" {
			return def
		}
		return v
	}
	cluster := sg.cluster
	if cluster == "" {
		cluster = "<cluster>"
	}
	r := strings.NewReplacer("{ns}", val(sg.Namespace, "<namespace>"), "{name}", val(sg.Name, "<name>"), "{node}", val(sg.Node, "<node>"),
		"{container}", val(sg.container, "<container>"), "{workload}", val(sg.workload, "deploy/<name>"), "{kind}", strings.ToLower(val(sg.Kind, "<kind>")),
		"{cluster}", cluster)
	for _, c := range list {
		c = r.Replace(c)
		if sg.Namespace == "" && sg.Kind != "" { // a cluster-scoped object: no namespace flag
			c = strings.ReplaceAll(c, " -n <namespace>", "")
		}
		out = append(out, c)
	}
	return out
}

func with(a Affected, evidence string) Affected {
	a.Evidence = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(evidence), ":"))
	return a
}

func firstOf(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func readyCount(p *corev1.Pod) string {
	n := 0
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			n++
		}
	}
	return fmt.Sprintf("%d/%d containers ready", n, len(p.Spec.Containers))
}

func containerProblem(p *corev1.Pod) string {
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Waiting != nil {
			return cs.Name + ": " + strings.TrimSpace(cs.State.Waiting.Reason+" "+cs.State.Waiting.Message)
		}
		if !cs.Ready {
			return cs.Name + ": not ready, " + fmt.Sprint(cs.RestartCount) + " restarts"
		}
	}
	return string(p.Status.Phase)
}

var rsHash = regexp.MustCompile(`^(.+)-[a-z0-9]{6,10}$`)

// workloadOf: "deploy/x", "sts/x", "ds/x" for kubectl, from the owner of the pod.
func workloadOf(p *corev1.Pod) string {
	for _, o := range p.OwnerReferences {
		switch o.Kind {
		case "ReplicaSet":
			if m := rsHash.FindStringSubmatch(o.Name); m != nil {
				return "deploy/" + m[1]
			}
			return "rs/" + o.Name
		case "StatefulSet":
			return "sts/" + o.Name
		case "DaemonSet":
			return "ds/" + o.Name
		case "Job":
			return "job/" + o.Name
		}
	}
	return ""
}

func eventTime(e corev1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.FirstTimestamp.Time
}

func age(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}
