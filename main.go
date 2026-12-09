// CAPI Console: an Argo CD-style web UI to manage Kubernetes clusters through Cluster API.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"capi-dashboard/internal/accounts"
	"capi-dashboard/internal/audit"
	"capi-dashboard/internal/backup"
	"capi-dashboard/internal/catalog"
	"capi-dashboard/internal/core"
	"capi-dashboard/internal/hub"
	"capi-dashboard/internal/notify"
	"capi-dashboard/internal/schedule"
	"capi-dashboard/internal/server"
)

//go:embed web
var webFS embed.FS

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	demo := os.Getenv("DEMO") == "1"
	readOnly := os.Getenv("READ_ONLY") == "1"
	host := env("HOST", "127.0.0.1") // no authentication: listen locally by default
	port := env("PORT", "8080")

	events := server.NewHub()
	reg, err := newRegistry(demo, events.Notify)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("hub: %d management cluster(s), stored in %s", reg.Len(), reg.StoreDescription())

	static, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	// Default: built-in accounts in a pod (reachable by others), no authentication on a machine (127.0.0.1).
	defaultAuth := "none"
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" && !demo {
		defaultAuth = "local"
	}
	auth := server.Auth{
		Mode:       env("AUTH_MODE", defaultAuth),
		AdminUsers: server.SplitList(os.Getenv("ADMIN_USERS")), AdminGroups: server.SplitList(os.Getenv("ADMIN_GROUPS")),
		ViewerUsers: server.SplitList(os.Getenv("VIEWER_USERS")), ViewerGroups: server.SplitList(os.Getenv("VIEWER_GROUPS")),
		LogoutURL: os.Getenv("LOGOUT_URL"),
	}
	if auth.EnvRoles, err = server.ParseEnvRoles(os.Getenv("ENV_ROLES")); err != nil {
		log.Fatal(err)
	}
	switch auth.Mode {
	case "none":
		if host != "127.0.0.1" && host != "localhost" {
			log.Printf("WARNING: no authentication (AUTH_MODE=none) and listening on %s: anyone who reaches it is admin", host)
		}
	case "local":
		auth.Local, err = newAccounts(demo)
		if err != nil {
			log.Fatalf("local accounts: %v", err)
		}
		log.Printf("auth: local accounts, stored in %s (sessions %s)", auth.Local.Describe(), auth.Local.TTL())
		if auth.SSO, err = newSSO(); err != nil {
			log.Fatalf("single sign-on: %v", err)
		}
		if auth.SSO != nil {
			log.Printf("auth: \"Sign in with %s\" (%s), hub admins users=%v groups=%v, viewers users=%v groups=%v, %d per-environment role(s)",
				auth.SSO.Name, auth.SSO.Issuer, auth.AdminUsers, auth.AdminGroups, auth.ViewerUsers, auth.ViewerGroups, len(auth.EnvRoles))
			if len(auth.AdminUsers)+len(auth.AdminGroups)+len(auth.ViewerUsers)+len(auth.ViewerGroups)+len(auth.EnvRoles) == 0 {
				log.Printf("WARNING: single sign-on without ADMIN_*, VIEWER_* or ENV_ROLES: no directory user can sign in")
			}
		}
	case "proxy":
		if host != "127.0.0.1" && host != "localhost" {
			log.Printf("WARNING: AUTH_MODE=proxy trusts X-Forwarded-* identity headers: listen on 127.0.0.1 behind an oauth2-proxy sidecar")
		}
		if len(auth.AdminUsers)+len(auth.AdminGroups) == 0 {
			log.Printf("WARNING: no ADMIN_USERS / ADMIN_GROUPS: every user is read-only")
		}
		log.Printf("auth: proxy headers, hub admins users=%v groups=%v, viewers users=%v groups=%v, %d per-environment role(s)",
			auth.AdminUsers, auth.AdminGroups, auth.ViewerUsers, auth.ViewerGroups, len(auth.EnvRoles))
	default:
		log.Fatalf("AUTH_MODE must be none, local or proxy, not %q", auth.Mode)
	}
	opts := server.Options{Demo: demo, ReadOnly: readOnly, Auth: auth, Versions: &core.ChartVersions{},
		NodeDebugImage: env("NODE_DEBUG_IMAGE", "busybox:1.37"), NodeDebugNamespace: env("NODE_DEBUG_NAMESPACE", "kube-system")}
	// Network plugins users may install with Helm (any published version): CNI_CATALOG, or Calico and Cilium.
	if opts.CNICatalog, err = core.LoadCNICatalog(os.Getenv("CNI_CATALOG")); err != nil {
		log.Fatalf("CNI_CATALOG: %v", err)
	}
	if opts.AddonCatalog, err = core.LoadAddonCatalog(os.Getenv("ADDON_CATALOG")); err != nil {
		log.Fatalf("ADDON_CATALOG: %v", err)
	}
	opts.Addons = newAddonCatalog(demo, opts.AddonCatalog)
	if err := core.LoadProviderRepos(os.Getenv("PROVIDER_REPOS")); err != nil {
		log.Fatalf("PROVIDER_REPOS: %v", err)
	}
	if opts.Audit, opts.AuditPersisted, err = newJournal(demo); err != nil {
		log.Fatalf("audit: %v", err)
	}
	// Notifications to Slack, Teams or a webhook: NOTIFY_*_URL, NOTIFY_EVENTS, CONSOLE_URL.
	if opts.Notifier, err = notify.FromEnv(); err != nil {
		log.Fatalf("notifications: %v", err)
	}
	if opts.Notifier != nil {
		st := opts.Notifier.Status()
		log.Printf("notifications: %s, events %s", strings.Join(st.Sinks, ", "), strings.Join(st.Categories, ", "))
		opts.Audit.OnRecord(notify.AuditHook(opts.Notifier))
	}
	// etcd snapshots of the workload clusters: BACKUP_DIR or BACKUP_S3_*.
	if opts.Backups, err = newBackups(demo, reg, opts.Audit); err != nil {
		log.Fatalf("backups: %v", err)
	}
	if opts.Backups != nil {
		log.Printf("etcd snapshots: %s", opts.Backups.Store.Describe())
		if opts.Notifier != nil {
			n := opts.Notifier
			opts.Backups.OnFailed = func(c core.ClusterSummary, err error) {
				n.Notify(notify.Event{Kind: "backup.failed", Category: notify.CatSchedule, Severity: notify.Critical, Management: c.Management,
					Namespace: c.Namespace, Cluster: c.Name, Title: fmt.Sprintf("Scheduled etcd snapshot of %s/%s on %s failed", c.Namespace, c.Name, c.Management),
					Text: err.Error()})
			}
		}
	}
	// Scheduled upgrades and scalings: kept with the hub's state, run by the hub.
	opts.Scheduler = newScheduler(demo, reg, opts.Audit)
	if opts.Notifier != nil {
		opts.Scheduler.OnChange = notify.ScheduleHook(opts.Notifier)
	}
	switch {
	case os.Getenv("ALLOWED_HOSTS") != "":
		opts.AllowedHosts = server.SplitList(os.Getenv("ALLOWED_HOSTS"))
	case auth.Mode == "none" && (host == "127.0.0.1" || host == "localhost"):
		// DNS rebinding protection for local use. Behind a proxy, the Ingress validates the host.
		opts.AllowedHosts = []string{"localhost", "127.0.0.1"}
	}
	// Health endpoint on its own port, for the kubelet probes when the UI only listens on 127.0.0.1.
	if hp := os.Getenv("HEALTH_PORT"); hp != "" {
		go func() {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
			hs := &http.Server{Addr: ":" + hp, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
			log.Printf("health endpoint → :%s/healthz", hp)
			if err := hs.ListenAndServe(); err != nil {
				log.Printf("health endpoint: %v", err)
			}
		}()
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(host, port),
		Handler:           server.New(reg, events, static, opts),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !demo && os.Getenv("TOKEN_ROTATION") != "off" {
		reg.StartRotation(ctx) // short-lived ServiceAccount tokens, renewed at half-life
	}
	go opts.Scheduler.Run(ctx, 30*time.Second)
	if opts.Backups != nil {
		go opts.Backups.Run(ctx, func() []core.ClusterSummary { l, _ := reg.Clusters(); return l }, 5*time.Minute)
	}
	if opts.Notifier != nil {
		every := 30 * time.Second
		if v := os.Getenv("NOTIFY_INTERVAL"); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d >= time.Second {
				every = d
			} else {
				log.Fatalf("NOTIFY_INTERVAL: a duration of at least 1s (30s, 1m), not %q", v)
			}
		}
		if demo {
			notify.StartupGrace = 3 * time.Second // simulated management clusters: no cache to fill
		}
		go notify.NewWatcher(opts.Notifier, reg).Run(ctx, every)
		go notify.NewCapacityWatcher(opts.Notifier, metricsSource{reg}).Run(ctx, 5*time.Minute)
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	mode := ""
	if demo {
		mode = " (demo mode)"
	}
	display := host
	if host == "0.0.0.0" {
		display = "localhost"
	}
	log.Printf("CAPI Console%s → http://%s", mode, net.JoinHostPort(display, port))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// newRegistry picks where registrations are stored and seeds the hub:
//   - demo mode: simulated management clusters, in memory;
//   - in a pod: Secrets in the hub's namespace (like Argo CD's cluster secrets);
//   - on a machine: a local file, seeded with the current kubeconfig context on first start.
func newRegistry(demo bool, notify func()) (*hub.Registry, error) {
	if demo {
		reg := hub.NewRegistry(&hub.MemoryStore{}, notify)
		for _, s := range []hub.Spec{
			{Name: "mgmt-eu", Env: "prd", Source: "demo", Context: "eu"},
			{Name: "mgmt-us", Env: "recette", Source: "demo", Context: "us"},
			// Unreachable on purpose, to show how the hub reports a management cluster that is down.
			{Name: "mgmt-lab", Env: "dev", Source: "token", Server: "https://10.255.255.1:6443", Token: "demo", Insecure: true},
		} {
			if err := reg.Ephemeral(s); err != nil {
				return nil, err
			}
		}
		return reg, nil
	}

	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, err
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return nil, err
		}
		reg := hub.NewRegistry(&hub.SecretStore{Client: cs, Namespace: podNamespace()}, notify)
		if err := reg.Load(); err != nil {
			return nil, err
		}
		// Optionally manage the cluster the hub runs in (when it is itself a management cluster).
		if os.Getenv("MANAGE_IN_CLUSTER") == "1" {
			if err := reg.Ephemeral(hub.Spec{Name: "in-cluster", Source: "in-cluster"}); err != nil {
				return nil, err
			}
		}
		return reg, nil
	}

	reg := hub.NewRegistry(&hub.FileStore{Path: hub.DefaultFilePath()}, notify)
	if err := reg.Load(); err != nil {
		return nil, err
	}
	if reg.Len() == 0 {
		if ctx := reg.CurrentKubeContext(); ctx != "" {
			log.Printf("hub: registering the current kubeconfig context %q as the first management cluster", ctx)
			if err := reg.Adopt(hub.Spec{Name: sanitize(ctx), Source: "kubeconfig", Context: ctx}); err != nil {
				return nil, err
			}
		}
	}
	return reg, nil
}

