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
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

func deployedMTC() *unstructured.Unstructured {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	return mtc
}

// failedAITenant is a Failed default AITenant whose Ready condition carries
// maas-controller's reason and message.
func failedAITenant(reason, message string) *unstructured.Unstructured {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer, notReady: true})
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	ready, _ := conditions[0].(map[string]any)
	ready["reason"], ready["message"] = reason, message
	_ = unstructured.SetNestedSlice(aitenant.Object, conditions, "status", "conditions")
	return aitenant
}

func proxyDeploymentExists(t *testing.T, c client.Client) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get proxy Deployment: %v", err)
	}
	return err == nil
}

// A deleted AITenant (MaasTenantConfig still present) tears the portal down,
// including the cluster-scoped OAuthClient, and releases the finalizer.
func TestReconcileTearsDownWhenAITenantIsMissing(t *testing.T) {
	r, _ := newReconciler(t, deployedMTC(), managedProxyDeployment(), ownOAuthClient("s", testHostname))

	if res := reconcileMTC(t, r); res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want none after teardown", res.RequeueAfter)
	}
	if proxyDeploymentExists(t, r.Client) {
		t.Error("auth proxy still exists after its AITenant was deleted")
	}
	if _, err := getOAuthClient(t, r.Client, testOAuthClientName); !apierrors.IsNotFound(err) {
		t.Errorf("OAuthClient still exists after its AITenant was deleted (err=%v)", err)
	}
	if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer was not released")
	}
}

// A cached NotFound for an AITenant that exists (informer lag) never tears
// the portal down: the live read finds it and the reconcile just waits.
func TestReconcileDoesNotTearDownOnCachedNotFound(t *testing.T) {
	r, _ := newReconciler(t, deployedMTC(), managedProxyDeployment())
	r.APIReader = fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(deployedMTC(), newAITenant(aitenantOpts{issuer: testIssuer}), managedProxyDeployment()).Build()

	if res := reconcileMTC(t, r); res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want the not-ready requeue", res.RequeueAfter)
	}
	if !proxyDeploymentExists(t, r.Client) {
		t.Error("auth proxy was torn down on a cached NotFound")
	}
	if !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer was released on a cached NotFound")
	}
}

// A failed live read never counts as a missing AITenant: the reconcile
// returns the error and the portal stays.
func TestReconcileDoesNotTearDownWhenLiveReadFails(t *testing.T) {
	r, rec := newReconciler(t, deployedMTC(), managedProxyDeployment())
	r.APIReader = fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(deployedMTC(), managedProxyDeployment()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind() == tenant.AITenantGVK {
					return apierrors.NewForbidden(schema.GroupResource{Group: tenant.AITenantGVK.Group, Resource: "aitenants"}, key.Name, nil)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName,
	}})
	if !apierrors.IsForbidden(err) {
		t.Errorf("Reconcile error = %v, want the live read's Forbidden", err)
	}
	if len(rec.deleted) != 0 || !proxyDeploymentExists(t, r.Client) {
		t.Errorf("the portal was torn down after a failed live read (deleted %v)", rec.deleted)
	}
	if !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer was released after a failed live read")
	}
}

func TestReconcileTearsDownWhenAITenantIsTerminating(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	aitenant.SetFinalizers([]string{"maas.opendatahub.io/aitenant-cleanup"})
	now := metav1.Now()
	aitenant.SetDeletionTimestamp(&now)
	r, _ := newReconciler(t, deployedMTC(), aitenant, managedProxyDeployment(), ownOAuthClient("s", testHostname))

	reconcileMTC(t, r)

	if proxyDeploymentExists(t, r.Client) {
		t.Error("auth proxy still exists while its AITenant is terminating")
	}
	if _, err := getOAuthClient(t, r.Client, testOAuthClientName); !apierrors.IsNotFound(err) {
		t.Errorf("OAuthClient still exists while its AITenant is terminating (err=%v)", err)
	}
	if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer was not released")
	}
}

// A Failed AITenant freezes the portal: nothing is applied (not even to the
// contested gatewayRef a GatewayClaimFailed leaves behind), nothing is torn
// down, and the condition says what is wrong.
func TestReconcileFreezesPortalWhileAITenantIsFailed(t *testing.T) {
	aitenant := failedAITenant("GatewayClaimFailed", "Gateway openshift-ingress/shared-gateway is already claimed by AITenant team-b")
	// maas-controller has already re-pointed gatewayRef at the contested Gateway.
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"name": "shared-gateway", "namespace": testGatewayNamespace}, "status", "gatewayRef")
	r, rec := newReconciler(t, deployedMTC(), aitenant, newGateway(httpsListener(testHostname)), adminCredentialsSecret(),
		dashboardService(), managedProxyDeployment(), ownOAuthClient("s", testHostname))

	res := reconcileMTC(t, r)

	if res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want the not-ready requeue", res.RequeueAfter)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v while the AITenant is Failed; nothing may be rendered from a contested gatewayRef", rec.applied)
	}
	if len(rec.deleted) != 0 {
		t.Errorf("deleted %v while the AITenant is Failed; the portal must keep serving", rec.deleted)
	}
	if !proxyDeploymentExists(t, r.Client) || !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("the portal must stay deployed while the AITenant is Failed")
	}
	condition := proxyCondition(getAITenant(t, r.Client))
	if condition == nil || condition["status"] != "False" || condition["reason"] != ReasonAITenantFailed {
		t.Fatalf("ConsumerPortalProxyReady = %v, want False/%s", condition, ReasonAITenantFailed)
	}
	message, _ := condition["message"].(string)
	for _, want := range []string{"ai-tenants/models-as-a-service is Failed", "GatewayClaimFailed", "already claimed by AITenant team-b", "keeps serving"} {
		if !strings.Contains(message, want) {
			t.Errorf("condition message %q does not contain %q", message, want)
		}
	}
}

