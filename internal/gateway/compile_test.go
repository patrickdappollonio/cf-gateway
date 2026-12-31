package gateway

import (
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestCompileHTTPPrecedence(t *testing.T) {
	wildcard := httpListener("wildcard", "*.example.com")
	specific := httpListener("specific", "shop.example.com")
	other := httpListener("other", "")
	snapshot := fixture(other, wildcard, specific)
	root := httpRoute("root", "*.example.com", "/", gatewayv1.PathMatchPathPrefix, "wildcard", "root")
	path := httpRoute("path", "shop.example.com", "/team.v1/", gatewayv1.PathMatchPathPrefix, "specific", "path")
	exact := httpRoute("exact", "shop.example.com", "/team.v1", gatewayv1.PathMatchExact, "specific", "exact")
	wildcardOther := httpRoute("wildcard-other", "*.example.com", "/", gatewayv1.PathMatchPathPrefix, "other", "other")
	older := httpRoute("older", "tie.example.net", "/", gatewayv1.PathMatchPathPrefix, "other", "older")
	older.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	newer := httpRoute("newer", "tie.example.net", "/", gatewayv1.PathMatchPathPrefix, "other", "newer")
	newer.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
	snapshot.HTTPRoutes = []gatewayv1.HTTPRoute{root, path, exact, wildcardOther, newer, older}
	snapshot.Services = []corev1.Service{
		serviceAtIP("infra", "root", "10.96.0.1", 8080),
		serviceAtIP("infra", "path", "10.96.0.2", 8080),
		serviceAtIP("infra", "exact", "10.96.0.3", 8080),
		serviceAtIP("infra", "other", "10.96.0.4", 8080),
		serviceAtIP("infra", "older", "10.96.0.5", 8080),
		serviceAtIP("infra", "newer", "10.96.0.6", 8080),
	}

	result := Compile(snapshot)
	for _, tc := range []struct{ host, path, want string }{
		{"shop.example.com", "/team.v1", "http://10.96.0.3:8080"},
		{"shop.example.com", "/team.v1/", "http://10.96.0.2:8080"},
		{"shop.example.com", "/team.v1/people", "http://10.96.0.2:8080"},
		{"shop.example.com", "/team.v1x/people", "http_status:404"},
		{"shop.example.com", "/teamXv1/people", "http_status:404"},
		{"deep.test.example.com", "/other", "http://10.96.0.1:8080"},
		{"example.com", "/other", "http_status:404"},
		{"tie.example.net", "/", "http://10.96.0.5:8080"},
	} {
		if got := matchRule(t, result.Rules, tc.host, tc.path).Service; got != tc.want {
			t.Errorf("%s%s matched %q, want %q", tc.host, tc.path, got, tc.want)
		}
	}
	for i, want := range []int32{3, 1, 2} {
		if got := result.Listeners[i].AttachedRoutes; got != want {
			t.Errorf("listener %s attached %d routes, want %d", result.Listeners[i].Name, got, want)
		}
	}
	slices.Reverse(snapshot.HTTPRoutes)
	slices.Reverse(snapshot.Services)
	if reordered := Compile(snapshot); !reflect.DeepEqual(reordered, result) {
		t.Errorf("reordering the snapshot changed output\noriginal: %#v\nreordered: %#v", result, reordered)
	}
}

func TestCompileHTTPDNSHandover(t *testing.T) {
	const host = "api.example.com"
	disabled := map[string]string{"cf-gateway.dev/disable-dns-management": "true"}
	for _, tc := range []struct {
		name, path string
		rules      int
	}{
		{"same path", "/", 1},
		{"distinct paths", "/other", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fixture(httpListener("web", host))
			input.Services = []corev1.Service{serviceAtIP("infra", "a", "10.96.0.1", 8080), serviceAtIP("infra", "b", "10.96.0.2", 8080)}
			input.HTTPRoutes = []gatewayv1.HTTPRoute{
				httpRoute("a", host, "/", gatewayv1.PathMatchPathPrefix, "web", "a"),
				httpRoute("b", host, tc.path, gatewayv1.PathMatchPathPrefix, "web", "b"),
			}
			check := func(wantDNS bool) {
				t.Helper()
				rules := Compile(input).Rules
				if len(rules) != tc.rules {
					t.Errorf("want %d rules, got %+v", tc.rules, rules)
				}
				if got := matchRule(t, rules, host, "/"); got.Service != "http://10.96.0.1:8080" {
					t.Errorf("winner = %+v", got)
				}
				if got := slices.ContainsFunc(rules, func(r Rule) bool { return r.Hostname == host && !r.DisableDNS }); got != wantDNS {
					t.Errorf("want DNS %t, rules = %+v", wantDNS, rules)
				}
			}
			check(true)
			input.HTTPRoutes[0].Annotations = disabled
			check(true)
			input.HTTPRoutes[1].Annotations = disabled
			check(false)
			input.HTTPRoutes[1].Annotations = map[string]string{"cf-gateway.dev/access": "invalid"}
			check(false)
		})
	}
}

