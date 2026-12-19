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

// Package selfmanifests_test guards the config/self kustomize trees: the
// OpenShift-only RBAC lives in rbac/ocp and only config/self/default pulls it
// in, and the XKS overlay inherits default without the OpenShift-specific
// resources, so it must not regress to shipping OpenShift-only rules,
// monitoring objects or service-ca wiring.
package selfmanifests_test

import (
	"fmt"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
)

const (
	mainRoleName      = "ai-gateway-controller-role"
	ocpRoleName       = "ai-gateway-controller-ocp-role"
	metricsService    = "ai-gateway-controller-metrics"
	metricsSecretName = "ai-gateway-controller-metrics-tls"
	metricsTLSMount   = "/tmp/k8s-metrics-server/metrics-certs"
)

// openShiftRuleKeys returns one key per OpenShift-only rule a ClusterRole
// grants, normalized over apiGroups, resources, verbs and resourceNames.
func openShiftRuleKeys(role unstructured.Unstructured) []string {
	var granted []string
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	for _, entry := range rules {
		rule, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		groups, _, _ := unstructured.NestedStringSlice(rule, "apiGroups")
		if !containsAny(groups, "route.openshift.io", "oauth.openshift.io", "config.openshift.io") {
			continue
		}
		key := fmt.Sprintf("%v %v %v %v",
			groups,
			mustStrings(rule, "resources"),
			mustStrings(rule, "verbs"),
			mustStrings(rule, "resourceNames"))
		granted = append(granted, key)
	}
	return granted
}

func containsAny(values []string, want ...string) bool {
	for _, value := range values {
		for _, w := range want {
			if value == w {
				return true
			}
		}
	}
	return false
}

func mustStrings(rule map[string]any, field string) []string {
	values, _, _ := unstructured.NestedStringSlice(rule, field)
	if values == nil {
		values = []string{}
	}
	return values
}

func findClusterRole(t *testing.T, dir, name string) *unstructured.Unstructured {
	t.Helper()
	resources, err := render.Build(dir)
	if err != nil {
		t.Fatalf("render.Build %s: %v", dir, err)
	}
	for i := range resources {
		if resources[i].GetKind() == "ClusterRole" && resources[i].GetName() == name {
			return &resources[i]
		}
	}
	return nil
}

// The default overlay carries the OpenShift-only rules in a dedicated
// ClusterRole, and the main role has none of them.
func TestDefaultSplitsOpenShiftRBAC(t *testing.T) {
	main := findClusterRole(t, "../../config/self/default", mainRoleName)
	if main == nil {
		t.Fatalf("default is missing the main ClusterRole %s", mainRoleName)
	}
	ocp := findClusterRole(t, "../../config/self/default", ocpRoleName)
	if ocp == nil {
		t.Fatalf("default is missing the OpenShift-only ClusterRole %s", ocpRoleName)
	}
	if granted := openShiftRuleKeys(*main); len(granted) != 0 {
		t.Errorf("main ClusterRole grants OpenShift-only rules %v; they belong in %s", granted, ocpRoleName)
	}
	// The ocp role grants exactly the OpenShift-only rules the main role had
	// before the split, with their verbs and resourceName scoping intact.
	want := []string{
		"[route.openshift.io] [routes] [get list] []",
		"[oauth.openshift.io] [oauthclients] [create] []",
		"[oauth.openshift.io] [oauthclients] [get update patch delete] [maas-consumer-portal-models-as-a-service]",
		"[config.openshift.io] [authentications] [get list watch] []",
	}
	granted := openShiftRuleKeys(*ocp)
	if !reflect.DeepEqual(granted, want) {
		t.Errorf("%s grants %v, want %v", ocpRoleName, granted, want)
	}
}

