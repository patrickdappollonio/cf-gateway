package gateway

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestProgrammedOriginsStayOnClusterIPAfterExternalNameChange(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	route := httpRoute("api", host, "/", gatewayv1.PathMatchPathPrefix, "web", "api")
	route.Annotations = map[string]string{"cf-gateway.dev/backend-protocol": "https", "cf-gateway.dev/connect-timeout": "3s"}
	other := httpRoute("other", host, "/other", gatewayv1.PathMatchPathPrefix, "web", "other")
	route.Spec.Rules = append(route.Spec.Rules, other.Spec.Rules[0])
	input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
	input.Services = []corev1.Service{service("infra", "api", 8080), serviceAtIP("infra", "other", "fd00::2", 8080)}
	programmed := Compile(input)

	backend := &input.Services[0]
	backend.Spec.Type = corev1.ServiceTypeExternalName
	backend.Spec.ExternalName = "unlisted.example.net"
	backend.Spec.ClusterIP = ""
	for _, tc := range []struct{ path, service, serverName string }{
		{"/", "https://10.96.0.27:8080", "api.infra.svc.cluster.test"},
		{"/other", "https://[fd00::2]:8080", "other.infra.svc.cluster.test"},
	} {
		rule := matchRule(t, programmed.Rules, host, tc.path)
		if rule.Service != tc.service || rule.Origin["originServerName"] != tc.serverName || rule.Origin["connectTimeout"] != "3s" {
			t.Errorf("programmed rule for %q = %+v, want %s with TLS name %s and timeout 3s", tc.path, rule, tc.service, tc.serverName)
		}
	}
	updated := Compile(input)
	checkCondition(t, updated.HTTPRoutes[objectKey(&route)][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "RefNotPermitted", route.Generation)
	if rule := matchRule(t, updated.Rules, host, "/"); rule.Service != badUpstream || rule.Origin != nil {
		t.Errorf("unlisted origin after reconciliation = %+v", rule)
	}
}

func TestExternalNameHTTPBackend(t *testing.T) {
	const target = "origin.example.net"
	for _, tc := range []struct {
		name, allowlist, externalName string
		resolved                      metav1.ConditionStatus
		resolvedReason, upstream      string
		mutate                        func(*gatewayv1.HTTPRoute, *corev1.Service)
	}{
		{"matching exact name", "static.example.net, " + target, target, metav1.ConditionTrue, "ResolvedRefs", "https://origin.example.net.:8080", nil},
		{"absolute name", "ORIGIN.EXAMPLE.NET.", target, metav1.ConditionTrue, "ResolvedRefs", "https://origin.example.net.:8080", nil},
		{"wildcard", "static.example.org, *.EXAMPLE.NET.", "Origin.example.net.", metav1.ConditionTrue, "ResolvedRefs", "https://origin.example.net.:8080", nil},
		{"wildcard apex", "*.example.net", "example.net", metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"wildcard deeper", "*.example.net", "child." + target, metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"wildcard lookalike", "*.example.net", "origin.badexample.net", metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"wildcard extra suffix", "*.example.net", target + ".invalid", metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"wildcard service", "*.example.net", "*.example.net", metav1.ConditionFalse, "InvalidKind", badUpstream, nil},
		{"malformed service", "*.example.net", "-bad.example.net", metav1.ConditionFalse, "InvalidKind", badUpstream, nil},
		{"URL service", "*.example.net", "https://" + target, metav1.ConditionFalse, "InvalidKind", badUpstream, nil},
		{"IP service", "*.example.net", "127.0.0.1", metav1.ConditionFalse, "InvalidKind", badUpstream, nil},
		{"route cannot opt in", "", target, metav1.ConditionFalse, "RefNotPermitted", badUpstream, func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/allowed-external-names": "*.example.net"}
		}},
		{"different name", target, "other.example.net", metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"subdomain", target, "child." + target, metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"disabled", "", target, metav1.ConditionFalse, "RefNotPermitted", badUpstream, nil},
		{"invalid service target", target, "origin.example.net:8080", metav1.ConditionFalse, "InvalidKind", badUpstream, nil},
		{"missing port", target, target, metav1.ConditionFalse, "BackendNotFound", badUpstream, func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].BackendRefs[0].Port = nil
		}},
		{"wrong port", target, target, metav1.ConditionFalse, "BackendNotFound", badUpstream, func(_ *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].Port = 443
		}},
		{"non-TCP port", target, target, metav1.ConditionFalse, "UnsupportedProtocol", badUpstream, func(_ *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].Protocol = corev1.ProtocolUDP
		}},
		{"incompatible app protocol", target, target, metav1.ConditionFalse, "UnsupportedProtocol", badUpstream, func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/backend-protocol": "http"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fixture(httpListener("web", "api.example.com"))
			if tc.allowlist != "" {
				input.Gateway.Annotations = map[string]string{"cf-gateway.dev/allowed-external-names": tc.allowlist}
			}
			route := httpRoute("api", "api.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "api")
			backend := service("infra", "api", 8080)
			backend.Spec.Type = corev1.ServiceTypeExternalName
			backend.Spec.ExternalName = tc.externalName
			backend.Spec.ClusterIP = ""
			backend.Spec.Ports[0].AppProtocol = new("https")
			if tc.mutate != nil {
				tc.mutate(&route, &backend)
			}
			input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
			input.Services = []corev1.Service{backend}
			result := Compile(input)
			checkCondition(t, result.GatewayConditions, "Accepted", metav1.ConditionTrue, "Accepted", input.Gateway.Generation)
			status := result.HTTPRoutes[objectKey(&route)][0]
			checkCondition(t, status.Conditions, "ResolvedRefs", tc.resolved, tc.resolvedReason, route.Generation)
			if rule := matchRule(t, result.Rules, "api.example.com", "/"); rule.Service != tc.upstream || rule.Origin != nil {
				t.Errorf("origin = %+v, want %q without origin overrides", rule, tc.upstream)
			}
		})
	}
}

