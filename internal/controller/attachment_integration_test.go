//go:build integration

package controller

import (
	"context"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

const (
	notesHost   = "notes.example.com"
	notesPrefix = "^/notes(?:/|$)"
	notesDNS    = "notes.apps.svc.cluster.local"
)

type attachmentSuite struct {
	ctx                            context.Context
	client                         client.Client
	provider                       *watchProvider
	gw                             *v1.Gateway
	notes, archive, secure, remote string
}

func TestHTTPRouteAttachment(t *testing.T) {
	ctx := t.Context()
	cfg := config{class: "edge", namespace: "connectors", domain: "cluster.local", image: "cloudflared:dev", protocol: "quic", replicas: 1}
	mgr, c := testManager(t, cfg)
	s := &attachmentSuite{ctx: ctx, client: c, provider: &watchProvider{}}
	for _, ns := range []string{"apps", "team", cfg.namespace} {
		s.create(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	s.create(t, &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: cfg.class}, Spec: v1.GatewayClassSpec{ControllerName: gateway.ControllerName}})
	service := func(namespace, name string) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "web", Port: 8080}},
		}}
	}
	notes := service("apps", "notes")
	notes.Spec.Ports = append(notes.Spec.Ports,
		corev1.ServicePort{Name: "tls", Port: 8443, AppProtocol: new("https")},
		corev1.ServicePort{Name: "udp", Port: 9090, Protocol: corev1.ProtocolUDP})
	archive := service("apps", "archive")
	remote := service("team", "notes")
	headless := service("apps", "headless")
	headless.Spec.ClusterIP = corev1.ClusterIPNone
	external := service("apps", "external")
	external.Spec.Type, external.Spec.ExternalName = corev1.ServiceTypeExternalName, "origin.example.net"
	for _, svc := range []*corev1.Service{notes, archive, remote, headless, external} {
		s.create(t, svc)
	}
	s.notes = "http://" + notes.Spec.ClusterIP + ":8080"
	s.secure = "https://" + notes.Spec.ClusterIP + ":8443"
	s.archive = "http://" + archive.Spec.ClusterIP + ":8080"
	s.remote = "http://" + remote.Spec.ClusterIP + ":8080"

	s.gw = &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "public"}, Spec: v1.GatewaySpec{
		GatewayClassName: v1.ObjectName(cfg.class), Listeners: []v1.Listener{{Name: "web", Protocol: "HTTP", Port: 80}},
	}}
	s.create(t, s.gw)
	r := &reconciler{Client: mgr.GetClient(), reader: mgr.GetAPIReader(), provider: s.provider, events: mgr.GetEventRecorder("cf-gateway"), config: cfg}
	checkManagerError(t, r.watch(ctx, mgr))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	s.checkGateway(t, "Pending", 0)
	dep := &appsv1.Deployment{ObjectMeta: cfg.connectorMeta(s.gw)}
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(dep), dep))
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	checkManagerError(t, c.Status().Update(ctx, dep))
	s.checkGateway(t, "Programmed", 0)

	t.Run("listener and parent", s.parent)
	t.Run("HTTP port", s.listenerPort)
	t.Run("hostname intersection", s.intersection)
	t.Run("cross namespace parent", s.crossNamespace)
	t.Run("Service", s.backends)
	t.Run("ReferenceGrant", s.grants)
	t.Run("ExternalName", s.external)
	t.Run("any host", s.anyHost)
	t.Run("HTTPS origin", s.https)
	t.Run("Host rewrite", s.rewrite)
	t.Run("rewrite scope", s.rewriteScope)
	t.Run("admission", s.admission)
	t.Run("regular expressions", s.regex)
	t.Run("path precedence", s.precedence)
	t.Run("overlapping expressions", s.overlap)
	t.Run("rejected rules", s.rejections)
	t.Run("malformed expressions", s.malformed)
}

func (s *attachmentSuite) create(t *testing.T, obj client.Object) {
	t.Helper()
	checkManagerError(t, s.client.Create(s.ctx, obj))
}