// newAccounts opens the store of the built-in accounts (AUTH_MODE=local): Secrets in a pod, files on a machine,
// memory in demo mode. On first start it creates the "admin" account with a random password.
func newAccounts(demo bool) (*accounts.Manager, error) {
	ttl, err := time.ParseDuration(env("SESSION_TTL", "12h"))
	if err != nil || ttl < time.Minute {
		return nil, fmt.Errorf("SESSION_TTL: invalid duration %q", os.Getenv("SESSION_TTL"))
	}
	var store accounts.Store
	switch {
	case demo:
		store = &accounts.MemoryStore{}
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, err
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return nil, err
		}
		store = &accounts.SecretStore{Client: cs, Namespace: podNamespace()}
	default:
		store = &accounts.FileStore{Dir: filepath.Dir(hub.DefaultFilePath())}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, boot, err := accounts.New(ctx, store, ttl)
	if err != nil {
		return nil, err
	}
	if boot != nil {
		if demo {
			log.Printf("auth: initial account %q, password %s (demo mode)", accounts.BootstrapUser, boot.Password)
		} else {
			log.Printf("auth: created the initial account %q with a random password. Read it with:\n    %s\n  then sign in and change it (Account menu).", accounts.BootstrapUser, boot.Hint)
		}
	}
	return m, nil
}

