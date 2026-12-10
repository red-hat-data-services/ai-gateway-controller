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
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

func renderTestResources(t *testing.T) []unstructured.Unstructured {
	t.Helper()
	built, err := render.Build(testManifestPath)
	if err != nil {
		t.Fatalf("render.Build: %v", err)
	}
	return Render(built, Params{
		Namespace:           testInfraNamespace,
		DashboardNamespace:  DefaultDashboardNamespace,
		Image:               "quay.io/example/kube-auth-proxy:test",
		OIDCIssuerURL:       testIssuer,
		Hostname:            testHostname,
		OIDCClientID:        "test-client",
		GatewayName:         testGatewayName,
		GatewayNamespace:    testGatewayNamespace,
		GatewayListenerName: "web-secure",
		AuthorinoNamespace:  DefaultAuthorinoNamespace,
		TenantName:          tenant.DefaultAITenantName,
	})
}

func findResource(t *testing.T, resources []unstructured.Unstructured, kind, name string) unstructured.Unstructured {
	t.Helper()
	for _, resource := range resources {
		if resource.GetKind() == kind && resource.GetName() == name {
			return resource
		}
	}
	t.Fatalf("rendered resources missing %s %s", kind, name)
	return unstructured.Unstructured{}
}

func firstNestedMap(t *testing.T, object map[string]any, fields ...string) map[string]any {
	t.Helper()
	values, found, err := unstructured.NestedSlice(object, fields...)
	if err != nil || !found || len(values) == 0 {
		t.Fatalf("nested field %v not found (found=%t err=%v values=%v)", fields, found, err, values)
	}
	value, ok := values[0].(map[string]any)
	if !ok {
		t.Fatalf("nested field %v is not an object: %#v", fields, values[0])
	}
	return value
}

func TestRenderSubstitutesTenantValues(t *testing.T) {
	resources := renderTestResources(t)
	for _, kind := range []string{"Deployment", "Service", "ServiceAccount", "NetworkPolicy"} {
		u := findResource(t, resources, kind, AuthProxyName)
		if u.GetNamespace() != testInfraNamespace || u.GetName() != AuthProxyName {
			t.Errorf("%s = %s/%s, want %s/%s", kind, u.GetNamespace(), u.GetName(), testInfraNamespace, AuthProxyName)
		}
		if u.GetLabels()[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController {
			t.Errorf("%s missing managed-by label: %v", kind, u.GetLabels())
		}
		raw, err := json.Marshal(u.Object)
		if err != nil {
			t.Fatalf("marshal %s: %v", kind, err)
		}
		if strings.Contains(string(raw), "CONSUMER_PORTAL_") {
			t.Errorf("%s still contains an unreplaced token: %s", kind, raw)
		}
	}

	deployment := findResource(t, resources, "Deployment", AuthProxyName)
	containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("Deployment containers = %d, want 1", len(containers))
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		t.Fatalf("container is not an object: %#v", containers[0])
	}
	if container["image"] != "quay.io/example/kube-auth-proxy:test" {
		t.Errorf("image = %v", container["image"])
	}
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	for _, want := range []string{
		"--provider=oidc",
		"--oidc-issuer-url=" + testIssuer,
		"--redirect-url=https://" + testHostname + "/oauth2/callback",
		"--cookie-domain=" + testHostname,
		"--https-address=0.0.0.0:4180",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("auth proxy args missing %q: %v", want, args)
		}
	}

	policy := findResource(t, resources, "NetworkPolicy", AuthProxyName)
	raw, err := json.Marshal(policy.Object)
	if err != nil {
		t.Fatalf("marshal NetworkPolicy: %v", err)
	}
	for _, want := range []string{testGatewayNamespace, testGatewayName, DefaultAuthorinoNamespace} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("NetworkPolicy does not reference %q: %s", want, raw)
		}
	}
}