func TestCompileHostlessHTTP(t *testing.T) {
	const (
		namedHost     = "shop.example.com"
		wildcardHost  = "api.example.net"
		routeHost     = "route.example.org"
		tcpHost       = "db.example.org"
		unclaimedHost = "manual.example.org"
	)
	snapshot := fixture(
		httpListener("fallback", ""),
		httpListener("named", namedHost),
		httpListener("wildcard", "*.example.net"),
		gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType},
	)
	named := httpRoute("named", namedHost, "/named", gatewayv1.PathMatchExact, "named", "named")
	wildcard := httpRoute("wildcard", "*.example.net", "/named", gatewayv1.PathMatchExact, "wildcard", "named")
	specific := httpRoute("specific", routeHost, "/", gatewayv1.PathMatchPathPrefix, "fallback", "named")
	root := httpRoute("root", "", "/", gatewayv1.PathMatchPathPrefix, "fallback", "root")
	root.Spec.Hostnames = nil
	root.Spec.Rules[0].Matches = nil
	prefix := httpRoute("prefix", "", "/app", gatewayv1.PathMatchPathPrefix, "fallback", "prefix")
	prefix.Spec.Hostnames = nil
	exact := httpRoute("exact", "", "/app", gatewayv1.PathMatchExact, "fallback", "exact")
	exact.Spec.Hostnames = nil
	tcp := tcpRoute("db", tcpHost)
	conflictingTCP := tcpRoute("conflict", routeHost)
	snapshot.HTTPRoutes = []gatewayv1.HTTPRoute{root, exact, specific, wildcard, prefix, named}
	snapshot.TCPRoutes = []gatewayv1.TCPRoute{tcp, conflictingTCP}
	snapshot.Services = []corev1.Service{
		serviceAtIP("infra", "named", "10.96.0.1", 8080),
		serviceAtIP("infra", "root", "10.96.0.2", 8080),
		serviceAtIP("infra", "prefix", "10.96.0.3", 8080),
		serviceAtIP("infra", "exact", "10.96.0.4", 8080),
		serviceAtIP("infra", "db", "10.96.0.5", 5432),
	}

	result := Compile(snapshot)
	for _, route := range []*gatewayv1.HTTPRoute{&root, &prefix, &exact} {
		status := result.HTTPRoutes[objectKey(route)][0]
		checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
		checkCondition(t, status.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", route.Generation)
	}
	checkCondition(t, result.TCPRoutes[objectKey(&tcp)][0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", tcp.Generation)
	checkCondition(t, result.TCPRoutes[objectKey(&conflictingTCP)][0].Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", conflictingTCP.Generation)
	if got := result.Listeners[0].AttachedRoutes; got != 4 {
		t.Errorf("hostname-free listener attached %d routes, want 4", got)
	}

	for _, rule := range result.Rules {
		if rule.Hostname == "" && (rule.Path == "" || !rule.DisableDNS) {
			t.Errorf("hostname-free rule needs an explicit path and DNS disabled: %+v", rule)
		}
	}

	for _, tc := range []struct {
		host, path, service string
		disableDNS          bool
	}{
		{unclaimedHost, "/", "http://10.96.0.2:8080", true},
		{unclaimedHost, "/app/page", "http://10.96.0.3:8080", true},
		{unclaimedHost, "/app", "http://10.96.0.4:8080", true},
		{unclaimedHost, "/apple", "http://10.96.0.2:8080", true},
		{namedHost, "/named", "http://10.96.0.1:8080", false},
		{namedHost, "/app", notFound, true},
		{wildcardHost, "/named", "http://10.96.0.1:8080", false},
		{wildcardHost, "/app", notFound, true},
		{routeHost, "/app", "http://10.96.0.1:8080", false},
		{tcpHost, "/app", "tcp://10.96.0.5:5432", false},
	} {
		if rule := matchRule(t, result.Rules, tc.host, tc.path); rule.Service != tc.service || rule.DisableDNS != tc.disableDNS {
			t.Errorf("%s%s matched %+v, want service %q with DNS disabled %t", tc.host, tc.path, rule, tc.service, tc.disableDNS)
		}
	}

	slices.Reverse(snapshot.Gateway.Spec.Listeners)
	slices.Reverse(snapshot.HTTPRoutes)
	slices.Reverse(snapshot.TCPRoutes)
	if reordered := Compile(snapshot); !reflect.DeepEqual(reordered.Rules, result.Rules) {
		t.Errorf("reordering the snapshot changed the rules: %+v", reordered.Rules)
	}
}

func TestCompileAttachmentAndReferenceGrants(t *testing.T) {
	listener := httpListener("web", "*.example.com")
	listener.AllowedRoutes = &gatewayv1.AllowedRoutes{
		Kinds: []gatewayv1.RouteGroupKind{{Kind: "HTTPRoute"}, {Kind: "UnsupportedRoute"}},
		Namespaces: &gatewayv1.RouteNamespaces{From: new(gatewayv1.NamespacesFromSelector), Selector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "public", Operator: metav1.LabelSelectorOpIn, Values: []string{"yes"}}},
		}},
	}
	snapshot := fixture(listener)
	route := httpRoute("test", "api.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "api")
	route.Namespace = "consumer"
	route.Spec.ParentRefs[0].Namespace = new(gatewayv1.Namespace("infra"))
	route.Spec.ParentRefs = append(route.Spec.ParentRefs,
		gatewayv1.ParentReference{Name: "public", Namespace: new(gatewayv1.Namespace("infra")), Port: new(gatewayv1.PortNumber(81))},
		gatewayv1.ParentReference{Name: "public", Namespace: new(gatewayv1.Namespace("infra")), Kind: new(gatewayv1.Kind("Service")), Group: new(gatewayv1.Group(""))},
		gatewayv1.ParentReference{Name: "another-gateway", Namespace: new(gatewayv1.Namespace("infra"))},
	)
	backend := &route.Spec.Rules[0].BackendRefs[0]
	backend.Namespace = new(gatewayv1.Namespace("backend"))
	snapshot.HTTPRoutes = []gatewayv1.HTTPRoute{route}
	snapshot.Services = []corev1.Service{service("backend", "api", 8080)}
	for _, tc := range []struct {
		name                     string
		accepted                 metav1.ConditionStatus
		acceptedReason           string
		resolved                 metav1.ConditionStatus
		resolvedReason, upstream string
		labels                   map[string]string
		grant                    *gatewayv1.ReferenceGrant
	}{
		{"missing namespace", metav1.ConditionFalse, "NotAllowedByListeners", metav1.ConditionFalse, "RefNotPermitted", "http_status:404", nil, nil},
		{"namespace denied", metav1.ConditionFalse, "NotAllowedByListeners", metav1.ConditionFalse, "RefNotPermitted", "http_status:404", map[string]string{"public": "no"}, nil},
		{"backend denied", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "RefNotPermitted", "http_status:500", map[string]string{"public": "yes"}, nil},
		{"wrong backend name", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "RefNotPermitted", "http_status:500", map[string]string{"public": "yes"}, new(grant("backend", "consumer", "HTTPRoute", "other"))},
		{"wrong route kind", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "RefNotPermitted", "http_status:500", map[string]string{"public": "yes"}, new(grant("backend", "consumer", "TCPRoute", "api"))},
		{"wrong grant namespace", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "RefNotPermitted", "http_status:500", map[string]string{"public": "yes"}, new(grant("infra", "consumer", "HTTPRoute", "api"))},
		{"grant permits exact name", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "http://10.96.0.27:8080", map[string]string{"public": "yes"}, new(grant("backend", "consumer", "HTTPRoute", "api"))},
		{"grant permits all names", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "http://10.96.0.27:8080", map[string]string{"public": "yes"}, new(grant("backend", "consumer", "HTTPRoute", ""))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := snapshot
			if tc.labels != nil {
				input.Namespaces = []corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: "consumer", Labels: tc.labels}}}
			}
			if tc.grant != nil {
				input.ReferenceGrants = []gatewayv1.ReferenceGrant{*tc.grant}
			}
			got := Compile(input)
			statuses := got.HTTPRoutes[types.NamespacedName{Namespace: "consumer", Name: "test"}]
			if len(statuses) != 2 {
				t.Fatalf("parent statuses = %#v, want two statuses for this Gateway", statuses)
			}
			checkCondition(t, statuses[0].Conditions, "Accepted", tc.accepted, tc.acceptedReason, route.Generation)
			checkCondition(t, statuses[0].Conditions, "ResolvedRefs", tc.resolved, tc.resolvedReason, route.Generation)
			checkCondition(t, statuses[1].Conditions, "Accepted", metav1.ConditionFalse, "NoMatchingParent", route.Generation)
			checkCondition(t, statuses[1].Conditions, "ResolvedRefs", tc.resolved, tc.resolvedReason, route.Generation)
			checkCondition(t, got.Listeners[0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "InvalidRouteKinds", snapshot.Gateway.Generation)
			if upstream := matchRule(t, got.Rules, "api.example.com", "/").Service; upstream != tc.upstream {
				t.Errorf("upstream = %q, want %q", upstream, tc.upstream)
			}
		})
	}
}

