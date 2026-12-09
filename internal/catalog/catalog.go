// Package catalog keeps the catalog of add-ons that administrators install in the clusters. It starts as the
// built-in catalog (or ADDON_CATALOG); hub administrators then add, edit and remove its entries from the UI, and the
// result is kept in the hub's namespace (or a local file).
package catalog

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"capi-dashboard/internal/core"
)

// Backend keeps the catalog between restarts.
type Backend interface {
	Load(ctx context.Context) (*Doc, error) // nil, nil: never edited
	Save(ctx context.Context, d *Doc) error
	Describe() string
}

// Doc is the catalog as edited by the administrators.
type Doc struct {
	Addons    []core.HelmAddon `json:"addons"`
	UpdatedAt time.Time        `json:"updatedAt"`
	UpdatedBy string           `json:"updatedBy"`
}

// Catalog: the add-ons offered, safe for concurrent use.
type Catalog struct {
	mu       sync.RWMutex
	defaults []core.HelmAddon
	doc      *Doc // nil: the defaults
	backend  Backend
}

// New loads the catalog edited earlier, or starts from defaults. backend nil: kept in memory only.
func New(ctx context.Context, defaults []core.HelmAddon, backend Backend) (*Catalog, error) {
	c := &Catalog{defaults: defaults, backend: backend}
	if backend != nil {
		d, err := backend.Load(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", backend.Describe(), err)
		}
		c.doc = d
	}
	return c, nil
}

// Info describes the catalog: edited (and by whom) or the built-in one.
type Info struct {
	Custom    bool      `json:"custom"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
	UpdatedBy string    `json:"updatedBy,omitempty"`
	Storage   string    `json:"storage"`
}

func (c *Catalog) Info() Info {
	c.mu.RLock()
	defer c.mu.RUnlock()
	i := Info{Storage: "memory (lost at restart)"}
	if c.backend != nil {
		i.Storage = c.backend.Describe()
	}
	if c.doc != nil {
		i.Custom, i.UpdatedAt, i.UpdatedBy = true, c.doc.UpdatedAt, c.doc.UpdatedBy
	}
	return i
}

// List returns the add-ons of the catalog (a copy).
func (c *Catalog) List() []core.HelmAddon {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]core.HelmAddon(nil), c.current()...)
}

func (c *Catalog) current() []core.HelmAddon {
	if c.doc != nil {
		return c.doc.Addons
	}
	return c.defaults
}

// Get returns the add-on name of the catalog.
func (c *Catalog) Get(name string) (core.HelmAddon, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, a := range c.current() {
		if a.Name == name {
			return a, true
		}
	}
	return core.HelmAddon{}, false
}

// Put adds a (or replaces the entry of the same name), checked by Validate. It returns whether it was new.
func (c *Catalog) Put(ctx context.Context, a core.HelmAddon, user string) (added bool, err error) {
	if err := Validate(&a); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	list := append([]core.HelmAddon(nil), c.current()...)
	added = true
	for i := range list {
		if list[i].Name == a.Name {
			list[i], added = a, false
		}
	}
	if added {
		if len(list) >= MaxEntries {
			return false, core.BadRequest("The catalog is limited to %d add-ons", MaxEntries)
		}
		list = append(list, a)
	}
	return added, c.save(ctx, list, user)
}

// Delete removes the add-on name from the catalog. Its releases stay in the clusters (they can still be uninstalled).
func (c *Catalog) Delete(ctx context.Context, name, user string) (core.HelmAddon, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	list := []core.HelmAddon{}
	var gone *core.HelmAddon
	for _, a := range c.current() {
		if a.Name == name {
			gone = &a
			continue
		}
		list = append(list, a)
	}
	if gone == nil {
		return core.HelmAddon{}, core.BadRequest("No add-on %q in the catalog", name)
	}
	return *gone, c.save(ctx, list, user)
}

// Reset goes back to the built-in catalog.
func (c *Catalog) Reset(ctx context.Context, user string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.save(ctx, append([]core.HelmAddon(nil), c.defaults...), user)
}

func (c *Catalog) save(ctx context.Context, list []core.HelmAddon, user string) error {
	d := &Doc{Addons: list, UpdatedAt: time.Now().UTC().Truncate(time.Second), UpdatedBy: user}
	if c.backend != nil {
		if err := c.backend.Save(ctx, d); err != nil {
			return fmt.Errorf("saving the catalog to %s: %w", c.backend.Describe(), err)
		}
	}
	c.doc = d
	return nil
}

// MaxEntries: entries of the catalog at most.
const MaxEntries = 100

var (
	addonName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)
	chartName = regexp.MustCompile(`^[a-zA-Z0-9]([-a-zA-Z0-9._]{0,61}[a-zA-Z0-9])?$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	release   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,51}[a-z0-9])?$`)
)

// Validate checks and cleans an entry written in the UI. Only the fields of an add-on are kept (no CRD chart nor
// companions: those are for network plugins).
func Validate(a *core.HelmAddon) error {
	*a = core.HelmAddon{
		Name: strings.TrimSpace(a.Name), DisplayName: strings.TrimSpace(a.DisplayName), Description: strings.TrimSpace(a.Description),
		Category: strings.TrimSpace(a.Category), RepoURL: strings.TrimSpace(a.RepoURL), ChartName: strings.TrimSpace(a.ChartName),
		Namespace: strings.TrimSpace(a.Namespace), ReleaseName: strings.TrimSpace(a.ReleaseName), ValuesTemplate: a.ValuesTemplate,
	}
	switch {
	case !addonName.MatchString(a.Name):
		return core.BadRequest("Name: lowercase letters, digits and dashes, 32 characters at most (it is used in labels)")
	case a.Name == "cni":
		return core.BadRequest("The name %q is reserved", a.Name)
	case a.DisplayName == "" || len(a.DisplayName) > 64:
		return core.BadRequest("Display name: 1 to 64 characters")
	case len(a.Category) > 32:
		return core.BadRequest("Category: 32 characters at most")
	case len(a.Description) > 500:
		return core.BadRequest("Description: 500 characters at most")
	case !chartName.MatchString(a.ChartName):
		return core.BadRequest("Invalid chart name %q", a.ChartName)
	case !dnsLabel.MatchString(a.Namespace):
		return core.BadRequest("Namespace: a DNS label (lowercase letters, digits and dashes)")
	case a.ReleaseName != "" && !release.MatchString(a.ReleaseName):
		return core.BadRequest("Release name: lowercase letters, digits and dashes, 53 characters at most")
	case len(a.ValuesTemplate) > core.MaxAddonValues:
		return core.BadRequest("Values over %d KiB", core.MaxAddonValues>>10)
	}
	u, err := url.Parse(a.RepoURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return core.BadRequest("Repository: the URL of a Helm repository, https://… (the one of helm repo add; OCI registries are not supported)")
	}
	return nil
}
