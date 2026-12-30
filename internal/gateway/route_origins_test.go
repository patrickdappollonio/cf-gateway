package gateway

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestSharedBackendRouteOrigins(t *testing.T) {
	t.Parallel()
	const host = "app.example.org"
	s := fixture(httpListener("web", host))
	s.Services = []corev1.Service{serviceAtIP("infra", "shared", "10.1.2.3", 65535)}
	root := httpRoute("root", host, "/", v1.PathMatchPathPrefix, "web", "shared")
	detail := httpRoute("detail", host, "/detail", v1.PathMatchPathPrefix, "web", "shared")
	root.Annotations = map[string]string{AnnotationPrefix + "http-host-header": "root.internal"}
	detail.Annotations = map[string]string{
		AnnotationPrefix + "http-host-header":      "detail.internal",
		AnnotationPrefix + "keepalive-timeout":     "5s",
		AnnotationPrefix + "keepalive-connections": "9",
	}
	s.HTTPRoutes = []v1.HTTPRoute{root, detail}
	for i := range s.HTTPRoutes {
		s.HTTPRoutes[i].Spec.Rules[0].BackendRefs[0].Port = new(v1.PortNumber(65535))
	}
	rules := Compile(s).Rules
	a, b := matchRule(t, rules, host, "/"), matchRule(t, rules, host, "/detail/x")
	if a.Service != "http://10.1.2.3:65535" || b.Service != a.Service ||
		a.Origin["httpHostHeader"] != "root.internal" || b.Origin["httpHostHeader"] != "detail.internal" ||
		a.Origin["keepAliveConnections"] != nil || a.Origin["keepAliveTimeout"] != nil ||
		b.Origin["keepAliveConnections"] != 9 || b.Origin["keepAliveTimeout"] != "5s" {
		t.Fatalf("shared backend rules = %+v", rules)
	}
}

func TestHTTPParentGroupAndNamespace(t *testing.T) {
	t.Parallel()
	const host = "app.example.org"
	for _, tc := range []struct {
		name, namespace string
		group           *v1.Group
		want            bool
	}{
		{"local", "infra", nil, true},
		{"other namespace", "other", nil, false},
		{"explicit", "infra", new(v1.Group(v1.GroupName)), true},
		{"core", "infra", new(v1.Group("")), false},
		{"unrelated", "infra", new(v1.Group("other.example.org")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(httpListener("web", host))
			s.Gateway.Namespace = tc.namespace
			s.Gateway.Spec.Listeners[0].AllowedRoutes = &v1.AllowedRoutes{Namespaces: &v1.RouteNamespaces{From: new(v1.NamespacesFromAll)}}
			s.Services = []corev1.Service{serviceAtIP("infra", "web", "10.1.2.3", 8080)}
			r := httpRoute("root", host, "/", v1.PathMatchPathPrefix, "web", "web")
			r.Spec.ParentRefs[0].Group = tc.group
			s.HTTPRoutes = []v1.HTTPRoute{r}
			out := Compile(s)
			if (len(out.HTTPRoutes[objectKey(&r)]) > 0) != tc.want || len(out.Rules) != 1 {
				t.Fatalf("parents = %+v, rules = %+v", out.HTTPRoutes, out.Rules)
			}
			wantService := "http_status:404"
			if tc.want {
				wantService = "http://10.1.2.3:8080"
			}
			if rule := out.Rules[0]; rule.Hostname != host || rule.Service != wantService || rule.DisableDNS == tc.want {
				t.Errorf("unexpected publication for %s: %+v", host, out.Rules)
			}
		})
	}
}
