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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discv1 "k8s.io/api/discovery/v1"
	netwv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

const (
	testTenantNamespace  = "models-as-a-service"
	testInfraNamespace   = "redhat-ai-gateway-infra"
	testAITenantNS       = "ai-tenants"
	testGatewayName      = "maas-default-gateway"
	testGatewayNamespace = "openshift-ingress"
	testHostname         = "maas.apps.example.com"
	testIssuer           = "https://keycloak.apps.example.com/realms/tenant-a"
	testManifestPath     = "../../config/manifests/consumer-portal/base"
)

func testScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = discv1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = netwv1.AddToScheme(scheme)
	for _, gvk := range []struct{ group, version, kind string }{
		{tenant.MaasTenantConfigGVK.Group, tenant.MaasTenantConfigGVK.Version, tenant.MaasTenantConfigGVK.Kind},
		{tenant.AITenantGVK.Group, tenant.AITenantGVK.Version, tenant.AITenantGVK.Kind},
		{gvkGateway.Group, gvkGateway.Version, gvkGateway.Kind},
		{gvkOpenShiftRoute.Group, gvkOpenShiftRoute.Version, gvkOpenShiftRoute.Kind},
		{gvkHTTPRoute.Group, gvkHTTPRoute.Version, gvkHTTPRoute.Kind},
		{gvkReferenceGrant.Group, gvkReferenceGrant.Version, gvkReferenceGrant.Kind},
		{gvkAuthPolicy.Group, gvkAuthPolicy.Version, gvkAuthPolicy.Kind},
		{gvkDestinationRule.Group, gvkDestinationRule.Version, gvkDestinationRule.Kind},
		{gvkOAuthClient.Group, gvkOAuthClient.Version, gvkOAuthClient.Kind},
		{gvkClusterAuthentication.Group, gvkClusterAuthentication.Version, gvkClusterAuthentication.Kind},
	} {
		gv := tenant.AITenantGVK.GroupVersion()
		gv.Group, gv.Version = gvk.group, gvk.version
		scheme.AddKnownTypeWithName(gv.WithKind(gvk.kind), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gv.WithKind(gvk.kind+"List"), &unstructured.UnstructuredList{})
	}
	return scheme
}

func newMTC(tenantName, infraNamespace string) *unstructured.Unstructured {
	u := tenant.NewMaasTenantConfig()
	u.SetName(tenant.MaasTenantConfigInstanceName)
	u.SetNamespace(testTenantNamespace)
	u.SetLabels(map[string]string{
		tenant.LabelManagedByAITenant: "true",
		tenant.LabelTenantName:        tenantName,
	})
	u.SetAnnotations(map[string]string{
		tenant.AnnotationAITenantName:      tenantName,
		tenant.AnnotationAITenantNamespace: testAITenantNS,
	})
	if infraNamespace != "" {
		u.Object["status"] = map[string]any{"infraNamespace": infraNamespace}
	}
	return u
}

type aitenantOpts struct {
	noClientID     bool
	notReady       bool
	issuer         string
	portalDisabled bool
}

func newAITenant(opts aitenantOpts) *unstructured.Unstructured {
	u := tenant.NewAITenant()
	u.SetName(tenant.DefaultAITenantName)
	u.SetNamespace(testAITenantNS)
	phase, ready := tenant.AITenantPhaseActive, "True"
	if opts.notReady {
		phase, ready = tenant.AITenantPhaseFailed, "False"
	}
	spec := map[string]any{}
	if opts.issuer != "" {
		oidc := map[string]any{"issuerUrl": opts.issuer}
		if !opts.noClientID {
			oidc["clientId"] = "test-client"
		}
		spec["oidc"] = oidc
	}
	if opts.portalDisabled {
		spec["consumerPortal"] = map[string]any{"enabled": false}
	}
	u.Object["spec"] = spec
	u.Object["status"] = map[string]any{
		"phase":           phase,
		"tenantNamespace": testTenantNamespace,
		"gatewayRef":      map[string]any{"name": testGatewayName, "namespace": testGatewayNamespace},
		"conditions": []any{map[string]any{
			"type":               tenant.AITenantConditionReady,
			"status":             ready,
			"observedGeneration": u.GetGeneration(),
		}},
	}
	return u
}

func newGateway(listeners ...map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkGateway)
	u.SetName(testGatewayName)
	u.SetNamespace(testGatewayNamespace)
	items := make([]any, 0, len(listeners))
	for _, l := range listeners {
		items = append(items, l)
	}
	u.Object["spec"] = map[string]any{"listeners": items}
	return u
}

func httpsListener(hostname string) map[string]any {
	return map[string]any{"name": "https", "protocol": "HTTPS", "port": int64(443), "hostname": hostname}
}

func httpsListenerNamed(name, hostname string) map[string]any {
	return map[string]any{"name": name, "protocol": "HTTPS", "port": int64(443), "hostname": hostname}
}

// newGatewayRoute builds a TLS-secured, path-unrestricted OpenShift Route
// that fronts the Gateway in the ClusterIP + Route pattern, where the
// Gateway listener has no hostname.
func newGatewayRoute(name, host, backendService string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkOpenShiftRoute)
	u.SetName(name)
	u.SetNamespace(testGatewayNamespace)
	u.Object["spec"] = map[string]any{
		"host": host,
		"to": map[string]any{
			"kind": "Service", "name": backendService, "weight": int64(100),
		},
		"port": map[string]any{"targetPort": int64(8443)},
		"tls":  map[string]any{"termination": "reencrypt"},
	}
	u.Object["status"] = map[string]any{"ingress": []any{map[string]any{
		"host": host,
		"conditions": []any{map[string]any{
			"type": "Admitted", "status": "True",
		}},
	}}}
	return u
}

// withStatusAddresses sets Hostname-type status addresses on a Gateway.
func withStatusAddresses(gateway *unstructured.Unstructured, values ...string) *unstructured.Unstructured {
	addresses := make([]any, 0, len(values))
	for _, value := range values {
		addresses = append(addresses, map[string]any{"type": "Hostname", "value": value})
	}
	gateway.Object["status"] = map[string]any{"addresses": addresses}
	return gateway
}

// newGatewayDataService builds the Gateway's data-plane Service, identified
// by the gateway-name selector its pods carry.
func newGatewayDataService(name, gatewayName string) *corev1.Service {
	return newGatewayDataServicePort(name, gatewayName, 443, 8443)
}

func newGatewayDataServicePort(name, gatewayName string, port, targetPort int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testGatewayNamespace},
		Spec: corev1.ServiceSpec{Selector: map[string]string{
			"gateway.networking.k8s.io/gateway-name": gatewayName,
		}, Ports: []corev1.ServicePort{{
			Name:       "https",
			Port:       port,
			TargetPort: intstr.FromInt32(targetPort),
		}},
		},
	}
}

func newGatewayEndpointSlice(service *corev1.Service) *discv1.EndpointSlice {
	endpointPort := int32(8443)
	portName := ""
	if len(service.Spec.Ports) == 1 {
		portName = service.Spec.Ports[0].Name
		if service.Spec.Ports[0].TargetPort.Type == intstr.Int {
			endpointPort = service.Spec.Ports[0].TargetPort.IntVal
		}
	}
	return &discv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      service.Name + "-endpoints",
			Namespace: service.Namespace,
			Labels:    map[string]string{"kubernetes.io/service-name": service.Name},
		},
		Ports: []discv1.EndpointPort{{
			Name: &portName,
			Port: &endpointPort,
		}},
	}
}

// insecureRoute builds a Route without spec.tls, which serves plain HTTP and
// cannot carry the https:// OIDC callback.
func insecureRoute(name, host, backendService string) *unstructured.Unstructured {
	route := newGatewayRoute(name, host, backendService)
	unstructured.RemoveNestedField(route.Object, "spec", "tls")
	return route
}

// subpathRoute builds a Route restricted to /api, which does not forward the
// portal's /maas-portal and /oauth2 paths.
func subpathRoute(name, host, backendService string) *unstructured.Unstructured {
	route := newGatewayRoute(name, host, backendService)
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["path"] = "/api"
	}
	return route
}

func unadmittedRoute(name, host, backendService string) *unstructured.Unstructured {
	route := newGatewayRoute(name, host, backendService)
	if status, ok := route.Object["status"].(map[string]any); ok {
		status["ingress"] = []any{map[string]any{
			"host": host,
			"conditions": []any{map[string]any{
				"type": "Admitted", "status": "False",
			}},
		}}
	}
	return route
}

func routeWithoutAdmission(name, host, backendService string) *unstructured.Unstructured {
	route := newGatewayRoute(name, host, backendService)
	unstructured.RemoveNestedField(route.Object, "status")
	return route
}

func edgeTerminationRoute(name, host, backendService string) *unstructured.Unstructured {
	route := newGatewayRoute(name, host, backendService)
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["tls"] = map[string]any{"termination": "edge"}
	}
	return route
}

func routeWithAlternateBackend(route *unstructured.Unstructured, backendService string, weight int64) *unstructured.Unstructured {
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["alternateBackends"] = []any{map[string]any{
			"kind": "Service", "name": backendService, "weight": weight,
		}}
	}
	return route
}

func routeWithTargetPort(route *unstructured.Unstructured, targetPort int64) *unstructured.Unstructured {
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["port"] = map[string]any{"targetPort": targetPort}
	}
	return route
}

func routeWithoutTargetPort(route *unstructured.Unstructured) *unstructured.Unstructured {
	unstructured.RemoveNestedField(route.Object, "spec", "port")
	return route
}

func routeWithAdmittedHosts(route *unstructured.Unstructured, hosts ...string) *unstructured.Unstructured {
	ingresses := make([]any, 0, len(hosts))
	for _, host := range hosts {
		ingresses = append(ingresses, map[string]any{
			"host": host,
			"conditions": []any{map[string]any{
				"type": "Admitted", "status": "True",
			}},
		})
	}
	route.Object["status"] = map[string]any{"ingress": ingresses}
	return route
}

func gatewayEndpointSliceWithPort(service *corev1.Service, port int32) *discv1.EndpointSlice {
	slice := newGatewayEndpointSlice(service)
	slice.Name = fmt.Sprintf("%s-port-%d", service.Name, port)
	slice.Ports[0].Port = &port
	return slice
}

func adminCredentialsSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: CredentialsSecretName, Namespace: testInfraNamespace}}
}

func dashboardService() *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: PortalServiceName, Namespace: DefaultDashboardNamespace,
	}}
}

