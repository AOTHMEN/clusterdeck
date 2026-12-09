package hub

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"capi-dashboard/internal/core"
)

// Objects created in a management cluster when it is registered from a kubeconfig context
// (the equivalent of `argocd cluster add`). Keep in sync with deploy/spoke-rbac.yaml.
const (
	ManagerNamespace = "capi-dashboard"
	ManagerName      = "capi-dashboard-manager"
	managerTokenName = "capi-dashboard-manager-token"
)

// ManagerRules are the permissions the hub needs on a management cluster.
var ManagerRules = []rbacv1.PolicyRule{
	// Read + watch (real-time cache) and actions on every Cluster API group.
	{APIGroups: []string{"cluster.x-k8s.io", "controlplane.cluster.x-k8s.io", "infrastructure.cluster.x-k8s.io", "bootstrap.cluster.x-k8s.io",
		"addons.cluster.x-k8s.io", "ipam.cluster.x-k8s.io", "runtime.cluster.x-k8s.io"},
		Resources: []string{"*"}, Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
	{APIGroups: []string{"clusterctl.cluster.x-k8s.io"}, Resources: []string{"providers"}, Verbs: []string{"get", "list", "watch"}},
	// Events, and the management cluster status page (nodes, controllers and their pods).
	{APIGroups: []string{""}, Resources: []string{"events", "nodes", "pods", "namespaces"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list"}},
	// Workload cluster kubeconfigs (<cluster>-kubeconfig).
	{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
	// Diagnostics: controller logs, leader election, admission webhooks and their endpoints.
	{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
	{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"}, Verbs: []string{"get", "list"}},
	{APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: []string{"list"}},
}

// EtcdRules let the hub run read-only etcdctl commands (endpoint status / health, member list) inside the
// etcd static pods. Bound in kube-system only. Delete the capi-dashboard-manager-etcd Role to disable etcd checks.
var EtcdRules = []rbacv1.PolicyRule{
	{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"create", "get"}},
}

// RotationRules let the hub renew its own short-lived tokens and delete its long-lived one (namespace capi-dashboard).
var RotationRules = []rbacv1.PolicyRule{
	{APIGroups: []string{""}, Resources: []string{"serviceaccounts/token"}, ResourceNames: []string{ManagerName}, Verbs: []string{"create"}},
	{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"list"}},
	{APIGroups: []string{""}, Resources: []string{"secrets"}, ResourceNames: []string{managerTokenName}, Verbs: []string{"delete"}},
}

// RegisterFromContext uses the credentials of a local kubeconfig context ONCE to create a dedicated
// ServiceAccount in the management cluster, then registers the management cluster with that account's token.
// The hub never stores the user's own credentials. serverOverride is the API URL as seen from the hub
// (when it differs from the kubeconfig's, e.g. 127.0.0.1 on a laptop).
func (r *Registry) RegisterFromContext(ctx context.Context, name, env, kubeContext, serverOverride string) error {
	if kubeContext == "" {
		return core.BadRequest("A kubeconfig context is required")
	}
	if _, err := NormalizeEnv(env); err != nil {
		return err
	}
	cfg, err := r.restConfig(Spec{Source: "kubeconfig", Context: kubeContext})
	if err != nil {
		return core.BadRequest("Context %q: %v", kubeContext, err)
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	token, ca, err := installManager(ctx, cs)
	if err != nil {
		return core.BadRequest("Cannot create the %s ServiceAccount with context %q: %v", ManagerName, kubeContext, err)
	}
	server := cfg.Host
	if serverOverride != "" {
		server = serverOverride
	}
	return r.Register(ctx, Spec{Name: name, Env: env, Source: "token", Server: server, CAData: ca, Token: token, Insecure: cfg.Insecure && len(ca) == 0})
}

func installManager(ctx context.Context, cs kubernetes.Interface) (token, ca string, err error) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ManagerNamespace}}
	if _, err := cs.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", "", fmt.Errorf("namespace: %w", err)
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: ManagerName, Namespace: ManagerNamespace}}
	if _, err := cs.CoreV1().ServiceAccounts(ManagerNamespace).Create(ctx, sa, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", "", fmt.Errorf("service account: %w", err)
	}
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: ManagerName}, Rules: ManagerRules}
	if _, err := cs.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		_, err = cs.RbacV1().ClusterRoles().Update(ctx, role, metav1.UpdateOptions{})
		if err != nil {
			return "", "", fmt.Errorf("cluster role: %w", err)
		}
	} else if err != nil {
		return "", "", fmt.Errorf("cluster role: %w", err)
	}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: ManagerName},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: ManagerName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: ManagerName, Namespace: ManagerNamespace}},
	}
	if _, err := cs.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", "", fmt.Errorf("cluster role binding: %w", err)
	}
	if err := ensureRole(ctx, cs, "kube-system", ManagerName+"-etcd", EtcdRules); err != nil {
		return "", "", err
	}
	if err := ensureRole(ctx, cs, ManagerNamespace, ManagerName+"-rotation", RotationRules); err != nil {
		return "", "", err
	}
	bindSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ManagerName + "-binding", Namespace: ManagerNamespace}, Type: corev1.SecretTypeOpaque}
	if _, err := cs.CoreV1().Secrets(ManagerNamespace).Create(ctx, bindSecret, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", "", fmt.Errorf("binding secret: %w", err)
	}
	// Long-lived token, populated by the token controller.
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: managerTokenName, Namespace: ManagerNamespace,
			Annotations: map[string]string{corev1.ServiceAccountNameKey: ManagerName}},
		Type: corev1.SecretTypeServiceAccountToken,
	}
	if _, err := cs.CoreV1().Secrets(ManagerNamespace).Create(ctx, sec, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", "", fmt.Errorf("token secret: %w", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		s, err := cs.CoreV1().Secrets(ManagerNamespace).Get(ctx, managerTokenName, metav1.GetOptions{})
		if err == nil && len(s.Data[corev1.ServiceAccountTokenKey]) > 0 {
			return string(s.Data[corev1.ServiceAccountTokenKey]), string(s.Data[corev1.ServiceAccountRootCAKey]), nil
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return "", "", fmt.Errorf("the token of secret %s/%s was not populated", ManagerNamespace, managerTokenName)
}

// ensureRole creates or updates a Role and binds it to the manager ServiceAccount.
func ensureRole(ctx context.Context, cs kubernetes.Interface, ns, name string, rules []rbacv1.PolicyRule) error {
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Rules: rules}
	if _, err := cs.RbacV1().Roles(ns).Create(ctx, role, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		if _, err := cs.RbacV1().Roles(ns).Update(ctx, role, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("role %s/%s: %w", ns, name, err)
		}
	} else if err != nil {
		return fmt.Errorf("role %s/%s: %w", ns, name, err)
	}
	rb := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: ManagerName, Namespace: ManagerNamespace}},
	}
	if _, err := cs.RbacV1().RoleBindings(ns).Create(ctx, rb, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("role binding %s/%s: %w", ns, name, err)
	}
	return nil
}
