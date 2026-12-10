// Package mock simulates a CAPI management cluster in memory (demo mode, DEMO=1).
// It roughly emulates the controllers: machine creation/deletion, rolling upgrades, topology.
package mock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/u"
)

const (
	capiAV  = "cluster.x-k8s.io/v1beta2"
	cpAV    = "controlplane.cluster.x-k8s.io/v1beta2"
	bootAV  = "bootstrap.cluster.x-k8s.io/v1beta2"
	infraAV = "infrastructure.cluster.x-k8s.io/v1beta2"
)

type U = unstructured.Unstructured

type sim struct {
	born     time.Time
	deleting time.Time
}

type Mock struct {
	name     string
	variant  string
	mu       sync.Mutex
	objs     []*U
	sim      map[string]*sim // by uid
	uidN     int
	onChange func()
}

// New creates a simulated management cluster. variant picks the seeded clusters ("eu" or "us").
func New(name, variant string, onChange func()) *Mock {
	m := &Mock{name: name, variant: variant, sim: map[string]*sim{}, onChange: onChange}
	m.addClassesAndProviders()
	switch variant {
	case "us":
		m.createCluster("prod", "prod-us-east", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 3, workers: []worker{{"md-general", 4}}, degraded: true})
		m.createCluster("prod", "prod-us-west", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 3, workers: []worker{{"md-general", 3}, {"md-gpu", 2}}})
		m.createCluster("ci", "ci-runners", spec{class: "docker-quick-start", infra: "DockerCluster", version: "v1.36.2", cp: 1, workers: []worker{{"md-0", 5}}})
	case "asia":
		m.createCluster("payments", "payments-prod", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 3, workers: []worker{{"md-general", 3}}, degraded: true})
		m.createCluster("checkout", "checkout-prod", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 3, workers: []worker{{"md-general", 3}}})
		m.createCluster("data", "analytics", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 1, workers: []worker{{"md-0", 2}, {"md-gpu", 1}}})
	case "edge":
		m.createCluster("edge", "edge-store-01", spec{class: "docker-quick-start", infra: "DockerCluster", version: "v1.36.2", cp: 1, workers: []worker{{"md-0", 1}}})
		m.createCluster("edge", "edge-store-02", spec{class: "docker-quick-start", infra: "DockerCluster", version: "v1.36.2", cp: 1, workers: []worker{{"md-0", 1}}})
	default:
		m.createCluster("default", "dev-cluster", spec{class: "docker-quick-start", infra: "DockerCluster", version: "v1.36.2", cp: 1, workers: []worker{{"md-0", 2}}})
		m.createCluster("prod", "prod-eu", spec{class: "aws-standard", infra: "AWSCluster", version: "v1.35.4", cp: 3, workers: []worker{{"md-general", 3}, {"md-gpu", 1}}})
		m.createCluster("staging", "staging", spec{infra: "VSphereCluster", version: "v1.34.6", cp: 3, workers: []worker{{"md-0", 2}}, paused: true})
		m.seedAddons("default", "dev-cluster")
	}
	m.recompute()
	go func() {
		for range time.Tick(3 * time.Second) {
			m.tick()
		}
	}()
	return m
}

// ---------------- generation ----------------

type worker struct {
	name     string
	replicas int64
}

type spec struct {
	class, infra, version string
	cp                    int64
	workers               []worker
	paused, degraded      bool
	provisioning          bool
}

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
func now() string                { return time.Now().UTC().Format(time.RFC3339) }
func rnd() string {
	const a = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 5)
	for i := range b {
		b[i] = a[rand.IntN(len(a))]
	}
	return string(b)
}

func (m *Mock) newObj(apiVersion, kind, ns, name, cluster string) *U {
	m.uidN++
	o := &U{Object: map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns, "uid": fmt.Sprintf("uid-%d", m.uidN), "creationTimestamp": ago(2 * time.Hour), "resourceVersion": "1"},
		"spec":     map[string]any{}, "status": map[string]any{},
	}}
	if cluster != "" {
		o.SetLabels(map[string]string{core.ClusterLabel: cluster})
	}
	m.sim[string(o.GetUID())] = &sim{born: time.Now().Add(-2 * time.Hour)}
	m.objs = append(m.objs, o)
	return o
}

func setOwner(o, parent *U) {
	ctrl := true // as Cluster API sets them: the owner is the controller (it recreates what it owns)
	o.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: parent.GetAPIVersion(), Kind: parent.GetKind(), Name: parent.GetName(), UID: parent.GetUID(), Controller: &ctrl}})
}

func ref(apiVersion, kind, name string) map[string]any {
	return map[string]any{"apiGroup": strings.Split(apiVersion, "/")[0], "kind": kind, "name": name}
}

func addLabel(o *U, k, v string) {
	l := o.GetLabels()
	if l == nil {
		l = map[string]string{}
	}
	l[k] = v
	o.SetLabels(l)
}

