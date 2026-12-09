package kube

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"capi-dashboard/internal/core"
)

// NodeDebug runs a shell script on a node of a workload cluster, as "kubectl debug node" does: a short-lived
// privileged pod on that node (host PID and network, the node's file system in /host) runs the script in a chroot
// of the node, the console reads its output, then deletes the pod, whatever happened.
func (c *Client) NodeDebug(ctx context.Context, ns, name string, req core.NodeDebugRequest) (*core.NodeDebugResult, error) {
	kc, err := c.Kubeconfig(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 20 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return nodeDebug(ctx, cs, req)
}

func nodeDebug(ctx context.Context, cs kubernetes.Interface, req core.NodeDebugRequest) (*core.NodeDebugResult, error) {
	start := time.Now()
	if _, err := cs.CoreV1().Nodes().Get(ctx, req.Node, metav1.GetOptions{}); err != nil {
		return nil, err
	}
	yes, no, deadline := true, false, int64(90)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "capi-node-debug-", Namespace: req.Namespace,
			Labels:      map[string]string{"app.kubernetes.io/managed-by": "capi-dashboard", "app.kubernetes.io/component": "node-debug"},
			Annotations: map[string]string{"capi-dashboard/requested-by": req.User}},
		Spec: corev1.PodSpec{
			NodeName: req.Node, RestartPolicy: corev1.RestartPolicyNever, HostPID: true, HostNetwork: true, HostIPC: true,
			ActiveDeadlineSeconds: &deadline, AutomountServiceAccountToken: &no, PriorityClassName: "system-node-critical",
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{Name: "debug", Image: req.Image, ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"chroot", "/host", "/bin/sh", "-c", req.Script},
				SecurityContext: &corev1.SecurityContext{Privileged: &yes},
				VolumeMounts:    []corev1.VolumeMount{{Name: "host", MountPath: "/host"}}}},
			Volumes: []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}},
		},
	}
	created, err := cs.CoreV1().Pods(req.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating the debug pod: %w", err)
	}
	res := &core.NodeDebugResult{Node: req.Node, Pod: created.Name, Namespace: req.Namespace, Image: req.Image}
	defer func() { // always remove it, even when the request was cancelled
		dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		grace := int64(0)
		if err := cs.CoreV1().Pods(req.Namespace).Delete(dctx, created.Name, metav1.DeleteOptions{GracePeriodSeconds: &grace}); err == nil {
			res.Removed = true
		}
	}()

	wait, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	var p *corev1.Pod
	for {
		p, err = cs.CoreV1().Pods(req.Namespace).Get(wait, created.Name, metav1.GetOptions{})
		if err == nil && (p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed) {
			break
		}
		select {
		case <-wait.Done():
			res.ExitCode = -1
			res.Stderr = "The debug pod did not finish in 75 s." + waitingReason(p)
			res.Stdout = readLogs(ctx, cs, req.Namespace, created.Name)
			res.DurationMs = time.Since(start).Milliseconds()
			return res, nil
		case <-time.After(time.Second):
		}
	}
	for _, st := range p.Status.ContainerStatuses {
		if t := st.State.Terminated; t != nil {
			res.ExitCode = int(t.ExitCode)
		}
	}
	res.Stdout = readLogs(ctx, cs, req.Namespace, created.Name)
	res.DurationMs = time.Since(start).Milliseconds()
	return res, nil
}

// waitingReason: why the pod is not running yet (image pull, admission…).
func waitingReason(p *corev1.Pod) string {
	if p == nil {
		return ""
	}
	for _, st := range p.Status.ContainerStatuses {
		if w := st.State.Waiting; w != nil {
			return fmt.Sprintf(" Container %s: %s %s", st.Name, w.Reason, w.Message)
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Status != corev1.ConditionTrue && c.Message != "" {
			return " " + c.Reason + ": " + c.Message
		}
	}
	return " Phase: " + string(p.Status.Phase)
}

func readLogs(ctx context.Context, cs kubernetes.Interface, ns, pod string) string {
	limit := int64(1 << 20)
	rc, err := cs.CoreV1().Pods(ns).GetLogs(pod, &corev1.PodLogOptions{Container: "debug", LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return ""
	}
	defer rc.Close()
	var b bytes.Buffer
	_, _ = io.Copy(&b, io.LimitReader(rc, limit))
	return strings.TrimRight(b.String(), "\n") + "\n"
}
