package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
)

type tunnels struct {
	uid       string
	account   string
	ensures   int
	zones     []string
	required  []string
	token     string
	rules     []cloudflare.Rule
	deleted   string
	tokenErr  error
	syncErr   error
	deleteErr error
}

func (f *tunnels) AccountID() string {
	if f.account == "" {
		return "acct"
	}
	return f.account
}

func (f *tunnels) DNSZones(rules []cloudflare.Rule) ([]string, []string) {
	for _, rule := range rules {
		if !rule.DisableDNS {
			return f.zones, f.required
		}
	}
	return f.zones, nil
}

func (f *tunnels) Ensure(context.Context, string, string) (string, string, error) {
	f.ensures++
	return "abcd", f.token, f.tokenErr
}
func (f *tunnels) PublishIngress(_ context.Context, uid, id string, rules []cloudflare.Rule) (cloudflare.DNSPlan, error) {
	wantUID := f.uid
	if wantUID == "" {
		wantUID = "1234"
	}
	if uid != wantUID || id != "abcd" {
		return nil, errors.New("wrong tunnel")
	}
	f.rules = rules
	if f.syncErr != nil {
		return nil, f.syncErr
	}
	return func(_ context.Context, history []string, _ bool) ([]string, error) {
		_, required := f.DNSZones(rules)
		retired := slices.DeleteFunc(slices.Clone(history), func(id string) bool { return slices.Contains(required, id) })
		return retired, nil
	}, nil
}
func (f *tunnels) Delete(_ context.Context, uid, _ string, _ []string) ([]string, error) {
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	f.deleted = uid
	return nil, nil
}

