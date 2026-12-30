package gateway

import (
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestRegularExpressionPathMatching(t *testing.T) {
	const (
		host    = "api.example.com"
		pattern = `(?i)^/files/(draft|release)/café(?:/|$)|\.pdf$`
	)
	input := fixture(httpListener("web", host))
	expression := httpRoute("expression", host, pattern, gatewayv1.PathMatchRegularExpression, "web", "expression")
	longPattern := "^/" + strings.Repeat("é", 1021) + "$"
	expression.Spec.Rules[0].Matches = append(expression.Spec.Rules[0].Matches,
		gatewayv1.HTTPRouteMatch{Path: &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchRegularExpression), Value: &longPattern}})
	prefix := httpRoute("prefix", host, "/files", gatewayv1.PathMatchPathPrefix, "web", "prefix")
	exact := httpRoute("exact", host, "/files/manual.pdf", gatewayv1.PathMatchExact, "web", "exact")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{prefix, exact, expression}
	input.Services = []corev1.Service{
		service("infra", "expression", 8080),
		serviceAtIP("infra", "prefix", "10.96.0.28", 8080),
		serviceAtIP("infra", "exact", "10.96.0.29", 8080),
	}
	result := Compile(input)
	status := result.HTTPRoutes[objectKey(&expression)][0]
	checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", expression.Generation)
	checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", expression.Generation)
	if got := matchRule(t, result.Rules, host, "/"+strings.Repeat("é", 1021)); got.Service != "http://10.96.0.27:8080" || got.Path != longPattern {
		t.Error("1024-character Unicode regexp did not select the regexp backend")
	}
	for _, tc := range []struct {
		path, service string
	}{
		{"/FILES/draft/caf%C3%A9", "http://10.96.0.27:8080"},
		{"/files/release/caf%C3%A9/next", "http://10.96.0.27:8080"},
		{"/other/manual.pdf", "http://10.96.0.27:8080"},
		{"/files/release/caf%C3%A9x", "http://10.96.0.28:8080"},
		{"/files/index?download=.pdf", "http://10.96.0.28:8080"},
		{"/files/manual.pdf", "http://10.96.0.29:8080"},
		{"/other/index", notFound},
	} {
		t.Run(tc.path, func(t *testing.T) {
			request, err := url.ParseRequestURI(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			got := matchRule(t, result.Rules, host, request.Path)
			if got.Service != tc.service {
				t.Fatalf("matched %+v, want service %s", got, tc.service)
			}
			if tc.service == "http://10.96.0.27:8080" && (got.Path != pattern || got.DisableDNS) {
				t.Errorf("regexp match = %+v, want unchanged pattern with DNS enabled", got)
			}
		})
	}
}