// The XKS overlay inherits config/self/default and keeps the controller
// deployable and secure on a non-OpenShift cluster: no OpenShift-only RBAC or
// monitoring, and the metrics cert comes from cert-manager instead of
// service-ca, so the mounted Secret exists and metrics stay HTTPS.
func TestXKSOverlayIsDeployableWithoutOpenShift(t *testing.T) {
	resources, err := render.Build("../../config/self/overlays/xks")
	if err != nil {
		t.Fatalf("render.Build xks: %v", err)
	}
	var (
		sawParamsConfigMap bool
		sawIngressPolicy   bool
		sawMetricsService  bool
		sawMetricsCert     bool
		metricsCert        unstructured.Unstructured
		paramsNamespace    string
		xksIssuer          string
	)
	for _, resource := range resources {
		switch resource.GetKind() {
		case "ClusterRole":
			if granted := openShiftRuleKeys(resource); len(granted) != 0 {
				t.Errorf("XKS ClusterRole %s grants OpenShift-only rules %v", resource.GetName(), granted)
			}
			if resource.GetName() == ocpRoleName {
				t.Errorf("XKS overlay ships the OpenShift-only ClusterRole %s", ocpRoleName)
			}
		case "ClusterRoleBinding":
			if resource.GetName() == "ai-gateway-controller-ocp-rolebinding" {
				t.Error("XKS overlay ships the OpenShift-only ClusterRoleBinding ai-gateway-controller-ocp-rolebinding")
			}
		case "ServiceMonitor":
			t.Errorf("XKS overlay ships the ServiceMonitor %s", resource.GetName())
		case "Service":
			if resource.GetName() != metricsService {
				t.Errorf("XKS overlay ships unexpected Service %s", resource.GetName())
				continue
			}
			sawMetricsService = true
			if _, found, _ := unstructured.NestedString(resource.Object,
				"metadata", "annotations", "service.beta.openshift.io/serving-cert-secret-name"); found {
				t.Errorf("XKS metrics Service keeps the OpenShift service-ca annotation; "+
					"cert-manager issues %s instead", metricsSecretName)
			}
		case "Certificate":
			if resource.GetName() != "ai-gateway-controller-metrics" {
				t.Errorf("XKS overlay ships unexpected Certificate %s", resource.GetName())
				continue
			}
			sawMetricsCert = true
			metricsCert = resource
		case "NetworkPolicy":
			// Exactly one policy: the controller's own ingress isolation,
			// allowing only kubelet health probes. The base's monitoring
			// policy (OpenShift monitoring namespaces) must be gone.
			if resource.GetName() != "ai-gateway-controller-xks-ingress" {
				t.Errorf("XKS overlay ships unexpected NetworkPolicy %s", resource.GetName())
			}
			sawIngressPolicy = true
			ingress, _, _ := unstructured.NestedSlice(resource.Object, "spec", "ingress")
			for _, entry := range ingress {
				rule, _ := entry.(map[string]any)
				ports, _, _ := unstructured.NestedSlice(rule, "ports")
				if len(ports) == 0 {
					t.Error("XKS ingress policy has an ingress rule without ports; it would admit all traffic")
				}
				for _, p := range ports {
					port, _ := p.(map[string]any)
					if port["port"] != int64(8081) {
						t.Errorf("XKS ingress policy allows port %v, want only the health probe port 8081", port["port"])
					}
				}
			}
		case "ConfigMap":
			// Proves the overlay inherits default's params.env and image
			// replacement instead of duplicating them.
			if resource.GetName() == "ai-gateway-controller-parameters" {
				sawParamsConfigMap = true
				paramsNamespace, _, _ = unstructured.NestedString(resource.Object, "data", "namespace")
			}
			// The xKS params carry the CA issuer the Certificate requests.
			if resource.GetName() == "ai-gateway-controller-xks-parameters" {
				xksIssuer, _, _ = unstructured.NestedString(resource.Object, "data", "ISSUER_REF_NAME")
			}
		case "Deployment":
			assertXKSDeployment(t, resource)
		}
	}
	if !sawMetricsService {
		t.Error("XKS overlay is missing the metrics Service; secure metrics stay available on xKS")
	}
	if !sawMetricsCert {
		t.Errorf("XKS overlay is missing the cert-manager Certificate for %s", metricsSecretName)
	} else {
		if paramsNamespace == "" {
			t.Error("XKS render is missing the namespace param used for the Certificate SANs")
		}
		if xksIssuer == "" {
			t.Error("XKS render is missing the ai-gateway-controller-xks-parameters " +
				"ConfigMap with ISSUER_REF_NAME")
		}
		assertMetricsCertificate(t, metricsCert, paramsNamespace, xksIssuer)
	}
	if !sawIngressPolicy {
		t.Error("XKS overlay is missing the controller ingress NetworkPolicy")
	}
	if !sawParamsConfigMap {
		t.Error("XKS overlay is missing the ai-gateway-controller-parameters ConfigMap; " +
			"it should inherit config/self/default rather than duplicate it")
	}
}

