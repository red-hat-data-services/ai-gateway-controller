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
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/constants"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

const testOpenShiftManifestPath = "../../config/manifests/consumer-portal/openshift"

func clusterAuthenticationObject(authType string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkClusterAuthentication)
	u.SetName(clusterAuthenticationName)
	u.Object["spec"] = map[string]any{"type": authType}
	return u
}

// clusterAuthenticationWithIssuer is a cluster Authentication that carries
// a service account issuer.
func clusterAuthenticationWithIssuer(authType, issuer string) *unstructured.Unstructured {
	u := clusterAuthenticationObject(authType)
	u.Object["spec"] = map[string]any{"type": authType, "serviceAccountIssuer": issuer}
	return u
}

// The TokenReview audience is the discovered service account issuer, with
// the default as fallback when it is not set.
func TestClusterAuthenticationTokenReviewAudience(t *testing.T) {
	cases := map[string]struct {
		objects []client.Object
		want    string
	}{
		"issuer discovered": {
			objects: []client.Object{clusterAuthenticationWithIssuer("IntegratedOAuth", "https://api.hcp.example.com:6443")},
			want:    "https://api.hcp.example.com:6443",
		},
		"empty issuer falls back to the default": {
			objects: []client.Object{clusterAuthenticationObject("")},
			want:    DefaultTokenReviewAudience,
		},
		"no Authentication config falls back to the default": {
			want: DefaultTokenReviewAudience,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := newReconciler(t, tc.objects...)
			auth, err := r.clusterAuthentication(context.Background())
			if err != nil {
				t.Fatalf("clusterAuthentication: %v", err)
			}
			if got := auth.tokenReviewAudience(); got != tc.want {
				t.Errorf("tokenReviewAudience = %q, want %q", got, tc.want)
			}
		})
	}
}

func getOAuthClient(t *testing.T, c client.Client, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvkOAuthClient)
	err := c.Get(context.Background(), types.NamespacedName{Name: name}, u)
	return u, err
}

func getAITenant(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	u := tenant.NewAITenant()
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testAITenantNS, Name: tenant.DefaultAITenantName}, u); err != nil {
		t.Fatalf("get AITenant: %v", err)
	}
	return u
}

func proxyCondition(aitenant *unstructured.Unstructured) map[string]any {
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	for _, condition := range conditions {
		if cm, ok := condition.(map[string]any); ok && cm["type"] == ConsumerPortalProxyReadyCondition {
			return cm
		}
	}
	return nil
}

func containerArgs(t *testing.T, deployment *unstructured.Unstructured) []string {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 {
		t.Fatal("deployment has no containers")
	}
	container, _ := containers[0].(map[string]any)
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	return args
}

func TestPortalMode(t *testing.T) {
	cases := map[string]struct {
		aitenant *unstructured.Unstructured
		auth     clusterAuth
		want     Mode
		wantOK   bool
	}{
		"OIDC issuer wins on an OpenShift OAuth cluster": {
			aitenant: newAITenant(aitenantOpts{issuer: testIssuer}),
			auth:     clusterAuth{openShiftOAuth: true},
			want:     ModeOIDC, wantOK: true,
		},
		"OIDC issuer on an external-OIDC cluster": {
			aitenant: newAITenant(aitenantOpts{issuer: testIssuer}),
			auth:     clusterAuth{authType: "OIDC"},
			want:     ModeOIDC, wantOK: true,
		},
		"no issuer falls back to OpenShift sign-in": {
			aitenant: newAITenant(aitenantOpts{}),
			auth:     clusterAuth{openShiftOAuth: true},
			want:     ModeOpenShift, wantOK: true,
		},
		"no issuer and no OpenShift OAuth server": {
			aitenant: newAITenant(aitenantOpts{}),
			auth:     clusterAuth{authType: "OIDC"},
			wantOK:   false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok := portalMode(tc.aitenant, tc.auth)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("portalMode = (%q, %t), want (%q, %t)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestClusterAuthenticationTypes(t *testing.T) {
	cases := map[string]struct {
		objects []client.Object
		want    bool
	}{
		"default (empty) type is integrated OAuth": {objects: []client.Object{clusterAuthenticationObject("")}, want: true},
		"IntegratedOAuth":                          {objects: []client.Object{clusterAuthenticationObject("IntegratedOAuth")}, want: true},
		"external OIDC":                            {objects: []client.Object{clusterAuthenticationObject("OIDC")}, want: false},
		"None":                                     {objects: []client.Object{clusterAuthenticationObject("None")}, want: false},
		"no Authentication config":                 {want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := newReconciler(t, tc.objects...)
			auth, err := r.clusterAuthentication(context.Background())
			if err != nil {
				t.Fatalf("clusterAuthentication: %v", err)
			}
			if auth.openShiftOAuth != tc.want {
				t.Errorf("openShiftOAuth = %t, want %t", auth.openShiftOAuth, tc.want)
			}
		})
	}
}

func renderOpenShiftResources(t *testing.T, paramOpts ...func(*Params)) []unstructured.Unstructured {
	t.Helper()
	built, err := render.Build(testOpenShiftManifestPath)
	if err != nil {
		t.Fatalf("render.Build: %v", err)
	}
	params := Params{
		Namespace:           testInfraNamespace,
		DashboardNamespace:  DefaultDashboardNamespace,
		Image:               "quay.io/example/kube-auth-proxy:test",
		Hostname:            testHostname,
		GatewayName:         testGatewayName,
		GatewayNamespace:    testGatewayNamespace,
		GatewayListenerName: "web-secure",
		AuthorinoNamespace:  DefaultAuthorinoNamespace,
		RefreshInterval:     DefaultRefreshInterval,
		CookieExpire:        DefaultCookieExpire,
	}
	for _, opt := range paramOpts {
		opt(&params)
	}
	return Render(built, params)
}

func TestRenderOpenShiftDeployment(t *testing.T) {
	resources := renderOpenShiftResources(t)
	deployment := findResource(t, resources, "Deployment", AuthProxyName)
	args := containerArgs(t, &deployment)
	for _, want := range []string{
		"--provider=openshift",
		"--scope=user:full",
		"--pass-access-token=true",
		"--set-xauthrequest=true",
		"--redirect-url=https://" + testHostname + "/oauth2/callback",
		"--cookie-domain=" + testHostname,
		"--cookie-name=_maas_consumer_proxy",
		"--cookie-expire=" + DefaultCookieExpire.String(),
		"--cookie-refresh=" + DefaultRefreshInterval.String(),
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args missing %q: %v", want, args)
		}
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--oidc-") || strings.HasPrefix(arg, "--provider-ca-file") || arg == "--provider=oidc" {
			t.Errorf("OpenShift-mode proxy carries OIDC argument %q", arg)
		}
		if strings.Contains(arg, "CONSUMER_PORTAL_") {
			t.Errorf("unsubstituted token in %q", arg)
		}
	}
	automount, found, _ := unstructured.NestedBool(deployment.Object, "spec", "template", "spec", "automountServiceAccountToken")
	if !found || !automount {
		t.Errorf("automountServiceAccountToken = %t (found=%t), want true: the provider trusts the service account CA", automount, found)
	}
	raw, err := json.Marshal(deployment.Object)
	if err != nil {
		t.Fatalf("marshal Deployment: %v", err)
	}
	if strings.Count(string(raw), `"name":"`+OAuthCredentialsSecretName+`"`) != 3 ||
		strings.Contains(string(raw), `"name":"`+CredentialsSecretName+`"`) {
		t.Errorf("proxy env must read all three credentials from %s only: %s", OAuthCredentialsSecretName, raw)
	}
}

