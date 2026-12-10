/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package consumerportal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// Mode is the consumer portal sign-in mode.
type Mode string

const (
	// ModeOIDC signs portal users in with the default AITenant's external
	// OIDC provider (spec.oidc).
	ModeOIDC Mode = "OIDC"
	// ModeOpenShift signs portal users in with the cluster's OpenShift OAuth
	// server. Used when the default AITenant has no spec.oidc.
	ModeOpenShift Mode = "OpenShift"

	// OAuthCredentialsSecretName holds the OpenShift-mode proxy credentials
	// (OAUTH2_PROXY_CLIENT_ID, _CLIENT_SECRET, _COOKIE_SECRET). It is separate
	// from CredentialsSecretName so a mode switch never rewrites the OIDC
	// credentials, which an administrator may have provided by hand.
	OAuthCredentialsSecretName = AuthProxyName + "-oauth-creds"

	// oauthClientNamePrefix prefixes the per-tenant OpenShift OAuthClient.
	oauthClientNamePrefix = "maas-consumer-portal-"

	// clusterAuthenticationName is the cluster singleton
	// authentications.config.openshift.io.
	clusterAuthenticationName = "cluster"

	// ReasonClusterAuthUnsupported is the ConsumerPortalProxyReady reason when
	// the default AITenant has no spec.oidc and the cluster has no OpenShift
	// OAuth server to fall back to.
	ReasonClusterAuthUnsupported = "ClusterAuthUnsupported"

	// DefaultTokenReviewAudience is the TokenReview audience used when the
	// cluster's service account issuer is not set.
	DefaultTokenReviewAudience = "https://kubernetes.default.svc" // #nosec G101 -- public audience URL, not a credential
	// ReasonOAuthClientConflict is the ConsumerPortalProxyReady reason when an
	// OAuthClient with the portal's name exists but belongs to someone else.
	ReasonOAuthClientConflict = "OAuthClientConflict"
	// ReasonOIDCClientNotReady is the ConsumerPortalProxyReady reason when the
	// tenant switched to OIDC but its client configuration is not complete
	// yet, so the previous OpenShift sign-in was turned off.
	ReasonOIDCClientNotReady = "OIDCClientNotReady"

	oidcClientNotReadyMessage = "spec.oidc is set but its client configuration is not complete yet; " +
		"OpenShift sign-in was turned off and the portal is served again once the OIDC client is ready"
)

// errOAuthClientConflict reports an OAuthClient with the portal's name that
// this controller does not own; it is never overwritten.
var errOAuthClientConflict = errors.New("OAuthClient exists and is not managed by this consumer portal")

var (
	gvkOAuthClient           = schema.GroupVersionKind{Group: "oauth.openshift.io", Version: "v1", Kind: "OAuthClient"}
	gvkClusterAuthentication = schema.GroupVersionKind{Group: "config.openshift.io", Version: "v1", Kind: "Authentication"}
)

// OAuthClientName returns the OpenShift OAuthClient name for an AITenant.
// It carries the tenant name so portals for more than the default tenant can
// each get their own client without a rename.
func OAuthClientName(aitenant *unstructured.Unstructured) string {
	return oauthClientNamePrefix + aitenant.GetName()
}

// DefaultOAuthClientName is the OAuthClient of the default AITenant, the only
// tenant that serves the portal today. The shipped RBAC scopes the controller's
// OAuthClient get/patch/update/delete to this name.
const DefaultOAuthClientName = oauthClientNamePrefix + tenant.DefaultAITenantName

// clusterAuth describes whether the cluster can sign portal users in with
// OpenShift OAuth.
type clusterAuth struct {
	// openShiftOAuth is true when the cluster runs the integrated OpenShift
	// OAuth server (spec.type "" or IntegratedOAuth).
	openShiftOAuth bool
	// authType is the reported spec.type, for messages.
	authType string
	// serviceAccountIssuer is the cluster's spec.serviceAccountIssuer: the
	// audience the API server mints service account and OpenShift OAuth
	// tokens for. It is the TokenReview audience of the OpenShift-mode
	// session AuthPolicy.
	serviceAccountIssuer string
}

