package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func TestGatewayRequestsForNamespaceAndGrant(t *testing.T) {
	t.Parallel()
	s := runtime.NewScheme()
	if err := v1.Install(s); err != nil {
		t.Fatal(err)
	}
	meta := func(ns, name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }
	gw := func(name string) *v1.Gateway {
		return &v1.Gateway{ObjectMeta: meta("edge", name), Spec: v1.GatewaySpec{GatewayClassName: "edge"}}
	}
	selected := gw("selected")
	selected.Spec.Listeners = []v1.Listener{{}, {AllowedRoutes: &v1.AllowedRoutes{Namespaces: &v1.RouteNamespaces{
		From: new(v1.NamespacesFromSelector), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "red"}},
	}}}}
	foreign := selected.DeepCopy()
	foreign.Name = "foreign"
	foreign.Spec.GatewayClassName = "other"
	parent := func(name string) v1.ParentReference {
		return v1.ParentReference{Namespace: new(v1.Namespace("edge")), Name: v1.ObjectName(name)}
	}
	backend := func(ns string) v1.BackendRef {
		return v1.BackendRef{BackendObjectReference: v1.BackendObjectReference{Name: "svc", Namespace: new(v1.Namespace(ns))}}
	}
	http := &v1.HTTPRoute{ObjectMeta: meta("apps", "shop")}
	http.Spec.ParentRefs = []v1.ParentReference{parent("web"), parent("foreign")}
	http.Status.Parents = []v1.RouteParentStatus{
		{ParentRef: parent("stale"), ControllerName: gateway.ControllerName},
		{ParentRef: parent("selected"), ControllerName: "other.io/controller"},
	}
	http.Spec.Rules = []v1.HTTPRouteRule{{BackendRefs: []v1.HTTPBackendRef{
		{BackendRef: backend("apps")}, {BackendRef: backend("payments")},
	}}}
	tcp := &v1.TCPRoute{ObjectMeta: meta("apps", "db")}
	tcp.Spec.ParentRefs = []v1.ParentReference{parent("db")}
	tcp.Spec.Rules = []v1.TCPRouteRule{{BackendRefs: []v1.BackendRef{backend("data")}}}
	builder := func() *fake.ClientBuilder {
		return fake.NewClientBuilder().WithScheme(s).WithObjects(selected, foreign, gw("web"), gw("db"), gw("stale"), http, tcp)
	}
	r := &reconciler{Client: builder().Build(), config: config{class: "edge"}}
	check := func(obj client.Object, want ...string) {
		t.Helper()
		var got []string
		for _, req := range r.gatewayRequests(t.Context(), obj) {
			got = append(got, req.String())
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%T %s: got %v, want %v", obj, client.ObjectKeyFromObject(obj), got, want)
		}
	}
	grant := func(ns string) *v1.ReferenceGrant { return &v1.ReferenceGrant{ObjectMeta: meta(ns, "allow")} }
	check(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps"}}, "edge/selected")

	// The first client lacks the route index, so a grant lookup fails.
	check(grant("apps"), "edge/db", "edge/selected", "edge/stale", "edge/web")

	r.Client = builder().WithIndex(http, grantIndex, indexGrantNamespaces).WithIndex(tcp, grantIndex, indexGrantNamespaces).Build()
	check(grant("apps"))
	check(grant("unrelated"))
	check(grant("payments"), "edge/stale", "edge/web")
	check(grant("data"), "edge/db")
}
