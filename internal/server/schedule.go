package server

import (
	"net/http"

	"capi-dashboard/internal/core"
	"capi-dashboard/internal/schedule"
)

// scheduleRoutes: the scheduled operations as the requester may see them, and their approval. The creation is a
// route of the cluster (POST /api/m/{m}/clusters/{ns}/{name}/schedule).
func (s *Server) scheduleRoutes(m *http.ServeMux) {
	// envOfOp: the current environment of the operation's management cluster (it may have changed since).
	envOfOp := func(o schedule.Op) string {
		if sp, err := s.reg.Get(o.Management); err == nil {
			return sp.Spec.Env
		}
		return o.Env
	}
	m.HandleFunc("GET /api/schedule", s.json(func(r *http.Request) (any, error) {
		id, q := identityOf(r), r.URL.Query()
		if s.opts.Scheduler == nil {
			return map[string]any{"operations": []schedule.Op{}, "persisted": false}, nil
		}
		ops := s.opts.Scheduler.List(func(o schedule.Op) bool {
			if (q.Get("management") != "" && o.Management != q.Get("management")) || (q.Get("namespace") != "" && o.Namespace != q.Get("namespace")) ||
				(q.Get("cluster") != "" && o.Cluster != q.Get("cluster")) {
				return false
			}
			return id.HubAdmin || id.Can(envOfOp(o), RoleViewer)
		})
		type view struct {
			schedule.Op
			CanApprove bool `json:"canApprove"`
			CanCancel  bool `json:"canCancel"`
		}
		out := make([]view, len(ops))
		for i, o := range ops {
			admin := !s.opts.ReadOnly && id.Can(envOfOp(o), RoleAdmin)
			out[i] = view{Op: o,
				CanApprove: admin && o.Status == schedule.Pending && o.RequestedBy != id.User,
				CanCancel:  !s.opts.ReadOnly && (o.Status == schedule.Pending || o.Status == schedule.Approved) && (admin || o.RequestedBy == id.User),
			}
		}
		return map[string]any{"operations": out, "persisted": s.opts.Scheduler.Persisted()}, nil
	}))

	// decide wraps approve / reject / cancel: the operation's environment gives the role required, audited.
	decide := func(adminOnly bool, fn func(o schedule.Op, user string, r *http.Request) (schedule.Op, error)) http.HandlerFunc {
		return s.json(func(r *http.Request) (any, error) {
			id := identityOf(r)
			r, n := withNote(r)
			if s.opts.Scheduler == nil {
				return nil, core.BadRequest("Scheduling is not available")
			}
			o, ok := s.opts.Scheduler.Get(r.PathValue("id"))
			if !ok || !(id.HubAdmin || id.Can(envOfOp(o), RoleViewer)) {
				return nil, &core.HTTPError{Code: 404, Msg: "Operation not found"}
			}
			env := envOfOp(o)
			n.management, n.namespace, n.cluster = o.Management, o.Namespace, o.Cluster
			n.details = o.Describe()
			var err error
			switch {
			case s.opts.ReadOnly:
				err = &core.HTTPError{Code: 403, Msg: "The UI is read-only (READ_ONLY=1)"}
			case (adminOnly || o.RequestedBy != id.User) && !id.Can(env, RoleAdmin):
				err = &core.HTTPError{Code: 403, Msg: "Only an administrator of " + envLabel(env) + " can do this"}
			}
			var out schedule.Op
			if err == nil {
				out, err = fn(o, id.User, r)
			}
			res := map[string]any{"message": out.Message, "operation": out}
			s.recordChange(r, id, n, id.On(env)+" on "+envLabel(env), env, err, res)
			if err != nil {
				return nil, err
			}
			return res, nil
		})
	}
	m.HandleFunc("POST /api/schedule/{id}/approve", decide(true, func(o schedule.Op, user string, _ *http.Request) (schedule.Op, error) {
		return s.opts.Scheduler.Approve(o.ID, user)
	}))
	m.HandleFunc("POST /api/schedule/{id}/reject", decide(true, func(o schedule.Op, user string, r *http.Request) (schedule.Op, error) {
		var b struct{ Reason string }
		if err := decode(r, &b); err != nil {
			return o, err
		}
		if b.Reason != "" {
			note(r).details += ": " + b.Reason
		}
		return s.opts.Scheduler.Reject(o.ID, user, b.Reason)
	}))
	m.HandleFunc("POST /api/schedule/{id}/cancel", decide(false, func(o schedule.Op, user string, _ *http.Request) (schedule.Op, error) {
		return s.opts.Scheduler.Cancel(o.ID, user)
	}))
}
