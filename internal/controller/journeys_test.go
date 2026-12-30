package controller

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

const journeyHost = "shop.example.com"

func TestPublishHTTPRouteJourney(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	class := &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "edge"}}
	j.get(class)
	j.reconcile(j.r.gatewayRequests(t.Context(), class), j.classKey, j.gatewayKey)
	j.get(class)
	checkJourneyCondition(t, class.Status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", class.Generation)

	route := j.createHTTPRoute("storefront", "/", "storefront", "apps")
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.checkIngress("/", "http_status:500")
	j.checkRoute(route, metav1.ConditionFalse, "BackendNotFound")

	service := j.createService("apps", "storefront", "10.42.0.10")
	j.reconcile(j.r.serviceRequests(t.Context(), service), j.gatewayKey)
	checkPublication := func(upstream string) {
		t.Helper()
		if rule := j.checkIngress("/catalog", upstream); rule.DisableDNS {
			t.Fatal("storefront hostname was excluded from DNS publication")
		}
	}
	checkPublication("http://10.42.0.10:8080")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	j.checkGateway(1, metav1.ConditionFalse, "Pending")
	j.checkNoEvents()

	j.readyConnector()
	checkPublication("http://10.42.0.10:8080")
	j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.checkProgrammedEvent()
	j.reconcile(routeRequests(route), j.gatewayKey)
	checkPublication("http://10.42.0.10:8080")
	j.checkNoEvents()

	before := j.connectorVersions()
	j.createService("apps", "storefront-v2", "10.42.0.11")
	route.Generation++
	route.Spec.Rules[0].BackendRefs[0].Name = "storefront-v2"
	j.requireNoError(j.r.Update(t.Context(), route))
	token := j.provider.token
	j.provider.token, j.provider.tokenErr = "", errors.New("temporarily unavailable")
	if _, err := j.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: j.gatewayKey}); err == nil {
		t.Fatal("connector token lookup failed without a retry")
	}
	j.checkGateway(1, metav1.ConditionFalse, "Pending")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	checkPublication("http://10.42.0.11:8080")
	select {
	case event := <-j.recorder.Events:
		if !strings.HasPrefix(event, "Warning ProgrammingFailed ") {
			t.Fatalf("token failure event = %q", event)
		}
	default:
		t.Fatal("missing token failure warning")
	}
	j.provider.token, j.provider.tokenErr = token, nil
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.checkProgrammedEvent()
	if after := j.connectorVersions(); before != after {
		t.Errorf("token lookup failure and recovery rewrote connector resources: before %v, after %v", before, after)
	}
}

