package troubleshoot

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuleIDsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range Rules {
		if seen[r.ID] {
			t.Errorf("duplicate rule %s", r.ID)
		}
		seen[r.ID] = true
		if r.Title == "" || r.Cause == "" || len(r.Fix) == 0 {
			t.Errorf("rule %s: title, cause and fix are required", r.ID)
		}
	}
}

func pod(ns, name string, mut func(*corev1.Pod)) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: strings.Join(strings.Split(name, "-")[:len(strings.Split(name, "-"))-1], "-")}}},
		Spec:   corev1.PodSpec{NodeName: "w1", Containers: []corev1.Container{{Name: "app"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if mut != nil {
		mut(&p)
	}
	return p
}

func notReady(p *corev1.Pod) {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
}

func find(r *Report, id string) *Finding {
	for i := range r.Findings {
		if r.Findings[i].Rule == id {
			return &r.Findings[i]
		}
	}
	return nil
}

func TestAnalyze(t *testing.T) {
	now := time.Now()
	s := &Snapshot{
		Nodes: []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "w2"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse,
				Reason: "KubeletNotReady", Message: "container runtime network not ready: NetworkReady=false reason:NetworkPluginNotReady message:Network plugin returns error: cni plugin not initialized"}}}},
		},
		Pods: []corev1.Pod{
			pod("kube-system", "coredns-6d4b75cb6d-a1b2c", func(p *corev1.Pod) { p.Labels = map[string]string{"k8s-app": "kube-dns"} }),
			pod("shop", "api-7d9c5b8f6-x2k4p", func(p *corev1.Pod) {
				notReady(p)
				p.Labels = map[string]string{"app": "api"}
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", RestartCount: 7,
					State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container=app"}},
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}}}
			}),
			pod("shop", "web-5f7b8c9d4-abcde", func(p *corev1.Pod) {
				notReady(p)
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "web",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: `Back-off pulling image "nginx:1.99"`}}}}
			}),
			pod("shop", "worker-6c8d9f7b5-fghij", func(p *corev1.Pod) {
				notReady(p)
				p.Spec.NodeName = ""
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
					Message: "0/2 nodes are available: 1 Insufficient cpu, 1 node(s) had untolerated taint {node.kubernetes.io/not-ready: }."})
			}),
		},
		Events: []corev1.Event{{Type: corev1.EventTypeWarning, Reason: "Failed", LastTimestamp: metav1.NewTime(now.Add(-time.Minute)),
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "shop", Name: "web-5f7b8c9d4-abcde", FieldPath: "spec.containers{web}"},
			Message:        `Failed to pull image "nginx:1.99": rpc error: code = NotFound desc = failed to pull and unpack image "docker.io/library/nginx:1.99": docker.io/library/nginx:1.99: not found`}},
		Services: []corev1.Service{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "api"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "api"}}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "pay"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "payment"}}},
		},
		NetworkPolicies: []networkingv1.NetworkPolicy{{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "default-deny"},
			Spec: networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}}}},
	}
	r := Analyze(s, []CAPIObject{{Kind: "Machine", Namespace: "default", Name: "dev-md-0-abc", Health: "Progressing", Message: "WaitingForNodeRef"}}, "dev", now)
	for id, check := range map[string]func(f *Finding) bool{
		"oom-killed": func(f *Finding) bool {
			return f.Affected[0].Name == "api-7d9c5b8f6-x2k4p" && strings.Contains(f.Commands[2], "deploy/api -n shop -c app")
		},
		"image-not-found": func(f *Finding) bool {
			return f.Total == 1 && strings.Contains(f.Commands[1], "set image deploy/web -n shop web=")
		},
		"insufficient-resources": func(f *Finding) bool { return f.Affected[0].Name == "worker-6c8d9f7b5-fghij" },
		"cni-not-ready":          func(f *Finding) bool { return f.Affected[0].Name == "w2" && f.Severity == Critical },
		"service-no-pods":        func(f *Finding) bool { return f.Affected[0].Name == "pay" },
		"service-not-ready":      func(f *Finding) bool { return f.Affected[0].Name == "api" },
		"default-deny-ingress":   func(f *Finding) bool { return f.Affected[0].Name == "default-deny" },
		"capi-node-join":         func(f *Finding) bool { return strings.Contains(f.Commands[0], "cluster-name=dev") },
	} {
		f := find(r, id)
		if f == nil {
			t.Errorf("%s: not found in %+v", id, r.Findings)
		} else if !check(f) {
			t.Errorf("%s: %+v", id, *f)
		}
	}
	for _, id := range []string{"image-pull", "crash-loop", "pod-pending", "dns-down"} { // explained by a specific rule / healthy
		if find(r, id) != nil {
			t.Errorf("%s should not be reported", id)
		}
	}
	if r.Findings[0].Severity != Critical || r.Findings[len(r.Findings)-1].Severity != Info {
		t.Errorf("order: %v", r.Findings)
	}
}

