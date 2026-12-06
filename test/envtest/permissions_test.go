//go:build envtest

package envtest_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const gatewayAPIGroup = "gateway.networking.k8s.io"

// Namespaces whose access is checked. A SubjectAccessReview does not need them to exist.
const (
	// tenantNamespace runs a tenant's external-model ExtProc, which mounts the credential copies.
	tenantNamespace = "permissions-tenant"
	// providerNamespace holds a shared ExternalProvider and the ReferenceGrants authorizing it.
	providerNamespace = "permissions-provider"
)

// testShippedPermissions asks the API server what the shipped ClusterRole lets
// the controller do, so packaged permissions are verified even before a
// reconciler exercises them.
func testShippedPermissions(t *testing.T, c client.Client) {
	t.Helper()
	for _, resource := range []struct{ group, name string }{
		{group: "apps", name: "replicasets"},
		{group: "", name: "pods"},
		{group: "discovery.k8s.io", name: "endpointslices"},
	} {
		// pods are additionally watched by the consumer-portal reconciler's
		// proxy pod watch, which drives the ConsumerPortalProxyReady
		// condition; the rest stay read-only.
		verbs := []string{"get", "list"}
		if resource.name == "pods" {
			verbs = append(verbs, "watch")
		}
		for _, verb := range verbs {
			assertAccess(t, c, true, authv1.ResourceAttributes{
				Namespace: tenantNamespace, Group: resource.group, Resource: resource.name, Verb: verb,
			})
		}
		if resource.name != "pods" {
			assertAccess(t, c, false, authv1.ResourceAttributes{
				Namespace: tenantNamespace, Group: resource.group, Resource: resource.name, Verb: "watch",
			})
		}
	}
	assertAccess(t, c, true, authv1.ResourceAttributes{
		Namespace: tenantNamespace, Resource: "pods/log", Verb: "get",
	})
	// OpenShift sign-in for the consumer portal: the controller may create
	// OAuthClients (RBAC cannot scope create by name), but read, change and
	// delete only the default tenant's portal client, and never list or
	// watch OAuthClients. It only reads the cluster Authentication config.
	const portalOAuthClient = "maas-consumer-portal-models-as-a-service"
	assertAccess(t, c, true, authv1.ResourceAttributes{
		Group: "oauth.openshift.io", Resource: "oauthclients", Verb: "create",
	})
	for _, verb := range []string{"get", "update", "patch", "delete"} {
		assertAccess(t, c, true, authv1.ResourceAttributes{
			Group: "oauth.openshift.io", Resource: "oauthclients", Name: portalOAuthClient, Verb: verb,
		})
		assertAccess(t, c, false, authv1.ResourceAttributes{
			Group: "oauth.openshift.io", Resource: "oauthclients", Name: "openshift-console", Verb: verb,
		})
	}
	for _, verb := range []string{"list", "watch", "deletecollection"} {
		assertAccess(t, c, false, authv1.ResourceAttributes{
			Group: "oauth.openshift.io", Resource: "oauthclients", Verb: verb,
		})
	}
	for _, verb := range []string{"get", "list", "watch"} {
		assertAccess(t, c, true, authv1.ResourceAttributes{
			Group: "config.openshift.io", Resource: "authentications", Verb: verb,
		})
	}
	for _, verb := range []string{"update", "patch", "delete", "create"} {
		assertAccess(t, c, false, authv1.ResourceAttributes{
			Group: "config.openshift.io", Resource: "authentications", Verb: verb,
		})
	}
	// The consumer-portal reconciler patches exactly one condition type on
	// the AITenant status subresource; every other verb on that subresource
	// stays denied, and the main resource stays read-only.
	assertAccess(t, c, true, authv1.ResourceAttributes{
		Group: "maas.opendatahub.io", Resource: "aitenants/status", Verb: "patch",
	})
	for _, verb := range []string{"get", "update", "delete", "create"} {
		assertAccess(t, c, false, authv1.ResourceAttributes{
			Group: "maas.opendatahub.io", Resource: "aitenants/status", Verb: verb,
		})
	}
	for _, verb := range []string{"update", "patch", "delete"} {
		assertAccess(t, c, false, authv1.ResourceAttributes{
			Group: "maas.opendatahub.io", Resource: "aitenants", Verb: verb,
		})
	}
	// Controller-owned credential copies are applied and deleted in tenant namespaces.
	for _, verb := range []string{"create", "patch", "delete"} {
		assertAccess(t, c, true, authv1.ResourceAttributes{
			Namespace: tenantNamespace, Resource: "secrets", Verb: verb,
		})
	}
	for _, verb := range []string{"get", "list", "watch"} {
		// ReferenceGrants in the provider namespace authorize cross-namespace
		// ExternalProvider references; the manager cache watches all namespaces.
		for _, namespace := range []string{providerNamespace, metav1.NamespaceAll} {
			assertAccess(t, c, true, authv1.ResourceAttributes{
				Namespace: namespace, Group: gatewayAPIGroup, Resource: "referencegrants", Verb: verb,
			})
		}
		// The tenant reconciler checks that the AITenant's Gateway exists.
		assertAccess(t, c, true, authv1.ResourceAttributes{
			Namespace: gatewayNamespace, Group: gatewayAPIGroup, Resource: "gateways", Verb: verb,
		})
		// AIGuardrail allowedConsumers Selector mode reads Namespace labels as an
		// authorization input (via APIReader, not the informer cache).
		assertAccess(t, c, true, authv1.ResourceAttributes{
			Resource: "namespaces", Verb: verb,
		})
	}
}

// assertAccess also requires an error-free evaluation, so a failed check is
// never mistaken for a denial.
func assertAccess(t *testing.T, c client.Client, want bool, attributes authv1.ResourceAttributes) {
	t.Helper()
	review := &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{
		User:               controllerIdentity.Name,
		Groups:             controllerIdentity.Groups,
		ResourceAttributes: &attributes,
	}}
	require.NoError(t, c.Create(t.Context(), review))
	request := fmt.Sprintf("%s %s.%s in namespace %q",
		attributes.Verb, attributes.Resource, attributes.Group, attributes.Namespace)
	assert.Empty(t, review.Status.EvaluationError, request)
	assert.Equal(t, want, review.Status.Allowed, "%s: %s", request, review.Status.Reason)
}