func newConsumerPortalObject(gvk schema.GroupVersionKind, name, namespace string, managed bool) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gvk)
	object.SetName(name)
	object.SetNamespace(namespace)
	labels := map[string]string{"app.kubernetes.io/part-of": "maas-consumer-portal"}
	if managed {
		labels[tenant.LabelManagedBy] = tenant.ManagedByAIGatewayController
		labels[LabelPortalInstance] = testInfraNamespace
	}
	object.SetLabels(labels)
	return object
}

func managedProxyDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      AuthProxyName,
		Namespace: testInfraNamespace,
		Labels:    map[string]string{tenant.LabelManagedBy: tenant.ManagedByAIGatewayController},
	}}
}

// recorder records which kinds were applied, read, and deleted while letting
// the fake client persist every operation.
type recorder struct {
	mu      sync.Mutex
	objects map[string]*unstructured.Unstructured
	// byKey holds every applied object as Kind/namespace/name; the fake
	// client does not persist applies to existing objects, so assertions on
	// what a reconcile rendered read from here.
	byKey   map[string]*unstructured.Unstructured
	applied []string
	gets    []string
	deleted []string
}

func setRouteReady(route *unstructured.Unstructured) {
	setRouteConditions(route, true, true)
}

func setRouteConditions(route *unstructured.Unstructured, accepted, resolved bool) {
	status := func(value bool) string {
		if value {
			return "True"
		}
		return "False"
	}
	route.Object["status"] = map[string]any{"parents": []any{map[string]any{
		"conditions": []any{
			map[string]any{"type": "Accepted", "status": status(accepted)},
			map[string]any{"type": "ResolvedRefs", "status": status(resolved)},
		},
	}}}
}

func (r *recorder) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.ApplyPatchType {
				r.mu.Lock()
				r.applied = append(r.applied, obj.GetObjectKind().GroupVersionKind().Kind+"/"+obj.GetNamespace()+"/"+obj.GetName())
				if u, ok := obj.(*unstructured.Unstructured); ok {
					if r.objects == nil {
						r.objects = map[string]*unstructured.Unstructured{}
					}
					r.objects[u.GetKind()] = u.DeepCopy()
					if r.byKey == nil {
						r.byKey = map[string]*unstructured.Unstructured{}
					}
					r.byKey[u.GetKind()+"/"+u.GetNamespace()+"/"+u.GetName()] = u.DeepCopy()
				}
				r.mu.Unlock()
				existing, ok := obj.DeepCopyObject().(client.Object)
				if !ok {
					return fmt.Errorf("applied object %T is not a client object", obj)
				}
				err := c.Get(ctx, client.ObjectKeyFromObject(obj), existing)
				if apierrors.IsNotFound(err) {
					if route, ok := obj.(*unstructured.Unstructured); ok && route.GetKind() == "HTTPRoute" {
						setRouteReady(route)
					}
					return c.Create(ctx, obj)
				}
				if err != nil {
					return err
				}
				return nil
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			r.mu.Lock()
			r.gets = append(r.gets, obj.GetObjectKind().GroupVersionKind().Kind)
			r.mu.Unlock()
			return c.Get(ctx, key, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			r.mu.Lock()
			r.deleted = append(r.deleted, obj.GetObjectKind().GroupVersionKind().Kind)
			r.mu.Unlock()
			return c.Delete(ctx, obj, opts...)
		},
	}
}

func newReconciler(t *testing.T, objects ...client.Object) (*Reconciler, *recorder) {
	t.Helper()
	return newReconcilerWithEndpointSlices(t, true, objects...)
}

func newReconcilerWithEndpointSlices(
	t *testing.T,
	injectEndpointSlices bool,
	objects ...client.Object,
) (*Reconciler, *recorder) {
	t.Helper()
	rec := &recorder{}
	if injectEndpointSlices {
		for _, object := range objects {
			service, ok := object.(*corev1.Service)
			if !ok || service.Spec.Selector[gatewayNameLabel] == "" {
				continue
			}
			objects = append(objects, newGatewayEndpointSlice(service))
		}
	}
	aitenantStatus := &unstructured.Unstructured{}
	aitenantStatus.SetGroupVersionKind(tenant.AITenantGVK)
	c := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(objects...).
		WithInterceptorFuncs(rec.funcs()).
		WithStatusSubresource(aitenantStatus).
		Build()
	return &Reconciler{
		Client:         c,
		APIReader:      c,
		Log:            logr.Discard(),
		ManifestPath:   testManifestPath,
		Image:          "quay.io/example/kube-auth-proxy:test",
		ResyncInterval: 5 * time.Minute,
	}, rec
}

// newReconcilerWithOverrides is newReconciler with interceptor functions
// replaced (for example to fail a status patch); unset fields keep the
// recorder's behavior.
func newReconcilerWithOverrides(t *testing.T, override func(*interceptor.Funcs), objects ...client.Object) (*Reconciler, *recorder) {
	t.Helper()
	rec := &recorder{}
	funcs := rec.funcs()
	override(&funcs)
	aitenantStatus := &unstructured.Unstructured{}
	aitenantStatus.SetGroupVersionKind(tenant.AITenantGVK)
	c := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(objects...).
		WithInterceptorFuncs(funcs).
		WithStatusSubresource(aitenantStatus).
		Build()
	return &Reconciler{
		Client:                c,
		APIReader:             c,
		Log:                   logr.Discard(),
		ManifestPath:          testManifestPath,
		OpenShiftManifestPath: testOpenShiftManifestPath,
		Image:                 "quay.io/example/kube-auth-proxy:test",
		ResyncInterval:        5 * time.Minute,
	}, rec
}

func newReconcilerWithRouteListError(t *testing.T, listErr error) *Reconciler {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, client client.WithWatch, object client.ObjectList, opts ...client.ListOption) error {
			if list, ok := object.(*unstructured.UnstructuredList); ok && list.GetKind() == gvkOpenShiftRouteList.Kind {
				return listErr
			}
			return client.List(ctx, object, opts...)
		},
	}).Build()
	return &Reconciler{
		Client:         c,
		APIReader:      c,
		Log:            logr.Discard(),
		ManifestPath:   testManifestPath,
		Image:          "quay.io/example/kube-auth-proxy:test",
		ResyncInterval: 5 * time.Minute,
	}
}

func reconcileMTC(t *testing.T, r *Reconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName,
	}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func getMTC(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	mtc := tenant.NewMaasTenantConfig()
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName}, mtc); err != nil {
		t.Fatalf("get MaasTenantConfig: %v", err)
	}
	return mtc
}

func TestReconcileAppliesAuthProxyForDefaultTenant(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
	)

	res := reconcileMTC(t, r)

	if res.RequeueAfter != r.ResyncInterval {
		t.Errorf("RequeueAfter = %v, want resync interval %v", res.RequeueAfter, r.ResyncInterval)
	}
	sort.Strings(rec.applied)
	want := []string{
		"AuthPolicy/" + testInfraNamespace + "/maas-consumer-portal-oauth2-anonymous",
		"AuthPolicy/" + testInfraNamespace + "/maas-consumer-portal-session",
		"Deployment/" + testInfraNamespace + "/" + AuthProxyName,
		"DestinationRule/" + testGatewayNamespace + "/maas-consumer-portal-auth-proxy-backend-tls",
		"DestinationRule/" + testGatewayNamespace + "/maas-consumer-portal-backend-tls",
		"EnvoyFilter/" + testGatewayNamespace + "/maas-consumer-portal-extproc-bypass",
		"HTTPRoute/" + testInfraNamespace + "/" + PortalRouteName,
		"HTTPRoute/" + testInfraNamespace + "/" + OAuthRouteName,
		"NetworkPolicy/" + testInfraNamespace + "/" + AuthProxyName,
		"ReferenceGrant/" + DefaultDashboardNamespace + "/maas-consumer-portal",
		"Service/" + testInfraNamespace + "/" + AuthProxyName,
		"ServiceAccount/" + testInfraNamespace + "/" + AuthProxyName,
	}
	if len(rec.applied) != len(want) {
		t.Fatalf("applied = %v, want %v", rec.applied, want)
	}
	for i := range want {
		if rec.applied[i] != want[i] {
			t.Errorf("applied[%d] = %q, want %q", i, rec.applied[i], want[i])
		}
	}
	if !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("cleanup finalizer was not added to the MaasTenantConfig")
	}
	for _, kind := range rec.gets {
		if kind == "GatewayConfig" {
			t.Error("reconciler read a GatewayConfig; the auth proxy must not depend on it")
		}
	}
}