func TestRenderOpenShiftSessionAuthPolicy(t *testing.T) {
	resources := renderOpenShiftResources(t)
	session := findResource(t, resources, "AuthPolicy", "maas-consumer-portal-session")
	authentication, _, _ := unstructured.NestedMap(session.Object, "spec", "rules", "authentication")
	if _, ok := authentication["direct-jwt"]; ok {
		t.Error("OpenShift mode must not validate the direct token as a JWT")
	}
	// The TokenReview audience must be explicit (Authorino falls back to the
	// protected service's host name without one, which no token carries) and
	// must come from the cluster's service account issuer rather than a
	// hardcoded value.
	audiences, found, _ := unstructured.NestedStringSlice(session.Object,
		"spec", "rules", "authentication", "direct-token", "kubernetesTokenReview", "audiences")
	if !found || !slices.Equal(audiences, []string{DefaultTokenReviewAudience}) {
		t.Errorf("direct-token TokenReview audiences = %v (found=%t), want the default %q",
			audiences, found, DefaultTokenReviewAudience)
	}
	// A discovered service account issuer is rendered instead of the default.
	withIssuer := renderOpenShiftResources(t, func(p *Params) {
		p.TokenReviewAudience = "https://api.hcp.example.com:6443"
	})
	session = findResource(t, withIssuer, "AuthPolicy", "maas-consumer-portal-session")
	audiences, _, _ = unstructured.NestedStringSlice(session.Object,
		"spec", "rules", "authentication", "direct-token", "kubernetesTokenReview", "audiences")
	if !slices.Equal(audiences, []string{"https://api.hcp.example.com:6443"}) {
		t.Errorf("direct-token TokenReview audiences = %v, want the discovered issuer", audiences)
	}
	if _, ok := authentication["browser"]; !ok {
		t.Error("browser session rule is missing")
	}
	authorization, _, _ := unstructured.NestedMap(session.Object, "spec", "rules", "authorization")
	if _, ok := authorization["client-bound"]; ok {
		t.Error("OpenShift tokens carry no iss/azp; the client-bound rule must be removed")
	}
	if _, ok := authorization["require-auth"]; !ok {
		t.Error("require-auth rule is missing")
	}
	rego, _, _ := unstructured.NestedString(session.Object, "spec", "rules", "authorization", "session-and-identity", "opa", "rego")
	wantProxyURL := "https://" + AuthProxyName + "." + testInfraNamespace + ".svc.cluster.local:4180/oauth2/auth"
	for _, want := range []string{
		`"url": "` + wantProxyURL + `"`,
		`json.marshal({"source": "openshift"`,
		"x-auth-request-access-token",
		"x-auth-request-groups",
		"login_location := sprintf",
		"application_cookies",
		"_maas_consumer_proxy",
	} {
		if !strings.Contains(rego, want) {
			t.Errorf("OpenShift rego missing %q", want)
		}
	}
	if strings.Contains(rego, "io.jwt.decode") || strings.Contains(rego, `"source": "oidc"`) {
		t.Error("OpenShift rego must not decode opaque tokens as JWTs or claim an OIDC source")
	}
	// The response contract the BFF depends on is unchanged.
	headers, _, _ := unstructured.NestedMap(session.Object, "spec", "rules", "response", "success", "headers")
	for _, header := range []string{"authorization", "x-forwarded-access-token", "x-forwarded-id-token", "x-maas-identity", "x-auth-request-user"} {
		if _, ok := headers[header]; !ok {
			t.Errorf("response header %q is missing", header)
		}
	}
}

// evalCELPredicate compiles and evaluates an AuthPolicy CEL predicate against
// an Authorino-style auth context, as Authorino does for when/patternMatching.
func evalCELPredicate(t *testing.T, predicate string, auth map[string]any) bool {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("auth", cel.DynType))
	if err != nil {
		t.Fatalf("cel env: %v", err)
	}
	ast, issues := env.Compile(predicate)
	if issues != nil && issues.Err() != nil {
		t.Fatalf("compile %q: %v", predicate, issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("program %q: %v", predicate, err)
	}
	out, _, err := program.Eval(map[string]any{"auth": auth})
	if err != nil {
		t.Fatalf("eval %q: %v", predicate, err)
	}
	result, ok := out.Value().(bool)
	if !ok {
		t.Fatalf("predicate %q returned %T, want bool", predicate, out.Value())
	}
	return result
}

// The direct-token path accepts only OpenShift OAuth access tokens (people),
// not service account tokens, which also pass a TokenReview. The identity
// shapes mirror a TokenReview status as Authorino exposes it.
func TestOpenShiftDirectTokenAcceptsOnlyOAuthTokens(t *testing.T) {
	session := findResource(t, renderOpenShiftResources(t), "AuthPolicy", "maas-consumer-portal-session")
	rule, found, err := unstructured.NestedMap(session.Object, "spec", "rules", "authorization", "openshift-oauth-token")
	if !found || err != nil {
		t.Fatalf("openshift-oauth-token rule missing (found=%t err=%v)", found, err)
	}
	when, whenOK := firstNestedMap(t, rule, "when")["predicate"].(string)
	pattern, patternOK := firstNestedMap(t, rule, "patternMatching", "patterns")["predicate"].(string)
	if !whenOK || !patternOK {
		t.Fatalf("openshift-oauth-token predicates are not strings: %v", rule)
	}

	cases := map[string]struct {
		identity    map[string]any
		wantApplied bool
		wantAllowed bool
	}{
		"OpenShift OAuth access token": {
			identity: map[string]any{"authenticated": true, "user": map[string]any{
				"username": "alice", "groups": []any{"system:authenticated:oauth"},
				"extra": map[string]any{"scopes.authorization.openshift.io": []any{"user:full"}},
			}},
			wantApplied: true, wantAllowed: true,
		},
		"service account token with pod claims": {
			identity: map[string]any{"authenticated": true, "user": map[string]any{
				"username": "system:serviceaccount:team-a:default",
				"extra":    map[string]any{"authentication.kubernetes.io/pod-name": []any{"app-1"}},
			}},
			wantApplied: true, wantAllowed: false,
		},
		"service account token without extra": {
			identity: map[string]any{"authenticated": true, "user": map[string]any{
				"username": "system:serviceaccount:team-a:default",
			}},
			wantApplied: true, wantAllowed: false,
		},
		"anonymous browser identity is not checked here": {
			identity:    map[string]any{"anonymous": true},
			wantApplied: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			auth := map[string]any{"identity": tc.identity}
			applied := evalCELPredicate(t, when, auth)
			if applied != tc.wantApplied {
				t.Fatalf("when = %t, want %t", applied, tc.wantApplied)
			}
			if !applied {
				return
			}
			if allowed := evalCELPredicate(t, pattern, auth); allowed != tc.wantAllowed {
				t.Errorf("pattern = %t, want %t", allowed, tc.wantAllowed)
			}
		})
	}
}

