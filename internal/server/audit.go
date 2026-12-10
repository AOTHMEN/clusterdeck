package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/core"
)

// Audit journal: every change made through the console (and every sign-in) is an entry. The handlers of changes
// describe what they do with noteAudit; the wrappers (write, writeOn, userAdmin) record the entry with its result.

// actions names the changes by route.
var actions = map[string]string{
	"POST /api/managements/{m}/rotate":                                "Rotate token",
	"PATCH /api/managements/{m}":                                      "Set environment",
	"POST /api/managements":                                           "Register management cluster",
	"POST /api/notifications/test":                                    "Test notifications",
	"POST /api/addons/catalog":                                        "Add catalog add-on",
	"PUT /api/addons/catalog/{addon}":                                 "Edit catalog add-on",
	"DELETE /api/addons/catalog/{addon}":                              "Remove catalog add-on",
	"POST /api/addons/catalog/reset":                                  "Reset add-on catalog",
	"DELETE /api/managements/{m}":                                     "Unregister management cluster",
	"POST /api/m/{m}/clusters/{ns}/{name}/scale":                      "Scale",
	"POST /api/m/{m}/clusters/{ns}/{name}/upgrade":                    "Upgrade Kubernetes",
	"POST /api/m/{m}/clusters/{ns}/{name}/pause":                      "Pause",
	"POST /api/m/{m}/clusters/{ns}/{name}/cni":                        "Install CNI",
	"POST /api/m/{m}/clusters/{ns}/{name}/addons":                     "Install add-on",
	"POST /api/m/{m}/clusters/{ns}/{name}/schedule":                   "Schedule operation",
	"POST /api/m/{m}/clusters/{ns}/{name}/backups":                    "Take etcd snapshot",
	"DELETE /api/m/{m}/clusters/{ns}/{name}/backups/{file}":           "Delete etcd snapshot",
	"POST /api/m/{m}/clusters/{ns}/{name}/backups/policy":             "Set backup schedule",
	"POST /api/schedule/{id}/approve":                                 "Approve operation",
	"POST /api/schedule/{id}/reject":                                  "Reject operation",
	"POST /api/schedule/{id}/cancel":                                  "Cancel operation",
	"DELETE /api/m/{m}/clusters/{ns}/{name}/addons/{addon}":           "Uninstall add-on",
	"DELETE /api/m/{m}/clusters/{ns}/{name}":                          "Delete cluster",
	"POST /api/m/{m}/clusters/{ns}/{name}/machines/{machine}/replace": "Replace machine",
	"POST /api/m/{m}/clusters/{ns}/{name}/autorepair":                 "Automatic repair",
	"POST /api/m/{m}/clusters/{ns}/{name}/certificates/renew":         "Renew certificates",
	"POST /api/m/{m}/clusters/{ns}/{name}/certificates/auto-renew":    "Certificate auto-renewal",
	"POST /api/m/{m}/apply":                                           "Apply",
	"POST /api/m/{m}/clusterclass-catalog/{id}/install":               "Install ClusterClass",
	"POST /api/users":                                                 "Create user",
	"PATCH /api/users/{u}":                                            "Update user",
	"POST /api/users/{u}/password":                                    "Reset password",
	"DELETE /api/users/{u}":                                           "Delete user",
}

type auditNote struct {
	action, details                string
	management, namespace, cluster string
	skip                           bool
}

type noteKey struct{}

func withNote(r *http.Request) (*http.Request, *auditNote) {
	n := &auditNote{}
	return r.WithContext(context.WithValue(r.Context(), noteKey{}, n)), n
}

func note(r *http.Request) *auditNote {
	if n, ok := r.Context().Value(noteKey{}).(*auditNote); ok {
		return n
	}
	return &auditNote{} // outside a recorded change: ignored
}

// noteAudit describes the change being made ("MachineDeployment md-0 → 3 replicas").
func noteAudit(r *http.Request, format string, a ...any) { note(r).details = fmt.Sprintf(format, a...) }

func (s *Server) source(id *Identity) string {
	switch {
	case id.SSO:
		return "sso"
	case s.opts.Auth.Mode == "proxy":
		return "proxy"
	case s.opts.Auth.Mode == "local":
		return "local"
	}
	return ""
}

// record writes an entry of the request's user (time, IP and source filled in).
func (s *Server) record(r *http.Request, id *Identity, e audit.Entry) {
	if e.User == "" && id != nil {
		e.User = id.User
	}
	if id != nil && e.Source == "" {
		e.Source = s.source(id)
	}
	e.IP = clientIP(r)
	s.opts.Audit.Record(e) // nil journal: written to the log only
}