// In the recommended ClusterIP + OpenShift Route gateway pattern the Gateway
// listener carries no hostname; the concrete external hostname is published
// on the maas-gateway-route Route, and the portal must use it.
func TestReconcileUsesGatewayRouteHostWithoutListenerHostname(t *testing.T) {
	gateway := newGateway(httpsListener(""))
	// The ClusterIP Gateway publishes its internal service name in status
	// addresses; it must be skipped so the Route host is used.
	withStatusAddresses(gateway, testGatewayName+"-openshift-default."+testGatewayNamespace+".svc.cluster.local")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		gateway,
		newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// A LoadBalancer Gateway whose operator left the listener hostname unset
// publishes its external hostname in status addresses; the portal must use
// it without requiring the Route.
func TestReconcileUsesGatewayStatusAddressWithoutListenerHostname(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		withStatusAddresses(newGateway(httpsListener("")), testHostname),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// Routes are discovered by backend identity, not by name: a Route with any
// name fronts the Gateway when its backend Service carries the gateway-name
// label.
func TestReconcileDiscoversDifferentlyNamedGatewayRoute(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		newGatewayRoute("customer-named-portal-route", testHostname, testGatewayName+"-openshift-default"),
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// OpenShift may publish the concrete host only in status.ingress after the
// router admits a Route; spec.host can be omitted.
func TestReconcileUsesGatewayRouteStatusHostWithoutSpecHost(t *testing.T) {
	route := newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default")
	unstructured.RemoveNestedField(route.Object, "spec", "host")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		route,
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// OpenShift may split traffic across a primary and alternate Service backends.
// Every backend that can receive traffic must still terminate on the Gateway.
func TestReconcileAcceptsAlternateGatewayServiceBackend(t *testing.T) {
	route := routeWithAlternateBackend(
		newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
		testGatewayName+"-openshift-canary", 50)
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		route,
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		newGatewayDataService(testGatewayName+"-openshift-canary", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// The Route's numeric target is the endpoint port, not the Service's frontend
// port. A named target resolves through the endpoint port name.
func TestReconcileAcceptsNamedRouteTargetPort(t *testing.T) {
	route := newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default")
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["port"] = map[string]any{"targetPort": "https"}
	}
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		route,
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

func TestReconcileRejectsNamedRouteTargetWithoutEndpointSlice(t *testing.T) {
	route := newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default")
	if spec, ok := route.Object["spec"].(map[string]any); ok {
		spec["port"] = map[string]any{"targetPort": "https"}
	}
	r, rec := newReconcilerWithEndpointSlices(t, false,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		route,
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	if res := reconcileMTC(t, r); res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, constants.NotReadyRequeueInterval)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v with no resolved endpoint port", rec.applied)
	}
}

// A named Service targetPort is not itself an endpoint port; the EndpointSlice
// resolves it to the numeric port that a Route may target.
func TestReconcileResolvesNamedServiceTargetThroughEndpointSlice(t *testing.T) {
	service := newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName)
	service.Spec.Ports[0].TargetPort = intstr.FromString("https-container")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		newGatewayRoute(GatewayRouteName, testHostname, service.Name),
		service,
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

func TestReconcileUsesRouteHostMatchingListenerWildcard(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("*.apps.example.com")),
		newGatewayRoute(GatewayRouteName, "maas.apps.example.com", testGatewayName+"-openshift-default"),
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, "maas.apps.example.com")
}

func TestReconcileUsesDiscoveredGatewayListenerName(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListenerNamed("web-secure", testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
	route := rec.objects["HTTPRoute"]
	if route == nil {
		t.Fatal("portal HTTPRoute was not applied")
	}
	parents, _, _ := unstructured.NestedSlice(route.Object, "spec", "parentRefs")
	if len(parents) != 1 {
		t.Fatalf("portal parentRefs = %#v, want one", parents)
	}
	parent, ok := parents[0].(map[string]any)
	if !ok || parent["sectionName"] != "web-secure" {
		t.Errorf("portal parentRef = %#v, want sectionName %q", parent, "web-secure")
	}
}

func TestReconcileSkipsMismatchedConventionalGatewayRoute(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("*.apps.example.com")),
		newGatewayRoute(GatewayRouteName, "evil.example.com", testGatewayName+"-openshift-default"),
		newGatewayRoute("customer-route", "maas.apps.example.com", testGatewayName+"-openshift-default"),
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, "maas.apps.example.com")
}

func TestReconcileUsesMatchingAdmittedRouteIngress(t *testing.T) {
	route := routeWithAdmittedHosts(
		newGatewayRoute(GatewayRouteName, "", testGatewayName+"-openshift-default"),
		"evil.example.com", "maas.apps.example.com")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("*.apps.example.com")),
		route,
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, "maas.apps.example.com")
}

func TestReconcileDeduplicatesDualStackEndpointPorts(t *testing.T) {
	service := newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName)
	route := routeWithoutTargetPort(newGatewayRoute(GatewayRouteName, testHostname, service.Name))
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener("")),
		route,
		service,
		gatewayEndpointSliceWithPort(service, 8443),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

func TestReconcileSkipsMismatchedGatewayStatusAddress(t *testing.T) {
	gateway := withStatusAddresses(
		newGateway(httpsListener("*.apps.example.com")),
		"evil.example.com", "maas.apps.example.com")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		gateway,
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, "maas.apps.example.com")
}

func TestInternalClusterHostnameSupportsCustomClusterDomain(t *testing.T) {
	if !internalClusterHostname("gateway.openshift-ingress.svc.corp.example", "corp.example") {
		t.Error("custom cluster-domain Service hostname was treated as external")
	}
	if internalClusterHostname("maas.apps.example.com.", "corp.example") {
		t.Error("external hostname with a trailing dot was treated as internal")
	}
}

func TestGatewayRouteHostnameHandlesRouteAPIAvailability(t *testing.T) {
	noMatch := &apimeta.NoKindMatchError{
		GroupKind:        schema.GroupKind{Group: "route.openshift.io", Kind: "RouteList"},
		SearchedVersions: []string{"v1"},
	}
	routeResource := schema.GroupResource{Group: "route.openshift.io", Resource: "routes"}
	for name, listErr := range map[string]error{
		"no match":       noMatch,
		"not found":      apierrors.NewNotFound(routeResource, "routes"),
		"forbidden list": apierrors.NewForbidden(routeResource, "routes", nil),
	} {
		t.Run(name, func(t *testing.T) {
			r := newReconcilerWithRouteListError(t, listErr)
			hostname, err := r.gatewayRouteHostname(
				context.Background(), testGatewayNamespace, testGatewayName, 443, "")
			if apierrors.IsForbidden(listErr) {
				if err == nil {
					t.Fatal("expected a Forbidden list error to be preserved")
				}
				return
			}
			if err != nil {
				t.Fatalf("expected unavailable Route API to be skipped, got %v", err)
			}
			if hostname != "" {
				t.Fatalf("hostname = %q, want empty", hostname)
			}
		})
	}
}

// The listener hostname wins over status addresses and the Route.
func TestReconcilePrefersListenerHostnameOverFallbacks(t *testing.T) {
	gateway := withStatusAddresses(newGateway(httpsListener(testHostname)), "other.example.com")
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		gateway,
		newGatewayRoute(GatewayRouteName, "third.example.com", testGatewayName+"-openshift-default"),
		newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
		adminCredentialsSecret(),
		dashboardService(),
	)
	assertPortalAppliedWithHostname(t, r, rec, testHostname)
}

// The portal route sets x-maas-tenant to the AITenant's name and
// x-maas-api-url to the tenant's maas-api URL.
func TestReconcileSetsTenantHeaders(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
	)
	res := reconcileMTC(t, r)
	if res.RequeueAfter != r.ResyncInterval {
		t.Fatalf("RequeueAfter = %v, want resync interval %v", res.RequeueAfter, r.ResyncInterval)
	}
	route := rec.byKey["HTTPRoute/"+testInfraNamespace+"/"+PortalRouteName]
	if route == nil {
		t.Fatal("portal HTTPRoute was not applied")
	}
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	if len(rules) != 2 {
		t.Fatalf("portal route has %d rules, want 2", len(rules))
	}
	prefixRule, ok := rules[1].(map[string]any)
	if !ok {
		t.Fatalf("portal route rule 1 is %T, want map", rules[1])
	}
	values := tenantHeaderValues(prefixRule, "x-maas-tenant")
	if len(values) > 1 {
		t.Errorf("x-maas-tenant set %d times, want once", len(values))
	}
	if len(values) != 1 || values[0] != tenant.DefaultAITenantName {
		t.Errorf("x-maas-tenant = %v, want [%s]", values, tenant.DefaultAITenantName)
	}
	wantURL := "https://" + testHostname + "/maas-api"
	urls := tenantHeaderValues(prefixRule, "x-maas-api-url")
	if len(urls) != 1 || urls[0] != wantURL {
		t.Errorf("x-maas-api-url = %v, want [%s]", urls, wantURL)
	}
}

// assertPortalAppliedWithHostname reconciles once and asserts the portal was
// applied using the given external hostname.
func assertPortalAppliedWithHostname(t *testing.T, r *Reconciler, rec *recorder, hostname string) {
	t.Helper()

	res := reconcileMTC(t, r)
	if res.RequeueAfter != r.ResyncInterval {
		t.Fatalf("RequeueAfter = %v, want resync interval %v (applied=%v)", res.RequeueAfter, r.ResyncInterval, rec.applied)
	}

	route := rec.objects["HTTPRoute"]
	if route == nil {
		t.Fatal("portal HTTPRoute was not applied")
	}
	hostnames, found, err := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
	if found || err != nil || len(hostnames) != 0 {
		t.Errorf("portal HTTPRoute hostnames = %v (found=%t, err=%v), want none", hostnames, found, err)
	}

	deployment := rec.objects["Deployment"]
	if deployment == nil {
		t.Fatal("auth proxy Deployment was not applied")
	}
	containers, found, err := unstructured.NestedSlice(deployment.Object,
		"spec", "template", "spec", "containers")
	if !found || err != nil || len(containers) == 0 {
		t.Fatalf("read proxy containers: found=%t err=%v count=%d", found, err, len(containers))
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Fatalf("proxy container has type %T, want map[string]any", containers[0])
	}
	args, _ := container["args"].([]any)
	redirectURL, cookieDomain := "", ""
	for _, entry := range args {
		arg, ok := entry.(string)
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(arg, "--redirect-url="):
			redirectURL = strings.TrimPrefix(arg, "--redirect-url=")
		case strings.HasPrefix(arg, "--cookie-domain="):
			cookieDomain = strings.TrimPrefix(arg, "--cookie-domain=")
		}
	}
	if want := "https://" + hostname + "/oauth2/callback"; redirectURL != want {
		t.Errorf("redirect-url = %q, want %q", redirectURL, want)
	}
	if cookieDomain != hostname {
		t.Errorf("cookie-domain = %q, want %q", cookieDomain, hostname)
	}
}

func TestReconcileWaitsForCredentialsSecret(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		dashboardService(),
	)

	res := reconcileMTC(t, r)

	if res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, constants.NotReadyRequeueInterval)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v without a credentials Secret", rec.applied)
	}
	if !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("cleanup finalizer was not added while credentials were pending")
	}
}

func TestRefreshIntervalFallsBackAtCookieLifetime(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	for _, value := range []string{"6h", "7h", "590h"} {
		_ = unstructured.SetNestedField(aitenant.Object, value, "spec", "oidc", "refreshInterval")
		if got := RefreshInterval(aitenant); got != DefaultRefreshInterval {
			t.Errorf("RefreshInterval(%q) = %v, want %v", value, got, DefaultRefreshInterval)
		}
	}
	// A longer cookieExpire admits refresh intervals above the default lifetime.
	_ = unstructured.SetNestedField(aitenant.Object, "2h", "spec", "oidc", "refreshInterval")
	_ = unstructured.SetNestedField(aitenant.Object, "4h", "spec", "oidc", "cookieExpire")
	if got := RefreshInterval(aitenant); got != 2*time.Hour {
		t.Errorf("RefreshInterval with cookieExpire=4h = %v, want 2h", got)
	}
	// A refresh interval at or above the configured cookieExpire falls back.
	_ = unstructured.SetNestedField(aitenant.Object, "4h", "spec", "oidc", "refreshInterval")
	if got := RefreshInterval(aitenant); got != DefaultRefreshInterval {
		t.Errorf("RefreshInterval at cookieExpire = %v, want %v", got, DefaultRefreshInterval)
	}
}