func openShiftModeReconciler(t *testing.T, extra ...client.Object) (*Reconciler, *recorder) {
	t.Helper()
	objects := append([]client.Object{
		newMTC(tenant.DefaultAITenantName, testInfraNamespace),
		newAITenant(aitenantOpts{}),
		newGateway(httpsListener(testHostname)),
		dashboardService(),
		clusterAuthenticationObject(""),
	}, extra...)
	r, rec := newReconciler(t, objects...)
	r.OpenShiftManifestPath = testOpenShiftManifestPath
	return r, rec
}

func TestReconcileOpenShiftModeDeploysPortal(t *testing.T) {
	// The trusted CA bundle is present but must not be passed to the
	// OpenShift provider: a --provider-ca-file replaces the service account
	// CA the provider needs to reach the API server.
	r, rec := openShiftModeReconciler(t, trustedCABundle("abc"))

	res := reconcileMTC(t, r)

	if res.RequeueAfter != r.ResyncInterval {
		t.Fatalf("RequeueAfter = %v, want resync %v (applied=%v)", res.RequeueAfter, r.ResyncInterval, rec.applied)
	}
	deployment := rec.objects["Deployment"]
	if deployment == nil {
		t.Fatal("auth proxy Deployment was not applied")
	}
	args := containerArgs(t, deployment)
	if !slices.Contains(args, "--provider=openshift") {
		t.Errorf("proxy args = %v, want --provider=openshift", args)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--provider-ca-file") {
			t.Errorf("OpenShift-mode proxy got %q", arg)
		}
	}
	if _, found, _ := unstructured.NestedString(deployment.Object,
		"spec", "template", "metadata", "annotations", CABundleHashAnnotation); found {
		t.Error("OpenShift-mode proxy must not roll on trusted CA bundle changes it does not use")
	}

	oauthClient, err := getOAuthClient(t, r.Client, "maas-consumer-portal-"+tenant.DefaultAITenantName)
	if err != nil {
		t.Fatalf("OAuthClient was not created: %v", err)
	}
	redirects, _, _ := unstructured.NestedStringSlice(oauthClient.Object, "redirectURIs")
	if !slices.Equal(redirects, []string{"https://" + testHostname + "/oauth2/callback"}) {
		t.Errorf("OAuthClient redirectURIs = %v", redirects)
	}
	if grant, _, _ := unstructured.NestedString(oauthClient.Object, "grantMethod"); grant != "auto" {
		t.Errorf("OAuthClient grantMethod = %q, want auto", grant)
	}
	clientSecret, _, _ := unstructured.NestedString(oauthClient.Object, "secret")

	secret := &corev1.Secret{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: OAuthCredentialsSecretName}, secret); err != nil {
		t.Fatalf("OpenShift credentials Secret was not created: %v", err)
	}
	if got := string(secret.Data[keyClientID]); got != oauthClient.GetName() {
		t.Errorf("client id = %q, want the OAuthClient name %q", got, oauthClient.GetName())
	}
	if clientSecret == "" || string(secret.Data[keyClientSecret]) != clientSecret {
		t.Error("the proxy client secret must match the OAuthClient secret")
	}
	if len(secret.Data[keyCookieSecret]) == 0 {
		t.Error("cookie secret was not generated")
	}
	if !controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("cleanup finalizer was not added")
	}

	aitenant := getAITenant(t, r.Client)
	portal, _, _ := unstructured.NestedStringMap(aitenant.Object, "status", "consumerPortal")
	if portal["url"] != "https://"+testHostname+"/maas-portal/" || portal["authMode"] != string(ModeOpenShift) {
		t.Errorf("status.consumerPortal = %v", portal)
	}
	condition := proxyCondition(aitenant)
	message, _ := condition["message"].(string)
	if !strings.Contains(message, "(sign-in: OpenShift)") {
		t.Errorf("ConsumerPortalProxyReady = %v, want the sign-in mode in its message", condition)
	}
}

func TestReconcileOpenShiftModeKeepsGeneratedSecrets(t *testing.T) {
	r, _ := openShiftModeReconciler(t)
	reconcileMTC(t, r)
	first := &corev1.Secret{}
	key := types.NamespacedName{Namespace: testInfraNamespace, Name: OAuthCredentialsSecretName}
	if err := r.Client.Get(context.Background(), key, first); err != nil {
		t.Fatalf("get Secret: %v", err)
	}

	clientSecret, cookieSecret := first.Data[keyClientSecret], first.Data[keyCookieSecret]
	hash, err := r.reconcileOAuthCredentials(context.Background(), getAITenant(t, r.Client), testInfraNamespace, testTenantNamespace, testHostname)
	if err != nil {
		t.Fatalf("reconcileOAuthCredentials: %v", err)
	}
	if want := credentialsHash(map[string][]byte{
		keyClientID: first.Data[keyClientID], keyClientSecret: clientSecret, keyCookieSecret: cookieSecret,
	}); hash != want {
		t.Error("credentials were regenerated on a second reconcile; that signs every user out")
	}
}

func TestReconcileOpenShiftModeLeavesOIDCCredentials(t *testing.T) {
	admin := adminCredentialsSecret()
	admin.Data = map[string][]byte{keyClientSecret: []byte("admin-provided")}
	r, _ := openShiftModeReconciler(t, admin)

	reconcileMTC(t, r)

	got := &corev1.Secret{}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: CredentialsSecretName}, got); err != nil {
		t.Fatalf("OIDC credentials Secret is gone: %v", err)
	}
	if string(got.Data[keyClientSecret]) != "admin-provided" {
		t.Error("OpenShift mode rewrote the OIDC credentials Secret")
	}
}