func (m *Mock) createCluster(ns, name string, s spec) {
	tmplKind := strings.Replace(s.infra, "Cluster", "MachineTemplate", 1)
	c := m.newObj(capiAV, "Cluster", ns, name, "")
	c.SetLabels(map[string]string{"env": ns})
	cs := map[string]any{
		"controlPlaneEndpoint": map[string]any{"host": fmt.Sprintf("10.0.%d.10", m.uidN%250), "port": int64(6443)},
		"infrastructureRef":    ref(infraAV, s.infra, name),
		"controlPlaneRef":      ref(cpAV, "KubeadmControlPlane", name+"-cp"),
		"paused":               s.paused,
	}
	if s.class != "" {
		var mds []any
		for _, w := range s.workers {
			mds = append(mds, map[string]any{"name": w.name, "class": "default-worker", "replicas": w.replicas})
		}
		cs["topology"] = map[string]any{"classRef": map[string]any{"name": s.class}, "version": s.version,
			"controlPlane": map[string]any{"replicas": s.cp}, "workers": map[string]any{"machineDeployments": mds}}
	}
	c.Object["spec"] = cs
	c.Object["status"] = map[string]any{"phase": "Provisioned"}
	if s.provisioning {
		c.Object["status"] = map[string]any{"phase": "Provisioning"}
	}

	ic := m.newObj(infraAV, s.infra, ns, name, name)
	setOwner(ic, c)
	ic.Object["status"] = map[string]any{"ready": !s.provisioning}

	cpT := m.newObj(infraAV, tmplKind, ns, name+"-cp-tmpl", name)
	setOwner(cpT, c)
	kcp := m.newObj(cpAV, "KubeadmControlPlane", ns, name+"-cp", name)
	setOwner(kcp, c)
	kcp.Object["spec"] = map[string]any{"replicas": s.cp, "version": s.version,
		"machineTemplate": map[string]any{"spec": map[string]any{"infrastructureRef": ref(infraAV, tmplKind, cpT.GetName())}}}
	for i := int64(0); i < s.cp; i++ {
		m.addMachine(c, kcp, true, s.version, !s.provisioning)
	}
	for _, w := range s.workers {
		mdName := name + "-" + w.name
		bt := m.newObj(bootAV, "KubeadmConfigTemplate", ns, mdName+"-bootstrap", name)
		it := m.newObj(infraAV, tmplKind, ns, mdName+"-tmpl", name)
		setOwner(bt, c)
		setOwner(it, c)
		md := m.newObj(capiAV, "MachineDeployment", ns, mdName, name)
		addLabel(md, "topology.cluster.x-k8s.io/deployment-name", w.name)
		setOwner(md, c)
		md.Object["spec"] = map[string]any{"replicas": w.replicas, "template": map[string]any{"spec": map[string]any{
			"version": s.version, "infrastructureRef": ref(infraAV, tmplKind, it.GetName()),
			"bootstrap": map[string]any{"configRef": ref(bootAV, "KubeadmConfigTemplate", bt.GetName())}}}}
		ms := m.newObj(capiAV, "MachineSet", ns, mdName+"-"+rnd(), name)
		setOwner(ms, md)
		ms.Object["spec"] = map[string]any{"replicas": w.replicas}
		for i := int64(0); i < w.replicas; i++ {
			m.addMachine(c, ms, false, s.version, !s.provisioning)
		}
	}
	mhc := m.newObj(capiAV, "MachineHealthCheck", ns, name+"-workers", name)
	setOwner(mhc, c)
	mhc.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "RemediationAllowed", "status": "True", "reason": "RemediationAllowed", "lastTransitionTime": ago(time.Hour)}}}

	if s.degraded {
		for _, o := range m.objs {
			if o.GetKind() == "Machine" && o.GetLabels()[core.ClusterLabel] == name && !isCP(o) {
				o.Object["status"] = map[string]any{"phase": "Failed", "failureMessage": "Instance i-0abc terminated unexpectedly (InsufficientInstanceCapacity)"}
				break
			}
		}
	}
}

func isCP(o *U) bool { _, ok := o.GetLabels()[core.CPLabel]; return ok }

func (m *Mock) addMachine(c, parent *U, cp bool, version string, ready bool) {
	ns, cluster := c.GetNamespace(), c.GetName()
	name := parent.GetName() + "-" + rnd()
	infraKind := strings.Replace(u.Str(c.Object, "spec", "infrastructureRef", "kind"), "Cluster", "Machine", 1)
	im := m.newObj(infraAV, infraKind, ns, name, cluster)
	bc := m.newObj(bootAV, "KubeadmConfig", ns, name, cluster)
	mc := m.newObj(capiAV, "Machine", ns, name, cluster)
	if cp {
		addLabel(mc, core.CPLabel, "")
	}
	setOwner(mc, parent)
	setOwner(im, mc)
	setOwner(bc, mc)
	mc.Object["spec"] = map[string]any{"version": version, "clusterName": cluster,
		"infrastructureRef": ref(infraAV, infraKind, name),
		"bootstrap":         map[string]any{"configRef": ref(bootAV, "KubeadmConfig", name)}}
	bc.Object["status"] = map[string]any{"initialization": map[string]any{"dataSecretCreated": true}}
	if ready {
		mc.Object["status"] = map[string]any{"phase": "Running", "nodeRef": map[string]any{"name": name}}
		im.Object["status"] = map[string]any{"ready": true}
	} else {
		mc.Object["status"] = map[string]any{"phase": "Provisioning"}
		im.Object["status"] = map[string]any{"ready": false}
		mc.SetCreationTimestamp(metav1.Now())
		m.sim[string(mc.GetUID())].born = time.Now()
	}
}

func (m *Mock) addClassesAndProviders() {
	mkClass := func(ns, name string, workers []string, vars []map[string]any) {
		cc := m.newObj(capiAV, "ClusterClass", ns, name, "")
		var ws, vs []any
		for _, w := range workers {
			ws = append(ws, map[string]any{"class": w})
		}
		for _, v := range vars {
			vs = append(vs, v)
		}
		cc.Object["spec"] = map[string]any{"workers": map[string]any{"machineDeployments": ws}, "variables": vs}
	}
	v := func(name string, req bool, typ string, def any) map[string]any {
		schema := map[string]any{"type": typ}
		if def != nil {
			schema["default"] = def
		}
		return map[string]any{"name": name, "required": req, "schema": map[string]any{"openAPIV3Schema": schema}}
	}
	mkClass("default", "docker-quick-start", []string{"default-worker"}, []map[string]any{v("imageRepository", false, "string", ""), v("podSecurityStandard", false, "object", nil)})
	mkClass("prod", "aws-standard", []string{"general-purpose", "gpu"}, []map[string]any{v("region", true, "string", "eu-west-3"), v("sshKeyName", false, "string", nil)})
	// The real ClusterClass of deploy/clusterclasses/aws (a copy, kept identical by a test).
	if cc := awsClusterClass(); cc != nil {
		o := m.newObj(capiAV, "ClusterClass", "default", cc.GetName(), "")
		o.Object["spec"] = cc.Object["spec"]
		o.SetAnnotations(cc.GetAnnotations())
	}
	for _, p := range [][4]string{
		{"capi-system", "cluster-api", "CoreProvider", "cluster-api"},
		{"capi-kubeadm-bootstrap-system", "bootstrap-kubeadm", "BootstrapProvider", "kubeadm"},
		{"capi-kubeadm-control-plane-system", "control-plane-kubeadm", "ControlPlaneProvider", "kubeadm"},
		{"capa-system", "infrastructure-aws", "InfrastructureProvider", "aws"},
		{"capd-system", "infrastructure-docker", "InfrastructureProvider", "docker"},
	} {
		o := m.newObj("clusterctl.cluster.x-k8s.io/v1alpha3", "Provider", p[0], p[1], "")
		o.Object["type"], o.Object["providerName"], o.Object["version"] = p[2], p[3], "v1.14.4"
	}
}

// ---------------- controller simulation ----------------

func (m *Mock) find(kind, ns, name string) *U {
	for _, o := range m.objs {
		if o.GetKind() == kind && o.GetNamespace() == ns && o.GetName() == name {
			return o
		}
	}
	return nil
}

func (m *Mock) owned(kind string, parent *U) []*U {
	var out []*U
	for _, o := range m.objs {
		if o.GetKind() == kind {
			for _, r := range o.GetOwnerReferences() {
				if r.UID == parent.GetUID() {
					out = append(out, o)
				}
			}
		}
	}
	return out
}

