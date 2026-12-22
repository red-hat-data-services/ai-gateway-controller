//go:build envtest

package envtest_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aigatewayv1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/aigateway/v1alpha1"
	inferencev1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/envelope"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/publisher"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// externalModelFinalizer is pinned rather than imported: it is stored on live
// objects, so renaming it in the controller must fail this suite.
const externalModelFinalizer = "inference.opendatahub.io/external-model-cleanup"

func createNamespace(t *testing.T, c client.Client, name string) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
}

func createProvider(t *testing.T, c client.Client, namespace string) *inferencev1alpha1.ExternalProvider {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: namespace},
		Data:       map[string][]byte{"api-key": []byte("fixture-only")},
	}
	provider := &inferencev1alpha1.ExternalProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "provider", Namespace: namespace},
		Spec: inferencev1alpha1.ExternalProviderSpec{
			Provider: "openai", Endpoint: "api.example.com",
			Auth: inferencev1alpha1.AuthConfig{Type: "apikey", SecretRef: inferencev1alpha1.NameReference{Name: secret.Name}},
		},
	}
	for _, obj := range []client.Object{secret, provider} {
		require.NoError(t, c.Create(t.Context(), obj))
	}
	return provider
}

func aiGuardrail(name, namespace string) *aigatewayv1alpha1.AIGuardrail {
	return &aigatewayv1alpha1.AIGuardrail{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: aigatewayv1alpha1.AIGuardrailSpec{
			Provider: aigatewayv1alpha1.AIGuardrailProvider{
				Nemo: &aigatewayv1alpha1.AIGuardrailNemoProvider{
					Ref: aigatewayv1alpha1.AIGuardrailNamespacedReference{Name: "guardrails"},
				},
				Timeout: metav1.Duration{Duration: 30 * time.Second},
			},
			Checks: []aigatewayv1alpha1.AIGuardrailCheck{{
				Name: "safety", ConfigID: "safety",
				Phases: []aigatewayv1alpha1.GuardrailPhase{aigatewayv1alpha1.GuardrailPhaseInput},
			}},
		},
	}
}

type externalModelOption func(*inferencev1alpha1.ExternalModel)

func externalModel(name, namespace string, options ...externalModelOption) *inferencev1alpha1.ExternalModel {
	model := &inferencev1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	for _, option := range options {
		option(model)
	}
	return model
}

func withModelName(name string) externalModelOption {
	return func(model *inferencev1alpha1.ExternalModel) { model.Spec.ModelName = name }
}

func withProviderModel(provider, targetModel string) externalModelOption {
	return func(model *inferencev1alpha1.ExternalModel) {
		model.Spec.ExternalProviderRefs = append(model.Spec.ExternalProviderRefs, inferencev1alpha1.ExternalProviderRef{
			Ref: inferencev1alpha1.ExternalProviderReference{Name: provider}, TargetModel: targetModel,
			APIFormat: "openai-chat", Path: "/v1/chat/completions",
		})
	}
}

func withGatewayRef(name string) externalModelOption {
	return func(model *inferencev1alpha1.ExternalModel) {
		model.Spec.GatewayRefs = append(model.Spec.GatewayRefs, inferencev1alpha1.NamespacedObjectReference{Name: name, Namespace: gatewayNamespace})
	}
}

func awaitPraxisInstalled(t *testing.T, c client.Client, namespace string) {
	t.Helper()
	awaitPraxisInstalledWithin(t, c, namespace, eventuallyTimeout)
}

// praxisInstalled reports whether the tenant's Praxis Deployment exists. It
// returns the read error instead of failing the test, so it is safe in
// conditions testify evaluates off the test goroutine.
func praxisInstalled(ctx context.Context, c client.Client, namespace string) (bool, error) {
	err := c.Get(ctx, client.ObjectKey{Namespace: gatewayNamespace, Name: "payload-processing-" + namespace}, &appsv1.Deployment{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// awaitTenantConfigState waits until the tenant's MaasTenantConfig satisfies
// check, which reports what it is still missing.
func awaitTenantConfigState(t *testing.T, c client.Client, namespace, description string, check func(*unstructured.Unstructured) bool) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		mtc := tenant.NewMaasTenantConfig()
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: tenant.MaasTenantConfigInstanceName}, mtc))
		require.True(collect, check(mtc), description)
	}, eventuallyTimeout, pollInterval, description)
}