func TestReconcileSwitchToOIDCPrunesOpenShiftMode(t *testing.T) {
	r, _ := openShiftModeReconciler(t, adminCredentialsSecret())
	reconcileMTC(t, r)
	clientName := "maas-consumer-portal-" + tenant.DefaultAITenantName
	if _, err := getOAuthClient(t, r.Client, clientName); err != nil {
		t.Fatalf("OAuthClient was not created in OpenShift mode: %v", err)
	}

	aitenant := getAITenant(t, r.Client)
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"issuerUrl": testIssuer, "clientId": "test-client"}, "spec", "oidc")
	if err := r.Client.Update(context.Background(), aitenant); err != nil {
		t.Fatalf("update AITenant: %v", err)
	}
	reconcileMTC(t, r)

	if _, err := getOAuthClient(t, r.Client, clientName); !apierrors.IsNotFound(err) {
		t.Errorf("OAuthClient still exists after switching to OIDC (err=%v)", err)
	}
	err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: OAuthCredentialsSecretName}, &corev1.Secret{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("OpenShift credentials Secret still exists after switching to OIDC (err=%v)", err)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: CredentialsSecretName}, &corev1.Secret{}); err != nil {
		t.Errorf("OIDC credentials Secret was removed: %v", err)
	}
	portal, _, _ := unstructured.NestedStringMap(getAITenant(t, r.Client).Object, "status", "consumerPortal")
	if portal["authMode"] != string(ModeOIDC) {
		t.Errorf("status.consumerPortal.authMode = %q, want OIDC", portal["authMode"])
	}
}

func TestReconcileReportsUnsupportedClusterAuth(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	aitenant := newAITenant(aitenantOpts{})
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"url": "https://stale/maas-portal/", "authMode": "OpenShift"},
		"status", "consumerPortal")
	r, rec := newReconciler(t, mtc, aitenant, newGateway(httpsListener(testHostname)), dashboardService(),
		clusterAuthenticationObject("OIDC"), managedProxyDeployment())

	reconcileMTC(t, r)

	if len(rec.applied) != 0 {
		t.Errorf("applied %v without a sign-in mode", rec.applied)
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("auth proxy Deployment still exists (err=%v)", err)
	}
	live := getAITenant(t, r.Client)
	condition := proxyCondition(live)
	if condition == nil || condition["status"] != "False" || condition["reason"] != ReasonClusterAuthUnsupported {
		t.Fatalf("ConsumerPortalProxyReady = %v, want False/%s", condition, ReasonClusterAuthUnsupported)
	}
	if message, _ := condition["message"].(string); !strings.Contains(message, "spec.oidc") {
		t.Errorf("message %q should tell the admin to set spec.oidc", condition["message"])
	}
	if _, found, _ := unstructured.NestedMap(live.Object, "status", "consumerPortal"); found {
		t.Error("status.consumerPortal still advertises a portal that is not served")
	}

	// A second reconcile keeps the same verdict without rewriting it.
	before := condition["lastTransitionTime"]
	reconcileMTC(t, r)
	if after := proxyCondition(getAITenant(t, r.Client))["lastTransitionTime"]; after != before {
		t.Errorf("lastTransitionTime changed on a steady state: %v -> %v", before, after)
	}
}

func TestOpenShiftManifestPathDefaultsNextToBase(t *testing.T) {
	r := &Reconciler{ManifestPath: "/config/manifests/consumer-portal/base/"}
	if got := r.openShiftManifestPath(); got != "/config/manifests/consumer-portal/openshift" {
		t.Errorf("openShiftManifestPath = %q", got)
	}
	r.OpenShiftManifestPath = "/custom"
	if got := r.openShiftManifestPath(); got != "/custom" {
		t.Errorf("openShiftManifestPath override = %q", got)
	}
}

func TestMapperEnqueuesOnOpenShiftCredentialsAndClusterAuth(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{}))
	secret := &corev1.Secret{}
	secret.SetName(OAuthCredentialsSecretName)
	secret.SetNamespace(testInfraNamespace)
	if got := r.maasTenantConfigForSecret(context.Background(), secret); len(got) != 1 {
		t.Errorf("OpenShift credentials Secret mapped to %v, want the default MaasTenantConfig", got)
	}
	if got := r.maasTenantConfigForClusterAuthentication(context.Background(), clusterAuthenticationObject("")); len(got) != 1 {
		t.Errorf("cluster Authentication mapped to %v, want every MaasTenantConfig", got)
	}
}

// A foreign OAuthClient with the portal's name is never overwritten: the
// portal is not served and the condition says why.
func TestReconcileOpenShiftModeLeavesForeignOAuthClient(t *testing.T) {
	cases := map[string]map[string]string{
		"unlabeled client":            nil,
		"client of another portal":    {tenant.LabelManagedBy: tenant.ManagedByAIGatewayController, LabelPortalInstance: "another-instance"},
		"managed-by another operator": {tenant.LabelManagedBy: "someone-else", LabelPortalInstance: testTenantNamespace},
	}
	for name, labels := range cases {
		t.Run(name, func(t *testing.T) {
			foreign := &unstructured.Unstructured{}
			foreign.SetGroupVersionKind(gvkOAuthClient)
			foreign.SetName("maas-consumer-portal-" + tenant.DefaultAITenantName)
			foreign.SetLabels(labels)
			foreign.Object["secret"] = "their-secret"
			foreign.Object["redirectURIs"] = []any{"https://their.app/callback"}
			r, rec := openShiftModeReconciler(t, foreign)

			res := reconcileMTC(t, r)

			if res.RequeueAfter != r.ResyncInterval {
				t.Errorf("RequeueAfter = %v, want the resync interval to re-check the conflict", res.RequeueAfter)
			}
			if len(rec.applied) != 0 {
				t.Errorf("applied %v despite the OAuthClient conflict", rec.applied)
			}
			got, err := getOAuthClient(t, r.Client, foreign.GetName())
			if err != nil {
				t.Fatalf("foreign OAuthClient was deleted: %v", err)
			}
			if secret, _, _ := unstructured.NestedString(got.Object, "secret"); secret != "their-secret" {
				t.Errorf("foreign OAuthClient secret was overwritten: %q", secret)
			}
			if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: OAuthCredentialsSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("credentials Secret written despite the conflict (err=%v)", err)
			}
			condition := proxyCondition(getAITenant(t, r.Client))
			if condition == nil || condition["status"] != "False" || condition["reason"] != ReasonOAuthClientConflict {
				t.Errorf("ConsumerPortalProxyReady = %v, want False/%s", condition, ReasonOAuthClientConflict)
			}
		})
	}
}

func TestReconcileUnsupportedClusterAuthRequeuesOnResync(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{}),
		newGateway(httpsListener(testHostname)), dashboardService(), clusterAuthenticationObject("OIDC"))
	if res := reconcileMTC(t, r); res.RequeueAfter != r.ResyncInterval {
		t.Errorf("RequeueAfter = %v, want the resync interval", res.RequeueAfter)
	}
}