func TestUnreachable(t *testing.T) {
	r := Analyze(&Snapshot{Unreachable: "Get https://10.0.0.1:6443/api: dial tcp 10.0.0.1:6443: connect: connection refused"}, nil, "dev", time.Now())
	if len(r.Findings) != 1 || r.Findings[0].Rule != "api-unreachable" {
		t.Fatalf("%+v", r.Findings)
	}
	r = Analyze(&Snapshot{Unreachable: "x509: certificate has expired or is not yet valid"}, nil, "dev", time.Now())
	if len(r.Findings) != 1 || r.Findings[0].Rule != "cert-expired" {
		t.Fatalf("%+v", r.Findings)
	}
}

func TestExplain(t *testing.T) {
	out := `NAMESPACE   NAME                    READY   STATUS             RESTARTS      AGE   IP           NODE
kube-system coredns-6d4b75cb6d-a1   1/1     Running            0             2h    10.1.0.3     w1
shop        api-7d9c5b8f6-x2k4p     0/1     CrashLoopBackOff   7 (2m ago)    1h    10.1.0.9     w2
shop        web-5f7b8c9d4-abcde     0/1     ImagePullBackOff   0             1h    10.1.0.10    w1
shop        worker-6c8d9f7b5-x      0/1     Pending            0             1h    <none>       <none>
`
	f := Explain(out, "", Hint{Kind: "pods"})
	if len(f) != 3 || f[0].Rule != "crash-loop" || f[0].Affected[0].Name != "api-7d9c5b8f6-x2k4p" || f[0].Affected[0].Namespace != "shop" || f[0].Affected[0].Node != "w2" {
		t.Fatalf("%+v", f)
	}
	if !strings.Contains(f[0].Commands[0], "kubectl logs api-7d9c5b8f6-x2k4p -n shop") || !strings.Contains(f[0].Commands[2], "rollout restart deploy/api -n shop") {
		t.Errorf("%v", f[0].Commands)
	}
	f = Explain("", `Error from server (InternalError): error when creating "x": Internal error occurred: failed calling webhook "validation.webhook.x": connection refused`, Hint{})
	if len(f) != 1 || f[0].Rule != "webhook-down" {
		t.Fatalf("%+v", f)
	}
	desc := `Events:
  Type     Reason            Age   From               Message
  ----     ------            ----  ----               -------
  Warning  FailedScheduling  2m    default-scheduler  0/3 nodes are available: 3 Insufficient memory.`
	f = Explain(desc, "", Hint{Kind: "pod", Name: "x", Namespace: "shop"})
	if len(f) != 1 || f[0].Rule != "insufficient-resources" || f[0].Affected[0].Name != "x" {
		t.Fatalf("%+v", f)
	}
	if f := Explain("NAME   STATUS   ROLES\nw1     Ready    worker\n", "", Hint{Kind: "nodes"}); len(f) != 0 {
		t.Fatalf("healthy: %+v", f)
	}
	if f := Explain("NAME   STATUS     ROLES\nw1     NotReady   worker\n", "", Hint{Kind: "no"}); len(f) != 1 || f[0].Rule != "node-down" || !strings.Contains(f[0].Commands[0], "describe node w1") {
		t.Fatalf("node: %+v", f)
	}
}

func TestCloudProviderUninitialized(t *testing.T) {
	now := time.Now()
	s := &Snapshot{Nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "ip-10-0-1-23.eu-west-3.compute.internal", CreationTimestamp: metav1.NewTime(now.Add(-time.Hour))},
		Spec:   corev1.NodeSpec{Taints: []corev1.Taint{{Key: "node.cloudprovider.kubernetes.io/uninitialized", Value: "true", Effect: corev1.TaintEffectNoSchedule}}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}},
		Pods: []corev1.Pod{pod("shop", "api-7d9c5b8f6-x2k4p", func(p *corev1.Pod) {
			notReady(p)
			p.Spec.NodeName = ""
			p.Status.Phase = corev1.PodPending
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
				Message: "0/1 nodes are available: 1 node(s) had untolerated taint {node.cloudprovider.kubernetes.io/uninitialized: true}."})
		})}}
	r := Analyze(s, nil, "aws-test", now)
	f := find(r, "cloud-provider-uninitialized")
	if f == nil || f.Total != 2 || find(r, "untolerated-taint") != nil {
		t.Fatalf("%+v", r.Findings)
	}
}