func TestRejectedParentsReportMissingBackend(t *testing.T) {
	input := fixture(httpListener("web", "web.example.com"), gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType})
	http := httpRoute("api", "api.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "missing")
	tcp := tcpRoute("db", "db.example.com")
	tcp.Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("web"))
	invalid := tcpRoute("invalid", "")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{http}
	input.TCPRoutes = []gatewayv1.TCPRoute{tcp, invalid}
	got := Compile(input)
	for _, tc := range []struct {
		status     gatewayv1.RouteParentStatus
		reason     string
		generation int64
	}{
		{got.HTTPRoutes[objectKey(&http)][0], "NoMatchingListenerHostname", http.Generation},
		{got.TCPRoutes[objectKey(&tcp)][0], "NotAllowedByListeners", tcp.Generation},
		{got.TCPRoutes[objectKey(&invalid)][0], "UnsupportedValue", invalid.Generation},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			checkCondition(t, tc.status.Conditions, "Accepted", metav1.ConditionFalse, tc.reason, tc.generation)
			checkCondition(t, tc.status.Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendNotFound", tc.generation)
		})
	}
}

const accessAUD = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestCompileInvalidRulesAndOrigins(t *testing.T) {
	origin := map[string]string{
		"cf-gateway.dev/access":           "team-1/" + accessAUD,
		"cf-gateway.dev/backend-protocol": "https", "cf-gateway.dev/http-host-header": "proxy.example.com:8443",
		"cf-gateway.dev/origin-server-name": "origin.example.com", "cf-gateway.dev/proxy-ssl-verify": "on",
		"cf-gateway.dev/connect-timeout": "5s", "cf-gateway.dev/tls-timeout": "7s",
		"cf-gateway.dev/tcp-keepalive": "10s", "cf-gateway.dev/no-happy-eyeballs": "true",
		"cf-gateway.dev/keepalive-connections": "50", "cf-gateway.dev/keepalive-timeout": "2m",
		"cf-gateway.dev/disable-chunked-encoding": "true", "cf-gateway.dev/http2-origin": "true",
		"cf-gateway.dev/disable-dns-management": "true",
	}
	wantOrigin := map[string]any{
		"access":         map[string]any{"required": true, "teamName": "team-1", "audTag": []string{accessAUD}},
		"httpHostHeader": "proxy.example.com:8443", "originServerName": "origin.example.com", "noTLSVerify": false,
		"connectTimeout": "5s", "tlsTimeout": "7s", "tcpKeepAlive": "10s", "noHappyEyeballs": true,
		"keepAliveConnections": 50, "keepAliveTimeout": "2m0s", "disableChunkedEncoding": true, "http2Origin": true,
	}
	for _, tc := range []struct {
		name                     string
		accepted                 metav1.ConditionStatus
		acceptedReason           string
		resolved                 metav1.ConditionStatus
		resolvedReason, upstream string
		mutate                   func(*gatewayv1.HTTPRoute, *corev1.Service)
		wantOrigin               map[string]any
		disableDNS               bool
	}{
		{"Access on HTTP", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "http://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/access": "team-1/" + accessAUD}
		}, map[string]any{"access": wantOrigin["access"]}, false},
		{"malformed Access", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/access": "team-1/"}
		}, nil, true},
		{"all origin settings", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) { r.Annotations = maps.Clone(origin) }, wantOrigin, true},
		{"HTTPS verification default", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/backend-protocol": "https"}
		}, map[string]any{"originServerName": "api.infra.svc.cluster.test"}, false},
		{"HTTPS matches incoming SNI", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/backend-protocol": "https", "cf-gateway.dev/match-sni-to-host": "true"}
		}, map[string]any{"matchSNItoHost": true}, false},
		{"dynamic SNI rejects port in Host", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
			r.Annotations = map[string]string{AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "http-host-header": "proxy.example.com:443"}
		}, nil, true},
		{"dynamic SNI rejects IPv6 port in Host", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
			r.Annotations = map[string]string{AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "http-host-header": "[2001:db8::1]:443"}
		}, nil, true},
		{"dynamic SNI rejects HTTP2", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
			r.Annotations = map[string]string{AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "http2-origin": "true"}
		}, nil, true},
		{"dynamic SNI rejects TLS timeout", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
			r.Annotations = map[string]string{AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "tls-timeout": "7s"}
		}, nil, true},
		{"dynamic SNI rejects zero TLS timeout", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
			r.Annotations = map[string]string{AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "tls-timeout": "0s"}
		}, nil, true},
		{"dynamic SNI accepts IPv6 without port", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{
				AnnotationPrefix + "backend-protocol": "https", AnnotationPrefix + "http-host-header": "[2001:db8::1]",
				AnnotationPrefix + "match-sni-to-host": "true", AnnotationPrefix + "http2-origin": "false",
			}
		}, map[string]any{"matchSNItoHost": true, "httpHostHeader": "[2001:db8::1]", "http2Origin": false}, false},
		{"HTTPS app protocol", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("https")
		}, map[string]any{"originServerName": "api.infra.svc.cluster.test"}, false},
		{"HTTP2 over inferred HTTPS", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "https://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, s *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/http2-origin": "true"}
			s.Spec.Ports[0].AppProtocol = new("https")
		}, map[string]any{"http2Origin": true, "originServerName": "api.infra.svc.cluster.test"}, false},
		{"cleartext HTTP2 app protocol", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "UnsupportedProtocol", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Ports[0].AppProtocol = new("kubernetes.io/h2c")
		}, nil, false},
		{"SNI requires TLS to the origin", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/origin-server-name": "origin.example.com"}
		}, nil, true},
		{"invalid duration", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/tls-timeout": "1ms"}
		}, nil, true},
		{"incompatible verification keys", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = maps.Clone(origin)
			r.Annotations["cf-gateway.dev/no-tls-verify"] = "true"
		}, nil, true},
		{"HTTP2 needs TLS", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Annotations = map[string]string{"cf-gateway.dev/http2-origin": "true"}
		}, nil, true},
		{"unsupported filter", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{{Type: "ExternalAuth"}}
		}, nil, true},
		{"unsupported narrow match", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http://10.96.0.28:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].Matches[0].Method = new(gatewayv1.HTTPMethodGet)
		}, nil, false},
		{"unsupported retry", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].Retry = &gatewayv1.HTTPRouteRetry{Attempts: new(2)}
		}, nil, true},
		{"unsupported request timeout", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].Timeouts = &gatewayv1.HTTPRouteTimeouts{Request: new(gatewayv1.Duration("5s"))}
		}, nil, true},
		{"unsupported kind", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "InvalidKind", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].BackendRefs[0].Kind = new(gatewayv1.Kind("Secret"))
		}, nil, false},
		{"unknown Service port", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "BackendNotFound", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) { s.Spec.Ports[0].Port = 81 }, nil, false},
		{"ExternalName", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "RefNotPermitted", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeExternalName
			s.Spec.ExternalName = "outside.example.net"
		}, nil, false},
		{"headless", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "InvalidKind", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) { s.Spec.ClusterIP = corev1.ClusterIPNone }, nil, false},
		{"no cluster IP", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "InvalidKind", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) { s.Spec.ClusterIP = "" }, nil, false},
		{"invalid cluster IP", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "InvalidKind", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) { s.Spec.ClusterIP = "outside.example.net" }, nil, false},
		{"UDP Service port", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "UnsupportedProtocol", "http_status:500", func(_ *gatewayv1.HTTPRoute, s *corev1.Service) { s.Spec.Ports[0].Protocol = corev1.ProtocolUDP }, nil, false},
		{"zero weight disables backend", metav1.ConditionTrue, "Accepted", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) { r.Spec.Rules[0].BackendRefs[0].Weight = new(int32(0)) }, nil, false},
		{"missing disabled backend does not prevent one active backend", metav1.ConditionTrue, "Accepted", metav1.ConditionFalse, "BackendNotFound", "http://10.96.0.27:8080", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			disabled := httpBackend("ignored")
			disabled.Weight = new(int32(0))
			r.Spec.Rules[0].BackendRefs = append(r.Spec.Rules[0].BackendRefs, disabled)
		}, nil, false},
		{"weighted split cannot be represented", metav1.ConditionFalse, "UnsupportedValue", metav1.ConditionTrue, "ResolvedRefs", "http_status:500", func(r *gatewayv1.HTTPRoute, _ *corev1.Service) {
			r.Spec.Rules[0].BackendRefs = append(r.Spec.Rules[0].BackendRefs, httpBackend("fallback"))
		}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fixture(httpListener("web", "api.example.com"))
			route := httpRoute("api", "api.example.com", "/restricted", gatewayv1.PathMatchPathPrefix, "web", "api")
			route.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
			backend := service("infra", "api", 8080)
			tc.mutate(&route, &backend)
			fallback := httpRoute("fallback", "api.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "fallback")
			fallback.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
			input.HTTPRoutes = []gatewayv1.HTTPRoute{route, fallback}
			input.Services = []corev1.Service{backend, serviceAtIP("infra", "fallback", "10.96.0.28", 8080)}
			got := Compile(input)
			status := got.HTTPRoutes[types.NamespacedName{Namespace: "infra", Name: "api"}][0]
			checkCondition(t, status.Conditions, "Accepted", tc.accepted, tc.acceptedReason, route.Generation)
			checkCondition(t, status.Conditions, "ResolvedRefs", tc.resolved, tc.resolvedReason, route.Generation)
			if rule := matchRule(t, got.Rules, "api.example.com", "/restricted/tools"); rule.Service != tc.upstream || rule.DisableDNS != tc.disableDNS || !reflect.DeepEqual(rule.Origin, tc.wantOrigin) {
				t.Errorf("rule = %#v, want service %q, disable DNS %t, origin %#v", rule, tc.upstream, tc.disableDNS, tc.wantOrigin)
			}
			if rule := matchRule(t, got.Rules, "api.example.com", "/restricted-other"); rule.Service != "http://10.96.0.28:8080" || rule.Origin != nil {
				t.Errorf("fallback = %#v", rule)
			}
		})
	}

	input := fixture(httpListener("web", "api.example.com"))
	mixed := httpRoute("mixed", "", "/valid", gatewayv1.PathMatchPathPrefix, "web", "api")
	mixed.Spec.Hostnames = nil
	invalid := httpRoute("ignored", "", "/invalid%FF", gatewayv1.PathMatchExact, "web", "api")
	mixed.Spec.Rules = append(mixed.Spec.Rules, invalid.Spec.Rules[0])
	input.HTTPRoutes = []gatewayv1.HTTPRoute{mixed}
	input.Services = []corev1.Service{service("infra", "api", 8080)}
	got := Compile(input)
	for _, rule := range got.Rules {
		if _, err := regexp.Compile(rule.Path); err != nil {
			t.Fatalf("invalid RE2 path %q would prevent the tunnel from applying configuration: %v", rule.Path, err)
		}
	}
	status := got.HTTPRoutes[types.NamespacedName{Namespace: "infra", Name: "mixed"}][0]
	checkCondition(t, status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", mixed.Generation)
	checkCondition(t, status.Conditions, "PartiallyInvalid", metav1.ConditionTrue, "UnsupportedValue", mixed.Generation)
	if got := matchRule(t, got.Rules, "api.example.com", "/valid").Service; got != "http://10.96.0.27:8080" {
		t.Errorf("valid rule in mixed route matched %q", got)
	}
}