// A portal-status write for an older spec generation is skipped (the newer
// generation's reconcile publishes the right mode); removal is never fenced.
func TestPortalStatusFencedOnGeneration(t *testing.T) {
	live := newAITenant(aitenantOpts{})
	live.SetGeneration(2)
	r, _ := newReconciler(t, live)
	stale := getAITenant(t, r.Client)
	stale.SetGeneration(1)

	if err := r.setPortalStatus(context.Background(), stale, PortalURL(testHostname), ModeOpenShift); err != nil {
		t.Fatalf("setPortalStatus: %v", err)
	}
	if _, found, _ := unstructured.NestedMap(getAITenant(t, r.Client).Object, "status", "consumerPortal"); found {
		t.Fatal("a stale assessment was published onto a newer generation")
	}

	current := getAITenant(t, r.Client)
	if err := r.setPortalStatus(context.Background(), current, PortalURL(testHostname), ModeOpenShift); err != nil {
		t.Fatalf("setPortalStatus: %v", err)
	}
	if _, found, _ := unstructured.NestedMap(getAITenant(t, r.Client).Object, "status", "consumerPortal"); !found {
		t.Fatal("a current assessment was not published")
	}
	if err := r.removePortalStatus(context.Background(), stale); err != nil {
		t.Fatalf("removePortalStatus: %v", err)
	}
	if _, found, _ := unstructured.NestedMap(getAITenant(t, r.Client).Object, "status", "consumerPortal"); found {
		t.Fatal("removal must not be fenced on generation")
	}
}

// With the finalizer already released, the recovery branch also clears an
// advertised portal URL that a failed teardown left behind.
func TestReconcileRetriesPortalStatusRemovalAfterFinalizer(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"url": "https://dead/maas-portal/", "authMode": "OIDC"},
		"status", "consumerPortal")
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), aitenant,
		newGateway(httpsListener(testHostname)), adminCredentialsSecret())

	reconcileMTC(t, r)

	if _, found, _ := unstructured.NestedMap(getAITenant(t, r.Client).Object, "status", "consumerPortal"); found {
		t.Error("stale status.consumerPortal was not cleared")
	}
}

const testOAuthClientName = "maas-consumer-portal-" + tenant.DefaultAITenantName

func ownOAuthClient(secret, host string) *unstructured.Unstructured {
	u := oauthClient(testOAuthClientName, secret, host, testTenantNamespace)
	u.SetResourceVersion("42")
	return &u
}

// Our own OAuthClient is updated with the desired secret, redirect URI and
// labels, and the update carries the resourceVersion that was read, so the
// API server rejects it if the client was replaced in between.
func TestEnsureOAuthClientUpdatesOwnClient(t *testing.T) {
	existing := ownOAuthClient("old", "old.example.com")
	r, rec := newReconciler(t, existing)
	live, err := getOAuthClient(t, r.Client, testOAuthClientName)
	if err != nil {
		t.Fatalf("get OAuthClient: %v", err)
	}

	if err := r.ensureOAuthClient(context.Background(), oauthClient(testOAuthClientName, "new", testHostname, testTenantNamespace)); err != nil {
		t.Fatalf("ensureOAuthClient on our own client: %v", err)
	}
	applied := rec.byKey["OAuthClient//"+testOAuthClientName]
	if applied == nil {
		t.Fatalf("own OAuthClient was not applied: %v", rec.applied)
	}
	if secret, _, _ := unstructured.NestedString(applied.Object, "secret"); secret != "new" {
		t.Errorf("applied secret = %q, want new", secret)
	}
	if redirects, _, _ := unstructured.NestedStringSlice(applied.Object, "redirectURIs"); !slices.Equal(redirects, []string{"https://" + testHostname + "/oauth2/callback"}) {
		t.Errorf("applied redirectURIs = %v", redirects)
	}
	if applied.GetLabels()[LabelPortalInstance] != testTenantNamespace || applied.GetLabels()[tenant.LabelManagedBy] != tenant.ManagedByAIGatewayController {
		t.Errorf("applied labels = %v", applied.GetLabels())
	}
	if applied.GetResourceVersion() != live.GetResourceVersion() {
		t.Errorf("update resourceVersion = %q, want the read %q (stale-write fence)", applied.GetResourceVersion(), live.GetResourceVersion())
	}
}

// A stale resourceVersion makes the update fail instead of overwriting.
func TestEnsureOAuthClientFailsOnConflict(t *testing.T) {
	r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
		next := f.Patch
		f.Patch = func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == gvkOAuthClient.Kind {
				return apierrors.NewConflict(gvkOAuthClient.GroupVersion().WithResource("oauthclients").GroupResource(), obj.GetName(), nil)
			}
			return next(ctx, c, obj, patch, opts...)
		}
	}, ownOAuthClient("old", testHostname))
	err := r.ensureOAuthClient(context.Background(), oauthClient(testOAuthClientName, "new", testHostname, testTenantNamespace))
	if !apierrors.IsConflict(err) {
		t.Errorf("err = %v, want a conflict", err)
	}
}

// Deleting the generated Secret rotates both credentials: new client and
// cookie secrets, the OAuthClient carries the new client secret, and the hash
// (which rolls the proxy) changes. A partial Secret keeps what it has and
// regenerates only the missing value.
func TestReconcileOAuthCredentialsRotation(t *testing.T) {
	oldData := map[string][]byte{keyClientID: []byte(testOAuthClientName), keyClientSecret: []byte("old-client"), keyCookieSecret: []byte("old-cookie")}
	oldHash := credentialsHash(oldData)
	cases := map[string]struct {
		secretData                   map[string][]byte
		wantNewClient, wantNewCookie bool
	}{
		"Secret deleted":        {secretData: nil, wantNewClient: true, wantNewCookie: true},
		"cookie secret removed": {secretData: map[string][]byte{keyClientSecret: []byte("old-client")}, wantNewCookie: true},
		"client secret removed": {secretData: map[string][]byte{keyCookieSecret: []byte("old-cookie")}, wantNewClient: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			objects := []client.Object{newAITenant(aitenantOpts{}), ownOAuthClient("old-client", testHostname)}
			if tc.secretData != nil {
				secret := credentialsSecret(testInfraNamespace, tc.secretData)
				secret.SetName(OAuthCredentialsSecretName)
				objects = append(objects, &secret)
			}
			r, rec := newReconciler(t, objects...)

			hash, err := r.reconcileOAuthCredentials(context.Background(), getAITenant(t, r.Client), testInfraNamespace, testTenantNamespace, testHostname)
			if err != nil {
				t.Fatalf("reconcileOAuthCredentials: %v", err)
			}
			if hash == oldHash {
				t.Error("credentials hash did not change, so the proxy would not roll")
			}
			applied := rec.byKey["Secret/"+testInfraNamespace+"/"+OAuthCredentialsSecretName]
			if applied == nil {
				t.Fatal("credentials Secret was not applied")
			}
			encoded, _, _ := unstructured.NestedStringMap(applied.Object, "data")
			data := map[string]string{}
			for k, v := range encoded {
				raw, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatalf("decode %s: %v", k, err)
				}
				data[k] = string(raw)
			}
			if (data[keyClientSecret] != "old-client") != tc.wantNewClient || data[keyClientSecret] == "" {
				t.Errorf("client secret = %q, want new=%t", data[keyClientSecret], tc.wantNewClient)
			}
			if (data[keyCookieSecret] != "old-cookie") != tc.wantNewCookie || data[keyCookieSecret] == "" {
				t.Errorf("cookie secret = %q, want new=%t", data[keyCookieSecret], tc.wantNewCookie)
			}
			oauth := rec.byKey["OAuthClient//"+testOAuthClientName]
			if oauth == nil {
				t.Fatal("OAuthClient was not updated")
			}
			if secret, _, _ := unstructured.NestedString(oauth.Object, "secret"); secret != data[keyClientSecret] {
				t.Errorf("OAuthClient secret %q does not match the proxy client secret %q", secret, data[keyClientSecret])
			}
		})
	}
}

