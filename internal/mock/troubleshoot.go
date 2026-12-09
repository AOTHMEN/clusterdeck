package mock

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"capi-dashboard/internal/troubleshoot"
)

// WorkloadSnapshot: the nodes and system pods of the simulated cluster, plus a "shop" application with the usual
// failures (a container out of memory, an image tag that does not exist, a pod too big for the nodes, a Service
// whose selector matches nothing, a default-deny NetworkPolicy), so that the troubleshooting has something to show.
func (m *Mock) WorkloadSnapshot(ctx context.Context, ns, name string) (*troubleshoot.Snapshot, error) {
	w, err := m.Workload(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	hourAgo := metav1.NewTime(now.Add(-time.Hour))
	s := &troubleshoot.Snapshot{}
	worker := ""
	for _, n := range w.Nodes {
		st := corev1.ConditionTrue
		cond := corev1.NodeCondition{Type: corev1.NodeReady, Status: st, Reason: "KubeletReady"}
		if !n.Ready {
			cond = corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, Reason: "NodeStatusUnknown", Message: "Kubelet stopped posting node status."}
		}
		if n.Roles == "worker" && worker == "" {
			worker = n.Name
		}
		s.Nodes = append(s.Nodes, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name, CreationTimestamp: hourAgo},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{cond}}})
	}
	if worker == "" && len(w.Nodes) > 0 {
		worker = w.Nodes[0].Name
	}
	ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	notReady := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	for _, p := range w.Pods {
		lbl := map[string]string{}
		if len(p.Name) > 7 && p.Name[:7] == "coredns" {
			lbl["k8s-app"] = "kube-dns"
		}
		s.Pods = append(s.Pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, Labels: lbl, CreationTimestamp: hourAgo},
			Spec: corev1.PodSpec{NodeName: p.Node}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready}})
	}
	rs := func(n string) []metav1.OwnerReference { return []metav1.OwnerReference{{Kind: "ReplicaSet", Name: n}} }
	s.Pods = append(s.Pods,
		corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "api-7d9c5b8f6-x2k4p", Labels: map[string]string{"app": "api"}, CreationTimestamp: hourAgo, OwnerReferences: rs("api-7d9c5b8f6")},
			Spec: corev1.PodSpec{NodeName: worker, Containers: []corev1.Container{{Name: "api"}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: notReady, ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 9,
				State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container=api pod=api-7d9c5b8f6-x2k4p_shop"}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}}}}},
		corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "frontend-5f7b8c9d4-abcde", Labels: map[string]string{"app": "frontend"}, CreationTimestamp: hourAgo, OwnerReferences: rs("frontend-5f7b8c9d4")},
			Spec: corev1.PodSpec{NodeName: worker, Containers: []corev1.Container{{Name: "nginx"}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: notReady, ContainerStatuses: []corev1.ContainerStatus{{Name: "nginx",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: `Back-off pulling image "nginx:1.99-alpine"`}}}}}},
		corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "reports-6c8d9f7b5-fghij", Labels: map[string]string{"app": "reports"}, CreationTimestamp: hourAgo, OwnerReferences: rs("reports-6c8d9f7b5")},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "reports"}}},
			Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: append(notReady, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
				Reason: "Unschedulable", Message: "0/3 nodes are available: 1 node(s) had untolerated taint {node-role.kubernetes.io/control-plane: }, 2 Insufficient memory. preemption: 0/3 nodes are available: 1 Preemption is not helpful for scheduling, 2 No preemption victims found for incoming pod."})}},
	)
	s.Events = []corev1.Event{{Type: corev1.EventTypeWarning, Reason: "Failed", Count: 14, LastTimestamp: metav1.NewTime(now.Add(-2 * time.Minute)),
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "shop", Name: "frontend-5f7b8c9d4-abcde", FieldPath: "spec.containers{nginx}"},
		Message:        `Failed to pull image "nginx:1.99-alpine": rpc error: code = NotFound desc = failed to pull and unpack image "docker.io/library/nginx:1.99-alpine": failed to resolve reference "docker.io/library/nginx:1.99-alpine": docker.io/library/nginx:1.99-alpine: not found`}}
	s.Services = []corev1.Service{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "api"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "api"}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "payment"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "payments"}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-dns"}, Spec: corev1.ServiceSpec{Selector: map[string]string{"k8s-app": "kube-dns"}}},
	}
	t := true
	s.EndpointSlices = []discoveryv1.EndpointSlice{{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-dns-abc", Labels: map[string]string{discoveryv1.LabelServiceName: "kube-dns"}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"192.168.0.3"}, Conditions: discoveryv1.EndpointConditions{Ready: &t}}}}}
	s.NetworkPolicies = []networkingv1.NetworkPolicy{{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "default-deny-ingress"},
		Spec: networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}}}}
	return s, nil
}