func TestReconcile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{scheme.AddToScheme, v1.Install} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	class := &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1.GatewayClassSpec{ControllerName: "cf-gateway.dev/controller"}}
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "gw", UID: "1234", Generation: 3}, Spec: v1.GatewaySpec{
		GatewayClassName: "edge", Listeners: []v1.Listener{{Name: "web", Protocol: "HTTP", Port: 80}},
	}}
	gw.Status.Conditions = []metav1.Condition{{Type: "other.io/Health", Status: "True"}}
	route := &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "site", Generation: 2}, Spec: v1.HTTPRouteSpec{
		CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "gw"}}},
		Hostnames:       []v1.Hostname{"www.example.com"},
		Rules: []v1.HTTPRouteRule{{BackendRefs: []v1.HTTPBackendRef{{BackendRef: v1.BackendRef{
			BackendObjectReference: v1.BackendObjectReference{Name: "web", Port: new(v1.PortNumber(80))}}}}}},
	}}
	route.Status.Parents = []v1.RouteParentStatus{{ParentRef: v1.ParentReference{Name: "gw"}, ControllerName: "other.io/controller"}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "web"},
		Spec: corev1.ServiceSpec{ClusterIP: "10.42.0.1", Ports: []corev1.ServicePort{{Port: 80, Protocol: "TCP"}}}}
	c := fake.NewClientBuilder().WithScheme(s).
		WithIndex(route, parentIndex, indexParents).WithIndex(&v1.TCPRoute{}, parentIndex, indexParents).
		WithIndex(route, serviceIndex, indexServices).WithIndex(&v1.TCPRoute{}, serviceIndex, indexServices).
		WithStatusSubresource(class, gw, route).WithObjects(class, gw, route, svc).Build()
	provider := &tunnels{token: "private"}
	r := &reconciler{Client: c, reader: c, provider: provider, events: events.NewFakeRecorder(32),
		config: config{namespace: "ctrl", release: "prod", class: "edge", image: "connector", protocol: "quic", replicas: 2, run: defaultRunOptions()}}
	reconcile := func(obj client.Object) {
		t.Helper()
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
		if err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if result.RequeueAfter <= 0 && obj == gw && provider.deleted == "" {
			t.Error("missing drift resync")
		}
	}
	get := func(obj client.Object) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
	}
	update := func(obj client.Object) {
		t.Helper()
		if err := c.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	if requests := r.serviceRequests(ctx, svc); len(requests) != 1 || requests[0].Name != "gw" {
		t.Fatalf("service requests = %v", requests)
	}
	if requests := r.serviceRequests(ctx, &corev1.Service{}); len(requests) != 0 {
		t.Fatalf("unrelated service requests = %v", requests)
	}
	class.Spec.ControllerName = "other.io/controller"
	update(class)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}); err != nil {
		t.Fatal(err)
	}
	get(gw)
	if len(gw.Finalizers) > 0 || len(provider.rules) > 0 {
		t.Fatal("foreign controller's Gateway was reconciled")
	}
	class.Spec.ControllerName = "cf-gateway.dev/controller"
	update(class)
	reconcile(class)
	get(class)
	if !meta.IsStatusConditionTrue(class.Status.Conditions, "Accepted") {
		t.Errorf("class conditions = %v", class.Status.Conditions)
	}
	gw.Spec.Addresses = []v1.GatewaySpecAddress{{Value: "192.0.2.1"}}
	update(gw)
	reconcile(gw)
	get(gw)
	checkJourneyCondition(t, gw.Status.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedAddress", gw.Generation)
	checkJourneyCondition(t, gw.Status.Conditions, "Programmed", metav1.ConditionFalse, "Invalid", gw.Generation)
	if provider.ensures != 0 || len(gw.Finalizers) != 0 {
		t.Fatal("invalid Gateway started tunnel provisioning")
	}
	gw.Spec.Addresses = nil
	update(gw)
	reconcile(gw)
	get(gw)
	get(route)
	if len(gw.Finalizers) == 0 || !meta.IsStatusConditionTrue(gw.Status.Conditions, "other.io/Health") || !meta.IsStatusConditionFalse(gw.Status.Conditions, "Programmed") {
		t.Errorf("pending gateway = %+v", gw)
	}
	if len(route.Status.Parents) != 2 || !meta.IsStatusConditionTrue(route.Status.Parents[1].Conditions, "Accepted") {
		t.Fatalf("parents = %+v", route.Status.Parents)
	}
	if len(provider.rules) != 1 || provider.rules[0].Service != "http://10.42.0.1:80" {
		t.Fatalf("rules = %+v", provider.rules)
	}
	m := metav1.ObjectMeta{Namespace: "ctrl", Name: "cfg-1234"}
	d := &appsv1.Deployment{ObjectMeta: m}
	secret := &corev1.Secret{ObjectMeta: m}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: m}
	get(d)
	get(secret)
	get(pdb)
	d.Labels["example.org/team"] = "operations"
	delete(d.Spec.Template.Labels, "app.kubernetes.io/instance")
	update(d)
	reconcile(gw)
	get(d)
	if d.Labels["example.org/team"] != "operations" {
		t.Errorf("connector update lost unrelated labels: %v", d.Labels)
	}
	if labels := d.Spec.Template.Labels; labels["app.kubernetes.io/name"] != "cloudflared" || labels["app.kubernetes.io/instance"] != "prod" {
		t.Errorf("connector pod labels = %v", labels)
	}
	if selector := d.Spec.Selector; len(selector.MatchLabels) != 1 || selector.MatchLabels[gatewayUID] != "1234" || len(selector.MatchExpressions) != 0 {
		t.Errorf("immutable connector selector changed: %+v", selector)
	}
	pod := d.Spec.Template.Spec
	ctr := pod.Containers[0]
	wantArgs := "tunnel --no-autoupdate --metrics 0.0.0.0:2000 --protocol quic " + defaultRunArgs + " --post-quantum"
	if !slices.Equal(ctr.Args, strings.Fields(wantArgs)) {
		t.Errorf("connector args = %q, want %q", ctr.Args, wantArgs)
	}
	if *pod.AutomountServiceAccountToken || !*pod.SecurityContext.RunAsNonRoot || *ctr.SecurityContext.AllowPrivilegeEscalation ||
		!*ctr.SecurityContext.ReadOnlyRootFilesystem || ctr.ReadinessProbe.HTTPGet.Path != "/ready" ||
		ctr.Ports[0].Name != "metrics" ||
		ctr.Ports[0].ContainerPort != 2000 {
		t.Errorf("unsafe or unobservable connector = %+v", pod)
	}
	if string(secret.Data["token"]) != "private" || ctr.Env[0].ValueFrom.SecretKeyRef.Name != "cfg-1234" || strings.Contains(d.String(), "private") {
		t.Error("invalid token delivery")
	}
	if *d.Spec.Replicas != 2 || pdb.Spec.MinAvailable.IntValue() != 1 {
		t.Error("wrong availability settings")
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, UpdatedReplicas: 2, AvailableReplicas: 2, ReadyReplicas: 2, Replicas: 2, TerminatingReplicas: new(int32(1))}
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	reconcile(gw)
	get(gw)
	if !meta.IsStatusConditionTrue(gw.Status.Conditions, "Programmed") || !meta.IsStatusConditionTrue(gw.Status.Listeners[0].Conditions, "Programmed") {
		t.Fatalf("ready status = %+v", gw.Status)
	}
	if len(gw.Status.Addresses) != 1 || gw.Status.Addresses[0].Value != "abcd.cfargotunnel.com" {
		t.Errorf("missing CNAME target: %+v", gw.Status.Addresses)
	}
	version := gw.ResourceVersion
	reconcile(gw)
	get(gw)
	if gw.ResourceVersion != version {
		t.Errorf("unchanged status generated a write")
	}
	provider.syncErr = errors.New("sensitive")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Error("sync failure should return a safe error")
	}
	get(gw)
	if !meta.IsStatusConditionFalse(gw.Status.Conditions, "Programmed") || len(gw.Status.Addresses) != 0 {
		t.Errorf("failed sync retained programming: %+v", gw.Status)
	}
	provider.syncErr = nil

	gw.Status.Addresses = nil
	if err := c.Status().Update(ctx, gw); err != nil {
		t.Fatal(err)
	}
	provider.token, provider.tokenErr = "", errors.New("sensitive")
	gw.Spec.Listeners[0].Port = 81
	update(gw)
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}); err == nil {
		t.Fatal("expected token failure")
	}
	get(gw)
	p := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
	if len(provider.rules) != 0 || p == nil || p.Status != metav1.ConditionFalse || p.Reason != "Invalid" ||
		p.Message != "Configuration is not accepted. Reconciliation error: failed to obtain cloudflared connector token" {
		t.Errorf("token failure after withdrawal: rules = %v, condition = %+v", provider.rules, p)
	}
	provider.token, provider.tokenErr = "rejected", nil
	provider.syncErr = errors.New("sensitive")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}); err == nil {
		t.Fatal("expected withdrawal failure")
	}
	get(gw)
	failed := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
	if !meta.IsStatusConditionFalse(gw.Status.Conditions, "Accepted") || failed == nil || failed.Status != metav1.ConditionFalse || failed.Reason != "Invalid" ||
		!strings.Contains(failed.Message, "Configuration is not accepted. Reconciliation error: failed to synchronize") || strings.Contains(failed.Message, "sensitive") {
		t.Errorf("withdrawal failure conditions = %+v", gw.Status.Conditions)
	}
	provider.syncErr = nil
	reconcile(gw)
	get(gw)
	if p := meta.FindStatusCondition(gw.Status.Conditions, "Programmed"); p == nil || p.Message != "Configuration is not accepted" {
		t.Errorf("withdrawal recovery condition = %+v", p)
	}
	if len(provider.rules) > 0 || len(gw.Status.Addresses) != 0 || !meta.IsStatusConditionFalse(gw.Status.Conditions, "Accepted") {
		t.Error("invalid listener retained routes after address status loss")
	}
	get(secret)
	if string(secret.Data["token"]) != "private" {
		t.Error("rejected Gateway replaced connector credentials")
	}
	provider.token = "private"
	gw.Spec.Listeners[0].Port = 80
	update(gw)
	reconcile(gw)
	get(route)
	if len(provider.rules) == 0 {
		t.Fatal("valid listener did not restore routes")
	}

	oldTemplate := d.Spec.Template
	provider.token = "rotated"
	reconcile(gw)
	get(d)
	get(secret)
	if string(secret.Data["token"]) != "rotated" || oldTemplate.String() == d.Spec.Template.String() {
		t.Error("rotation did not roll deployment")
	}
	route.Spec.ParentRefs = nil
	update(route)
	provider.token, provider.tokenErr = "", errors.New("sensitive")
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Error("token failure should return a safe error")
	}
	get(secret)
	if string(secret.Data["token"]) != "rotated" {
		t.Error("token failure replaced the connector credentials")
	}
	get(route)
	if len(route.Status.Parents) != 1 || route.Status.Parents[0].ControllerName != "other.io/controller" || len(provider.rules) != 0 {
		t.Errorf("detached parent status = %+v, rules = %v", route.Status, provider.rules)
	}
	get(gw)
	gw.Status.Listeners[0].Conditions = append(gw.Status.Listeners[0].Conditions, metav1.Condition{Type: "other.io/Health", Status: "True"})
	if err := c.Status().Update(ctx, gw); err != nil {
		t.Fatal(err)
	}
	gw.Generation++
	gw.Spec.Listeners[0].AllowedRoutes = &v1.AllowedRoutes{Kinds: []v1.RouteGroupKind{{Kind: "TCPRoute"}}}
	update(gw)
	if err := c.Delete(ctx, class); err != nil {
		t.Fatal(err)
	}
	statusErr := errors.New("status write rejected")
	rejectStatus := interceptor.NewClient(c, interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
		return statusErr
	}})
	r.Client = rejectStatus
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, statusErr) {
		t.Fatalf("expected status error, got %v", err)
	}
	if provider.deleted != "" {
		t.Fatal("tunnel deleted before observing Deployment removal")
	}
	provider.deleteErr = errors.New("busy")
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, statusErr) || !strings.Contains(err.Error(), "failed to remove Cloudflare") {
		t.Fatalf("expected status and cleanup errors, got %v", err)
	}
	get(gw)
	if len(gw.Finalizers) == 0 {
		t.Fatal("released finalizer after cleanup failure")
	}
	provider.deleteErr = nil
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, statusErr) {
		t.Fatalf("expected status error, got %v", err)
	}
	if provider.deleted != "1234" {
		t.Error("status errors prevented tunnel cleanup")
	}
	r.Client = c
	reconcile(gw)
	get(gw)
	if _, present := gw.Annotations["cf-gateway.dev/tunnel-id"]; present {
		t.Error("retired Gateway retained tunnel ID")
	}
	if len(gw.Finalizers) != 0 || provider.deleted != "1234" {
		t.Errorf("cleanup finalizers = %v, tunnel = %q", gw.Finalizers, provider.deleted)
	}
	if len(gw.Status.Listeners) != 1 || gw.Status.Listeners[0].Name != "web" {
		t.Fatalf("retirement lost the listener: %+v", gw.Status)
	}
	for _, conditions := range [][]metav1.Condition{gw.Status.Conditions, gw.Status.Listeners[0].Conditions} {
		if !meta.IsStatusConditionTrue(conditions, "other.io/Health") {
			t.Errorf("retirement lost a foreign condition: %+v", conditions)
		}
		for _, name := range []string{"Accepted", "Programmed", "ResolvedRefs"} {
			if cond := meta.FindStatusCondition(conditions, name); cond == nil || cond.Status != metav1.ConditionFalse || cond.ObservedGeneration != gw.Generation {
				t.Errorf("retirement left stale %s: %+v", name, conditions)
			}
		}
	}
	gw.Finalizers = []string{finalizer}
	gw.Annotations = map[string]string{historyKey: "[]", accountHistory: r.accountHash(), classHistory: r.config.class}
	update(gw)
	if err := c.Delete(ctx, gw); err != nil {
		t.Fatal(err)
	}
	route.Status.Parents = append(route.Status.Parents, v1.RouteParentStatus{ControllerName: "cf-gateway.dev/controller", ParentRef: v1.ParentReference{Name: "gw"}})
	if err := c.Status().Update(ctx, route); err != nil {
		t.Fatal(err)
	}
	r.Client = rejectStatus
	provider.deleted = ""
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, statusErr) {
		t.Fatalf("expected route status error, got %v", err)
	}
	if err := c.Get(ctx, req.NamespacedName, gw); !apierrors.IsNotFound(err) || provider.deleted != "1234" {
		t.Fatalf("route status error blocked deletion: gateway read=%v, deleted=%q", err, provider.deleted)
	}
	r.Client = c
	reconcile(gw)
	get(route)
	if len(route.Status.Parents) != 1 || route.Status.Parents[0].ControllerName != "other.io/controller" {
		t.Error("orphaned parent remains")
	}
	for _, obj := range []client.Object{d, secret, pdb} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("Get(%T) error = %v, want NotFound", obj, err)
		}
	}
}

