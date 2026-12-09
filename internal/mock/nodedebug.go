package mock

import (
	"context"
	"fmt"

	"capi-dashboard/internal/core"
)

// NodeDebug: simulated outputs of the node checks (there is no node in demo mode).
func (m *Mock) NodeDebug(ctx context.Context, ns, name string, req core.NodeDebugRequest) (*core.NodeDebugResult, error) {
	w, err := m.Workload(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	found := false
	for _, n := range w.Nodes {
		found = found || n.Name == req.Node
	}
	if !found {
		return nil, &core.HTTPError{Code: 404, Msg: fmt.Sprintf("nodes %q not found", req.Node)}
	}
	res := &core.NodeDebugResult{Node: req.Node, Pod: "capi-node-debug-x7k2q", Namespace: req.Namespace, Image: req.Image, DurationMs: 3800, Removed: true}
	out := map[string]string{
		"containers": `CONTAINER           IMAGE               CREATED             STATE               NAME                ATTEMPT             POD ID              POD
3f1c9a2b7d4e1       8b4e2c1f9a3d7       2 minutes ago       Exited              api                 9                   a1b2c3d4e5f67       api-7d9c5b8f6-x2k4p
9e8d7c6b5a4f3       a7f3c2e1d0b9c       2 hours ago         Running             calico-node         0                   b2c3d4e5f6a78       calico-node-q2w3e
1a2b3c4d5e6f7       c1d2e3f4a5b6c       2 hours ago         Running             kube-proxy          0                   c3d4e5f6a7b89       kube-proxy-x1y2z
`,
		"kubelet": `Dec 09 10:41:58 ` + req.Node + ` kubelet[812]: I1209 10:41:58.402115     812 kuberuntime_manager.go:1077] "Back-off restarting failed container" containerName="api" pod="shop/api-7d9c5b8f6-x2k4p"
Dec 09 10:42:11 ` + req.Node + ` kubelet[812]: E1209 10:42:11.118742     812 pod_workers.go:1301] "Error syncing pod, skipping" err="failed to \"StartContainer\" for \"api\" with CrashLoopBackOff: \"back-off 5m0s restarting failed container=api pod=api-7d9c5b8f6-x2k4p_shop\"" pod="shop/api-7d9c5b8f6-x2k4p"
Dec 09 10:42:19 ` + req.Node + ` kubelet[812]: E1209 10:42:19.551203     812 log.go:32] "PullImage from image service failed" err="rpc error: code = NotFound desc = failed to pull and unpack image \"docker.io/library/nginx:1.99-alpine\": docker.io/library/nginx:1.99-alpine: not found" image="nginx:1.99-alpine"
`,
		"disk": `Filesystem      Size  Used Avail Use% Mounted on
overlay          59G   41G   16G  73% /
/dev/vda1        59G   41G   16G  73% /var/lib/containerd
tmpfs           7.8G     0  7.8G   0% /dev/shm

12G	/var/lib/containerd
1.1G	/var/lib/kubelet
640M	/var/log
`,
		"memory": `               total        used        free      shared  buff/cache   available
Mem:           15987        6211        3402          41        6373        9431
Swap:              0           0           0

 10:42:31 up 2:03,  0 users,  load average: 0.48, 0.61, 0.57
`,
		"kernel": `[Tue Dec  9 10:38:02 2026] Memory cgroup out of memory: Killed process 23145 (java) total-vm:4119876kB, anon-rss:524288kB, file-rss:0kB, shmem-rss:0kB, UID:1000 pgtables:1324kB oom_score_adj:984
[Tue Dec  9 10:40:07 2026] Memory cgroup out of memory: Killed process 23988 (java) total-vm:4119876kB, anon-rss:524288kB, file-rss:0kB, shmem-rss:0kB, UID:1000 pgtables:1324kB oom_score_adj:984
`,
	}[req.Check]
	if out == "" {
		out = "Demo mode: no node to run \"" + req.Script + "\" on. Simulated checks: containers, kubelet logs, disk, memory, kernel.\n"
	}
	res.Stdout = out
	return res, nil
}