func TestRefreshIntervalClampedBelowShortCookieExpire(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	// A cookieExpire at or below the default refresh interval would stop the
	// auth proxy from starting; the fallback must clamp below it.
	_ = unstructured.SetNestedField(aitenant.Object, "2m", "spec", "oidc", "cookieExpire")
	if got := RefreshInterval(aitenant); got >= 2*time.Minute {
		t.Errorf("RefreshInterval with cookieExpire=2m = %v, want < 2m", got)
	}
	_ = unstructured.SetNestedField(aitenant.Object, "4m", "spec", "oidc", "cookieExpire")
	if got := RefreshInterval(aitenant); got >= 4*time.Minute {
		t.Errorf("RefreshInterval with cookieExpire=4m = %v, want < 4m", got)
	}
	// An explicit refresh interval below a short cookieExpire is honored.
	_ = unstructured.SetNestedField(aitenant.Object, "1m", "spec", "oidc", "refreshInterval")
	if got := RefreshInterval(aitenant); got != time.Minute {
		t.Errorf("RefreshInterval with cookieExpire=4m, refreshInterval=1m = %v, want 1m", got)
	}
}

func TestCookieExpire(t *testing.T) {
	cases := map[string]time.Duration{
		"":               DefaultCookieExpire,
		"not-a-duration": DefaultCookieExpire,
		"-1h":            DefaultCookieExpire,
		"0s":             DefaultCookieExpire,
		"30m":            30 * time.Minute,
		"168h":           168 * time.Hour,
	}
	for value, want := range cases {
		aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
		if value != "" {
			_ = unstructured.SetNestedField(aitenant.Object, value, "spec", "oidc", "cookieExpire")
		}
		if got := CookieExpire(aitenant); got != want {
			t.Errorf("CookieExpire(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestReconcileWaitsForDashboardService(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
	)

	res := reconcileMTC(t, r)

	if res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, constants.NotReadyRequeueInterval)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v without the dashboard Service", rec.applied)
	}
	if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer added before the dashboard Service existed")
	}
}

// dsci returns a DSCInitialization singleton fixture carrying the given
// applicationsNamespace.
func dsci(applicationsNamespace string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetGroupVersionKind(gvkDSCI)
	object.SetName("default-dsci")
	object.SetNamespace("opendatahub")
	_ = unstructured.SetNestedField(object.Object, applicationsNamespace, "spec", "applicationsNamespace")
	return object
}

func TestDashboardNamespaceFollowsDSCI(t *testing.T) {
	// A DSCI with a non-default applicationsNamespace relocates the Service
	// gate: the dashboard Service in DefaultDashboardNamespace no longer
	// satisfies it.
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		dsci("odh-applications"),
	)
	res := reconcileMTC(t, r)
	if res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want %v (Service only exists in the default namespace)", res.RequeueAfter, constants.NotReadyRequeueInterval)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v without the dashboard Service in the DSCI namespace", rec.applied)
	}

	// With the Service in the DSCI namespace the gate passes.
	dsciService := dashboardService()
	dsciService.Namespace = "odh-applications"
	r, rec = newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dsciService,
		dsci("odh-applications"),
	)
	res = reconcileMTC(t, r)
	if res.RequeueAfter == constants.NotReadyRequeueInterval && len(rec.applied) == 0 {
		t.Error("still requeuing with the dashboard Service present in the DSCI namespace")
	}
}

func TestDashboardNamespaceFlagOverridesDSCI(t *testing.T) {
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		dsci("odh-applications"),
	)
	r.DashboardNamespace = DefaultDashboardNamespace
	ns, err := r.dashboardNamespace(context.Background())
	if err != nil {
		t.Fatalf("dashboardNamespace: %v", err)
	}
	if ns != DefaultDashboardNamespace {
		t.Errorf("dashboardNamespace = %q with the flag set, want %q", ns, DefaultDashboardNamespace)
	}
}

func TestReconcileRequeuesUntilPrerequisitesExist(t *testing.T) {
	cases := map[string][]client.Object{
		"AITenant not ready": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer, notReady: true}),
		},
		"infra namespace not published": {
			newMTC(tenant.DefaultAITenantName, ""),
			newAITenant(aitenantOpts{issuer: testIssuer}),
		},
		"Gateway without concrete HTTPS hostname": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("*.apps.example.com")),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route targets another gateway's service": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			newGatewayRoute(GatewayRouteName, testHostname, "unrelated-service"),
			// Exists, but is another Gateway's data-plane Service.
			newGatewayDataService("unrelated-service", "some-other-gateway"),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route targets a same-prefix service without the gateway label": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-canary"),
			// Exists and shares the Gateway name prefix, but does not select
			// this Gateway's data-plane pods.
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name:      testGatewayName + "-canary",
				Namespace: testGatewayNamespace,
			}},
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route sends traffic to an alternate non-Gateway backend": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			routeWithAlternateBackend(
				newGatewayRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
				"unrelated-service", 50),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			newGatewayDataService("unrelated-service", "some-other-gateway"),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route uses edge TLS termination": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			edgeTerminationRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route targets the Service frontend port instead of its endpoint port": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			routeWithTargetPort(newGatewayRoute(
				GatewayRouteName, testHostname, testGatewayName+"-openshift-default"), 443),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route targets an endpoint port outside the Service mapping": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			routeWithTargetPort(newGatewayRoute(
				GatewayRouteName, testHostname, testGatewayName+"-openshift-default"), 8080),
			newGatewayDataServicePort(testGatewayName+"-openshift-default", testGatewayName, 443, 9090),
			gatewayEndpointSliceWithPort(
				newGatewayDataServicePort(testGatewayName+"-openshift-default", testGatewayName, 443, 9090), 8080),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route targets a second HTTPS listener": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(
				httpsListener(""),
				map[string]any{"name": "admin-https", "protocol": "HTTPS", "port": int64(8443)},
			),
			routeWithTargetPort(newGatewayRoute(
				GatewayRouteName, testHostname, testGatewayName+"-admin"), 8443),
			newGatewayDataServicePort(testGatewayName+"-admin", testGatewayName, 8443, 8443),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route host does not match listener wildcard": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("*.apps.example.com")),
			newGatewayRoute(GatewayRouteName, "evil.example.com", testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route is not admitted": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			unadmittedRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route has no admission status": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			routeWithoutAdmission(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route host is a wildcard": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			newGatewayRoute(GatewayRouteName, "*.apps.example.com", testGatewayName+"-openshift-default"),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route has no TLS configuration": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			insecureRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway Route is scoped to a subpath": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener("")),
			subpathRoute(GatewayRouteName, testHostname, testGatewayName+"-openshift-default"),
			newGatewayDataService(testGatewayName+"-openshift-default", testGatewayName),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"Gateway without an HTTPS listener": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			// HTTP-only Gateway that still publishes an external status
			// hostname; it can never serve the portal's TLS callback.
			withStatusAddresses(
				newGateway(map[string]any{"name": "http", "protocol": "HTTP", "port": int64(80)}),
				testHostname),
			adminCredentialsSecret(),
			dashboardService(),
		},
	}
	for name, objects := range cases {
		t.Run(name, func(t *testing.T) {
			r, rec := newReconciler(t, objects...)
			if res := reconcileMTC(t, r); res.RequeueAfter != constants.NotReadyRequeueInterval {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, constants.NotReadyRequeueInterval)
			}
			if len(rec.applied) != 0 {
				t.Errorf("applied %v before prerequisites exist", rec.applied)
			}
		})
	}
}

func TestReconcileRemovesAuthProxyWhenNotWanted(t *testing.T) {
	withFinalizer := func(mtc *unstructured.Unstructured) *unstructured.Unstructured {
		controllerutil.AddFinalizer(mtc, CleanupFinalizer)
		return mtc
	}
	cases := map[string]struct {
		mtc      *unstructured.Unstructured
		aitenant *unstructured.Unstructured
	}{
		// No Authentication config in the fake cluster: no OpenShift OAuth
		// server to fall back to.
		"no OIDC issuer and no OpenShift OAuth": {
			mtc:      withFinalizer(newMTC(tenant.DefaultAITenantName, testInfraNamespace)),
			aitenant: newAITenant(aitenantOpts{}),
		},
		"consumer portal disabled": {
			mtc:      withFinalizer(newMTC(tenant.DefaultAITenantName, testInfraNamespace)),
			aitenant: newAITenant(aitenantOpts{issuer: testIssuer, portalDisabled: true}),
		},
		"non-default tenant": {
			mtc:      withFinalizer(newMTC("team-a", testInfraNamespace)),
			aitenant: newAITenant(aitenantOpts{issuer: testIssuer}),
		},
		// Once deployed, the dashboard Service's removal is the off-signal:
		// the portal is torn down instead of left serving errors.
		"dashboard Service deleted after deploy": {
			mtc:      withFinalizer(newMTC(tenant.DefaultAITenantName, testInfraNamespace)),
			aitenant: newAITenant(aitenantOpts{issuer: testIssuer}),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, rec := newReconciler(t, tc.mtc, tc.aitenant, newGateway(httpsListener(testHostname)),
				adminCredentialsSecret(), managedProxyDeployment())

			reconcileMTC(t, r)

			if len(rec.applied) != 0 {
				t.Errorf("applied %v when the auth proxy is not wanted", rec.applied)
			}
			err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{})
			if !apierrors.IsNotFound(err) {
				t.Errorf("auth proxy Deployment still exists (err=%v)", err)
			}
			if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
				t.Error("cleanup finalizer was not removed")
			}
		})
	}
}

func TestReconcileDeletionCleansUpAndReleasesFinalizer(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	now := metav1.Now()
	mtc.SetDeletionTimestamp(&now)
	r, _ := newReconciler(t, mtc, managedProxyDeployment())

	reconcileMTC(t, r)

	err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("auth proxy Deployment still exists after MaasTenantConfig deletion (err=%v)", err)
	}
	// Releasing the last finalizer lets the fake client complete the delete.
	err = r.Client.Get(context.Background(), types.NamespacedName{Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName}, tenant.NewMaasTenantConfig())
	if !apierrors.IsNotFound(err) {
		t.Errorf("MaasTenantConfig still exists after finalizer release (err=%v)", err)
	}
}

func TestCleanupLeavesUnmanagedObjects(t *testing.T) {
	foreign := managedProxyDeployment()
	foreign.Labels = map[string]string{tenant.LabelManagedBy: "someone-else"}
	r, _ := newReconciler(t, foreign)

	if err := r.cleanup(context.Background(), testInfraNamespace, testInfraNamespace); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{}); err != nil {
		t.Errorf("unmanaged Deployment was deleted: %v", err)
	}
}