func renderedArgs(t *testing.T, rec *recorder) []string {
	t.Helper()
	deployment := rec.byKey["Deployment/"+testInfraNamespace+"/"+AuthProxyName]
	if deployment == nil {
		t.Fatal("auth proxy Deployment was not applied")
	}
	return containerArgs(t, deployment)
}

func renderedSessionRules(t *testing.T, rec *recorder) (authentication, authorization map[string]any) {
	t.Helper()
	session := rec.byKey["AuthPolicy/"+testInfraNamespace+"/maas-consumer-portal-session"]
	if session == nil {
		t.Fatal("session AuthPolicy was not applied")
	}
	authentication, _, _ = unstructured.NestedMap(session.Object, "spec", "rules", "authentication")
	authorization, _, _ = unstructured.NestedMap(session.Object, "spec", "rules", "authorization")
	return authentication, authorization
}

func setAITenantOIDC(t *testing.T, r *Reconciler, oidc map[string]any) {
	t.Helper()
	aitenant := getAITenant(t, r.Client)
	if oidc == nil {
		unstructured.RemoveNestedField(aitenant.Object, "spec", "oidc")
	} else if err := unstructured.SetNestedMap(aitenant.Object, oidc, "spec", "oidc"); err != nil {
		t.Fatal(err)
	}
	if err := r.Client.Update(context.Background(), aitenant); err != nil {
		t.Fatalf("update AITenant: %v", err)
	}
}

// Both transition directions render the other mode's proxy and AuthPolicy,
// not just its cleanup and status.
func TestReconcileModeSwitchRendersTheActiveMode(t *testing.T) {
	oidc := map[string]any{"issuerUrl": testIssuer, "clientId": "test-client"}
	assertOIDC := func(t *testing.T, rec *recorder) {
		t.Helper()
		args := renderedArgs(t, rec)
		if !slices.Contains(args, "--provider=oidc") || !slices.Contains(args, "--oidc-issuer-url="+testIssuer) {
			t.Errorf("OIDC proxy args = %v", args)
		}
		authn, authz := renderedSessionRules(t, rec)
		if _, ok := authn["direct-jwt"]; !ok {
			t.Errorf("OIDC AuthPolicy has no direct-jwt rule: %v", authn)
		}
		if _, ok := authz["client-bound"]; !ok {
			t.Errorf("OIDC AuthPolicy has no client-bound rule: %v", authz)
		}
		if _, ok := authz["openshift-oauth-token"]; ok {
			t.Error("OIDC AuthPolicy carries the OpenShift token rule")
		}
	}
	assertOpenShift := func(t *testing.T, rec *recorder) {
		t.Helper()
		args := renderedArgs(t, rec)
		if !slices.Contains(args, "--provider=openshift") || slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--oidc-") }) {
			t.Errorf("OpenShift proxy args = %v", args)
		}
		authn, authz := renderedSessionRules(t, rec)
		if _, ok := authn["direct-token"]; !ok {
			t.Errorf("OpenShift AuthPolicy has no direct-token rule: %v", authn)
		}
		if _, ok := authz["openshift-oauth-token"]; !ok {
			t.Errorf("OpenShift AuthPolicy has no openshift-oauth-token rule: %v", authz)
		}
		if _, ok := authz["client-bound"]; ok {
			t.Error("OpenShift AuthPolicy still carries the OIDC client binding")
		}
	}

	t.Run("OIDC to OpenShift", func(t *testing.T) {
		r, rec := openShiftModeReconciler(t, adminCredentialsSecret())
		setAITenantOIDC(t, r, oidc)
		reconcileMTC(t, r)
		assertOIDC(t, rec)

		setAITenantOIDC(t, r, nil)
		reconcileMTC(t, r)
		assertOpenShift(t, rec)
	})
	t.Run("OpenShift to OIDC", func(t *testing.T) {
		r, rec := openShiftModeReconciler(t, adminCredentialsSecret())
		reconcileMTC(t, r)
		assertOpenShift(t, rec)

		setAITenantOIDC(t, r, oidc)
		reconcileMTC(t, r)
		assertOIDC(t, rec)
	})
}

// A cluster auth type change converges right away through the Authentication
// watch: the mapper enqueues every MaasTenantConfig, and the next reconcile
// deploys the portal that "no sign-in mode" had removed.
func TestReconcileConvergesOnClusterAuthTypeChange(t *testing.T) {
	r, rec := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{}),
		newGateway(httpsListener(testHostname)), dashboardService(), clusterAuthenticationObject("OIDC"))
	r.OpenShiftManifestPath = testOpenShiftManifestPath
	reconcileMTC(t, r)
	if len(rec.applied) != 0 {
		t.Fatalf("applied %v without a sign-in mode", rec.applied)
	}

	auth := clusterAuthenticationObject("")
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvkClusterAuthentication)
	if err := r.Client.Get(context.Background(), types.NamespacedName{Name: clusterAuthenticationName}, live); err != nil {
		t.Fatal(err)
	}
	auth.SetResourceVersion(live.GetResourceVersion())
	if err := r.Client.Update(context.Background(), auth); err != nil {
		t.Fatalf("update Authentication: %v", err)
	}
	if got := r.maasTenantConfigForClusterAuthentication(context.Background(), auth); len(got) != 1 {
		t.Fatalf("Authentication change enqueued %v, want the default MaasTenantConfig", got)
	}
	reconcileMTC(t, r)
	if !slices.Contains(renderedArgs(t, rec), "--provider=openshift") {
		t.Error("portal was not deployed in OpenShift mode after the cluster auth change")
	}
}

func TestMapperIgnoresUnrelatedObjects(t *testing.T) {
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{}))
	for name, secret := range map[string]*corev1.Secret{
		"other Secret name":       {ObjectMeta: metav1ObjectMeta("unrelated", testInfraNamespace)},
		"lookalike Secret name":   {ObjectMeta: metav1ObjectMeta(OAuthCredentialsSecretName+"-old", testInfraNamespace)},
		"client Secret elsewhere": {ObjectMeta: metav1ObjectMeta("unrelated", "other-namespace")},
	} {
		if got := r.maasTenantConfigForSecret(context.Background(), secret); len(got) != 0 {
			t.Errorf("%s mapped to %v, want nothing", name, got)
		}
	}
	if got := r.maasTenantConfigForCABundle(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1ObjectMeta("unrelated", testInfraNamespace)}); len(got) != 0 {
		t.Errorf("unrelated ConfigMap mapped to %v", got)
	}
}