func TestRenderBuildsConsumerPortalRoutes(t *testing.T) {
	resources := renderTestResources(t)
	portal := findResource(t, resources, "HTTPRoute", PortalRouteName)
	portalHostnames, found, err := unstructured.NestedStringSlice(portal.Object, "spec", "hostnames")
	if found || err != nil || len(portalHostnames) != 0 {
		t.Errorf("portal HTTPRoute hostnames = %v (found=%t, err=%v), want none", portalHostnames, found, err)
	}
	parents, _, _ := unstructured.NestedSlice(portal.Object, "spec", "parentRefs")
	if len(parents) != 1 {
		t.Fatalf("portal parentRefs = %v, want one", parents)
	}
	parent, ok := parents[0].(map[string]any)
	if !ok || parent["name"] != testGatewayName || parent["namespace"] != testGatewayNamespace || parent["sectionName"] != "web-secure" {
		t.Errorf("portal parentRef = %#v", parent)
	}

	rules, _, _ := unstructured.NestedSlice(portal.Object, "spec", "rules")
	if len(rules) != 2 {
		t.Fatalf("portal rules = %d, want 2", len(rules))
	}
	redirect, ok := rules[0].(map[string]any)
	if !ok {
		t.Fatalf("portal redirect rule is not an object: %#v", rules[0])
	}
	redirectPath, _, _ := unstructured.NestedString(firstNestedMap(t, redirect, "matches"), "path", "value")
	redirectTarget, _, _ := unstructured.NestedString(firstNestedMap(t, redirect, "filters"), "requestRedirect", "path", "replaceFullPath")
	if redirectPath != "/maas-portal" || redirectTarget != "/maas-portal/" {
		t.Errorf("bare-prefix redirect = %q -> %q", redirectPath, redirectTarget)
	}
	proxyRule, ok := rules[1].(map[string]any)
	if !ok {
		t.Fatalf("portal backend rule is not an object: %#v", rules[1])
	}
	rewrite, _, _ := unstructured.NestedString(firstNestedMap(t, proxyRule, "filters"), "urlRewrite", "path", "replacePrefixMatch")
	backend := firstNestedMap(t, proxyRule, "backendRefs")
	backendName, _, _ := unstructured.NestedString(backend, "name")
	backendNamespace, _, _ := unstructured.NestedString(backend, "namespace")
	backendPort, _, _ := unstructured.NestedInt64(backend, "port")
	if rewrite != "/" || backendName != PortalServiceName || backendNamespace != DefaultDashboardNamespace || backendPort != 8443 {
		t.Errorf("portal backend = rewrite %q, %s/%s:%d", rewrite, backendNamespace, backendName, backendPort)
	}

	oauth := findResource(t, resources, "HTTPRoute", OAuthRouteName)
	oauthHostnames, found, err := unstructured.NestedStringSlice(oauth.Object, "spec", "hostnames")
	if found || err != nil || len(oauthHostnames) != 0 {
		t.Errorf("oauth HTTPRoute hostnames = %v (found=%t, err=%v), want none", oauthHostnames, found, err)
	}
	oauthRule := firstNestedMap(t, oauth.Object, "spec", "rules")
	oauthPath, _, _ := unstructured.NestedString(firstNestedMap(t, oauthRule, "matches"), "path", "value")
	oauthBackendRef := firstNestedMap(t, oauthRule, "backendRefs")
	oauthBackend, _, _ := unstructured.NestedString(oauthBackendRef, "name")
	oauthPort, _, _ := unstructured.NestedInt64(oauthBackendRef, "port")
	if oauthPath != "/oauth2" || oauthBackend != AuthProxyName || oauthPort != 4180 {
		t.Errorf("oauth backend = path %q, %s:%d", oauthPath, oauthBackend, oauthPort)
	}

	grant := findResource(t, resources, "ReferenceGrant", PortalRouteName)
	if grant.GetAPIVersion() != "gateway.networking.k8s.io/v1beta1" {
		t.Errorf("ReferenceGrant apiVersion = %s, want gateway.networking.k8s.io/v1beta1", grant.GetAPIVersion())
	}
	fromNamespace, _, _ := unstructured.NestedString(firstNestedMap(t, grant.Object, "spec", "from"), "namespace")
	toName, _, _ := unstructured.NestedString(firstNestedMap(t, grant.Object, "spec", "to"), "name")
	if grant.GetNamespace() != DefaultDashboardNamespace || fromNamespace != testInfraNamespace || toName != PortalServiceName {
		t.Errorf("ReferenceGrant = %s/%s from %s to %s", grant.GetNamespace(), grant.GetName(), fromNamespace, toName)
	}
}

