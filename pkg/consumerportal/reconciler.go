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

// Package consumerportal reconciles the MaaS consumer portal auth proxy
// (kube-auth-proxy) described in ODH-ADR-MS-0008. Users sign in with the
// tenant's OIDC provider, or with OpenShift OAuth when the tenant has no
// spec.oidc and the cluster runs the OpenShift OAuth server. The proxy runs as a
// standalone Deployment in the tenant's infrastructure namespace, independent
// of the RHOAI Platform GatewayConfig. For the MVP only the default AITenant
// serves the consumer portal.
package consumerportal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"knative.dev/pkg/network"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

const (
	// AuthProxyName names every auth proxy resource. It differs from the
	// platform's openshift-ingress/kube-auth-proxy, which serves the RHOAI
	// dashboard gateway.
	AuthProxyName = "maas-consumer-portal-auth-proxy"
	// CredentialsSecretName holds OAUTH2_PROXY_CLIENT_ID,
	// OAUTH2_PROXY_CLIENT_SECRET, and OAUTH2_PROXY_COOKIE_SECRET in the
	// infrastructure namespace.
	CredentialsSecretName = AuthProxyName + "-creds"
	// CleanupFinalizer removes the auth proxy, which lives in another
	// namespace than the MaasTenantConfig and so cannot use owner references.
	CleanupFinalizer = "ai-gateway-controller.opendatahub.io/consumer-portal-cleanup"
	// DefaultAuthorinoNamespace is where Kuadrant runs Authorino.
	DefaultAuthorinoNamespace = "kuadrant-system"
	// GatewayRouteName is the conventional name of the OpenShift Route that
	// fronts the Gateway in the ClusterIP + Route gateway pattern (the
	// ocproute mode of scripts/setup-gateway.sh in the models-as-a-service
	// repo). Routes are matched by backend identity rather than name; this
	// name only breaks ties deterministically when several Routes front the
	// same Gateway.
	GatewayRouteName = "maas-gateway-route"

	gatewayNameLabel = "gateway.networking.k8s.io/gateway-name"
	routeKindService = "Service"
	routeAdmitted    = "Admitted"
	conditionTrue    = "True"
	conditionFalse   = "False"
)

var (
	gvkGateway            = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway"}
	gvkOpenShiftRoute     = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "Route"}
	gvkOpenShiftRouteList = schema.GroupVersionKind{Group: "route.openshift.io", Version: "v1", Kind: "RouteList"}
	gvkHTTPRoute          = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	gvkReferenceGrant     = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1beta1", Kind: "ReferenceGrant"}
	gvkAuthPolicy         = schema.GroupVersionKind{Group: "kuadrant.io", Version: "v1", Kind: "AuthPolicy"}
	gvkDestinationRule    = schema.GroupVersionKind{Group: "networking.istio.io", Version: "v1", Kind: "DestinationRule"}
	gvkEnvoyFilter        = schema.GroupVersionKind{Group: "networking.istio.io", Version: "v1alpha3", Kind: "EnvoyFilter"}
	gvkDSCI               = schema.GroupVersionKind{Group: "dscinitialization.opendatahub.io", Version: "v2", Kind: "DSCInitialization"}
	gvkDeployment         = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	authProxyObjects      = []schema.GroupVersionKind{
		gvkDeployment,
		{Version: "v1", Kind: "Service"},
		{Version: "v1", Kind: "ServiceAccount"},
		{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"},
	}
	consumerPortalObjects = []schema.GroupVersionKind{
		gvkHTTPRoute,
		gvkReferenceGrant,
		gvkAuthPolicy,
		gvkDestinationRule,
		gvkEnvoyFilter,
	}
)

// Reconciler deploys the consumer portal auth proxy for the default AITenant.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Log       logr.Logger
	// ManifestPath is the kustomize entrypoint for the OIDC-mode auth proxy
	// resources, e.g. /config/manifests/consumer-portal/base.
	ManifestPath string
	// OpenShiftManifestPath is the kustomize entrypoint for the OpenShift
	// sign-in mode, e.g. /config/manifests/consumer-portal/openshift. Empty
	// means the "openshift" directory next to ManifestPath.
	OpenShiftManifestPath string
	// Image is the kube-auth-proxy container image.
	Image string
	// AuthorinoNamespace is allowed through the auth proxy NetworkPolicy.
	AuthorinoNamespace string
	// DashboardNamespace overrides the dashboard namespace resolution; empty
	// means read DSCInitialization spec.applicationsNamespace, falling back to
	// DefaultDashboardNamespace.
	DashboardNamespace string
	// ResyncInterval is the RequeueAfter used once the proxy is applied.
	ResyncInterval time.Duration
}

// CacheByObject scopes the manager's informer caches for the auth proxy
// watches to the proxy's own objects. Without it the Deployment watch caches
// every Deployment in the cluster (full objects) and the pod watch caches the
// metadata of every pod, while the predicates only filter events, not the
// cache. Cache entries are keyed by GVK, so the same selector covers the
// typed, unstructured and metadata-only informers for each kind. Nothing in
// this controller reads Deployments or Pods through the cached client (every
// read goes through the APIReader), so the scoping hides nothing a reader
// needs. Managed fields are stripped as well: no watch handler reads them.
func CacheByObject() map[client.Object]cache.ByObject {
	selector := labels.SelectorFromSet(labels.Set{"app.kubernetes.io/name": AuthProxyName})
	return map[client.Object]cache.ByObject{
		&appsv1.Deployment{}: {Label: selector, Transform: cache.TransformStripManagedFields()},
		&corev1.Pod{}:        {Label: selector, Transform: cache.TransformStripManagedFields()},
	}
}