const defaultRunArgs = "--edge-ip-version 4 --grace-period 30s --loglevel info --retries 5 run"

func TestRunOptions(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../charts/cf-gateway/tests/run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct{ Valid, Invalid []json.RawMessage }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, input := range cases.Valid {
		if _, err := parseRunOptions(string(input)); err != nil {
			t.Errorf("rejected %s: %v", input, err)
		}
	}
	for _, input := range cases.Invalid {
		if _, err := parseRunOptions(string(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for _, tc := range []struct{ raw, reason string }{
		{`{"private":`, "byte"},
		{`{"private":"secret"}`, "unknown"},
		{`{"postQuantum":true,"postQuantum":false}`, "duplicate postQuantum"},
		{`{"tags":{"private":"secret","private":"other"}}`, "duplicate tags"},
		{`{"retries":256}`, "retries"},
		{`{"POSTQUANTUM":"secret","retries":257}`, "unknown"},
		{`[]`, "JSON object"},
		{`{"postQuantum":null}`, "postQuantum"},
		{`{"postQuantum":"secret"}`, "postQuantum"},
		{`{"tags":{"private":12345}}`, "tags"},
	} {
		_, err := parseRunOptions(tc.raw)
		if err == nil || !strings.Contains(err.Error(), "CLOUDFLARED_RUN") || !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("expected %q error, got %v", tc.reason, err)
			continue
		}
		for _, sensitive := range []string{"private", "secret", "12345", "256", "257", "POSTQUANTUM"} {
			if strings.Contains(err.Error(), sensitive) {
				t.Errorf("unredacted %q error", tc.reason)
			}
		}
	}
}

func TestConfig(t *testing.T) {
	for k, v := range map[string]string{
		"POD_NAMESPACE": "ctrl",
		"CF_API_TOKEN":  "private",
		"CF_ACCOUNT_ID": "abc",
		"CF_ZONES":      "{}", "GATEWAY_CLASS": "edge", "CLUSTER_DOMAIN": "cluster.local",
		"CLOUDFLARED_IMAGE":    "cloudflare/cloudflared:2026.12.2",
		"CLOUDFLARED_PROTOCOL": "auto",
		"CLOUDFLARED_RUN":      "",
		"CLOUDFLARED_REPLICAS": "2", "RELEASE_NAME": "prod",
		"CLOUDFLARED_POD_SPEC": `{"nodeSelector":{"role":"edge"},"containers":[{"name":"cloudflared","resources":{"requests":{"cpu":"10m"}}}]}`,
	} {
		t.Setenv(k, v)
	}
	cfg, _, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.release != "prod" || cfg.pod.NodeSelector["role"] != "edge" || cfg.pod.Containers[0].Resources.Requests.Cpu().MilliValue() != 10 {
		t.Errorf("wrong settings = %+v", cfg)
	}
	t.Run("service links and node spread", func(t *testing.T) {
		t.Setenv("CF_GATEWAY_METRICS_PORT", "tcp://10.0.0.2:8080")
		t.Setenv("CLOUDFLARED_POD_SPEC", `{"topologySpreadConstraints":[{
			"maxSkew":1,"topologyKey":"kubernetes.io/hostname","whenUnsatisfiable":"ScheduleAnyway",
			"labelSelector":{"matchLabels":{"app.kubernetes.io/instance":"prod"}}
		}]}`)
		cfg, _, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		pod := cfg.connectorPod("cfg-1234")
		if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
			t.Fatal("connector allows injected service environment variables")
		}
		if pod.Containers[0].Ports[0].ContainerPort != 2000 || !slices.Contains(pod.Containers[0].Args, "0.0.0.0:2000") {
			t.Fatalf("service environment changed connector metrics: %+v", pod.Containers[0])
		}
		spread := pod.TopologySpreadConstraints
		if len(spread) != 1 || spread[0].TopologyKey != "kubernetes.io/hostname" ||
			spread[0].MaxSkew != 1 || spread[0].WhenUnsatisfiable != corev1.ScheduleAnyway ||
			spread[0].LabelSelector == nil || spread[0].LabelSelector.MatchLabels["app.kubernetes.io/instance"] != cfg.release {
			t.Fatalf("connector topology spread = %+v", spread)
		}
	})
	const prefix = "tunnel --no-autoupdate --metrics 0.0.0.0:2000 --protocol "
	for _, tc := range []struct{ name, protocol, raw, want string }{
		{"unset", "auto", "", defaultRunArgs + " --post-quantum"},
		{"empty", "auto", "", defaultRunArgs + " --post-quantum"},
		{"partial", "auto", `{"dnsResolverAddrs":["1.1.1.1:53"]}`, defaultRunArgs + " --post-quantum --dns-resolver-addrs 1.1.1.1:53"},
		{"auto strict", "auto", `{"postQuantum":true}`, defaultRunArgs + " --post-quantum"},
		{"auto fallback", "auto", `{"postQuantum":false}`, defaultRunArgs},
		{"quic strict", "quic", `{"postQuantum":true}`, defaultRunArgs + " --post-quantum"},
		{"quic fallback", "quic", `{"postQuantum":false}`, defaultRunArgs},
		{"http2 strict", "http2", `{"postQuantum":true}`, defaultRunArgs + " --post-quantum"},
		{"http2 fallback", "http2", `{"postQuantum":false}`, defaultRunArgs},
		{"custom", "auto", `{"postQuantum":true,"edgeIPVersion":"auto","region":"us","gracePeriod":"1m5s","retries":0,
			"logLevel":"warn","logOutput":"json","tags":{"team":"edge-1","app.name":"my_api"},
			"dnsResolverAddrs":["[::1]:53","192.0.2.1:5353"]}`,
			"--edge-ip-version auto --region us --grace-period 1m5s --loglevel warn --output json --retries 0 " +
				"--tag app.name=my_api --tag team=edge-1 run --post-quantum " +
				"--dns-resolver-addrs [::1]:53 --dns-resolver-addrs 192.0.2.1:5353"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLOUDFLARED_PROTOCOL", tc.protocol)
			t.Setenv("CLOUDFLARED_RUN", tc.raw)
			if tc.name == "unset" {
				if err := os.Unsetenv("CLOUDFLARED_RUN"); err != nil {
					t.Fatal(err)
				}
			}
			cfg, _, err := loadConfig()
			if err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().Build()
			r := reconciler{Client: c, reader: c, config: cfg}
			gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
			if _, err := r.syncTestConnector(t.Context(), gw, "private", nil); err != nil {
				t.Fatal(err)
			}
			var d appsv1.Deployment
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: "ctrl", Name: "cfg-1234"}, &d); err != nil {
				t.Fatal(err)
			}
			container := d.Spec.Template.Spec.Containers[0]
			want := prefix + tc.protocol + " " + tc.want
			if !slices.Equal(container.Args, strings.Fields(want)) {
				t.Errorf("args = %q, want %q", container.Args, want)
			}
			if len(container.Env) != 1 || container.Env[0].Name != "TUNNEL_TOKEN" || container.Env[0].ValueFrom == nil {
				t.Fatal("expected TUNNEL_TOKEN with valueFrom")
			}
			if ref := container.Env[0].ValueFrom.SecretKeyRef; ref == nil || ref.Name != "cfg-1234" || ref.Key != "token" {
				t.Error("expected tunnel token from connector Secret")
			}
		})
	}
	for _, policy := range []corev1.PullPolicy{"", corev1.PullAlways, corev1.PullNever, corev1.PullIfNotPresent} {
		t.Run("pull policy "+string(policy), func(t *testing.T) {
			t.Setenv("CLOUDFLARED_POD_SPEC", fmt.Sprintf(`{"containers":[{"name":"cloudflared","imagePullPolicy":%q}]}`, policy))
			cfg, _, err := loadConfig()
			if err != nil || cfg.pod.Containers[0].ImagePullPolicy != policy {
				t.Fatalf("policy %q: containers = %+v, error = %v", policy, cfg.pod.Containers, err)
			}
		})
	}
	for _, tc := range []struct{ key, value string }{
		{"POD_NAMESPACE", ""},
		{"GATEWAY_CLASS", "INVALID"},
		{"CF_ZONES", "null"},
		{"CF_API_TOKEN", ""},
		{"CF_API_TOKEN", "line1\nline2"},
		{"CLUSTER_DOMAIN", "bad domain"},
		{"CLUSTER_DOMAIN", "192.0.2.1"},
		{"CLUSTER_DOMAIN", strings.Repeat("a", 64) + ".local"},
		{"CLOUDFLARED_POD_SPEC", `{"containers":[{"name":"cloudflared","imagePullPolicy":"IfNotPresentt"}]}`},
		{"RELEASE_NAME", ""},
		{"RELEASE_NAME", "not valid"},
		{"CLOUDFLARED_POD_SPEC", `{"metadata":{"labels":{"app.kubernetes.io/instance":"other"}}}`},
		{"CLOUDFLARED_REPLICAS", "0"},
		{"CLOUDFLARED_RUN", `{`},
		{"CLOUDFLARED_RUN", `[]`},
		{"CLOUDFLARED_RUN", `null`},
		{"CLOUDFLARED_RUN", `{} {}`},
		{"CLOUDFLARED_RUN", `{"postQuantum":null}`},
		{"CLOUDFLARED_RUN", `{"postQuantum":"false"}`},
		{"CLOUDFLARED_RUN", `{"postQuantum":true,"postQuantum":false}`},
		{"CLOUDFLARED_RUN", `{"PostQuantum":false}`},
		{"CLOUDFLARED_RUN", `{"extraArgs":["--token","private"]}`},
		{"CLOUDFLARED_RUN", `{"edgeIPVersion":4}`},
		{"CLOUDFLARED_RUN", `{"edgeIPVersion":"5"}`},
		{"CLOUDFLARED_RUN", `{"region":"eu"}`},
		{"CLOUDFLARED_RUN", `{"gracePeriod":"0s"}`},
		{"CLOUDFLARED_RUN", `{"gracePeriod":"1d"}`},
		{"CLOUDFLARED_RUN", `{"retries":null}`},
		{"CLOUDFLARED_RUN", `{"retries":-1}`},
		{"CLOUDFLARED_RUN", `{"retries":256}`},
		{"CLOUDFLARED_RUN", `{"retries":1.5}`},
		{"CLOUDFLARED_RUN", `{"logLevel":"trace"}`},
		{"CLOUDFLARED_RUN", `{"logOutput":"file"}`},
		{"CLOUDFLARED_RUN", `{"dnsResolverAddrs":["localhost:53"]}`},
		{"CLOUDFLARED_RUN", `{"dnsResolverAddrs":["1.1.1.1:0"]}`},
		{"CLOUDFLARED_RUN", `{"dnsResolverAddrs":["[::1%$(TUNNEL_TOKEN)]:53"]}`},
		{"CLOUDFLARED_RUN", `{"tags":{"env":"$(TUNNEL_TOKEN)"}}`},
		{"CLOUDFLARED_RUN", `{"tags":{"a,b":"v"}}`},
		{"CLOUDFLARED_RUN", `{"tags":{"k":"a=b"}}`},
		{"CLOUDFLARED_RUN", `{"tags":{"a b":"v"}}`},
		{"CLOUDFLARED_RUN", `{"tags":{"k":1}}`},
		{"CLOUDFLARED_PROTOCOL", "tcp"},
		{"CLOUDFLARED_IMAGE", ""},
		{"CLOUDFLARED_POD_SPEC", `{"hostNetwork":true}`},
		{"CLOUDFLARED_POD_SPEC", `{"containers":[{"name":"cloudflared","command":["alien"]}],"containers":[{"name":"cloudflared"}]}`},
		{"CLOUDFLARED_POD_SPEC", `{"containers":[{"name":"sidecar"}]}`},
		{"CLOUDFLARED_POD_SPEC", `{"containers":[{"name":"cloudflared","securityContext":{"privileged":true}}]}`},
		{"CLOUDFLARED_POD_SPEC", `{"volumes":[{"name":"secret","secret":{"secretName":"cf-api"}}]}`},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, _, err := loadConfig(); err == nil {
				t.Errorf("accepted %s=%q", tc.key, tc.value)
			}
		})
	}
}