func awaitPraxisInstalledWithin(t *testing.T, c client.Client, namespace string, timeout time.Duration) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var deployment appsv1.Deployment
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{Namespace: gatewayNamespace, Name: "payload-processing-" + namespace}, &deployment))
		require.NotEmpty(collect, deployment.Spec.Template.Spec.Containers)
		require.Equal(collect, "quay.io/example/praxis-extproc:test", deployment.Spec.Template.Spec.Containers[0].Image)
		var binding rbacv1.ClusterRoleBinding
		err := c.Get(t.Context(), client.ObjectKey{Name: "payload-processing-reader-" + namespace}, &binding)
		require.True(collect, apierrors.IsNotFound(err), "reader ClusterRoleBinding must not be installed")
	}, timeout, pollInterval, "the existing tenant must have its Praxis installation")
}

// annotateTenantConfig sets an annotation on the tenant's MaasTenantConfig, or
// removes it when value is empty, as an operator would with kubectl annotate.
func annotateTenantConfig(t *testing.T, c client.Client, namespace, key, value string) {
	t.Helper()
	mtc := tenant.NewMaasTenantConfig()
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: tenant.MaasTenantConfigInstanceName}, mtc))
	base := mtc.DeepCopy()
	annotations := mtc.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if value == "" {
		delete(annotations, key)
	} else {
		annotations[key] = value
	}
	mtc.SetAnnotations(annotations)
	require.NoError(t, c.Patch(t.Context(), mtc, client.MergeFrom(base)))
}

// awaitExtProcMaxRequests waits until every ExtProc upstream cluster patched
// into the tenant's gateway EnvoyFilter (the CLUSTER patches named *-extproc)
// carries exactly one circuit-breaker threshold with want as its max_requests.
// A cluster without a circuit breaker fails the check rather than being
// skipped, since it would run on Envoy's defaults.
func awaitExtProcMaxRequests(t *testing.T, c client.Client, namespace string, want int64, timeout time.Duration) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		filter := &unstructured.Unstructured{}
		filter.SetAPIVersion("networking.istio.io/v1alpha3")
		filter.SetKind("EnvoyFilter")
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: gatewayNamespace, Name: tenant.PayloadProcessingEnvoyFilterName(namespace),
		}, filter))
		patches, _, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
		require.NoError(collect, err)
		clusters := 0
		for _, raw := range patches {
			patch, ok := raw.(map[string]any)
			require.True(collect, ok, "config patch = %T, want a map", raw)
			if patch["applyTo"] != "CLUSTER" {
				continue
			}
			name, _, nestedErr := unstructured.NestedString(patch, "patch", "value", "name")
			require.NoError(collect, nestedErr)
			if !strings.HasSuffix(name, "-extproc") {
				continue
			}
			thresholds, found, nestedErr := unstructured.NestedSlice(patch, "patch", "value", "circuit_breakers", "thresholds")
			require.NoError(collect, nestedErr)
			require.True(collect, found, "ExtProc cluster %s has no circuit breaker", name)
			require.Len(collect, thresholds, 1, "ExtProc cluster %s thresholds", name)
			threshold, ok := thresholds[0].(map[string]any)
			require.True(collect, ok, "threshold = %T, want a map", thresholds[0])
			got, _, nestedErr := unstructured.NestedInt64(threshold, "max_requests")
			require.NoError(collect, nestedErr)
			require.Equal(collect, want, got, "ExtProc cluster %s max_requests", name)
			clusters++
		}
		require.NotZero(collect, clusters, "the tenant's EnvoyFilter patches no ExtProc cluster")
	}, timeout, pollInterval, "the tenant's ExtProc clusters must use max_requests %d", want)
}