// SetupWithManager watches MaasTenantConfig (primary) and the default
// AITenant, which carries the OIDC settings and the Gateway reference.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	dsci := &unstructured.Unstructured{}
	dsci.SetGroupVersionKind(gvkDSCI)
	httpRoute := &unstructured.Unstructured{}
	httpRoute.SetGroupVersionKind(gvkHTTPRoute)
	deployment := &unstructured.Unstructured{}
	deployment.SetGroupVersionKind(gvkDeployment)
	// Built before the builder variable below shadows the builder package.
	clusterAuthenticationOnly := builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == clusterAuthenticationName
	}))
	builder := ctrl.NewControllerManagedBy(mgr).
		Named("consumer-portal").
		For(tenant.NewMaasTenantConfig()).
		Watches(tenant.NewAITenant(), handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForAITenant)).
		// Metadata-only, so Secret data is never cached.
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForSecret)).
		// Metadata-only, so ConfigMap data is never cached.
		WatchesMetadata(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForCABundle)).
		// The dashboard's maas-portal Service opening the route gate is an
		// event, not something to poll for.
		WatchesMetadata(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForPortalService)).
		// Portal route status (Accepted/ResolvedRefs) drives readiness.
		Watches(httpRoute, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForPortalRoute)).
		// Auth proxy health (crash loops, rollout failures, recovery) drives
		// the ConsumerPortalProxyReady condition on the AITenant. The name predicate
		// keeps every other Deployment in the cluster out of the mapper.
		Watches(deployment, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForProxyDeployment),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetName() == AuthProxyName
			}))).
		// A stalled rollout goes quiet at the Deployment level (its status
		// stops changing while the new pod keeps crash-looping), so the pods
		// are watched directly for restart and back-off transitions. Metadata
		// only keeps it cheap; the label predicate keeps it quiet.
		WatchesMetadata(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForProxyPod),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetLabels()["app.kubernetes.io/name"] == AuthProxyName
			})))
	// The DSCI watch only works when its CRD is installed: without it the
	// informer cannot sync and manager startup fails. Clusters without a DSCI
	// keep the default dashboard namespace (the reconciler's APIReader read
	// has the same fallback), and the not-ready requeue picks up a CRD that
	// appears later.
	if _, err := mgr.GetRESTMapper().RESTMapping(gvkDSCI.GroupKind(), gvkDSCI.Version); err == nil {
		builder = builder.Watches(dsci, handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForDSCI))
	} else {
		r.Log.Info("DSCInitialization is not installed; skipping its watch and keeping the default dashboard namespace")
	}
	// The cluster authentication type decides whether a tenant without OIDC
	// can fall back to OpenShift sign-in. Same CRD-presence guard as the DSCI:
	// plain Kubernetes has no such resource and no OpenShift sign-in.
	if _, err := mgr.GetRESTMapper().RESTMapping(gvkClusterAuthentication.GroupKind(), gvkClusterAuthentication.Version); err == nil {
		clusterAuthentication := &metav1.PartialObjectMetadata{}
		clusterAuthentication.SetGroupVersionKind(gvkClusterAuthentication)
		builder = builder.WatchesMetadata(clusterAuthentication,
			handler.EnqueueRequestsFromMapFunc(r.maasTenantConfigForClusterAuthentication), clusterAuthenticationOnly)
	} else {
		r.Log.Info("OpenShift Authentication config is not installed; OpenShift sign-in for the consumer portal is unavailable")
	}
	return builder.Complete(r)
}

func (r *Reconciler) maasTenantConfigForAITenant(_ context.Context, obj client.Object) []reconcile.Request {
	aitenant, ok := obj.(*unstructured.Unstructured)
	if !ok || aitenant.GetName() != tenant.DefaultAITenantName {
		return nil
	}
	namespace, ok := tenant.ConfigNamespace(aitenant)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: namespace,
		Name:      tenant.MaasTenantConfigInstanceName,
	}}}
}

// maasTenantConfigForSecret maps the proxy credentials Secret and the tenant
// client Secret named by the default AITenant to the default MaasTenantConfig.
func (r *Reconciler) maasTenantConfigForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(tenant.AITenantGVK.GroupVersion().WithKind(tenant.AITenantGVK.Kind + "List"))
	if err := r.Client.List(ctx, list); err != nil {
		r.Log.Error(err, "unable to list AITenants while mapping Secret event")
		return nil
	}
	for i := range list.Items {
		aitenant := &list.Items[i]
		if aitenant.GetName() != tenant.DefaultAITenantName {
			continue
		}
		namespace, ok := tenant.ConfigNamespace(aitenant)
		if !ok {
			return nil
		}
		name, _, refOK := ClientSecretRef(aitenant)
		if obj.GetName() == CredentialsSecretName || obj.GetName() == RedisSecretName ||
			obj.GetName() == OAuthCredentialsSecretName ||
			(refOK && obj.GetNamespace() == namespace && obj.GetName() == name) {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{
				Namespace: namespace,
				Name:      tenant.MaasTenantConfigInstanceName,
			}}}
		}
	}
	return nil
}

// maasTenantConfigForCABundle maps the platform CA bundle ConfigMap to the
// MaasTenantConfigs whose infrastructure namespace contains it.
func (r *Reconciler) maasTenantConfigForCABundle(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != TrustedCABundleConfigMap {
		return nil
	}
	return r.maasTenantConfigsForInfraNamespace(ctx, obj.GetNamespace())
}

// maasTenantConfigForPortalService maps the dashboard's maas-portal Service
// to every MaasTenantConfig: the dashboard namespace is derived from the DSCI
// rather than from any single tenant, so a Service event cannot be mapped to
// one tenant. The name filter keeps the watch quiet.
func (r *Reconciler) maasTenantConfigForPortalService(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != PortalServiceName {
		return nil
	}
	return r.allMaasTenantConfigs(ctx)
}

// maasTenantConfigForDSCI maps DSCInitialization changes to every
// MaasTenantConfig: the applicationsNamespace selects each portal's dashboard
// namespace, so any DSCI edit can move the Service gate or the ReferenceGrant.
func (r *Reconciler) maasTenantConfigForDSCI(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.allMaasTenantConfigs(ctx)
}

// maasTenantConfigForClusterAuthentication maps cluster authentication type
// changes to every MaasTenantConfig: whether a tenant without OIDC can fall
// back to OpenShift sign-in depends on it.
func (r *Reconciler) maasTenantConfigForClusterAuthentication(ctx context.Context, _ client.Object) []reconcile.Request {
	return r.allMaasTenantConfigs(ctx)
}

// maasTenantConfigForPortalRoute maps the portal HTTPRoutes' status changes
// (Accepted/ResolvedRefs) to the MaasTenantConfigs in whose infrastructure
// namespace the routes live.
func (r *Reconciler) maasTenantConfigForPortalRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != PortalRouteName && obj.GetName() != OAuthRouteName {
		return nil
	}
	return r.maasTenantConfigsForInfraNamespace(ctx, obj.GetNamespace())
}