func TestConnectorCollision(t *testing.T) {
	t.Parallel()
	m := metav1.ObjectMeta{Namespace: "ctrl", Name: "cfg-1234"}
	for _, obj := range []client.Object{&corev1.Secret{ObjectMeta: m}, &appsv1.Deployment{ObjectMeta: m}, &policyv1.PodDisruptionBudget{ObjectMeta: m}} {
		t.Run(fmt.Sprintf("%T", obj), func(t *testing.T) {
			ctx := t.Context()
			c := fake.NewClientBuilder().WithObjects(obj).Build()
			r := reconciler{Client: c, reader: c, config: config{namespace: "ctrl", replicas: 1}}
			gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
			if _, err := r.syncTestConnector(ctx, gw, "token", nil); err == nil {
				t.Fatal("foreign resource accepted")
			}
			if _, ok := obj.(*corev1.Secret); !ok {
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &corev1.Secret{}); !apierrors.IsNotFound(err) {
					t.Errorf("Secret created despite foreign %T", obj)
				}
			}
			if done, err := r.stopConnector(ctx, gw); err != nil || !done {
				t.Fatalf("foreign resource blocked cleanup: done=%t err=%v", done, err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatalf("foreign %T unavailable: %v", obj, err)
			}
			if len(obj.GetLabels()) != 0 {
				t.Fatalf("foreign %T modified", obj)
			}
		})
	}
}