func TestRoutesReadyRequiresAcceptedAndResolvedRoutes(t *testing.T) {
	newRoute := func(name string, accepted, resolved bool) *unstructured.Unstructured {
		route := newConsumerPortalObject(gvkHTTPRoute, name, testInfraNamespace, true)
		setRouteConditions(route, accepted, resolved)
		return route
	}
	cases := map[string]struct {
		accepted  bool
		resolved  bool
		wantReady bool
	}{
		"ready":            {accepted: true, resolved: true, wantReady: true},
		"not accepted":     {accepted: false, resolved: true},
		"unresolved pipes": {accepted: true, resolved: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := newReconciler(t,
				newRoute(PortalRouteName, tc.accepted, tc.resolved),
				newRoute(OAuthRouteName, true, true),
			)
			ready, err := r.routesReady(context.Background(), testInfraNamespace)
			if err != nil {
				t.Fatalf("routesReady: %v", err)
			}
			if ready != tc.wantReady {
				t.Errorf("routesReady = %v, want %v", ready, tc.wantReady)
			}
		})
	}
}

func TestRoutesReadyTreatsMissingRouteAsNotReady(t *testing.T) {
	// No HTTPRoutes exist: right after the first apply the route can be
	// absent from the API server (or a stale cache), which must requeue on
	// the not-ready interval, not fail the reconcile with an error.
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
	)
	ready, err := r.routesReady(context.Background(), testInfraNamespace)
	if err != nil {
		t.Fatalf("routesReady: %v", err)
	}
	if ready {
		t.Error("routesReady = true with no routes, want false")
	}
}

func TestRoutesReadyRejectsStaleGenerationConditions(t *testing.T) {
	// After a spec change, the previous True conditions remain until the
	// Gateway controller processes the new generation; they must not satisfy
	// the readiness check.
	route := newConsumerPortalObject(gvkHTTPRoute, PortalRouteName, testInfraNamespace, true)
	route.SetGeneration(2)
	setRouteConditions(route, true, true)
	parents, found, err := unstructured.NestedSlice(route.Object, "status", "parents")
	if err != nil || !found || len(parents) == 0 {
		t.Fatalf("route has no status parents (found=%v err=%v)", found, err)
	}
	parent, ok := parents[0].(map[string]any)
	if !ok {
		t.Fatal("status parent is not a map")
	}
	conditions, _, _ := unstructured.NestedSlice(parent, "conditions")
	if len(conditions) == 0 {
		t.Fatal("status parent has no conditions")
	}
	condition, ok := conditions[0].(map[string]any)
	if !ok {
		t.Fatal("condition is not a map")
	}
	condition["observedGeneration"] = int64(1)
	r, _ := newReconciler(t, route)
	ready, err := r.routesReady(context.Background(), testInfraNamespace)
	if err != nil {
		t.Fatalf("routesReady: %v", err)
	}
	if ready {
		t.Error("routesReady = true with conditions from an older generation, want false")
	}
}

func TestCleanupKeepsOtherPortalInstances(t *testing.T) {
	// The portal labels every object with its MaasTenantConfig namespace;
	// disabling one instance must not delete another instance's objects,
	// which can live in the same or cross namespaces.
	ours := newConsumerPortalObject(gvkReferenceGrant, PortalRouteName, DefaultDashboardNamespace, true)
	theirs := newConsumerPortalObject(gvkReferenceGrant, "other-instance-grant", DefaultDashboardNamespace, true)
	theirs.SetLabels(map[string]string{
		"app.kubernetes.io/part-of": "maas-consumer-portal",
		tenant.LabelManagedBy:       tenant.ManagedByAIGatewayController,
		LabelPortalInstance:         "other-tenant",
	})
	r, _ := newReconciler(t, ours, theirs)
	if err := r.cleanup(context.Background(), testInfraNamespace, testInfraNamespace); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(gvkReferenceGrant)
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(ours), current); !apierrors.IsNotFound(err) {
		t.Errorf("own ReferenceGrant still exists (err=%v)", err)
	}
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(theirs), current); err != nil {
		t.Errorf("other instance's ReferenceGrant deleted: %v", err)
	}
}

func TestPruneStaleGrantsRemovesOnlyOldNamespace(t *testing.T) {
	current := newConsumerPortalObject(gvkReferenceGrant, PortalRouteName, "new-dashboard-ns", true)
	stale := newConsumerPortalObject(gvkReferenceGrant, PortalRouteName, "old-dashboard-ns", true)
	theirs := newConsumerPortalObject(gvkReferenceGrant, "other-instance-grant", "old-dashboard-ns", true)
	theirs.SetLabels(map[string]string{
		"app.kubernetes.io/part-of": "maas-consumer-portal",
		tenant.LabelManagedBy:       tenant.ManagedByAIGatewayController,
		LabelPortalInstance:         "other-tenant",
	})
	r, _ := newReconciler(t, current, stale, theirs)
	if err := r.pruneStaleGrants(context.Background(), testInfraNamespace, "new-dashboard-ns"); err != nil {
		t.Fatalf("pruneStaleGrants: %v", err)
	}
	check := func(obj *unstructured.Unstructured, wantGone bool) {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(gvkReferenceGrant)
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(obj), got)
		if wantGone && !apierrors.IsNotFound(err) {
			t.Errorf("ReferenceGrant in %s still exists (err=%v)", obj.GetNamespace(), err)
		}
		if !wantGone && err != nil {
			t.Errorf("ReferenceGrant in %s deleted: %v", obj.GetNamespace(), err)
		}
	}
	check(stale, true)
	check(current, false)
	check(theirs, false)
}

func TestReconcileRedisSessionStore(t *testing.T) {
	base := func() []client.Object {
		return []client.Object{
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener(testHostname)),
			adminCredentialsSecret(),
			dashboardService(),
		}
	}

	// Without the customer's Redis Secret the proxy keeps cookie sessions.
	r, _ := newReconciler(t, base()...)
	reconcileMTC(t, r)
	deployment := &appsv1.Deployment{}
	if err := r.Client.Get(context.Background(), client.ObjectKey{
		Namespace: testInfraNamespace, Name: AuthProxyName,
	}, deployment); err != nil {
		t.Fatalf("get proxy deployment: %v", err)
	}
	for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--session-store-type") {
			t.Errorf("cookie-mode deployment has %q", arg)
		}
	}

	// With it, the proxy points at the customer's Redis.
	redis := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: RedisSecretName, Namespace: testInfraNamespace,
	}, Data: map[string][]byte{"connection-url": []byte("redis://redis.example.svc:6379")}}
	r, _ = newReconciler(t, append(base(), redis)...)
	reconcileMTC(t, r)
	if err := r.Client.Get(context.Background(), client.ObjectKey{
		Namespace: testInfraNamespace, Name: AuthProxyName,
	}, deployment); err != nil {
		t.Fatalf("get proxy deployment: %v", err)
	}
	env := deployment.Spec.Template.Spec.Containers[0].Env
	var hasStoreType, hasURL bool
	for _, e := range env {
		hasStoreType = hasStoreType || (e.Name == "OAUTH2_PROXY_SESSION_STORE_TYPE" && e.Value == "redis")
		hasURL = hasURL || e.Name == "OAUTH2_PROXY_REDIS_CONNECTION_URL"
	}
	if !hasStoreType || !hasURL {
		t.Errorf("redis-mode env = %v", env)
	}
}

func TestReconcileWaitsForClientID(t *testing.T) {
	// The direct-JWT azp binding needs spec.oidc.clientId; without it the
	// portal must requeue rather than render a policy that rejects every
	// token.
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer, noClientID: true}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
	)
	res := reconcileMTC(t, r)
	if res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v, want not-ready requeue", res.RequeueAfter)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v without a client id", rec.applied)
	}
}

func TestCleanupDeletesManagedConsumerPortalObjects(t *testing.T) {
	objects := []client.Object{
		newConsumerPortalObject(gvkHTTPRoute, PortalRouteName, testInfraNamespace, true),
		newConsumerPortalObject(gvkHTTPRoute, OAuthRouteName, testInfraNamespace, true),
		newConsumerPortalObject(gvkReferenceGrant, PortalRouteName, DefaultDashboardNamespace, true),
		newConsumerPortalObject(gvkAuthPolicy, PortalRouteName, testInfraNamespace, true),
		newConsumerPortalObject(gvkAuthPolicy, OAuthRouteName, testInfraNamespace, true),
		newConsumerPortalObject(gvkDestinationRule, PortalRouteName, testGatewayNamespace, true),
		newConsumerPortalObject(gvkDestinationRule, AuthProxyName, testGatewayNamespace, true),
		newConsumerPortalObject(gvkHTTPRoute, "unmanaged", testInfraNamespace, false),
	}
	r, _ := newReconciler(t, objects...)

	if err := r.cleanup(context.Background(), testInfraNamespace, testInfraNamespace); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	for _, object := range objects[:len(objects)-1] {
		current := &unstructured.Unstructured{}
		source, ok := object.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("cleanup object is %T, want unstructured", object)
		}
		current.SetGroupVersionKind(source.GroupVersionKind())
		err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(object), current)
		if !apierrors.IsNotFound(err) {
			t.Errorf("managed %s %s still exists (err=%v)", current.GetKind(), client.ObjectKeyFromObject(object), err)
		}
	}
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(gvkHTTPRoute)
	if err := r.Client.Get(context.Background(), types.NamespacedName{
		Namespace: testInfraNamespace, Name: "unmanaged",
	}, current); err != nil {
		t.Errorf("unmanaged HTTPRoute was deleted: %v", err)
	}
}

func TestMaasTenantConfigForAITenantOnlyMapsDefaultTenant(t *testing.T) {
	r := &Reconciler{}
	if reqs := r.maasTenantConfigForAITenant(context.Background(), newAITenant(aitenantOpts{})); len(reqs) != 1 ||
		reqs[0].Namespace != testTenantNamespace || reqs[0].Name != tenant.MaasTenantConfigInstanceName {
		t.Errorf("default AITenant mapped to %v", reqs)
	}
	other := newAITenant(aitenantOpts{})
	other.SetName("team-a")
	if reqs := r.maasTenantConfigForAITenant(context.Background(), other); len(reqs) != 0 {
		t.Errorf("non-default AITenant mapped to %v", reqs)
	}
}