func (s *attachmentSuite) publish(t *testing.T, route *v1.HTTPRoute) {
	t.Helper()
	s.create(t, route)
	t.Cleanup(func() {
		if err := client.IgnoreNotFound(s.client.Delete(s.ctx, route)); err != nil {
			t.Error(err)
		}
	})
}

func notesRule(kind v1.PathMatchType, path string, backend v1.ObjectName) v1.HTTPRouteRule {
	return v1.HTTPRouteRule{
		Matches:     []v1.HTTPRouteMatch{{Path: &v1.HTTPPathMatch{Type: &kind, Value: &path}}},
		BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{BackendObjectReference: v1.BackendObjectReference{Name: backend, Port: new(v1.PortNumber(8080))}}}},
	}
}

func notesRoute(rules ...v1.HTTPRouteRule) *v1.HTTPRoute {
	if len(rules) == 0 {
		rules = []v1.HTTPRouteRule{notesRule("PathPrefix", "/notes", "notes")}
	}
	return &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", GenerateName: "notes-"}, Spec: v1.HTTPRouteSpec{
		CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "public", SectionName: new(v1.SectionName("web"))}}},
		Hostnames:       []v1.Hostname{notesHost}, Rules: rules,
	}}
}

func (s *attachmentSuite) configure(t *testing.T, change func(*v1.Gateway)) {
	t.Helper()
	before := s.gw.DeepCopy()
	change(s.gw)
	restore := client.MergeFrom(s.gw.DeepCopy())
	checkManagerError(t, s.client.Patch(s.ctx, s.gw, client.MergeFrom(before)))
	t.Cleanup(func() {
		if err := s.client.Patch(s.ctx, before, restore); err != nil {
			t.Error(err)
		}
		s.gw = before
	})
}

func observed(conditions []metav1.Condition, generation int64, kind, reason string) bool {
	status := metav1.ConditionTrue
	if kind != reason && kind != "PartiallyInvalid" {
		status = metav1.ConditionFalse
	}
	c := meta.FindStatusCondition(conditions, kind)
	return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == generation
}

func (s *attachmentSuite) checkGateway(t *testing.T, programmed string, attached int32) {
	t.Helper()
	gw := s.gw
	err := wait.PollUntilContextTimeout(s.ctx, 25*time.Millisecond, 6*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := s.client.Get(ctx, client.ObjectKeyFromObject(gw), gw); err != nil {
			return false, err
		}
		if len(gw.Status.Listeners) == 0 {
			return false, nil
		}
		listener := gw.Status.Listeners[0]
		return observed(gw.Status.Conditions, gw.Generation, "Programmed", programmed) &&
			observed(gw.Status.Conditions, gw.Generation, "Accepted", "Accepted") &&
			listener.Name == "web" && listener.AttachedRoutes == attached &&
			observed(listener.Conditions, gw.Generation, "Accepted", "Accepted"), nil
	})
	if err != nil {
		t.Fatalf("want %s with %d attached routes: %v, got %+v", programmed, attached, err, gw.Status)
	}
	if programmed == "Programmed" {
		if len(gw.Status.Addresses) != 1 || gw.Status.Addresses[0].Value != string(gw.UID)+".cfargotunnel.com" {
			t.Fatalf("unexpected tunnel address: %+v", gw.Status.Addresses)
		}
	} else if len(gw.Status.Addresses) != 0 {
		t.Fatalf("pending Gateway published %+v", gw.Status.Addresses)
	}
}

type attachmentIngress []cloudflare.Rule

func (s *attachmentSuite) expect(t *testing.T, route *v1.HTTPRoute, accepted, resolved string, want ...cloudflare.Rule) attachmentIngress {
	t.Helper()
	var got []cloudflare.Rule
	var current v1.HTTPRoute
	err := wait.PollUntilContextTimeout(s.ctx, 25*time.Millisecond, 6*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := s.client.Get(ctx, client.ObjectKeyFromObject(route), &current); err != nil {
			return false, err
		}
		got, _ = s.provider.snapshot()
		if len(current.Status.Parents) != 1 || !slices.EqualFunc(got, want, func(a, b cloudflare.Rule) bool { return reflect.DeepEqual(a, b) }) {
			return false, nil
		}
		parent := current.Status.Parents[0]
		return current.Generation == route.Generation && parent.ControllerName == gateway.ControllerName &&
			reflect.DeepEqual(parent.ParentRef, route.Spec.ParentRefs[0]) &&
			observed(parent.Conditions, route.Generation, "Accepted", accepted) &&
			observed(parent.Conditions, route.Generation, "ResolvedRefs", resolved), nil
	})
	if err != nil {
		t.Fatalf("%s generation %d waiting for %s/%s: %v\nparents: %+v\ningress: %+v\nwant: %+v", route.Name, route.Generation, accepted, resolved, err, current.Status.Parents, got, want)
	}
	*route = current
	return got
}