func TestInvalidAccessAnnotations(t *testing.T) {
	for _, value := range []string{
		"", "team", "/" + accessAUD, "-team/" + accessAUD, "team-/" + accessAUD,
		"Team/" + accessAUD, "team.example/" + accessAUD, strings.Repeat("t", 64) + "/" + accessAUD,
		"team/" + accessAUD[:63], "team/" + accessAUD + "0", "team/" + strings.ToUpper(accessAUD),
		"team/g" + accessAUD[1:], "team/" + accessAUD + "/extra", "team/" + accessAUD + " ",
	} {
		_, failure := parseOrigin(map[string]string{"cf-gateway.dev/access": value}, false)
		if failure == nil || !strings.Contains(failure.message, "cf-gateway.dev/access") {
			t.Errorf("access %q: want annotation error, got %v", value, failure)
		}
	}
}

func TestCompileTCP(t *testing.T) {
	web := httpListener("web", "web.example.com")
	tcpListener := gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType}
	input := fixture(web, tcpListener)
	for _, tc := range []struct {
		name, host      string
		accepted        metav1.ConditionStatus
		reason, service string
		mutate          func(*gatewayv1.TCPRoute)
	}{
		{"Access requires HTTP", "db.example.com", metav1.ConditionFalse, "UnsupportedValue", "http_status:404", func(r *gatewayv1.TCPRoute) {
			r.Annotations["cf-gateway.dev/access"] = "team-1/" + accessAUD
		}},
		{"TCP origin", "db.example.com", metav1.ConditionTrue, "Accepted", "tcp://10.96.0.27:5432", nil},
		{"missing hostname annotation", "", metav1.ConditionFalse, "UnsupportedValue", "http_status:404", nil},
		{"maximum DNS label", strings.Repeat("a", 63) + ".example.com", metav1.ConditionTrue, "Accepted", "tcp://10.96.0.27:5432", nil},
		{"overlong DNS label", strings.Repeat("a", 64) + ".example.com", metav1.ConditionFalse, "UnsupportedValue", "http_status:404", nil},
		{"wildcard TCP host", "*.example.com", metav1.ConditionFalse, "UnsupportedValue", "http_status:404", nil},
		{"overlapping HTTP listener", "web.example.com", metav1.ConditionFalse, "UnsupportedValue", "http_status:404", nil},
		{"TCP through HTTP listener", "db.example.com", metav1.ConditionFalse, "NotAllowedByListeners", "http_status:404", func(r *gatewayv1.TCPRoute) { r.Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("web")) }},
		{"missing backend", "db.example.com", metav1.ConditionTrue, "Accepted", "http_status:500", func(r *gatewayv1.TCPRoute) { r.Spec.Rules[0].BackendRefs[0].Name = "unknown" }},
		{"SMB origin", "db.example.com", metav1.ConditionTrue, "Accepted", "smb://10.96.0.27:5432", func(r *gatewayv1.TCPRoute) {
			r.Annotations["cf-gateway.dev/backend-protocol"] = "smb"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := input
			route := tcpRoute("database", tc.host)
			if tc.mutate != nil {
				tc.mutate(&route)
			}
			snapshot.TCPRoutes = []gatewayv1.TCPRoute{route}
			snapshot.Services = []corev1.Service{service("infra", "db", 5432)}
			got := Compile(snapshot)
			status := got.TCPRoutes[types.NamespacedName{Namespace: "infra", Name: "database"}][0]
			checkCondition(t, status.Conditions, "Accepted", tc.accepted, tc.reason, route.Generation)
			if rule := matchRule(t, got.Rules, tc.host, "/"); rule.Service != tc.service || rule.Path != "" {
				t.Errorf("rule = %#v, want %q without a path", rule, tc.service)
			}
		})
	}

	older := tcpRoute("older", "old.example.com")
	newer := tcpRoute("newer", "new.example.com")
	older.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	newer.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
	input.TCPRoutes = []gatewayv1.TCPRoute{newer, older}
	input.Services = []corev1.Service{service("infra", "db", 5432)}
	got := Compile(input)
	if rule := matchRule(t, got.Rules, "old.example.com", "/"); rule.Service != "tcp://10.96.0.27:5432" {
		t.Errorf("older TCPRoute rule = %#v", rule)
	}
	if rule := matchRule(t, got.Rules, "new.example.com", "/"); rule.Service != "http_status:404" {
		t.Errorf("newer TCPRoute was configured on the same listener: %#v", rule)
	}
	checkCondition(t, got.TCPRoutes[objectKey(&older)][0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", older.Generation)
	checkCondition(t, got.TCPRoutes[objectKey(&newer)][0].Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", newer.Generation)
	if got.Listeners[1].AttachedRoutes != 1 {
		t.Errorf("TCP listener attached %d routes, want 1", got.Listeners[1].AttachedRoutes)
	}
}

func TestSpecificListenerReservesHostnameOnlyWhenAccepted(t *testing.T) {
	missingSelector := &gatewayv1.AllowedRoutes{
		Namespaces: &gatewayv1.RouteNamespaces{From: new(gatewayv1.NamespacesFromSelector)},
	}
	for _, tc := range []struct {
		name             string
		allowed          *gatewayv1.AllowedRoutes
		accepted         metav1.ConditionStatus
		reason, upstream string
		disableDNS       bool
	}{
		{"missing namespace selector", missingSelector, metav1.ConditionFalse, "UnsupportedValue", "http://10.96.0.27:8080", false},
		{"accepted without routes", nil, metav1.ConditionTrue, "Accepted", notFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			specific := httpListener("specific", "shop.example.com")
			specific.AllowedRoutes = tc.allowed
			input := fixture(specific, httpListener("wildcard", "*.example.com"))
			route := httpRoute("shop", "shop.example.com", "/", gatewayv1.PathMatchPathPrefix, "wildcard", "shop")
			input.HTTPRoutes = []gatewayv1.HTTPRoute{route}
			input.Services = []corev1.Service{service("infra", "shop", 8080)}
			got := Compile(input)
			checkCondition(t, got.Listeners[0].Conditions, "Accepted", tc.accepted, tc.reason, input.Gateway.Generation)
			checkCondition(t, got.Listeners[1].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", input.Gateway.Generation)
			checkCondition(t, got.HTTPRoutes[objectKey(&route)][0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
			if rule := matchRule(t, got.Rules, "shop.example.com", "/"); rule.Service != tc.upstream || rule.DisableDNS != tc.disableDNS {
				t.Errorf("rule = %#v, want service %q, disable DNS %t", rule, tc.upstream, tc.disableDNS)
			}
		})
	}
}

func TestCompileConflictedListeners(t *testing.T) {
	input := fixture(
		httpListener("one", "one.example.com"),
		httpListener("two", "one.example.com"),
		httpListener("fallback", "*.example.com"),
		gatewayv1.Listener{Name: "other", Protocol: gatewayv1.TCPProtocolType, Port: 5432},
	)
	fallback := httpRoute("fallback", "*.example.com", "/", gatewayv1.PathMatchPathPrefix, "fallback", "api")
	input.HTTPRoutes = []gatewayv1.HTTPRoute{fallback}
	input.Services = []corev1.Service{service("infra", "api", 8080)}
	got := Compile(input)
	checkCondition(t, got.GatewayConditions, "Accepted", metav1.ConditionTrue, "ListenersNotValid", input.Gateway.Generation)
	for _, listener := range got.Listeners[:2] {
		checkCondition(t, listener.Conditions, "Accepted", metav1.ConditionFalse, "HostnameConflict", input.Gateway.Generation)
		checkCondition(t, listener.Conditions, "Conflicted", metav1.ConditionTrue, "HostnameConflict", input.Gateway.Generation)
	}
	if rule := matchRule(t, got.Rules, "one.example.com", "/"); rule.Service != "http://10.96.0.27:8080" {
		t.Errorf("conflicted listeners blocked the accepted wildcard: %#v", rule)
	}
	if rule := matchRule(t, got.Rules, "allowed.example.com", "/"); rule.Service != "http://10.96.0.27:8080" {
		t.Errorf("non-conflicted wildcard rule = %#v", rule)
	}

	input.Gateway.Spec.Listeners[3].Port = 80
	got = Compile(input)
	checkCondition(t, got.GatewayConditions, "Accepted", metav1.ConditionFalse, "ListenersNotValid", input.Gateway.Generation)
	for _, listener := range got.Listeners {
		checkCondition(t, listener.Conditions, "Conflicted", metav1.ConditionTrue, "ProtocolConflict", input.Gateway.Generation)
	}
	if rule := matchRule(t, got.Rules, "allowed.example.com", "/"); rule.Service != "http_status:404" {
		t.Errorf("HTTP listener conflicted with TCP but allowed traffic: %#v", rule)
	}
	if c := meta.FindStatusCondition(got.GatewayConditions, "Accepted"); c.Status != metav1.ConditionFalse {
		t.Errorf("Gateway with only conflicted listeners Accepted = %v", c.Status)
	}
}

func fixture(listeners ...gatewayv1.Listener) Snapshot {
	return Snapshot{Gateway: &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "infra", Generation: 5},
		Spec:       gatewayv1.GatewaySpec{Listeners: listeners},
	}, ClusterDomain: "cluster.test"}
}

func httpListener(name, hostname string) gatewayv1.Listener {
	l := gatewayv1.Listener{Name: gatewayv1.SectionName(name), Protocol: gatewayv1.HTTPProtocolType, Port: 80}
	if hostname != "" {
		l.Hostname = new(gatewayv1.Hostname(hostname))
	}
	return l
}

func httpRoute(name, hostname, path string, pathType gatewayv1.PathMatchType, section, backend string) gatewayv1.HTTPRoute {
	return gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "infra", Generation: 3},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "public", SectionName: new(gatewayv1.SectionName(section))}}},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(hostname)},
			Rules: []gatewayv1.HTTPRouteRule{{
				Matches:     []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: &pathType, Value: &path}}},
				BackendRefs: []gatewayv1.HTTPBackendRef{httpBackend(backend)},
			}},
		},
	}
}

