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
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fakeJWT builds an unsigned JWT carrying claims. The OIDC session policy only
// decodes the session token (its signature was verified by the proxy), so the
// signature segment is irrelevant here.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	return encode(header) + "." + encode(payload) + ".c2lnbmF0dXJl"
}

func oidcClaims(extra map[string]any) map[string]any {
	claims := map[string]any{
		"iss":                testIssuer,
		"sub":                "alice-sub",
		"azp":                "test-client",
		"aud":                "maas-api",
		"preferred_username": "alice",
		"email":              "alice@example.com",
		"groups":             []any{"team-a"},
	}
	for k, v := range extra {
		claims[k] = v
	}
	return claims
}

func forwardedClaims(t *testing.T, values map[string]any) map[string]any {
	t.Helper()
	header := identityHeader(t, values)
	if header["source"] != "oidc" {
		t.Errorf("x-maas-identity source = %v, want oidc", header["source"])
	}
	claims, ok := header["claims"].(map[string]any)
	if !ok {
		t.Fatalf("x-maas-identity claims = %v", header["claims"])
	}
	return claims
}

// A presented OIDC JWT (verified by the direct-jwt rule) becomes the forwarded
// identity, its organization claims are forwarded flat, and only application
// cookies reach the BFF.
func TestOIDCSessionRegoDirectJWT(t *testing.T) {
	proxy, seen := stubAuthProxy(t)
	claims := oidcClaims(map[string]any{"org_id": "org-1", "org_name": "Org One", "roles": []any{"admins"}})
	token := fakeJWT(t, claims)
	values := evalSessionRego(t, sessionRego(t, renderTestResources(t), proxy), regoInput(claims, map[string]any{
		"authorization": "Bearer " + token,
		"cookie":        "app=1; _maas_consumer_proxy=leaked; theme=dark",
	}))

	identity := identityOf(t, values)
	if identity["authenticated"] != true || identity["username"] != "alice" || identity["email"] != "alice@example.com" ||
		identity["authorization"] != "Bearer "+token || identity["id_token"] != token {
		t.Errorf("direct-JWT identity = %v", identity)
	}
	if values["application_cookies"] != "app=1; theme=dark" {
		t.Errorf("application_cookies = %q, want the proxy cookies stripped", values["application_cookies"])
	}
	forwarded := forwardedClaims(t, values)
	if forwarded["org_id"] != "org-1" || forwarded["org_name"] != "Org One" || forwarded["iss"] != testIssuer || forwarded["azp"] != "test-client" {
		t.Errorf("x-maas-identity claims = %v", forwarded)
	}
	if roles, _ := forwarded["roles"].([]any); len(roles) != 1 || roles[0] != "admins" {
		t.Errorf("x-maas-identity roles = %v", forwarded["roles"])
	}
	if forwarded["email"] != "alice@example.com" || forwarded["preferred_username"] != "alice" || forwarded["sub"] != "alice-sub" {
		t.Errorf("x-maas-identity base claims = %v", forwarded)
	}
	if groups, _ := forwarded["groups"].([]any); len(groups) != 1 || groups[0] != "team-a" {
		t.Errorf("x-maas-identity groups = %v", forwarded["groups"])
	}
	if len(*seen) != 0 {
		t.Errorf("the direct-JWT path must not call the proxy, got %v", *seen)
	}
}

// Organization claims are only forwarded when org_id is a string; the
// username falls back to sub without preferred_username.
func TestOIDCSessionRegoOrganizationClaimsAndUsername(t *testing.T) {
	proxy, _ := stubAuthProxy(t)
	policy := sessionRego(t, renderTestResources(t), proxy)
	cases := map[string]struct {
		claims   map[string]any
		wantOrg  bool
		wantUser string
	}{
		"no org_id": {claims: oidcClaims(nil), wantUser: "alice"},
		"non-string org_id": {
			claims: oidcClaims(map[string]any{"org_id": 42, "org_name": "x", "roles": []any{"admins"}}), wantUser: "alice",
		},
		"string org_id": {claims: oidcClaims(map[string]any{"org_id": "org-2"}), wantOrg: true, wantUser: "alice"},
		"no preferred_username": {
			claims: func() map[string]any { c := oidcClaims(nil); delete(c, "preferred_username"); return c }(), wantUser: "alice-sub",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			values := evalSessionRego(t, policy, regoInput(tc.claims, map[string]any{
				"authorization": "Bearer " + fakeJWT(t, tc.claims),
			}))
			if user := identityOf(t, values)["username"]; user != tc.wantUser {
				t.Errorf("username = %v, want %s", user, tc.wantUser)
			}
			forwarded := forwardedClaims(t, values)
			for _, key := range []string{"org_id", "org_name", "roles"} {
				if _, ok := forwarded[key]; ok != tc.wantOrg {
					t.Errorf("x-maas-identity has %s = %t, want %t (claims %v)", key, ok, tc.wantOrg, forwarded)
				}
			}
		})
	}
}

