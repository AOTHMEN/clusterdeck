package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	admv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/health"
)

// diagnose adds the deep diagnostics to m: control plane pods, API server, etcd, leader election, webhooks
// and recent warnings. Every check is independent: a failing or forbidden one never hides the others.
func (c *Client) diagnose(ctx context.Context, s *session, m *core.Management) {
	nodeReady := map[string]bool{}
	for _, n := range m.Nodes {
		nodeReady[n.Name] = n.Ready
	}
	// Namespaces that belong to the management stack, with a display name.
	compNS := map[string]string{}
	for _, comp := range m.Components {
		compNS[comp.Namespace] = firstNonEmpty(comp.Provider, comp.Name)
	}

	cpPods, err := s.kube.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "tier=control-plane"})
	if err != nil {
		m.Problems = append(m.Problems, "Control plane pods not checked: "+shortErr(err))
	} else {
		m.ControlPlane = controlPlanePods(cpPods.Items, nodeReady)
	}

	var wg sync.WaitGroup
	var liveAPIServers int
	leasesOK := false
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	run(func() { m.APIServer = apiServerStatus(ctx, s) })
	run(func() {
		if cpPods != nil {
			m.Etcd = c.etcdStatus(ctx, s, cpPods.Items, nodeReady)
		}
	})
	run(func() {
		var err error
		m.Leaders, liveAPIServers, err = leaders(ctx, s, compNS)
		if err != nil {
			m.Problems = append(m.Problems, "Leader election not checked: "+shortErr(err))
		} else {
			leasesOK = true
		}
	})
	var hookErr, evErr error
	run(func() { m.Webhooks, hookErr = webhooks(ctx, s, compNS) })
	run(func() { m.Warnings, evErr = warnings(ctx, s, compNS) })
	wg.Wait()
	if hookErr != nil {
		m.Problems = append(m.Problems, "Webhooks not checked: "+shortErr(hookErr))
	}
	if evErr != nil {
		m.Problems = append(m.Problems, "Warning events not read: "+shortErr(evErr))
	}

	// Who is the leader: mark the pods.
	leaderPods := map[string]bool{}
	for _, l := range m.Leaders {
		if l.Pod != "" && !l.Stale {
			leaderPods[l.Pod] = true
		}
	}
	for i := range m.Components {
		for j := range m.Components[i].Controllers {
			for k := range m.Components[i].Controllers[j].Pods {
				p := &m.Components[i].Controllers[j].Pods[k]
				p.Leader = leaderPods[p.Name]
			}
		}
	}
	for i := range m.ControlPlane {
		p := &m.ControlPlane[i]
		p.Leader = leaderPods[p.Pod]
		if p.Component == "etcd" && m.Etcd != nil {
			for _, mb := range m.Etcd.Members {
				if mb.IsLeader && mb.Pod == p.Pod {
					p.Leader = true
				}
			}
		}
		// Live API servers are only known when the identity leases are readable.
		if p.Component == "kube-apiserver" && m.APIServer != nil && leasesOK {
			m.APIServer.Instances++
		}
	}
	if m.APIServer != nil {
		m.APIServer.LiveInstances = liveAPIServers
	}
}

// ---------------- control plane ----------------

var cpOrder = map[string]int{"etcd": 0, "kube-apiserver": 1, "kube-controller-manager": 2, "kube-scheduler": 3}

func controlPlanePods(pods []corev1.Pod, nodeReady map[string]bool) []core.ControlPlanePod {
	out := []core.ControlPlanePod{}
	for _, p := range pods {
		sum := podSummary(p)
		cp := core.ControlPlanePod{Component: firstNonEmpty(p.Labels["component"], p.Name), Node: p.Spec.NodeName, Pod: p.Name,
			Namespace: p.Namespace, Ready: podReady(p), Restarts: sum.Restarts, Reason: sum.Reason, Created: sum.Created}
		if len(p.Spec.Containers) > 0 {
			cp.Version = imageTag(p.Spec.Containers[0].Image)
		}
		if ready, known := nodeReady[p.Spec.NodeName]; known && !ready {
			cp.Stale = true
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if cpOrder[a.Component] != cpOrder[b.Component] {
			return cpOrder[a.Component] < cpOrder[b.Component]
		}
		return a.Node < b.Node
	})
	return out
}

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// ---------------- API server ----------------

