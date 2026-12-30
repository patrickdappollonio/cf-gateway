package gateway

import (
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestUnsupportedPathDoesNotFallThrough(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		pathType                            gatewayv1.PathMatchType
		routePath, requestPath, allowedPath string
	}{
		{"unsupported regex dialect", gatewayv1.PathMatchRegularExpression, "^/preview/(?=draft)draft$", "/preview/draft", "/other"},
		{"unsupported regex with alternation", gatewayv1.PathMatchRegularExpression, "^/other|^/preview/(?=draft)draft$", "/preview/draft", "/public"},
		{"unanchored unsupported regex", gatewayv1.PathMatchRegularExpression, "(?=draft)draft$", "/preview/draft", ""},
		{"unknown match type", "Unknown", "/preview/draft", "/preview/draft", ""},
		{"malformed escape", gatewayv1.PathMatchExact, "/preview/%", "/preview/%25", ""},
		{"unsupported regex with optional literal", gatewayv1.PathMatchRegularExpression, "^/previewx?/(?=draft)draft$", "/preview/draft", "/other"},
		{"complex lookahead", gatewayv1.PathMatchRegularExpression, "^/previewx?/(?=d.*t)draft$", "/preview/draft", "/other"},
		{"complex lookahead with flags", gatewayv1.PathMatchRegularExpression, "^/foo(?i)(?=x|y)x$|^/bar$", "/BAR", ""},
		{"invalid regex", gatewayv1.PathMatchRegularExpression, "^/preview/draft(", "/preview/draft", "/preview/open"},
		{"overlong regex", gatewayv1.PathMatchRegularExpression, strings.Repeat("a", 1025), "/preview/draft", ""},
		{"non-UTF-8 octet", gatewayv1.PathMatchExact, "/preview%FF", "/preview%FF", "/preview"},
		{"non-UTF-8 prefix", gatewayv1.PathMatchPathPrefix, "/preview%FF%FE", "/preview%FF%FE/draft", "/preview"},
		{"control octet", gatewayv1.PathMatchExact, "/preview%00", "/preview%00", "/preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const host = "api.example.com"
			input := fixture(httpListener("web", host))
			primary := httpRoute("preview", host, tc.routePath, tc.pathType, "web", "preview")
			fallback := httpRoute("fallback", host, "/", gatewayv1.PathMatchPathPrefix, "web", "fallback")
			nested := httpRoute("nested", host, "/preview", gatewayv1.PathMatchPathPrefix, "web", "fallback")
			sibling := httpRoute("sibling", host, "/valid", gatewayv1.PathMatchPathPrefix, "web", "preview")
			exact := httpRoute("exact", host, "/preview/live", gatewayv1.PathMatchExact, "web", "preview")
			input.HTTPRoutes = []gatewayv1.HTTPRoute{primary, fallback, nested, sibling, exact}
			input.Services = []corev1.Service{service("infra", "preview", 8080), serviceAtIP("infra", "fallback", "10.96.0.28", 8080)}
			parsed, err := url.ParseRequestURI(tc.requestPath)
			if err != nil {
				t.Fatal(err)
			}
			result := Compile(input)
			checkCondition(t, result.HTTPRoutes[objectKey(&primary)][0].Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", primary.Generation)
			if got := matchRule(t, result.Rules, host, parsed.Path); got.Service != "http_status:500" || !got.DisableDNS {
				t.Errorf("rejected path matched %+v", got)
			}
			if got := matchRule(t, result.Rules, host, "/preview/live"); got.Service != "http://10.96.0.27:8080" {
				t.Errorf("exact sibling matched %+v", got)
			}
			if tc.allowedPath != "" {
				if got := matchRule(t, result.Rules, host, "/valid/page"); got.Service != "http://10.96.0.27:8080" {
					t.Errorf("prefix sibling matched %+v", got)
				}
				if got := matchRule(t, result.Rules, host, tc.allowedPath); got.Service != "http://10.96.0.28:8080" {
					t.Errorf("unrelated path %q matched %+v", tc.allowedPath, got)
				}
			}
		})
	}
}

func TestTCPHostnameConflictAcrossListeners(t *testing.T) {
	input := fixture(
		gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType},
		gatewayv1.Listener{Name: "tcp2", Port: 5433, Protocol: gatewayv1.TCPProtocolType},
	)
	first := tcpRoute("database", "db.example.com")
	second := tcpRoute("analytics", "db.example.com")
	second.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	second.Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("tcp2"))
	second.Spec.Rules[0].BackendRefs[0].Name = "analytics"
	second.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(5433))
	input.TCPRoutes = []gatewayv1.TCPRoute{second, first}
	input.Services = []corev1.Service{service("infra", "db", 5432), serviceAtIP("infra", "analytics", "10.96.0.28", 5433)}
	result := Compile(input)
	firstStatus := result.TCPRoutes[objectKey(&first)][0]
	secondStatus := result.TCPRoutes[objectKey(&second)][0]
	if len(result.Rules) != 1 || result.Rules[0].Service != "tcp://10.96.0.27:5432" {
		t.Fatalf("expected the older route to own the shared hostname, got %+v", result.Rules)
	}
	if !meta.IsStatusConditionTrue(firstStatus.Conditions, "Accepted") || !meta.IsStatusConditionFalse(secondStatus.Conditions, "Accepted") {
		t.Errorf("incorrect statuses for shared hostname: %+v", result.TCPRoutes)
	}
	if result.Listeners[0].AttachedRoutes != 1 || result.Listeners[1].AttachedRoutes != 0 {
		t.Errorf("incorrect listener counts: %+v", result.Listeners)
	}
	slices.Reverse(input.TCPRoutes)
	if !reflect.DeepEqual(Compile(input), result) {
		t.Error("reordering the snapshot changed the TCP conflict result")
	}
}