// redisConfig reads the optional customer-provided Redis Secret. A missing
// Secret keeps cookie sessions; a present one enables server-side sessions
// and its hash rolls the proxy when the connection details change.
func (r *Reconciler) redisConfig(ctx context.Context, namespace string) (url, hash string, err error) {
	secret := &corev1.Secret{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: RedisSecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("get Secret %s/%s: %w", namespace, RedisSecretName, err)
	}
	url = string(secret.Data["connection-url"])
	if url == "" {
		// Present but incomplete: treat as not configured rather than
		// starting a proxy that points at nothing.
		return "", "", nil
	}
	// The hash only needs to change when the Secret changes. Derive it from
	// the Secret's metadata (UID + ResourceVersion), never from the
	// connection details: the hash is stamped on the pod template, which
	// any principal with Deployment read can inspect, and a hash of a
	// guessable URL plus a low-entropy password admits an offline
	// dictionary attack. Metadata changes on every Secret update, so the
	// proxy also restarts on unrelated Secret edits — acceptable.
	meta := string(secret.UID) + "/" + secret.ResourceVersion
	sum := sha256.Sum256([]byte(meta))
	return url, hex.EncodeToString(sum[:])[:16], nil
}

func (r *Reconciler) allMaasTenantConfigs(ctx context.Context) []reconcile.Request {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(tenant.MaasTenantConfigGVK.GroupVersion().WithKind(tenant.MaasTenantConfigGVK.Kind + "List"))
	if err := r.Client.List(ctx, list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].GetNamespace(),
			Name:      list.Items[i].GetName(),
		}})
	}
	return requests
}