func TestAccountSwitchWithoutDNS(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	_, err := j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	const key = "cf-gateway.dev/account-sha256"
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte("acct")))
	check := func() *v1.Gateway {
		t.Helper()
		gw := &v1.Gateway{}
		j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
		if gw.Annotations[key] != fingerprint || gw.Annotations[historyKey] != "[]" || len(gw.Finalizers) != 1 {
			t.Fatalf("missing ownership: %+v", gw.ObjectMeta)
		}
		return gw
	}
	j.provider.account = "other"
	blocked := func() {
		t.Helper()
		_, err := j.r.Reconcile(ctx, req)
		if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "other") || j.provider.ensures != 1 || j.provider.deleted != "" {
			t.Fatalf("account switch: err=%v ensures=%d deleted=%q", err, j.provider.ensures, j.provider.deleted)
		}
	}
	blocked()
	gw := check()
	delete(gw.Annotations, key)
	j.requireNoError(j.r.Update(ctx, gw))
	blocked()
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	gw.Annotations[key] = fingerprint
	j.requireNoError(j.r.Update(ctx, gw))
	j.requireNoError(j.r.Delete(ctx, gw))
	_, err = j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	blocked()
	check()
	j.provider.account = "acct"
	_, err = j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	if j.provider.deleted != "1234" || !apierrors.IsNotFound(j.r.Get(ctx, j.gatewayKey, gw)) {
		t.Fatal("cleanup did not recover")
	}
}