func TestEmptyRegularExpressionPath(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	route := httpRoute("empty", host, "", gatewayv1.PathMatchRegularExpression, "web", "backend")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
	input.Services = []corev1.Service{service("infra", "backend", 8080)}
	result := Compile(input)
	checkCondition(t, result.HTTPRoutes[objectKey(&route)][0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
	if got := matchRule(t, result.Rules, host, "/any/path"); got.Service != "http://10.96.0.27:8080" || got.Path == "" {
		t.Errorf("empty regexp matched %+v, want explicit match-all regexp for backend", got)
	}
}

func TestRegularExpressionPathPrecedence(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	older := httpRoute("older", host, "^/files/[a-z]", gatewayv1.PathMatchRegularExpression, "web", "older")
	older.Spec.Rules = append(older.Spec.Rules,
		httpRoute("unused", host, "^/files/(m|n)anual$", gatewayv1.PathMatchRegularExpression, "web", "newer").Spec.Rules[0])
	newer := httpRoute("a-newer", host, "^/files/manual$", gatewayv1.PathMatchRegularExpression, "web", "newer")
	older.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	input.Services = []corev1.Service{service("infra", "older", 8080), serviceAtIP("infra", "newer", "10.96.0.28", 8080)}

	for _, tc := range []struct {
		name, service string
		newerTime     int64
	}{
		{"oldest route and first rule", "http://10.96.0.27:8080", 20},
		{"route name with equal timestamps", "http://10.96.0.28:8080", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newer.CreationTimestamp = metav1.NewTime(time.Unix(tc.newerTime, 0))
			input.HTTPRoutes = []gatewayv1.HTTPRoute{newer, older}
			for range 2 {
				if got := matchRule(t, Compile(input).Rules, host, "/files/manual"); got.Service != tc.service {
					t.Errorf("matched %+v, want service %s", got, tc.service)
				}
				slices.Reverse(input.HTTPRoutes)
			}
		})
	}
}

func TestRegularExpressionWithUnsupportedMatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*gatewayv1.HTTPRouteMatch)
	}{
		{"method", func(m *gatewayv1.HTTPRouteMatch) { m.Method = new(gatewayv1.HTTPMethodGet) }},
		{"header", func(m *gatewayv1.HTTPRouteMatch) {
			m.Headers = []gatewayv1.HTTPHeaderMatch{{Name: "X-Preview", Value: "true"}}
		}},
		{"query", func(m *gatewayv1.HTTPRouteMatch) {
			m.QueryParams = []gatewayv1.HTTPQueryParamMatch{{Name: "preview", Value: "true"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const host = "api.example.com"
			input := fixture(httpListener("web", host))
			route := httpRoute("preview", host, "^/preview/(draft|private)$", gatewayv1.PathMatchRegularExpression, "web", "preview")
			tc.mutate(&route.Spec.Rules[0].Matches[0])
			input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
			result := Compile(input)
			status := result.HTTPRoutes[objectKey(&route)][0]
			checkCondition(t, status.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", route.Generation)
			checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendNotFound", route.Generation)
			if result.Listeners[0].AttachedRoutes != 0 || len(result.Rules) != 1 || result.Rules[0].Service != notFound || !result.Rules[0].DisableDNS {
				t.Errorf("expected only the listener 404, got %d attached and %+v", result.Listeners[0].AttachedRoutes, result.Rules)
			}

			live := httpRoute("unused", host, "^/preview/live$", gatewayv1.PathMatchRegularExpression, "web", "preview")
			rule := &input.HTTPRoutes[0].Spec.Rules[0]
			rule.Matches = append(rule.Matches, live.Spec.Rules[0].Matches[0])
			result = Compile(input)
			if got := matchRule(t, result.Rules, host, "/preview/live"); got.Service != badUpstream {
				t.Errorf("missing backend lost its guard: %+v", got)
			}
			if got := matchRule(t, result.Rules, host, "/preview/draft"); got.Service != notFound {
				t.Errorf("missing backend reserved the excluded path: %+v", got)
			}

			input.Services = []corev1.Service{service("infra", "preview", 8080)}
			result = Compile(input)
			status = result.HTTPRoutes[objectKey(&route)][0]
			checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
			checkCondition(t, status.Conditions, "PartiallyInvalid", metav1.ConditionTrue, "UnsupportedValue", route.Generation)
			if partial := meta.FindStatusCondition(status.Conditions, "PartiallyInvalid"); !strings.HasPrefix(partial.Message, "Dropped Rule 1 matches [1]") || !strings.Contains(partial.Message, tc.name) {
				t.Errorf("missing match diagnostic: %s", partial.Message)
			}
			if got := matchRule(t, result.Rules, host, "/preview/draft"); got.Service != notFound {
				t.Errorf("rejected regexp matched %+v", got)
			}
			if got := matchRule(t, result.Rules, host, "/preview/live"); got.Service != "http://10.96.0.27:8080" || got.DisableDNS || result.Listeners[0].AttachedRoutes != 1 {
				t.Errorf("valid sibling match failed: %+v", result)
			}

			rule.Matches[0] = gatewayv1.HTTPRouteMatch{Path: rule.Matches[0].Path}
			result = Compile(input)
			if meta.FindStatusCondition(result.HTTPRoutes[objectKey(&route)][0].Conditions, "PartiallyInvalid") != nil {
				t.Errorf("stale partial rejection: %+v", result.HTTPRoutes)
			}
			if got := matchRule(t, result.Rules, host, "/preview/draft"); got.Service != "http://10.96.0.27:8080" {
				t.Errorf("restored regexp matched %+v", got)
			}
		})
	}
}

func TestRegexOptionsPropagateAcrossBranches(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	primary := httpRoute("primary", host, "^/foo(?i)(?=x)x$|^/bar$", gatewayv1.PathMatchRegularExpression, "web", "preview")
	fallback := httpRoute("fallback", host, "/", gatewayv1.PathMatchPathPrefix, "web", "fallback")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{primary, fallback}
	input.Services = []corev1.Service{service("infra", "preview", 8080), serviceAtIP("infra", "fallback", "10.96.0.28", 8080)}
	result := Compile(input)
	if got := matchRule(t, result.Rules, host, "/BAR"); got.Service != badUpstream {
		t.Errorf("matching rejected path reached %s, rules: %+v", got.Service, result.Rules)
	}
	if got := matchRule(t, result.Rules, host, "/public"); got.Service != "http://10.96.0.28:8080" {
		t.Errorf("unrelated path reached %s", got.Service)
	}
}

func TestInvalidOctetCollidesWithValidReplacementRune(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	invalid := httpRoute("invalid", host, "/preview%FF", gatewayv1.PathMatchExact, "web", "preview")
	invalid.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
	valid := httpRoute("valid", host, "/preview%EF%BF%BD", gatewayv1.PathMatchExact, "web", "fallback")
	valid.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	input.HTTPRoutes = []gatewayv1.HTTPRoute{invalid, valid}
	input.Services = []corev1.Service{service("infra", "preview", 8080), serviceAtIP("infra", "fallback", "10.96.0.28", 8080)}
	request, err := url.ParseRequestURI("/preview%FF")
	if err != nil {
		t.Fatal(err)
	}
	result := Compile(input)
	if got := matchRule(t, result.Rules, host, request.Path); got.Service != badUpstream {
		t.Errorf("matching rejected path reached %s, rules: %+v", got.Service, result.Rules)
	}
	input.HTTPRoutes[0].Spec.Rules[0].Matches[0].Path.Type = new(gatewayv1.PathMatchPathPrefix)
	if got := matchRule(t, Compile(input).Rules, host, request.Path); got.Service != badUpstream {
		t.Errorf("matching rejected prefix reached %s", got.Service)
	}
}

func TestTCPHostnameConflictWithExistingListenerWinner(t *testing.T) {
	input := fixture(
		gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType},
		gatewayv1.Listener{Name: "tcp2", Port: 5433, Protocol: gatewayv1.TCPProtocolType},
	)
	oldest := tcpRoute("oldest", "db.example.com")
	oldest.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	first := tcpRoute("first", "shared.example.com")
	first.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
	second := tcpRoute("second", "shared.example.com")
	second.CreationTimestamp = metav1.NewTime(time.Unix(30, 0))
	second.Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("tcp2"))
	second.Spec.Rules[0].BackendRefs[0].Name = "analytics"
	second.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(5433))
	input.TCPRoutes = []gatewayv1.TCPRoute{oldest, first, second}
	input.Services = []corev1.Service{service("infra", "db", 5432), serviceAtIP("infra", "analytics", "10.96.0.28", 5433)}
	result := Compile(input)
	firstStatus := result.TCPRoutes[objectKey(&first)][0]
	secondStatus := result.TCPRoutes[objectKey(&second)][0]
	if !meta.IsStatusConditionFalse(firstStatus.Conditions, "Accepted") || !meta.IsStatusConditionTrue(secondStatus.Conditions, "Accepted") {
		t.Errorf("incorrect status for occupied and free listeners: %+v", result.TCPRoutes)
	}
	if got := matchRule(t, result.Rules, "shared.example.com", "/"); got.Service != "tcp://10.96.0.28:5433" {
		t.Errorf("shared hostname reached %s", got.Service)
	}
	if result.Listeners[0].AttachedRoutes != 1 || result.Listeners[1].AttachedRoutes != 1 {
		t.Errorf("incorrect listener counts: %+v", result.Listeners)
	}

	input.TCPRoutes[2].Spec.ParentRefs[0].SectionName = nil
	result = Compile(input)
	if !meta.IsStatusConditionTrue(result.TCPRoutes[objectKey(&second)][0].Conditions, "Accepted") ||
		result.Listeners[0].AttachedRoutes != 1 || result.Listeners[1].AttachedRoutes != 1 {
		t.Errorf("Gateway-wide parent should attach only to the free listener: %+v", result.Listeners)
	}
}

