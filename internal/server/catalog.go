package server

import (
	"context"
	"net/http"

	"capi-dashboard/internal/catalog"
	"capi-dashboard/internal/core"
)

// Catalog of add-ons: every user reads it, hub administrators edit it (it is offered on every management cluster).
func (s *Server) catalogRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/addons/catalog", s.json(func(r *http.Request) (any, error) {
		return s.withVersions(r.Context(), s.addons.List()), nil
	}))
	m.HandleFunc("GET /api/addons/catalog/info", s.json(func(r *http.Request) (any, error) {
		return s.addons.Info(), nil
	}))
	put := func(r *http.Request, name string) (any, error) {
		var a core.HelmAddon
		if err := decode(r, &a); err != nil {
			return nil, err
		}
		if name != "" {
			if _, ok := s.addons.Get(name); !ok {
				return nil, core.BadRequest("No add-on %q in the catalog", name)
			}
			a.Name = name // the name is in the labels of its releases: it cannot change
		} else if _, ok := s.addons.Get(a.Name); ok {
			return nil, core.BadRequest("The catalog already has an add-on %q: edit it", a.Name)
		}
		if err := catalog.Validate(&a); err != nil {
			return nil, err
		}
		noteAudit(r, "%s: chart %s of %s", a.Name, a.ChartName, a.RepoURL)
		if err := s.checkChart(r.Context(), a); err != nil {
			return nil, err
		}
		added, err := s.addons.Put(r.Context(), a, identityOf(r).User)
		if err != nil {
			return nil, err
		}
		a, _ = s.addons.Get(a.Name)
		msg := a.DisplayName + " updated in the catalog"
		if added {
			msg = a.DisplayName + " added to the catalog: administrators can install it in their clusters"
		}
		return map[string]any{"message": msg, "addon": a}, nil
	}
	m.HandleFunc("POST /api/addons/catalog", s.write(func(r *http.Request) (any, error) { return put(r, "") }))
	m.HandleFunc("PUT /api/addons/catalog/{addon}", s.write(func(r *http.Request) (any, error) { return put(r, r.PathValue("addon")) }))
	m.HandleFunc("DELETE /api/addons/catalog/{addon}", s.write(func(r *http.Request) (any, error) {
		noteAudit(r, "%s", r.PathValue("addon"))
		a, err := s.addons.Delete(r.Context(), r.PathValue("addon"), identityOf(r).User)
		if err != nil {
			return nil, err
		}
		return &core.Result{Message: a.DisplayName + " removed from the catalog. Where it is installed, it stays (it can still be uninstalled)."}, nil
	}))
	m.HandleFunc("POST /api/addons/catalog/reset", s.write(func(r *http.Request) (any, error) {
		if err := s.addons.Reset(r.Context(), identityOf(r).User); err != nil {
			return nil, err
		}
		return &core.Result{Message: "The catalog is back to the built-in add-ons"}, nil
	}))
}

// checkChart reads the repository: the chart must be there with at least one version.
func (s *Server) checkChart(ctx context.Context, a core.HelmAddon) error {
	v, err := s.opts.Versions.Versions(ctx, a)
	if err != nil {
		return core.BadRequest("Cannot read chart %s from %s: %v", a.ChartName, a.RepoURL, err)
	}
	if len(v) == 0 {
		return core.BadRequest("%s publishes no stable version of chart %s", a.RepoURL, a.ChartName)
	}
	return nil
}
