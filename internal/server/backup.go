package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/backup"
	"capi-dashboard/internal/core"
	"capi-dashboard/internal/hub"
)

// backupRoutes: etcd snapshots of a workload cluster. A snapshot holds every Secret of the cluster: taking,
// downloading and deleting one, and its schedule, are for administrators of the environment, audited.
func (s *Server) backupRoutes(m *http.ServeMux, read, administer func(func(*hub.Spoke, *http.Request) (any, error)) http.HandlerFunc) {
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/backups", read(func(sp *hub.Spoke, r *http.Request) (any, error) {
		ns, name := r.PathValue("ns"), r.PathValue("name")
		c, err := sp.Client.Get(core.CAPIGroup, "Cluster", ns, name)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"configured": s.opts.Backups != nil, "policy": backup.PolicyOf(c.GetAnnotations()), "backups": []backup.Backup{}}
		if s.opts.Backups == nil {
			return out, nil
		}
		out["store"] = s.opts.Backups.Store.Describe()
		list, err := s.opts.Backups.List(r.Context(), sp.Spec.Name, ns, name)
		if err != nil {
			out["error"] = err.Error()
		} else {
			out["backups"] = list
		}
		return out, nil
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/backups", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		if s.opts.Backups == nil {
			return nil, core.BadRequest("No backup storage: set BACKUP_DIR or BACKUP_S3_* on the hub")
		}
		b, info, err := s.opts.Backups.Take(r.Context(), sp.Spec.Name, r.PathValue("ns"), r.PathValue("name"), "manual")
		if err != nil {
			return nil, err
		}
		noteAudit(r, "%s, %.1f MiB, member %s", b.Name, float64(b.Size)/(1<<20), info.Member)
		return map[string]any{"message": fmt.Sprintf("Snapshot %s taken from the etcd member of %s (%.1f MiB, checked)", b.Name, info.Member, float64(b.Size)/(1<<20)), "backup": b}, nil
	}))
	m.HandleFunc("DELETE /api/m/{m}/clusters/{ns}/{name}/backups/{file}", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		if s.opts.Backups == nil {
			return nil, core.BadRequest("No backup storage")
		}
		noteAudit(r, "%s", r.PathValue("file"))
		if err := s.opts.Backups.Delete(r.Context(), sp.Spec.Name, r.PathValue("ns"), r.PathValue("name"), r.PathValue("file")); err != nil {
			return nil, err
		}
		return map[string]any{"message": "Snapshot " + r.PathValue("file") + " deleted"}, nil
	}))
	m.HandleFunc("POST /api/m/{m}/clusters/{ns}/{name}/backups/policy", administer(func(sp *hub.Spoke, r *http.Request) (any, error) {
		var b struct {
			Interval string `json:"interval"` // "" turns the automatic snapshots off
			Keep     int    `json:"keep"`
		}
		if err := decode(r, &b); err != nil {
			return nil, err
		}
		ann := map[string]any{backup.IntervalAnnotation: nil, backup.KeepAnnotation: nil}
		msg := "Automatic snapshots turned off"
		noteAudit(r, "off")
		if b.Interval != "" {
			d, err := time.ParseDuration(b.Interval)
			if err != nil || d < time.Hour || d > 30*24*time.Hour {
				return nil, core.BadRequest("Interval between 1h and 720h (e.g. 6h, 24h)")
			}
			if b.Keep < 1 || b.Keep > 365 {
				return nil, core.BadRequest("Keep between 1 and 365 snapshots")
			}
			if s.opts.Backups == nil {
				return nil, core.BadRequest("No backup storage: set BACKUP_DIR or BACKUP_S3_* on the hub")
			}
			ann[backup.IntervalAnnotation], ann[backup.KeepAnnotation] = b.Interval, strconv.Itoa(b.Keep)
			msg = fmt.Sprintf("A snapshot every %s, the last %d kept", b.Interval, b.Keep)
			noteAudit(r, "every %s, keep %d", b.Interval, b.Keep)
		}
		patch := map[string]any{"metadata": map[string]any{"annotations": ann}}
		if err := sp.Client.Patch(r.Context(), core.CAPIGroup, "Cluster", r.PathValue("ns"), r.PathValue("name"), types.MergePatchType, jsonBytes(patch)); err != nil {
			return nil, err
		}
		return map[string]any{"message": msg}, nil
	}))
	// Download: a snapshot holds every Secret of the cluster, so like the kubeconfig: admins only, audited.
	m.HandleFunc("GET /api/m/{m}/clusters/{ns}/{name}/backups/{file}", func(w http.ResponseWriter, r *http.Request) {
		id := identityOf(r)
		env := s.envOf(r)
		entry := audit.Entry{Action: "Download etcd snapshot", Details: r.PathValue("file"), Role: id.On(env) + " on " + envLabel(env), Env: env,
			Management: r.PathValue("m"), Namespace: r.PathValue("ns"), Cluster: r.PathValue("name")}
		sp, err := s.spoke(r, RoleAdmin)
		if err != nil {
			entry.Result, entry.Message = audit.Denied, err.Error()
			s.record(r, id, entry)
			writeErr(w, r, err)
			return
		}
		if s.opts.Backups == nil {
			writeErr(w, r, core.BadRequest("No backup storage"))
			return
		}
		rc, size, err := s.opts.Backups.Open(r.Context(), sp.Spec.Name, r.PathValue("ns"), r.PathValue("name"), r.PathValue("file"))
		if err != nil {
			entry.Result, entry.Message = audit.Error, err.Error()
			s.record(r, id, entry)
			writeErr(w, r, err)
			return
		}
		defer rc.Close()
		s.record(r, id, entry)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s"`, r.PathValue("name"), r.PathValue("file")))
		if size > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		}
		_, _ = io.Copy(w, rc)
	})
}

func jsonBytes(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