func httpBackend(name string) gatewayv1.HTTPBackendRef {
	return gatewayv1.HTTPBackendRef{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
		Name: gatewayv1.ObjectName(name), Port: new(gatewayv1.PortNumber(8080)),
	}}}
}

func tcpRoute(name, hostname string) gatewayv1.TCPRoute {
	return gatewayv1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "infra", Generation: 4, Annotations: map[string]string{"cf-gateway.dev/hostname": hostname}},
		Spec: gatewayv1.TCPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "public", SectionName: new(gatewayv1.SectionName("tcp"))}}},
			Rules: []gatewayv1.TCPRouteRule{{BackendRefs: []gatewayv1.BackendRef{{BackendObjectReference: gatewayv1.BackendObjectReference{
				Name: "db", Port: new(gatewayv1.PortNumber(5432)),
			}}}}},
		},
	}
}

func service(namespace, name string, port int32) corev1.Service {
	return serviceAtIP(namespace, name, "10.96.0.27", port)
}

func serviceAtIP(namespace, name, ip string, port int32) corev1.Service {
	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: ip, Ports: []corev1.ServicePort{{
			Port: port, Protocol: corev1.ProtocolTCP,
		}}},
	}
}

func grant(namespace, from, kind, name string) gatewayv1.ReferenceGrant {
	to := gatewayv1.ReferenceGrantTo{Kind: "Service"}
	if name != "" {
		to.Name = new(gatewayv1.ObjectName(name))
	}
	return gatewayv1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "grant"},
		Spec: gatewayv1.ReferenceGrantSpec{
			From: []gatewayv1.ReferenceGrantFrom{{Group: gatewayv1.GroupName, Kind: gatewayv1.Kind(kind), Namespace: gatewayv1.Namespace(from)}},
			To:   []gatewayv1.ReferenceGrantTo{to},
		},
	}
}