func TestWatchListErrors(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return apierrors.NewUnauthorized("sensitive")
	}})
	var logs strings.Builder
	ctx := logr.NewContext(t.Context(), funcr.New(func(_, args string) { logs.WriteString(args) }, funcr.Options{}))
	j.r.serviceRequests(ctx, &corev1.Service{})
	if strings.Contains(logs.String(), "sensitive") || strings.Count(logs.String(), "Unauthorized") != 2 {
		t.Fatalf("unsafe or incomplete logs: %s", logs.String())
	}
}

func TestConnectorDiagnostics(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"ownership conflict", "terminating", "unexpected Secret type"} {
		t.Run(reason, func(t *testing.T) {
			j := newGatewayJourney(t)
			ctx := t.Context()
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			secret := &corev1.Secret{ObjectMeta: j.r.config.connectorMeta(gw), Type: corev1.SecretTypeOpaque}
			switch reason {
			case "ownership conflict":
				secret.Labels = nil
			case "terminating":
				secret.Finalizers = []string{"example.org/hold"}
			case "unexpected Secret type":
				secret.Type = "sensitive"
			}
			j.requireNoError(j.r.Create(ctx, secret))
			if reason == "terminating" {
				j.requireNoError(j.r.Delete(ctx, secret))
			}
			_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			p := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
			if err == nil || p == nil || len(j.recorder.Events) == 0 {
				t.Fatalf("missing diagnostic: err=%v condition=%+v", err, p)
			}
			for _, message := range []string{err.Error(), p.Message, <-j.recorder.Events} {
				if !strings.Contains(message, "Secret connectors/cfg-1234") || !strings.Contains(message, reason) || strings.Contains(message, "sensitive") {
					t.Errorf("unsafe or missing diagnostic: %q", message)
				}
			}
		})
	}
}

