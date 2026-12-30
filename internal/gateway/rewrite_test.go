package gateway

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestCompileHTTPHostnameRewrite(t *testing.T) {
	const publicHost = "api.example.com"
	const originHost = "origin.example.com"
	for _, test := range []struct {
		name        string
		annotations map[string]string
		ruleFilters []gatewayv1.HTTPRouteFilter
		backFilters []gatewayv1.HTTPRouteFilter
		zeroFilters []gatewayv1.HTTPRouteFilter
		wantOrigin  map[string]any
		wantService string
	}{
		{
			name: "rule hostname only", ruleFilters: hostnameRewrite(originHost),
			wantOrigin:  map[string]any{"httpHostHeader": originHost},
			wantService: "http://10.96.0.27:8080",
		},
		{
			name:        "active backend hostname with default TLS identity",
			annotations: map[string]string{AnnotationPrefix + "backend-protocol": "https"},
			backFilters: hostnameRewrite(originHost),
			wantOrigin:  map[string]any{"httpHostHeader": originHost, "originServerName": "api.infra.svc.cluster.test"},
			wantService: "https://10.96.0.27:8080",
		},
		{
			name: "same rule and backend hostname with explicit TLS identity",
			annotations: map[string]string{
				AnnotationPrefix + "backend-protocol":   "https",
				AnnotationPrefix + "http-host-header":   "ORIGIN.example.com",
				AnnotationPrefix + "origin-server-name": "certificate.example.com",
			},
			ruleFilters: hostnameRewrite(originHost), backFilters: hostnameRewrite(originHost),
			wantOrigin:  map[string]any{"httpHostHeader": originHost, "originServerName": "certificate.example.com"},
			wantService: "https://10.96.0.27:8080",
		},
		{
			name: "unsupported path rewrite on inactive backend is ignored",
			zeroFilters: []gatewayv1.HTTPRouteFilter{{
				Type: gatewayv1.HTTPRouteFilterURLRewrite,
				URLRewrite: &gatewayv1.HTTPURLRewriteFilter{Path: &gatewayv1.HTTPPathModifier{
					Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: new("/unused"),
				}},
			}},
			wantService: "http://10.96.0.27:8080",
		},
		{
			name:        "inactive backend rewrite is ignored",
			wantService: "http://10.96.0.27:8080",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := fixture(httpListener("web", publicHost))
			route := httpRoute("api", publicHost, "/rewrite", gatewayv1.PathMatchPathPrefix, "web", "api")
			route.Annotations = test.annotations
			rewritten := &route.Spec.Rules[0]
			rewritten.Filters = test.ruleFilters
			rewritten.BackendRefs[0].Filters = test.backFilters

			disabled := httpBackend("disabled")
			disabled.Weight = new(int32(0))
			disabled.Filters = test.zeroFilters
			if disabled.Filters == nil {
				disabled.Filters = hostnameRewrite("disabled.example.net")
			}
			rewritten.BackendRefs = append(rewritten.BackendRefs, disabled)

			plain := httpRoute("unused", publicHost, "/", gatewayv1.PathMatchPathPrefix, "web", "api")
			route.Spec.Rules = append(route.Spec.Rules, plain.Spec.Rules[0])
			snapshot.HTTPRoutes = []gatewayv1.HTTPRoute{route}
			snapshot.Services = []corev1.Service{service("infra", "api", 8080), service("infra", "disabled", 8080)}

			result := Compile(snapshot)
			status := result.HTTPRoutes[objectKey(&route)][0]
			checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
			checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", route.Generation)
			if meta.FindStatusCondition(status.Conditions, "PartiallyInvalid") != nil {
				t.Errorf("valid route has a partially invalid condition: %#v", status.Conditions)
			}
			got := matchRule(t, result.Rules, publicHost, "/rewrite/item")
			if got.Hostname != publicHost || got.Service != test.wantService || got.DisableDNS || !reflect.DeepEqual(got.Origin, test.wantOrigin) {
				t.Errorf("rewritten rule = %#v, want service %q and origin %#v", got, test.wantService, test.wantOrigin)
			}

			plainRule := matchRule(t, result.Rules, publicHost, "/plain")
			wantPlainHeader := test.annotations[AnnotationPrefix+"http-host-header"]
			if hostHeader, _ := plainRule.Origin["httpHostHeader"].(string); hostHeader != wantPlainHeader {
				t.Errorf("plain rule = %#v, want original origin Host override %q", plainRule, wantPlainHeader)
			}
		})
	}
}

