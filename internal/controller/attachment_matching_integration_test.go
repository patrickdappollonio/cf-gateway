//go:build integration

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/wait"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
)

const noteIDs = "^/notes/[0-9]+$"

func (s *attachmentSuite) regex(t *testing.T) {
	const anywhere = "(?i)café"
	longPath := "/" + strings.Repeat("é", 1021)
	longPattern := "^" + longPath + "$"
	route := notesRoute(
		notesRule("RegularExpression", noteIDs, "notes"),
		notesRule("RegularExpression", anywhere, "archive"),
		notesRule("RegularExpression", longPattern, "notes"),
	)
	s.publish(t, route)
	got := s.expect(t, route, "Accepted", "ResolvedRefs",
		notesIngress(noteIDs, s.notes), notesIngress(anywhere, s.archive), notesIngress(longPattern, s.notes))
	got.request(t, notesHost, "/notes/42", s.notes)
	got.request(t, notesHost, "/notes/%34%32?q=abc", s.notes)
	got.request(t, notesHost, "/notes/42/edit", "http_status:404")
	got.request(t, notesHost, "/draft/notes/42", "http_status:404")
	got.request(t, notesHost, "/draft/CAF%C3%89/edit", s.archive)
	got.request(t, notesHost, "/notes?q=caf%C3%A9", "http_status:404")
	got.request(t, notesHost, longPath, s.notes)

	route.Spec.Rules = []v1.HTTPRouteRule{notesRule("RegularExpression", "", "archive")}
	checkManagerError(t, s.client.Update(s.ctx, route))
	got = s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress("^", s.archive))
	got.request(t, notesHost, "/", s.archive)
	got.request(t, notesHost, "/notes/42", s.archive)
	got.request(t, "other.example.com", "/notes/42", "http_status:404")
}

func (s *attachmentSuite) precedence(t *testing.T) {
	route := notesRoute(
		notesRule("PathPrefix", "/", "notes"),
		notesRule("PathPrefix", "/notes", "archive"),
		notesRule("PathPrefix", "/notes/drafts", "notes"),
		notesRule("RegularExpression", noteIDs, "notes"),
		notesRule("Exact", "/notes/42", "archive"),
	)
	s.publish(t, route)
	got := s.expect(t, route, "Accepted", "ResolvedRefs",
		notesIngress("^/notes/42$", s.archive), notesIngress(noteIDs, s.notes),
		notesIngress("^/notes/drafts(?:/|$)", s.notes), notesIngress(notesPrefix, s.archive), notesIngress("", s.notes))
	got.request(t, notesHost, "/notes/42", s.archive)
	got.request(t, notesHost, "/notes/99", s.notes)
	got.request(t, notesHost, "/notes/42/edit", s.archive)
	got.request(t, notesHost, "/notes/drafts/1", s.notes)
	got.request(t, notesHost, "/notes/draftsmanship", s.archive)
	got.request(t, notesHost, "/notebooks", s.notes)
}