// Reconcile applies the auth proxy when the default AITenant is ready, has a
// Gateway, enables the consumer portal, and has a sign-in mode (OIDC, or
// OpenShift OAuth as the fallback). Otherwise it removes any proxy it
// previously created.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("maastenantconfig", req.NamespacedName)

	mtc := tenant.NewMaasTenantConfig()
	if err := r.Client.Get(ctx, req.NamespacedName, mtc); err != nil {
		if apierrors.IsNotFound(err) {
			// The MaasTenantConfig is gone, possibly after a teardown whose
			// status cleanup failed: clear what it left on the AITenant, and
			// keep retrying (error backoff) until that succeeds.
			return ctrl.Result{}, r.clearOrphanedPortalStatus(ctx, req.Namespace)
		}
		return ctrl.Result{}, fmt.Errorf("get MaasTenantConfig %s: %w", req.NamespacedName, err)
	}
	infraNamespace := InfraNamespace(mtc)

	if !mtc.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, nil)
	}
	if !IsDefaultTenant(mtc) {
		return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, nil)
	}

	aitenant, state, err := r.classifyAITenant(ctx, mtc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if state != tenantReady {
		return r.handleTenantNotReady(ctx, log, mtc, infraNamespace, aitenant, state)
	}
	if !PortalEnabled(aitenant) {
		log.Info("consumer portal is disabled on the default AITenant; removing the auth proxy")
		return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, aitenant)
	}
	// OIDC when the tenant configures an issuer; otherwise OpenShift sign-in
	// when the cluster runs the OpenShift OAuth server.
	auth, err := r.clusterAuthentication(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	mode, ok := portalMode(aitenant, auth)
	if !ok {
		message := clusterAuthUnsupportedMessage(auth)
		log.Info("no consumer portal sign-in mode is available; removing the auth proxy", "detail", message)
		if err := r.disableWithReason(ctx, mtc, infraNamespace, aitenant, ReasonClusterAuthUnsupported, message); err != nil {
			return ctrl.Result{}, err
		}
		// The Authentication watch covers a cluster auth change, but only
		// when its CRD existed at startup; a slow resync covers the rest.
		return ctrl.Result{RequeueAfter: r.ResyncInterval}, nil
	}
	log = log.WithValues("signInMode", mode)
	issuerURL := OIDCIssuerURL(aitenant)
	// The direct-JWT path binds tokens to spec.oidc.clientId (azp); without
	// it the client-bound rule would compare against an empty string and
	// reject every token.
	if mode == ModeOIDC && OIDCClientID(aitenant) == "" {
		log.Info("default AITenant has no OIDC clientId; will retry")
		return r.waitForOIDCClient(ctx, log, mtc, aitenant, infraNamespace)
	}
	if infraNamespace == "" {
		log.Info("MaasTenantConfig status.infraNamespace is not populated yet; will retry")
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	}

	gatewayName, gatewayNamespace, ok := tenant.GatewayRef(aitenant)
	if !ok {
		log.Info("default AITenant status.gatewayRef is not populated yet; will retry")
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	}
	hostname, listener, err := r.gatewayHostname(ctx, gatewayNamespace, gatewayName)
	if err != nil {
		log.Info("cannot determine the Gateway hostname for the OIDC callback; will retry", "error", err)
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	}

	dashboardNamespace, err := r.dashboardNamespace(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.APIReader.Get(ctx, client.ObjectKey{
		Namespace: dashboardNamespace,
		Name:      PortalServiceName,
	}, &corev1.Service{}); err != nil {
		if apierrors.IsNotFound(err) {
			// The dashboard Service doubles as the portal's on-signal. Before
			// the first deploy it simply is not there yet; once this
			// reconciler owns a deployment, its removal means the dashboard
			// side switched the portal off, and everything this controller
			// deployed is torn down rather than left serving errors.
			if controllerutil.ContainsFinalizer(mtc, CleanupFinalizer) {
				log.Info("consumer portal Service is gone; removing the portal",
					"namespace", dashboardNamespace, "name", PortalServiceName)
				return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, aitenant)
			}
			// The finalizer is already gone but the Service is still missing:
			// a condition removal that failed before the finalizer was
			// released would never be retried through disable, so retry it
			// here — best-effort, never blocking the requeue.
			if err := r.removeProxyCondition(ctx, aitenant); err != nil {
				r.Log.Info("failed to remove the consumer portal condition",
					"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName(), "detail", err)
			}
			// Same retry for the advertised portal URL, so a removal that
			// failed during teardown does not leave a dead link behind.
			if err := r.removePortalStatus(ctx, aitenant); err != nil {
				r.Log.Info("failed to remove the consumer portal status",
					"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName(), "detail", err)
			}
			log.Info("consumer portal Service does not exist yet; will retry",
				"namespace", dashboardNamespace, "name", PortalServiceName)
			return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get Service %s/%s: %w", dashboardNamespace, PortalServiceName, err)
	}

	if err := r.ensureFinalizer(ctx, mtc); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure finalizer: %w", err)
	}

	// The proxy cannot start without its client and cookie secrets, so wait
	// for them instead of creating a pod that fails on a missing Secret.
	credentialsHash, manifestPath, stop, err := r.reconcileModeCredentials(ctx, log, mtc, aitenant, mode, infraNamespace, hostname)
	if stop != nil {
		return *stop, err
	}

	// Server-side sessions are optional: the customer points the portal at
	// their own Redis (typically the Kuadrant/Limitador one) by creating the
	// well-known Secret in the infrastructure namespace. Without it the proxy
	// keeps cookie sessions.
	redisURL, redisHash, err := r.redisConfig(ctx, infraNamespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The OIDC issuer may sit behind a private CA from the trusted CA
	// bundle. The OpenShift provider talks to the API server and trusts the
	// service account CA instead; a --provider-ca-file would replace it.
	var caKeys []string
	var caBundleHash string
	if mode == ModeOIDC {
		if caKeys, caBundleHash, err = r.providerCAKeys(ctx, infraNamespace); err != nil {
			return ctrl.Result{}, err
		}
	}

	rendered, err := render.Build(manifestPath)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("render: %w", err)
	}
	resources := Render(rendered, Params{
		Namespace:           infraNamespace,
		DashboardNamespace:  dashboardNamespace,
		Instance:            mtc.GetNamespace(),
		Image:               r.Image,
		OIDCIssuerURL:       issuerURL,
		OIDCClientID:        OIDCClientID(aitenant),
		RedisConnectionURL:  redisURL,
		RedisHash:           redisHash,
		Hostname:            hostname,
		GatewayName:         gatewayName,
		GatewayNamespace:    gatewayNamespace,
		GatewayListenerName: listener.Name,
		AuthorinoNamespace:  r.authorinoNamespace(),
		ProviderCAKeys:      caKeys,
		CABundleHash:        caBundleHash,
		CredentialsHash:     credentialsHash,
		TenantName:          aitenant.GetName(),
		RefreshInterval:     RefreshInterval(aitenant),
		CookieExpire:        CookieExpire(aitenant),
		TokenReviewAudience: auth.tokenReviewAudience(),
	})
	if err := render.Apply(ctx, r.Client, resources); err != nil {
		return ctrl.Result{}, fmt.Errorf("apply: %w", err)
	}

	// A dashboard-namespace change (e.g. a DSCI edit) leaves the previous
	// ReferenceGrant behind: it authorizes a route backend that no longer
	// matches. Prune this instance's grants outside the current namespace.
	if err := r.pruneStaleGrants(ctx, mtc.GetNamespace(), dashboardNamespace); err != nil {
		return ctrl.Result{}, err
	}
	return r.publishPortal(ctx, log, mtc, aitenant, infraNamespace, hostname, mode)
}

// publishPortal reports the portal's health on the AITenant and, once both
// routes are ready, where it is served and how users sign in. A switch from
// OpenShift sign-in to OIDC leaves the OAuthClient and its credentials behind;
// they are removed only after the active mode is published, so a failing
// cleanup can never keep the old mode advertised, and its error drives the
// retry. The OIDC credentials Secret is never pruned the other way round: an
// administrator may have provided it.
func (r *Reconciler) publishPortal(ctx context.Context, log logr.Logger, mtc, aitenant *unstructured.Unstructured,
	infraNamespace, hostname string, mode Mode) (ctrl.Result, error) {
	ready, routesErr := r.routesReady(ctx, infraNamespace)

	// Report the proxy's own health next to the issuer health the
	// maas-controller reports (OIDCReady): a broken proxy crashes or fails to
	// roll while the issuer itself is fine, and a healthy proxy behind routes
	// the Gateway has not accepted yet still serves no one (RoutesNotReady).
	// Reporting is not allowed to gate the portal itself: a failed
	// assessment or status patch (a pod list error, a Forbidden or
	// persistently conflicting AITenant patch) must not skip the route
	// readiness check or its not-ready retry schedule. The previous condition
	// stands until the next attempt publishes a fresh one. When the route
	// check itself failed there is no route verdict, so nothing is reported
	// and the previous condition stands.
	if routesErr != nil {
		return ctrl.Result{}, routesErr
	}
	reportErr := r.reconcileProxyCondition(ctx, aitenant, infraNamespace, mode, ready)
	if reportErr != nil {
		log.Info("cannot report the consumer portal auth proxy health; will retry", "detail", reportErr)
	}
	if ready {
		// The portal is served: advertise where and how users sign in.
		if err := r.setPortalStatus(ctx, aitenant, PortalURL(hostname), mode); err != nil && reportErr == nil {
			reportErr = err
		}
	}

	var cleanupErr error
	if mode == ModeOIDC {
		cleanupErr = r.cleanupOpenShiftMode(ctx, mtc, infraNamespace)
	}
	if !ready {
		// The not-ready requeue also retries the failed report.
		log.Info("consumer portal routes are not ready yet; will retry", "namespace", infraNamespace)
		if cleanupErr != nil {
			return ctrl.Result{}, cleanupErr
		}
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	}
	if err := errors.Join(reportErr, cleanupErr); err != nil {
		// Routes are fine; retry with error backoff, which retries a
		// transient conflict quickly instead of waiting for the resync
		// interval.
		return ctrl.Result{}, err
	}

	log.Info("consumer portal auth proxy applied", "namespace", infraNamespace, "hostname", hostname)
	return ctrl.Result{RequeueAfter: r.ResyncInterval}, nil
}

// reconcileModeCredentials ensures the sign-in credentials for the mode and
// returns their hash and the manifests to render. A non-nil stop ends the
// reconcile with that result and err: on an error, while credentials are
// still pending, or (OpenShift) when the OAuthClient name is taken by another
// owner, in which case the portal is torn down with a reason. stop is never
// nil when err is set.
func (r *Reconciler) reconcileModeCredentials(ctx context.Context, log logr.Logger, mtc, aitenant *unstructured.Unstructured,
	mode Mode, infraNamespace, hostname string) (hash, manifestPath string, stop *ctrl.Result, err error) {
	if mode != ModeOpenShift {
		hash, ready, err := r.reconcileCredentials(ctx, log, aitenant, infraNamespace)
		if err != nil {
			return "", "", &ctrl.Result{}, err
		}
		if !ready {
			res, err := r.waitForOIDCClient(ctx, log, mtc, aitenant, infraNamespace)
			return "", "", &res, err
		}
		return hash, r.ManifestPath, nil, nil
	}
	// The controller owns the whole OpenShift sign-in client: it generates the
	// secrets and registers the OAuthClient for the Gateway's callback URL.
	hash, err = r.reconcileOAuthCredentials(ctx, aitenant, infraNamespace, mtc.GetNamespace(), hostname)
	if errors.Is(err, errOAuthClientConflict) {
		message := oauthClientConflictMessage(OAuthClientName(aitenant))
		log.Info("the portal's OAuthClient name is taken by another owner; removing the auth proxy", "detail", message)
		if err := r.disableWithReason(ctx, mtc, infraNamespace, aitenant, ReasonOAuthClientConflict, message); err != nil {
			return "", "", &ctrl.Result{}, err
		}
		// OAuthClients are not watched: re-check on the resync interval
		// whether the conflicting client is gone.
		return "", "", &ctrl.Result{RequeueAfter: r.ResyncInterval}, nil
	}
	if err != nil {
		return "", "", &ctrl.Result{}, err
	}
	return hash, r.openShiftManifestPath(), nil, nil
}

// disable removes the auth proxy and releases the finalizer. It is a no-op
// when this reconciler never deployed the proxy for the MaasTenantConfig.
// aitenant is the already-resolved owning AITenant when the caller has it;
// the early paths (deletion, non-default tenant) resolve it lazily so a
// stale ConsumerPortalProxyReady report is still carried away.
func (r *Reconciler) disable(ctx context.Context, mtc *unstructured.Unstructured, infraNamespace string, aitenant *unstructured.Unstructured) error {
	// Drop the proxy health report first and best-effort: a persistent
	// status-patch failure must not block the finalizer, and running it
	// before the finalizer check means a removal that previously failed is
	// retried on every later disable-path reconcile (once the finalizer is
	// gone this function returns early, so a stale condition would otherwise
	// never be cleaned). An AITenant this config does not own (e.g. it moved
	// to another tenant namespace) has no condition of ours to remove, and
	// failing finalizer release on it would hang the MaasTenantConfig in
	// deletion forever.
	if aitenant == nil {
		resolved, err := r.resolveOwnedAITenant(ctx, mtc)
		if err != nil {
			r.Log.Info("skipping consumer portal condition removal: cannot resolve the owning AITenant",
				"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName(), "detail", err)
		} else {
			aitenant = resolved
		}
	}
	if err := r.removeProxyCondition(ctx, aitenant); err != nil {
		r.Log.Info("failed to remove the consumer portal condition",
			"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName(), "detail", err)
	}
	return r.teardown(ctx, mtc, infraNamespace, aitenant)
}

// disableWithReason tears the portal down like disable, but reports why on
// the ConsumerPortalProxyReady condition (False) instead of removing it: the
// admin sees what to change rather than a portal that silently never appears.
func (r *Reconciler) disableWithReason(ctx context.Context, mtc *unstructured.Unstructured, infraNamespace string,
	aitenant *unstructured.Unstructured, reason, message string) error {
	generation, _, _ := unstructured.NestedInt64(aitenant.Object, "metadata", "generation")
	if err := r.setProxyCondition(ctx, aitenant, conditionFalse, reason, message, generation); err != nil {
		r.Log.Info("failed to report the consumer portal condition",
			"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName(), "detail", err)
	}
	return r.teardown(ctx, mtc, infraNamespace, aitenant)
}

// teardown clears the advertised portal URL, removes everything this
// controller deployed for the instance, and releases the finalizer. It is a
// no-op beyond the status cleanup when the proxy was never deployed.
func (r *Reconciler) teardown(ctx context.Context, mtc *unstructured.Unstructured, infraNamespace string, aitenant *unstructured.Unstructured) error {
	// A failed status removal must not block the finalizer, but it must not
	// be forgotten either: it is returned after the cleanup so the reconcile
	// retries it, finalizer or not, and never leaves a dead link advertised.
	statusErr := r.removePortalStatus(ctx, aitenant)
	if statusErr != nil {
		r.Log.Error(statusErr, "failed to remove the consumer portal status; will retry",
			"maastenantconfig", mtc.GetNamespace()+"/"+mtc.GetName())
		statusErr = fmt.Errorf("remove consumer portal status: %w", statusErr)
	}
	if !controllerutil.ContainsFinalizer(mtc, CleanupFinalizer) {
		return statusErr
	}
	if infraNamespace != "" {
		if err := r.cleanup(ctx, mtc.GetNamespace(), infraNamespace); err != nil {
			return err
		}
	}
	// The cluster-scoped OAuthClient does not need the infrastructure
	// namespace, so it is removed even when status.infraNamespace is empty;
	// releasing the finalizer without it would leak the client.
	if err := r.cleanupOpenShiftMode(ctx, mtc, infraNamespace); err != nil {
		return err
	}
	// The optimistic lock keeps this merge patch, which replaces the whole
	// finalizers array, from dropping another controller's finalizer.
	patch := client.MergeFromWithOptions(mtc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.RemoveFinalizer(mtc, CleanupFinalizer)
	if err := r.Client.Patch(ctx, mtc, patch); err != nil {
		return fmt.Errorf("remove finalizer: %w", err)
	}
	return statusErr
}

// dashboardNamespace returns the namespace containing the consumer portal
// dashboard Service: the flag when set, otherwise the DSCInitialization
// singleton's spec.applicationsNamespace, otherwise DefaultDashboardNamespace.
// The flag exists as an escape hatch for layouts without a DSCI; the DSCI is
// the source of truth because it is what places the dashboard operand (and
// its Service) in a given applications namespace.
func (r *Reconciler) dashboardNamespace(ctx context.Context) (string, error) {
	if r.DashboardNamespace != "" {
		return r.DashboardNamespace, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvkDSCI.GroupVersion().WithKind(gvkDSCI.Kind + "List"))
	if err := r.APIReader.List(ctx, list); err != nil {
		// A cluster without the DSCI CRD or without a DSCI simply keeps the
		// default; the portal then waits for a Service there.
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return DefaultDashboardNamespace, nil
		}
		return "", fmt.Errorf("list DSCInitializations: %w", err)
	}
	for i := range list.Items {
		ns, found, err := unstructured.NestedString(list.Items[i].Object, "spec", "applicationsNamespace")
		if err == nil && found && ns != "" {
			return ns, nil
		}
	}
	return DefaultDashboardNamespace, nil
}

func (r *Reconciler) routesReady(ctx context.Context, namespace string) (bool, error) {
	for _, name := range []string{PortalRouteName, OAuthRouteName} {
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(gvkHTTPRoute)
		// APIReader bypasses the informer cache: the routes were applied
		// moments earlier in this reconcile, so a cached Get could still
		// return NotFound and wrongly report a reconcile error.
		if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, route); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("get HTTPRoute %s/%s: %w", namespace, name, err)
		}
		if !routeAccepted(route) || !routeReferencesResolved(route) {
			return false, nil
		}
	}
	return true, nil
}

func routeAccepted(route *unstructured.Unstructured) bool {
	return routeConditionTrue(route, "Accepted")
}

func routeReferencesResolved(route *unstructured.Unstructured) bool {
	return routeConditionTrue(route, "ResolvedRefs")
}

func routeConditionTrue(route *unstructured.Unstructured, conditionType string) bool {
	parents, _, _ := unstructured.NestedSlice(route.Object, "status", "parents")
	for _, parent := range parents {
		parentMap, ok := parent.(map[string]any)
		if !ok {
			continue
		}
		conditions, _, _ := unstructured.NestedSlice(parentMap, "conditions")
		for _, condition := range conditions {
			conditionMap, ok := condition.(map[string]any)
			if !ok {
				continue
			}
			gotType, _, _ := unstructured.NestedString(conditionMap, "type")
			gotStatus, _, _ := unstructured.NestedString(conditionMap, "status")
			// Gateway API status-staleness check: after a spec change the
			// previous True conditions remain until the Gateway controller
			// processes the new generation, so only conditions observed for
			// the current generation count.
			observedGeneration, _, _ := unstructured.NestedInt64(conditionMap, "observedGeneration")
			if observedGeneration != 0 && observedGeneration != route.GetGeneration() {
				continue
			}
			if gotType == conditionType && gotStatus == "True" {
				return true
			}
		}
	}
	return false
}

// pruneStaleGrants deletes this instance's ReferenceGrants outside the given
// dashboard namespace. A dashboard-namespace change otherwise leaves the old
// grant behind, still authorizing cross-namespace references to a backend the
// portal no longer uses.
func (r *Reconciler) pruneStaleGrants(ctx context.Context, instance, keepNamespace string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvkReferenceGrant.GroupVersion().WithKind(gvkReferenceGrant.Kind + "List"))
	// APIReader: same stale-cache concern as cleanup.
	if err := r.APIReader.List(ctx, list, client.MatchingLabels{
		tenant.LabelManagedBy: tenant.ManagedByAIGatewayController,
		LabelPortalInstance:   instance,
	}); err != nil {
		if meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("list ReferenceGrants: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].GetNamespace() == keepNamespace {
			continue
		}
		if err := r.Client.Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale ReferenceGrant %s/%s: %w",
				list.Items[i].GetNamespace(), list.Items[i].GetName(), err)
		}
	}
	return nil
}