func TestProviderCAKeysSkipsEmptyBundleKeys(t *testing.T) {
	bundle := trustedCABundle("one")
	r, _ := newReconciler(t, bundle)
	keys, hash, err := r.providerCAKeys(context.Background(), testInfraNamespace)
	if err != nil {
		t.Fatalf("providerCAKeys: %v", err)
	}
	if len(keys) != 1 || keys[0] != "ca-bundle.crt" {
		t.Errorf("keys = %v, want [ca-bundle.crt]", keys)
	}
	if hash == "" {
		t.Error("providerCAKeys returned no hash for a non-empty CA bundle")
	}

	r, _ = newReconciler(t)
	if keys, hash, err := r.providerCAKeys(context.Background(), testInfraNamespace); err != nil || len(keys) != 0 || hash != "" {
		t.Errorf("missing bundle: keys = %v, hash = %q, err = %v", keys, hash, err)
	}
}

func trustedCABundle(content string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: TrustedCABundleConfigMap, Namespace: testInfraNamespace},
		Data: map[string]string{
			"ca-bundle.crt":     "-----BEGIN CERTIFICATE-----\n" + content + "\n-----END CERTIFICATE-----\n",
			"odh-ca-bundle.crt": "\n",
		},
	}
}

func TestReconcileRollsProxyWhenTrustedCABundleChanges(t *testing.T) {
	objects := func(content string) []client.Object {
		return []client.Object{
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener(testHostname)),
			adminCredentialsSecret(),
			dashboardService(),
			trustedCABundle(content),
		}
	}

	r, rec := newReconciler(t, objects("one")...)
	reconcileMTC(t, r)
	first, _, _ := unstructured.NestedString(rec.objects["Deployment"].Object,
		"spec", "template", "metadata", "annotations", CABundleHashAnnotation)
	if first == "" {
		t.Fatal("Deployment pod template has no CA bundle hash")
	}

	r, rec = newReconciler(t, objects("two")...)
	reconcileMTC(t, r)
	second, _, _ := unstructured.NestedString(rec.objects["Deployment"].Object,
		"spec", "template", "metadata", "annotations", CABundleHashAnnotation)
	if second == first {
		t.Errorf("CA bundle hash did not change: %q", second)
	}
}

func TestReconcileOmitsCABundleHashWithoutBundleContent(t *testing.T) {
	emptyBundle := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: TrustedCABundleConfigMap, Namespace: testInfraNamespace,
	}}
	cases := map[string][]client.Object{
		"missing bundle": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener(testHostname)),
			adminCredentialsSecret(),
			dashboardService(),
		},
		"empty bundle": {
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			newAITenant(aitenantOpts{issuer: testIssuer}),
			newGateway(httpsListener(testHostname)),
			adminCredentialsSecret(),
			dashboardService(),
			emptyBundle,
		},
	}
	for name, objects := range cases {
		t.Run(name, func(t *testing.T) {
			r, rec := newReconciler(t, objects...)
			reconcileMTC(t, r)
			hash, _, _ := unstructured.NestedString(rec.objects["Deployment"].Object,
				"spec", "template", "metadata", "annotations", CABundleHashAnnotation)
			if hash != "" {
				t.Errorf("CA bundle hash = %q, want empty", hash)
			}
		})
	}
}

func TestMaasTenantConfigForCABundleFiltersConfigMaps(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	bundle := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: TrustedCABundleConfigMap, Namespace: testInfraNamespace,
	}}

	reqs := r.maasTenantConfigForCABundle(context.Background(), bundle)
	if len(reqs) != 1 || reqs[0].Namespace != testTenantNamespace || reqs[0].Name != tenant.MaasTenantConfigInstanceName {
		t.Fatalf("trusted CA bundle mapped to %v", reqs)
	}

	otherName := bundle.DeepCopy()
	otherName.SetName("other-configmap")
	if reqs := r.maasTenantConfigForCABundle(context.Background(), otherName); len(reqs) != 0 {
		t.Errorf("other ConfigMap name mapped to %v", reqs)
	}
	otherNamespace := bundle.DeepCopy()
	otherNamespace.SetNamespace("other-namespace")
	if reqs := r.maasTenantConfigForCABundle(context.Background(), otherNamespace); len(reqs) != 0 {
		t.Errorf("other ConfigMap namespace mapped to %v", reqs)
	}
}

func TestMaasTenantConfigForPortalServiceFiltersNames(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: PortalServiceName, Namespace: DefaultDashboardNamespace,
	}}
	if reqs := r.maasTenantConfigForPortalService(context.Background(), service); len(reqs) != 1 {
		t.Fatalf("maas-portal Service mapped to %v, want the MaasTenantConfig", reqs)
	}
	other := service.DeepCopy()
	other.SetName("other-service")
	if reqs := r.maasTenantConfigForPortalService(context.Background(), other); len(reqs) != 0 {
		t.Errorf("other Service name mapped to %v", reqs)
	}
}

func TestMaasTenantConfigForDSCIEnqueuesAllConfigs(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	if reqs := r.maasTenantConfigForDSCI(context.Background(), dsci("odh-applications")); len(reqs) != 1 {
		t.Fatalf("DSCI mapped to %v, want the MaasTenantConfig", reqs)
	}
}

func TestMaasTenantConfigForPortalRouteFiltersNamesAndNamespace(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	route := newConsumerPortalObject(gvkHTTPRoute, PortalRouteName, testInfraNamespace, false)

	if reqs := r.maasTenantConfigForPortalRoute(context.Background(), route); len(reqs) != 1 {
		t.Fatalf("portal route mapped to %v, want the MaasTenantConfig", reqs)
	}
	otherName := route.DeepCopy()
	otherName.SetName("other-route")
	if reqs := r.maasTenantConfigForPortalRoute(context.Background(), otherName); len(reqs) != 0 {
		t.Errorf("other route name mapped to %v", reqs)
	}
	otherNamespace := route.DeepCopy()
	otherNamespace.SetNamespace("other-namespace")
	if reqs := r.maasTenantConfigForPortalRoute(context.Background(), otherNamespace); len(reqs) != 0 {
		t.Errorf("route in a foreign namespace mapped to %v", reqs)
	}
}

func withClientSecretRef(aitenant *unstructured.Unstructured) *unstructured.Unstructured {
	_ = unstructured.SetNestedField(aitenant.Object, map[string]any{"name": "portal-oidc", "key": "client-secret"}, "spec", "oidc", "clientSecretRef")
	_ = unstructured.SetNestedField(aitenant.Object, "2m", "spec", "oidc", "refreshInterval")
	_ = unstructured.SetNestedField(aitenant.Object, "8h", "spec", "oidc", "cookieExpire")
	return aitenant
}

func tenantClientSecret(value string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "portal-oidc", Namespace: testTenantNamespace},
		Data:       map[string][]byte{"client-secret": []byte(value)},
	}
}

func appliedSecretData(t *testing.T, rec *recorder) map[string]string {
	t.Helper()
	secret := rec.objects["Secret"]
	if secret == nil {
		t.Fatal("credentials Secret was not applied")
	}
	encoded, _, _ := unstructured.NestedStringMap(secret.Object, "data")
	out := map[string]string{}
	for k, v := range encoded {
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			t.Fatalf("decode %s: %v", k, err)
		}
		out[k] = string(raw)
	}
	return out
}

func deploymentHash(rec *recorder) string {
	hash, _, _ := unstructured.NestedString(rec.objects["Deployment"].Object, "spec", "template", "metadata", "annotations", CredentialsHashAnnotation)
	return hash
}

func TestReconcileBuildsCredentialsFromTenantClientSecret(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		withClientSecretRef(newAITenant(aitenantOpts{issuer: testIssuer})),
		newGateway(httpsListener(testHostname)),
		tenantClientSecret("s3cret"),
		dashboardService(),
	)

	reconcileMTC(t, r)

	data := appliedSecretData(t, rec)
	if data[keyClientID] != "test-client" || data[keyClientSecret] != "s3cret" || len(data[keyCookieSecret]) == 0 {
		t.Errorf("credentials = %v", data)
	}
	if rec.objects["Secret"].GetLabels()[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController {
		t.Error("credentials Secret is not labeled as managed by this controller")
	}
	if deploymentHash(rec) == "" {
		t.Error("Deployment pod template has no credentials hash")
	}
	args, err := json.Marshal(rec.objects["Deployment"].Object)
	if err != nil {
		t.Fatalf("marshal Deployment: %v", err)
	}
	if !strings.Contains(string(args), "--cookie-refresh=2m0s") {
		t.Error("refreshInterval was not applied as --cookie-refresh")
	}
	if !strings.Contains(string(args), "--cookie-expire=8h0m0s") {
		t.Error("cookieExpire was not applied as --cookie-expire")
	}
}

func TestReconcileKeepsCookieSecretAndRestartsOnRotation(t *testing.T) {
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: CredentialsSecretName, Namespace: testInfraNamespace},
		Data:       map[string][]byte{keyCookieSecret: []byte("keep-me")},
	}
	objects := func(secret string) []client.Object {
		return []client.Object{
			newMTC(tenant.DefaultAITenantName, testInfraNamespace),
			withClientSecretRef(newAITenant(aitenantOpts{issuer: testIssuer})),
			newGateway(httpsListener(testHostname)),
			tenantClientSecret(secret), existing.DeepCopy(),
			dashboardService(),
		}
	}

	r, rec := newReconciler(t, objects("one")...)
	reconcileMTC(t, r)
	if got := appliedSecretData(t, rec)[keyCookieSecret]; got != "keep-me" {
		t.Errorf("cookie secret = %q, want preserved value", got)
	}
	first := deploymentHash(rec)

	r, rec = newReconciler(t, objects("two")...)
	reconcileMTC(t, r)
	if second := deploymentHash(rec); second == first {
		t.Error("credentials hash did not change after the client secret rotated")
	}
}

func TestReconcileWaitsForTenantClientSecret(t *testing.T) {
	r, rec := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		withClientSecretRef(newAITenant(aitenantOpts{issuer: testIssuer})),
		newGateway(httpsListener(testHostname)),
	)
	if res := reconcileMTC(t, r); res.RequeueAfter != constants.NotReadyRequeueInterval {
		t.Errorf("RequeueAfter = %v", res.RequeueAfter)
	}
	if len(rec.applied) != 0 {
		t.Errorf("applied %v without the tenant client Secret", rec.applied)
	}
}

func TestCleanupDeletesOnlyManagedCredentials(t *testing.T) {
	managed := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: CredentialsSecretName, Namespace: testInfraNamespace,
		Labels: map[string]string{tenant.LabelManagedBy: tenant.ManagedByAIGatewayController},
	}}
	r, _ := newReconciler(t, managed)
	if err := r.cleanup(context.Background(), testInfraNamespace, testInfraNamespace); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: CredentialsSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("managed credentials Secret still exists (err=%v)", err)
	}

	r, _ = newReconciler(t, adminCredentialsSecret())
	if err := r.cleanup(context.Background(), testInfraNamespace, testInfraNamespace); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: CredentialsSecretName}, &corev1.Secret{}); err != nil {
		t.Errorf("administrator credentials Secret was deleted: %v", err)
	}
}