// awaitModelPublished returns the name of the HTTPRoute published for model.
func awaitModelPublished(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel, provider *inferencev1alpha1.ExternalProvider) string {
	t.Helper()
	var routeName string
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		// The model is Ready only once its tenant's ExtProc is available.
		// envtest runs no Deployment controller, so mark it available as its
		// pods would make it.
		var extProc appsv1.Deployment
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: model.Namespace, Name: "payload-processing-external-model-" + model.Namespace,
		}, &extProc))
		require.NoError(collect, markAvailable(t.Context(), c, &extProc))
		// It also waits for the Gateway to accept its route; envtest runs no
		// Gateway controller either.
		require.NoError(collect, markRouteAccepted(t.Context(), c, model.Namespace, "external-model-"+model.Name))
		var actual inferencev1alpha1.ExternalModel
		require.NoError(collect, c.Get(t.Context(), client.ObjectKeyFromObject(model), &actual))
		require.Contains(collect, actual.Finalizers, externalModelFinalizer)
		require.Equal(collect, model.Generation, actual.Status.ObservedGeneration)
		requireModelReason(collect, &actual, "Reconciled", model.Generation)
		var overlay corev1.ConfigMap
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{Namespace: model.Namespace, Name: publisher.DefaultName}, &overlay))
		var published envelope.Envelope
		require.NoError(collect, json.Unmarshal([]byte(overlay.Data[publisher.DefaultDataKey]), &published))
		require.Equal(collect, gatewayName, published.Scope.Gateway, "the overlay must target the tenant's gateway")
		require.Len(collect, published.Overlay.Candidates, 1)
		require.Equal(collect, model.Spec.ModelName, published.Overlay.Candidates[0].Name)
		require.Equal(collect, "provider-"+provider.Name, published.Overlay.Candidates[0].Cluster)
		route := &unstructured.Unstructured{}
		route.SetAPIVersion("gateway.networking.k8s.io/v1")
		route.SetKind("HTTPRoute")
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{Namespace: model.Namespace, Name: actual.Status.HTTPRouteName}, route))
		parentRefs, _, err := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
		require.NoError(collect, err)
		require.Equal(collect, []any{map[string]any{
			"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gatewayName, "namespace": gatewayNamespace,
		}}, parentRefs, "the route must attach to the tenant's gateway")
		// The tenant controller must consume the published overlay to configure
		// the workload, exercising both controllers through their watches.
		var deployment appsv1.Deployment
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: model.Namespace, Name: "payload-processing-external-model-" + model.Namespace,
		}, &deployment))
		require.Contains(collect, projectedSecretNames(deployment), provider.Spec.Auth.SecretRef.Name,
			"the ExtProc workload must mount the provider credentials")
		routeName = actual.Status.HTTPRouteName
	}, eventuallyTimeout, pollInterval, "the requested model and provider must be published with their workload")
	return routeName
}

// awaitModelReason waits until model reports reason for its current generation.
func awaitModelReason(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel, reason string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var actual inferencev1alpha1.ExternalModel
		require.NoError(collect, c.Get(t.Context(), client.ObjectKeyFromObject(model), &actual))
		requireModelReason(collect, &actual, reason, model.Generation)
	}, eventuallyTimeout, pollInterval, "the model must report %s for generation %d", reason, model.Generation)
}

// requireModelReason checks that the model's top-level conditions and its
// result for each gatewayRef report reason for generation: True for Reconciled,
// False for any other.
func requireModelReason(collect *assert.CollectT, model *inferencev1alpha1.ExternalModel, reason string, generation int64) {
	requireCondition(collect, model.Status.Conditions, "Ready", reason, generation)
	requireCondition(collect, model.Status.Conditions, "OverlayDistributed", reason, generation)
	require.Len(collect, model.Status.Gateways, len(model.Spec.GatewayRefs))
	for _, gateway := range model.Status.Gateways {
		requireCondition(collect, gateway.Conditions, "Ready", reason, generation)
	}
}

func requireCondition(collect *assert.CollectT, conditions []metav1.Condition, typ, reason string, generation int64) {
	status := metav1.ConditionFalse
	if reason == "Reconciled" {
		status = metav1.ConditionTrue
	}
	condition := apimeta.FindStatusCondition(conditions, typ)
	require.NotNil(collect, condition, "%s is missing", typ)
	require.Equal(collect, reason, condition.Reason, condition.Message)
	require.Equal(collect, status, condition.Status, "%s status", typ)
	require.Equal(collect, generation, condition.ObservedGeneration, "%s observedGeneration", typ)
}

// awaitModelFailed waits until model reports Failed with reason and names no
// HTTPRoute.
func awaitModelFailed(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel, reason string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var actual inferencev1alpha1.ExternalModel
		require.NoError(collect, c.Get(t.Context(), client.ObjectKeyFromObject(model), &actual))
		require.Equal(collect, "Failed", actual.Status.Phase)
		requireModelReason(collect, &actual, reason, model.Generation)
		require.Empty(collect, actual.Status.HTTPRouteName)
	}, eventuallyTimeout, pollInterval, "the model must report %s", reason)
}

// requireStableModelVersion checks for writes during a second of idle time,
// starting with the version the caller just read.
func requireStableModelVersion(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel) {
	t.Helper()
	key := client.ObjectKeyFromObject(model)
	versions := map[string]bool{model.ResourceVersion: true}
	start := time.Now()
	err := wait.PollUntilContextCancel(t.Context(), pollInterval, false, func(ctx context.Context) (bool, error) {
		var current inferencev1alpha1.ExternalModel
		if err := c.Get(ctx, key, &current); err != nil {
			return false, err
		}
		versions[current.ResourceVersion] = true
		return time.Since(start) >= time.Second, nil
	})
	require.NoError(t, err)
	require.Len(t, versions, 1, "observed %d versions of %s without any input change", len(versions), key)
}