// recordChange records the change of a request: its route names the action, its path values say where.
func (s *Server) recordChange(r *http.Request, id *Identity, n *auditNote, role, env string, err error, out any) {
	if n.skip {
		return
	}
	e := audit.Entry{Role: role, Env: env, Management: r.PathValue("m"), Namespace: r.PathValue("ns"), Cluster: r.PathValue("name"),
		Action: firstNonEmpty(n.action, actions[r.Pattern], r.Method+" "+r.URL.Path), Details: n.details}
	if n.cluster != "" {
		e.Namespace, e.Cluster = n.namespace, n.cluster
	}
	if n.management != "" {
		e.Management = n.management
	}
	if u := r.PathValue("u"); u != "" && e.Details == "" {
		e.Details = "user " + u
	}
	switch {
	case err != nil:
		e.Result, e.Message = audit.Error, err.Error()
		if he := (*core.HTTPError)(nil); errors.As(err, &he) && he.Code == http.StatusForbidden {
			e.Result = audit.Denied
		}
	default:
		e.Message = resultMessage(out)
	}
	s.record(r, id, e)
}

// resultMessage: the message of a handler's answer, if it has one.
func resultMessage(out any) string {
	switch v := out.(type) {
	case core.Result:
		return v.Message
	case *core.Result:
		if v != nil {
			return v.Message
		}
	case map[string]any:
		if m, ok := v["message"].(string); ok {
			return m
		}
	}
	return ""
}

// auditRoutes: GET /api/audit, the journal as the requester may see it. Hub administrators see everything;
// the others see the changes made on the management clusters of the environments they can read (sign-ins and
// the administration of the hub are for hub administrators only).
func (s *Server) auditRoutes(m *http.ServeMux) {
	// Notifications: destinations (never their URLs, which are secrets) and last deliveries, for hub administrators.
	m.HandleFunc("GET /api/notifications", s.json(func(r *http.Request) (any, error) {
		if !identityOf(r).HubAdmin {
			return nil, &core.HTTPError{Code: http.StatusForbidden, Msg: "Only hub administrators see the notifications"}
		}
		return s.opts.Notifier.Status(), nil
	}))
	m.HandleFunc("POST /api/notifications/test", s.write(func(r *http.Request) (any, error) {
		if s.opts.Notifier == nil {
			return nil, &core.HTTPError{Code: http.StatusBadRequest, Msg: "no notification destination: set NOTIFY_SLACK_WEBHOOK_URL, NOTIFY_TEAMS_WEBHOOK_URL or NOTIFY_WEBHOOK_URL"}
		}
		s.opts.Notifier.Test(identityOf(r).User)
		return map[string]any{"sent": true}, nil
	}))
	m.HandleFunc("GET /api/audit", s.json(func(r *http.Request) (any, error) {
		id, q := identityOf(r), r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		if s.opts.Audit == nil {
			return map[string]any{"entries": []audit.Entry{}, "persisted": false}, nil
		}
		entries := s.opts.Audit.List(audit.Filter{
			Management: q.Get("management"), Namespace: q.Get("namespace"), Cluster: q.Get("cluster"), User: q.Get("user"), Limit: limit,
			Visible: func(e audit.Entry) bool {
				if id.HubAdmin {
					return true
				}
				return !e.HubLevel() && id.Can(e.Env, RoleViewer)
			},
		})
		return map[string]any{"entries": entries, "persisted": s.opts.AuditPersisted}, nil
	}))
}

// describeApply notes the objects of an applied YAML; the creation of a cluster is recorded on that cluster.
// A dry run changes nothing: not recorded.
func describeApply(r *http.Request, text string, dryRun bool) {
	n := note(r)
	if dryRun {
		n.skip = true
		return
	}
	objs, err := core.ParseYAML(text)
	if err != nil {
		return
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.GetKind()+" "+o.GetNamespace()+"/"+o.GetName())
		if o.GetKind() == "Cluster" && n.cluster == "" {
			n.namespace, n.cluster = o.GetNamespace(), o.GetName()
		}
	}
	if len(names) > 20 {
		names = append(names[:20], fmt.Sprintf("… %d more", len(names)-20))
	}
	n.details = strings.Join(names, ", ")
}

// envRolesNote: ", dev=admin, recette=viewer" (sorted), or "".
func envRolesNote(envs map[string]string) string {
	var parts []string
	for env, role := range envs {
		parts = append(parts, env+"="+role)
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}