func TestRenderBuildsBackendTLS(t *testing.T) {
	resources := renderTestResources(t)
	cases := []struct {
		name string
		host string
		port int64
	}{
		{name: PortalRouteName, host: PortalServiceName + "." + DefaultDashboardNamespace + ".svc.cluster.local", port: 8443},
		{name: AuthProxyName, host: AuthProxyName + "." + testInfraNamespace + ".svc.cluster.local", port: 4180},
	}
	for _, tc := range cases {
		rule := findResource(t, resources, "DestinationRule", tc.name+"-backend-tls")
		host, _, _ := unstructured.NestedString(rule.Object, "spec", "host")
		portSetting := firstNestedMap(t, rule.Object, "spec", "trafficPolicy", "portLevelSettings")
		port, _, _ := unstructured.NestedInt64(portSetting, "port", "number")
		mode, _, _ := unstructured.NestedString(portSetting, "tls", "mode")
		sni, _, _ := unstructured.NestedString(portSetting, "tls", "sni")
		if rule.GetNamespace() != testGatewayNamespace || host != tc.host || port != tc.port || mode != "SIMPLE" || sni != tc.host {
			t.Errorf("DestinationRule %s = %s/%s host=%q port=%d mode=%q sni=%q",
				tc.name, rule.GetNamespace(), rule.GetName(), host, port, mode, sni)
		}
	}
}

func TestRenderRedisSessionArgs(t *testing.T) {
	// Without a Redis URL the proxy keeps cookie sessions.
	resources := renderTestResources(t)
	deployment := findResource(t, resources, "Deployment", AuthProxyName)
	container := firstNestedMap(t, deployment.Object, "spec", "template", "spec", "containers")
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	for _, arg := range args {
		if strings.HasPrefix(arg, "--session-store-type") || strings.HasPrefix(arg, "--redis-") {
			t.Errorf("cookie-session deployment has redis arg %q", arg)
		}
	}

	// With one, the proxy points at the customer's Redis and the hash rolls
	// the pod on connection changes.
	resources = Render(resources, Params{
		Namespace:          testInfraNamespace,
		DashboardNamespace: DefaultDashboardNamespace,
		GatewayName:        testGatewayName,
		GatewayNamespace:   testGatewayNamespace,
		OIDCIssuerURL:      testIssuer,
		OIDCClientID:       "test-client",
		RedisConnectionURL: "redis://redis.kuadrant-system.svc:6379",
		RedisHash:          "abc123",
	})
	deployment = findResource(t, resources, "Deployment", AuthProxyName)
	container = firstNestedMap(t, deployment.Object, "spec", "template", "spec", "containers")
	env, _, _ := unstructured.NestedSlice(container, "env")
	var storeType, urlRef, passwordRef bool
	for _, e := range env {
		m, _ := e.(map[string]any)
		ref, _, _ := unstructured.NestedMap(m, "valueFrom", "secretKeyRef")
		if m["name"] == "OAUTH2_PROXY_SESSION_STORE_TYPE" {
			storeType = m["value"] == "redis"
		}
		if m["name"] == "OAUTH2_PROXY_REDIS_CONNECTION_URL" {
			urlRef = ref["name"] == RedisSecretName && ref["key"] == "connection-url"
		}
		if m["name"] == "OAUTH2_PROXY_REDIS_PASSWORD" {
			passwordRef = ref["name"] == RedisSecretName && ref["key"] == "password" && ref["optional"] == true
		}
	}
	if !storeType || !urlRef || !passwordRef {
		t.Errorf("redis env config: storeType=%v url=%v password=%v", storeType, urlRef, passwordRef)
	}
	// The redis settings must not appear as container arguments: $(VAR)
	// expansion breaks passwordless Redis and exposes credentials in argv.
	args, _, _ = unstructured.NestedStringSlice(container, "args")
	for _, arg := range args {
		if strings.HasPrefix(arg, "--redis-") || strings.HasPrefix(arg, "--session-store-type") {
			t.Errorf("redis setting passed as argument: %q", arg)
		}
	}
	hash, _, _ := unstructured.NestedString(deployment.Object,
		"spec", "template", "metadata", "annotations", RedisHashAnnotation)
	if hash != "abc123" {
		t.Errorf("redis hash annotation = %q, want abc123", hash)
	}
}