// apiServerStatus calls /readyz?verbose (allowed for every authenticated user) and reads the serving certificate.
func apiServerStatus(ctx context.Context, s *session) *core.APIServerStatus {
	a := &core.APIServerStatus{Checks: []core.APICheck{}}
	hc, err := rest.HTTPClientFor(s.short)
	if err != nil {
		a.Error = err.Error()
		return a
	}
	base, _, err := rest.DefaultServerUrlFor(s.short)
	if err != nil {
		a.Error = err.Error()
		return a
	}
	u := *base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/readyz"
	u.RawQuery = "verbose"
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	resp, err := hc.Do(req)
	if err != nil {
		a.Error = shortErr(err)
		return a
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		cert := resp.TLS.PeerCertificates[0]
		a.CertSubject, a.CertIssuer = cert.Subject.CommonName, cert.Issuer.CommonName
		a.CertNotAfter = cert.NotAfter.UTC().Format(time.RFC3339)
		a.CertDaysLeft = int(time.Until(cert.NotAfter).Hours() / 24)
		if time.Now().After(cert.NotAfter) {
			a.CertDaysLeft = -1
		}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.Error = fmt.Sprintf("/readyz: HTTP %d", resp.StatusCode)
		return a
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if len(line) > 3 && (strings.HasPrefix(line, "[+]") || strings.HasPrefix(line, "[-]")) {
			if f := strings.Fields(line[3:]); len(f) > 0 {
				a.Checks = append(a.Checks, core.APICheck{Name: f[0], OK: line[1] == '+'})
			}
		}
	}
	a.Ready = resp.StatusCode == http.StatusOK
	return a
}

// ---------------- leader election ----------------

// leaders returns the leader-election leases of the management stack (CAPI providers, cert-manager,
// kube-controller-manager, kube-scheduler) and the number of API servers with a fresh identity lease.
func leaders(ctx context.Context, s *session, compNS map[string]string) ([]core.Leader, int, error) {
	list, err := s.kube.CoordinationV1().Leases("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, 0, err
	}
	pods := map[string][]string{} // namespace -> pod names, to find the leader pod from the holder identity
	for ns := range compNS {
		if pl, err := s.kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{}); err == nil {
			for _, p := range pl.Items {
				pods[ns] = append(pods[ns], p.Name)
			}
		}
	}
	if pl, err := s.kube.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pl.Items {
			pods["kube-system"] = append(pods["kube-system"], p.Name)
		}
	}
	all := []string{}
	for _, names := range pods {
		all = append(all, names...)
	}

	now := time.Now()
	out, live := []core.Leader{}, 0
	for _, l := range list.Items {
		if l.Namespace == "kube-node-lease" {
			continue
		}
		holder := ""
		if l.Spec.HolderIdentity != nil {
			holder = *l.Spec.HolderIdentity
		}
		dur := int32(15)
		if l.Spec.LeaseDurationSeconds != nil {
			dur = *l.Spec.LeaseDurationSeconds
		}
		stale := holder == "" || l.Spec.RenewTime == nil || now.After(l.Spec.RenewTime.Add(time.Duration(dur)*time.Second+5*time.Second))
		if l.Labels["apiserver.kubernetes.io/identity"] != "" || (l.Namespace == "kube-system" && strings.HasPrefix(l.Name, "apiserver-")) {
			if !stale || (l.Spec.RenewTime != nil && now.Sub(l.Spec.RenewTime.Time) < time.Duration(dur)*time.Second*2) {
				live++
			}
			continue
		}
		comp, ok := compNS[l.Namespace]
		if l.Namespace == "kube-system" {
			comp, ok = l.Name, true
		}
		if !ok {
			continue
		}
		ld := core.Leader{Namespace: l.Namespace, Lease: l.Name, Component: comp, Holder: holder, DurationSec: dur, Stale: stale}
		if l.Spec.LeaseTransitions != nil {
			ld.Transitions = *l.Spec.LeaseTransitions
		}
		if l.Spec.RenewTime != nil {
			ld.Renewed = l.Spec.RenewTime.UTC().Format(time.RFC3339)
		}
		if l.Spec.AcquireTime != nil {
			ld.Acquired = l.Spec.AcquireTime.UTC().Format(time.RFC3339)
		}
		ld.Pod = holderPod(holder, l.Name, pods["kube-system"], all)
		out = append(out, ld)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Lease < out[j].Lease
	})
	return out, live, nil
}