// Cleanup deletes only the deterministic client name for the tenant, only
// when it carries this instance's labels, and fences the delete on its UID.
func TestCleanupOpenShiftModeDeletesOnlyOwnNamedClient(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	decoy := oauthClient("maas-consumer-portal-decoy", "s", testHostname, testTenantNamespace)
	secret := credentialsSecret(testInfraNamespace, map[string][]byte{keyClientID: []byte("x")})
	secret.SetName(OAuthCredentialsSecretName)

	t.Run("own client", func(t *testing.T) {
		own := ownOAuthClient("s", testHostname)
		own.SetUID("own-uid")
		var preconditionUID string
		r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
			next := f.Delete
			f.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				deleteOpts := &client.DeleteOptions{}
				deleteOpts.ApplyOptions(opts)
				if obj.GetObjectKind().GroupVersionKind().Kind == gvkOAuthClient.Kind &&
					deleteOpts.Preconditions != nil && deleteOpts.Preconditions.UID != nil {
					preconditionUID = string(*deleteOpts.Preconditions.UID)
				}
				return next(ctx, c, obj, opts...)
			}
		}, mtc.DeepCopy(), own, &decoy, &secret)
		if err := r.cleanupOpenShiftMode(context.Background(), mtc, testInfraNamespace); err != nil {
			t.Fatalf("cleanupOpenShiftMode: %v", err)
		}
		if _, err := getOAuthClient(t, r.Client, testOAuthClientName); !apierrors.IsNotFound(err) {
			t.Errorf("own OAuthClient was not deleted (err=%v)", err)
		}
		if preconditionUID != "own-uid" {
			t.Errorf("delete precondition UID = %q, want own-uid", preconditionUID)
		}
		if _, err := getOAuthClient(t, r.Client, decoy.GetName()); err != nil {
			t.Errorf("a differently named client with our labels must be kept: %v", err)
		}
		if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: OAuthCredentialsSecretName}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("OpenShift credentials Secret was not deleted (err=%v)", err)
		}
	})
	t.Run("same name, another owner", func(t *testing.T) {
		foreign := &unstructured.Unstructured{}
		foreign.SetGroupVersionKind(gvkOAuthClient)
		foreign.SetName(testOAuthClientName)
		foreign.SetLabels(map[string]string{tenant.LabelManagedBy: tenant.ManagedByAIGatewayController, LabelPortalInstance: "another-instance"})
		r, _ := newReconciler(t, mtc.DeepCopy(), foreign)
		if err := r.cleanupOpenShiftMode(context.Background(), mtc, testInfraNamespace); err != nil {
			t.Fatalf("cleanupOpenShiftMode: %v", err)
		}
		if _, err := getOAuthClient(t, r.Client, testOAuthClientName); err != nil {
			t.Errorf("another instance's client must be kept: %v", err)
		}
	})
	t.Run("no OAuthClient API", func(t *testing.T) {
		r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
			next := f.Get
			f.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == gvkOAuthClient.Kind {
					return &meta.NoKindMatchError{GroupKind: gvkOAuthClient.GroupKind()}
				}
				return next(ctx, c, key, obj, opts...)
			}
		}, mtc.DeepCopy())
		if err := r.cleanupOpenShiftMode(context.Background(), mtc, testInfraNamespace); err != nil {
			t.Errorf("cleanup on a cluster without OAuthClients: %v", err)
		}
	})
}

// Teardown removes the cluster-scoped OAuthClient even when the
// infrastructure namespace is unknown, before releasing the finalizer.
func TestTeardownRemovesOAuthClientWithoutInfraNamespace(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, "")
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	r, _ := newReconciler(t, mtc, ownOAuthClient("s", testHostname))

	if err := r.teardown(context.Background(), getMTC(t, r.Client), "", nil); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if _, err := getOAuthClient(t, r.Client, testOAuthClientName); !apierrors.IsNotFound(err) {
		t.Errorf("OAuthClient leaked when status.infraNamespace was empty (err=%v)", err)
	}
	if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("finalizer was not released")
	}
}

// A failed status removal does not block cleanup or the finalizer, but it is
// returned so the reconcile retries it.
func TestTeardownReturnsStatusRemovalFailure(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	controllerutil.AddFinalizer(mtc, CleanupFinalizer)
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer, portalDisabled: true})
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"url": "https://x/maas-portal/", "authMode": "OIDC"}, "status", "consumerPortal")
	r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
		f.SubResourcePatch = func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return apierrors.NewServiceUnavailable("status unavailable")
		}
	}, mtc, aitenant, managedProxyDeployment())

	_, err := r.Reconcile(context.Background(), reconcileRequest())
	if err == nil {
		t.Fatal("a failed status removal must be returned for retry")
	}
	if controllerutil.ContainsFinalizer(getMTC(t, r.Client), CleanupFinalizer) {
		t.Error("a failed status removal must not block the finalizer")
	}
	if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Errorf("auth proxy was not removed (err=%v)", err)
	}
}

// After switching to OIDC, the active mode is published even when removing
// the old OAuthClient keeps failing; the failure drives the retry.
func TestReconcilePublishesOIDCBeforeLegacyCleanup(t *testing.T) {
	r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
		next := f.Delete
		f.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == gvkOAuthClient.Kind {
				return apierrors.NewServiceUnavailable("oauth api unavailable")
			}
			return next(ctx, c, obj, opts...)
		}
	}, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)), adminCredentialsSecret(), dashboardService(),
		clusterAuthenticationObject(""), ownOAuthClient("s", testHostname), availableProxyDeployment(), readyProxyPod())

	if _, err := r.Reconcile(context.Background(), reconcileRequest()); err == nil {
		t.Fatal("the failed legacy cleanup must be returned for retry")
	}
	aitenant := getAITenant(t, r.Client)
	if portal, _, _ := unstructured.NestedStringMap(aitenant.Object, "status", "consumerPortal"); portal["authMode"] != string(ModeOIDC) {
		t.Errorf("status.consumerPortal = %v, want the active OIDC mode published", portal)
	}
	if message, _ := proxyCondition(aitenant)["message"].(string); !strings.Contains(message, "(sign-in: OIDC)") {
		t.Errorf("condition message = %q, want the active OIDC mode", message)
	}
}

