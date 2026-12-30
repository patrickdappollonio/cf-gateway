//go:build integration

package controller

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func (s *attachmentSuite) https(t *testing.T) {
	route := notesRoute()
	s.publish(t, route)
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes))
	secure := notesIngress(notesPrefix, strings.Replace(s.notes, "http:", "https:", 1))
	secure.Origin = map[string]any{"originServerName": notesDNS}
	annotate := func(annotations map[string]string) {
		t.Helper()
		generation := route.Generation
		route.Annotations = annotations
		checkManagerError(t, s.client.Update(s.ctx, route))
		if route.Generation != generation {
			t.Fatal("annotation change modified spec generation")
		}
	}

	annotate(map[string]string{"cf-gateway.dev/origin-server-name": "cert.example.net"})
	s.expect(t, route, "UnsupportedValue", "ResolvedRefs", rejectedNotes(notesPrefix))
	annotate(map[string]string{"cf-gateway.dev/backend-protocol": "https"})
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	route.Spec.Rules[0].BackendRefs[0].Port = new(v1.PortNumber(8443))
	checkManagerError(t, s.client.Update(s.ctx, route))
	secure.Service = s.secure
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	annotate(map[string]string{"cf-gateway.dev/backend-protocol": "http"})
	s.expect(t, route, "Accepted", "UnsupportedProtocol", notesIngress(notesPrefix, "http_status:500"))
	annotate(nil)
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	annotate(map[string]string{"cf-gateway.dev/origin-server-name": "cert.example.net"})
	secure.Origin = map[string]any{"originServerName": "cert.example.net"}
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	annotate(map[string]string{"cf-gateway.dev/origin-server-name": "*.example.net"})
	s.expect(t, route, "UnsupportedValue", "ResolvedRefs", rejectedNotes(notesPrefix))
	annotate(map[string]string{"cf-gateway.dev/match-sni-to-host": "true"})
	secure.Origin = map[string]any{"matchSNItoHost": true}
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	annotate(map[string]string{"cf-gateway.dev/match-sni-to-host": "true", "cf-gateway.dev/http-host-header": "origin.example.net"})
	secure.Origin["httpHostHeader"] = "origin.example.net"
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
	annotate(map[string]string{"cf-gateway.dev/match-sni-to-host": "true", "cf-gateway.dev/origin-server-name": "cert.example.net"})
	s.expect(t, route, "UnsupportedValue", "ResolvedRefs", rejectedNotes(notesPrefix))
	annotate(nil)
	secure.Origin = map[string]any{"originServerName": notesDNS}
	s.expect(t, route, "Accepted", "ResolvedRefs", secure)
}

func rewriteHost(host v1.PreciseHostname) v1.HTTPRouteFilter {
	return v1.HTTPRouteFilter{Type: "URLRewrite", URLRewrite: &v1.HTTPURLRewriteFilter{Hostname: &host}}
}

func (s *attachmentSuite) rewrite(t *testing.T) {
	const host = "origin.example.net"
	rewrite := rewriteHost(host)
	path := v1.HTTPRouteFilter{Type: "URLRewrite", URLRewrite: &v1.HTTPURLRewriteFilter{Path: &v1.HTTPPathModifier{
		Type: "ReplaceFullPath", ReplaceFullPath: new("/other"),
	}}}
	modify := v1.HTTPRouteFilter{Type: "RequestHeaderModifier", RequestHeaderModifier: &v1.HTTPHeaderFilter{Remove: []string{"X-Internal"}}}
	for _, tc := range []struct {
		name                    string
		rule, backend, inactive []v1.HTTPRouteFilter
		annotations             map[string]string
		reject                  bool
	}{
		{name: "rule", rule: []v1.HTTPRouteFilter{rewrite}},
		{name: "active backend", backend: []v1.HTTPRouteFilter{rewrite}},
		{name: "matching rule backend and annotation", rule: []v1.HTTPRouteFilter{rewrite}, backend: []v1.HTTPRouteFilter{rewrite}, annotations: map[string]string{"cf-gateway.dev/http-host-header": host}},
		{name: "zero weight rewrite ignored", rule: []v1.HTTPRouteFilter{rewrite}, inactive: []v1.HTTPRouteFilter{rewriteHost("inactive.example.com")}},
		{name: "zero weight path ignored", backend: []v1.HTTPRouteFilter{rewrite}, inactive: []v1.HTTPRouteFilter{path}},
		{name: "different backend rewrite", rule: []v1.HTTPRouteFilter{rewrite}, backend: []v1.HTTPRouteFilter{rewriteHost("other.example.net")}, reject: true},
		{name: "different Host annotation", rule: []v1.HTTPRouteFilter{rewrite}, annotations: map[string]string{"cf-gateway.dev/http-host-header": "other.example.net"}, reject: true},
		{name: "SNI conflict", backend: []v1.HTTPRouteFilter{rewrite}, annotations: map[string]string{"cf-gateway.dev/match-sni-to-host": "true"}, reject: true},
		{name: "IP literal", rule: []v1.HTTPRouteFilter{rewriteHost("192.0.2.1")}, reject: true},
		{name: "path rewrite", rule: []v1.HTTPRouteFilter{path}, reject: true},
		{name: "active backend path rewrite", backend: []v1.HTTPRouteFilter{path}, reject: true},
		{name: "other filter", rule: []v1.HTTPRouteFilter{modify}, reject: true},
		{name: "combined filters", backend: []v1.HTTPRouteFilter{rewrite, modify}, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := notesRoute()
			route.Annotations = tc.annotations
			rule := &route.Spec.Rules[0]
			rule.BackendRefs[0].Port = new(v1.PortNumber(8443))
			rule.Filters, rule.BackendRefs[0].Filters = tc.rule, tc.backend
			if tc.inactive != nil {
				inactive := notesRule("PathPrefix", "/", "archive").BackendRefs[0]
				inactive.Weight, inactive.Filters = new(int32(0)), tc.inactive
				rule.BackendRefs = append(rule.BackendRefs, inactive)
			}
			s.publish(t, route)
			want := notesIngress(notesPrefix, s.secure)
			want.Origin = map[string]any{"httpHostHeader": host, "originServerName": notesDNS}
			reason := "Accepted"
			if tc.reject {
				reason, want = "UnsupportedValue", rejectedNotes(notesPrefix)
			}
			got := s.expect(t, route, reason, "ResolvedRefs", want)
			got.request(t, notesHost, "/notes/today", want.Service)
			got.request(t, host, "/notes/today", "http_status:404")
			got.request(t, notesHost, "/other", "http_status:404")
		})
	}
}

