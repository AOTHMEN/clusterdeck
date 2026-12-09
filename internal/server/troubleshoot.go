package server

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"

	"capi-dashboard/internal/hub"
	"capi-dashboard/internal/troubleshoot"
)

// troubleshootRoutes: the Troubleshoot tab of a cluster. The console reads the cluster (its Cluster API objects on
// the management cluster, then nodes, pods, events, services, volumes and network policies through its kubeconfig),
// recognises the known failures and explains each one: cause, fix, commands. Read-only: viewers may run it.
func (s *Server) troubleshootRoutes(m *http.ServeMux, read func(fn func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc) {
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/troubleshoot", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		ns, name := r.PathValue("ns"), r.PathValue("name")
		var capi []troubleshoot.CAPIObject
		if t, err := sp.Svc.Tree(ns, name); err == nil {
			for _, n := range t.Nodes {
				stuck := n.Health == "Progressing" && n.Message != "" && n.Created != "" && olderThan(n.Created, 15*time.Minute)
				if n.Health == "Degraded" || n.Health == "Suspended" || n.Health == "Missing" || stuck {
					capi = append(capi, troubleshoot.CAPIObject{Kind: n.Kind, Namespace: n.Namespace, Name: n.Name, Health: n.Health, Message: n.Message})
				}
			}
		} else {
			return nil, err
		}
		snap, err := sp.Client.WorkloadSnapshot(r.Context(), ns, name)
		if err != nil {
			snap = &troubleshoot.Snapshot{Unreachable: err.Error()}
		}
		return troubleshoot.Analyze(snap, capi, name, time.Now()), nil
	}))
}

func olderThan(rfc3339 string, d time.Duration) bool {
	t, err := time.Parse(time.RFC3339, rfc3339)
	return err == nil && time.Since(t) > d
}

// NodeCheck: a ready-made Node debug check: a script run on the node (in a chroot of its file system).
type NodeCheck struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Script string `json:"script"`
	Help   string `json:"help"`
}

// NodeChecks: what Node debug offers. "custom" runs the command typed by the admin.
var NodeChecks = []NodeCheck{
	{"containers", "Containers", "crictl ps -a", "every container of the node, the stopped ones included (CrashLoop, Exited)"},
	{"pods", "Pod sandboxes", "crictl pods", "the pods as containerd sees them (NotReady sandboxes: network setup failed)"},
	{"images", "Images", "crictl images", "the images on the node and their size"},
	{"kubelet", "Kubelet logs", "journalctl -u kubelet -n 200 --no-pager", "the last 200 lines of the kubelet: why a node is NotReady, why a pod does not start"},
	{"containerd", "Containerd logs", "journalctl -u containerd -n 200 --no-pager", "the container runtime: image pulls, sandbox and CNI errors"},
	{"services", "Services", "systemctl status kubelet containerd --no-pager -l | head -60", "are kubelet and containerd running, since when"},
	{"disk", "Disk", "df -h -x tmpfs -x overlay 2>/dev/null || df -h; echo; du -sh /var/lib/containerd /var/lib/kubelet /var/log 2>/dev/null", "free space (DiskPressure) and what uses it"},
	{"memory", "Memory / CPU", "free -m; echo; uptime; echo; ps aux --sort=-%mem 2>/dev/null | head -15", "memory left, load, the biggest processes"},
	{"network", "Network", "ip -br addr; echo; ip route; echo; echo \"iptables rules: $(iptables-save 2>/dev/null | wc -l)\"; ss -ltn 2>/dev/null | head -30", "interfaces, routes (pod CIDRs of the CNI), listening ports"},
	{"kernel", "Kernel messages", "dmesg -T 2>/dev/null | tail -100 || dmesg | tail -100", "OOM kills, disk and network errors"},
	{"certs", "Certificates (control plane)", "kubeadm certs check-expiration 2>&1 || echo 'kubeadm not found: not a kubeadm node'", "expiry of the kubeadm certificates"},
	{"cloudinit", "cloud-init (bootstrap)", "tail -120 /var/log/cloud-init-output.log 2>/dev/null || echo 'no /var/log/cloud-init-output.log'", "how the bootstrap of the machine went (kubeadm init / join)"},
}

var nodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

// nodeDebugRoutes: Node debug, admins only (a privileged pod is root on the node), audited.
func (s *Server) nodeDebugRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/nodedebug", s.json(func(r *http.Request) (any, error) {
		if _, err := s.spoke(r, RoleViewer); err != nil {
			return nil, err
		}
		return map[string]any{"checks": NodeChecks, "image": s.opts.NodeDebugImage, "namespace": s.opts.NodeDebugNamespace}, nil
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/nodes/{node}/debug", s.json(func(r *http.Request) (any, error) {
		id := identityOf(r)
		sp, err := s.spoke(r, RoleAdmin)
		if err != nil {
			return nil, err
		}
		var b struct {
			Check   string `json:"check"`
			Command string `json:"command"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		ns, name, node := r.PathValue("ns"), r.PathValue("name"), r.PathValue("node")
		env := sp.Spec.Env
		entry := audit.Entry{Action: "Node debug", Role: id.On(env) + " on " + envLabel(env), Env: env, Management: sp.Spec.Name, Namespace: ns, Cluster: name}
		fail := func(code int, msg string) (any, error) {
			entry.Result, entry.Message = audit.Denied, msg
			s.record(r, id, entry)
			return nil, &core.HTTPError{Code: code, Msg: msg}
		}
		if s.opts.ReadOnly {
			return fail(http.StatusForbidden, "read-only mode: Node debug is disabled")
		}
		if !nodeName.MatchString(node) {
			return fail(http.StatusBadRequest, "invalid node name")
		}
		req := core.NodeDebugRequest{Node: node, Check: b.Check, Image: s.opts.NodeDebugImage, Namespace: s.opts.NodeDebugNamespace, User: id.User}
		for _, c := range NodeChecks {
			if c.ID == b.Check {
				req.Script = c.Script
			}
		}
		if b.Check == "custom" {
			req.Script = strings.TrimSpace(b.Command)
		}
		entry.Details = fmt.Sprintf("%s on node %s: %s", firstNonEmpty(b.Check, "?"), node, req.Script)
		if req.Script == "" {
			return fail(http.StatusBadRequest, "unknown check, or empty command")
		}
		if len(req.Script) > 2000 {
			return fail(http.StatusBadRequest, "command too long")
		}
		res, err := sp.Client.NodeDebug(r.Context(), ns, name, req)
		if err != nil {
			entry.Result, entry.Message = audit.Error, err.Error()
			s.record(r, id, entry)
			return nil, err
		}
		if res.ExitCode != 0 {
			entry.Result, entry.Message = audit.Error, firstLine(firstNonEmpty(res.Stderr, fmt.Sprintf("exit code %d", res.ExitCode)))
		}
		s.record(r, id, entry)
		return map[string]any{"result": res, "hints": troubleshoot.Explain(res.Stdout, res.Stderr, troubleshoot.Hint{Node: node})}, nil
	}))
}