func TestUpdateHTTPRouteWithSiblingJourney(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.createService("apps", "catalog-v1", "10.42.0.11")
	j.createService("apps", "catalog-v2", "10.42.0.12")
	j.createService("apps", "storefront", "10.42.0.10")
	storefront := j.createHTTPRoute("storefront", "/", "storefront", "apps")
	j.reconcile(routeRequests(storefront), j.gatewayKey)
	j.readyConnector()
	j.checkIngress("/catalog/items", "http://10.42.0.10:8080")
	original := j.connectorVersions()
	catalog := j.createHTTPRoute("catalog", "/catalog", "catalog-v1", "apps")
	j.reconcile(routeRequests(catalog), j.gatewayKey)
	if after := j.connectorVersions(); after != original {
		t.Errorf("adding a route rewrote connector resources: before %v, after %v", original, after)
	}
	j.checkIngress("/catalog/items", "http://10.42.0.11:8080")
	j.checkIngress("/checkout", "http://10.42.0.10:8080")
	beforeGateway := j.checkGateway(2, metav1.ConditionTrue, "Programmed")
	beforeConnector := j.connectorVersions()
	j.checkRoute(catalog, metav1.ConditionTrue, "ResolvedRefs")
	oldTransitionTime := metav1.NewTime(time.Unix(1_700_000_100, 0))
	// Make an accidental rewrite detectable even when both reconciles run in the same second.
	for i := range catalog.Status.Parents {
		if catalog.Status.Parents[i].ControllerName == gateway.ControllerName {
			meta.FindStatusCondition(catalog.Status.Parents[i].Conditions, "ResolvedRefs").LastTransitionTime = oldTransitionTime
		}
	}
	j.requireNoError(j.r.Status().Update(t.Context(), catalog))
	j.checkRoute(storefront, metav1.ConditionTrue, "ResolvedRefs")
	beforeSibling := storefront.DeepCopy()

	catalog.Generation++
	catalog.Spec.Rules[0].Matches[0].Path.Value = new("/v2/catalog")
	catalog.Spec.Rules[0].BackendRefs[0].Name = "catalog-v2"
	j.requireNoError(j.r.Update(t.Context(), catalog))
	j.reconcile(routeRequests(catalog), j.gatewayKey)
	j.checkIngress("/v2/catalog/items", "http://10.42.0.12:8080")
	j.checkIngress("/catalog/items", "http://10.42.0.10:8080")
	j.checkIngress("/checkout", "http://10.42.0.10:8080")
	if after := j.checkRoute(catalog, metav1.ConditionTrue, "ResolvedRefs"); !after.LastTransitionTime.Equal(&oldTransitionTime) {
		t.Errorf("updating the backend reset the ResolvedRefs transition time: before %v, after %v", oldTransitionTime, after.LastTransitionTime)
	}
	j.checkRoute(storefront, metav1.ConditionTrue, "ResolvedRefs")
	if storefront.ResourceVersion != beforeSibling.ResourceVersion || !equality.Semantic.DeepEqual(storefront.Status, beforeSibling.Status) {
		t.Errorf("sibling status changed during catalog update: before %+v, after %+v", beforeSibling.Status, storefront.Status)
	}
	if after := j.checkGateway(2, metav1.ConditionTrue, "Programmed"); after.ResourceVersion != beforeGateway.ResourceVersion {
		t.Errorf("updating the catalog rewrote Gateway status: before %v, after %v", beforeGateway.Status, after.Status)
	}
	if after := j.connectorVersions(); after != beforeConnector {
		t.Errorf("updating the catalog rewrote connector resources: before %v, after %v", beforeConnector, after)
	}
}

func TestConnectorSettingsChange(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.createService("apps", "web", "10.42.0.10")
	route := j.createHTTPRoute("site", "/", "web", "apps")
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.readyConnector()
	gw := j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	deployment := &appsv1.Deployment{ObjectMeta: j.r.config.connectorMeta(gw)}
	j.get(deployment)
	if a := deployment.Spec.Template.Spec.Affinity; a != nil && a.PodAffinity != nil {
		t.Errorf("default connector pod affinity = %v", a.PodAffinity)
	}

	pod, err := podOverrides(`{
        "priorityClassName":"edge",
        "nodeSelector":{"pool":"network"},
        "topologySpreadConstraints":[{
            "topologyKey":"kubernetes.io/hostname","maxSkew":1,"whenUnsatisfiable":"ScheduleAnyway",
            "labelSelector":{"matchLabels":{"app.kubernetes.io/name":"cloudflared"}},
            "matchLabelKeys":["pod-template-hash"]
        }],
        "containers":[{"name":"cloudflared","resources":{"requests":{"memory":"64Mi"}}}]
    }`)
	j.requireNoError(err)
	j.r.config.pod = pod
	j.r.config.image = "cloudflared:next"
	budget := &policyv1.PodDisruptionBudget{ObjectMeta: j.r.config.connectorMeta(gw)}
	for _, tc := range []struct {
		replicas int32
		minimum  int
	}{{1, 0}, {3, 1}, {1, 0}, {2, 1}} {
		j.r.config.replicas = tc.replicas
		j.reconcile(routeRequests(route), j.gatewayKey)
		j.get(deployment)
		j.get(budget)
		if *deployment.Spec.Replicas != tc.replicas || budget.Spec.MinAvailable.IntValue() != tc.minimum ||
			budget.Spec.Selector.MatchLabels[gatewayUID] != string(gw.UID) ||
			!equality.Semantic.DeepEqual(budget.Spec.Selector, deployment.Spec.Selector) {
			t.Fatalf("requested %d replicas, got %d with budget %+v", tc.replicas, *deployment.Spec.Replicas, budget.Spec)
		}
		got := deployment.Spec.Template.Spec
		c := got.Containers[0]
		if c.Image != "cloudflared:next" || c.Resources.Requests.Memory().Value() != 64<<20 ||
			got.PriorityClassName != "edge" || got.NodeSelector["pool"] != "network" ||
			len(got.TopologySpreadConstraints) != 1 ||
			!slices.Equal(got.TopologySpreadConstraints[0].MatchLabelKeys, []string{"pod-template-hash"}) ||
			!equality.Semantic.DeepEqual(got.TopologySpreadConstraints, pod.TopologySpreadConstraints) {
			t.Errorf("connector settings did not propagate: %+v", got)
		}
		before := j.connectorVersions()
		j.reconcile(routeRequests(route), j.gatewayKey)
		if after := j.connectorVersions(); after != before {
			t.Errorf("unchanged settings caused connector writes: before %v, after %v", before, after)
		}
	}
}