func (m *Mock) ofCluster(kind string, c *U) []*U {
	var out []*U
	for _, o := range m.objs {
		if o.GetKind() == kind && o.GetNamespace() == c.GetNamespace() && o.GetLabels()[core.ClusterLabel] == c.GetName() {
			out = append(out, o)
		}
	}
	return out
}

func (m *Mock) markDeleting(o *U) {
	if o.GetDeletionTimestamp() == nil {
		t := metav1.Now()
		o.SetDeletionTimestamp(&t)
		m.sim[string(o.GetUID())].deleting = time.Now()
		u.Set(o.Object, "Deleting", "status", "phase")
	}
}

func (m *Mock) remove(pred func(*U) bool) {
	kept := m.objs[:0]
	for _, o := range m.objs {
		if pred(o) {
			delete(m.sim, string(o.GetUID()))
		} else {
			kept = append(kept, o)
		}
	}
	m.objs = kept
}

func running(o *U) bool { return u.Str(o.Object, "status", "phase") == "Running" }

func (m *Mock) tick() {
	m.mu.Lock()
	before := m.snapshot()

	for _, mc := range append([]*U(nil), m.objs...) {
		if mc.GetKind() != "Machine" {
			continue
		}
		c := m.find("Cluster", mc.GetNamespace(), mc.GetLabels()[core.ClusterLabel])
		if c != nil && u.Bool(c.Object, "spec", "paused") {
			continue
		}
		st := m.sim[string(mc.GetUID())]
		if st == nil {
			continue
		}
		if mc.GetDeletionTimestamp() != nil && time.Since(st.deleting) > 4*time.Second {
			uid := mc.GetUID()
			m.remove(func(o *U) bool {
				if o.GetUID() == uid {
					return true
				}
				for _, r := range o.GetOwnerReferences() {
					if r.UID == uid {
						return true
					}
				}
				return false
			})
		} else if u.Str(mc.Object, "status", "phase") == "Provisioning" && time.Since(st.born) > 6*time.Second {
			mc.Object["status"] = map[string]any{"phase": "Running", "nodeRef": map[string]any{"name": mc.GetName()}}
			for _, im := range m.objs {
				if im.GetName() == mc.GetName() && strings.HasSuffix(im.GetKind(), "Machine") && im.GetKind() != "Machine" {
					u.Set(im.Object, true, "status", "ready")
				}
			}
		}
	}

	for _, c := range append([]*U(nil), m.objs...) {
		if c.GetKind() != "Cluster" || u.Bool(c.Object, "spec", "paused") {
			continue
		}
		if c.GetDeletionTimestamp() != nil {
			if time.Since(m.sim[string(c.GetUID())].deleting) > 8*time.Second {
				ns, name, uid := c.GetNamespace(), c.GetName(), c.GetUID()
				m.remove(func(o *U) bool {
					return o.GetUID() == uid || (o.GetNamespace() == ns && o.GetLabels()[core.ClusterLabel] == name)
				})
			}
			continue
		}
		for _, ic := range m.objs {
			if ic.GetKind() == u.Str(c.Object, "spec", "infrastructureRef", "kind") && ic.GetName() == c.GetName() && ic.GetNamespace() == c.GetNamespace() {
				u.Set(ic.Object, true, "status", "ready")
			}
		}
		m.applyTopology(c)
		kcp := m.find("KubeadmControlPlane", c.GetNamespace(), u.Str(c.Object, "spec", "controlPlaneRef", "name"))
		if kcp != nil {
			want, _ := u.Int(kcp.Object, "spec", "replicas")
			m.reconcile(c, kcp, want, true, u.Str(kcp.Object, "spec", "version"))
		}
		cpDone := true
		if kcp != nil {
			for _, mc := range m.owned("Machine", kcp) {
				if u.Str(mc.Object, "spec", "version") != u.Str(kcp.Object, "spec", "version") || !running(mc) {
					cpDone = false
				}
			}
		}
		for _, md := range m.ofCluster("MachineDeployment", c) {
			sets := m.owned("MachineSet", md)
			if len(sets) == 0 {
				continue
			}
			ms := sets[0]
			want, _ := u.Int(md.Object, "spec", "replicas")
			u.Set(ms.Object, want, "spec", "replicas")
			version := u.Str(md.Object, "spec", "template", "spec", "version")
			// Workers wait for the control plane to be up to date.
			if !cpDone {
				if cur := m.owned("Machine", ms); len(cur) > 0 {
					version = u.Str(cur[0].Object, "spec", "version")
				}
			}
			m.reconcile(c, ms, want, false, version)
		}
	}
	m.recompute()
	changed := !reflect.DeepEqual(before, m.snapshot())
	m.mu.Unlock()
	if changed && m.onChange != nil {
		m.onChange()
	}
}

// applyTopology emulates the topology controller (ClusterClass → KCP / MachineDeployments).
func (m *Mock) applyTopology(c *U) {
	topo := u.Map(c.Object, "spec", "topology")
	if topo == nil {
		return
	}
	version := u.Str(topo, "version")
	if kcp := m.find("KubeadmControlPlane", c.GetNamespace(), u.Str(c.Object, "spec", "controlPlaneRef", "name")); kcp != nil {
		if r, ok := u.Int(topo, "controlPlane", "replicas"); ok {
			u.Set(kcp.Object, r, "spec", "replicas")
		}
		u.Set(kcp.Object, version, "spec", "version")
	}
	for _, md := range m.ofCluster("MachineDeployment", c) {
		for _, w := range u.Slice(topo, "workers", "machineDeployments") {
			wm, _ := w.(map[string]any)
			if u.Str(wm, "name") == md.GetLabels()["topology.cluster.x-k8s.io/deployment-name"] {
				if r, ok := u.Int(wm, "replicas"); ok {
					u.Set(md.Object, r, "spec", "replicas")
				}
				u.Set(md.Object, version, "spec", "template", "spec", "version")
			}
		}
	}
}

func (m *Mock) reconcile(c, parent *U, desired int64, cp bool, version string) {
	var alive []*U
	for _, mc := range m.owned("Machine", parent) {
		if mc.GetDeletionTimestamp() == nil {
			alive = append(alive, mc)
		}
	}
	var old *U
	allRunning := true
	for _, mc := range alive {
		if old == nil && u.Str(mc.Object, "spec", "version") != version {
			old = mc
		}
		allRunning = allRunning && running(mc)
	}
	n := int64(len(alive))
	switch {
	case n < desired || (old != nil && n == desired && allRunning):
		m.addMachine(c, parent, cp, version, false) // rolling update: create before deleting
	case n > desired:
		if old == nil {
			old = alive[len(alive)-1]
		}
		m.markDeleting(old)
	}
}

