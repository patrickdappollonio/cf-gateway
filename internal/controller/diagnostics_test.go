package controller

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func TestReconcileDiagnostics(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	route := j.createHTTPRoute("storefront", "/sensitive", "missing", "apps")
	route.Annotations = map[string]string{"example.com/annotation": "sensitive"}
	j.requireNoError(j.r.Update(t.Context(), route))
	var logs strings.Builder
	var level slog.LevelVar
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: &level})).With("reconcileID", "test-id")
	ctx := logr.NewContextWithSlogLogger(t.Context(), logger)
	reconcile := func() string {
		logs.Reset()
		_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
		j.requireNoError(err)
		if strings.Contains(logs.String(), "sensitive") {
			t.Fatal("logged route payload")
		}
		return logs.String()
	}
	first := reconcile()
	for _, want := range []string{`"level":"WARN"`, "BackendNotFound", "apps/storefront", "HTTPRoute", journeyHost, "test-id", "Associated tunnel", j.gatewayKey.String(), "Programmed"} {
		if !strings.Contains(first, want) {
			t.Errorf("missing %q in %s", want, first)
		}
	}
	if got := reconcile(); got != "" {
		t.Errorf("resync logged %s", got)
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: j.r.config.namespace, Name: "cfg-1234"}}
	j.get(d)
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	j.requireNoError(j.r.Status().Update(ctx, d))
	if got := reconcile(); !strings.Contains(got, `"connectorReady":true`) || !strings.Contains(got, `"tunnelID":"abcd"`) || strings.Contains(got, `"level":"WARN"`) {
		t.Errorf("readiness transition logged %s", got)
	}
	level.Set(slog.LevelDebug)
	if got := reconcile(); !strings.Contains(got, "duration") || strings.Contains(got, `"level":"WARN"`) {
		t.Errorf("debug resync logged %s", got)
	}
}

func TestRouteRequestValidation(t *testing.T) {
	r := &v1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}}
	r.Spec.ParentRefs = []v1.ParentReference{{Name: "valid.gateway"}, {Name: "https://sensitive.invalid"}, {Name: "valid", Namespace: new(v1.Namespace("bad.ns"))}}
	r.Status.Parents = []v1.RouteParentStatus{{ControllerName: gateway.ControllerName, ParentRef: v1.ParentReference{Name: "bad/path"}}, {ControllerName: gateway.ControllerName, ParentRef: v1.ParentReference{Name: "edge", Namespace: new(v1.Namespace("other"))}}}
	if got := routeRequests(r); len(got) != 2 || got[0].String() != "apps/valid.gateway" || got[1].String() != "other/edge" {
		t.Fatalf("requests = %v", got)
	}
}

func TestRouteStatusDiagnostics(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)))
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	r := j.createHTTPRoute("shop", "/", "svc", "apps")
	parent := v1.RouteParentStatus{ControllerName: gateway.ControllerName, ParentRef: r.Spec.ParentRefs[0]}
	parent.ParentRef.SectionName = new(v1.SectionName("web"))
	parent.ParentRef.Port = new(v1.PortNumber(80))
	update := func(conditions ...metav1.Condition) string {
		logs.Reset()
		var desired []v1.RouteParentStatus
		if conditions != nil {
			parent.Conditions = conditions
			desired = []v1.RouteParentStatus{parent}
		}
		j.requireNoError(j.r.routeStatus(ctx, r, &r.Status.Parents, gw, desired))
		return logs.String()
	}
	accepted := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", ObservedGeneration: 1}
	refs := metav1.Condition{Type: "ResolvedRefs", Status: metav1.ConditionFalse, Reason: "BackendNotFound"}
	update(accepted, refs, metav1.Condition{Type: "PartiallyInvalid", Status: metav1.ConditionTrue, Reason: "UnsupportedValue", Message: "sensitive"})
	refs.Status, refs.Reason = metav1.ConditionTrue, "ResolvedRefs"
	got := update(accepted, refs)
	if strings.Count(got, `"sectionName":"web"`) != 2 || strings.Count(got, `"port":80`) != 2 {
		t.Errorf("missing listener details in %s", got)
	}
	if !strings.Contains(got, "ResolvedRefs") || !strings.Contains(got, "PartiallyInvalid") || strings.Contains(got, "WARN") || strings.Contains(got, "sensitive") {
		t.Errorf("recovery logs %s", got)
	}
	accepted.ObservedGeneration++
	if got := update(accepted, refs); !strings.Contains(got, `"generation":2`) {
		t.Errorf("edit logs %s", got)
	}
	if got := update(accepted, refs); got != "" {
		t.Errorf("resync logs %s", got)
	}
	if got := update(); !strings.Contains(got, "Route detached") {
		t.Errorf("detach logs %s", got)
	}
}

func TestPolicyConflictDiagnostics(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)))
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	p := systemPolicy("svc")
	j.requireNoError(j.r.Create(ctx, p))
	conflict := []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, Reason: "Conflicted", Message: "sensitive"}}
	logs.Reset()
	j.requireNoError(j.r.policyStatus(ctx, p, gw, conflict))
	if got := logs.String(); !strings.Contains(got, "WARN") || !strings.Contains(got, p.Name) || !strings.Contains(got, "Conflicted") || strings.Contains(got, "sensitive") {
		t.Errorf("conflict logs %s", got)
	}
	logs.Reset()
	conflict[0].ObservedGeneration++
	j.requireNoError(j.r.policyStatus(ctx, p, gw, conflict))
	if logs.Len() != 0 {
		t.Errorf("repeated conflict logs %s", logs.String())
	}
}

func TestRouteParentDiagnostics(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)))
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	r := j.createHTTPRoute("shop", "/", "svc", "apps")
	parent := func(name v1.SectionName, port v1.PortNumber, status metav1.ConditionStatus) v1.RouteParentStatus {
		ref := r.Spec.ParentRefs[0]
		ref.SectionName, ref.Port = &name, &port
		return v1.RouteParentStatus{ControllerName: gateway.ControllerName, ParentRef: ref,
			Conditions: []metav1.Condition{{Type: "Accepted", Status: status}}}
	}
	desired := []v1.RouteParentStatus{
		parent("web", 80, metav1.ConditionTrue),
		parent("secure", 443, metav1.ConditionFalse),
		parent("bad/input", 65536, metav1.ConditionFalse),
	}
	j.requireNoError(j.r.routeStatus(ctx, r, &r.Status.Parents, gw, desired))
	j.requireNoError(j.r.routeStatus(ctx, r, &r.Status.Parents, gw, nil))
	if strings.Contains(logs.String(), "bad/input") || strings.Contains(logs.String(), "65536") {
		t.Fatal("logged invalid parent fields")
	}
	type event struct {
		Msg, SectionName string
		Port             int
	}
	var events []event
	for line := range strings.Lines(logs.String()) {
		var e event
		j.requireNoError(json.Unmarshal([]byte(line), &e))
		events = append(events, e)
	}
	for _, want := range []event{
		{"Route accepted", "web", 80},
		{"Route condition changed", "secure", 443},
		{"Route detached", "web", 80},
		{"Route detached", "secure", 443},
	} {
		if !slices.Contains(events, want) {
			t.Errorf("missing %+v in %+v", want, events)
		}
	}
}