// tokenReviewAudience returns the TokenReview audience for the session
// AuthPolicy, falling back to the default when the issuer is not set.
func (a clusterAuth) tokenReviewAudience() string {
	if a.serviceAccountIssuer != "" {
		return a.serviceAccountIssuer
	}
	return DefaultTokenReviewAudience
}

// clusterAuthentication reads authentications.config.openshift.io/cluster.
// A cluster without the CRD or the singleton (plain Kubernetes) has no
// OpenShift OAuth server.
func (r *Reconciler) clusterAuthentication(ctx context.Context) (clusterAuth, error) {
	auth := &unstructured.Unstructured{}
	auth.SetGroupVersionKind(gvkClusterAuthentication)
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: clusterAuthenticationName}, auth); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return clusterAuth{authType: "unavailable"}, nil
		}
		return clusterAuth{}, fmt.Errorf("get Authentication %s: %w", clusterAuthenticationName, err)
	}
	authType, _, _ := unstructured.NestedString(auth.Object, "spec", "type")
	issuer, _, _ := unstructured.NestedString(auth.Object, "spec", "serviceAccountIssuer")
	return clusterAuth{
		openShiftOAuth:       authType == "" || authType == "IntegratedOAuth",
		authType:             authType,
		serviceAccountIssuer: issuer,
	}, nil
}

// portalMode picks the sign-in mode: OIDC when the AITenant configures an
// issuer, OpenShift when it does not and the cluster runs OpenShift OAuth.
// ok is false when neither is possible.
func portalMode(aitenant *unstructured.Unstructured, auth clusterAuth) (mode Mode, ok bool) {
	if OIDCIssuerURL(aitenant) != "" {
		return ModeOIDC, true
	}
	if auth.openShiftOAuth {
		return ModeOpenShift, true
	}
	return "", false
}

// clusterAuthUnsupportedMessage explains why no portal is served.
func clusterAuthUnsupportedMessage(auth clusterAuth) string {
	return fmt.Sprintf("the default AITenant has no spec.oidc and the cluster authentication type is %q, "+
		"so OpenShift sign-in is not available; set spec.oidc on the AITenant to serve the consumer portal",
		auth.authType)
}

// reconcileOAuthCredentials ensures the OpenShift-mode credentials Secret and
// the OAuthClient the proxy signs in with. The client and cookie secrets are
// generated once and kept across reconciles (replacing the cookie secret
// signs every user out); deleting the Secret rotates both.
func (r *Reconciler) reconcileOAuthCredentials(ctx context.Context, aitenant *unstructured.Unstructured,
	infraNamespace, instance, hostname string) (string, error) {
	existing := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: infraNamespace, Name: OAuthCredentialsSecretName}, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get Secret %s/%s: %w", infraNamespace, OAuthCredentialsSecretName, err)
		}
		existing = nil
	}
	var clientSecret, cookieSecret []byte
	if existing != nil {
		clientSecret = existing.Data[keyClientSecret]
		cookieSecret = existing.Data[keyCookieSecret]
	}
	var err error
	if len(clientSecret) == 0 {
		if clientSecret, err = randomSecret(); err != nil {
			return "", fmt.Errorf("generate OAuth client secret: %w", err)
		}
	}
	if len(cookieSecret) == 0 {
		if cookieSecret, err = randomSecret(); err != nil {
			return "", fmt.Errorf("generate cookie secret: %w", err)
		}
	}
	clientName := OAuthClientName(aitenant)
	// The OAuthClient goes first: if the name belongs to someone else, nothing
	// is written, not even the Secret.
	if err := r.ensureOAuthClient(ctx, oauthClient(clientName, string(clientSecret), hostname, instance)); err != nil {
		return "", err
	}
	data := map[string][]byte{
		keyClientID:     []byte(clientName),
		keyClientSecret: clientSecret,
		keyCookieSecret: cookieSecret,
	}
	secret := credentialsSecret(infraNamespace, data)
	secret.SetName(OAuthCredentialsSecretName)
	if err := render.Apply(ctx, r.Client, []unstructured.Unstructured{secret}); err != nil {
		return "", fmt.Errorf("apply OpenShift sign-in credentials: %w", err)
	}
	return credentialsHash(data), nil
}