func (s *attachmentSuite) overlap(t *testing.T) {
	s.configure(t, func(gw *v1.Gateway) {
		gw.Spec.Listeners[0].AllowedRoutes = &v1.AllowedRoutes{Namespaces: &v1.RouteNamespaces{From: new(v1.NamespacesFromAll)}}
	})
	oldest := notesRoute(
		notesRule("RegularExpression", "^/rule", "archive"),
		notesRule("RegularExpression", "^/(rule|age)$", "notes"),
	)
	oldest.Name = "z-oldest"
	s.publish(t, oldest)

	// The API records whole seconds. A batch split across a second boundary has no three-way tie.
	var team, second, first *v1.HTTPRoute
	err := wait.PollUntilContextTimeout(s.ctx, 25*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		if time.Now().Unix() <= oldest.CreationTimestamp.Unix() {
			return false, nil
		}
		team = notesRoute(notesRule("RegularExpression", "^/(local|namespace)$", "notes"))
		team.Namespace, team.GenerateName = "team", "a-"
		team.Spec.ParentRefs[0].Namespace = new(v1.Namespace("apps"))
		second = notesRoute(notesRule("RegularExpression", "^/(namespace|route-name)$", "notes"))
		second.GenerateName = "c-"
		first = notesRoute(notesRule("RegularExpression", "^/(route-name|age)$", "archive"))
		first.GenerateName = "b-"
		batch := []*v1.HTTPRoute{team, second, first}
		for _, route := range batch {
			s.publish(t, route)
		}
		if oldest.CreationTimestamp.Before(&team.CreationTimestamp) && team.CreationTimestamp.Equal(&first.CreationTimestamp) && team.CreationTimestamp.Equal(&second.CreationTimestamp) {
			return true, nil
		}
		for _, route := range batch {
			if err := s.client.Delete(ctx, route); err != nil {
				return false, err
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("waiting for three tied routes after %v: %v", oldest.CreationTimestamp, err)
	}
	want := []cloudflare.Rule{
		notesIngress("^/rule", s.archive), notesIngress("^/(rule|age)$", s.notes),
		notesIngress("^/(route-name|age)$", s.archive), notesIngress("^/(namespace|route-name)$", s.notes), notesIngress("^/(local|namespace)$", s.remote),
	}
	var got attachmentIngress
	for _, route := range []*v1.HTTPRoute{oldest, first, second, team} {
		got = s.expect(t, route, "Accepted", "ResolvedRefs", want...)
	}
	got.request(t, notesHost, "/rule", s.archive)
	got.request(t, notesHost, "/age", s.notes)
	got.request(t, notesHost, "/route-name", s.archive)
	got.request(t, notesHost, "/namespace", s.notes)
	got.request(t, notesHost, "/local", s.remote)
	got.request(t, notesHost, "/other", "http_status:404")
}

func (s *attachmentSuite) rejections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1.HTTPRouteRule)
	}{
		{"method", func(r *v1.HTTPRouteRule) { r.Matches[0].Method = new(v1.HTTPMethodGet) }},
		{"header", func(r *v1.HTTPRouteRule) { r.Matches[0].Headers = []v1.HTTPHeaderMatch{{Name: "X-Test", Value: "yes"}} }},
		{"query", func(r *v1.HTTPRouteRule) {
			r.Matches[0].QueryParams = []v1.HTTPQueryParamMatch{{Name: "q", Value: "draft"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRequests := func(got attachmentIngress, want string) {
				t.Helper()
				got.request(t, notesHost, "/notes/7", want)
				got.request(t, notesHost, "/notes/42?q=draft", want)
			}
			fallback := notesIngress("", s.archive)
			route := notesRoute(notesRule("PathPrefix", "/", "archive"))
			s.publish(t, route)
			checkRequests(s.expect(t, route, "Accepted", "ResolvedRefs", fallback), s.archive)

			narrow := notesRule("RegularExpression", noteIDs, "notes")
			tc.change(&narrow)
			route.Spec.Rules = append(route.Spec.Rules, narrow)
			checkManagerError(t, s.client.Update(s.ctx, route))
			checkRequests(s.expect(t, route, "Accepted", "ResolvedRefs", fallback), s.archive)
			if !observed(route.Status.Parents[0].Conditions, route.Generation, "PartiallyInvalid", "UnsupportedValue") {
				t.Fatalf("missing partial rejection: %+v", route.Status)
			}

			route.Spec.Rules = route.Spec.Rules[1:]
			checkManagerError(t, s.client.Update(s.ctx, route))
			checkRequests(s.expect(t, route, "UnsupportedValue", "ResolvedRefs"), "http_status:404")
			s.checkGateway(t, "Programmed", 0)

			live := notesRule("Exact", "/notes/live", "notes")
			rule := &route.Spec.Rules[0]
			rule.Matches = append(rule.Matches, live.Matches[0])
			checkManagerError(t, s.client.Update(s.ctx, route))
			active := notesIngress("^/notes/live$", s.notes)
			got := s.expect(t, route, "Accepted", "ResolvedRefs", active)
			s.checkGateway(t, "Programmed", 1)
			if !observed(route.Status.Parents[0].Conditions, route.Generation, "PartiallyInvalid", "UnsupportedValue") {
				t.Fatalf("missing partial rejection: %+v", route.Status)
			}
			got.request(t, notesHost, "/notes/live", s.notes)
			checkRequests(got, "http_status:404")

			route.Spec.Rules[0].Matches[0] = notesRule("RegularExpression", noteIDs, "notes").Matches[0]
			checkManagerError(t, s.client.Update(s.ctx, route))
			checkRequests(s.expect(t, route, "Accepted", "ResolvedRefs", active, notesIngress(noteIDs, s.notes)), s.notes)
			if meta.FindStatusCondition(route.Status.Parents[0].Conditions, "PartiallyInvalid") != nil {
				t.Fatalf("stale partial rejection: %+v", route.Status)
			}
		})
	}
	t.Run("weighted backends", func(t *testing.T) {
		route := notesRoute(notesRule("RegularExpression", noteIDs, "notes"))
		s.publish(t, route)
		active := notesIngress(noteIDs, s.notes)
		s.expect(t, route, "Accepted", "ResolvedRefs", active)
		r := &route.Spec.Rules[0]
		other := notesRule("PathPrefix", "/", "archive").BackendRefs[0]
		r.BackendRefs[0].Weight, other.Weight = new(int32(80)), new(int32(20))
		r.BackendRefs = append(r.BackendRefs, other)
		checkManagerError(t, s.client.Update(s.ctx, route))
		got := s.expect(t, route, "UnsupportedValue", "ResolvedRefs", rejectedNotes(noteIDs))
		got.request(t, notesHost, "/notes/42?q=draft", "http_status:500")
		got.request(t, notesHost, "/notes/today", "http_status:404")

		route.Spec.Rules = append(route.Spec.Rules, notesRule("PathPrefix", "/notes", "archive"))
		checkManagerError(t, s.client.Update(s.ctx, route))
		fallback := notesIngress(notesPrefix, s.archive)
		got = s.expect(t, route, "Accepted", "ResolvedRefs", rejectedNotes(noteIDs), fallback)
		if !observed(route.Status.Parents[0].Conditions, route.Generation, "PartiallyInvalid", "UnsupportedValue") {
			t.Fatalf("missing partial rejection: %+v", route.Status)
		}
		got.request(t, notesHost, "/notes/42", "http_status:500")
		got.request(t, notesHost, "/notes/today", s.archive)
		route.Spec.Rules[0] = notesRule("RegularExpression", noteIDs, "notes")
		checkManagerError(t, s.client.Update(s.ctx, route))
		s.expect(t, route, "Accepted", "ResolvedRefs", active, fallback)
		if meta.FindStatusCondition(route.Status.Parents[0].Conditions, "PartiallyInvalid") != nil {
			t.Fatalf("stale partial rejection: %+v", route.Status)
		}
	})
}

func (s *attachmentSuite) malformed(t *testing.T) {
	for _, tc := range []struct{ name, expression, reservation, outside string }{
		{"wider prefix", "^/notes/[", "^/notes/", s.archive},
		{"every path", "[", "^", "http_status:500"},
		{"unsupported lookahead", "^/notes/(?=secret)", "^/notes/(?:)", s.archive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := notesRoute(notesRule("RegularExpression", tc.expression, "notes"))
			s.publish(t, bad)
			guard := rejectedNotes(tc.reservation)
			s.expect(t, bad, "UnsupportedValue", "ResolvedRefs", guard)
			good := notesRoute(
				notesRule("PathPrefix", "/", "archive"),
				notesRule("PathPrefix", "/notes", "archive"),
				notesRule("RegularExpression", noteIDs, "notes"),
			)
			s.publish(t, good)
			got := s.expect(t, good, "Accepted", "ResolvedRefs",
				notesIngress(noteIDs, s.notes), guard, notesIngress(notesPrefix, s.archive), notesIngress("", s.archive))
			got.request(t, notesHost, "/notes/42", s.notes)
			got.request(t, notesHost, "/notes/today", "http_status:500")
			got.request(t, notesHost, "/other", tc.outside)
		})
	}
}