func TestReferenceGrantRecoveryAndRevocationJourney(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.createService("apps", "storefront", "10.42.0.10")
	j.createService("payments", "billing", "10.42.0.20")
	storefront := j.createHTTPRoute("storefront", "/", "storefront", "apps")
	billing := j.createHTTPRoute("billing", "/billing", "billing", "payments")
	j.reconcile(routeRequests(billing), j.gatewayKey)
	j.readyConnector()
	j.checkIngress("/billing/invoices", "http_status:500")
	j.checkIngress("/catalog", "http://10.42.0.10:8080")
	j.checkRoute(billing, metav1.ConditionFalse, "RefNotPermitted")
	j.checkRoute(storefront, metav1.ConditionTrue, "ResolvedRefs")

	grant := &v1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "allow-apps-billing"},
		Spec: v1.ReferenceGrantSpec{
			From: []v1.ReferenceGrantFrom{{Group: v1.GroupName, Kind: "HTTPRoute", Namespace: "apps"}},
			To:   []v1.ReferenceGrantTo{{Kind: "Service", Name: new(v1.ObjectName("billing"))}},
		},
	}
	j.requireNoError(j.r.Create(t.Context(), grant))
	j.reconcile(j.r.gatewayRequests(t.Context(), grant), j.gatewayKey)
	j.checkIngress("/billing/invoices", "http://10.42.0.20:8080")
	j.checkRoute(billing, metav1.ConditionTrue, "ResolvedRefs")

	j.requireNoError(j.r.Delete(t.Context(), grant))
	j.reconcile(j.r.gatewayRequests(t.Context(), grant), j.gatewayKey)
	j.checkIngress("/billing/invoices", "http_status:500")
	j.checkIngress("/catalog", "http://10.42.0.10:8080")
	j.checkRoute(billing, metav1.ConditionFalse, "RefNotPermitted")
	j.checkRoute(storefront, metav1.ConditionTrue, "ResolvedRefs")
	j.checkGateway(2, metav1.ConditionTrue, "Programmed")
}

