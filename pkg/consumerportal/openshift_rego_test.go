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
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const serviceCAPath = "/var/run/secrets/kubernetes.io/serviceaccount/service-ca.crt"

// openShiftSessionRego returns the rendered OpenShift session policy wired to
// a stub /oauth2/auth server.
func openShiftSessionRego(t *testing.T, proxy *httptest.Server) string {
	t.Helper()
	return sessionRego(t, renderOpenShiftResources(t), proxy)
}

// sessionRego returns the session policy from the rendered resources wired to
// a stub /oauth2/auth server: the proxy URL and the service CA path are
// swapped for the stub's URL and certificate.
func sessionRego(t *testing.T, resources []unstructured.Unstructured, proxy *httptest.Server) string {
	t.Helper()
	session := findResource(t, resources, "AuthPolicy", "maas-consumer-portal-session")
	policy, found, err := unstructured.NestedString(session.Object, "spec", "rules", "authorization", "session-and-identity", "opa", "rego")
	if !found || err != nil {
		t.Fatalf("session rego missing (found=%t err=%v)", found, err)
	}
	caFile := filepath.Join(t.TempDir(), "service-ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw})
	if err := os.WriteFile(caFile, certPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	proxyURL := "https://" + AuthProxyName + "." + testInfraNamespace + ".svc.cluster.local:4180/oauth2/auth"
	if !strings.Contains(policy, proxyURL) || !strings.Contains(policy, serviceCAPath) {
		t.Fatalf("rendered rego does not reference the proxy URL and service CA it is expected to")
	}
	policy = strings.ReplaceAll(policy, proxyURL, proxy.URL+"/oauth2/auth")
	return strings.ReplaceAll(policy, serviceCAPath, caFile)
}

// evalSessionRego evaluates the policy the way Authorino does for an OPA
// authorization rule with allValues: true, in the Rego v0 dialect Authorino
// v0.26 uses, and returns every rule value.
func evalSessionRego(t *testing.T, policy string, input map[string]any) map[string]any {
	t.Helper()
	query, err := rego.New(
		rego.Query("data.portal"),
		rego.Module("portal.rego", "package portal\n"+policy),
		rego.SetRegoVersion(ast.RegoV0),
	).PrepareForEval(context.Background())
	if err != nil {
		t.Fatalf("compile session rego: %v", err)
	}
	results, err := query.Eval(context.Background(), rego.EvalInput(input))
	if err != nil {
		t.Fatalf("eval session rego: %v", err)
	}
	if len(results) != 1 || len(results[0].Expressions) != 1 {
		t.Fatalf("unexpected rego result: %v", results)
	}
	values, ok := results[0].Expressions[0].Value.(map[string]any)
	if !ok {
		t.Fatalf("rego result is %T, want an object", results[0].Expressions[0].Value)
	}
	return values
}

func regoInput(identity map[string]any, headers map[string]any) map[string]any {
	return map[string]any{
		"context": map[string]any{"request": map[string]any{"http": map[string]any{
			"path": "/maas-portal/models", "headers": headers,
		}}},
		"auth": map[string]any{"identity": identity},
	}
}

func identityOf(t *testing.T, values map[string]any) map[string]any {
	t.Helper()
	identity, ok := values["identity"].(map[string]any)
	if !ok {
		t.Fatalf("identity is %T, want an object: %v", values["identity"], values)
	}
	return identity
}

func identityHeader(t *testing.T, values map[string]any) map[string]any {
	t.Helper()
	raw, ok := values["identity_header"].(string)
	if !ok {
		t.Fatalf("identity_header is %T, want a JSON string", values["identity_header"])
	}
	header := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &header); err != nil {
		t.Fatalf("identity_header is not JSON: %v", err)
	}
	return header
}

// stubAuthProxy answers /oauth2/auth like kube-auth-proxy in OpenShift mode:
// 202 with the x-auth-request-* headers for the known session cookie, 401
// otherwise.
func stubAuthProxy(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	return stubAuthProxyWithToken(t, "sha256~session-token")
}

// stubAuthProxyWithToken is stubAuthProxy returning the given access token.
func stubAuthProxyWithToken(t *testing.T, accessToken string) (*httptest.Server, *[]string) {
	t.Helper()
	var seenCookies []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		seenCookies = append(seenCookies, req.Header.Get("Cookie"))
		if req.URL.Path != "/oauth2/auth" || !strings.Contains(req.Header.Get("Cookie"), "_maas_consumer_proxy=valid-session") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Auth-Request-Access-Token", accessToken)
		w.Header().Set("X-Auth-Request-User", "bob")
		w.Header().Set("X-Auth-Request-Email", "bob@cluster.local")
		w.Header().Set("X-Auth-Request-Groups", "team-a, team-b")
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	return server, &seenCookies
}

// A presented OpenShift OAuth token (already verified by the TokenReview
// authentication rule) becomes the forwarded identity, and only application
// cookies reach the BFF.
func TestOpenShiftSessionRegoDirectToken(t *testing.T) {
	proxy, seen := stubAuthProxy(t)
	values := evalSessionRego(t, openShiftSessionRego(t, proxy), regoInput(
		map[string]any{"authenticated": true, "user": map[string]any{
			"username": "alice", "groups": []any{"system:authenticated:oauth", "team-a"},
			"extra": map[string]any{"scopes.authorization.openshift.io": []any{"user:full"}},
		}},
		map[string]any{
			"authorization": "Bearer sha256~alice-token",
			"cookie":        "app=1; _maas_consumer_proxy=leaked; _maas_consumer_proxy_csrf=x; theme=dark",
		},
	))

	identity := identityOf(t, values)
	if identity["authenticated"] != true || identity["username"] != "alice" ||
		identity["authorization"] != "Bearer sha256~alice-token" || identity["id_token"] != "sha256~alice-token" {
		t.Errorf("direct-token identity = %v", identity)
	}
	if cookies := values["application_cookies"]; cookies != "app=1; theme=dark" {
		t.Errorf("application_cookies = %q, want the proxy cookies stripped", cookies)
	}
	header := identityHeader(t, values)
	claims, _ := header["claims"].(map[string]any)
	if header["source"] != "openshift" || claims["preferred_username"] != "alice" || claims["sub"] != "alice" {
		t.Errorf("x-maas-identity = %v", header)
	}
	if groups, _ := claims["groups"].([]any); len(groups) != 2 || groups[1] != "team-a" {
		t.Errorf("x-maas-identity groups = %v", claims["groups"])
	}
	if len(*seen) != 0 {
		t.Errorf("the direct-token path must not call the proxy, got %v", *seen)
	}
}

// A browser session is validated against the proxy; the identity comes from
// the proxy's response, never from client-supplied headers, and the verified
// session token is what the BFF receives.
func TestOpenShiftSessionRegoBrowserSession(t *testing.T) {
	proxy, seen := stubAuthProxy(t)
	values := evalSessionRego(t, openShiftSessionRego(t, proxy), regoInput(
		map[string]any{"anonymous": true},
		map[string]any{
			"cookie":                "_maas_consumer_proxy=valid-session; app=1",
			"x-auth-request-user":   "evil",
			"x-auth-request-groups": "cluster-admins",
			"x-maas-identity":       `{"source":"openshift","claims":{"sub":"evil"}}`,
		},
	))

	identity := identityOf(t, values)
	if identity["authenticated"] != true || identity["username"] != "bob" || identity["email"] != "bob@cluster.local" {
		t.Errorf("session identity = %v, want the proxy's user", identity)
	}
	if identity["authorization"] != "Bearer sha256~session-token" || identity["id_token"] != "sha256~session-token" {
		t.Errorf("session tokens = %v, want the proxy-verified token", identity)
	}
	if groups, _ := identity["groups"].([]any); len(groups) != 2 || groups[0] != "team-a" || groups[1] != "team-b" {
		t.Errorf("session groups = %v, want the proxy's groups, trimmed", identity["groups"])
	}
	if values["application_cookies"] != "app=1" {
		t.Errorf("application_cookies = %q, want only application cookies", values["application_cookies"])
	}
	if claims, _ := identityHeader(t, values)["claims"].(map[string]any); claims["sub"] != "bob" {
		t.Errorf("x-maas-identity claims = %v, want the proxy's user", claims)
	}
	if len(*seen) != 1 || !strings.Contains((*seen)[0], "_maas_consumer_proxy=valid-session") {
		t.Errorf("proxy calls = %v, want one call carrying the session cookie", *seen)
	}
	if login, _ := values["login_location"].(string); login != "/oauth2/start?rd=%2Fmaas-portal%2Fmodels" {
		t.Errorf("login_location = %q", login)
	}
}

// Every case without a verified identity fails closed (authenticated=false),
// which the require-auth rule turns into the sign-in redirect.
func TestOpenShiftSessionRegoFailsClosed(t *testing.T) {
	proxy, _ := stubAuthProxy(t)
	policy := openShiftSessionRego(t, proxy)
	cases := map[string]map[string]any{
		"expired or unknown session": regoInput(map[string]any{"anonymous": true},
			map[string]any{"cookie": "_maas_consumer_proxy=expired"}),
		"no session cookie": regoInput(map[string]any{"anonymous": true},
			map[string]any{"cookie": "app=1"}),
		"no cookie header": regoInput(map[string]any{"anonymous": true}, map[string]any{}),
		"token review without a username": regoInput(
			map[string]any{"authenticated": true, "user": map[string]any{"username": ""}},
			map[string]any{"authorization": "Bearer sha256~x"}),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if identity := identityOf(t, evalSessionRego(t, policy, input)); identity["authenticated"] != false {
				t.Errorf("identity = %v, want authenticated=false", identity)
			}
		})
	}
}