func TestRenderStripsClientIdentityHeaders(t *testing.T) {
	resources := renderTestResources(t)
	route := findResource(t, resources, "HTTPRoute", PortalRouteName)
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	if len(rules) < 2 {
		t.Fatalf("portal route has %d rules, want 2", len(rules))
	}
	prefixRule, ok := rules[1].(map[string]any)
	if !ok {
		t.Fatalf("portal route rule 1 is %T, want map", rules[1])
	}
	filters, found, _ := unstructured.NestedSlice(prefixRule, "filters")
	if !found {
		t.Fatal("portal route rule 1 has no filters")
	}
	var removed []string
	var cacheControl string
	for _, f := range filters {
		filter, ok := f.(map[string]any)
		if !ok {
			continue
		}
		if filter["type"] == "RequestHeaderModifier" {
			removed, _, _ = unstructured.NestedStringSlice(filter, "requestHeaderModifier", "remove")
		}
		if filter["type"] == "ResponseHeaderModifier" {
			sets, _, _ := unstructured.NestedSlice(filter, "responseHeaderModifier", "set")
			for _, s := range sets {
				if m, ok := s.(map[string]any); ok && m["name"] == "Cache-Control" {
					if value, ok := m["value"].(string); ok {
						cacheControl = value
					}
				}
			}
		}
	}
	// Headers the AuthPolicy does not inject. Policy-injected headers are
	// overwritten after this route filter, so they must not be removed here.
	want := []string{
		"x-auth-request-preferred-username", "x-auth-request-groups", "x-auth-request-access-token",
		"x-forwarded-user", "x-forwarded-email", "x-forwarded-groups", "x-forwarded-preferred-username",
		"x-maas-group", "x-maas-keyname", "x-maas-organization-id", "x-maas-orgid",
		"x-maas-roles", "x-maas-subscription-rate-limit-id", "x-maas-username",
	}
	if len(removed) != len(want) {
		t.Fatalf("strip list = %v, want %v", removed, want)
	}
	for i := range want {
		if removed[i] != want[i] {
			t.Errorf("strip list[%d] = %q, want %q", i, removed[i], want[i])
		}
	}
	if cacheControl != "no-store" {
		t.Errorf("route Cache-Control = %q, want no-store", cacheControl)
	}
}

// tenantHeaderValues returns the values a route rule's RequestHeaderModifier
// sets for the named header (empty when the rule sets none).
func tenantHeaderValues(rule map[string]any, header string) []string {
	filters, _, _ := unstructured.NestedSlice(rule, "filters")
	var values []string
	for _, f := range filters {
		filter, ok := f.(map[string]any)
		if !ok || filter["type"] != "RequestHeaderModifier" {
			continue
		}
		sets, _, _ := unstructured.NestedSlice(filter, "requestHeaderModifier", "set")
		for _, s := range sets {
			if m, ok := s.(map[string]any); ok && m["name"] == header {
				value, _ := m["value"].(string)
				values = append(values, value)
			}
		}
	}
	return values
}

// setsNoTenantHeaders reports whether a rule sets none of the tenant headers.
func setsNoTenantHeaders(rule map[string]any) bool {
	for _, header := range []string{"x-maas-tenant", "x-maas-api-url"} {
		if len(tenantHeaderValues(rule, header)) != 0 {
			return false
		}
	}
	return true
}

func TestRenderSetsTenantHeadersOnPortalRule(t *testing.T) {
	resources := renderTestResources(t)

	// The proxy rule sets the tenant and its maas-api URL for the BFF.
	portal := findResource(t, resources, "HTTPRoute", PortalRouteName)
	rules, _, _ := unstructured.NestedSlice(portal.Object, "spec", "rules")
	if len(rules) != 2 {
		t.Fatalf("portal route has %d rules, want 2", len(rules))
	}
	prefixRule, ok := rules[1].(map[string]any)
	if !ok {
		t.Fatalf("portal route rule 1 is %T, want map", rules[1])
	}
	if values := tenantHeaderValues(prefixRule, "x-maas-tenant"); !slices.Equal(values, []string{tenant.DefaultAITenantName}) {
		t.Errorf("proxy rule x-maas-tenant = %v, want [%s]", values, tenant.DefaultAITenantName)
	}
	wantURL := "https://" + testHostname + "/maas-api"
	if values := tenantHeaderValues(prefixRule, "x-maas-api-url"); !slices.Equal(values, []string{wantURL}) {
		t.Errorf("proxy rule x-maas-api-url = %v, want [%s]", values, wantURL)
	}

	// The bare-prefix redirect rule doesn't set the headers.
	redirectRule, ok := rules[0].(map[string]any)
	if !ok {
		t.Fatalf("portal route rule 0 is %T, want map", rules[0])
	}
	if !setsNoTenantHeaders(redirectRule) {
		t.Errorf("redirect rule sets tenant headers")
	}

	// The oauth2 route never carries them.
	oauth := findResource(t, resources, "HTTPRoute", OAuthRouteName)
	oauthRules, _, _ := unstructured.NestedSlice(oauth.Object, "spec", "rules")
	for i, r := range oauthRules {
		rule, ok := r.(map[string]any)
		if !ok {
			continue
		}
		if !setsNoTenantHeaders(rule) {
			t.Errorf("oauth2 rule %d sets tenant headers", i)
		}
	}
}