// A Failed AITenant that never had a portal gets no condition: there is no
// portal to keep serving.
func TestReconcileFailedAITenantWithoutPortal(t *testing.T) {
	r, rec := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), failedAITenant("NamespaceConflict", "x"))

	if res := reconcileMTC(t, r); res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want the not-ready requeue", res.RequeueAfter)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v for a Failed AITenant", rec.applied)
	}
	if proxyCondition(getAITenant(t, r.Client)) != nil {
		t.Error("a condition was written for a portal that was never deployed")
	}
}

// Disabling the portal still tears it down while the AITenant is Failed.
func TestReconcileDisabledPortalOnFailedAITenant(t *testing.T) {
	aitenant := failedAITenant("GatewayClaimFailed", "x")
	_ = unstructured.SetNestedField(aitenant.Object, false, "spec", "consumerPortal", "enabled")
	r, _ := newReconciler(t, deployedMTC(), aitenant, managedProxyDeployment())

	reconcileMTC(t, r)

	if proxyDeploymentExists(t, r.Client) {
		t.Error("an explicitly disabled portal must be removed even while the AITenant is Failed")
	}
}

// When the AITenant recovers, the portal reconciles normally again and the
// condition goes back to the proxy and route readiness reasons.
func TestReconcileRecoversFromFailedAITenant(t *testing.T) {
	r, rec := newReconciler(t, deployedMTC(), failedAITenant("GatewayClaimFailed", "x"), newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(), dashboardService(), availableProxyDeployment(), readyProxyPod())
	reconcileMTC(t, r)
	if reason := proxyCondition(getAITenant(t, r.Client))["reason"]; reason != ReasonAITenantFailed {
		t.Fatalf("condition reason = %v, want %s while Failed", reason, ReasonAITenantFailed)
	}

	aitenant := getAITenant(t, r.Client)
	_ = unstructured.SetNestedField(aitenant.Object, tenant.AITenantPhaseActive, "status", "phase")
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	for _, entry := range conditions {
		if condition, ok := entry.(map[string]any); ok && condition["type"] == tenant.AITenantConditionReady {
			condition["status"], condition["reason"], condition["message"] = "True", "Reconciled", ""
		}
	}
	_ = unstructured.SetNestedSlice(aitenant.Object, conditions, "status", "conditions")
	if err := r.Client.Status().Update(context.Background(), aitenant); err != nil {
		t.Fatalf("update AITenant status: %v", err)
	}

	res := reconcileMTC(t, r)

	if len(rec.applied) == 0 {
		t.Error("nothing was applied after the AITenant recovered")
	}
	if res.RequeueAfter != r.ResyncInterval {
		t.Errorf("RequeueAfter = %v, want the resync interval after recovery", res.RequeueAfter)
	}
	condition := proxyCondition(getAITenant(t, r.Client))
	if condition == nil || condition["reason"] == ReasonAITenantFailed {
		t.Errorf("ConsumerPortalProxyReady = %v, want the normal readiness reason after recovery", condition)
	}
}

func TestAITenantFailedMessage(t *testing.T) {
	long := strings.Repeat("x", 500)
	secret := "S3cr3t"
	cases := map[string]struct {
		reason, message string
		want            []string
		notWant         []string
	}{
		"reason and message": {reason: "GatewayClaimFailed", message: "claimed by team-b", want: []string{"(GatewayClaimFailed: claimed by team-b)"}},
		"no detail":          {want: []string{"ai-tenants/models-as-a-service is Failed; the consumer portal keeps serving"}},
		"credentials redacted": {
			reason: "BadConfig", message: "redis://user:" + secret + "@redis:6379 unreachable",
			notWant: []string{secret},
		},
		"long detail truncated": {reason: "R", message: long, want: []string{"…)"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := aitenantFailedMessage(failedAITenant(tc.reason, tc.message))
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("message %q does not contain %q", got, want)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(got, notWant) {
					t.Errorf("message %q contains %q", got, notWant)
				}
			}
			if len([]rune(got)) > maxProxyDetailLen+200 {
				t.Errorf("message is %d runes; the detail must be truncated", len([]rune(got)))
			}
		})
	}
}
