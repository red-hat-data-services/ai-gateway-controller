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
	"errors"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// rollingProxyDeployment returns the auth proxy Deployment at the given
// generation with the given rollout status counters, as the deployment
// controller reports them.
func rollingProxyDeployment(generation, observed int64, updated, replicas, available int32, conditions ...appsv1.DeploymentCondition) *appsv1.Deployment {
	d := managedProxyDeployment()
	d.Generation = generation
	d.Status.ObservedGeneration = observed
	d.Status.UpdatedReplicas = updated
	d.Status.Replicas = replicas
	d.Status.AvailableReplicas = available
	d.Status.ReadyReplicas = available
	d.Status.Conditions = conditions
	return d
}

var (
	deploymentAvailable = appsv1.DeploymentCondition{
		Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable",
	}
	deploymentProgressing = appsv1.DeploymentCondition{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated",
	}
	deploymentDeadlineExceeded = appsv1.DeploymentCondition{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
	}
	deploymentRolledOut = appsv1.DeploymentCondition{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable",
	}
)

// oldTemplateReadyPod is the previous template's pod, still Ready and
// serving while the rollout of the new template has not produced a pod.
func oldTemplateReadyPod() *corev1.Pod {
	pod := readyProxyPod()
	pod.Name = AuthProxyName + "-old"
	pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	return pod
}

func TestProxyHealthRollout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		deployment *appsv1.Deployment
		pods       []*corev1.Pod
		wantStatus string
		wantReason string
	}{
		{
			// The template was just updated and the deployment controller
			// has not observed it yet: Available=True and the only pod are
			// the previous rollout's.
			name:       "template update not yet observed",
			deployment: rollingProxyDeployment(4, 3, 1, 1, 1, deploymentAvailable, deploymentRolledOut),
			pods:       []*corev1.Pod{oldTemplateReadyPod()},
			wantStatus: "False", wantReason: "RolloutInProgress",
		},
		{
			// Quota blocks the replacement pod: the new ReplicaSet has no
			// pod, the old one keeps the Deployment Available.
			name:       "replacement blocked by quota, before the deadline",
			deployment: rollingProxyDeployment(4, 4, 0, 1, 1, deploymentAvailable, deploymentProgressing),
			pods:       []*corev1.Pod{oldTemplateReadyPod()},
			wantStatus: "False", wantReason: "RolloutInProgress",
		},
		{
			name:       "replacement blocked by quota, past the deadline",
			deployment: rollingProxyDeployment(4, 4, 0, 1, 1, deploymentAvailable, deploymentDeadlineExceeded),
			pods:       []*corev1.Pod{oldTemplateReadyPod()},
			wantStatus: "False", wantReason: "ProgressDeadlineExceeded",
		},
		{
			// The replacement is Ready but the old pod is still
			// terminating-in-count: not complete yet.
			name:       "old replica still counted",
			deployment: rollingProxyDeployment(4, 4, 1, 2, 1, deploymentAvailable, deploymentProgressing),
			pods:       []*corev1.Pod{oldTemplateReadyPod(), readyProxyPod()},
			wantStatus: "False", wantReason: "RolloutInProgress",
		},
		{
			// Recovery: the rollout of the current template completed.
			name:       "rollout complete",
			deployment: rollingProxyDeployment(4, 4, 1, 1, 1, deploymentAvailable, deploymentRolledOut),
			pods:       []*corev1.Pod{readyProxyPod()},
			wantStatus: "True", wantReason: "Available",
		},
		{
			// Recovery after a deadline: once the replacement becomes
			// available the deployment controller flips Progressing back.
			name:       "recovered after the deadline",
			deployment: rollingProxyDeployment(5, 5, 1, 1, 1, deploymentAvailable, deploymentRolledOut),
			pods:       []*corev1.Pod{readyProxyPod()},
			wantStatus: "True", wantReason: "Available",
		},
		{
			name: "replicas scaled by the admin, all rolled out",
			deployment: func() *appsv1.Deployment {
				d := rollingProxyDeployment(2, 2, 2, 2, 2, deploymentAvailable, deploymentRolledOut)
				two := int32(2)
				d.Spec.Replicas = &two
				return d
			}(),
			pods:       []*corev1.Pod{readyProxyPod()},
			wantStatus: "True", wantReason: "Available",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{tc.deployment}
			for _, pod := range tc.pods {
				objects = append(objects, pod)
			}
			r, _ := newReconciler(t, objects...)
			status, reason, message, err := r.proxyDeploymentHealth(context.Background(), testInfraNamespace)
			if err != nil {
				t.Fatalf("proxyDeploymentHealth: %v", err)
			}
			if status != tc.wantStatus || reason != tc.wantReason {
				t.Fatalf("proxyDeploymentHealth = %s/%s (%s), want %s/%s", status, reason, message, tc.wantStatus, tc.wantReason)
			}
		})
	}
}