func TestConnectorCleanup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		obj  client.Object
		keep string
	}{
		{"held Secret", &corev1.Secret{}, ""},
		{"held budget", &policyv1.PodDisruptionBudget{}, ""},
		{"UID only", &corev1.Secret{}, gatewayUID},
		{"annotation only", &corev1.Secret{}, gatewayKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := newGatewayJourney(t)
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: j.gatewayKey}
			j.reconcile([]ctrl.Request{req}, j.gatewayKey)
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			key := client.ObjectKey{Namespace: "connectors", Name: "cfg-1234"}
			obj := tc.obj
			j.requireNoError(j.r.Get(ctx, key, obj))
			switch tc.keep {
			case gatewayUID:
				obj.SetAnnotations(nil)
			case gatewayKey:
				obj.SetLabels(nil)
			default:
				obj.SetFinalizers([]string{"example.org/hold"})
			}
			j.requireNoError(j.r.Update(ctx, obj))
			j.requireNoError(j.r.Delete(ctx, gw))
			j.reconcile([]ctrl.Request{req}, j.gatewayKey)
			result, err := j.r.Reconcile(ctx, req)
			if tc.keep == "" {
				if err != nil || result.RequeueAfter <= 0 {
					t.Fatalf("pending cleanup = %+v, %v", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "Secret connectors/cfg-1234") || len(j.recorder.Events) == 0 || !strings.Contains(<-j.recorder.Events, "CleanupFailed") {
				t.Fatalf("missing ownership warning: %v", err)
			}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			j.requireNoError(j.r.Get(ctx, key, obj))
			if len(gw.Finalizers) == 0 || j.provider.deleted != "" {
				t.Fatal("cleanup completed prematurely")
			}
			if tc.keep == "" {
				if obj.GetDeletionTimestamp().IsZero() {
					t.Fatal("connector deletion never started")
				}
				obj.SetFinalizers(nil)
			} else {
				if !obj.GetDeletionTimestamp().IsZero() {
					t.Fatal("deleted connector with ambiguous ownership")
				}
				m := j.r.config.connectorMeta(gw)
				obj.SetLabels(m.Labels)
				obj.SetAnnotations(m.Annotations)
			}
			j.requireNoError(j.r.Update(ctx, obj))
			for range 3 {
				_, err = j.r.Reconcile(ctx, req)
				j.requireNoError(err)
				if j.provider.deleted != "" {
					break
				}
			}
			if j.provider.deleted != "1234" || !apierrors.IsNotFound(j.r.Get(ctx, key, obj)) || !apierrors.IsNotFound(j.r.Get(ctx, j.gatewayKey, gw)) {
				t.Fatal("cleanup did not recover")
			}
		})
	}
}