func TestInvalidExternalNameAllowlist(t *testing.T) {
	for _, name := range []string{
		"", "127.0.0.1", "127.000.000.001", "0x7f.0.0.1", "::1", "localhost", "https://origin.example.net",
		"*", "*.", "*.net", "*.CO.UK.", "*.github.io", "*.kawasaki.jp", "*.*.example.net", "foo*.example.net", "foo.*.example.net",
		"*..example.net", "*.example.net..", "*.127.0.0.1", "*.example.123", "https://*.example.net", "*.example.net:443",
		"*." + strings.Repeat("abc.", 62) + "test",
		"origin.example.net:443", "name_.example.net", "origin..example.net", "origin.example.net..", "K.example.net", strings.Repeat("a", 64) + ".example.net",
	} {
		t.Run(name, func(t *testing.T) {
			input := fixture(httpListener("web", "api.example.com"))
			input.Gateway.Annotations = map[string]string{"cf-gateway.dev/allowed-external-names": "origin.example.net," + name}
			result := Compile(input)
			checkCondition(t, result.GatewayConditions, "Accepted", metav1.ConditionFalse, "InvalidParameters", input.Gateway.Generation)
		})
	}
}

func TestExternalNameTCPBackendRequiresReferenceGrant(t *testing.T) {
	input := fixture(gatewayv1.Listener{Name: "tcp", Protocol: gatewayv1.TCPProtocolType, Port: 5432})
	input.Gateway.Annotations = map[string]string{"cf-gateway.dev/allowed-external-names": "*.example.net"}
	route := tcpRoute("stream", "stream.example.com")
	route.Spec.Rules[0].BackendRefs[0].Namespace = new(gatewayv1.Namespace("origins"))
	input.TCPRoutes = []gatewayv1.TCPRoute{route}
	backend := service("origins", "db", 5432)
	backend.Spec.Type = corev1.ServiceTypeExternalName
	backend.Spec.ExternalName = "db.example.net"
	backend.Spec.ClusterIP = ""
	input.Services = []corev1.Service{backend}

	result := Compile(input)
	checkCondition(t, result.GatewayConditions, "Accepted", metav1.ConditionTrue, "Accepted", input.Gateway.Generation)
	checkCondition(t, result.TCPRoutes[objectKey(&route)][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "RefNotPermitted", route.Generation)
	if rule := matchRule(t, result.Rules, "stream.example.com", "/"); rule.Service != badUpstream {
		t.Errorf("origin without grant = %q, want %q", rule.Service, badUpstream)
	}
	input.ReferenceGrants = []gatewayv1.ReferenceGrant{grant("origins", "infra", "TCPRoute", "db")}
	result = Compile(input)
	status := result.TCPRoutes[objectKey(&route)][0]
	checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", route.Generation)
	checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
	if rule := matchRule(t, result.Rules, "stream.example.com", "/"); rule.Service != "tcp://db.example.net.:5432" {
		t.Errorf("origin with grant = %q, want %q", rule.Service, "tcp://db.example.net.:5432")
	}
}