// cleanup deletes the auth proxy resources this controller owns. Objects
// without the ai-gateway-controller managed-by label or belonging to another
// portal instance are left alone.
func (r *Reconciler) cleanup(ctx context.Context, instance, namespace string) error {
	for _, gvk := range consumerPortalObjects {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		// APIReader bypasses the informer cache: a lagging cache could omit
		// objects applied moments earlier, remove the finalizer, and leave an
		// active route or ReferenceGrant behind.
		if err := r.APIReader.List(ctx, list, client.MatchingLabels{
			tenant.LabelManagedBy:       tenant.ManagedByAIGatewayController,
			"app.kubernetes.io/part-of": "maas-consumer-portal",
			LabelPortalInstance:         instance,
		}); err != nil {
			// A kind with no CRD installed (Kuadrant AuthPolicy, Istio
			// DestinationRule) has no objects to delete; failing here would
			// block finalizer removal and hang the MaasTenantConfig.
			if meta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("list %s objects: %w", gvk.Kind, err)
		}
		for i := range list.Items {
			if err := r.Client.Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, list.Items[i].GetNamespace(), list.Items[i].GetName(), err)
			}
		}
	}
	for _, gvk := range authProxyObjects {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: AuthProxyName}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("get %s %s/%s: %w", gvk.Kind, namespace, AuthProxyName, err)
		}
		if obj.GetLabels()[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController {
			continue
		}
		if err := r.Client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s %s/%s: %w", gvk.Kind, namespace, AuthProxyName, err)
		}
	}
	// Credentials the controller built are removed; an administrator's
	// hand-made Secret is left alone.
	return r.deleteManagedSecret(ctx, namespace, CredentialsSecretName)
}