// ensureOAuthClient creates the portal's OAuthClient when it is absent and
// updates it only when this controller owns it (managed-by and portal-instance
// labels match). Another owner's client with the same name is never touched:
// overwriting its secret and redirect URIs would break that application's
// sign-in. The update is fenced on the resourceVersion that was read, so a
// client replaced in between fails with a conflict instead of being taken over.
func (r *Reconciler) ensureOAuthClient(ctx context.Context, desired unstructured.Unstructured) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gvkOAuthClient)
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: desired.GetName()}, existing)
	switch {
	case apierrors.IsNotFound(err):
		// Create, not apply: a client created concurrently fails with
		// AlreadyExists and is re-checked on the next reconcile.
		if err := r.Client.Create(ctx, &desired); err != nil {
			return fmt.Errorf("create OAuthClient %s: %w", desired.GetName(), err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get OAuthClient %s: %w", desired.GetName(), err)
	}
	labels := existing.GetLabels()
	if labels[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController ||
		labels[LabelPortalInstance] != desired.GetLabels()[LabelPortalInstance] {
		return fmt.Errorf("%w: %s", errOAuthClientConflict, desired.GetName())
	}
	desired.SetResourceVersion(existing.GetResourceVersion())
	//nolint:staticcheck // unstructured objects have no typed apply configuration; same as render.Apply.
	if err := r.Client.Patch(ctx, &desired, client.Apply, client.FieldOwner(render.FieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("update OAuthClient %s: %w", desired.GetName(), err)
	}
	return nil
}

// oauthClientConflictMessage explains why the portal is not served.
func oauthClientConflictMessage(name string) string {
	return fmt.Sprintf("OAuthClient %s already exists and is not managed by this consumer portal; "+
		"delete or rename it to serve the portal with OpenShift sign-in", name)
}

// oauthClient renders the cluster-scoped OpenShift OAuthClient. grantMethod
// auto skips the consent page, as the RHOAI dashboard's client does.
func oauthClient(name, secret, hostname, instance string) unstructured.Unstructured {
	u := unstructured.Unstructured{Object: map[string]any{
		"apiVersion":   gvkOAuthClient.GroupVersion().String(),
		"kind":         gvkOAuthClient.Kind,
		"grantMethod":  "auto",
		"redirectURIs": []any{"https://" + hostname + "/oauth2/callback"},
		"secret":       secret,
	}}
	u.SetName(name)
	u.SetLabels(map[string]string{
		tenant.LabelManagedBy:       tenant.ManagedByAIGatewayController,
		"app.kubernetes.io/name":    AuthProxyName,
		"app.kubernetes.io/part-of": "maas-consumer-portal",
		LabelPortalInstance:         instance,
	})
	return u
}

func randomSecret() ([]byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	return []byte(base64.URLEncoding.EncodeToString(raw)), nil
}

// cleanupOpenShiftMode removes this instance's OAuthClient and the
// controller-built OpenShift credentials Secret. It runs on teardown and when
// the portal switches to OIDC. Only the deterministic client name for the
// MaasTenantConfig's tenant is considered (no cluster-wide list), it must carry
// this controller's managed-by and portal-instance labels, and the delete is
// fenced on the UID that was read, so a client replaced in between is never
// deleted.
func (r *Reconciler) cleanupOpenShiftMode(ctx context.Context, mtc *unstructured.Unstructured, infraNamespace string) error {
	if err := r.deleteOwnedOAuthClient(ctx, oauthClientNameFor(mtc), mtc.GetNamespace()); err != nil {
		return err
	}
	if infraNamespace == "" {
		return nil
	}
	return r.deleteManagedSecret(ctx, infraNamespace, OAuthCredentialsSecretName)
}

// oauthClientNameFor returns the OAuthClient name for a MaasTenantConfig's
// tenant. Without the tenant-name label it falls back to the default tenant's
// client, the only one served today, so cleanup never silently skips it; the
// ownership labels still guard the delete.
func oauthClientNameFor(mtc *unstructured.Unstructured) string {
	if tenantName := mtc.GetLabels()[tenant.LabelTenantName]; tenantName != "" {
		return oauthClientNamePrefix + tenantName
	}
	return DefaultOAuthClientName
}

// openShiftSignInDeployed reports whether this instance still has OpenShift
// sign-in in place: its OAuthClient or its generated credentials Secret.
func (r *Reconciler) openShiftSignInDeployed(ctx context.Context, mtc *unstructured.Unstructured, infraNamespace string) (bool, error) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gvkOAuthClient)
	err := r.APIReader.Get(ctx, client.ObjectKey{Name: oauthClientNameFor(mtc)}, existing)
	switch {
	case err == nil:
		labels := existing.GetLabels()
		if labels[tenant.LabelManagedBy] == tenant.ManagedByAIGatewayController && labels[LabelPortalInstance] == mtc.GetNamespace() {
			return true, nil
		}
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return false, fmt.Errorf("get OAuthClient %s: %w", existing.GetName(), err)
	}
	if infraNamespace == "" {
		return false, nil
	}
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: infraNamespace, Name: OAuthCredentialsSecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get Secret %s/%s: %w", infraNamespace, OAuthCredentialsSecretName, err)
	}
	return secret.GetLabels()[tenant.LabelManagedBy] == tenant.ManagedByAIGatewayController, nil
}