// awaitGuardrailEnforced accepts one guardrail, attaches it through a
// subscription, and waits until the tenant post-auth config calls it and the
// ExternalModel route filter leaves that config enabled. It returns the
// subscription. Envtest has no Envoy or NeMo, so this checks the objects the
// dataplane would enforce, not a live blocked request.
func awaitGuardrailEnforced(t *testing.T, c client.Client, namespace string) *unstructured.Unstructured {
	t.Helper()
	subscription := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"guardrails": []any{map[string]any{"ref": map[string]any{"name": "safety"}}}},
	}}
	subscription.SetGroupVersionKind(tenant.MaaSSubscriptionGVK)
	subscription.SetName("team")
	subscription.SetNamespace(namespace)
	require.NoError(t, c.Create(t.Context(), subscription))

	// The provider the policy names. It sits in namespace because that is what
	// the default allowedConsumers rule authorizes, and its workload runs in
	// infraNamespace, the MaasTenantConfig's status.infraNamespace, which is the
	// only place the tenant compiler calls NeMo. The controller owns the
	// binding, so a hand-written accepted status is replaced by its own verdict.
	createReadyProvider(t, c, nemoProvider(namespace, "guardrails", "safety", []string{"base-rails"}))

	policy := aiGuardrail("safety", namespace)
	require.NoError(t, c.Create(t.Context(), policy))
	awaitAcceptedReason(t, c, policy, reasonPolicyAccepted)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var config corev1.ConfigMap
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: gatewayNamespace, Name: tenant.PayloadProcessingPluginsConfigMapForTenant(namespace),
		}, &config))
		extproc := config.Data["extproc.yaml"]
		require.Contains(collect, extproc, "filter: ai_guardrails")
		require.Contains(collect, extproc, "safety")

		filter := &unstructured.Unstructured{}
		filter.SetAPIVersion("networking.istio.io/v1alpha3")
		filter.SetKind("EnvoyFilter")
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: gatewayNamespace, Name: tenant.PayloadProcessingExternalModelEnvoyFilterName(namespace),
		}, filter))
		patches, _, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
		require.NoError(collect, err)
		require.NotEmpty(collect, patches)
		for _, raw := range patches {
			patch, ok := raw.(map[string]any)
			require.True(collect, ok, "route patch = %T, want a map", raw)
			disabled, found, nestedErr := unstructured.NestedBool(patch, "patch", "value", "typed_per_filter_config", "envoy.filters.http.ext_proc.ipp", "disabled")
			require.NoError(collect, nestedErr)
			require.False(collect, found && disabled, "ExternalModel route disabled the guardrail filter")
		}
		require.False(collect, strings.Contains(extproc, "static_response"), "the accepted check must be called, not rejected")
	}, eventuallyTimeout, pollInterval, "the accepted guardrail must be compiled and left on for ExternalModel routes")
	return subscription
}

// awaitGuardrailDetached removes the guardrail's only attachment and waits
// until the post-auth config no longer calls it and the ExternalModel routes
// turn the post-auth filter off.
func awaitGuardrailDetached(t *testing.T, c client.Client, namespace string, attachment *unstructured.Unstructured) {
	t.Helper()
	require.NoError(t, c.Delete(t.Context(), attachment))
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var config corev1.ConfigMap
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: gatewayNamespace, Name: tenant.PayloadProcessingPluginsConfigMapForTenant(namespace),
		}, &config))
		require.NotContains(collect, config.Data["extproc.yaml"], "filter: ai_guardrails")

		filter := &unstructured.Unstructured{}
		filter.SetAPIVersion("networking.istio.io/v1alpha3")
		filter.SetKind("EnvoyFilter")
		require.NoError(collect, c.Get(t.Context(), client.ObjectKey{
			Namespace: gatewayNamespace, Name: tenant.PayloadProcessingExternalModelEnvoyFilterName(namespace),
		}, filter))
		patches, _, err := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
		require.NoError(collect, err)
		require.NotEmpty(collect, patches)
		for _, raw := range patches {
			patch, ok := raw.(map[string]any)
			require.True(collect, ok, "route patch = %T, want a map", raw)
			disabled, _, nestedErr := unstructured.NestedBool(patch, "patch", "value", "typed_per_filter_config", "envoy.filters.http.ext_proc.ipp", "disabled")
			require.NoError(collect, nestedErr)
			require.True(collect, disabled, "ExternalModel route kept the post-auth filter on for a detached guardrail")
		}
	}, eventuallyTimeout, pollInterval, "a detached guardrail must stop being compiled and enforced")
}