func (m *Mock) recompute() {
	for _, p := range m.objs {
		k := p.GetKind()
		if k != "KubeadmControlPlane" && k != "MachineSet" {
			continue
		}
		ms := m.owned("Machine", p)
		want, _ := u.Int(p.Object, "spec", "replicas")
		var ready, upToDate int64
		version := u.Str(p.Object, "spec", "version")
		if k == "MachineSet" && len(p.GetOwnerReferences()) > 0 {
			if md := m.find("MachineDeployment", p.GetNamespace(), p.GetOwnerReferences()[0].Name); md != nil {
				version = u.Str(md.Object, "spec", "template", "spec", "version")
			}
		}
		minV := ""
		for _, mc := range ms {
			if running(mc) {
				ready++
				if v := u.Str(mc.Object, "spec", "version"); minV == "" || v < minV {
					minV = v
				}
			}
			if u.Str(mc.Object, "spec", "version") == version {
				upToDate++
			}
		}
		st := map[string]any{"replicas": int64(len(ms)), "readyReplicas": ready, "upToDateReplicas": upToDate,
			"conditions": []any{availability(ready >= want, fmt.Sprintf("%d/%d replicas ready", ready, want))}}
		if k == "KubeadmControlPlane" && minV != "" {
			st["version"] = minV
		}
		p.Object["status"] = st
	}
	for _, md := range m.objs {
		if md.GetKind() != "MachineDeployment" {
			continue
		}
		sets := m.owned("MachineSet", md)
		if len(sets) == 0 {
			continue
		}
		want, _ := u.Int(md.Object, "spec", "replicas")
		cur, _ := u.Int(sets[0].Object, "status", "replicas")
		ready, _ := u.Int(sets[0].Object, "status", "readyReplicas")
		phase := "Running"
		if ready < want || cur != want {
			phase = "ScalingUp"
		}
		md.Object["status"] = map[string]any{"replicas": cur, "readyReplicas": ready, "availableReplicas": ready, "phase": phase,
			"conditions": []any{availability(ready >= want, fmt.Sprintf("%d/%d replicas ready", ready, want))}}
	}
	for _, c := range m.objs {
		if c.GetKind() != "Cluster" {
			continue
		}
		machines := m.ofCluster("Machine", c)
		failed, allReady, cpReady := false, len(machines) > 0, true
		for _, mc := range machines {
			if u.Str(mc.Object, "status", "phase") == "Failed" {
				failed = true
			}
			allReady = allReady && running(mc)
			if isCP(mc) {
				cpReady = cpReady && running(mc)
			}
		}
		phase := "Provisioned"
		if c.GetDeletionTimestamp() != nil {
			phase = "Deleting"
		}
		avail := map[string]any{"type": "Available", "status": "True", "reason": "Available", "lastTransitionTime": ago(5 * time.Minute)}
		switch {
		case failed:
			avail["status"], avail["reason"], avail["severity"] = "False", "MachineFailed", "Error"
			avail["message"] = "WorkersAvailable: a worker machine has failed"
		case !allReady:
			avail["status"], avail["reason"], avail["severity"] = "False", "Reconciling", "Info"
			avail["message"] = "Reconciling (machines being created/deleted)"
		}
		c.Object["status"] = map[string]any{"phase": phase, "conditions": []any{
			avail,
			map[string]any{"type": "InfrastructureReady", "status": "True", "reason": "Ready", "lastTransitionTime": ago(118 * time.Minute)},
			map[string]any{"type": "ControlPlaneAvailable", "status": boolStatus(cpReady), "reason": "Replicas", "lastTransitionTime": ago(110 * time.Minute)},
			map[string]any{"type": "RemoteConnectionProbe", "status": "True", "reason": "Probe", "lastTransitionTime": ago(110 * time.Minute)},
		}}
	}
}

func availability(ok bool, msg string) map[string]any {
	c := map[string]any{"type": "Available", "status": boolStatus(ok), "reason": "Replicas", "lastTransitionTime": ago(time.Minute)}
	if !ok {
		c["message"] = msg
	}
	return c
}

func boolStatus(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

// snapshot is used to detect changes (so the UI is only notified when needed).
func (m *Mock) snapshot() []any {
	out := make([]any, 0, len(m.objs)*2)
	for _, o := range m.objs {
		st := map[string]any{}
		for k, v := range u.Map(o.Object, "status") {
			if k != "conditions" {
				st[k] = v
			}
		}
		out = append(out, o.GetUID(), st, o.Object["spec"])
	}
	return out
}

// ---------------- core.Client ----------------

func (m *Mock) PreferredVersion(group string) (string, error) {
	if group == "clusterctl.cluster.x-k8s.io" {
		return "v1alpha3", nil
	}
	return "v1beta2", nil
}

func group(o *U) string { return o.GroupVersionKind().Group }

func (m *Mock) List(g, kind string) ([]*U, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*U
	for _, o := range m.objs {
		if o.GetKind() == kind && group(o) == g {
			out = append(out, o.DeepCopy())
		}
	}
	return out, nil
}

func (m *Mock) Get(g, kind, ns, name string) (*U, error) {
	if g == "" && kind == "Namespace" { // every namespace exists in the demo
		return &U{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name}}}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.objs {
		if o.GetKind() == kind && group(o) == g && o.GetNamespace() == ns && o.GetName() == name {
			return o.DeepCopy(), nil
		}
	}
	return nil, core.ErrNotFound
}

func (m *Mock) Patch(_ context.Context, g, kind, ns, name string, pt k8stypes.PatchType, data []byte) error {
	if pt != k8stypes.MergePatchType {
		return core.BadRequest("demo: only merge patch is supported")
	}
	var patch map[string]any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&patch); err != nil {
		return err
	}
	normalize(patch)
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.find(kind, ns, name)
	if o == nil || group(o) != g {
		return &core.HTTPError{Code: 404, Msg: fmt.Sprintf("%s %s/%s not found", kind, ns, name)}
	}
	if md, ok := patch["metadata"].(map[string]any); ok {
		delete(md, "resourceVersion")
	}
	u.MergePatch(o.Object, patch)
	if kind == "Cluster" {
		m.reconcileHelm() // its labels select add-ons
	}
	go m.tick()
	return nil
}

// normalize converts json.Number into int64/float64 (types accepted by DeepCopy).
func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = normalize(x)
		}
	case []any:
		for i, x := range t {
			t[i] = normalize(x)
		}
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	}
	return v
}