func (s *attachmentSuite) rewriteScope(t *testing.T) {
	route := notesRoute(
		notesRule("Exact", "/notes", "notes"),
		notesRule("PathPrefix", "/notes", "archive"),
	)
	route.Annotations = map[string]string{
		"cf-gateway.dev/backend-protocol":   "https",
		"cf-gateway.dev/origin-server-name": "certificate.example.net",
	}
	route.Spec.Rules[0].Filters = []v1.HTTPRouteFilter{rewriteHost("origin.example.net")}
	s.publish(t, route)
	rewritten := notesIngress("^/notes$", strings.Replace(s.notes, "http:", "https:", 1))
	rewritten.Origin = map[string]any{"httpHostHeader": "origin.example.net", "originServerName": "certificate.example.net"}
	plain := notesIngress(notesPrefix, strings.Replace(s.archive, "http:", "https:", 1))
	plain.Origin = map[string]any{"originServerName": "certificate.example.net"}
	got := s.expect(t, route, "Accepted", "ResolvedRefs", rewritten, plain)
	got.request(t, notesHost, "/notes", rewritten.Service)
	got.request(t, notesHost, "/notes/today", plain.Service)

	route.Annotations = nil
	checkManagerError(t, s.client.Update(s.ctx, route))
	rewritten = notesIngress("^/notes$", s.notes)
	rewritten.Origin = map[string]any{"httpHostHeader": "origin.example.net"}
	plain = notesIngress(notesPrefix, s.archive)
	s.expect(t, route, "Accepted", "ResolvedRefs", rewritten, plain)

	route.Spec.Rules[0].Filters = []v1.HTTPRouteFilter{rewriteHost("updated.example.org")}
	checkManagerError(t, s.client.Update(s.ctx, route))
	rewritten.Origin["httpHostHeader"] = "updated.example.org"
	got = s.expect(t, route, "Accepted", "ResolvedRefs", rewritten, plain)
	got.request(t, notesHost, "/notes", s.notes)
	got.request(t, "updated.example.org", "/notes", "http_status:404")
	got.request(t, notesHost, "/notes/today", s.archive)

	route.Spec.Rules[0].Filters = nil
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress("^/notes$", s.notes), plain)
}

func (s *attachmentSuite) admission(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		change       func(*v1.HTTPRouteRule)
	}{
		{"missing Service port", "Must have port for Service reference", func(r *v1.HTTPRouteRule) { r.BackendRefs[0].Port = nil }},
		{"duplicate rewrite", "URLRewrite filter cannot be repeated", func(r *v1.HTTPRouteRule) {
			r.Filters = []v1.HTTPRouteFilter{rewriteHost("a.example.net"), rewriteHost("b.example.net")}
		}},
		{"1025 characters", "matches[0].path.value", func(r *v1.HTTPRouteRule) { *r = notesRule("RegularExpression", strings.Repeat("é", 1025), "notes") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := notesRoute()
			tc.change(&route.Spec.Rules[0])
			s.invalidRoute(t, route, tc.detail)
		})
	}
	for _, host := range []v1.PreciseHostname{"Origin.example.net", "origin.example.net:443", "*.example.net"} {
		t.Run(string(host), func(t *testing.T) {
			route := notesRoute()
			route.Spec.Rules[0].Filters = []v1.HTTPRouteFilter{rewriteHost(host)}
			s.invalidRoute(t, route, "filters[0].urlRewrite.hostname")
		})
	}
}

func (s *attachmentSuite) invalidRoute(t *testing.T, route *v1.HTTPRoute, detail string) {
	t.Helper()
	err := s.client.Create(s.ctx, route)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("want admission rejection containing %q, got %v", detail, err)
	}
}
