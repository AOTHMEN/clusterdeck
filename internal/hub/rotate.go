package hub

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"capi-dashboard/internal/core"
)

// Token rotation.
//
// The hub replaces the long-lived token it was registered with by short-lived tokens (TokenRequest API) and
// renews them before they expire. Tokens are bound to the Secret <sa>-binding of the management cluster when it
// exists: deleting that Secret revokes every token the hub holds at once. After a rotation, the long-lived
// "kubernetes.io/service-account-token" Secrets of the ServiceAccount are deleted, so the old token stops working.
const (
	TokenTTL       = 7 * 24 * time.Hour
	rotateWhenLeft = TokenTTL / 2 // renew at half-life
)

var rotateMu sync.Mutex // one rotation at a time

// RotateResult is returned to the UI.
type RotateResult struct {
	Message       string `json:"message"`
	Expiry        string `json:"expiry"`
	Bound         bool   `json:"bound"`
	LegacyRevoked int    `json:"legacyRevoked"`
}

// Rotate gets a new short-lived token for the hub's ServiceAccount on a management cluster, switches to it and
// revokes the long-lived token Secrets.
func (r *Registry) Rotate(ctx context.Context, name string) (*RotateResult, error) {
	rotateMu.Lock()
	defer rotateMu.Unlock()
	sp, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	spec := sp.Spec
	if spec.Source != "token" {
		return nil, core.BadRequest("Only management clusters registered with a ServiceAccount token can be rotated (this one uses %q)", spec.Source)
	}
	res, newSpec, err := r.rotate(ctx, spec)
	if err != nil {
		// Keep the current token, remember the error (shown in the UI).
		spec.RotationError = err.Error()
		_ = r.store.Put(spec)
		sp.mu.Lock()
		sp.rotationError = spec.RotationError
		sp.mu.Unlock()
		r.notify()
		return nil, core.BadRequest("Token rotation of %s failed: %v", name, err)
	}
	if err := r.store.Put(newSpec); err != nil {
		return nil, fmt.Errorf("new token obtained but not saved (the current one is still used): %w", err)
	}
	r.replace(newSpec)
	log.Printf("hub: token of %s rotated (expires %s, bound=%v, legacy tokens revoked=%d)", name, res.Expiry, res.Bound, res.LegacyRevoked)
	return res, nil
}

func (r *Registry) rotate(ctx context.Context, spec Spec) (*RotateResult, Spec, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg, err := r.restConfig(spec)
	if err != nil {
		return nil, spec, err
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Timeout = 15 * time.Second
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, spec, err
	}
	ns, sa, err := whoAmI(ctx, cs)
	if err != nil {
		return nil, spec, err
	}

	// Bind the new token to <sa>-binding if it exists (revocation by deleting that Secret).
	req := &authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: ptr(int64(TokenTTL.Seconds()))}}
	bound := false
	if b, err := cs.CoreV1().Secrets(ns).Get(ctx, sa+"-binding", metav1.GetOptions{}); err == nil {
		req.Spec.BoundObjectRef = &authnv1.BoundObjectReference{Kind: "Secret", APIVersion: "v1", Name: b.Name, UID: b.UID}
		bound = true
	}
	tr, err := cs.CoreV1().ServiceAccounts(ns).CreateToken(ctx, sa, req, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) {
			return nil, spec, fmt.Errorf("the ServiceAccount cannot create its tokens: apply the latest deploy/spoke-rbac.yaml on this management cluster (%v)", err)
		}
		return nil, spec, err
	}

	// Check the new token before switching to it.
	newSpec := spec
	newSpec.Token = tr.Status.Token
	ncfg, _ := r.restConfig(newSpec)
	ncfg = rest.CopyConfig(ncfg)
	ncfg.Timeout = 15 * time.Second
	ncs, err := kubernetes.NewForConfig(ncfg)
	if err != nil {
		return nil, spec, err
	}
	if _, _, err := whoAmI(ctx, ncs); err != nil {
		return nil, spec, fmt.Errorf("the new token does not work: %w", err)
	}
	newSpec.TokenExpiry = tr.Status.ExpirationTimestamp.UTC().Format(time.RFC3339)
	newSpec.TokenRotated = time.Now().UTC().Format(time.RFC3339)
	newSpec.RotationError = ""

	// Revoke the long-lived tokens of this ServiceAccount (the one we were registered with included).
	revoked := 0
	if list, err := ncs.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{FieldSelector: "type=" + string(corev1.SecretTypeServiceAccountToken)}); err == nil {
		for _, sec := range list.Items {
			if sec.Annotations[corev1.ServiceAccountNameKey] != sa {
				continue
			}
			if err := ncs.CoreV1().Secrets(ns).Delete(ctx, sec.Name, metav1.DeleteOptions{}); err == nil {
				revoked++
			} else {
				log.Printf("hub: %s: cannot delete long-lived token %s/%s: %v", spec.Name, ns, sec.Name, err)
			}
		}
	} else {
		log.Printf("hub: %s: cannot list long-lived tokens to revoke them: %v", spec.Name, err)
	}

	msg := fmt.Sprintf("New token for %s, valid until %s", spec.Name, tr.Status.ExpirationTimestamp.Local().Format("2006-01-02 15:04"))
	if revoked > 0 {
		msg += fmt.Sprintf("; %d long-lived token(s) revoked", revoked)
	}
	return &RotateResult{Message: msg, Expiry: newSpec.TokenExpiry, Bound: bound, LegacyRevoked: revoked}, newSpec, nil
}