func (rules attachmentIngress) request(t *testing.T, host, uri, want string) {
	t.Helper()
	u, err := url.ParseRequestURI(uri)
	checkManagerError(t, err)
	got := "http_status:404" // The Cloudflare client appends the tunnel-wide fallback.
	for _, rule := range rules {
		if (rule.Hostname == "" || rule.Hostname == host) && regexp.MustCompile(rule.Path).MatchString(u.Path) {
			got = rule.Service
			break
		}
	}
	if got != want {
		t.Errorf("%s%s matched %s, want %s in %+v", host, uri, got, want, rules)
	}
}

func notesIngress(path, service string) cloudflare.Rule {
	return cloudflare.Rule{Hostname: notesHost, Path: path, Service: service}
}

func (s *attachmentSuite) detach(t *testing.T, route *v1.HTTPRoute) {
	t.Helper()
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.checkGateway(t, "Programmed", 0)
	var current v1.HTTPRoute
	var rules []cloudflare.Rule
	err := wait.PollUntilContextTimeout(s.ctx, 25*time.Millisecond, 6*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := s.client.Get(ctx, client.ObjectKeyFromObject(route), &current); err != nil {
			return false, err
		}
		rules, _ = s.provider.snapshot()
		return current.Generation == route.Generation && len(current.Status.Parents) == 0 && len(rules) == 0, nil
	})
	if err != nil {
		t.Fatalf("waiting for %s to detach: %v, parents: %+v, ingress: %+v", route.Name, err, current.Status.Parents, rules)
	}
	*route = current
}

func (s *attachmentSuite) parent(t *testing.T) {
	route := notesRoute()
	s.publish(t, route)
	got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes))
	s.checkGateway(t, "Programmed", 1)
	got.request(t, notesHost, "/notes", s.notes)
	got.request(t, notesHost, "/notes/today", s.notes)
	got.request(t, notesHost, "/notebooks", "http_status:404")
	got.request(t, "other.example.com", "/notes", "http_status:404")

	route.Spec.ParentRefs[0].Name = "other"
	s.detach(t, route)
	route.Spec.ParentRefs[0].Name = "public"
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes))
	s.checkGateway(t, "Programmed", 1)

	route.Spec.ParentRefs[0].SectionName = new(v1.SectionName("absent"))
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "NoMatchingParent", "ResolvedRefs")
	s.checkGateway(t, "Programmed", 0)

	route.Spec.ParentRefs[0].SectionName = nil
	route.Spec.Rules[0] = notesRule("Exact", "/notes", "archive")
	checkManagerError(t, s.client.Update(s.ctx, route))
	got = s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress("^/notes$", s.archive))
	got.request(t, notesHost, "/notes", s.archive)
	got.request(t, notesHost, "/notes/today", "http_status:404")
	got.request(t, notesHost, "/notes/", "http_status:404")
}

func (s *attachmentSuite) anyHost(t *testing.T) {
	any := notesRoute(notesRule("Exact", "/notes", "archive"))
	any.Spec.Hostnames = nil
	s.publish(t, any)
	fallback := cloudflare.Rule{Path: "^/notes$", Service: s.archive, DisableDNS: true}
	got := s.expect(t, any, "Accepted", "ResolvedRefs", fallback)
	got.request(t, notesHost, "/notes", s.archive)
	named := notesRoute()
	s.publish(t, named)
	got = s.expect(t, named, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes), fallback)
	s.checkGateway(t, "Programmed", 2)
	got.request(t, notesHost, "/notes", s.notes)
	got.request(t, "custom.example.net", "/notes", s.archive)
	got.request(t, "custom.example.net", "/notes/today", "http_status:404")
}