// TestProxyReportFailureDoesNotSkipRouteReadiness verifies a failed proxy
// health report (here a Forbidden AITenant status patch) neither hides the
// route readiness check nor replaces its not-ready requeue, and is retried
// with error backoff once the routes are ready.
func TestProxyReportFailureDoesNotSkipRouteReadiness(t *testing.T) {
	for _, tc := range []struct {
		name        string
		routesReady bool
		wantErr     bool
		wantRequeue time.Duration
	}{
		{name: "routes not ready", routesReady: false, wantErr: false, wantRequeue: constants.NotReadyRequeueInterval},
		{name: "routes ready", routesReady: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newReconciler(t,
				newMTC(tenant.DefaultAITenantName, testInfraNamespace),
				newAITenant(aitenantOpts{issuer: testIssuer}),
				newGateway(httpsListener(testHostname)),
				adminCredentialsSecret(),
				dashboardService(),
				availableProxyDeployment(),
				readyProxyPod(),
			)
			base, ok := r.Client.(client.WithWatch)
			if !ok {
				t.Fatalf("fake client %T is not a WithWatch", r.Client)
			}
			routeReads := 0
			wrapped := interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, subResourceName string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return apierrors.NewForbidden(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "aitenants/" + subResourceName},
						obj.GetName(), errors.New("forbidden"))
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == gvkHTTPRoute.Kind {
						routeReads++
						setRouteConditions(u, tc.routesReady, tc.routesReady)
					}
					return nil
				},
			})
			r.Client = wrapped
			r.APIReader = wrapped

			res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName,
			}})
			if routeReads == 0 {
				t.Fatal("route readiness was not checked after the report failed")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("Reconcile error = %v, want error=%v", err, tc.wantErr)
			}
			if tc.wantErr && !apierrors.IsForbidden(err) {
				t.Fatalf("Reconcile error = %v, want the report's Forbidden", err)
			}
			if res.RequeueAfter != tc.wantRequeue {
				t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, tc.wantRequeue)
			}
		})
	}
}

// TestRemoveProxyConditionOwnershipByIncarnation pins the teardown ownership
// rule: removal acts only on the AITenant incarnation the reconcile resolved.
// A recreated AITenant keeps its condition until a reconcile that resolved
// the new incarnation (enqueued by the AITenant watch on its creation) runs
// the disable path for it.
func TestRemoveProxyConditionOwnershipByIncarnation(t *testing.T) {
	live := newAITenant(aitenantOpts{issuer: testIssuer})
	live.SetUID("new-incarnation")
	if err := unstructured.SetNestedSlice(live.Object, []any{map[string]any{
		"type": ConsumerPortalProxyReadyCondition, "status": "True", "reason": "Available",
		"message": "consumer portal auth proxy is available", "lastTransitionTime": "2026-11-30T00:00:00Z",
	}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	r, _ := newReconciler(t, live)

	stale := live.DeepCopy()
	stale.SetUID("old-incarnation")
	if err := r.removeProxyCondition(context.Background(), stale); err != nil {
		t.Fatalf("removeProxyCondition(stale): %v", err)
	}
	if !conditionTypes(t, r.Client, live)[ConsumerPortalProxyReadyCondition] {
		t.Fatal("a stale snapshot removed the recreated AITenant's condition")
	}

	if err := r.removeProxyCondition(context.Background(), live); err != nil {
		t.Fatalf("removeProxyCondition(live): %v", err)
	}
	if conditionTypes(t, r.Client, live)[ConsumerPortalProxyReadyCondition] {
		t.Fatal("the resolved incarnation's condition was not removed")
	}
}

// TestCacheByObjectScopesProxyInformers verifies the Deployment and Pod
// informers are scoped to the auth proxy's own objects.
func TestCacheByObjectScopesProxyInformers(t *testing.T) {
	byObject := CacheByObject()
	proxyLabels := labels.Set{"app.kubernetes.io/name": AuthProxyName}
	otherLabels := labels.Set{"app.kubernetes.io/name": "something-else"}
	seen := map[string]bool{}
	for object, config := range byObject {
		kind := fmt.Sprintf("%T", object)
		seen[kind] = true
		if config.Label == nil || !config.Label.Matches(proxyLabels) || config.Label.Matches(otherLabels) {
			t.Errorf("%s cache selector %v does not scope to the auth proxy", kind, config.Label)
		}
	}
	for _, kind := range []string{"*v1.Deployment", "*v1.Pod"} {
		if !seen[kind] {
			t.Errorf("no cache scoping for %s", kind)
		}
	}
}