func (r *Reconciler) ensureFinalizer(ctx context.Context, mtc *unstructured.Unstructured) error {
	if controllerutil.ContainsFinalizer(mtc, CleanupFinalizer) {
		return nil
	}
	// The optimistic lock keeps this merge patch, which replaces the whole
	// finalizers array, from dropping another controller's finalizer.
	patch := client.MergeFromWithOptions(mtc.DeepCopy(), client.MergeFromWithOptimisticLock{})
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	return r.Client.Patch(ctx, mtc, patch)
}

// resolveOwnedAITenant returns the AITenant named by the MaasTenantConfig's
// owning-AITenant annotations, or nil when they are unset or the AITenant does
// not exist. Annotations are user-editable, so ownership is confirmed through
// the AITenant's status.tenantNamespace.
func (r *Reconciler) resolveOwnedAITenant(ctx context.Context, mtc *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	name, namespace, ok := tenant.OwningAITenantRef(mtc)
	if !ok {
		return nil, nil
	}
	aitenant := tenant.NewAITenant()
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, aitenant); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get owning AITenant %s/%s: %w", namespace, name, err)
	}
	if owned, ok := tenant.ConfigNamespace(aitenant); !ok || owned != mtc.GetNamespace() {
		return nil, fmt.Errorf("AITenant %s/%s status.tenantNamespace %q does not own MaasTenantConfig in %q",
			namespace, name, owned, mtc.GetNamespace())
	}
	return aitenant, nil
}