// availableProxyDeployment returns the auth proxy Deployment with an
// Available status condition, as the kube controller manager reports once
// the proxy rolls out.
func availableProxyDeployment() *appsv1.Deployment {
	d := managedProxyDeployment()
	d.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue,
		Reason: "MinimumReplicasAvailable", Message: "Deployment has minimum availability.",
	}}
	d.Status.ReadyReplicas = 1
	// A completed rollout of the current template.
	d.Status.Replicas = 1
	d.Status.UpdatedReplicas = 1
	d.Status.AvailableReplicas = 1
	return d
}

// crashLoopingProxyPod returns a proxy pod whose container keeps dying with
// the given termination message (what FallbackToLogsOnError copies from the
// container's last log line) and is back in CrashLoopBackOff.
func crashLoopingProxyPod(terminationMessage string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      AuthProxyName + "-abc123",
			Namespace: testInfraNamespace,
			Labels:    map[string]string{"app.kubernetes.io/name": AuthProxyName},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "kube-auth-proxy"}}},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "kube-auth-proxy",
				State: corev1.ContainerState{
					Waiting: &corev1.ContainerStateWaiting{
						Reason:  "CrashLoopBackOff",
						Message: "back-off 5m0s restarting failed container",
					},
				},
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Message: terminationMessage,
					},
				},
			}},
		},
	}
}

// getConsumerPortalProxyReady reads the ConsumerPortalProxyReady condition from the default
// AITenant; returns nil when absent.
func getConsumerPortalProxyReady(t *testing.T, c client.Client) map[string]any {
	t.Helper()
	aitenant := tenant.NewAITenant()
	if err := c.Get(context.Background(), types.NamespacedName{
		Namespace: testAITenantNS, Name: tenant.DefaultAITenantName,
	}, aitenant); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	for _, condition := range conditions {
		if cm, ok := condition.(map[string]any); ok && cm["type"] == ConsumerPortalProxyReadyCondition {
			return cm
		}
	}
	return nil
}

// readyProxyPod returns a proxy pod that passes its readiness probe: the
// normal steady state once the proxy rolls out.
func readyProxyPod() *corev1.Pod {
	pod := recoveredProxyPod()
	pod.Name = AuthProxyName + "-ready"
	return pod
}

func TestReconcileSetsConsumerPortalProxyReadyWhenProxyAvailable(t *testing.T) {
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		availableProxyDeployment(),
		readyProxyPod(),
	)

	reconcileMTC(t, r)

	condition := getConsumerPortalProxyReady(t, r.Client)
	if condition == nil {
		t.Fatal("ConsumerPortalProxyReady condition was not set on the AITenant")
	}
	if condition["status"] != "True" || condition["reason"] != "Available" {
		t.Errorf("ConsumerPortalProxyReady = %v, want True/Available", condition)
	}
}

func TestReconcileReportsCrashLoopDetailInConsumerPortalProxyReady(t *testing.T) {
	// The termination message carries the proxy's log timestamp: it repeats
	// on every restart and must be stripped so the condition message is
	// stable across reconciles.
	terminationMessage := "[2026-11-15T10:00:00Z] [oidc] unable to initialise provider: " +
		"Get \"https://keycloak.example.com/realms/t/.well-known/openid-configuration\": " +
		"x509: certificate signed by unknown authority"
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		managedProxyDeployment(),
		crashLoopingProxyPod(terminationMessage),
	)

	reconcileMTC(t, r)

	condition := getConsumerPortalProxyReady(t, r.Client)
	if condition == nil {
		t.Fatal("ConsumerPortalProxyReady condition was not set on the AITenant")
	}
	if condition["status"] != "False" || condition["reason"] != "CrashLoopBackOff" {
		t.Errorf("ConsumerPortalProxyReady = %v, want False/CrashLoopBackOff", condition)
	}
	message, _ := condition["message"].(string)
	if !strings.Contains(message, "certificate signed by unknown authority") {
		t.Errorf("ConsumerPortalProxyReady message should carry the pod failure detail, got %q", message)
	}
	if strings.Contains(message, "2026-11-15") {
		t.Errorf("ConsumerPortalProxyReady message must strip timestamps, got %q", message)
	}
}

func TestConsumerPortalProxyReadyConditionIsStableAcrossReconciles(t *testing.T) {
	terminationMessage := "[2026-11-15T10:00:00Z] provider init failed: x509: certificate signed by unknown authority"
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		managedProxyDeployment(),
		crashLoopingProxyPod(terminationMessage),
	)

	reconcileMTC(t, r)
	first := getConsumerPortalProxyReady(t, r.Client)
	if first == nil {
		t.Fatal("ConsumerPortalProxyReady condition was not set on the AITenant")
	}
	aitenant := tenant.NewAITenant()
	if err := r.Client.Get(context.Background(), types.NamespacedName{
		Namespace: testAITenantNS, Name: tenant.DefaultAITenantName,
	}, aitenant); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	firstVersion := aitenant.GetResourceVersion()

	// A second reconcile of the same steady state must not rewrite the
	// condition at all (a volatile message would wake AITenant watchers on
	// every resync): the resource version proves no status write happened.
	reconcileMTC(t, r)
	second := getConsumerPortalProxyReady(t, r.Client)
	if second["lastTransitionTime"] != first["lastTransitionTime"] {
		t.Errorf("lastTransitionTime changed on a steady state: %v -> %v",
			first["lastTransitionTime"], second["lastTransitionTime"])
	}
	aitenant = tenant.NewAITenant()
	if err := r.Client.Get(context.Background(), types.NamespacedName{
		Namespace: testAITenantNS, Name: tenant.DefaultAITenantName,
	}, aitenant); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	if aitenant.GetResourceVersion() != firstVersion {
		t.Errorf("AITenant resource version changed on a steady state: %q -> %q (condition was rewritten)",
			firstVersion, aitenant.GetResourceVersion())
	}
}

func TestDisableRemovesConsumerPortalProxyReadyCondition(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer, portalDisabled: true})
	status, ok := aitenant.Object["status"].(map[string]any)
	if !ok {
		t.Fatalf("newAITenant status is not a map: %T", aitenant.Object["status"])
	}
	conditions, _ := status["conditions"].([]any)
	status["conditions"] = append(conditions, map[string]any{
		"type": ConsumerPortalProxyReadyCondition, "status": "False",
		"reason": "CrashLoopBackOff", "message": "stale",
	})
	r, _ := newReconciler(t, mtc, aitenant, newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(), managedProxyDeployment())

	reconcileMTC(t, r)

	if condition := getConsumerPortalProxyReady(t, r.Client); condition != nil {
		t.Errorf("ConsumerPortalProxyReady condition was not removed with the proxy, got %v", condition)
	}
}

// TestReconcileReportsCrashLoopDuringStalledRollout covers the stalled
// rolling update: the old replica keeps the Deployment Available while the
// new pod (newest) crash-loops. The pod failure must be reported even though
// Available is True.
func TestReconcileReportsCrashLoopDuringStalledRollout(t *testing.T) {
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		availableProxyDeployment(),
		crashLoopingProxyPod("[2026-11-19T18:34:57Z] error initialising provider: 404 from discovery"),
	)

	reconcileMTC(t, r)

	condition := getConsumerPortalProxyReady(t, r.Client)
	if condition == nil {
		t.Fatal("ConsumerPortalProxyReady condition was not set on the AITenant")
	}
	if condition["status"] != "False" || condition["reason"] != "CrashLoopBackOff" {
		t.Errorf("ConsumerPortalProxyReady = %v, want False/CrashLoopBackOff despite Available=True (stalled rollout)", condition)
	}
}

// recoveredProxyPod returns a proxy pod whose container crashed earlier but
// is running again: its lingering lastTerminationState must not be reported
// as a current failure.
func recoveredProxyPod() *corev1.Pod {
	pod := crashLoopingProxyPod("[2026-11-19T18:34:57Z] error initialising provider")
	pod.Name = AuthProxyName + "-recovered"
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()},
	}
	// Recovery is judged by pod readiness: the readiness probe passing is
	// what distinguishes a recovered container from a crash-looping one
	// briefly running during a restart attempt.
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionTrue,
	}}
	return pod
}

func TestRecoveredProxyPodIsNotReportedAsFailed(t *testing.T) {
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		availableProxyDeployment(),
		recoveredProxyPod(),
	)

	reconcileMTC(t, r)

	condition := getConsumerPortalProxyReady(t, r.Client)
	if condition == nil {
		t.Fatal("ConsumerPortalProxyReady condition was not set on the AITenant")
	}
	if condition["status"] != "True" || condition["reason"] != "Available" {
		t.Errorf("ConsumerPortalProxyReady = %v, want True/Available for a recovered pod", condition)
	}
}

// TestReconcileUpdatesExistingConsumerPortalProxyReady covers the update path: the
// condition already exists with an older reason and must be rewritten. This
// guards against merge-patch bases built from a mutated backing array, which
// turn updates into silent no-ops.
func TestReconcileUpdatesExistingConsumerPortalProxyReady(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	status, _ := aitenant.Object["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	status["conditions"] = append(conditions, map[string]any{
		"type": ConsumerPortalProxyReadyCondition, "status": "False",
		"reason": "ReplicaSetUpdated", "message": "old",
	})
	r, _ := newReconciler(t,
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		aitenant,
		newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(),
		dashboardService(),
		managedProxyDeployment(),
		crashLoopingProxyPod("[2026-11-19T21:03:30Z] error initialising provider: x509 failure"),
	)

	reconcileMTC(t, r)

	condition := getConsumerPortalProxyReady(t, r.Client)
	if condition == nil {
		t.Fatal("ConsumerPortalProxyReady condition was lost")
	}
	if condition["reason"] != "CrashLoopBackOff" {
		t.Errorf("ConsumerPortalProxyReady reason = %v, want CrashLoopBackOff (update from ReplicaSetUpdated)", condition["reason"])
	}
	if message, _ := condition["message"].(string); !strings.Contains(message, "error initialising provider") {
		t.Errorf("ConsumerPortalProxyReady message should carry the new detail, got %q", message)
	}
}