func (s *attachmentSuite) listenerPort(t *testing.T) {
	s.configure(t, func(gw *v1.Gateway) {
		gw.Spec.Listeners = append(gw.Spec.Listeners, v1.Listener{Name: "alt", Protocol: "HTTP", Port: 8080})
	})
	route := notesRoute()
	route.Spec.ParentRefs[0].SectionName = new(v1.SectionName("alt"))
	s.publish(t, route)
	s.expect(t, route, "NotAllowedByListeners", "ResolvedRefs")
	checkManagerError(t, s.client.Get(s.ctx, client.ObjectKeyFromObject(s.gw), s.gw))
	listeners := s.gw.Status.Listeners
	if len(listeners) != 2 || listeners[1].Name != "alt" || listeners[1].AttachedRoutes != 0 || !observed(listeners[1].Conditions, s.gw.Generation, "Accepted", "PortUnavailable") {
		t.Fatalf("want unsupported HTTP port, got %+v", listeners)
	}
	route.Spec.ParentRefs[0].SectionName = new(v1.SectionName("web"))
	route.Spec.ParentRefs[0].Port = new(v1.PortNumber(80))
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes))
}

func (s *attachmentSuite) intersection(t *testing.T) {
	s.configure(t, func(gw *v1.Gateway) { gw.Spec.Listeners[0].Hostname = new(v1.Hostname(notesHost)) })
	route := notesRoute()
	route.Spec.Hostnames = []v1.Hostname{"other.example.com", notesHost}
	s.publish(t, route)
	fallback := cloudflare.Rule{Hostname: notesHost, Service: "http_status:404", DisableDNS: true}
	got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes), fallback)
	got.request(t, notesHost, "/notes/today", s.notes)
	got.request(t, "other.example.com", "/notes/today", "http_status:404")
	got.request(t, notesHost, "/other", "http_status:404")
	route.Spec.Hostnames = []v1.Hostname{"other.example.com"}
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "NoMatchingListenerHostname", "ResolvedRefs", fallback)
	for _, hosts := range [][]v1.Hostname{{"*.example.com"}, nil} {
		route.Spec.Hostnames = hosts
		checkManagerError(t, s.client.Update(s.ctx, route))
		s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes), fallback)
	}
}

func (s *attachmentSuite) crossNamespace(t *testing.T) {
	route := notesRoute()
	route.Namespace = "team"
	route.Spec.ParentRefs[0].Namespace = new(v1.Namespace("apps"))
	s.publish(t, route)
	s.expect(t, route, "NotAllowedByListeners", "ResolvedRefs")
	s.configure(t, func(gw *v1.Gateway) {
		gw.Spec.Listeners[0].AllowedRoutes = &v1.AllowedRoutes{Namespaces: &v1.RouteNamespaces{
			From: new(v1.NamespacesFromSelector), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"publish": "yes"}},
		}}
	})
	s.checkGateway(t, "Programmed", 0)
	ns := &corev1.Namespace{}
	checkManagerError(t, s.client.Get(s.ctx, client.ObjectKey{Name: "team"}, ns))
	ns.Labels["publish"] = "yes"
	checkManagerError(t, s.client.Update(s.ctx, ns))
	got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.remote))
	got.request(t, notesHost, "/notes/today", s.remote)
	s.checkGateway(t, "Programmed", 1)

	route.Spec.ParentRefs[0].Namespace = nil
	s.detach(t, route)
	route.Spec.ParentRefs[0].Namespace = new(v1.Namespace("apps"))
	checkManagerError(t, s.client.Update(s.ctx, route))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.remote))
	s.checkGateway(t, "Programmed", 1)

	delete(ns.Labels, "publish")
	checkManagerError(t, s.client.Update(s.ctx, ns))
	s.expect(t, route, "NotAllowedByListeners", "ResolvedRefs")
	s.checkGateway(t, "Programmed", 0)
}