func TestGatewayRouteTransfer(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	gw.Spec.Listeners[0].Hostname = new(v1.Hostname("*.example.com"))
	j.requireNoError(j.r.Update(ctx, gw))
	next := &v1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: "other", UID: "5678"},
		Spec:       gw.Spec,
	}
	j.requireNoError(j.r.Create(ctx, next))
	j.createService("apps", "shop", "10.42.0.10")
	j.createService("apps", "news", "10.42.0.11")
	shop := j.createHTTPRoute("shop", "/", "shop", "apps")
	news := j.createHTTPRoute("news", "/", "news", "apps")
	news.Spec.Hostnames = []v1.Hostname{"news.example.com"}
	j.requireNoError(j.r.Update(ctx, news))
	old := routeRequests(news)
	j.provider.zones = []string{"main", "secondary"}
	j.provider.required = []string{"main", "secondary"}
	j.reconcile(old, j.gatewayKey)
	j.readyConnector()
	j.checkRoute(news, metav1.ConditionTrue, "ResolvedRefs")
	j.checkIngress("/", "http://10.42.0.10:8080")
	hasNews := func(rule cloudflare.Rule) bool {
		return rule.Hostname == "news.example.com" && rule.Service == "http://10.42.0.11:8080" && !rule.DisableDNS
	}
	original := j.checkGateway(2, metav1.ConditionTrue, "Programmed")
	if !slices.ContainsFunc(j.provider.rules, hasNews) || original.Annotations[zoneHistory] != `["main","secondary"]` {
		t.Fatalf("original zone history %q and ingress %+v", original.Annotations[zoneHistory], j.provider.rules)
	}
	news.Generation++
	news.Spec.ParentRefs[0].Name = "other"
	j.requireNoError(j.r.Update(ctx, news))
	j.provider.required = []string{"secondary"}
	j.reconcile(old, j.gatewayKey)
	active := j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.checkRoute(shop, metav1.ConditionTrue, "ResolvedRefs")
	j.checkIngress("/", "http://10.42.0.10:8080")
	if active.Annotations[zoneHistory] != `["secondary"]` || slices.ContainsFunc(j.provider.rules, func(rule cloudflare.Rule) bool { return rule.Hostname == "news.example.com" }) {
		t.Fatalf("former parent retained zone history %q or transferred ingress %+v", active.Annotations[zoneHistory], j.provider.rules)
	}
	destination := &tunnels{uid: string(next.UID), token: "new-token", zones: []string{"main", "secondary"}, required: []string{"main"}}
	j.r.provider = destination
	j.get(news)
	j.reconcile(routeRequests(news), client.ObjectKeyFromObject(next))
	j.checkRoute(news, metav1.ConditionTrue, "ResolvedRefs")
	j.get(next)
	if next.Annotations[zoneHistory] != `["main"]` || !slices.ContainsFunc(destination.rules, hasNews) ||
		slices.ContainsFunc(destination.rules, func(rule cloudflare.Rule) bool { return rule.Hostname == journeyHost }) {
		t.Fatalf("destination zone history %q and ingress %+v", next.Annotations[zoneHistory], destination.rules)
	}
}

type cleanupAttempt struct {
	uid, tunnel string
	zones       []string
}

type restartProvider struct {
	*tunnels
	attempts []cleanupAttempt
}

func (p *restartProvider) Delete(_ context.Context, uid, tunnel string, zones []string) ([]string, error) {
	p.attempts = append(p.attempts, cleanupAttempt{uid, tunnel, slices.Clone(zones)})
	if len(p.attempts) == 1 {
		return []string{"a"}, errors.New("zone b unavailable")
	}
	return zones, nil
}

func TestGatewayFinalizationAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	p := &restartProvider{tunnels: j.provider}
	p.zones = []string{"a", "b", "unused"}
	p.required = []string{"a", "b"}
	j.r.provider = p
	j.createService("apps", "shop", "10.42.0.15")
	route := j.createHTTPRoute("shop", "/", "shop", "apps")
	foreign := route.Status.DeepCopy()
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.readyConnector()
	j.checkIngress("/", "http://10.42.0.15:8080")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	gw := j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.checkProgrammedEvent()
	j.connectorVersions()

	other := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: gw.Namespace, UID: "5678"}, Spec: gw.Spec}
	otherSecret := &corev1.Secret{ObjectMeta: j.r.config.connectorMeta(other), Data: map[string][]byte{"token": []byte("other-token")}}
	j.requireNoError(j.r.Create(ctx, other))
	j.requireNoError(j.r.Create(ctx, otherSecret))
	m := j.r.config.connectorMeta(gw)
	dep := &appsv1.Deployment{ObjectMeta: m}
	j.get(dep)
	dep.Finalizers = append(dep.Finalizers, "test.example.com/hold")
	j.requireNoError(j.r.Update(ctx, dep))
	j.requireNoError(j.r.Delete(ctx, gw))
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	checkPending := func(zones string) {
		t.Helper()
		j.get(gw)
		if gw.DeletionTimestamp.IsZero() || !slices.Contains(gw.Finalizers, finalizer) ||
			gw.Annotations[historyKey] != zones || gw.Annotations[tunnelHistory] != "abcd" {
			t.Fatalf("deleting Gateway lost cleanup state: %+v", gw.ObjectMeta)
		}
	}
	for range 2 {
		result, err := j.r.Reconcile(ctx, req)
		j.requireNoError(err)
		j.get(dep)
		if result.RequeueAfter <= 0 || dep.DeletionTimestamp.IsZero() || len(p.attempts) != 0 {
			t.Fatalf("held connector: result %+v, deletion timestamp %v, provider deletes %+v", result, dep.DeletionTimestamp, p.attempts)
		}
		checkPending(`["a","b"]`)
	}
	j.checkNoEvents()
	dep.Finalizers = slices.DeleteFunc(dep.Finalizers, func(s string) bool { return s == "test.example.com/hold" })
	j.requireNoError(j.r.Update(ctx, dep))
	if _, err := j.r.Reconcile(ctx, req); err == nil || !strings.Contains(err.Error(), "failed to remove Cloudflare") {
		t.Fatalf("partial cleanup error = %v", err)
	}
	checkPending(`["b"]`)
	select {
	case event := <-j.recorder.Events:
		if !strings.HasPrefix(event, "Warning CleanupFailed ") {
			t.Fatalf("partial cleanup event = %q", event)
		}
	default:
		t.Fatal("missing cleanup warning")
	}
	want := []cleanupAttempt{{"1234", "abcd", []string{"a", "b"}}}
	if !reflect.DeepEqual(p.attempts, want) {
		t.Fatalf("cleanup attempts = %+v, want %+v", p.attempts, want)
	}

	restarted := &reconciler{Client: j.r.Client, reader: j.r.reader, config: j.r.config, provider: p, events: j.recorder}
	result, err := restarted.Reconcile(ctx, req)
	j.requireNoError(err)
	want = append(want, cleanupAttempt{"1234", "abcd", []string{"b"}})
	if !result.IsZero() || !reflect.DeepEqual(p.attempts, want) {
		t.Fatalf("restart result %+v, cleanup attempts = %+v, want %+v", result, p.attempts, want)
	}
	for _, obj := range []client.Object{gw, dep, &corev1.Secret{ObjectMeta: m}, &policyv1.PodDisruptionBudget{ObjectMeta: m}} {
		if err := restarted.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("Get(%T) = %v, want NotFound", obj, err)
		}
	}
	for _, obj := range []client.Object{other, otherSecret} {
		before := obj.GetResourceVersion()
		j.get(obj)
		if obj.GetResourceVersion() != before {
			t.Errorf("cleanup modified unrelated %T %s", obj, obj.GetName())
		}
	}
	j.get(route)
	if !equality.Semantic.DeepEqual(&route.Status, foreign) {
		t.Errorf("remaining route status = %+v, want %+v", route.Status, foreign)
	}
	j.checkNoEvents()

	replacement := &v1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: gw.Namespace, Name: gw.Name, UID: "9012", Generation: 1},
		Spec:       gw.Spec,
	}
	j.requireNoError(j.r.Create(ctx, replacement))
	j.r = restarted
	j.provider.uid = string(replacement.UID)
	j.provider.rules = nil
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	j.checkIngress("/", "http://10.42.0.15:8080")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	next := &appsv1.Deployment{ObjectMeta: j.r.config.connectorMeta(replacement)}
	j.get(next)
	if next.Labels[gatewayUID] != string(replacement.UID) {
		t.Errorf("replacement connector labels = %v", next.Labels)
	}
}

type gatewayJourney struct {
	t          *testing.T
	r          *reconciler
	provider   *tunnels
	recorder   *events.FakeRecorder
	gatewayKey client.ObjectKey
	classKey   client.ObjectKey
	foreign    metav1.Condition
}