func checkCondition(t *testing.T, conditions []metav1.Condition, typ string, status metav1.ConditionStatus, reason string, generation int64) {
	t.Helper()
	c := meta.FindStatusCondition(conditions, typ)
	if c == nil || c.Status != status || c.Reason != reason || c.ObservedGeneration != generation {
		t.Fatalf("%s = %#v, want status %s, reason %s and generation %d from %#v", typ, c, status, reason, generation, conditions)
	}
}

func matchRule(t *testing.T, rules []Rule, hostname, path string) Rule {
	t.Helper()
	for _, rule := range rules {
		if rule.Hostname != "" && rule.Hostname != hostname && !(strings.HasPrefix(rule.Hostname, "*.") && strings.HasSuffix(hostname, rule.Hostname[1:])) {
			continue
		}
		if rule.Path != "" && !regexp.MustCompile(rule.Path).MatchString(path) {
			continue
		}
		return rule
	}
	return Rule{Service: "http_status:404"}
}

func TestRoutePostQuantum(t *testing.T) {
	t.Parallel()
	const key = "cf-gateway.dev/require-post-quantum"
	s := fixture(httpListener("web", ""), gatewayv1.Listener{Name: "tcp", Port: 5432, Protocol: gatewayv1.TCPProtocolType})
	s.Services = []corev1.Service{service("infra", "web", 8080), service("infra", "db", 5432)}
	web := httpRoute("web", "web.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "web")
	db := tcpRoute("db", "db.example.com")
	sibling := httpRoute("other", "other.example.com", "/", gatewayv1.PathMatchPathPrefix, "web", "web")
	s.HTTPRoutes = []gatewayv1.HTTPRoute{web, sibling}
	s.TCPRoutes = []gatewayv1.TCPRoute{db}
	for _, tc := range []struct {
		value, parent string
		accept        bool
	}{
		{"true", "false", false},
		{"true", "true", true},
		{"false", "false", true},
		{"false", "true", true},
		{"private-value", "true", false},
		{"", "true", false},
	} {
		t.Run(tc.value+"/"+tc.parent, func(t *testing.T) {
			s.HTTPRoutes[0].Annotations = map[string]string{key: tc.value}
			s.TCPRoutes[0].Annotations[key] = tc.value
			s.Gateway.Annotations = map[string]string{key: tc.parent}
			got := Compile(s)
			checkCondition(t, got.HTTPRoutes[objectKey(&sibling)][0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", sibling.Generation)
			for _, r := range []struct {
				status        gatewayv1.RouteParentStatus
				generation    int64
				host, service string
			}{
				{got.HTTPRoutes[objectKey(&web)][0], web.Generation, "web.example.com", "http://10.96.0.27:8080"},
				{got.TCPRoutes[objectKey(&db)][0], db.Generation, "db.example.com", "tcp://10.96.0.27:5432"},
			} {
				if tc.accept {
					checkCondition(t, r.status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", r.generation)
					if rule := matchRule(t, got.Rules, r.host, "/"); rule.Service != r.service || rule.DisableDNS {
						t.Errorf("unexpected ingress for %s: %+v", r.host, rule)
					}
					continue
				}
				checkCondition(t, r.status.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", r.generation)
				msg := meta.FindStatusCondition(r.status.Conditions, "Accepted").Message
				if !strings.Contains(msg, key) || strings.Contains(msg, "private-value") {
					t.Errorf("unexpected rejection: %s", msg)
				}
				for _, rule := range got.Rules {
					if rule.Hostname == r.host {
						t.Errorf("rejected route published %+v", rule)
					}
				}
			}
		})
	}
}