// whoAmI returns the namespace and name of the ServiceAccount behind a token.
func whoAmI(ctx context.Context, cs kubernetes.Interface) (string, string, error) {
	rv, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authnv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return "", "", err
	}
	user := rv.Status.UserInfo.Username
	parts := strings.Split(user, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" {
		return "", "", fmt.Errorf("%q is not a ServiceAccount: only ServiceAccount tokens can be rotated", user)
	}
	return parts[2], parts[3], nil
}

// StartRotation renews tokens in the background: a long-lived token (never rotated) is replaced at once,
// a short-lived one at half-life. Checked every 10 minutes.
func (r *Registry) StartRotation(ctx context.Context) {
	go func() {
		t := time.NewTimer(30 * time.Second) // let the connections start first
		failed := map[string]time.Time{}
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			for _, sp := range r.all() {
				if sp.Spec.Source != "token" || !needsRotation(sp.Spec) {
					continue
				}
				// After a failure, retry hourly while the token still has more than a day left.
				if f, ok := failed[sp.Spec.Name]; ok && time.Since(f) < time.Hour && tokenLeft(sp.Spec) > 24*time.Hour {
					continue
				}
				if _, err := r.Rotate(ctx, sp.Spec.Name); err != nil {
					failed[sp.Spec.Name] = time.Now()
					log.Printf("hub: automatic token rotation: %v", err)
				} else {
					delete(failed, sp.Spec.Name)
				}
			}
			t.Reset(10 * time.Minute)
		}
	}()
}

// needsRotation: long-lived token (no expiry known) or short-lived token past its half-life.
func needsRotation(s Spec) bool { return tokenLeft(s) < rotateWhenLeft }

// tokenLeft is the remaining validity of the token (a long-lived token counts as already due).
func tokenLeft(s Spec) time.Duration {
	exp, err := time.Parse(time.RFC3339, s.TokenExpiry)
	if s.TokenExpiry == "" || err != nil {
		return 0
	}
	return time.Until(exp)
}

// TokenProblem returns a warning when the token is about to expire (rotation failing).
func (sp *Spoke) TokenProblem() string {
	if sp.Spec.TokenExpiry == "" {
		return ""
	}
	exp, err := time.Parse(time.RFC3339, sp.Spec.TokenExpiry)
	if err != nil {
		return ""
	}
	switch left := time.Until(exp); {
	case left <= 0:
		return "The hub's token for this management cluster has EXPIRED: rotation failed (" + sp.Credentials().RotationError + ")"
	case left < 48*time.Hour && sp.Credentials().RotationError != "":
		return fmt.Sprintf("The hub's token expires in %s and its rotation fails: %s", left.Round(time.Hour), sp.Credentials().RotationError)
	}
	return ""
}

func ptr[T any](v T) *T { return &v }