// assertMetricsCertificate pins the cert-manager Certificate that replaces
// service-ca: it must issue into the Secret the base Deployment mounts, and
// its SANs and issuerRef must come from the params (namespace from the
// shared ai-gateway-controller-parameters, issuer from the xKS
// ai-gateway-controller-xks-parameters), not from hardcoded values.
func assertMetricsCertificate(t *testing.T, certificate unstructured.Unstructured, namespace, issuer string) {
	t.Helper()
	secretName, _, _ := unstructured.NestedString(certificate.Object, "spec", "secretName")
	if secretName != metricsSecretName {
		t.Errorf("XKS Certificate issues into Secret %q, want %q (the Secret the Deployment mounts)",
			secretName, metricsSecretName)
	}
	wantDNS := metricsService + "." + namespace + ".svc"
	dnsNames, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
	if !containsAny(dnsNames, wantDNS) {
		t.Errorf("XKS Certificate dnsNames %v lack the metrics Service name %q", dnsNames, wantDNS)
	}
	if !containsAny(dnsNames, wantDNS+".cluster.local") {
		t.Errorf("XKS Certificate dnsNames %v lack the cluster-local name %q", dnsNames, wantDNS+".cluster.local")
	}
	commonName, _, _ := unstructured.NestedString(certificate.Object, "spec", "commonName")
	if commonName != wantDNS {
		t.Errorf("XKS Certificate commonName = %q, want %q", commonName, wantDNS)
	}
	gotIssuer, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "name")
	if gotIssuer != issuer {
		t.Errorf("XKS Certificate issuerRef.name = %q, want %q from the xKS params", gotIssuer, issuer)
	}
}

func assertXKSDeployment(t *testing.T, deployment unstructured.Unstructured) {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 {
		t.Fatal("XKS Deployment has no containers")
	}
	container, _ := containers[0].(map[string]any)
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	if containsAny(args, "--metrics-secure=false") {
		t.Errorf("XKS Deployment args %v disable secure metrics; cert-manager provides the serving cert", args)
	}
	// The base's metrics-certs volume must stay wired to the cert-manager
	// Secret: without it the pod cannot start (no service-ca on xKS).
	secretName := ""
	volumes, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "volumes")
	for _, v := range volumes {
		volume, _ := v.(map[string]any)
		if volume["name"] == "metrics-certs" {
			secretName, _, _ = unstructured.NestedString(volume, "secret", "secretName")
		}
	}
	if secretName != metricsSecretName {
		t.Errorf("XKS Deployment metrics-certs volume references Secret %q, want the cert-manager-issued %q",
			secretName, metricsSecretName)
	}
	mounts, _, _ := unstructured.NestedSlice(container, "volumeMounts")
	sawMount := false
	for _, m := range mounts {
		mount, _ := m.(map[string]any)
		if mount["name"] == "metrics-certs" && mount["mountPath"] == metricsTLSMount {
			sawMount = true
		}
	}
	if !sawMount {
		t.Errorf("XKS Deployment does not mount metrics-certs at %s", metricsTLSMount)
	}
}

// The OpenDataHub CA chain fixture (test/xks-env/cert-manager) is its own
// kustomize root — the CA Certificate must live in the cert-manager
// namespace, so the chain cannot be part of the deploy overlays. This pins
// the fixture: bootstrap issuer, CA Certificate in cert-manager, and the
// ClusterIssuer the XKS Certificate references.
func TestOpenDataHubCAChain(t *testing.T) {
	resources, err := render.Build("../../test/xks-env/cert-manager")
	if err != nil {
		t.Fatalf("render.Build cert-manager: %v", err)
	}
	var sawCA bool
	for _, resource := range resources {
		switch name := resource.GetName(); {
		case resource.GetKind() == "ClusterIssuer" && name == "opendatahub-selfsigned-issuer":
			selfSigned, _, _ := unstructured.NestedMap(resource.Object, "spec", "selfSigned")
			if selfSigned == nil {
				t.Error("opendatahub-selfsigned-issuer lacks spec.selfSigned")
			}
		case resource.GetKind() == "Certificate" && name == "opendatahub-ca":
			sawCA = true
			if ns := resource.GetNamespace(); ns != "cert-manager" {
				t.Errorf("opendatahub-ca Certificate is in namespace %q, want cert-manager; "+
					"the opendatahub-ca-issuer ClusterIssuer reads its secret from there", ns)
			}
			secretName, _, _ := unstructured.NestedString(resource.Object, "spec", "secretName")
			// #nosec G101 -- "opendatahub-ca" is a manifest object name, not a credential.
			if secretName != "opendatahub-ca" {
				t.Errorf("opendatahub-ca issues into Secret %q, want opendatahub-ca", secretName)
			}
		case resource.GetKind() == "ClusterIssuer" && name == "opendatahub-ca-issuer":
			caSecret, _, _ := unstructured.NestedString(resource.Object, "spec", "ca", "secretName")
			// #nosec G101 -- "opendatahub-ca" is a manifest object name, not a credential.
			if caSecret != "opendatahub-ca" {
				t.Errorf("opendatahub-ca-issuer CA secretName = %q, want opendatahub-ca", caSecret)
			}
		default:
			t.Errorf("cert-manager root ships unexpected %s %s", resource.GetKind(), name)
		}
	}
	if !sawCA {
		t.Error("cert-manager root is missing the opendatahub-ca Certificate")
	}
}