func TestRenderBuildsExtProcBypass(t *testing.T) {
	resources := renderTestResources(t)
	filter := findResource(t, resources, "EnvoyFilter", "maas-consumer-portal-extproc-bypass")
	// EnvoyFilters are gateway-namespace objects, like the DestinationRules.
	if filter.GetNamespace() != testGatewayNamespace {
		t.Errorf("EnvoyFilter namespace = %s, want %s", filter.GetNamespace(), testGatewayNamespace)
	}
	patches, _, _ := unstructured.NestedSlice(filter.Object, "spec", "configPatches")
	// Istio names Gateway API route rules "<namespace>.<HTTPRoute-name>.<rule-index>".
	// The expected names are DERIVED from the rendered HTTPRoutes, not
	// hardcoded, so adding, removing, or reordering a rule in
	// httproutes.yaml without updating envoyfilter.yaml fails here instead
	// of silently dropping a bypass.
	wantNames := map[string]bool{}
	for _, resource := range resources {
		if resource.GetKind() != "HTTPRoute" {
			continue
		}
		if name := resource.GetName(); name != PortalRouteName && name != OAuthRouteName {
			continue
		}
		rules, _, _ := unstructured.NestedSlice(resource.Object, "spec", "rules")
		for i := range rules {
			wantNames[testInfraNamespace+"."+resource.GetName()+"."+strconv.Itoa(i)] = true
		}
	}
	if len(patches) != len(wantNames) {
		t.Fatalf("EnvoyFilter has %d configPatches, want %d (one per portal route rule): %v",
			len(patches), len(wantNames), wantNames)
	}
	gotNames := map[string]bool{}
	for _, patch := range patches {
		patchMap, ok := patch.(map[string]any)
		if !ok {
			t.Fatalf("configPatch is %T, want map", patch)
		}
		name, _, _ := unstructured.NestedString(patchMap, "match", "routeConfiguration", "vhost", "route", "name")
		gotNames[name] = true
		for _, filterName := range []string{"envoy.filters.http.ext_proc.ipp-pre", "envoy.filters.http.ext_proc.ipp"} {
			disabled, _, _ := unstructured.NestedBool(patchMap, "patch", "value", "typed_per_filter_config", filterName, "disabled")
			if !disabled {
				t.Errorf("patch for %q does not disable %s", name, filterName)
			}
		}
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Errorf("patch route names = %v, want %v", gotNames, wantNames)
	}
	// The workload selector must track the tenant gateway.
	selector, _, _ := unstructured.NestedString(filter.Object, "spec", "workloadSelector", "labels", "gateway.networking.k8s.io/gateway-name")
	if selector != testGatewayName {
		t.Errorf("workloadSelector gateway = %q, want %q", selector, testGatewayName)
	}
}