// A healthy proxy behind routes the Gateway has not accepted is reported as
// RoutesNotReady, and no portal URL is published yet.
func TestReconcileReportsRoutesNotReady(t *testing.T) {
	route := newConsumerPortalObject(gvkHTTPRoute, PortalRouteName, testInfraNamespace, true)
	setRouteConditions(route, false, false)
	r, _ := newReconciler(t, newMTC(tenant.DefaultAITenantName, testInfraNamespace), newAITenant(aitenantOpts{issuer: testIssuer}),
		newGateway(httpsListener(testHostname)), adminCredentialsSecret(), dashboardService(),
		availableProxyDeployment(), readyProxyPod(), route)

	if res := reconcileMTC(t, r); res.RequeueAfter == r.ResyncInterval {
		t.Error("not-ready routes must use the not-ready requeue")
	}
	aitenant := getAITenant(t, r.Client)
	condition := proxyCondition(aitenant)
	if condition == nil || condition["status"] != "False" || condition["reason"] != ReasonRoutesNotReady {
		t.Errorf("ConsumerPortalProxyReady = %v, want False/%s", condition, ReasonRoutesNotReady)
	}
	if _, found, _ := unstructured.NestedMap(aitenant.Object, "status", "consumerPortal"); found {
		t.Error("the portal URL was published before the routes were ready")
	}
}

func reconcileRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testTenantNamespace, Name: tenant.MaasTenantConfigInstanceName}}
}

func metav1ObjectMeta(name, namespace string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: namespace}
}

// Selecting OIDC with an incomplete client configuration must stop the
// previous OpenShift sign-in immediately (fail closed), not leave it serving
// until the OIDC client is ready.
func TestReconcileTurnsOffOpenShiftWhileOIDCIsPending(t *testing.T) {
	cases := map[string]map[string]any{
		"issuer without clientId":      {"issuerUrl": testIssuer},
		"clientId without credentials": {"issuerUrl": testIssuer, "clientId": "test-client"},
	}
	for name, oidc := range cases {
		t.Run(name, func(t *testing.T) {
			r, _ := openShiftModeReconciler(t, availableProxyDeployment(), readyProxyPod())
			reconcileMTC(t, r)
			if _, err := getOAuthClient(t, r.Client, testOAuthClientName); err != nil {
				t.Fatalf("OpenShift mode was not deployed first: %v", err)
			}

			setAITenantOIDC(t, r, oidc)
			res := reconcileMTC(t, r)

			if res.RequeueAfter != constants.NotReadyRequeueInterval {
				t.Errorf("RequeueAfter = %v, want the not-ready requeue while OIDC is pending", res.RequeueAfter)
			}
			if _, err := getOAuthClient(t, r.Client, testOAuthClientName); !apierrors.IsNotFound(err) {
				t.Errorf("OpenShift OAuthClient still exists while OIDC is pending (err=%v)", err)
			}
			if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: AuthProxyName}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				t.Errorf("OpenShift-mode proxy still serves while OIDC is pending (err=%v)", err)
			}
			for _, route := range []string{PortalRouteName, OAuthRouteName} {
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(gvkHTTPRoute)
				if err := r.Client.Get(context.Background(), types.NamespacedName{Namespace: testInfraNamespace, Name: route}, obj); !apierrors.IsNotFound(err) {
					t.Errorf("portal route %s still exists while OIDC is pending (err=%v)", route, err)
				}
			}
			condition := proxyCondition(getAITenant(t, r.Client))
			if condition == nil || condition["reason"] != ReasonOIDCClientNotReady {
				t.Errorf("ConsumerPortalProxyReady = %v, want %s", condition, ReasonOIDCClientNotReady)
			}
		})
	}
}

// A failed HTTPRoute read gives no route verdict, so the condition is left as
// it was instead of being reported as Available.
func TestReconcileKeepsConditionWhenRouteReadFails(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	_ = unstructured.SetNestedSlice(aitenant.Object, append(conditions,
		map[string]any{"type": ConsumerPortalProxyReadyCondition, "status": "False", "reason": ReasonRoutesNotReady,
			"message": withSignInMode(routesNotReadyMessage, ModeOIDC), "observedGeneration": int64(0),
			"lastTransitionTime": "2026-12-01T00:00:00Z"}), "status", "conditions")
	r, _ := newReconcilerWithOverrides(t, func(f *interceptor.Funcs) {
		next := f.Get
		f.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == gvkHTTPRoute.Kind {
				return apierrors.NewServiceUnavailable("route read failed")
			}
			return next(ctx, c, key, obj, opts...)
		}
	}, newMTC(tenant.DefaultAITenantName, testInfraNamespace), aitenant, newGateway(httpsListener(testHostname)),
		adminCredentialsSecret(), dashboardService(), availableProxyDeployment(), readyProxyPod())

	if _, err := r.Reconcile(context.Background(), reconcileRequest()); err == nil {
		t.Fatal("the route read failure must be returned")
	}
	if condition := proxyCondition(getAITenant(t, r.Client)); condition["reason"] != ReasonRoutesNotReady {
		t.Errorf("ConsumerPortalProxyReady = %v, want the previous RoutesNotReady kept", condition)
	}
}

// After the MaasTenantConfig is gone, a reconcile of its key clears what a
// failed teardown left on the default AITenant.
func TestReconcileClearsPortalStatusOfDeletedConfig(t *testing.T) {
	aitenant := newAITenant(aitenantOpts{issuer: testIssuer})
	_ = unstructured.SetNestedMap(aitenant.Object, map[string]any{"url": "https://dead/maas-portal/", "authMode": "OIDC"}, "status", "consumerPortal")
	conditions, _, _ := unstructured.NestedSlice(aitenant.Object, "status", "conditions")
	_ = unstructured.SetNestedSlice(aitenant.Object, append(conditions,
		map[string]any{"type": ConsumerPortalProxyReadyCondition, "status": "True", "reason": "Available"}), "status", "conditions")
	r, _ := newReconciler(t, aitenant)

	if _, err := r.Reconcile(context.Background(), reconcileRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	live := getAITenant(t, r.Client)
	if _, found, _ := unstructured.NestedMap(live.Object, "status", "consumerPortal"); found {
		t.Error("status.consumerPortal of a deleted MaasTenantConfig was not cleared")
	}
	if proxyCondition(live) != nil {
		t.Error("ConsumerPortalProxyReady of a deleted MaasTenantConfig was not cleared")
	}
}

// Cleanup falls back to the default tenant's client when the tenant-name
// label is missing, so the cluster-scoped client is never skipped.
func TestCleanupOpenShiftModeWithoutTenantLabel(t *testing.T) {
	mtc := newMTC(tenant.DefaultAITenantName, testInfraNamespace)
	labels := mtc.GetLabels()
	delete(labels, tenant.LabelTenantName)
	mtc.SetLabels(labels)
	r, _ := newReconciler(t, mtc.DeepCopy(), ownOAuthClient("s", testHostname))
	if err := r.cleanupOpenShiftMode(context.Background(), mtc, testInfraNamespace); err != nil {
		t.Fatalf("cleanupOpenShiftMode: %v", err)
	}
	if _, err := getOAuthClient(t, r.Client, DefaultOAuthClientName); !apierrors.IsNotFound(err) {
		t.Errorf("OAuthClient was skipped without the tenant-name label (err=%v)", err)
	}
}