func newGatewayJourney(t *testing.T) *gatewayJourney {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{scheme.AddToScheme, v1.Install} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	tracker := clienttesting.NewObjectTracker(s, serializer.NewCodecFactory(s).UniversalDecoder())
	foreign := metav1.Condition{
		Type: "platform.example.com/Monitored", Status: metav1.ConditionTrue, Reason: "MonitoringReady",
		Message: "External probes are running", ObservedGeneration: 1,
		LastTransitionTime: metav1.NewTime(time.Unix(1_700_000_000, 0)),
	}
	class := &v1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Generation: 1},
		Spec:       v1.GatewayClassSpec{ControllerName: gateway.ControllerName},
	}
	gw := &v1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "public", UID: "1234", Generation: 1},
		Spec: v1.GatewaySpec{
			GatewayClassName: "edge",
			Listeners:        []v1.Listener{{Name: "http", Protocol: v1.HTTPProtocolType, Port: 80, Hostname: new(v1.Hostname(journeyHost))}},
		},
		Status: v1.GatewayStatus{
			Conditions: []metav1.Condition{foreign},
			Listeners:  []v1.ListenerStatus{{Name: "http", Conditions: []metav1.Condition{foreign}}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjectTracker(tracker).WithInterceptorFuncs(interceptor.Funcs{Create: assignSecretUID}).
		WithStatusSubresource(class, gw, &v1.BackendTLSPolicy{}, &v1.HTTPRoute{}, &appsv1.Deployment{}).
		WithIndex(&v1.HTTPRoute{}, parentIndex, indexParents).WithIndex(&v1.TCPRoute{}, parentIndex, indexParents).
		WithIndex(&v1.HTTPRoute{}, serviceIndex, indexServices).WithIndex(&v1.TCPRoute{}, serviceIndex, indexServices).
		WithIndex(&v1.HTTPRoute{}, grantIndex, indexGrantNamespaces).WithIndex(&v1.TCPRoute{}, grantIndex, indexGrantNamespaces).
		WithObjects(class, gw,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "connectors"}},
		).Build()
	provider := &tunnels{token: "journey-token"}
	recorder := events.NewFakeRecorder(16)
	r := &reconciler{
		Client: c, reader: c, events: recorder, provider: provider,
		config: config{namespace: "connectors", class: class.Name, image: "cloudflared:dev", protocol: "quic", replicas: 2, run: defaultRunOptions()},
	}
	return &gatewayJourney{t: t, r: r, provider: provider, recorder: recorder,
		gatewayKey: client.ObjectKeyFromObject(gw), classKey: client.ObjectKeyFromObject(class), foreign: foreign}
}

func (j *gatewayJourney) createService(namespace, name, ip string) *corev1.Service {
	j.t.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.ServiceSpec{ClusterIP: ip, Ports: []corev1.ServicePort{{Port: 8080, Protocol: corev1.ProtocolTCP}}},
	}
	j.requireNoError(j.r.Create(j.t.Context(), svc))
	return svc
}

func (j *gatewayJourney) createHTTPRoute(name, path, backend, backendNamespace string) *v1.HTTPRoute {
	j.t.Helper()
	parent := v1.ParentReference{Name: v1.ObjectName(j.gatewayKey.Name), SectionName: new(v1.SectionName("http"))}
	ref := v1.BackendObjectReference{Name: v1.ObjectName(backend), Port: new(v1.PortNumber(8080))}
	if backendNamespace != j.gatewayKey.Namespace {
		ref.Namespace = new(v1.Namespace(backendNamespace))
	}
	route := &v1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: j.gatewayKey.Namespace, Name: name, Generation: 1},
		Spec: v1.HTTPRouteSpec{
			CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{parent}},
			Hostnames:       []v1.Hostname{journeyHost},
			Rules: []v1.HTTPRouteRule{{
				Matches:     []v1.HTTPRouteMatch{{Path: &v1.HTTPPathMatch{Type: new(v1.PathMatchPathPrefix), Value: new(path)}}},
				BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{BackendObjectReference: ref}}},
			}},
		},
	}
	j.requireNoError(j.r.Create(j.t.Context(), route))
	route.Status.Parents = []v1.RouteParentStatus{{
		ParentRef: v1.ParentReference{Name: "foreign"}, ControllerName: "platform.example.com/controller",
		Conditions: []metav1.Condition{j.foreign},
	}}
	j.requireNoError(j.r.Status().Update(j.t.Context(), route))
	return route
}