func TestRenderBuildsAuthPolicies(t *testing.T) {
	resources := renderTestResources(t)
	anonymous := findResource(t, resources, "AuthPolicy", OAuthRouteName+"-anonymous")
	anonymousTarget, _, _ := unstructured.NestedString(anonymous.Object, "spec", "targetRef", "name")
	if anonymousTarget != OAuthRouteName || anonymous.GetNamespace() != testInfraNamespace {
		t.Errorf("anonymous AuthPolicy target = %s in %s", anonymousTarget, anonymous.GetNamespace())
	}

	session := findResource(t, resources, "AuthPolicy", "maas-consumer-portal-session")
	sessionTarget, _, _ := unstructured.NestedString(session.Object, "spec", "targetRef", "name")
	rego, _, _ := unstructured.NestedString(session.Object, "spec", "rules", "authorization", "session-and-identity", "opa", "rego")
	requireSessionPattern := firstNestedMap(t, session.Object,
		"spec", "rules", "authorization", "require-auth", "patternMatching", "patterns")
	requireSession, _, _ := unstructured.NestedString(requireSessionPattern, "predicate")
	location, locationFound, locationErr := unstructured.NestedString(session.Object,
		"spec", "rules", "response", "unauthorized", "headers", "Location", "expression")
	raw, err := json.Marshal(session.Object)
	if err != nil {
		t.Fatalf("marshal session AuthPolicy: %v", err)
	}
	if sessionTarget != PortalRouteName || session.GetNamespace() != testInfraNamespace {
		t.Errorf("session AuthPolicy target = %s in %s", sessionTarget, session.GetNamespace())
	}
	browserRule, found, err := unstructured.NestedMap(session.Object,
		"spec", "rules", "authentication", "browser")
	if !found || err != nil {
		t.Fatalf("browser authentication rule not found: found=%t err=%v", found, err)
	}
	anonymousRule, ok := browserRule["anonymous"].(map[string]any)
	if !ok || len(anonymousRule) != 0 {
		t.Errorf("browser authentication anonymous = %#v, want empty object", browserRule["anonymous"])
	}
	wantProxyURL := "https://" + AuthProxyName + "." + testInfraNamespace + ".svc.cluster.local:4180/oauth2/auth"
	if !strings.Contains(rego, `"url": "`+wantProxyURL+`"`) || !strings.Contains(string(raw), `"code":302`) {
		t.Errorf("session AuthPolicy proxy URL or redirect is wrong: url present=%t",
			strings.Contains(rego, wantProxyURL))
	}
	for _, want := range []string{
		"x-forwarded-id-token",
		"x-forwarded-access-token",
		"x-maas-identity",
		"/oauth2/start?rd=",
		"allow = true",
		"login_location := sprintf",
		"urlquery.encode(input.context.request.http.path)",
		"{200, 202}[response.status_code]",
		"no-store",
		"/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt",
		// RHAI-10610: dual auth, identity building, and the header contract.
		// The issuer and client-id placeholders are substituted, so assert
		// their values: the test issuer appears in the JWT rule and the
		// client-bound azp predicate, and the client id in the latter.
		"issuerUrl\":\"https://keycloak.apps.example.com/realms/tenant-a",
		"azp == 'test-client",
		"io.jwt.decode",
		`identity_claims = claims`,
		`json.marshal({"source": "oidc", "claims": forwarded_claims})`,
		"application_cookies",
		"_maas_consumer_proxy",
		"Invalid bearer token",
	} {
		if !strings.Contains(rego, want) && !strings.Contains(string(raw), want) {
			t.Errorf("session AuthPolicy missing %q", want)
		}
	}
	if requireSession != "auth.authorization['session-and-identity'].identity.authenticated" {
		t.Errorf("session requirement = %q", requireSession)
	}
	if !locationFound || locationErr != nil {
		t.Errorf("session redirect expression = %q found=%t err=%v", location, locationFound, locationErr)
	}
	if !strings.Contains(location, "login_location") || !strings.Contains(location, "/oauth2/start?rd=%2Fmaas-portal%2F") {
		t.Errorf("session redirect expression = %q, want login_location with fallback", location)
	}
}