// holderPod finds the pod behind a lease holder identity: "<pod>_<uuid>" for controller-runtime,
// "<node>_<uuid>" for kube-controller-manager / kube-scheduler (static pod "<component>-<node>").
func holderPod(holder, lease string, kubeSystem, all []string) string {
	id, _, _ := strings.Cut(holder, "_")
	if id == "" {
		return ""
	}
	static := lease + "-" + id
	for _, p := range kubeSystem {
		if p == static {
			return p
		}
	}
	best := ""
	for _, p := range all {
		if strings.HasPrefix(holder, p) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// ---------------- webhooks ----------------

type hookRef struct {
	svc *admv1.ServiceReference
	ca  []byte
	fp  *admv1.FailurePolicyType
}

// webhooks checks the admission webhooks served from the management stack namespaces: a webhook with
// no ready endpoint (failurePolicy Fail) blocks every create/update of the objects it validates.
func webhooks(ctx context.Context, s *session, compNS map[string]string) ([]core.Webhook, error) {
	vw, err := s.kube.AdmissionregistrationV1().ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	mw, err := s.kube.AdmissionregistrationV1().MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	endpoints := map[string]int{}
	ready := func(ns, name string) int {
		key := ns + "/" + name
		if n, ok := endpoints[key]; ok {
			return n
		}
		n := 0
		if sl, err := s.kube.DiscoveryV1().EndpointSlices(ns).List(ctx, metav1.ListOptions{LabelSelector: "kubernetes.io/service-name=" + name}); err == nil {
			for _, es := range sl.Items {
				for _, ep := range es.Endpoints {
					if ep.Conditions.Ready == nil || *ep.Conditions.Ready {
						n++
					}
				}
			}
		} else {
			n = -1 // unknown
		}
		endpoints[key] = n
		return n
	}
	out := []core.Webhook{}
	add := func(kind, name string, hooks []hookRef) {
		w := core.Webhook{Kind: kind, Name: name, Count: len(hooks), CABundle: true, Services: []string{}, Health: health.Healthy}
		svcs := map[string]bool{}
		for _, h := range hooks {
			if h.svc == nil {
				continue
			}
			if _, ok := compNS[h.svc.Namespace]; !ok {
				continue
			}
			svcs[h.svc.Namespace+"/"+h.svc.Name] = true
			if len(h.ca) == 0 {
				w.CABundle = false
			}
			if h.fp == nil || *h.fp == admv1.Fail {
				w.FailurePolicy = "Fail"
			} else if w.FailurePolicy == "" {
				w.FailurePolicy = "Ignore"
			}
		}
		if len(svcs) == 0 {
			return
		}
		msgs := []string{}
		for svc := range svcs {
			w.Services = append(w.Services, svc)
			ns, n, _ := strings.Cut(svc, "/")
			switch e := ready(ns, n); {
			case e < 0:
			case e == 0:
				w.Health = health.Degraded
				if w.FailurePolicy == "Fail" {
					msgs = append(msgs, "no ready endpoint behind "+svc+": creating or updating these objects fails")
				} else {
					msgs = append(msgs, "no ready endpoint behind "+svc+" (failurePolicy Ignore: validation is skipped)")
				}
			default:
				w.Endpoints += e
			}
		}
		sort.Strings(w.Services)
		if !w.CABundle {
			w.Health = health.Degraded
			msgs = append(msgs, "caBundle is empty (not injected by cert-manager cainjector?): the API server cannot call it")
		}
		w.Message = strings.Join(msgs, "; ")
		out = append(out, w)
	}
	for _, c := range vw.Items {
		hs := []hookRef{}
		for _, h := range c.Webhooks {
			hs = append(hs, hookRef{h.ClientConfig.Service, h.ClientConfig.CABundle, h.FailurePolicy})
		}
		add("Validating", c.Name, hs)
	}
	for _, c := range mw.Items {
		hs := []hookRef{}
		for _, h := range c.Webhooks {
			hs = append(hs, hookRef{h.ClientConfig.Service, h.ClientConfig.CABundle, h.FailurePolicy})
		}
		add("Mutating", c.Name, hs)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Health != out[j].Health {
			return out[i].Health == health.Degraded
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ---------------- warning events ----------------

// warnings returns the Warning events of the last hour in the management stack namespaces and kube-system.
func warnings(ctx context.Context, s *session, compNS map[string]string) ([]core.Event, error) {
	list, err := s.kube.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning", Limit: 1000})
	if err != nil {
		return nil, err
	}
	cut := time.Now().Add(-time.Hour)
	out := []core.Event{}
	for _, e := range list.Items {
		if _, ok := compNS[e.Namespace]; !ok && e.Namespace != "kube-system" {
			continue
		}
		last := eventLast(e)
		if last.Before(cut) {
			continue
		}
		out = append(out, core.Event{Namespace: e.Namespace, Object: e.InvolvedObject.Kind + "/" + e.InvolvedObject.Name,
			Type: e.Type, Reason: e.Reason, Message: e.Message, Count: max(e.Count, 1),
			Last: last.UTC().Format(time.RFC3339), Source: firstNonEmpty(e.Source.Component, e.ReportingController)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last > out[j].Last })
	if len(out) > 50 {
		out = out[:50]
	}
	return out, nil
}

func eventLast(e corev1.Event) time.Time {
	switch {
	case e.Series != nil && !e.Series.LastObservedTime.IsZero():
		return e.Series.LastObservedTime.Time
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

// ---------------- etcd ----------------

const etcdPKI = "/etc/kubernetes/pki/etcd"

// etcdID accepts etcd member IDs as JSON numbers (default) or hex strings (etcdctl --hex).
type etcdID uint64

func (i *etcdID) UnmarshalJSON(b []byte) error {
	str := strings.Trim(string(b), `"`)
	v, err := strconv.ParseUint(str, 10, 64)
	if err != nil {
		v, err = strconv.ParseUint(str, 16, 64)
	}
	*i = etcdID(v)
	return err
}
func (i etcdID) String() string { return fmt.Sprintf("%x", uint64(i)) }

type etcdStatusOut []struct {
	Endpoint string
	Status   struct {
		Header struct {
			ClusterID etcdID `json:"cluster_id"`
			MemberID  etcdID `json:"member_id"`
		} `json:"header"`
		Version          string   `json:"version"`
		DBSize           int64    `json:"dbSize"`
		DBSizeInUse      int64    `json:"dbSizeInUse"`
		DBSizeQuota      int64    `json:"dbSizeQuota"`
		Leader           etcdID   `json:"leader"`
		RaftIndex        uint64   `json:"raftIndex"`
		RaftTerm         uint64   `json:"raftTerm"`
		RaftAppliedIndex uint64   `json:"raftAppliedIndex"`
		Errors           []string `json:"errors"`
		IsLearner        bool     `json:"isLearner"`
	}
}

type etcdHealthOut []struct {
	Endpoint string `json:"endpoint"`
	Health   bool   `json:"health"`
	Took     string `json:"took"`
	Error    string `json:"error"`
}

type etcdMemberList struct {
	Header struct {
		ClusterID etcdID `json:"cluster_id"`
	} `json:"header"`
	Members []struct {
		ID         etcdID   `json:"ID"`
		Name       string   `json:"name"`
		PeerURLs   []string `json:"peerURLs"`
		ClientURLs []string `json:"clientURLs"`
		IsLearner  bool     `json:"isLearner"`
	} `json:"members"`
}

type etcdPodResult struct {
	pod       corev1.Pod
	status    *etcdStatusOut
	health    *etcdHealthOut
	members   *etcdMemberList
	err       string
	forbidden bool
}

// etcdStatus runs etcdctl (read-only commands) inside each etcd static pod against its LOCAL endpoint
// (https://127.0.0.1:2379, the healthcheck client certificate kubeadm mounts in the pod). Asking each member
// locally gives its own view, even when the advertised member addresses are wrong.
func (c *Client) etcdStatus(ctx context.Context, s *session, cpPods []corev1.Pod, nodeReady map[string]bool) *core.Etcd {
	c.etcdMu.Lock()
	defer c.etcdMu.Unlock()
	if c.etcd != nil && time.Since(c.etcdAt) < 10*time.Second {
		cp := *c.etcd
		return &cp
	}
	e := queryEtcd(ctx, s.exec, cpPods, nodeReady)
	c.etcd, c.etcdAt = e, time.Now()
	cp := *e
	return &cp
}

func queryEtcd(ctx context.Context, exec execFunc, cpPods []corev1.Pod, nodeReady map[string]bool) *core.Etcd {
	e := &core.Etcd{Visible: true, Members: []core.EtcdMember{}, CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	pods := []corev1.Pod{}
	for _, p := range cpPods {
		if p.Labels["component"] == "etcd" {
			pods = append(pods, p)
		}
	}
	if len(pods) == 0 {
		e.Visible = false
		e.Health = health.Unknown
		e.Message = "No etcd pod in kube-system: etcd is external or managed by your provider (EKS, GKE, AKS…)"
		return e
	}
	// Pods on ready nodes first: the member list is read from the first one that answers.
	sort.SliceStable(pods, func(i, j int) bool { return nodeReady[pods[i].Spec.NodeName] && !nodeReady[pods[j].Spec.NodeName] })

	results := make([]*etcdPodResult, len(pods))
	var wg sync.WaitGroup
	for i, p := range pods {
		results[i] = &etcdPodResult{pod: p}
		r := results[i]
		container := "etcd"
		if len(p.Spec.Containers) > 0 {
			container = p.Spec.Containers[0].Name
		}
		etcdctl := func(args ...string) (string, error) {
			cmd := append([]string{"etcdctl", "--endpoints=https://127.0.0.1:2379",
				"--cacert=" + etcdPKI + "/ca.crt", "--cert=" + etcdPKI + "/healthcheck-client.crt", "--key=" + etcdPKI + "/healthcheck-client.key",
				"--command-timeout=3s", "-w", "json"}, args...)
			cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			out, errOut, err := exec(cctx, p.Namespace, p.Name, container, cmd)
			if err != nil && strings.TrimSpace(out) == "" {
				if apierrors.IsForbidden(err) || strings.Contains(err.Error(), "forbidden") {
					r.forbidden = true
				}
				return "", fmt.Errorf("%s", cleanExecErr(errOut, err))
			}
			return out, nil
		}
		for _, job := range []func(){
			func() {
				if out, err := etcdctl("endpoint", "status"); err != nil {
					r.err = err.Error()
				} else if st := (etcdStatusOut{}); json.Unmarshal([]byte(lastJSON(out)), &st) == nil && len(st) > 0 {
					r.status = &st
				}
			},
			func() {
				if out, err := etcdctl("endpoint", "health"); err == nil {
					if h := (etcdHealthOut{}); json.Unmarshal([]byte(lastJSON(out)), &h) == nil && len(h) > 0 {
						r.health = &h
					}
				}
			},
			func() {
				if out, err := etcdctl("member", "list"); err == nil {
					if ml := (etcdMemberList{}); json.Unmarshal([]byte(lastJSON(out)), &ml) == nil && len(ml.Members) > 0 {
						r.members = &ml
					}
				}
			},
		} {
			wg.Add(1)
			go func(f func()) { defer wg.Done(); f() }(job)
		}
	}
	wg.Wait()

	var list *etcdMemberList
	byID := map[etcdID]*etcdPodResult{}
	forbidden, firstErr := true, ""
	for _, r := range results {
		if !r.forbidden {
			forbidden = false
		}
		if firstErr == "" && r.err != "" {
			firstErr = r.err
		}
		if list == nil && r.members != nil {
			list = r.members
		}
		if r.status != nil {
			byID[(*r.status)[0].Status.Header.MemberID] = r
		}
	}
	if list == nil {
		e.Health = health.Unknown
		if forbidden {
			e.Message = "The hub cannot run etcdctl in the etcd pods (pods/exec in kube-system is forbidden). Apply the latest deploy/spoke-rbac.yaml or re-register this management cluster."
		} else {
			e.Message = "Could not query etcd: " + firstErr
		}
		return e
	}
	e.ClusterID = list.Header.ClusterID.String()

	podFor := func(name string, urls ...string) *etcdPodResult {
		for _, r := range results {
			if r.pod.Spec.NodeName == name || strings.HasSuffix(r.pod.Name, "-"+name) {
				return r
			}
		}
		for _, r := range results {
			for _, u := range urls {
				if r.pod.Status.PodIP != "" && urlHost(u) == r.pod.Status.PodIP {
					return r
				}
			}
		}
		return nil
	}
	names := map[etcdID]string{}
	for _, mb := range list.Members {
		names[mb.ID] = firstNonEmpty(mb.Name, mb.ID.String())
	}
	leaders := map[string]bool{}
	voting, healthyVoting := 0, 0
	for _, mb := range list.Members {
		em := core.EtcdMember{ID: mb.ID.String(), Name: firstNonEmpty(mb.Name, "(unstarted) "+mb.ID.String()), Learner: mb.IsLearner,
			Alarms: []string{}, Warnings: []string{}}
		if len(mb.ClientURLs) > 0 {
			em.ClientURL = mb.ClientURLs[0]
		}
		if len(mb.PeerURLs) > 0 {
			em.PeerURL = mb.PeerURLs[0]
		}
		r := byID[mb.ID]
		if r == nil {
			r = podFor(mb.Name, append(mb.ClientURLs, mb.PeerURLs...)...)
		}
		if r != nil {
			em.Pod, em.Node, em.PodIP = r.pod.Name, r.pod.Spec.NodeName, r.pod.Status.PodIP
			if r.status != nil && (*r.status)[0].Status.Header.MemberID == mb.ID {
				st := (*r.status)[0].Status
				em.Reachable = true
				em.Version, em.DBSize, em.DBSizeInUse, em.DBQuota = st.Version, st.DBSize, st.DBSizeInUse, st.DBSizeQuota
				if em.DBQuota == 0 {
					em.DBQuota = 2 << 30 // etcd default quota
				}
				em.RaftTerm, em.RaftIndex, em.RaftAppliedIndex = st.RaftTerm, st.RaftIndex, st.RaftAppliedIndex
				em.Alarms = append(em.Alarms, st.Errors...)
				if st.Leader != 0 {
					em.LeaderSeen = names[st.Leader]
					leaders[em.LeaderSeen] = true
				}
				em.IsLeader = st.Leader == mb.ID
				if r.health != nil {
					h := (*r.health)[0]
					em.Healthy, em.Took = h.Health, h.Took
					if !h.Health {
						em.Error = firstNonEmpty(h.Error, "unhealthy")
					}
				}
				if e.Version == "" {
					e.Version = st.Version
				}
			} else {
				em.Error = firstNonEmpty(r.err, "no answer from this member")
				if !nodeReady[r.pod.Spec.NodeName] {
					em.Error += " (node " + r.pod.Spec.NodeName + " is not ready)"
				}
			}
			// Advertised addresses that no longer match the node IP: a classic after a node IP change
			// (e.g. kind HA clusters after a Docker restart). Peers then fail TLS or cannot connect.
			if ip := r.pod.Status.PodIP; ip != "" && r.pod.Spec.HostNetwork {
				for _, u := range []struct{ kind, url string }{{"client", em.ClientURL}, {"peer", em.PeerURL}} {
					if h := urlHost(u.url); h != "" && h != ip && h != "127.0.0.1" && h != "localhost" {
						em.Warnings = append(em.Warnings, fmt.Sprintf("advertises %s URL %s but its node IP is now %s (did the node IP change?)", u.kind, u.url, ip))
					}
				}
			}
		} else {
			em.Error = "no etcd pod found for this member"
		}
		if !mb.IsLearner {
			voting++
			if em.Healthy {
				healthyVoting++
			}
		}
		e.Members = append(e.Members, em)
	}
	for i := range e.Members {
		if e.Members[i].IsLeader {
			e.Leader = e.Members[i].Name
		}
	}
	if e.Leader == "" && len(leaders) == 1 {
		for l := range leaders {
			e.Leader = l
		}
	}
	if len(leaders) > 1 {
		for i := range e.Members {
			if e.Members[i].LeaderSeen != "" && e.Members[i].LeaderSeen != e.Leader {
				e.Members[i].Warnings = append(e.Members[i].Warnings, "sees "+e.Members[i].LeaderSeen+" as leader (split view)")
			}
		}
	}
	sort.Slice(e.Members, func(i, j int) bool { return e.Members[i].Name < e.Members[j].Name })
	e.Quorum = voting/2 + 1
	e.Healthy = healthyVoting
	e.FaultTolerance = healthyVoting - e.Quorum
	return e
}

func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	h, _, err := net.SplitHostPort(u.Host)
	if err != nil {
		return u.Host
	}
	return h
}

// lastJSON returns the last line that looks like JSON (etcdctl prints its warnings as JSON log lines on stderr,
// but some builds print them on stdout).
func lastJSON(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, "[") || (strings.HasPrefix(l, "{") && !strings.Contains(l, `"level":`)) {
			return l
		}
	}
	return out
}

// cleanExecErr keeps the meaningful line of an etcdctl / exec error.
func cleanExecErr(stderr string, err error) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l != "" && !strings.HasPrefix(l, "{") {
			return l
		}
	}
	msg := shortErr(err)
	if strings.Contains(msg, "pod does not exist") {
		return "not answering: the kubelet reports its container is not running"
	}
	if strings.Contains(msg, "unable to upgrade") {
		return "cannot exec into the pod (kubelet unreachable?): " + msg
	}
	return msg
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

// exec runs a command in a container (websocket, falling back to SPDY) and returns stdout and stderr.
func (s *session) exec(ctx context.Context, ns, pod, container string, cmd []string) (string, string, error) {
	return podExec(s.rest, s.kube)(ctx, ns, pod, container, cmd)
}

// execFunc runs a command in a pod container and returns its stdout and stderr.
type execFunc func(ctx context.Context, ns, pod, container string, cmd []string) (string, string, error)

// podExec returns an execFunc for the cluster of cfg (WebSocket, SPDY fallback).
func podExec(cfg *rest.Config, cs kubernetes.Interface) execFunc {
	return func(ctx context.Context, ns, pod, container string, cmd []string) (string, string, error) {
		return execIn(ctx, cfg, cs, ns, pod, container, cmd)
	}
}

func execIn(ctx context.Context, cfg *rest.Config, cs kubernetes.Interface, ns, pod, container string, cmd []string) (string, string, error) {
	req := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: cmd, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	ws, err := remotecommand.NewWebSocketExecutor(cfg, "GET", req.URL().String())
	if err != nil {
		return "", "", err
	}
	spdy, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return "", "", err
	}
	ex, err := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return "", "", err
	}
	var out, errOut bytes.Buffer
	err = ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut})
	return out.String(), errOut.String(), err
}

// ---------------- logs ----------------

const maxLogBytes = 4 << 20

// Logs returns the last lines of a pod container. Only the management stack namespaces are allowed
// (CAPI providers, cert-manager, kube-system): the dashboard is not a general log viewer.
func (c *Client) Logs(ctx context.Context, r core.LogRequest) (*core.Logs, error) {
	s, err := c.ensure()
	if err != nil {
		return nil, err
	}
	if !c.logsAllowed(r.Namespace) {
		return nil, &core.HTTPError{Code: 403, Msg: fmt.Sprintf("Logs are only available in the CAPI provider, cert-manager and kube-system namespaces (not %q)", r.Namespace)}
	}
	return podLogs(ctx, s.kube, r)
}

// podLogs reads the last lines of a pod container (the main one by default: "manager" for controller-runtime).
func podLogs(ctx context.Context, kube kubernetes.Interface, r core.LogRequest) (*core.Logs, error) {
	pod, err := kube.CoreV1().Pods(r.Namespace).Get(ctx, r.Pod, metav1.GetOptions{})
	if err != nil {
		return nil, core.BadRequest("Pod %s/%s: %v", r.Namespace, r.Pod, err)
	}
	out := &core.Logs{Namespace: r.Namespace, Pod: r.Pod, Previous: r.Previous, Containers: []string{}}
	for _, ct := range pod.Spec.Containers {
		out.Containers = append(out.Containers, ct.Name)
	}
	out.Container = r.Container
	if out.Container == "" && len(out.Containers) > 0 {
		out.Container = out.Containers[0]
		for _, n := range out.Containers {
			if n == "manager" { // controller-runtime convention
				out.Container = n
			}
		}
	}
	tail := r.Tail
	if tail <= 0 {
		tail = 500
	}
	tail = min(tail, 20000)
	limit := int64(maxLogBytes)
	body, err := kube.CoreV1().Pods(r.Namespace).GetLogs(r.Pod, &corev1.PodLogOptions{Container: out.Container, TailLines: &tail,
		Previous: r.Previous, Timestamps: true, LimitBytes: &limit}).DoRaw(ctx)
	if err != nil {
		return nil, core.BadRequest("%v", err)
	}
	out.Text = string(body)
	out.Truncated = len(body) >= maxLogBytes
	return out, nil
}

func (c *Client) logsAllowed(ns string) bool {
	if ns == "kube-system" || ns == "cert-manager" {
		return true
	}
	providers, _ := c.List("clusterctl.cluster.x-k8s.io", "Provider")
	for _, p := range providers {
		if p.GetNamespace() == ns {
			return true
		}
	}
	return false
}