func (j *gatewayJourney) reconcile(requests []ctrl.Request, keys ...client.ObjectKey) {
	j.t.Helper()
	seen := make(map[client.ObjectKey]bool)
	for _, req := range requests {
		if !slices.Contains(keys, req.NamespacedName) {
			j.t.Fatalf("event mapped to %v, want %v", requests, keys)
		}
		if seen[req.NamespacedName] {
			continue
		}
		seen[req.NamespacedName] = true
		result, err := j.r.Reconcile(j.t.Context(), req)
		if err != nil || result.RequeueAfter <= 0 {
			j.t.Fatalf("reconcile %s = %+v, %v, want successful reconcile with drift resync", req.NamespacedName, result, err)
		}
	}
	if len(seen) != len(keys) {
		j.t.Fatalf("event mapped to %v, want %v", requests, keys)
	}
}

func (j *gatewayJourney) readyConnector() {
	j.t.Helper()
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: j.r.config.namespace, Name: "cfg-1234"}}
	j.get(d)
	if d.Spec.Template.Annotations[caUID] != "" {
		var pods corev1.PodList
		j.requireNoError(j.r.List(j.t.Context(), &pods, client.InNamespace(d.Namespace), client.MatchingLabels{gatewayUID: "1234"}))
		for i := range pods.Items {
			j.requireNoError(j.r.Delete(j.t.Context(), &pods.Items[i]))
		}
		createConnectorPods(j.t, j.r.Client, d, "connector")
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	j.requireNoError(j.r.Status().Update(j.t.Context(), d))
	j.reconcile([]ctrl.Request{{NamespacedName: j.gatewayKey}}, j.gatewayKey)
}

func (j *gatewayJourney) connectorVersions() [3]string {
	j.t.Helper()
	var deployments appsv1.DeploymentList
	var secrets corev1.SecretList
	var budgets policyv1.PodDisruptionBudgetList
	for _, list := range []client.ObjectList{&deployments, &secrets, &budgets} {
		j.requireNoError(j.r.List(j.t.Context(), list, client.InNamespace(j.r.config.namespace)))
	}
	if len(deployments.Items) != 1 || len(secrets.Items) != 1 || len(budgets.Items) != 1 {
		j.t.Fatalf("connector resources = %d Deployments, %d Secrets, %d budgets, want one of each", len(deployments.Items), len(secrets.Items), len(budgets.Items))
	}
	return [3]string{deployments.Items[0].ResourceVersion, secrets.Items[0].ResourceVersion, budgets.Items[0].ResourceVersion}
}

func (j *gatewayJourney) checkGateway(attached int32, status metav1.ConditionStatus, reason string) *v1.Gateway {
	j.t.Helper()
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: j.gatewayKey.Namespace, Name: j.gatewayKey.Name}}
	j.get(gw)
	checkJourneyCondition(j.t, gw.Status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", gw.Generation)
	checkJourneyCondition(j.t, gw.Status.Conditions, "Programmed", status, reason, gw.Generation)
	j.checkForeignCondition(gw.Status.Conditions)
	if len(gw.Status.Listeners) != 1 || gw.Status.Listeners[0].Name != "http" || gw.Status.Listeners[0].AttachedRoutes != attached {
		j.t.Fatalf("listeners = %+v, want HTTP listener with %d attached routes", gw.Status.Listeners, attached)
	}
	listener := gw.Status.Listeners[0]
	checkJourneyCondition(j.t, listener.Conditions, "Programmed", status, reason, gw.Generation)
	j.checkForeignCondition(listener.Conditions)
	var want []v1.GatewayStatusAddress
	if status == metav1.ConditionTrue {
		want = []v1.GatewayStatusAddress{{Type: new(v1.HostnameAddressType), Value: "abcd.cfargotunnel.com"}}
	}
	if !equality.Semantic.DeepEqual(gw.Status.Addresses, want) {
		j.t.Errorf("Gateway addresses = %+v, want %+v", gw.Status.Addresses, want)
	}
	return gw
}