func awaitModelRemoved(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel, routeName string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		err := c.Get(t.Context(), client.ObjectKeyFromObject(model), &inferencev1alpha1.ExternalModel{})
		require.True(collect, apierrors.IsNotFound(err), "the model must be released by its finalizer, got %v", err)
		key := client.ObjectKey{Namespace: model.Namespace, Name: publisher.DefaultName}
		require.True(collect, apierrors.IsNotFound(c.Get(t.Context(), key, &corev1.ConfigMap{})), "routing overlay remains")
		route := &unstructured.Unstructured{}
		route.SetAPIVersion("gateway.networking.k8s.io/v1")
		route.SetKind("HTTPRoute")
		key.Name = routeName
		require.True(collect, apierrors.IsNotFound(c.Get(t.Context(), key, route)), "model route remains")
		key.Name = "payload-processing-external-model-" + model.Namespace
		require.True(collect, apierrors.IsNotFound(c.Get(t.Context(), key, &appsv1.Deployment{})), "ExtProc workload remains")
	}, eventuallyTimeout, pollInterval, "deleting the last model must remove its routing and workload")
}

// awaitModelTenantNotReady waits until model reports TenantNotReady while its
// routing overlay and routeName, its last published route, remain.
func awaitModelTenantNotReady(t *testing.T, c client.Client, model *inferencev1alpha1.ExternalModel, routeName string) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var actual inferencev1alpha1.ExternalModel
		require.NoError(collect, c.Get(t.Context(), client.ObjectKeyFromObject(model), &actual))
		requireModelReason(collect, &actual, "TenantNotReady", model.Generation)
		key := client.ObjectKey{Namespace: model.Namespace, Name: publisher.DefaultName}
		require.NoError(collect, c.Get(t.Context(), key, &corev1.ConfigMap{}), "routing overlay removed")
		route := &unstructured.Unstructured{}
		route.SetAPIVersion("gateway.networking.k8s.io/v1")
		route.SetKind("HTTPRoute")
		key.Name = routeName
		require.NoError(collect, c.Get(t.Context(), key, route), "model route removed")
	}, eventuallyTimeout, pollInterval, "the model must report its tenant not ready and keep its routing")
}

// markAvailable sets the Deployment's Available condition.
func markAvailable(ctx context.Context, c client.Client, deployment *appsv1.Deployment) error {
	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentAvailable && condition.Status == corev1.ConditionTrue {
			return nil
		}
	}
	deployment.Status.Conditions = append(deployment.Status.Conditions, appsv1.DeploymentCondition{
		Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable",
	})
	return c.Status().Update(ctx, deployment)
}

// markRouteAccepted reports the HTTPRoute Accepted by the tenant's gateway, as
// its Gateway controller would.
func markRouteAccepted(ctx context.Context, c client.Client, namespace, name string) error {
	route := &unstructured.Unstructured{}
	route.SetAPIVersion("gateway.networking.k8s.io/v1")
	route.SetKind("HTTPRoute")
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, route); err != nil {
		return err
	}
	// Accepted already, unless for an earlier generation of the route.
	if parents, _, _ := unstructured.NestedSlice(route.Object, "status", "parents"); len(parents) == 1 {
		parent, _ := parents[0].(map[string]any)
		if conditions, _, _ := unstructured.NestedSlice(parent, "conditions"); len(conditions) == 1 {
			if condition, _ := conditions[0].(map[string]any); condition["observedGeneration"] == route.GetGeneration() {
				return nil
			}
		}
	}
	parents := []any{map[string]any{
		"parentRef":      map[string]any{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gatewayName, "namespace": gatewayNamespace},
		"controllerName": "istio.io/gateway-controller",
		"conditions": []any{map[string]any{
			"type": "Accepted", "status": string(metav1.ConditionTrue), "reason": "Accepted", "message": "Route was valid",
			"observedGeneration": route.GetGeneration(), "lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339),
		}},
	}}
	if err := unstructured.SetNestedSlice(route.Object, parents, "status", "parents"); err != nil {
		return err
	}
	return c.Status().Update(ctx, route)
}

func projectedSecretNames(deployment appsv1.Deployment) []string {
	var names []string
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.Secret != nil {
				names = append(names, source.Secret.Name)
			}
		}
	}
	return names
}
