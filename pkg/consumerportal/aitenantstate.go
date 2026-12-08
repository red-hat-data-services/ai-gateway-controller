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
	"fmt"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// ReasonAITenantFailed is the ConsumerPortalProxyReady reason while the
// default AITenant is Failed: the portal keeps serving its last configuration
// (it is not torn down), and this reason tells the admin why it may not work.
const ReasonAITenantFailed = "AITenantFailed"

// tenantState classifies the default AITenant for the consumer portal.
type tenantState int

const (
	// tenantUnresolvable: the MaasTenantConfig does not name its AITenant yet.
	tenantUnresolvable tenantState = iota
	// tenantMissing: the named AITenant no longer exists (confirmed live).
	tenantMissing
	// tenantTerminating: the AITenant is being deleted.
	tenantTerminating
	// tenantPending: maas-controller has not reconciled the current spec yet.
	tenantPending
	// tenantFailed: maas-controller could not finish reconciling the tenant.
	tenantFailed
	// tenantReady: current status, not Failed (tenant.DeployReady).
	tenantReady
)

// classifyAITenant resolves the MaasTenantConfig's owning AITenant and
// classifies it. A cached NotFound is confirmed with a live read before the
// AITenant counts as missing, so informer lag can never trigger a teardown.
func (r *Reconciler) classifyAITenant(ctx context.Context, mtc *unstructured.Unstructured) (*unstructured.Unstructured, tenantState, error) {
	name, namespace, ok := tenant.OwningAITenantRef(mtc)
	if !ok {
		return nil, tenantUnresolvable, nil
	}
	aitenant, err := r.resolveOwnedAITenant(ctx, mtc)
	if err != nil {
		return nil, tenantPending, err
	}
	if aitenant == nil {
		live := tenant.NewAITenant()
		if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, tenantMissing, nil
			}
			return nil, tenantPending, fmt.Errorf("get owning AITenant %s/%s: %w", namespace, name, err)
		}
		// The cache has not caught up with an AITenant that exists: wait.
		return nil, tenantPending, nil
	}
	switch {
	case !aitenant.GetDeletionTimestamp().IsZero():
		return aitenant, tenantTerminating, nil
	case !tenant.StatusIsCurrent(aitenant):
		return aitenant, tenantPending, nil
	case tenant.IsFailed(aitenant):
		return aitenant, tenantFailed, nil
	default:
		return aitenant, tenantReady, nil
	}
}

// handleTenantNotReady acts on a default AITenant that is not ready:
//
//   - missing or terminating: tear the portal down (routes, proxy, OAuthClient,
//     credentials) and release the finalizer;
//   - Failed: freeze. maas-controller keeps a Failed tenant's existing
//     resources running, so the portal keeps serving its last configuration,
//     applies nothing new (on GatewayClaimFailed the status.gatewayRef points at
//     a gateway this tenant does not own, so nothing may be rendered from it),
//     and reports AITenantFailed. An explicit consumerPortal.enabled=false still
//     tears it down;
//   - unresolvable or pending: wait and retry, as before.
func (r *Reconciler) handleTenantNotReady(ctx context.Context, log logr.Logger, mtc *unstructured.Unstructured,
	infraNamespace string, aitenant *unstructured.Unstructured, state tenantState) (ctrl.Result, error) {
	switch state {
	case tenantMissing:
		log.Info("the default AITenant no longer exists; removing the consumer portal")
		return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, nil)
	case tenantTerminating:
		log.Info("the default AITenant is being deleted; removing the consumer portal")
		return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, aitenant)
	case tenantFailed:
		if !PortalEnabled(aitenant) {
			log.Info("consumer portal is disabled on the Failed default AITenant; removing the auth proxy")
			return ctrl.Result{}, r.disable(ctx, mtc, infraNamespace, aitenant)
		}
		if controllerutil.ContainsFinalizer(mtc, CleanupFinalizer) {
			message := aitenantFailedMessage(aitenant)
			log.Info("the default AITenant is Failed; the consumer portal keeps serving its last configuration", "detail", message)
			if err := r.setProxyCondition(ctx, aitenant, conditionFalse, ReasonAITenantFailed, message, aitenant.GetGeneration()); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			log.Info("the default AITenant is Failed and no consumer portal was deployed; will retry")
		}
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	default:
		log.Info("default AITenant is not ready yet; will retry")
		return ctrl.Result{RequeueAfter: constants.NotReadyRequeueInterval}, nil
	}
}

// aitenantFailedMessage names the Failed AITenant, carries its own Ready
// reason and message (credential-redacted and truncated), and says what the
// portal does meanwhile.
func aitenantFailedMessage(aitenant *unstructured.Unstructured) string {
	reason, message := readyCondition(aitenant)
	detail := reason
	if message != "" {
		if detail != "" {
			detail += ": "
		}
		detail += message
	}
	prefix := fmt.Sprintf("AITenant %s/%s is Failed", aitenant.GetNamespace(), aitenant.GetName())
	if detail != "" {
		detail = redactCredentials(detail)
		if runes := []rune(detail); len(runes) > maxProxyDetailLen {
			detail = string(runes[:maxProxyDetailLen-1]) + "…"
		}
		prefix += " (" + detail + ")"
	}
	return prefix + "; the consumer portal keeps serving its last configuration but may not work until the tenant recovers"
}

// readyCondition returns the reason and message of the AITenant's Ready
// condition, which maas-controller sets on every phase transition.
func readyCondition(aitenant *unstructured.Unstructured) (reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	for _, entry := range conditions {
		condition, ok := entry.(map[string]any)
		if !ok || condition["type"] != tenant.AITenantConditionReady {
			continue
		}
		reason, _ = condition["reason"].(string)
		message, _ = condition["message"].(string)
		return reason, message
	}
	return "", ""
}