// waitForOIDCClient waits for an incomplete OIDC client configuration. If the
// tenant just switched from OpenShift sign-in, that sign-in is torn down first
// with a reason: once spec.oidc selects OIDC, OpenShift tokens must stop
// opening the portal even while the OIDC client is not ready (fail closed).
func (r *Reconciler) waitForOIDCClient(ctx context.Context, log logr.Logger, mtc, aitenant *unstructured.Unstructured,
	infraNamespace string) (ctrl.Result, error) {
	deployed, err := r.openShiftSignInDeployed(ctx, mtc, infraNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if deployed {
		log.Info("OIDC is selected but not ready; turning off the previous OpenShift sign-in", "detail", oidcClientNotReadyMessage)
		if err := r.disableWithReason(ctx, mtc, infraNamespace, aitenant, ReasonOIDCClientNotReady, oidcClientNotReadyMessage); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
}

// deleteOwnedOAuthClient deletes the named OAuthClient when this controller
// owns it for the instance; a missing client, a missing OAuthClient API, or
// another owner's client is left alone.
func (r *Reconciler) deleteOwnedOAuthClient(ctx context.Context, name, instance string) error {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(gvkOAuthClient)
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, existing); err != nil {
		// No OAuthClient API (not OpenShift) or no client: nothing to remove.
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get OAuthClient %s: %w", name, err)
	}
	labels := existing.GetLabels()
	if labels[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController || labels[LabelPortalInstance] != instance {
		return nil
	}
	uid := existing.GetUID()
	if err := r.Client.Delete(ctx, existing, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete OAuthClient %s: %w", name, err)
	}
	return nil
}

// deleteManagedSecret deletes a Secret only when this controller built it; an
// administrator's hand-made Secret is left alone.
func (r *Reconciler) deleteManagedSecret(ctx context.Context, namespace, name string) error {
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get Secret %s/%s: %w", namespace, name, err)
	}
	if secret.GetLabels()[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController {
		return nil
	}
	// Fenced on the UID that was read: a Secret replaced in between (for
	// example an administrator's own) is not deleted.
	uid := secret.GetUID()
	if err := r.Client.Delete(ctx, secret, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Secret %s/%s: %w", namespace, name, err)
	}
	return nil
}