func TestMalformedRegexPrecedence(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	primary := httpRoute("preview", host, "^/preview/(?=draft)draft$", gatewayv1.PathMatchRegularExpression, "web", "preview")
	sibling := httpRoute("sibling", host, "/preview/live", gatewayv1.PathMatchPathPrefix, "web", "live")
	overlap := httpRoute("overlap", host, "^/preview/(draft|open)$", gatewayv1.PathMatchRegularExpression, "web", "live")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{primary, sibling, overlap}
	input.Services = []corev1.Service{service("infra", "preview", 8080), serviceAtIP("infra", "live", "10.96.0.28", 8080)}
	result := Compile(input)
	for _, path := range []string{"/preview/draft", "/preview/open"} {
		if got := matchRule(t, result.Rules, host, path); got.Service != "http://10.96.0.28:8080" || got.DisableDNS {
			t.Errorf("valid regexp matched %+v on %s", got, path)
		}
	}
	if got := matchRule(t, result.Rules, host, "/preview/live/page"); got.Service != "http://10.96.0.28:8080" {
		t.Errorf("disjoint valid prefix matched %+v", got)
	}

	for _, tc := range []struct{ name, pattern string }{
		{"literal lookahead", "^/preview/(?=draft)draft$"},
		{"complex lookahead", "^/preview/(?=d.*t)draft$"},
		{"widened lookahead", "^/preview/(?=draft).*"},
		{"unclosed group", "^/preview/("},
		{"overlong pattern", strings.Repeat("a", 1025)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := httpRoute("preview", host, tc.pattern, gatewayv1.PathMatchRegularExpression, "web", "preview")
			route.Spec.Rules = append(route.Spec.Rules,
				httpRoute("unused", host, "^/preview/live$", gatewayv1.PathMatchRegularExpression, "web", "live").Spec.Rules[0])
			prefix := httpRoute("fallback", host, "/preview", gatewayv1.PathMatchPathPrefix, "web", "preview")
			input.HTTPRoutes = []gatewayv1.HTTPRoute{route, prefix}
			result := Compile(input)
			checkCondition(t, result.HTTPRoutes[objectKey(&route)][0].Conditions, "PartiallyInvalid", metav1.ConditionTrue, "UnsupportedValue", route.Generation)
			if got := matchRule(t, result.Rules, host, "/preview/live"); got.Service != "http://10.96.0.28:8080" {
				t.Errorf("disjoint valid regexp sibling matched %+v", got)
			}
			if got := matchRule(t, result.Rules, host, "/preview/draft"); got.Service != badUpstream || !got.DisableDNS {
				t.Errorf("rejected path matched %+v", got)
			}
		})
	}
}