func (s *attachmentSuite) backends(t *testing.T) {
	for _, tc := range []struct {
		name     string
		service  v1.ObjectName
		port     v1.PortNumber
		resolved string
	}{
		{"missing port on Service", "notes", 8888, "BackendNotFound"},
		{"UDP port", "notes", 9090, "UnsupportedProtocol"},
		{"headless", "headless", 8080, "InvalidKind"},
		{"unknown Service", "missing", 8080, "BackendNotFound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := notesRoute()
			s.publish(t, route)
			s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.notes))
			ref := &route.Spec.Rules[0].BackendRefs[0]
			ref.Name, ref.Port = tc.service, &tc.port
			checkManagerError(t, s.client.Update(s.ctx, route))
			got := s.expect(t, route, "Accepted", tc.resolved, notesIngress(notesPrefix, "http_status:500"))
			got.request(t, notesHost, "/notes/today", "http_status:500")
		})
	}
	t.Run("no active backend", func(t *testing.T) {
		route := notesRoute()
		route.Spec.Rules[0].BackendRefs[0].Weight = new(int32(0))
		s.publish(t, route)
		got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, "http_status:500"))
		got.request(t, notesHost, "/notes", "http_status:500")
	})
}

func (s *attachmentSuite) grants(t *testing.T) {
	route := notesRoute()
	route.Spec.Rules[0].BackendRefs[0].Namespace = new(v1.Namespace("team"))
	s.publish(t, route)
	unresolved := notesIngress(notesPrefix, "http_status:500")
	s.expect(t, route, "Accepted", "RefNotPermitted", unresolved)
	grant := &v1.ReferenceGrant{ObjectMeta: metav1.ObjectMeta{Name: "allow-notes", Namespace: "team"}, Spec: v1.ReferenceGrantSpec{
		From: []v1.ReferenceGrantFrom{{Group: v1.GroupName, Kind: "HTTPRoute", Namespace: "apps"}},
		To:   []v1.ReferenceGrantTo{{Kind: "Service", Name: new(v1.ObjectName("notes"))}},
	}}
	s.create(t, grant)
	got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.remote))
	got.request(t, notesHost, "/notes/today", s.remote)

	grant.Spec.From[0].Namespace = "connectors"
	checkManagerError(t, s.client.Update(s.ctx, grant))
	got = s.expect(t, route, "Accepted", "RefNotPermitted", unresolved)
	got.request(t, notesHost, "/notes/today", "http_status:500")
	grant.Spec.From[0].Namespace = "apps"
	checkManagerError(t, s.client.Update(s.ctx, grant))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.remote))

	grant.Spec.To[0].Name = new(v1.ObjectName("other"))
	checkManagerError(t, s.client.Update(s.ctx, grant))
	s.expect(t, route, "Accepted", "RefNotPermitted", unresolved)
	grant.Spec.To[0].Name = nil
	checkManagerError(t, s.client.Update(s.ctx, grant))
	s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, s.remote))
	checkManagerError(t, s.client.Delete(s.ctx, grant))
	s.expect(t, route, "Accepted", "RefNotPermitted", unresolved)
}

func (s *attachmentSuite) external(t *testing.T) {
	route := notesRoute()
	route.Spec.Rules[0].BackendRefs[0].Name = "external"
	s.publish(t, route)
	s.expect(t, route, "Accepted", "RefNotPermitted", notesIngress(notesPrefix, "http_status:500"))
	s.configure(t, func(gw *v1.Gateway) { gw.Annotations["cf-gateway.dev/allowed-external-names"] = "origin.example.net" })
	origin := "http://origin.example.net.:8080"
	got := s.expect(t, route, "Accepted", "ResolvedRefs", notesIngress(notesPrefix, origin))
	got.request(t, notesHost, "/notes/today", origin)
	s.configure(t, func(gw *v1.Gateway) { gw.Annotations["cf-gateway.dev/allowed-external-names"] = "other.example.net" })
	s.expect(t, route, "Accepted", "RefNotPermitted", notesIngress(notesPrefix, "http_status:500"))
}

func rejectedNotes(path string) cloudflare.Rule {
	r := notesIngress(path, "http_status:500")
	r.DisableDNS = true
	return r
}