func TestCompileRejectsUnsupportedHTTPHostnameRewrite(t *testing.T) {
	const publicHost = "api.example.com"
	const originHost = "origin.example.com"
	for _, test := range []struct {
		name        string
		ruleFilters []gatewayv1.HTTPRouteFilter
		backFilters []gatewayv1.HTTPRouteFilter
		annotations map[string]string
		extraActive bool
	}{
		{
			name:        "different rule and backend rewrites",
			ruleFilters: hostnameRewrite(originHost),
			backFilters: hostnameRewrite("other.example.com"),
		},
		{
			name:        "conflicting Host annotation",
			ruleFilters: hostnameRewrite(originHost),
			annotations: map[string]string{AnnotationPrefix + "http-host-header": originHost + ":443"},
		},
		{
			name:        "SNI derived from Host",
			backFilters: hostnameRewrite(originHost),
			annotations: map[string]string{
				AnnotationPrefix + "backend-protocol":  "https",
				AnnotationPrefix + "match-sni-to-host": "true",
			},
		},
		{
			name:        "multiple active backends",
			backFilters: hostnameRewrite(originHost),
			extraActive: true,
		},
		{
			name: "path and hostname",
			ruleFilters: []gatewayv1.HTTPRouteFilter{{
				Type: gatewayv1.HTTPRouteFilterURLRewrite,
				URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
					Hostname: new(gatewayv1.PreciseHostname(originHost)),
					Path: &gatewayv1.HTTPPathModifier{
						Type:            gatewayv1.FullPathHTTPPathModifier,
						ReplaceFullPath: new("/other"),
					},
				},
			}},
		},
		{
			name:        "missing filter configuration",
			backFilters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterURLRewrite}},
		},
		{
			name: "missing hostname",
			ruleFilters: []gatewayv1.HTTPRouteFilter{{
				Type: gatewayv1.HTTPRouteFilterURLRewrite, URLRewrite: &gatewayv1.HTTPURLRewriteFilter{},
			}},
		},
		{name: "wildcard hostname", ruleFilters: hostnameRewrite("*.example.com")},
		{name: "IP address", ruleFilters: hostnameRewrite("192.0.2.1")},
		{name: "hostname with port", ruleFilters: hostnameRewrite("origin.example.com:443")},
		{name: "uppercase hostname", ruleFilters: hostnameRewrite("Origin.example.com")},
		{name: "duplicate rewrite", ruleFilters: append(hostnameRewrite(originHost), hostnameRewrite(originHost)...)},
		{
			name: "combined with redirect",
			ruleFilters: append(hostnameRewrite(originHost), gatewayv1.HTTPRouteFilter{
				Type: gatewayv1.HTTPRouteFilterRequestRedirect, RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{},
			}),
		},
		{
			name: "mismatched filter configuration",
			ruleFilters: []gatewayv1.HTTPRouteFilter{{
				Type:            gatewayv1.HTTPRouteFilterURLRewrite,
				URLRewrite:      &gatewayv1.HTTPURLRewriteFilter{Hostname: new(gatewayv1.PreciseHostname(originHost))},
				RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{},
			}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := fixture(httpListener("web", publicHost))
			route := httpRoute("api", publicHost, "/rewrite", gatewayv1.PathMatchPathPrefix, "web", "api")
			route.Annotations = test.annotations
			rule := &route.Spec.Rules[0]
			rule.Filters = test.ruleFilters
			rule.BackendRefs[0].Filters = test.backFilters
			if test.extraActive {
				rule.BackendRefs = append(rule.BackendRefs, httpBackend("api"))
			}

			fallback := httpRoute("fallback", publicHost, "/", gatewayv1.PathMatchPathPrefix, "web", "api")
			snapshot.HTTPRoutes = []gatewayv1.HTTPRoute{route, fallback}
			snapshot.Services = []corev1.Service{service("infra", "api", 8080)}

			result := Compile(snapshot)
			status := result.HTTPRoutes[objectKey(&route)][0]
			checkCondition(t, status.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", route.Generation)
			checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", route.Generation)
			got := matchRule(t, result.Rules, publicHost, "/rewrite/item")
			if got.Service != badUpstream || !got.DisableDNS || got.Origin != nil {
				t.Errorf("invalid rewrite = %#v, want a 500 without origin settings or managed DNS", got)
			}
			if got := matchRule(t, result.Rules, publicHost, "/plain"); got.Service != "http://10.96.0.27:8080" {
				t.Errorf("fallback rule = %#v", got)
			}
		})
	}
}

func hostnameRewrite(hostname gatewayv1.PreciseHostname) []gatewayv1.HTTPRouteFilter {
	return []gatewayv1.HTTPRouteFilter{{
		Type:       gatewayv1.HTTPRouteFilterURLRewrite,
		URLRewrite: &gatewayv1.HTTPURLRewriteFilter{Hostname: &hostname},
	}}
}
