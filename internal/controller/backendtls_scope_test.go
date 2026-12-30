package controller

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func TestNonTCPTargetSkipsCARead(t *testing.T) {
	j := newGatewayJourney(t)
	ctx := t.Context()
	probe := &caReadProbe{Reader: j.r.reader}
	j.r.reader = probe
	svc := j.createService("apps", "dns", "10.42.0.10")
	svc.Spec.Ports[0].Name = "udp"
	svc.Spec.Ports[0].Protocol = corev1.ProtocolUDP
	j.requireNoError(j.r.Update(ctx, svc))
	route := j.createHTTPRoute("dns", "/dns", "dns", "apps")
	policy := tlsPolicyFor("apps", "dns")
	policy.Spec.TargetRefs[0].SectionName = new(v1.SectionName("udp"))
	j.requireNoError(j.r.Create(ctx, policy))
	check := func(reason, service string) {
		t.Helper()
		j.reconcile(routeRequests(route), j.gatewayKey)
		if len(probe.reads) != 0 {
			t.Fatalf("non-TCP CA reads: %v", probe.reads)
		}
		j.get(policy)
		if len(policy.Status.Ancestors) != 1 {
			t.Fatalf("ancestors: %+v", policy.Status.Ancestors)
		}
		checkJourneyCondition(t, policy.Status.Ancestors[0].Conditions, "Accepted", metav1.ConditionFalse, "Invalid", policy.Generation)
		j.checkIngress("/dns", service)
		status := metav1.ConditionFalse
		if reason == "ResolvedRefs" {
			status = metav1.ConditionTrue
		}
		j.checkRoute(route, status, reason)
	}
	check("UnsupportedProtocol", "http_status:500")
	svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: "tcp", Port: 8080, Protocol: corev1.ProtocolTCP})
	j.requireNoError(j.r.Update(ctx, svc))
	check("ResolvedRefs", "http://10.42.0.10:8080")

	svc.Spec.Ports[1].Port = 8081
	j.requireNoError(j.r.Update(ctx, svc))
	policy.Spec.TargetRefs[0].SectionName = nil
	j.requireNoError(j.r.Update(ctx, policy))
	check("UnsupportedProtocol", "http_status:500")
}

type routeListProbe struct {
	client.Client
	http, tcp int
}

func (p *routeListProbe) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch list.(type) {
	case *v1.HTTPRouteList:
		p.http++
	case *v1.TCPRouteList:
		p.tcp++
	}
	return p.Client.List(ctx, list, opts...)
}

func TestSharedCAWatchMapsEachServiceAndGatewayOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	first := tlsPolicyFor("apps", "api")
	second := first.DeepCopy()
	second.Name = "second"
	third := first.DeepCopy()
	third.Name = "third"
	third.Spec.TargetRefs[0].Name = "db"
	for _, p := range []*v1.BackendTLSPolicy{first, second} {
		p.Status.Ancestors = []v1.PolicyAncestorStatus{{ControllerName: gateway.ControllerName, AncestorRef: v1.ParentReference{Name: "previous"}}}
	}
	http := &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}}
	http.Spec.ParentRefs = []v1.ParentReference{{Name: "http"}, {Name: "shared"}}
	http.Spec.Rules = []v1.HTTPRouteRule{{BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{BackendObjectReference: v1.BackendObjectReference{Name: "api"}}}}}}
	tcp := &v1.TCPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "data"}}
	tcp.Spec.ParentRefs = []v1.ParentReference{{Name: "tcp"}, {Name: "shared"}}
	tcp.Spec.Rules = []v1.TCPRouteRule{{BackendRefs: []v1.BackendRef{{BackendObjectReference: v1.BackendObjectReference{Name: "db"}}}}}
	fallback := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "fallback"}, Spec: v1.GatewaySpec{GatewayClassName: "edge"}}
	builder := func() *fake.ClientBuilder {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second, third, http, tcp, fallback).
			WithIndex(first, configMapIndex, indexConfigMaps).WithIndex(http, serviceIndex, indexServices)
	}
	probe := &routeListProbe{Client: builder().WithIndex(tcp, serviceIndex, indexServices).Build()}
	r := &reconciler{Client: probe, config: config{class: "edge"}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "api"}}
	check := func(reqs []ctrl.Request, want ...string) {
		t.Helper()
		var got []string
		for _, req := range reqs {
			got = append(got, req.String())
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("requests = %v, want %v", got, want)
		}
	}
	check(r.configMapRequests(t.Context(), cm), "apps/http", "apps/previous", "apps/shared", "apps/tcp")
	if probe.http != 2 || probe.tcp != 2 {
		t.Errorf("route lists = %d HTTP, %d TCP, want 2 each", probe.http, probe.tcp)
	}
	check(r.policyRequests(t.Context(), third), "apps/shared", "apps/tcp")
	r.Client = builder().Build()
	check(r.configMapRequests(t.Context(), cm), "apps/fallback")
}