func TestGatewayPostQuantum(t *testing.T) {
	t.Parallel()
	const key = "cf-gateway.dev/require-post-quantum"
	j := newGatewayJourney(t)
	j.r.config.run.PostQuantum = false
	public := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "apps"}}
	j.get(public)
	other := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "apps", UID: "5678"}, Spec: public.Spec}
	j.requireNoError(j.r.Create(t.Context(), other))
	j.createService("apps", "shop", "10.42.0.10")
	route := j.createHTTPRoute("shop", "/", "shop", "apps")
	route.Spec.ParentRefs = append(route.Spec.ParentRefs, v1.ParentReference{Name: "other"})
	route.Annotations = map[string]string{key: "true"}
	j.requireNoError(j.r.Update(t.Context(), route))

	check := func(gw *v1.Gateway, strict bool) {
		t.Helper()
		k := client.ObjectKeyFromObject(gw)
		j.provider.uid = string(gw.UID)
		j.reconcile([]ctrl.Request{{NamespacedName: k}}, k)
		j.get(gw)
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: "cfg-" + string(gw.UID)}}
		j.get(d)
		args := d.Spec.Template.Spec.Containers[0].Args
		if slices.Contains(args, "--post-quantum") != strict {
			t.Errorf("%s: want strict=%t, args=%q", k, strict, args)
		}
	}
	checkGuard := func(reason string) {
		t.Helper()
		j.get(route)
		seen := map[v1.ObjectName]bool{}
		for _, p := range route.Status.Parents {
			seen[p.ParentRef.Name] = true
			switch p.ParentRef.Name {
			case "public":
				status := metav1.ConditionFalse
				if reason == "Accepted" {
					status = metav1.ConditionTrue
				}
				checkJourneyCondition(t, p.Conditions, "Accepted", status, reason, route.Generation)
			case "other":
				checkJourneyCondition(t, p.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedValue", route.Generation)
			}
		}
		if !seen["public"] || other.Annotations[tunnelHistory] != "" && !seen["other"] {
			t.Fatalf("missing route parents: %v", seen)
		}
	}
	set := func(value string, strict bool) {
		t.Helper()
		public.Annotations[key] = value
		j.requireNoError(j.r.Update(t.Context(), public))
		check(public, strict)
		if value == "true" || value == "false" {
			checkJourneyCondition(t, public.Status.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", public.Generation)
		}
	}
	check(public, false)
	checkGuard("UnsupportedValue")
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: "old", Labels: map[string]string{gatewayUID: string(public.UID)}}, Spec: j.r.config.connectorPod("old")}
	j.requireNoError(j.r.Create(t.Context(), old))
	set("true", true)
	check(public, true)
	checkGuard("Pending")
	if !j.checkIngress("/", "http_status:404").DisableDNS {
		t.Fatal("pending route requested DNS")
	}
	j.requireNoError(j.r.Delete(t.Context(), old))
	check(public, true)
	j.checkIngress("/", "http://10.42.0.10:8080")
	check(other, false)
	checkGuard("Accepted")
	for _, invalid := range []string{"private-value", ""} {
		set(invalid, true)
		accepted := meta.FindStatusCondition(public.Status.Conditions, "Accepted")
		if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.Reason != "InvalidParameters" ||
			!strings.Contains(accepted.Message, key) || strings.Contains(accepted.Message, "private-value") {
			t.Fatalf("invalid annotation: %+v", accepted)
		}
	}
	set("false", false)
	set("true", true)
	delete(public.Annotations, key)
	j.requireNoError(j.r.Update(t.Context(), public))
	check(public, false)
	checkGuard("UnsupportedValue")
	j.r.config.run.PostQuantum = true
	set("false", true)
	check(public, true)
	checkGuard("Accepted")
	set("true", true)

	j.createHTTPRoute("other", "/other", "shop", "apps")
	j.r.config.image = "cloudflared:next"
	failed := errors.New("pod list failed")
	j.r.reader = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return failed
			}
			return c.List(ctx, list, opts...)
		},
	})
	if _, err := j.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: j.gatewayKey}); !errors.Is(err, failed) {
		t.Fatalf("connector observation error = %v", err)
	}
	checkGuard("Pending")
	j.checkIngress("/", "http_status:404")
	j.checkIngress("/other", "http://10.42.0.10:8080")
	deployment := &appsv1.Deployment{ObjectMeta: j.r.config.connectorMeta(public)}
	j.get(deployment)
	if deployment.Spec.Template.Spec.Containers[0].Image != j.r.config.image {
		t.Fatal("pending route blocked connector update")
	}
}

func TestStrictTCPRouteWaitsForOldReplicaSet(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "public", Namespace: "apps"}}
	j.get(gw)
	gw.Spec.Listeners = []v1.Listener{{Name: "tcp", Protocol: v1.TCPProtocolType, Port: 8080}}
	j.requireNoError(j.r.Update(ctx, gw))
	j.createService("apps", "db", "10.42.0.10")
	route := &v1.TCPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "db", Generation: 1, Annotations: map[string]string{
			"cf-gateway.dev/hostname":             journeyHost,
			"cf-gateway.dev/require-post-quantum": "true",
		}},
		Spec: v1.TCPRouteSpec{
			CommonRouteSpec: v1.CommonRouteSpec{ParentRefs: []v1.ParentReference{{Name: "public"}}},
			Rules: []v1.TCPRouteRule{{BackendRefs: []v1.BackendRef{{
				BackendObjectReference: v1.BackendObjectReference{Name: "db", Port: new(v1.PortNumber(8080))},
			}}}},
		},
	}
	j.requireNoError(j.r.Create(ctx, route))

	previous := j.r.config
	previous.run.PostQuantum = false
	old := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: "old", Labels: map[string]string{gatewayUID: string(gw.UID)}},
		Spec:       appsv1.ReplicaSetSpec{Replicas: new(int32(1)), Template: corev1.PodTemplateSpec{Spec: previous.connectorPod("old")}},
	}
	j.requireNoError(j.r.Create(ctx, old))
	check := func(attached int32) {
		t.Helper()
		j.reconcile([]ctrl.Request{{NamespacedName: j.gatewayKey}}, j.gatewayKey)
		j.get(gw)
		if len(gw.Status.Listeners) != 1 || gw.Status.Listeners[0].AttachedRoutes != attached {
			t.Fatalf("want %d attached TCP routes, got listeners %+v", attached, gw.Status.Listeners)
		}
	}
	check(0)
	if slices.ContainsFunc(j.provider.rules, func(rule cloudflare.Rule) bool { return rule.Hostname == journeyHost }) {
		t.Fatal("published TCP route while the old ReplicaSet could still start connectors")
	}
	old.Spec.Replicas = new(int32(0))
	j.requireNoError(j.r.Update(ctx, old))
	check(1)
	j.checkIngress("", "tcp://10.42.0.10:8080")
}