// newSSO reads the optional single sign-on of local mode (OIDC_ISSUER, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET…).
func newSSO() (*server.SSO, error) {
	issuer := os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		return nil, nil
	}
	c := &server.SSO{
		Name:         env("OIDC_NAME", "SSO"),
		Issuer:       issuer,
		InternalURL:  os.Getenv("OIDC_INTERNAL_URL"),
		ClientID:     os.Getenv("OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
		RedirectURL:  os.Getenv("OIDC_REDIRECT_URL"),
		Scopes:       strings.Fields(strings.ReplaceAll(env("OIDC_SCOPES", "openid profile email groups"), ",", " ")),
		UserClaim:    os.Getenv("OIDC_USER_CLAIM"),
		GroupsClaim:  env("OIDC_GROUPS_CLAIM", "groups"),
		AutoRedirect: os.Getenv("OIDC_AUTO_REDIRECT") == "1",
	}
	if c.ClientID == "" {
		return nil, fmt.Errorf("OIDC_ISSUER is set but OIDC_CLIENT_ID is empty")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if f := os.Getenv("OIDC_CA_FILE"); f != "" {
		pem, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("OIDC_CA_FILE: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("OIDC_CA_FILE: no PEM certificate in %s", f)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	c.HTTPClient = &http.Client{Transport: tr, Timeout: 20 * time.Second}
	return c, nil
}

// newJournal: the audit journal of the console. In a cluster it is kept in Secrets of the hub's namespace, else in
// files next to the hub's state (demo: memory only). AUDIT_RETENTION_DAYS: days kept (default 90, 0: forever).
func newJournal(demo bool) (*audit.Journal, bool, error) {
	o := audit.Options{}
	if v := os.Getenv("AUDIT_RETENTION_DAYS"); v != "" {
		var days int
		if _, err := fmt.Sscan(v, &days); err != nil || days < 0 {
			return nil, false, fmt.Errorf("AUDIT_RETENTION_DAYS: invalid number of days %q", v)
		}
		o.Retention = time.Duration(days) * 24 * time.Hour
		if days == 0 {
			o.Retention = -1
		}
	}
	var backend audit.Backend
	switch {
	case demo:
		return audit.New(context.Background(), nil, o), false, nil
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		cfg, err := rest.InClusterConfig()
		if err != nil {
			return nil, false, err
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return nil, false, err
		}
		backend = &audit.SecretStore{Client: cs, Namespace: podNamespace()}
	default:
		backend = &audit.FileStore{Dir: filepath.Join(filepath.Dir(hub.DefaultFilePath()), "audit")}
	}
	return audit.New(context.Background(), backend, o), true, nil
}

func podNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		return strings.TrimSpace(string(b))
	}
	return "capi-dashboard"
}

// sanitize turns a kubeconfig context name into a valid management cluster name.
func sanitize(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	if out == "" {
		out = "management"
	}
	return out
}

// metricsSource: the registry, plus the metrics of a workload cluster (capacity notifications).
type metricsSource struct{ *hub.Registry }

func (m metricsSource) Metrics(ctx context.Context, management, ns, name string) (*core.Metrics, error) {
	sp, err := m.Get(management)
	if err != nil {
		return nil, err
	}
	return sp.Svc.C.WorkloadMetrics(ctx, ns, name)
}

// newScheduler: scheduled operations, in a Secret of the hub's namespace in a cluster, else in a file next to the
// hub's state (demo: memory).
// newAddonCatalog: the catalog of add-ons as hub administrators edit it, kept in the hub's namespace (in a cluster),
// ~/.capi-dashboard/addon-catalog.json (locally) or in memory (demo).
func newAddonCatalog(demo bool, defaults []core.HelmAddon) *catalog.Catalog {
	var backend catalog.Backend
	switch {
	case demo:
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		cfg, err := rest.InClusterConfig()
		if err != nil {
			log.Fatalf("add-on catalog: %v", err)
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			log.Fatalf("add-on catalog: %v", err)
		}
		backend = &catalog.SecretStore{Client: cs, Namespace: podNamespace()}
	default:
		backend = &catalog.FileStore{Path: filepath.Join(filepath.Dir(hub.DefaultFilePath()), "addon-catalog.json")}
	}
	c, err := catalog.New(context.Background(), defaults, backend)
	if err != nil {
		log.Fatalf("add-on catalog: %v", err)
	}
	if i := c.Info(); i.Custom {
		log.Printf("add-on catalog: %d add-ons, edited by %s (%s)", len(c.List()), i.UpdatedBy, i.Storage)
	}
	return c
}

func newScheduler(demo bool, reg *hub.Registry, j *audit.Journal) *schedule.Scheduler {
	var backend schedule.Backend
	switch {
	case demo:
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		cfg, err := rest.InClusterConfig()
		if err != nil {
			log.Fatalf("schedule: %v", err)
		}
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			log.Fatalf("schedule: %v", err)
		}
		backend = &schedule.SecretStore{Client: cs, Namespace: podNamespace()}
	default:
		backend = &schedule.FileStore{Path: filepath.Join(filepath.Dir(hub.DefaultFilePath()), "schedule.json")}
	}
	return schedule.New(context.Background(), scheduleRunner{reg}, backend, j)
}

