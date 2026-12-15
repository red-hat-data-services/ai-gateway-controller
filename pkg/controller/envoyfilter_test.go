package controller

import (
	"slices"
	"sort"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/ai-gateway-controller/pkg/render"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

func TestGatewayHTTPFilterOrderRunsSharedPostAuthBeforeExternalModel(t *testing.T) {
	const gateway, namespace = "test-gateway", "gateway-system"

	base, err := render.Build("../../config/manifests/external-model/overlays/odh")
	if err != nil {
		t.Fatal(err)
	}

	tenants := []struct {
		name            string
		tenantID        string
		tenantNamespace string
	}{
		{name: "default tenant", tenantID: "", tenantNamespace: "models-as-a-service"},
		{name: "named tenant", tenantID: "team-a", tenantNamespace: "team-a"},
	}

	anchors := []struct {
		name      string
		subFilter string
	}{
		{name: "istio <=1.25 wasmplugin", subFilter: "extenstions.istio.io/wasmplugin/" + namespace + ".kuadrant-" + gateway},
		{name: "istio 1.26-1.29 wasmplugin", subFilter: "extensions.istio.io/wasmplugin/" + namespace + ".kuadrant-" + gateway},
		{name: "istio >=1.30 trafficextension", subFilter: "extensions.istio.io/trafficextension/" + namespace + ".kuadrant-" + gateway + "~istio-translated-wasmplugin"},
		{name: "rhcl wasm", subFilter: "envoy.filters.http.wasm"},
	}

	type prioritizedFilter struct {
		obj      unstructured.Unstructured
		priority int64
	}

	for _, tenantCase := range tenants {
		t.Run(tenantCase.name, func(t *testing.T) {
			resources := render.PostRender(base, render.Params{Namespace: namespace, GatewayName: gateway})
			resources, err := tenant.Rename(resources, tenantCase.tenantID, namespace)
			if err != nil {
				t.Fatal(err)
			}
			resources, err = tenant.SplitPostAuthResources(resources, tenantCase.tenantID, namespace, tenantCase.tenantNamespace)
			if err != nil {
				t.Fatal(err)
			}

			var filters []prioritizedFilter
			priorities := make(map[string]int64)
			for _, u := range resources {
				if u.GetKind() != "EnvoyFilter" {
					continue
				}
				priority, found, err := unstructured.NestedInt64(u.Object, "spec", "priority")
				if err != nil || !found {
					t.Fatalf("%s priority: found=%t err=%v", u.GetName(), found, err)
				}
				filters = append(filters, prioritizedFilter{obj: u, priority: priority})
				priorities[u.GetName()] = priority
			}

			sharedName := tenant.PayloadProcessingEnvoyFilterName(tenantCase.tenantID)
			externalName := tenant.PayloadProcessingExternalModelFilterNameForTenant(tenantCase.tenantID)
			sharedPriority, ok := priorities[sharedName]
			if !ok {
				t.Fatalf("missing EnvoyFilter %s", sharedName)
			}
			externalPriority, ok := priorities[externalName]
			if !ok {
				t.Fatalf("missing EnvoyFilter %s", externalName)
			}
			if sharedPriority <= 0 || sharedPriority >= externalPriority {
				t.Fatalf("want 0 < %s priority < %s priority, got %d and %d", sharedName, externalName, sharedPriority, externalPriority)
			}

			sort.SliceStable(filters, func(i, j int) bool {
				if filters[i].priority != filters[j].priority {
					return filters[i].priority < filters[j].priority
				}
				return filters[i].obj.GetName() < filters[j].obj.GetName()
			})

			for _, tc := range anchors {
				t.Run(tc.name, func(t *testing.T) {
					chain := []string{tc.subFilter, "envoy.filters.http.ext_proc", "envoy.filters.http.router"}
					for _, ef := range filters {
						patches, _, err := unstructured.NestedSlice(ef.obj.Object, "spec", "configPatches")
						if err != nil {
							t.Fatalf("%s configPatches: %v", ef.obj.GetName(), err)
						}
						for _, raw := range patches {
							patch, ok := raw.(map[string]any)
							if !ok || patch["applyTo"] != "HTTP_FILTER" {
								continue
							}
							anchor, found, err := unstructured.NestedString(patch, "match", "listener", "filterChain", "filter", "subFilter", "name")
							if err != nil || !found {
								t.Fatalf("%s HTTP_FILTER patch missing subFilter.name: found=%t err=%v", ef.obj.GetName(), found, err)
							}
							idx := slices.Index(chain, anchor)
							if idx < 0 {
								continue
							}
							op, found, err := unstructured.NestedString(patch, "patch", "operation")
							if err != nil || !found {
								t.Fatalf("%s HTTP_FILTER patch missing operation: found=%t err=%v", ef.obj.GetName(), found, err)
							}
							switch op {
							case "INSERT_BEFORE", "INSERT_AFTER":
								name, found, err := unstructured.NestedString(patch, "patch", "value", "name")
								if err != nil || !found || name == "" {
									t.Fatalf("%s HTTP_FILTER %s patch missing value.name: name=%q found=%t err=%v", ef.obj.GetName(), op, name, found, err)
								}
								if op == "INSERT_BEFORE" {
									chain = slices.Insert(chain, idx, name)
								} else {
									chain = slices.Insert(chain, idx+1, name)
								}
							case "REMOVE":
								chain = slices.Delete(chain, idx, idx+1)
							default:
								t.Fatalf("%s HTTP_FILTER patch has unexpected operation %q", ef.obj.GetName(), op)
							}
						}
					}

					wantChain := []string{
						"envoy.filters.http.ext_proc.ipp-pre",
						"envoy.filters.http.ext_proc.external-model-pre",
						tc.subFilter,
						"envoy.filters.http.ext_proc.ipp",
						"envoy.filters.http.ext_proc.external-model",
						"envoy.filters.http.ext_proc",
						"envoy.filters.http.router",
					}
					if !slices.Equal(chain, wantChain) {
						t.Fatalf("resulting HTTP filter chain = %v, want %v", chain, wantChain)
					}
				})
			}
		})
	}
}
