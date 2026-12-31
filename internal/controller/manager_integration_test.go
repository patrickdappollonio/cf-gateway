//go:build integration

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

type watchProvider struct {
	tunnels
	blockedUID   string
	dnsPublished atomic.Bool
	entered      chan struct{}
	mu           sync.Mutex
	rules        []cloudflare.Rule
	calls        int
}

func (p *watchProvider) Ensure(ctx context.Context, uid, _ string) (string, string, error) {
	if uid == p.blockedUID {
		close(p.entered)
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	return uid, "token", nil
}

func (p *watchProvider) PublishIngress(_ context.Context, _, _ string, rules []cloudflare.Rule) (cloudflare.DNSPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules = rules
	p.calls++
	return func(_ context.Context, _ []string, publish bool) ([]string, error) {
		for _, rule := range rules {
			if publish && !rule.DisableDNS && rule.Hostname != "" {
				p.dnsPublished.Store(true)
			}
		}
		return nil, nil
	}, nil
}

func (p *watchProvider) snapshot() ([]cloudflare.Rule, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rules, p.calls
}

func checkManagerError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testManager(t *testing.T, cfg config) (ctrl.Manager, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	checkManagerError(t, scheme.AddToScheme(s))
	checkManagerError(t, v1.Install(s))
	assets, err := envtest.SetupEnvtestDefaultBinaryAssetsDirectory()
	checkManagerError(t, err)
	dir := os.Getenv("GATEWAY_API_DIR")
	if dir == "" {
		t.Fatal("set GATEWAY_API_DIR to the Gateway API module directory (see DEVELOPMENT.md)")
	}
	env := &envtest.Environment{
		Scheme: s, UseExistingCluster: new(false),
		DownloadBinaryAssets: true, DownloadBinaryAssetsVersion: "1.37.0", BinaryAssetsDirectory: assets,
		CRDDirectoryPaths: []string{filepath.Join(dir, "config/crd/standard")}, ErrorIfCRDPathMissing: true,
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	rest, err := env.Start()
	checkManagerError(t, err)
	mgr, err := ctrl.NewManager(rest, ctrl.Options{
		Scheme: s, Cache: cfg.cacheOptions(), Metrics: metrics.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
	})
	checkManagerError(t, err)
	c, err := client.New(rest, client.Options{Scheme: s})
	checkManagerError(t, err)
	return mgr, c
}

func startWatchManager(t *testing.T, mgr ctrl.Manager, r *reconciler) {
	t.Helper()
	ctx := t.Context()
	checkManagerError(t, r.watch(ctx, mgr))
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func (p *watchProvider) await(t *testing.T, c client.Client, obj client.Object, want string, matches func() bool) {
	t.Helper()
	ctx := t.Context()
	key := client.ObjectKeyFromObject(obj)
	var stableSince time.Time
	var lastCalls int
	err := wait.PollUntilContextTimeout(ctx, 25*time.Millisecond, 6*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := c.Get(ctx, key, obj); err != nil {
			return false, err
		}
		// Connector creation can leave follow-up reconciles queued for the same Gateway.
		_, calls := p.snapshot()
		if !matches() || calls != lastCalls {
			lastCalls = calls
			stableSince = time.Time{}
			return false, nil
		}
		if stableSince.IsZero() {
			stableSince = time.Now()
		}
		return time.Since(stableSince) >= 150*time.Millisecond, nil
	})
	if err != nil {
		rules, calls := p.snapshot()
		t.Fatalf("%s waiting for %s: %v (syncs %d, ingress %+v)", key, want, err, calls, rules)
	}
}

func matchesWatchedParent(parents []v1.RouteParentStatus, ref v1.ParentReference, generation int64, accepted, resolved string) bool {
	if len(parents) != 1 || parents[0].ControllerName != gateway.ControllerName || !equality.Semantic.DeepEqual(parents[0].ParentRef, ref) {
		return false
	}
	matches := func(kind, reason string) bool {
		cond := meta.FindStatusCondition(parents[0].Conditions, kind)
		want := metav1.ConditionFalse
		if reason == kind {
			want = metav1.ConditionTrue
		}
		return cond != nil && cond.Status == want && cond.ObservedGeneration == generation && cond.Reason == reason
	}
	return matches("Accepted", accepted) && matches("ResolvedRefs", resolved)
}

// Connector events can republish ingress even if the ConfigMap watch never fires.
type watchLookup struct {
	client.Client
	caMappings atomic.Uint64
}

func (c *watchLookup) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := c.Client.List(ctx, list, opts...)
	policies, ok := list.(*v1.BackendTLSPolicyList)
	if err != nil || !ok || len(policies.Items) == 0 {
		return err
	}
	selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
	if selector != nil {
		if key, found := selector.RequiresExactMatch(configMapIndex); found && key == "payments/billing" {
			c.caMappings.Add(1)
		}
	}
	return nil
}

func TestManagerWatchesWhileGatewayBlocked(t *testing.T) {
	ctx := t.Context()
	cfg := config{class: "edge", namespace: "connectors", domain: "cluster.local", image: "cloudflared:dev", protocol: "quic", replicas: 2, run: defaultRunOptions()}
	mgr, c := testManager(t, cfg)
	create := func(obj client.Object) {
		t.Helper()
		checkManagerError(t, c.Create(ctx, obj))
	}
	for _, ns := range []string{"apps", "payments", cfg.namespace} {
		create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	create(&v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: cfg.class}, Spec: v1.GatewayClassSpec{ControllerName: gateway.ControllerName}})
	createGateway := func(name string) *v1.Gateway {
		gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name}, Spec: v1.GatewaySpec{
			GatewayClassName: v1.ObjectName(cfg.class), Listeners: []v1.Listener{{Name: "http", Protocol: "HTTP", Port: 80}},
		}}
		create(gw)
		return gw
	}
	slow := createGateway("slow")
	p := &watchProvider{blockedUID: string(slow.UID), entered: make(chan struct{})}
	lookups := &watchLookup{Client: mgr.GetClient()}
	r := &reconciler{Client: lookups, reader: mgr.GetAPIReader(), provider: p, events: mgr.GetEventRecorder("cf-gateway"), config: cfg}
	startWatchManager(t, mgr, r)
	select {
	case <-p.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first Gateway never reached provider")
	}

	gw := createGateway("web")
	p.await(t, c, gw, "pending connector", func() bool {
		cond := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
		return cond != nil && cond.ObservedGeneration == gw.Generation && cond.Reason == "Pending"
	})
	backend := v1.BackendObjectReference{
		Name: "billing", Namespace: new(v1.Namespace("payments")), Port: new(v1.PortNumber(80)),
	}
	route := &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "shop"}, Spec: v1.HTTPRouteSpec{
		CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "web"}}},
		Hostnames:       []v1.Hostname{journeyHost},
		Rules: []v1.HTTPRouteRule{{
			BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{BackendObjectReference: backend}}},
		}},
	}}
	checkRoute := func(reason, upstream string) {
		t.Helper()
		p.await(t, c, route, reason+" and "+upstream, func() bool {
			rules, _ := p.snapshot()
			return matchesWatchedParent(route.Status.Parents, route.Spec.ParentRefs[0], route.Generation, "Accepted", reason) &&
				len(rules) == 1 && rules[0].Path == "" && rules[0].Hostname == string(route.Spec.Hostnames[0]) && rules[0].Service == upstream
		})
	}
	create(route)
	checkRoute("RefNotPermitted", "http_status:500")
	grant := &v1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "allow-apps"},
		Spec: v1.ReferenceGrantSpec{
			From: []v1.ReferenceGrantFrom{{Group: v1.GroupName, Kind: "HTTPRoute", Namespace: "apps"}},
			To:   []v1.ReferenceGrantTo{{Kind: "Service", Name: new(v1.ObjectName("billing"))}},
		},
	}
	unrelated := grant.DeepCopy()
	unrelated.Namespace = "unrelated"
	if got := r.gatewayRequests(ctx, unrelated); len(got) != 0 {
		t.Errorf("unrelated grant mapped to %v, want no requests", got)
	}
	if got := r.gatewayRequests(ctx, grant); len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(gw) {
		t.Errorf("payments grant mapped to %v, want only apps/web", got)
	}
	create(grant)
	checkRoute("BackendNotFound", "http_status:500")
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "billing"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	create(svc)
	upstream := "http://" + svc.Spec.ClusterIP + ":80"
	checkRoute("ResolvedRefs", upstream)
	svc.Spec.Ports[0].Port = 8080
	checkManagerError(t, c.Update(ctx, svc))
	checkRoute("BackendNotFound", "http_status:500")
	svc.Spec.Ports[0].Port = 80
	checkManagerError(t, c.Update(ctx, svc))
	checkRoute("ResolvedRefs", upstream)

	svc.Spec.Ports[0].AppProtocol = new("https")
	checkManagerError(t, c.Update(ctx, svc))
	checkRoute("ResolvedRefs", "https://"+svc.Spec.ClusterIP+":80")
	svc.Spec.Ports[0].AppProtocol = new("kubernetes.io/h2c")
	checkManagerError(t, c.Update(ctx, svc))
	checkRoute("UnsupportedProtocol", "http_status:500")
	svc.Spec.Ports[0].AppProtocol = nil
	checkManagerError(t, c.Update(ctx, svc))
	checkRoute("ResolvedRefs", upstream)

	secret := &corev1.Secret{ObjectMeta: cfg.connectorMeta(gw)}
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	secret.Data["token"] = []byte("drift")
	checkManagerError(t, c.Update(ctx, secret))
	p.await(t, c, secret, "connector Secret repair", func() bool { return string(secret.Data["token"]) == "token" })

	for _, manual := range []bool{true, false} {
		route.Annotations = map[string]string{"cf-gateway.dev/disable-dns-management": fmt.Sprint(manual)}
		checkManagerError(t, c.Update(ctx, route))
		p.await(t, c, route, "DNS annotation change", func() bool {
			rules, _ := p.snapshot()
			return len(rules) == 1 && rules[0].Service == upstream && rules[0].DisableDNS == manual
		})
	}

	_, before := p.snapshot()
	route.Status.Parents = []v1.RouteParentStatus{}
	checkManagerError(t, c.Status().Update(ctx, route))
	p.await(t, c, route, "status-only update in cache", func() bool {
		var cached v1.HTTPRoute
		return len(route.Status.Parents) == 0 && mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(route), &cached) == nil && cached.ResourceVersion == route.ResourceVersion
	})
	if _, calls := p.snapshot(); calls != before {
		t.Fatal("status-only update caused another sync")
	}
	route.Spec.Hostnames[0] = "changed.example.com"
	checkManagerError(t, c.Update(ctx, route))
	checkRoute("ResolvedRefs", upstream)
	if p.dnsPublished.Load() {
		t.Fatal("DNS published before connector availability")
	}
	initial := &appsv1.Deployment{ObjectMeta: cfg.connectorMeta(gw)}
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(initial), initial))
	initial.Status = appsv1.DeploymentStatus{ObservedGeneration: initial.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	checkManagerError(t, c.Status().Update(ctx, initial))
	p.await(t, c, gw, "DNS publication from Deployment watch", func() bool {
		return p.dnsPublished.Load() && meta.IsStatusConditionTrue(gw.Status.Conditions, "Programmed")
	})

	policy := tlsPolicyFor("payments", "billing")
	create(policy)
	checkRoute("BackendTLSPolicyInvalid", "http_status:500")
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "billing"}, Data: map[string]string{"ca.crt": newTestCA(t)}}
	beforeCA := lookups.caMappings.Load()
	create(cm)
	p.await(t, c, policy, "policy resolves cross-namespace Gateway", func() bool {
		a := policy.Status.Ancestors
		if len(a) != 1 || a[0].ControllerName != gateway.ControllerName || a[0].AncestorRef.Namespace == nil ||
			*a[0].AncestorRef.Namespace != "apps" || a[0].AncestorRef.Name != "web" {
			return false
		}
		cond := meta.FindStatusCondition(a[0].Conditions, "ResolvedRefs")
		return cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == "ResolvedRefs" && cond.ObservedGeneration == policy.Generation
	})
	unrelatedCA := cm.DeepCopy()
	unrelatedCA.Namespace = "apps"
	if got := r.configMapRequests(ctx, unrelatedCA); len(got) != 0 {
		t.Fatalf("unrelated ConfigMap mapped to %v", got)
	}
	err := mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{})
	if _, ok := errors.AsType[*cache.ErrResourceNotCached](err); !ok {
		t.Fatalf("expected no ConfigMap payload informer, got %v", err)
	}
	secure := "https://" + svc.Spec.ClusterIP + ":80"
	create(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: cfg.namespace}})
	var pods []*corev1.Pod
	next := newTestCA(t)
	for i, bundle := range []string{cm.Data["ca.crt"], cm.Data["ca.crt"] + next, next} {
		if i > 0 {
			beforeCA = lookups.caMappings.Load()
			cm.Data["ca.crt"] = bundle
			checkManagerError(t, c.Update(ctx, cm))
		}
		dep := &appsv1.Deployment{ObjectMeta: cfg.connectorMeta(gw)}
		file, key := digestName("payments/billing"), digestName(bundle)
		p.await(t, c, dep, "CA key "+key+" projected at "+file, func() bool {
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name != caVolume || v.Secret == nil {
					continue
				}
				for _, item := range v.Secret.Items {
					if item.Key == key && item.Path == file {
						return true
					}
				}
			}
			return false
		})
		if lookups.caMappings.Load() == beforeCA {
			t.Fatal("CA rollout started without a ConfigMap watch lookup")
		}
		pending := "http_status:503"
		if i == 1 {
			pending = secure
		}
		checkRoute("ResolvedRefs", pending)
		old := pods
		pods = createConnectorPods(t, c, dep, fmt.Sprintf("rollout-%d", i))
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
		checkManagerError(t, c.Status().Update(ctx, dep))
		if len(old) > 0 {
			p.await(t, c, gw, "waiting for old pods", func() bool {
				return meta.IsStatusConditionFalse(gw.Status.Conditions, "Programmed")
			})
			checkRoute("ResolvedRefs", pending)
			removeConnectorPods(t, c, old)
		}
		p.await(t, c, gw, "completion from pod watch", func() bool {
			rules, _ := p.snapshot()
			return meta.IsStatusConditionTrue(gw.Status.Conditions, "Programmed") && len(rules) == 1 && rules[0].Service == secure && rules[0].Origin["caPool"] == caDir+"/"+file
		})
	}
	removeConnectorPods(t, c, pods)
	beforeCA = lookups.caMappings.Load()
	checkManagerError(t, c.Delete(ctx, cm))
	checkRoute("BackendTLSPolicyInvalid", "http_status:500")
	if lookups.caMappings.Load() == beforeCA {
		t.Fatal("CA withdrawn without a ConfigMap watch lookup")
	}
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(policy), policy))
	policy.Spec.Options = nil
	policy.Spec.Validation = v1.BackendTLSPolicyValidation{Hostname: "service.internal", WellKnownCACertificates: new(v1.WellKnownCACertificatesSystem)}
	checkManagerError(t, c.Update(ctx, policy))
	checkRoute("ResolvedRefs", secure)
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(policy), policy))
	policy.Spec.TargetRefs[0].Name = "other"
	checkManagerError(t, c.Update(ctx, policy))
	checkRoute("ResolvedRefs", upstream)
	p.await(t, c, policy, "detached policy status", func() bool { return len(policy.Status.Ancestors) == 0 })
	policy.Spec.TargetRefs[0].Name = "billing"
	checkManagerError(t, c.Update(ctx, policy))
	checkRoute("ResolvedRefs", secure)
	checkManagerError(t, c.Delete(ctx, policy))
	checkRoute("ResolvedRefs", upstream)
	checkManagerError(t, c.Delete(ctx, grant))
	checkRoute("RefNotPermitted", "http_status:500")

	dep := &appsv1.Deployment{ObjectMeta: cfg.connectorMeta(gw)}
	checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(dep), dep))
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	checkManagerError(t, c.Status().Update(ctx, dep))
	p.await(t, c, gw, "Programmed", func() bool { return meta.IsStatusConditionTrue(gw.Status.Conditions, "Programmed") })
}