// TestSetProxyConditionPreservesConcurrentForeignCondition verifies the
// optimistic-lock contract: a foreign condition write (maas-controller's
// OIDCReady) landing between this controller's read and its patch must
// survive — the conflict triggers a retry with a fresh read instead of
// silently reverting it.
func TestSetProxyConditionPreservesConcurrentForeignCondition(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	c, attempts := concurrentForeignWriterClient(t, aitenant)
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	r.Client = c

	originalRV := liveResourceVersion(t, c, aitenant)
	// The retry must publish the ConsumerPortalProxyReady condition without
	// losing the injected OIDCReady.
	if err := r.setProxyCondition(context.Background(), aitenant, "False", "CrashLoopBackOff",
		proxyUnavailableMessage+": x509 failure", aitenant.GetGeneration()); err != nil {
		t.Fatalf("setProxyCondition: %v", err)
	}

	assertOptimisticLockRetry(t, *attempts, originalRV)
	types := conditionTypes(t, c, aitenant)
	if !types["OIDCReady"] {
		t.Error("the concurrent foreign OIDCReady condition was lost")
	}
	if !types[ConsumerPortalProxyReadyCondition] {
		t.Error("the ConsumerPortalProxyReady condition was not written")
	}
}

func TestRemoveProxyConditionPreservesConcurrentForeignCondition(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	if err := unstructured.SetNestedSlice(aitenant.Object, []any{map[string]any{
		"type": ConsumerPortalProxyReadyCondition, "status": "True", "reason": "Available",
		"message": "consumer portal auth proxy is available", "lastTransitionTime": "2026-11-30T00:00:00Z",
	}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	c, attempts := concurrentForeignWriterClient(t, aitenant)
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
	r.Client = c

	originalRV := liveResourceVersion(t, c, aitenant)
	if err := r.removeProxyCondition(context.Background(), aitenant); err != nil {
		t.Fatalf("removeProxyCondition: %v", err)
	}

	assertOptimisticLockRetry(t, *attempts, originalRV)
	types := conditionTypes(t, c, aitenant)
	if !types["OIDCReady"] {
		t.Error("the concurrent foreign OIDCReady condition was lost")
	}
	if types[ConsumerPortalProxyReadyCondition] {
		t.Error("the ConsumerPortalProxyReady condition was not removed")
	}
}

// statusPatchAttempt is one status patch the controller sent.
type statusPatchAttempt struct {
	data []byte
	err  error
}

// concurrentForeignWriterClient builds a fake client holding aitenant that,
// on the first status patch, first commits a foreign OIDCReady condition (as
// maas-controller would between the controller's read and its patch) and
// then forwards the now-stale patch unchanged. The patch conflicts only if
// it carries the resourceVersion precondition (enforced as the API server
// does, see conflictOnStaleResourceVersion), so the test fails on a plain
// MergeFrom. Every attempt is recorded separately.
//
//nolint:ireturn // controller-runtime's fake client is only exposed as an interface.
func concurrentForeignWriterClient(t *testing.T, aitenant *unstructured.Unstructured) (client.WithWatch, *[]statusPatchAttempt) {
	t.Helper()
	aitenantStatus := &unstructured.Unstructured{}
	aitenantStatus.SetGroupVersionKind(tenant.AITenantGVK)
	attempts := &[]statusPatchAttempt{}
	injected := false
	c := fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(aitenant.DeepCopy()).
		WithStatusSubresource(aitenantStatus).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName != "status" {
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				}
				data, err := patch.Data(obj)
				if err != nil {
					return err
				}
				if !injected {
					injected = true
					foreign := tenant.NewAITenant()
					if err := c.Get(ctx, client.ObjectKeyFromObject(obj), foreign); err != nil {
						return err
					}
					conditions, _, _ := unstructured.NestedSlice(foreign.Object, "status", "conditions")
					conditions = append(conditions, map[string]any{
						"type": "OIDCReady", "status": "True", "reason": "Available",
						"message": "foreign write", "lastTransitionTime": "2026-11-30T00:00:00Z",
					})
					if err := unstructured.SetNestedSlice(foreign.Object, conditions, "status", "conditions"); err != nil {
						return err
					}
					if err := c.Status().Update(ctx, foreign); err != nil {
						return err
					}
				}
				// Enforce the resourceVersion precondition the way the API
				// server does (the fake client does not for merge patches on
				// the status subresource): a patch that names a stale
				// resourceVersion conflicts; one without a precondition is
				// applied unconditionally and clobbers the foreign write.
				err = conflictOnStaleResourceVersion(ctx, c, obj, data)
				if err == nil {
					err = c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				}
				*attempts = append(*attempts, statusPatchAttempt{data: data, err: err})
				return err
			},
		}).
		Build()
	return c, attempts
}

// conflictOnStaleResourceVersion returns a conflict when the merge patch
// carries a metadata.resourceVersion that no longer matches the live object.
func conflictOnStaleResourceVersion(ctx context.Context, c client.Client, obj client.Object, data []byte) error {
	var precondition struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &precondition); err != nil {
		return err
	}
	if precondition.Metadata.ResourceVersion == "" {
		return nil
	}
	live := tenant.NewAITenant()
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return err
	}
	if live.GetResourceVersion() != precondition.Metadata.ResourceVersion {
		return apierrors.NewConflict(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "aitenants"},
			obj.GetName(), errors.New("the object has been modified"))
	}
	return nil
}

// assertOptimisticLockRetry verifies the first (stale) patch carried the
// resourceVersion read before the foreign write and was rejected with a
// conflict, and that the retry succeeded.
func assertOptimisticLockRetry(t *testing.T, attempts []statusPatchAttempt, originalRV string) {
	t.Helper()
	if len(attempts) != 2 {
		t.Fatalf("got %d status patch attempts, want 2 (a stale one that conflicts, then the retry)", len(attempts))
	}
	var first struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(attempts[0].data, &first); err != nil {
		t.Fatalf("decode first patch: %v", err)
	}
	if first.Metadata.ResourceVersion != originalRV {
		t.Fatalf("first patch resourceVersion = %q, want the pre-write %q (optimistic lock missing)",
			first.Metadata.ResourceVersion, originalRV)
	}
	if !apierrors.IsConflict(attempts[0].err) {
		t.Fatalf("stale patch error = %v, want a conflict", attempts[0].err)
	}
	if attempts[1].err != nil {
		t.Fatalf("retry patch failed: %v", attempts[1].err)
	}
}

func liveResourceVersion(t *testing.T, c client.Client, aitenant *unstructured.Unstructured) string {
	t.Helper()
	live := tenant.NewAITenant()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(aitenant), live); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	return live.GetResourceVersion()
}

func conditionTypes(t *testing.T, c client.Client, aitenant *unstructured.Unstructured) map[string]bool {
	t.Helper()
	live := tenant.NewAITenant()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(aitenant), live); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	conditions, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	types := map[string]bool{}
	for _, condition := range conditions {
		if cm, ok := condition.(map[string]any); ok {
			if typ, ok := cm["type"].(string); ok {
				types[typ] = true
			}
		}
	}
	return types
}

// TestSetProxyConditionSkipsWriteOnGenerationMismatch verifies the
// generation guard: an assessment based on a superseded generation is not
// published — the generation change's own reconcile publishes a fresh one.
func TestSetProxyConditionSkipsWriteOnGenerationMismatch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		observed  int64
		wantPatch bool
	}{
		{name: "snapshot one generation behind", observed: 41, wantPatch: false},
		{name: "snapshot current (control)", observed: 42, wantPatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
			aitenant.SetGeneration(42)
			aitenantStatus := &unstructured.Unstructured{}
			aitenantStatus.SetGroupVersionKind(tenant.AITenantGVK)
			patches := 0
			c := fake.NewClientBuilder().
				WithScheme(testScheme()).
				WithObjects(aitenant.DeepCopy()).
				WithStatusSubresource(aitenantStatus).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patches++
						return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			live := tenant.NewAITenant()
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(aitenant), live); err != nil {
				t.Fatalf("get AITenant: %v", err)
			}
			if live.GetGeneration() != 42 {
				t.Fatalf("fixture live generation = %d, want 42", live.GetGeneration())
			}
			r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace))
			r.Client = c

			if err := r.setProxyCondition(context.Background(), aitenant, "False", "CrashLoopBackOff",
				proxyUnavailableMessage+": assessment", tc.observed); err != nil {
				t.Fatalf("setProxyCondition: %v", err)
			}
			if got := patches > 0; got != tc.wantPatch {
				t.Fatalf("status patches = %d, want patch=%v", patches, tc.wantPatch)
			}
			if conditionTypes(t, c, aitenant)[ConsumerPortalProxyReadyCondition] != tc.wantPatch {
				t.Fatalf("condition presence does not match patch=%v", tc.wantPatch)
			}
		})
	}
}

// TestDisableReleasesFinalizerWhenConditionRemovalFails verifies the
// best-effort contract: a persistent status-patch failure during condition
// removal must not block finalizer release, and the condition is retried on
// the next disable-path reconcile.
func TestDisableReleasesFinalizerWhenConditionRemovalFails(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	status, _ := aitenant.Object["status"].(map[string]any)
	conditions, _ := status["conditions"].([]any)
	status["conditions"] = append(conditions, map[string]any{
		"type": ConsumerPortalProxyReadyCondition, "status": "False",
		"reason": "CrashLoopBackOff", "message": "stale",
	})

	r, _ := newReconciler(t, mtc, aitenant, managedProxyDeployment())
	// Fail every AITenant status patch, and count the attempts so the test
	// cannot pass vacuously if disable stops attempting the removal.
	deniedPatches := 0
	r.Client = fake.NewClientBuilder().
		WithScheme(testScheme()).
		WithObjects(mtc, aitenant, managedProxyDeployment()).
		WithStatusSubresource(newAITenant(aitenantOpts{})).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if subResourceName == "status" && obj.GetObjectKind().GroupVersionKind().Kind == "AITenant" {
					deniedPatches++
					return apierrors.NewForbidden(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "aitenants"}, obj.GetName(), errors.New("injected"))
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	if err := r.disable(context.Background(), mtc, "", aitenant); err != nil {
		t.Fatalf("disable returned an error despite best-effort condition removal: %v", err)
	}
	if deniedPatches == 0 {
		t.Fatal("no AITenant status patch was attempted; the condition removal path was not exercised")
	}
	// Re-read from the client: the finalizer release must have persisted,
	// not just mutated the in-memory object.
	updatedMTC := tenant.NewMaasTenantConfig()
	if err := r.Client.Get(context.Background(), client.ObjectKeyFromObject(mtc), updatedMTC); err != nil {
		t.Fatalf("get MaasTenantConfig: %v", err)
	}
	if controllerutil.ContainsFinalizer(updatedMTC, CleanupFinalizer) {
		t.Fatal("finalizer release was not persisted when condition removal failed")
	}
}