func (j *gatewayJourney) checkRoute(route *v1.HTTPRoute, resolved metav1.ConditionStatus, reason string) metav1.Condition {
	j.t.Helper()
	j.get(route)
	parents := route.Status.Parents
	if len(parents) != 2 {
		j.t.Fatalf("%s parents = %+v, want managed and foreign status entries", route.Name, parents)
	}
	managed := slices.IndexFunc(parents, func(p v1.RouteParentStatus) bool { return p.ControllerName == gateway.ControllerName })
	if managed < 0 || !equality.Semantic.DeepEqual(parents[managed].ParentRef, route.Spec.ParentRefs[0]) {
		j.t.Fatalf("%s parents = %+v, want managed status for %v", route.Name, parents, route.Spec.ParentRefs[0])
	}
	foreign := parents[1-managed]
	if foreign.ControllerName != "platform.example.com/controller" || foreign.ParentRef.Name != "foreign" || len(foreign.Conditions) != 1 {
		j.t.Fatalf("%s foreign parent was modified: %+v", route.Name, foreign)
	}
	j.checkForeignCondition(foreign.Conditions)
	conditions := parents[managed].Conditions
	checkJourneyCondition(j.t, conditions, "Accepted", metav1.ConditionTrue, "Accepted", route.Generation)
	return checkJourneyCondition(j.t, conditions, "ResolvedRefs", resolved, reason, route.Generation)
}

func checkJourneyCondition(t *testing.T, conditions []metav1.Condition, kind string, status metav1.ConditionStatus, reason string, generation int64) metav1.Condition {
	t.Helper()
	got := meta.FindStatusCondition(conditions, kind)
	if got == nil || got.Status != status || got.Reason != reason || got.ObservedGeneration != generation {
		t.Fatalf("%s condition = %+v, want status %s, reason %s, observed generation %d", kind, got, status, reason, generation)
	}
	return *got
}

func (j *gatewayJourney) checkForeignCondition(conditions []metav1.Condition) {
	j.t.Helper()
	if got := meta.FindStatusCondition(conditions, j.foreign.Type); !equality.Semantic.DeepEqual(got, &j.foreign) {
		j.t.Errorf("foreign condition = %+v, want %+v", got, j.foreign)
	}
}

func (j *gatewayJourney) checkIngress(path, upstream string) cloudflare.Rule {
	j.t.Helper()
	for _, rule := range j.provider.rules {
		if rule.Hostname != journeyHost {
			continue
		}
		matches, err := regexp.MatchString(rule.Path, path)
		if err != nil {
			j.t.Fatalf("invalid ingress path %q: %v", rule.Path, err)
		}
		if matches {
			if rule.Service != upstream {
				j.t.Fatalf("ingress for %s%s points to %q, want %q", journeyHost, path, rule.Service, upstream)
			}
			return rule
		}
	}
	j.t.Fatalf("no ingress rule matches %s%s: %+v", journeyHost, path, j.provider.rules)
	return cloudflare.Rule{}
}

func (j *gatewayJourney) checkProgrammedEvent() {
	j.t.Helper()
	select {
	case event := <-j.recorder.Events:
		if !strings.HasPrefix(event, "Normal Programmed ") {
			j.t.Fatalf("Gateway event = %q, want Normal Programmed", event)
		}
	default:
		j.t.Fatal("missing Programmed event after connector became available")
	}
	j.checkNoEvents()
}

func (j *gatewayJourney) checkNoEvents() {
	j.t.Helper()
	select {
	case event := <-j.recorder.Events:
		j.t.Fatalf("unexpected Gateway event %q", event)
	default:
	}
}

func (j *gatewayJourney) get(obj client.Object) {
	j.t.Helper()
	j.requireNoError(j.r.Get(j.t.Context(), client.ObjectKeyFromObject(obj), obj))
}

func (j *gatewayJourney) requireNoError(err error) {
	j.t.Helper()
	if err != nil {
		j.t.Fatal(err)
	}
}