// A browser session is validated against the proxy; the identity and the
// forwarded claims come from the proxy's verified token, never from
// client-supplied headers.
func TestOIDCSessionRegoBrowserSession(t *testing.T) {
	sessionClaims := oidcClaims(map[string]any{"preferred_username": "bob", "sub": "bob-sub", "org_id": "org-b"})
	token := fakeJWT(t, sessionClaims)
	proxy, seen := stubAuthProxyWithToken(t, token)
	values := evalSessionRego(t, sessionRego(t, renderTestResources(t), proxy), regoInput(
		map[string]any{"anonymous": true},
		map[string]any{
			"cookie":              "_maas_consumer_proxy=valid-session; app=1",
			"x-auth-request-user": "evil",
			"x-maas-identity":     `{"source":"oidc","claims":{"sub":"evil","org_id":"org-evil"}}`,
		},
	))

	identity := identityOf(t, values)
	if identity["authenticated"] != true || identity["username"] != "bob" ||
		identity["authorization"] != "Bearer "+token || identity["id_token"] != token {
		t.Errorf("session identity = %v, want the proxy's verified user and token", identity)
	}
	// x-auth-request-email is mapped from the proxy's response header.
	if identity["email"] != "bob@cluster.local" {
		t.Errorf("session email = %v, want the proxy's x-auth-request-email", identity["email"])
	}
	forwarded := forwardedClaims(t, values)
	if forwarded["sub"] != "bob-sub" || forwarded["org_id"] != "org-b" {
		t.Errorf("x-maas-identity claims = %v, want the ones decoded from the verified token", forwarded)
	}
	if values["application_cookies"] != "app=1" {
		t.Errorf("application_cookies = %q", values["application_cookies"])
	}
	if len(*seen) != 1 || !strings.Contains((*seen)[0], "_maas_consumer_proxy=valid-session") {
		t.Errorf("proxy calls = %v, want one call carrying the session cookie", *seen)
	}
}

// Every case without a verified identity fails closed (authenticated=false),
// which the require-auth rule turns into the sign-in redirect.
func TestOIDCSessionRegoFailsClosed(t *testing.T) {
	proxy, _ := stubAuthProxy(t)
	emptyToken, _ := stubAuthProxyWithToken(t, "")
	noUsername := oidcClaims(nil)
	delete(noUsername, "preferred_username")
	delete(noUsername, "sub")
	cases := map[string]struct {
		proxy *httptest.Server
		input map[string]any
	}{
		"expired or unknown session": {proxy: proxy, input: regoInput(map[string]any{"anonymous": true},
			map[string]any{"cookie": "_maas_consumer_proxy=expired"})},
		"no session cookie": {proxy: proxy, input: regoInput(map[string]any{"anonymous": true},
			map[string]any{"cookie": "app=1"})},
		"no cookie header": {proxy: proxy, input: regoInput(map[string]any{"anonymous": true}, map[string]any{})},
		"proxy accepts but returns no token": {proxy: emptyToken, input: regoInput(map[string]any{"anonymous": true},
			map[string]any{"cookie": "_maas_consumer_proxy=valid-session"})},
		"JWT without a username": {proxy: proxy, input: regoInput(noUsername,
			map[string]any{"authorization": "Bearer " + fakeJWT(t, noUsername)})},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			policy := sessionRego(t, renderTestResources(t), tc.proxy)
			if identity := identityOf(t, evalSessionRego(t, policy, tc.input)); identity["authenticated"] != false {
				t.Errorf("identity = %v, want authenticated=false", identity)
			}
		})
	}
}

// The OIDC client binding only accepts tokens from the configured issuer and
// client, and cannot be skipped by a token claiming "anonymous": false.
func TestOIDCClientBoundRule(t *testing.T) {
	session := findResource(t, renderTestResources(t), "AuthPolicy", "maas-consumer-portal-session")
	rule, found, err := unstructured.NestedMap(session.Object, "spec", "rules", "authorization", "client-bound")
	if !found || err != nil {
		t.Fatalf("client-bound rule missing (found=%t err=%v)", found, err)
	}
	when, ok := firstNestedMap(t, rule, "when")["predicate"].(string)
	if !ok {
		t.Fatalf("client-bound when predicate is not a string: %v", rule)
	}
	patterns, _, _ := unstructured.NestedSlice(rule, "patternMatching", "patterns")
	var predicates []string
	for _, p := range patterns {
		pm, _ := p.(map[string]any)
		if predicate, ok := pm["predicate"].(string); ok {
			predicates = append(predicates, predicate)
		}
	}
	if len(predicates) != 2 {
		t.Fatalf("client-bound patterns = %v, want the iss and azp checks", patterns)
	}
	allowed := func(identity map[string]any) bool {
		auth := map[string]any{"identity": identity}
		for _, predicate := range predicates {
			if !evalCELPredicate(t, predicate, auth) {
				return false
			}
		}
		return true
	}

	cases := map[string]struct {
		identity    map[string]any
		wantApplied bool
		wantAllowed bool
	}{
		"configured issuer and client": {identity: oidcClaims(nil), wantApplied: true, wantAllowed: true},
		"another client":               {identity: oidcClaims(map[string]any{"azp": "other-client"}), wantApplied: true},
		"another issuer":               {identity: oidcClaims(map[string]any{"iss": "https://evil.example.com/realms/x"}), wantApplied: true},
		"no azp":                       {identity: func() map[string]any { c := oidcClaims(nil); delete(c, "azp"); return c }(), wantApplied: true},
		"token claiming anonymous false": {
			identity: oidcClaims(map[string]any{"anonymous": false, "azp": "other-client"}), wantApplied: true,
		},
		"anonymous browser identity": {identity: map[string]any{"anonymous": true}, wantApplied: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			applied := evalCELPredicate(t, when, map[string]any{"identity": tc.identity})
			if applied != tc.wantApplied {
				t.Fatalf("when = %t, want %t", applied, tc.wantApplied)
			}
			if applied && allowed(tc.identity) != tc.wantAllowed {
				t.Errorf("client binding allowed = %t, want %t", !tc.wantAllowed, tc.wantAllowed)
			}
		})
	}
}