func TestOverlongClusterDNSLabel(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	input.ClusterDomain = strings.Repeat("a", 64) + ".example.com"
	input.HTTPRoutes = []gatewayv1.HTTPRoute{httpRoute("api", host, "/", gatewayv1.PathMatchPathPrefix, "web", "api")}
	input.Services = []corev1.Service{service("infra", "api", 8080)}
	result := Compile(input)
	if !meta.IsStatusConditionFalse(result.GatewayConditions, "Accepted") {
		t.Errorf("invalid cluster DNS was accepted: %+v", result.Rules)
	}
}

func TestServiceDNSLabelLimit(t *testing.T) {
	const host = "api.example.com"
	input := fixture(httpListener("web", host))
	for _, length := range []int{63, 64} {
		name := strings.Repeat("a", length)
		route := httpRoute("api", host, "/", gatewayv1.PathMatchPathPrefix, "web", name)
		input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
		input.Services = []corev1.Service{service("infra", name, 8080)}
		result := Compile(input)
		want := "http://10.96.0.27:8080"
		if length == 64 {
			want = badUpstream
			checkCondition(t, result.HTTPRoutes[objectKey(&route)][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendNotFound", route.Generation)
		}
		if got := matchRule(t, result.Rules, host, "/"); got.Service != want {
			t.Errorf("label length %d matched %s, want %s", length, got.Service, want)
		}
	}
}