func TestManagerTCPRouteAuthorizationChanges(t *testing.T) {
	ctx := t.Context()
	cfg := config{class: "edge", namespace: "connectors", domain: "cluster.local", image: "cloudflared:dev", protocol: "quic", replicas: 2}
	mgr, c := testManager(t, cfg)
	create := func(obj client.Object) {
		t.Helper()
		checkManagerError(t, c.Create(ctx, obj))
	}
	payments := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "payments", Labels: map[string]string{"team": "payments"}}}
	create(payments)
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps"}})
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cfg.namespace}})
	create(&v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: cfg.class}, Spec: v1.GatewayClassSpec{ControllerName: gateway.ControllerName}})
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}, Spec: v1.GatewaySpec{
		GatewayClassName: v1.ObjectName(cfg.class),
		Listeners: []v1.Listener{
			{Name: "http", Protocol: "HTTP", Port: 80, Hostname: new(v1.Hostname(journeyHost))},
			{Name: "tcp", Protocol: "TCP", Port: 5432, AllowedRoutes: &v1.AllowedRoutes{Namespaces: &v1.RouteNamespaces{
				From: new(v1.NamespacesFromSelector), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "payments"}},
			}}},
		},
	}}
	create(gw)
	shop := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "shop"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	db := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "db"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 5432}}}}
	create(shop)
	create(db)
	http := &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "shop"}, Spec: v1.HTTPRouteSpec{
		CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "web", SectionName: new(v1.SectionName("http"))}}},
		Hostnames:       []v1.Hostname{journeyHost},
		Rules: []v1.HTTPRouteRule{{BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{
			BackendObjectReference: v1.BackendObjectReference{Name: "shop", Port: new(v1.PortNumber(80))},
		}}}}},
	}}
	create(http)
	tcp := &v1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "db", Annotations: map[string]string{gateway.TCPHostnameAnnotation: "db.example.com"}},
		Spec: v1.TCPRouteSpec{
			CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "web", Namespace: new(v1.Namespace("apps")), SectionName: new(v1.SectionName("tcp"))}}},
			Rules: []v1.TCPRouteRule{{BackendRefs: []v1.BackendRef{{
				BackendObjectReference: v1.BackendObjectReference{Name: "db", Port: new(v1.PortNumber(5432))},
			}}}},
		},
	}
	p := &watchProvider{}
	r := &reconciler{Client: mgr.GetClient(), reader: mgr.GetAPIReader(), provider: p, events: mgr.GetEventRecorder("cf-gateway"), config: cfg}
	startWatchManager(t, mgr, r)
	httpRule := cloudflare.Rule{Hostname: journeyHost, Service: "http://" + shop.Spec.ClusterIP + ":80"}
	httpReady := func() bool {
		return matchesWatchedParent(http.Status.Parents, http.Spec.ParentRefs[0], http.Generation, "Accepted", "ResolvedRefs")
	}
	p.await(t, c, http, "HTTP sibling", func() bool {
		rules, _ := p.snapshot()
		return httpReady() && equality.Semantic.DeepEqual(rules, []cloudflare.Rule{httpRule})
	})
	check := func(reason, hostname string) {
		t.Helper()
		want := []cloudflare.Rule{httpRule}
		var attached int32
		if hostname != "" {
			want = append(want, cloudflare.Rule{Hostname: hostname, Service: "tcp://" + db.Spec.ClusterIP + ":5432"})
			attached = 1
		}
		p.await(t, c, tcp, reason+" on "+tcp.Annotations[gateway.TCPHostnameAnnotation], func() bool {
			rules, _ := p.snapshot()
			if !matchesWatchedParent(tcp.Status.Parents, tcp.Spec.ParentRefs[0], tcp.Generation, reason, "ResolvedRefs") || !equality.Semantic.DeepEqual(rules, want) {
				return false
			}
			checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(gw), gw))
			checkManagerError(t, c.Get(ctx, client.ObjectKeyFromObject(http), http))
			counts := map[v1.SectionName]int32{}
			for _, listener := range gw.Status.Listeners {
				counts[listener.Name] = listener.AttachedRoutes
			}
			return httpReady() && maps.Equal(counts, map[v1.SectionName]int32{"http": 1, "tcp": attached})
		})
	}
	create(tcp)
	check("Accepted", "db.example.com")
	delete(payments.Labels, "team")
	checkManagerError(t, c.Update(ctx, payments))
	check("NotAllowedByListeners", "")
	payments.Labels["team"] = "payments"
	checkManagerError(t, c.Update(ctx, payments))
	check("Accepted", "db.example.com")
	tcp.Annotations[gateway.TCPHostnameAnnotation] = journeyHost
	checkManagerError(t, c.Update(ctx, tcp))
	check("UnsupportedValue", "")
	tcp.Annotations[gateway.TCPHostnameAnnotation] = "ledger.example.com"
	checkManagerError(t, c.Update(ctx, tcp))
	check("Accepted", "ledger.example.com")
	policy := tlsPolicyFor("payments", "db")
	create(policy)
	p.await(t, c, tcp, "blocked TCP backend", func() bool {
		rules, _ := p.snapshot()
		return matchesWatchedParent(tcp.Status.Parents, tcp.Spec.ParentRefs[0], tcp.Generation, "Accepted", "BackendTLSPolicyInvalid") &&
			equality.Semantic.DeepEqual(rules, []cloudflare.Rule{httpRule, {Hostname: "ledger.example.com", Service: "http_status:500"}})
	})
	checkManagerError(t, c.Delete(ctx, policy))
	check("Accepted", "ledger.example.com")
}
