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
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

// PortalPath is the public path of the consumer portal on the Gateway.
const PortalPath = "/maas-portal/"

// PortalURL is the public consumer portal URL for a Gateway hostname.
func PortalURL(hostname string) string {
	return "https://" + hostname + PortalPath
}

// setPortalStatus publishes where the portal is served and how users sign in
// as AITenant status.consumerPortal.{url,authMode}, so the dashboard and other
// components can link to it without guessing the Gateway host. It only writes
// when the content changed, and only for the AITenant generation the mode was
// assessed from (like the ConsumerPortalProxyReady condition), so a stale
// assessment never lands on a newer spec. On an AITenant CRD without the field
// the API server prunes it and the write is a no-op.
func (r *Reconciler) setPortalStatus(ctx context.Context, aitenant *unstructured.Unstructured, url string, mode Mode) error {
	want := map[string]any{"url": url, "authMode": string(mode)}
	return r.patchPortalStatus(ctx, aitenant, want)
}

// removePortalStatus clears status.consumerPortal when the portal is not
// served, so the AITenant never advertises a dead link.
func (r *Reconciler) removePortalStatus(ctx context.Context, aitenant *unstructured.Unstructured) error {
	if aitenant == nil {
		return nil
	}
	return r.patchPortalStatus(ctx, aitenant, nil)
}

// clearOrphanedPortalStatus removes the portal status and condition from the
// default AITenant whose MaasTenantConfig (in configNamespace) no longer
// exists. Teardown releases the finalizer even when its status cleanup fails,
// so without this a deleted MaasTenantConfig could leave the AITenant
// advertising a removed portal.
func (r *Reconciler) clearOrphanedPortalStatus(ctx context.Context, configNamespace string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(tenant.AITenantGVK.GroupVersion().WithKind(tenant.AITenantGVK.Kind + "List"))
	if err := r.Client.List(ctx, list); err != nil {
		return fmt.Errorf("list AITenants: %w", err)
	}
	for i := range list.Items {
		aitenant := &list.Items[i]
		if aitenant.GetName() != tenant.DefaultAITenantName {
			continue
		}
		if namespace, ok := tenant.ConfigNamespace(aitenant); !ok || namespace != configNamespace {
			continue
		}
		if err := r.removePortalStatus(ctx, aitenant); err != nil {
			return err
		}
		if err := r.removeProxyCondition(ctx, aitenant); err != nil {
			return err
		}
	}
	return nil
}

func (r *Reconciler) patchPortalStatus(ctx context.Context, aitenant *unstructured.Unstructured, want map[string]any) error {
	return retry.OnError(retry.DefaultBackoff, apierrors.IsConflict, func() error {
		live := tenant.NewAITenant()
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(aitenant), live); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("get AITenant %s: %w", client.ObjectKeyFromObject(aitenant), err)
		}
		if live.GetUID() != aitenant.GetUID() {
			// Deleted and recreated at the same key: the new incarnation's
			// status is its own.
			return nil
		}
		if want != nil && live.GetGeneration() != aitenant.GetGeneration() {
			// The spec changed after this reconcile read it (for example an
			// OIDC issuer was added): the generation change already queued a
			// reconcile that publishes the right mode. Removals are not fenced:
			// clearing a dead link is always safe.
			return nil
		}
		current, found, _ := unstructured.NestedMap(live.Object, "status", "consumerPortal")
		if want == nil && !found {
			return nil
		}
		if want != nil && found && reflect.DeepEqual(current, want) {
			return nil
		}
		base := live.DeepCopy()
		if want == nil {
			unstructured.RemoveNestedField(live.Object, "status", "consumerPortal")
		} else if err := unstructured.SetNestedMap(live.Object, want, "status", "consumerPortal"); err != nil {
			return err
		}
		// Optimistic lock, as for the condition: a concurrent status write by
		// maas-controller conflicts and is retried on a fresh read instead of
		// being overwritten.
		return r.Client.Status().Patch(ctx, live, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}