func (m *Mock) Delete(_ context.Context, g, kind, ns, name string) error {
	m.mu.Lock()
	o := m.find(kind, ns, name)
	if o == nil {
		m.mu.Unlock()
		return &core.HTTPError{Code: 404, Msg: "not found"}
	}
	if kind == "HelmChartProxy" {
		m.deleteHelmChartProxy(ns, name)
		m.mu.Unlock()
		go m.tick()
		return nil
	}
	m.markDeleting(o)
	if kind == "Cluster" {
		for _, mc := range m.ofCluster("Machine", o) {
			m.markDeleting(mc)
		}
	}
	m.mu.Unlock()
	go m.tick()
	return nil
}

func (m *Mock) Apply(_ context.Context, obj *U, dryRun bool) error {
	if obj.GetKind() == "HelmChartProxy" && group(obj) == core.HelmAddonGroup {
		if !dryRun {
			m.mu.Lock()
			m.applyHelmChartProxy(obj)
			m.mu.Unlock()
			go m.tick()
		}
		return nil
	}
	if obj.GetKind() == "ClusterClass" && group(obj) == core.CAPIGroup {
		// The catalog of ClusterClasses: the class is kept (its templates are not needed in demo mode).
		if !dryRun {
			m.mu.Lock()
			if m.find("ClusterClass", obj.GetNamespace(), obj.GetName()) == nil {
				o := m.newObj(capiAV, "ClusterClass", obj.GetNamespace(), obj.GetName(), "")
				o.Object["spec"] = obj.Object["spec"]
				o.SetAnnotations(obj.GetAnnotations())
			}
			m.mu.Unlock()
		}
		return nil
	}
	if obj.GetKind() != "Cluster" {
		return nil // demo: only Cluster objects are simulated
	}
	topo := u.Map(obj.Object, "spec", "topology")
	if topo == nil {
		return core.BadRequest("demo: only Clusters with spec.topology (ClusterClass) are simulated")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.find("Cluster", obj.GetNamespace(), obj.GetName()) != nil {
		return &core.HTTPError{Code: 409, Msg: "This cluster already exists"}
	}
	if dryRun {
		return nil
	}
	s := spec{class: firstNonEmpty(u.Str(topo, "classRef", "name"), u.Str(topo, "class")), infra: "DockerCluster",
		version: firstNonEmpty(u.Str(topo, "version"), "v1.36.2"), cp: 1, provisioning: true}
	if r, ok := u.Int(topo, "controlPlane", "replicas"); ok {
		s.cp = r
	}
	for _, w := range u.Slice(topo, "workers", "machineDeployments") {
		wm, _ := w.(map[string]any)
		r, ok := u.Int(wm, "replicas")
		if !ok {
			r = 1
		}
		s.workers = append(s.workers, worker{u.Str(wm, "name"), r})
	}
	m.createCluster(obj.GetNamespace(), obj.GetName(), s)
	c := m.find("Cluster", obj.GetNamespace(), obj.GetName())
	c.SetLabels(obj.GetLabels())
	for k, v := range topo { // keep the requested topology (variables, etc.)
		u.Set(c.Object, normalize(v), "spec", "topology", k)
	}
	m.recompute()
	return nil
}

func (m *Mock) Events(_ context.Context, ns, kind, name string) ([]core.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.find(kind, ns, name)
	if o == nil {
		return []core.Event{}, nil
	}
	evs := []core.Event{{Type: "Normal", Reason: "SuccessfulCreate", Message: kind + " " + name + " created", Count: 1,
		Last: u.Str(o.Object, "metadata", "creationTimestamp"), Source: "capi-controller-manager"}}
	if msg := u.Str(o.Object, "status", "failureMessage"); msg != "" {
		evs = append([]core.Event{{Type: "Warning", Reason: "FailedCreate", Message: msg, Count: 3, Last: ago(2 * time.Minute), Source: "capa-controller-manager"}}, evs...)
	}
	return evs, nil
}

func (m *Mock) Kubeconfig(_ context.Context, ns, name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.find("Cluster", ns, name)
	if c == nil {
		return nil, &core.HTTPError{Code: 404, Msg: "not found"}
	}
	host := u.Str(c.Object, "spec", "controlPlaneEndpoint", "host")
	return []byte(fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster:
    server: https://%[2]s:6443
    certificate-authority-data: REDACTED
contexts:
- name: %[1]s-admin@%[1]s
  context: {cluster: %[1]s, user: %[1]s-admin}
current-context: %[1]s-admin@%[1]s
users:
- name: %[1]s-admin
  user: {client-certificate-data: REDACTED, client-key-data: REDACTED}
`, name, host)), nil
}

func (m *Mock) Workload(_ context.Context, ns, name string) (*core.Workload, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.find("Cluster", ns, name)
	if c == nil {
		return nil, &core.HTTPError{Code: 404, Msg: "not found"}
	}
	w := &core.Workload{Server: "https://" + u.Str(c.Object, "spec", "controlPlaneEndpoint", "host") + ":6443", Nodes: []core.WorkloadNode{}, Pods: []core.WorkloadPod{}}
	first := ""
	for i, mc := range m.ofCluster("Machine", c) {
		if u.Str(mc.Object, "status", "nodeRef", "name") == "" {
			continue
		}
		role := "worker"
		if isCP(mc) {
			role = "control-plane"
		}
		if first == "" {
			first = mc.GetName()
		}
		w.Nodes = append(w.Nodes, core.WorkloadNode{Name: mc.GetName(), Roles: role, Ready: running(mc), Version: u.Str(mc.Object, "spec", "version"),
			OS: "Ubuntu 24.04 LTS", Runtime: "containerd://2.1.4", IP: fmt.Sprintf("10.0.1.%d", 10+i), CPU: "4", Memory: "16Gi",
			Created: u.Str(mc.Object, "metadata", "creationTimestamp")})
	}
	for _, p := range []string{"coredns-6d4b75cb6d-a1b2c", "coredns-6d4b75cb6d-d3e4f", "kube-proxy-x1y2z", "calico-node-q2w3e", "etcd-" + first} {
		w.Pods = append(w.Pods, core.WorkloadPod{Namespace: "kube-system", Name: p, Phase: "Running", Node: first, Ready: "1/1"})
	}
	return w, nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// Management simulates the management cluster state (3-node kind, CAPI providers, cert-manager).
func (m *Mock) Management(_ context.Context) (*core.Management, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mg := &core.Management{Context: m.name, Server: "https://127.0.0.1:6443", KubernetesVersion: "v1.37.1",
		CAPIAPIVersion: capiAV, LatencyMs: 4 + int64(rand.IntN(6)), CheckedAt: now()}
	for i, role := range []string{"control-plane", "control-plane", "control-plane", "worker", "worker"} {
		mg.Nodes = append(mg.Nodes, core.WorkloadNode{Name: fmt.Sprintf("%s-%s-%d", m.name, strings.Split(role, "-")[0], i), Roles: role, Ready: true,
			Version: "v1.37.1", OS: "Debian GNU/Linux 12", Runtime: "containerd://2.1.4", IP: fmt.Sprintf("172.18.0.%d", 2+i), CPU: "8", Memory: "16Gi", Created: ago(72 * time.Hour)})
	}
	for _, o := range m.objs {
		switch o.GetKind() {
		case "Cluster":
			mg.Counts.Clusters++
		case "ClusterClass":
			mg.Counts.ClusterClasses++
		case "Machine":
			mg.Counts.Machines++
			if running(o) {
				mg.Counts.MachinesReady++
			}
		}
	}
	ctl := func(name, image string, desired, ready int32, reason string, restarts int32) core.Controller {
		c := core.Controller{Name: name, Image: image, Desired: desired, Ready: ready, Updated: desired}
		for i := int32(0); i < desired; i++ {
			p := core.ControllerPod{Name: name + "-7d9f8c-" + rnd(), Phase: "Running", Ready: "1/1", Node: m.name + "-worker-1", Created: ago(70 * time.Hour)}
			if i >= ready {
				p.Ready, p.Reason, p.Restarts = "0/1", reason, restarts
			}
			c.Pods = append(c.Pods, p)
		}
		c.Health = core.ControllerHealth(desired, ready, desired, ready >= desired, reason == "CrashLoopBackOff")
		return c
	}
	mg.Components = []core.Component{
		{Name: "cert-manager", Namespace: "cert-manager", Type: "Prerequisite", Provider: "cert-manager", Version: "v1.19.1", Controllers: []core.Controller{
			ctl("cert-manager", "quay.io/jetstack/cert-manager-controller:v1.19.1", 1, 1, "", 0),
			ctl("cert-manager-cainjector", "quay.io/jetstack/cert-manager-cainjector:v1.19.1", 1, 1, "", 0),
			ctl("cert-manager-webhook", "quay.io/jetstack/cert-manager-webhook:v1.19.1", 1, 1, "", 0)}},
	}
	for _, o := range m.objs {
		if o.GetKind() != "Provider" {
			continue
		}
		typ, prov := u.Str(o.Object, "type"), u.Str(o.Object, "providerName")
		c := core.Component{Name: o.GetName(), Namespace: o.GetNamespace(), Type: typ, Provider: prov, Version: u.Str(o.Object, "version")}
		image := "registry.k8s.io/cluster-api/" + prov + "-controller:v1.14.4"
		short := strings.TrimSuffix(o.GetNamespace(), "-system")
		if prov == "aws" && m.variant == "us" {
			// Demo: a broken provider, to show how a problem is displayed.
			c.Controllers = []core.Controller{ctl(short+"-controller-manager", "registry.k8s.io/cluster-api-aws/cluster-api-aws-controller:v2.9.1", 1, 0, "CrashLoopBackOff", 17)}
		} else {
			c.Controllers = []core.Controller{ctl(short+"-controller-manager", image, 1, 1, "", 0)}
		}
		mg.Components = append(mg.Components, c)
	}
	m.diagnostics(mg)
	core.FinalizeManagement(mg)
	return mg, nil
}

// diagnostics simulates the deep checks: an HA control plane with a 3-member etcd, leader leases, webhooks.
// Variant "us" shows realistic failures: an unhealthy etcd member, and the crashing AWS provider has
// no leader and its webhook has no endpoint.
func (m *Mock) diagnostics(mg *core.Management) {
	broken := m.variant == "us"
	cps := []string{}
	for _, n := range mg.Nodes {
		if n.Roles == "control-plane" {
			cps = append(cps, n.Name)
		}
	}
	for _, comp := range []string{"etcd", "kube-apiserver", "kube-controller-manager", "kube-scheduler"} {
		for i, node := range cps {
			p := core.ControlPlanePod{Component: comp, Node: node, Pod: comp + "-" + node, Namespace: "kube-system", Ready: true,
				Version: "v1.37.1", Created: ago(72 * time.Hour), Leader: i == 0 && comp != "kube-apiserver"}
			if comp == "etcd" {
				p.Version = "3.6.5-0"
			}
			if broken && comp == "etcd" && i == 2 {
				p.Ready, p.Restarts, p.Reason = false, 41, "CrashLoopBackOff"
			}
			mg.ControlPlane = append(mg.ControlPlane, p)
		}
	}
	mg.APIServer = &core.APIServerStatus{Ready: true, CertSubject: "kube-apiserver", CertIssuer: "kubernetes",
		CertNotAfter: time.Now().Add(287 * 24 * time.Hour).UTC().Format(time.RFC3339), CertDaysLeft: 287,
		Instances: len(cps), LiveInstances: len(cps)}
	for _, c := range []string{"ping", "log", "etcd", "etcd-readiness", "informer-sync", "poststarthook/start-apiextensions-controllers", "poststarthook/rbac/bootstrap-roles", "shutdown"} {
		mg.APIServer.Checks = append(mg.APIServer.Checks, core.APICheck{Name: c, OK: true})
	}

	e := &core.Etcd{Visible: true, ClusterID: "63d4f1e0a2c9b7d1", Version: "3.6.5", Leader: cps[0], CheckedAt: now()}
	for i, node := range cps {
		ip := fmt.Sprintf("172.18.0.%d", 2+i)
		mb := core.EtcdMember{ID: fmt.Sprintf("%x", 0x8e9e05c52164694d+uint64(i)*0x1111), Name: node, Pod: "etcd-" + node, Node: node, PodIP: ip,
			ClientURL: "https://" + ip + ":2379", PeerURL: "https://" + ip + ":2380", Reachable: true, Healthy: true, IsLeader: i == 0,
			Version: "3.6.5", DBSize: 48<<20 + int64(i)*1<<20, DBSizeInUse: 31 << 20, DBQuota: 2 << 30, RaftTerm: 7,
			RaftIndex: 1842211 + uint64(rand.IntN(50)), LeaderSeen: cps[0], Took: fmt.Sprintf("%.1fms", 3+rand.Float64()*6), Alarms: []string{}, Warnings: []string{}}
		mb.RaftAppliedIndex = mb.RaftIndex
		if broken && i == 2 {
			mb.Reachable, mb.Healthy, mb.DBSize, mb.DBSizeInUse, mb.RaftIndex, mb.RaftAppliedIndex, mb.LeaderSeen, mb.Took = false, false, 0, 0, 0, 0, "", ""
			mb.Error = "context deadline exceeded"
			mb.Warnings = append(mb.Warnings, "advertises peer URL https://172.18.0.9:2380 but its node IP is now "+ip+" (did the node IP change?)")
			mb.PeerURL = "https://172.18.0.9:2380"
		}
		e.Members = append(e.Members, mb)
		if mb.Healthy {
			e.Healthy++
		}
	}
	e.Quorum = len(cps)/2 + 1
	e.FaultTolerance = e.Healthy - e.Quorum
	mg.Etcd = e

	renewed := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	for _, l := range []string{"kube-controller-manager", "kube-scheduler"} {
		mg.Leaders = append(mg.Leaders, core.Leader{Namespace: "kube-system", Lease: l, Component: l, Holder: cps[0] + "_" + rnd(), Pod: l + "-" + cps[0],
			Renewed: renewed(time.Duration(rand.IntN(3)) * time.Second), Acquired: ago(72 * time.Hour), DurationSec: 15, Transitions: 2})
	}
	leaseName := map[string]string{"cluster-api": "controller-leader-election-capi", "kubeadm": "kubeadm-manager-leader-election-capi",
		"cert-manager": "cert-manager-controller"}
	for _, comp := range mg.Components {
		ctl := comp.Controllers[0]
		lease := leaseName[comp.Provider]
		if lease == "" {
			lease = "controller-leader-election-" + comp.Provider
		}
		ns := comp.Namespace
		if comp.Provider == "cert-manager" {
			ns = "kube-system"
		}
		ld := core.Leader{Namespace: ns, Lease: lease, Component: firstNonEmpty(comp.Provider, comp.Name), DurationSec: 15, Transitions: 1, Acquired: ago(70 * time.Hour)}
		if ctl.Ready == 0 {
			ld.Holder, ld.Renewed, ld.Stale, ld.Transitions = "", renewed(23*time.Minute), true, 17
		} else {
			ld.Pod, ld.Holder, ld.Renewed = ctl.Pods[0].Name, ctl.Pods[0].Name+"_"+rnd(), renewed(time.Duration(rand.IntN(3))*time.Second)
			for i := range comp.Controllers[0].Pods {
				comp.Controllers[0].Pods[i].Leader = i == 0
			}
		}
		mg.Leaders = append(mg.Leaders, ld)

		short := strings.TrimSuffix(comp.Namespace, "-system")
		if comp.Provider == "cert-manager" {
			short = "cert-manager"
		}
		for _, kind := range []string{"Validating", "Mutating"} {
			w := core.Webhook{Kind: kind, Name: short + "-" + strings.ToLower(kind) + "-webhook-configuration", Count: 4 + rand.IntN(6),
				Services: []string{comp.Namespace + "/" + short + "-webhook-service"}, Endpoints: int(ctl.Ready), CABundle: true, FailurePolicy: "Fail", Health: "Healthy"}
			if comp.Provider == "cert-manager" {
				w.Name, w.Services = "cert-manager-webhook", []string{"cert-manager/cert-manager-webhook"}
			}
			if ctl.Ready == 0 {
				w.Health = "Degraded"
				w.Message = "no ready endpoint behind " + w.Services[0] + ": creating or updating these objects fails"
			}
			mg.Webhooks = append(mg.Webhooks, w)
		}
	}
	if broken {
		mg.Warnings = append(mg.Warnings,
			core.Event{Namespace: "capa-system", Object: "Pod/capa-controller-manager-7d9f8c-x2k9q", Type: "Warning", Reason: "BackOff", Message: "Back-off restarting failed container manager in pod capa-controller-manager", Count: 211, Last: ago(40 * time.Second), Source: "kubelet"},
			core.Event{Namespace: "kube-system", Object: "Pod/etcd-" + cps[2], Type: "Warning", Reason: "Unhealthy", Message: "Liveness probe failed: Get \"http://127.0.0.1:2381/livez\": dial tcp 127.0.0.1:2381: connect: connection refused", Count: 87, Last: ago(2 * time.Minute), Source: "kubelet"})
	}
}

// Logs simulates container logs (controller-runtime / klog / etcd JSON formats).
// Create: the demo has every namespace already; other objects are applied.
func (m *Mock) Create(ctx context.Context, obj *U) error { return m.Apply(ctx, obj, false) }

// Serves: the simulated management clusters have Cluster API and the Add-on Provider for Helm (simulated).
func (m *Mock) Serves(group, kind string) bool {
	_, err := m.PreferredVersion(group)
	return err == nil && strings.HasSuffix(group, "cluster.x-k8s.io") // every Cluster API type of the demo providers
}

func (m *Mock) Logs(_ context.Context, r core.LogRequest) (*core.Logs, error) {
	container := "manager"
	switch {
	case strings.HasPrefix(r.Pod, "etcd-"):
		container = "etcd"
	case strings.HasPrefix(r.Pod, "kube-"):
		container = strings.Join(strings.Split(r.Pod, "-")[:3], "-")
		if strings.HasPrefix(r.Pod, "kube-apiserver") {
			container = "kube-apiserver"
		}
	case strings.HasPrefix(r.Pod, "cert-manager"):
		container = "cert-manager-controller"
	}
	tail := int(r.Tail)
	if tail <= 0 || tail > 2000 {
		tail = 500
	}
	clusters := []string{}
	m.mu.Lock()
	for _, o := range m.objs {
		if o.GetKind() == "Cluster" {
			clusters = append(clusters, o.GetNamespace()+"/"+o.GetName())
		}
	}
	m.mu.Unlock()
	crashing := m.variant == "us" && (strings.Contains(r.Pod, "capa-") || (strings.HasPrefix(r.Pod, "etcd-") && strings.HasSuffix(r.Pod, "-2")))
	var b strings.Builder
	start := time.Now().Add(-time.Duration(tail) * 2 * time.Second)
	for i := 0; i < tail; i++ {
		t := start.Add(time.Duration(i) * 2 * time.Second).UTC()
		ts := t.Format(time.RFC3339Nano)
		kl := t.Format("0102 15:04:05.000000")
		cl := "default/demo"
		if len(clusters) > 0 {
			cl = clusters[i%len(clusters)]
		}
		var line string
		switch {
		case container == "etcd" && crashing:
			line = fmt.Sprintf(`{"level":"warn","ts":"%s","caller":"rafthttp/probing_status.go:68","msg":"prober detected unhealthy status","round-tripper-name":"ROUND_TRIPPER_RAFT_MESSAGE","remote-peer-id":"8e9e05c52164694d","rtt":"0s","error":"dial tcp 172.18.0.9:2380: connect: no route to host"}`, ts)
			if i%7 == 0 {
				line = fmt.Sprintf(`{"level":"fatal","ts":"%s","caller":"etcdmain/etcd.go:204","msg":"discovery failed","error":"error validating peerURLs: member count is unequal"}`, ts)
			}
		case container == "etcd":
			line = fmt.Sprintf(`{"level":"info","ts":"%s","caller":"mvcc/hash.go:157","msg":"storing new hash","hash":%d,"revision":%d,"compact-revision":%d}`, ts, 3400000000+rand.IntN(9999999), 1842000+i, 1841000+i)
			if i%40 == 0 {
				line = fmt.Sprintf(`{"level":"warn","ts":"%s","caller":"etcdserver/util.go:170","msg":"apply request took too long","took":"%dms","expected-duration":"100ms","prefix":"read-only range "}`, ts, 101+rand.IntN(200))
			}
		case strings.HasPrefix(container, "kube-"):
			line = fmt.Sprintf(`%s I%s       1 controller.go:%d] "Synced" controller="%s" key="kube-system/%d"`, ts, kl, 100+i%50, container, i)
		case crashing && i > tail-25:
			if i == tail-1 {
				line = fmt.Sprintf(`%s panic: runtime error: invalid memory address or nil pointer dereference [recovered]`, ts)
			} else {
				line = fmt.Sprintf(`%s E%s       1 controller.go:316] "Reconciler error" err="failed to create AWS session: NoCredentialProviders: no valid providers in chain" controller="awscluster" AWSCluster="%s" reconcileID="%s"`, ts, kl, cl, rnd())
			}
		default:
			line = fmt.Sprintf(`%s I%s       1 %s_controller.go:%d] "Reconciling" controller="%s" Cluster="%s" reconcileID="%s"`, ts, kl, "cluster", 180+i%40, "cluster", cl, rnd())
			if i%53 == 0 {
				line = fmt.Sprintf(`%s W%s       1 reflector.go:569] "Watch close" err="very short watch: unexpected EOF"`, ts, kl)
			}
		}
		b.WriteString(line + "\n")
	}
	return &core.Logs{Namespace: r.Namespace, Pod: r.Pod, Container: container, Containers: []string{container}, Previous: r.Previous, Text: b.String()}, nil
}

var _ core.Client = (*Mock)(nil)

// WorkloadEtcd simulates the etcd of a workload cluster: one healthy member per control plane node.
func (m *Mock) WorkloadEtcd(ctx context.Context, ns, name string) (*core.Etcd, error) {
	w, err := m.Workload(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	e := &core.Etcd{Visible: true, ClusterID: fmt.Sprintf("%x", 0x5a1e0c00+len(name)*0x1013), Version: "3.6.5", CheckedAt: now()}
	for _, n := range w.Nodes {
		if !strings.Contains(n.Roles, "control-plane") {
			continue
		}
		i := len(e.Members)
		mb := core.EtcdMember{ID: fmt.Sprintf("%x", 0x3c2f05c52164694d+uint64(i)*0x1111), Name: n.Name, Pod: "etcd-" + n.Name, Node: n.Name, PodIP: n.IP,
			ClientURL: "https://" + n.IP + ":2379", PeerURL: "https://" + n.IP + ":2380", Reachable: n.Ready, Healthy: n.Ready, IsLeader: i == 0,
			Version: "3.6.5", DBSize: 21<<20 + int64(i)<<20, DBSizeInUse: 14 << 20, DBQuota: 2 << 30, RaftTerm: 3,
			RaftIndex: 90211 + uint64(rand.IntN(20)), Took: fmt.Sprintf("%.1fms", 2+rand.Float64()*4), Alarms: []string{}, Warnings: []string{}}
		mb.RaftAppliedIndex = mb.RaftIndex
		if !n.Ready {
			mb.Error = "node " + n.Name + " is not ready"
		}
		if i == 0 {
			e.Leader = n.Name
		}
		e.Members = append(e.Members, mb)
		if mb.Healthy {
			e.Healthy++
		}
	}
	if len(e.Members) == 0 {
		return &core.Etcd{Visible: false, Message: "No control plane node", Members: []core.EtcdMember{}}, nil
	}
	e.Quorum = len(e.Members)/2 + 1
	e.FaultTolerance = e.Healthy - e.Quorum
	problems, notes := e.Assess()
	e.Problems = append(problems, notes...)
	return e, nil
}

// WorkloadMetrics simulates the Metrics Server of a workload cluster: 4 CPU / 16 GiB nodes, a few system pods.
func (m *Mock) WorkloadMetrics(ctx context.Context, ns, name string) (*core.Metrics, error) {
	w, err := m.Workload(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	var nodes []corev1.Node
	var pods []corev1.Pod
	nodeUsage, podUsage := map[string]core.Usage{}, map[string]core.Usage{}
	sec := time.Now().Unix()
	for i, wn := range w.Nodes {
		ready := corev1.ConditionFalse
		if wn.Ready {
			ready = corev1.ConditionTrue
		}
		nodes = append(nodes, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: wn.Name, Labels: map[string]string{"node-role.kubernetes.io/" + wn.Roles: ""}},
			Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("16Gi"), corev1.ResourcePods: resource.MustParse("110")},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}})
		nodeUsage[wn.Name] = core.Usage{CPU: 400 + int64(i*250) + sec%7*40, Memory: (3 + int64(i)) << 30}
	}
	for i, wp := range w.Pods {
		pods = append(pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: wp.Namespace, Name: wp.Name}, Spec: corev1.PodSpec{NodeName: wp.Node,
			Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}})
		podUsage[wp.Namespace+"/"+wp.Name] = core.Usage{CPU: 20 + int64(i*15), Memory: (40 + int64(i*20)) << 20}
	}
	return core.BuildMetrics(nodes, pods, nodeUsage, podUsage, 25), nil
}

// EtcdSnapshot simulates a snapshot: a few KiB of data followed by their SHA-256, as etcd writes it.
func (m *Mock) EtcdSnapshot(ctx context.Context, ns, name string, w io.Writer) (*core.SnapshotInfo, error) {
	if _, err := m.Workload(ctx, ns, name); err != nil {
		return nil, err
	}
	data := bytes.Repeat([]byte("demo etcd snapshot "+ns+"/"+name+"\n"), 2000)
	sum := sha256.Sum256(data)
	n, err := w.Write(append(data, sum[:]...))
	return &core.SnapshotInfo{Member: name + "-control-plane", Version: "3.6.4-0", Revision: time.Now().Unix() % 100000, Size: int64(n)}, err
}

// ControllerArgs: the demo providers run with the defaults of clusterctl (ClusterTopology on).
func (m *Mock) ControllerArgs(_ context.Context, _, _ string) ([]string, error) {
	return []string{"--leader-elect", "--feature-gates=MachinePool=true,ClusterTopology=true"}, nil
}