// gatewayHostname returns the external hostname the OIDC callback is served
// on. Sources are tried in order:
//
//  1. the Gateway's first HTTPS listener with a concrete hostname (the
//     LoadBalancer gateway pattern with an explicit listener hostname);
//  2. an external Hostname-type Gateway status address (a LoadBalancer
//     gateway whose operator left the listener hostname unset). Internal
//     cluster DNS names are skipped: they are unreachable from user browsers
//     and never match the broker-registered OIDC redirect URI, so using one
//     would deploy a portal whose login can never complete;
//  3. the OpenShift Route that fronts the Gateway (the ClusterIP + Route
//     pattern, where the listener intentionally carries no hostname and the
//     concrete hostname is published on the Route instead).
//
// An HTTPS listener is required regardless of source: the portal HTTPRoutes
// attach to the selected HTTPS listener and the OIDC callback is served over
// TLS, so a Gateway without one can never serve the portal and the
// reconciliation fails closed instead of deploying one that cannot work.
func (r *Reconciler) gatewayHostname(ctx context.Context, namespace, name string) (string, Listener, error) {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gvkGateway)
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, gw); err != nil {
		return "", Listener{}, fmt.Errorf("get Gateway %s/%s: %w", namespace, name, err)
	}
	listener, hasListener := SelectListener(gw)
	if !hasListener {
		return "", Listener{}, fmt.Errorf(
			"gateway %s/%s has no HTTPS listener; the portal routes and OIDC callback require one",
			namespace, name)
	}
	listenerHostname := listener.Hostname
	hostname := ListenerHostname(gw)
	if hostname == "" {
		hostname = gatewayStatusHostname(gw, listenerHostname)
	}
	if hostname == "" {
		routeHost, err := r.gatewayRouteHostname(ctx, namespace, name, listener.Port, listenerHostname)
		if err != nil {
			return "", Listener{}, fmt.Errorf(
				"gateway %s/%s has no HTTPS listener with a concrete hostname: %w", namespace, name, err)
		}
		hostname = routeHost
	}
	if hostname == "" {
		return "", Listener{}, fmt.Errorf(
			"gateway %s/%s has no HTTPS listener with a concrete hostname, no external status address, and no Route in %s fronts it with a usable host",
			namespace, name, namespace)
	}
	return hostname, listener, nil
}

func hostnameMatchesListener(listenerHostname, hostname string) bool {
	listenerHostname = normalizeHostname(listenerHostname)
	hostname = normalizeHostname(hostname)
	if listenerHostname == "" {
		return true
	}
	if suffix, wildcard := strings.CutPrefix(listenerHostname, "*."); wildcard {
		return strings.HasSuffix(hostname, "."+suffix) && len(hostname) > len(suffix)+1
	}
	return hostname == listenerHostname
}

// gatewayStatusHostname returns the first external Hostname-type Gateway
// status address, or "" when there is none. IP-type addresses are skipped:
// OIDC redirect URIs are broker-registered hostnames in practice, and the
// presented certificate would not match an IP.
func gatewayStatusHostname(gateway *unstructured.Unstructured, listenerHostname string) string {
	clusterDomain := normalizeHostname(network.GetClusterDomainName())
	addresses, _, _ := unstructured.NestedSlice(gateway.Object, "status", "addresses")
	for _, entry := range addresses {
		address, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		addressType, _, _ := unstructured.NestedString(address, "type")
		rawValue, _, _ := unstructured.NestedString(address, "value")
		value := normalizeHostname(rawValue)
		if addressType != "Hostname" || value == "" || strings.HasPrefix(value, "*") {
			continue
		}
		if !internalClusterHostname(value, clusterDomain) &&
			hostnameMatchesListener(listenerHostname, value) {
			return value
		}
	}
	return ""
}

func normalizeHostname(hostname string) string {
	return strings.ToLower(strings.TrimSuffix(hostname, "."))
}

func internalClusterHostname(hostname, clusterDomain string) bool {
	return strings.HasSuffix(hostname, ".svc") ||
		(clusterDomain != "" && strings.HasSuffix(hostname, ".svc."+clusterDomain))
}

// gatewayRouteHostname returns the host of the OpenShift Route that fronts
// the Gateway in the ClusterIP + Route gateway pattern. Routes are
// discovered rather than addressed by name: a Route counts only when the
// router has admitted it, it can actually serve the portal — TLS configured
// (an insecure Route cannot serve the https:// OIDC callback), no path
// restriction or "/" (a Route scoped to a subpath would not forward
// /maas-portal or /oauth2), a concrete non-wildcard ingress host, and TLS that
// reaches the backend over TLS (reencrypt or passthrough). Every traffic-
// bearing backend must resolve to the endpoint port for the Gateway's portal
// HTTPS listener. When several Routes front the same Gateway, the
// well-known setup-script name wins and otherwise the lexicographically first
// Route name does, so the choice is deterministic.
func (r *Reconciler) gatewayRouteHostname(ctx context.Context, namespace, gatewayName string, listenerPort int64, listenerHostname string) (string, error) {
	routes := &unstructured.UnstructuredList{}
	routes.SetGroupVersionKind(gvkOpenShiftRouteList)
	if err := r.APIReader.List(ctx, routes, client.InNamespace(namespace)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("list Routes in %s: %w", namespace, err)
	}
	gatewayServices, err := r.gatewayServices(ctx, namespace, gatewayName)
	if err != nil {
		return "", err
	}
	fallbackHost, fallbackName := "", ""
	for _, route := range routes.Items {
		host := admittedRouteHostname(route, listenerHostname)
		if host == "" || strings.HasPrefix(host, "*") {
			continue
		}
		termination, _, _ := unstructured.NestedString(route.Object, "spec", "tls", "termination")
		if termination != "reencrypt" && termination != "passthrough" {
			continue
		}
		if path, _, _ := unstructured.NestedString(route.Object, "spec", "path"); path != "" && path != "/" {
			continue
		}
		if !routeTargetsGatewayHTTPS(route, gatewayServices, listenerPort) {
			continue
		}
		if route.GetName() == GatewayRouteName {
			return host, nil
		}
		if fallbackHost == "" || route.GetName() < fallbackName {
			fallbackHost, fallbackName = host, route.GetName()
		}
	}
	return fallbackHost, nil
}

// gatewayServices returns the Services in a namespace whose selectors identify
// the Gateway's data-plane pods.
type gatewayService struct {
	service      corev1.Service
	endpointPort map[string]map[int32]struct{}
}