// scheduleRunner: the registry as the scheduler sees it.
type scheduleRunner struct{ reg *hub.Registry }

func (r scheduleRunner) Summary(management, ns, name string) (*core.ClusterSummary, error) {
	sp, err := r.reg.Get(management)
	if err != nil {
		return nil, err
	}
	list, err := sp.Svc.ListClusters()
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		if c.Namespace == ns && c.Name == name {
			return &c, nil
		}
	}
	return nil, nil
}

func (r scheduleRunner) Upgrade(ctx context.Context, management, ns, name, version string) (*core.Result, error) {
	sp, err := r.reg.Get(management)
	if err != nil {
		return nil, err
	}
	return sp.Svc.Upgrade(ctx, ns, name, version)
}

func (r scheduleRunner) Scale(ctx context.Context, management, ns, name string, t core.Target, replicas int64) (*core.Result, error) {
	sp, err := r.reg.Get(management)
	if err != nil {
		return nil, err
	}
	return sp.Svc.Scale(ctx, ns, name, t, replicas)
}

// newBackups: where the etcd snapshots go. BACKUP_DIR (a PersistentVolume mounted in the hub, or a local folder), or
// an S3 bucket: BACKUP_S3_ENDPOINT, BACKUP_S3_BUCKET, BACKUP_S3_REGION (default us-east-1), BACKUP_S3_ACCESS_KEY,
// BACKUP_S3_SECRET_KEY, BACKUP_S3_PREFIX (default capi-console/etcd/). Neither: no snapshots (nil). Demo: a temporary folder.
func newBackups(demo bool, reg *hub.Registry, j *audit.Journal) (*backup.Manager, error) {
	var store backup.Store
	prefix := os.Getenv("BACKUP_S3_PREFIX")
	switch {
	case os.Getenv("BACKUP_S3_ENDPOINT") != "" || os.Getenv("BACKUP_S3_BUCKET") != "":
		s3 := &backup.S3Store{Endpoint: os.Getenv("BACKUP_S3_ENDPOINT"), Bucket: os.Getenv("BACKUP_S3_BUCKET"), Region: os.Getenv("BACKUP_S3_REGION"),
			AccessKey: os.Getenv("BACKUP_S3_ACCESS_KEY"), SecretKey: os.Getenv("BACKUP_S3_SECRET_KEY")}
		if s3.Region == "" {
			s3.Region = "us-east-1"
		}
		if u, err := url.Parse(s3.Endpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || s3.Bucket == "" || s3.AccessKey == "" || s3.SecretKey == "" {
			return nil, fmt.Errorf("BACKUP_S3_ENDPOINT (http(s) URL), BACKUP_S3_BUCKET, BACKUP_S3_ACCESS_KEY and BACKUP_S3_SECRET_KEY are required")
		}
		if prefix == "" {
			prefix = "capi-console/etcd/"
		}
		store = s3
	case os.Getenv("BACKUP_DIR") != "":
		store = &backup.DirStore{Dir: os.Getenv("BACKUP_DIR")}
	case demo:
		store = &backup.DirStore{Dir: filepath.Join(os.TempDir(), "capi-console-demo-backups")}
	default:
		return nil, nil
	}
	snap := func(ctx context.Context, management, ns, name string, w io.Writer) (*core.SnapshotInfo, error) {
		sp, err := reg.Get(management)
		if err != nil {
			return nil, err
		}
		return sp.Svc.C.EtcdSnapshot(ctx, ns, name, w)
	}
	m := backup.New(store, prefix, snap, j)
	m.EnvOf = func(management string) string { return reg.Envs()[management] }
	m.TempDir = os.Getenv("BACKUP_TMP_DIR") // default: the system's temporary folder (an emptyDir in the hub's pod)
	return m, nil
}