func TestRenderForwardsRawPortalClaims(t *testing.T) {
	resources := renderTestResources(t)
	session := findResource(t, resources, "AuthPolicy", "maas-consumer-portal-session")
	rego, _, _ := unstructured.NestedString(session.Object,
		"spec", "rules", "authorization", "session-and-identity", "opa", "rego")
	for _, want := range []string{
		`"iss": object.get(identity_claims, "iss", "")`,
		`"sub": object.get(identity_claims, "sub", "")`,
		`"aud": object.get(identity_claims, "aud", "")`,
		`"azp": object.get(identity_claims, "azp", "")`,
		`"groups": object.get(identity_claims, "groups", [])`,
		`org_id := object.get(identity_claims, "org_id", null)`,
		`is_string(org_id)`,
		`"org_id": org_id`,
		`"org_name": object.get(identity_claims, "org_name", "")`,
		`"roles": object.get(identity_claims, "roles", [])`,
	} {
		if !strings.Contains(rego, want) {
			t.Errorf("session AuthPolicy missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"organization_claims",
		"group_header_values",
		"system:authenticated",
	} {
		if strings.Contains(rego, unwanted) {
			t.Errorf("session AuthPolicy must not contain %q", unwanted)
		}
	}
	successHeaders, found, err := unstructured.NestedMap(session.Object,
		"spec", "rules", "response", "success", "headers")
	if !found || err != nil {
		t.Fatalf("success response headers not found: found=%t err=%v", found, err)
	}
	for _, unwanted := range []string{
		"x-maas-username",
		"x-maas-group",
		"x-maas-organization-id",
		"x-maas-orgid",
		"x-maas-roles",
	} {
		if _, exists := successHeaders[unwanted]; exists {
			t.Errorf("success response headers must not contain %q", unwanted)
		}
	}
	identityHeader, ok := successHeaders["x-maas-identity"].(map[string]any)
	if !ok {
		t.Fatalf("success response headers missing x-maas-identity: %#v", successHeaders)
	}
	expression, _, _ := unstructured.NestedString(identityHeader, "plain", "expression")
	if expression != "auth.authorization['session-and-identity'].identity_header" {
		t.Errorf("x-maas-identity expression = %q", expression)
	}
}

func TestListenerHostname(t *testing.T) {
	cases := map[string]struct {
		listeners []map[string]any
		want      string
	}{
		"https listener": {listeners: []map[string]any{httpsListener(testHostname)}, want: testHostname},
		"skips wildcard and http": {listeners: []map[string]any{
			httpsListener("*.apps.example.com"),
			{"name": "http", "protocol": "HTTP", "hostname": "plain.example.com"},
			httpsListener(testHostname),
		}, want: testHostname},
		"no hostname": {listeners: []map[string]any{{"name": "https", "protocol": "HTTPS"}}, want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ListenerHostname(newGateway(tc.listeners...)); got != tc.want {
				t.Errorf("ListenerHostname = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPortalEnabledDefaultsTrue(t *testing.T) {
	if !PortalEnabled(newAITenant(aitenantOpts{})) {
		t.Error("consumer portal should default to enabled")
	}
	if PortalEnabled(newAITenant(aitenantOpts{portalDisabled: true})) {
		t.Error("consumerPortal.enabled=false was ignored")
	}
}

func TestRenderAddsProviderCAFilesPerKey(t *testing.T) {
	built, err := render.Build(testManifestPath)
	if err != nil {
		t.Fatalf("render.Build: %v", err)
	}
	argsFor := func(keys []string) []string {
		for _, u := range Render(built, Params{Namespace: testInfraNamespace, ProviderCAKeys: keys}) {
			if u.GetKind() != "Deployment" {
				continue
			}
			containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
			container, ok := containers[0].(map[string]any)
			if !ok {
				t.Fatalf("container is not an object: %#v", containers[0])
			}
			args, _, _ := unstructured.NestedStringSlice(container, "args")
			return args
		}
		t.Fatal("no Deployment rendered")
		return nil
	}

	if args := argsFor([]string{"ca-bundle.crt"}); !slices.Contains(args, "--provider-ca-file=/etc/pki/odh-trusted-ca/ca-bundle.crt") ||
		slices.Contains(args, "--provider-ca-file=/etc/pki/odh-trusted-ca/odh-ca-bundle.crt") {
		t.Errorf("args for [ca-bundle.crt] = %v", args)
	}
	for _, arg := range argsFor(nil) {
		if strings.HasPrefix(arg, "--provider-ca-file=") {
			t.Errorf("unexpected %q without CA keys", arg)
		}
	}
}

func TestRenderSetsCABundleHashAnnotation(t *testing.T) {
	built, err := render.Build(testManifestPath)
	if err != nil {
		t.Fatalf("render.Build: %v", err)
	}
	params := Params{
		Namespace:    testInfraNamespace,
		CABundleHash: "ca-bundle-hash",
	}
	deployment := unstructured.Unstructured{}
	for _, u := range Render(built, params) {
		if u.GetKind() == "Deployment" {
			deployment = u
			break
		}
	}
	hash, _, _ := unstructured.NestedString(deployment.Object,
		"spec", "template", "metadata", "annotations", CABundleHashAnnotation)
	if hash != "ca-bundle-hash" {
		t.Errorf("CA bundle hash annotation = %q, want ca-bundle-hash", hash)
	}

	params.CABundleHash = ""
	for _, u := range Render(built, params) {
		if u.GetKind() != "Deployment" {
			continue
		}
		hash, found, _ := unstructured.NestedString(u.Object,
			"spec", "template", "metadata", "annotations", CABundleHashAnnotation)
		if found || hash != "" {
			t.Errorf("empty CA bundle hash rendered annotation %q", hash)
		}
	}
}