func (r *Reconciler) gatewayServices(ctx context.Context, namespace, gatewayName string) (map[string]gatewayService, error) {
	services := &corev1.ServiceList{}
	if err := r.APIReader.List(ctx, services, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list Services in %s: %w", namespace, err)
	}
	slices := &discv1.EndpointSliceList{}
	if err := r.APIReader.List(ctx, slices, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list EndpointSlices in %s: %w", namespace, err)
	}
	endpointPorts := make(map[string]map[string]map[int32]struct{})
	for _, slice := range slices.Items {
		serviceName := slice.Labels["kubernetes.io/service-name"]
		if serviceName == "" {
			continue
		}
		if endpointPorts[serviceName] == nil {
			endpointPorts[serviceName] = make(map[string]map[int32]struct{})
		}
		for _, port := range slice.Ports {
			if port.Port == nil {
				continue
			}
			portName := ""
			if port.Name != nil {
				portName = *port.Name
			}
			if endpointPorts[serviceName][portName] == nil {
				endpointPorts[serviceName][portName] = make(map[int32]struct{})
			}
			endpointPorts[serviceName][portName][*port.Port] = struct{}{}
		}
	}
	gatewayServices := make(map[string]gatewayService)
	for _, service := range services.Items {
		if service.Spec.Selector[gatewayNameLabel] == gatewayName {
			gatewayServices[service.Name] = gatewayService{
				service:      *service.DeepCopy(),
				endpointPort: endpointPorts[service.Name],
			}
		}
	}
	return gatewayServices, nil
}

// routeTargetsGatewayHTTPS reports whether every traffic-bearing Route backend
// is a Gateway Service and reaches a port exposed by an HTTPS listener.
func routeTargetsGatewayHTTPS(route unstructured.Unstructured, gatewayServices map[string]gatewayService, listenerPort int64) bool {
	backends := make([]map[string]any, 0, 4)
	if primary, ok, _ := unstructured.NestedMap(route.Object, "spec", "to"); ok && primary != nil {
		backends = append(backends, primary)
	}
	alternates, _, _ := unstructured.NestedSlice(route.Object, "spec", "alternateBackends")
	for _, alternate := range alternates {
		backend, ok := alternate.(map[string]any)
		if !ok {
			return false
		}
		backends = append(backends, backend)
	}

	trafficBackends := 0
	for _, backend := range backends {
		kind, _, _ := unstructured.NestedString(backend, "kind")
		if kind != "" && kind != routeKindService {
			return false
		}
		name, _, _ := unstructured.NestedString(backend, "name")
		if name == "" {
			return false
		}
		weight, weightFound, _ := unstructured.NestedInt64(backend, "weight")
		if weightFound && weight <= 0 {
			continue
		}
		service, targetsGateway := gatewayServices[name]
		if !targetsGateway || !serviceServesHTTPSListener(service, listenerPort, route) {
			return false
		}
		trafficBackends++
	}
	return trafficBackends > 0
}

func serviceServesHTTPSListener(gatewayService gatewayService, listenerPort int64, route unstructured.Unstructured) bool {
	targetPort, targetFound, _ := unstructured.NestedFieldNoCopy(route.Object, "spec", "port", "targetPort")
	matches := 0
	for _, servicePort := range gatewayService.service.Spec.Ports {
		if int64(servicePort.Port) != listenerPort {
			continue
		}
		endpointPorts := endpointPortsForServicePort(servicePort, gatewayService.endpointPort)
		if !targetFound {
			if len(gatewayService.service.Spec.Ports) == 1 && len(endpointPorts) == 1 {
				matches++
			}
			continue
		}
		if routePortMatchesEndpointPort(targetPort, servicePort.Name, endpointPorts) {
			matches++
		}
	}
	return matches > 0
}

func endpointPortsForServicePort(
	servicePort corev1.ServicePort,
	endpointPortsByName map[string]map[int32]struct{},
) map[int32]struct{} {
	if servicePort.TargetPort.Type == intstr.Int {
		expected := servicePort.TargetPort.IntVal
		if _, matches := endpointPortsByName[servicePort.Name][expected]; !matches {
			return nil
		}
		return map[int32]struct{}{expected: {}}
	}
	return endpointPortsByName[servicePort.Name]
}

func routePortMatchesEndpointPort(targetPort any, servicePortName string, endpointPorts map[int32]struct{}) bool {
	switch target := targetPort.(type) {
	case string:
		return target == servicePortName && len(endpointPorts) > 0
	case int64:
		if target < 0 || target > 65535 {
			return false
		}
		_, matches := endpointPorts[int32(target)]
		return matches
	default:
		return false
	}
}

// admittedRouteHostname returns the first concrete host published by an
// OpenShift Route ingress that reports Admitted=True.
func admittedRouteHostname(route unstructured.Unstructured, listenerHostname string) string {
	ingresses, found, err := unstructured.NestedSlice(route.Object, "status", "ingress")
	if err != nil || !found {
		return ""
	}
	for _, ingress := range ingresses {
		ingressMap, ok := ingress.(map[string]any)
		if !ok {
			continue
		}
		host, ok := ingressMap["host"].(string)
		if !ok || host == "" {
			continue
		}
		conditions, found, _ := unstructured.NestedSlice(ingressMap, "conditions")
		if !found {
			continue
		}
		for _, condition := range conditions {
			conditionMap, ok := condition.(map[string]any)
			if !ok {
				continue
			}
			conditionType, _ := conditionMap["type"].(string)
			conditionStatus, _ := conditionMap["status"].(string)
			if conditionType == routeAdmitted && conditionStatus == conditionTrue {
				if hostnameMatchesListener(listenerHostname, host) {
					return host
				}
			}
		}
	}
	return ""
}

// providerCAKeys returns the odh-trusted-ca-bundle keys that contain
// certificates and a hash of their contents. The bundle is optional, and the
// platform leaves its custom CA key empty when no custom CA is configured.
func (r *Reconciler) providerCAKeys(ctx context.Context, namespace string) ([]string, string, error) {
	bundle := &corev1.ConfigMap{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: TrustedCABundleConfigMap}, bundle); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, "", nil
		}
		return nil, "", fmt.Errorf("get ConfigMap %s/%s: %w", namespace, TrustedCABundleConfigMap, err)
	}
	var keys []string
	sum := sha256.New()
	for _, key := range TrustedCABundleKeys {
		value, ok := bundle.Data[key]
		if ok && strings.Contains(value, "BEGIN CERTIFICATE") {
			keys = append(keys, key)
			sum.Write([]byte(value))
		}
	}
	if len(keys) == 0 {
		return nil, "", nil
	}
	return keys, hex.EncodeToString(sum.Sum(nil))[:16], nil
}

// openShiftManifestPath returns the OpenShift sign-in kustomize entrypoint.
func (r *Reconciler) openShiftManifestPath() string {
	if r.OpenShiftManifestPath != "" {
		return r.OpenShiftManifestPath
	}
	return filepath.Join(filepath.Dir(filepath.Clean(r.ManifestPath)), "openshift")
}

func (r *Reconciler) authorinoNamespace() string {
	if r.AuthorinoNamespace == "" {
		return DefaultAuthorinoNamespace
	}
	return r.AuthorinoNamespace
}
