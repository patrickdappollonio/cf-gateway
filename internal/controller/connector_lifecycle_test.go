package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestConnectorImageUpgradePreservesRevisions(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	const revision = "deployment.kubernetes.io/revision"
	var gateways []*v1.Gateway
	for i := range 25 {
		gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: fmt.Sprintf("web-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i))}}
		gateways = append(gateways, gw)
		_, err := j.r.syncTestConnector(ctx, gw, "token", nil)
		j.requireNoError(err)
		dep := &appsv1.Deployment{ObjectMeta: j.r.config.connectorMeta(gw)}
		j.get(dep)
		dep.Annotations[revision] = fmt.Sprint(i + 1)
		j.requireNoError(j.r.Update(ctx, dep))
	}
	j.r.config.image = "cloudflared:new"
	for i, gw := range gateways {
		dep := &appsv1.Deployment{ObjectMeta: j.r.config.connectorMeta(gw)}
		var version string
		for range 2 {
			_, err := j.r.syncTestConnector(ctx, gw, "token", nil)
			j.requireNoError(err)
			j.get(dep)
			if dep.Spec.Template.Spec.Containers[0].Image != j.r.config.image || dep.Annotations[revision] != fmt.Sprint(i+1) ||
				len(dep.Spec.Selector.MatchLabels) != 1 || dep.Spec.Selector.MatchLabels[gatewayUID] != string(gw.UID) ||
				len(dep.Spec.Selector.MatchExpressions) != 0 {
				t.Fatalf("incorrect upgrade for %s: annotations %v, selector %v", gw.Name, dep.Annotations, dep.Spec.Selector)
			}
			if version != "" && dep.ResourceVersion != version {
				t.Fatalf("rewrote %s on stable sync", gw.Name)
			}
			version = dep.ResourceVersion
		}
	}
}

func TestRouteSnapshotReadFailure(t *testing.T) {
	t.Parallel()
	for _, kind := range []client.ObjectList{&corev1.NamespaceList{}, &corev1.ServiceList{}, &v1.ReferenceGrantList{}} {
		t.Run(reflect.TypeOf(kind).Elem().Name(), func(t *testing.T) {
			j := newGatewayJourney(t)
			ctx := t.Context()
			service := j.createService("apps", "web", "10.1.2.3")
			route := j.createHTTPRoute("web", "/", "web", "apps")
			j.reconcile(routeRequests(route), j.gatewayKey)
			j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
			j.checkIngress("/", "http://10.1.2.3:8080")
			j.requireNoError(j.r.Delete(ctx, service))
			j.createService("apps", "web", "10.1.2.4")
			version, ensures := route.ResourceVersion, j.provider.ensures
			base := j.r.Client.(client.WithWatch)
			failed := errors.New("transient list error")
			j.r.Client = interceptor.NewClient(base, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if reflect.TypeOf(list) == reflect.TypeOf(kind) {
					return failed
				}
				return c.List(ctx, list, opts...)
			}})
			if _, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey}); !errors.Is(err, failed) {
				t.Fatalf("unexpected reconciliation error %v", err)
			}
			j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
			if version != route.ResourceVersion || ensures != j.provider.ensures {
				t.Fatal("partial snapshot changed status or contacted provider")
			}
			j.checkIngress("/", "http://10.1.2.3:8080")
			j.r.Client = base
			j.reconcile(routeRequests(route), j.gatewayKey)
			j.checkIngress("/", "http://10.1.2.4:8080")
		})
	}
}

func TestRoutePublishedAfterConnectorReady(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.reconcile([]ctrl.Request{{NamespacedName: j.gatewayKey}}, j.gatewayKey)
	j.readyConnector()
	before := j.connectorVersions()
	j.createService("apps", "web", "10.1.2.3")
	route := j.createHTTPRoute("web", "/", "web", "apps")
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.checkIngress("/", "http://10.1.2.3:8080")
	j.requireNoError(j.r.Delete(t.Context(), route))
	j.reconcile(routeRequests(route), j.gatewayKey)
	if after := j.connectorVersions(); after != before {
		t.Errorf("route changes rewrote connector %v -> %v", before, after)
	}
	if len(j.provider.rules) != 1 || !j.checkIngress("/", "http_status:404").DisableDNS {
		t.Fatalf("unexpected ingress after route removal: %+v", j.provider.rules)
	}
}

func TestConnectorTokenMetadataConflict(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: j.r.config.namespace, Name: "cfg-1234"}}
	j.get(secret)
	delete(secret.Annotations, gatewayKey)
	j.requireNoError(j.r.Update(ctx, secret))
	before, token := secret.ResourceVersion, j.provider.token
	j.provider.token = "rotated"
	if _, err := j.r.Reconcile(ctx, req); err == nil {
		t.Fatal("missing ownership did not block changes")
	}
	j.get(secret)
	if secret.ResourceVersion != before || string(secret.Data["token"]) != token {
		t.Fatal("credential changed without ownership")
	}
	secret.Annotations = map[string]string{gatewayKey: j.gatewayKey.String()}
	j.requireNoError(j.r.Update(ctx, secret))
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	j.get(secret)
	if string(secret.Data["token"]) != j.provider.token {
		t.Fatal("credential failed to recover after ownership restored")
	}
}

func TestDetachOneRouteParentThenDeleteClass(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	j.createService("apps", "web", "10.1.2.3")
	route := j.createHTTPRoute("web", "/", "web", "apps")
	foreign := route.Status.DeepCopy()
	other := route.Spec.ParentRefs[0]
	other.Name = "prior"
	route.Status.Parents = append(route.Status.Parents, v1.RouteParentStatus{ParentRef: other, ControllerName: "cf-gateway.dev/controller"})
	j.requireNoError(j.r.Status().Update(ctx, route))
	requests := routeRequests(route)
	if len(requests) != 2 || !slices.Contains(requests, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "apps", Name: "prior"}}) {
		t.Fatalf("detached parent missing in requests %v", requests)
	}
	for _, req := range requests {
		_, err := j.r.Reconcile(ctx, req)
		j.requireNoError(err)
	}
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	class := &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: j.classKey.Name}}
	j.requireNoError(j.r.Delete(ctx, class))
	for range 2 {
		_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
		j.requireNoError(err)
	}
	j.get(route)
	if !reflect.DeepEqual(&route.Status, foreign) || j.provider.deleted != "1234" {
		t.Fatalf("unexpected parents %+v, deleted Gateway %s", route.Status.Parents, j.provider.deleted)
	}
}

func TestUnsupportedClassParameters(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	class := &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: j.classKey.Name}}
	j.get(class)
	class.Spec.ParametersRef = &v1.ParametersReference{Group: "example.org", Kind: "Settings", Name: "sample"}
	j.requireNoError(j.r.Update(ctx, class))
	for _, req := range j.r.gatewayRequests(ctx, class) {
		_, err := j.r.Reconcile(ctx, req)
		j.requireNoError(err)
	}
	j.get(class)
	checkJourneyCondition(t, class.Status.Conditions, "Accepted", metav1.ConditionFalse, "InvalidParameters", class.Generation)
	var gw v1.Gateway
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, &gw))
	checkJourneyCondition(t, gw.Status.Conditions, "Accepted", metav1.ConditionFalse, "InvalidParameters", gw.Generation)
	checkJourneyCondition(t, gw.Status.Conditions, "Programmed", metav1.ConditionFalse, "Invalid", gw.Generation)
	if j.provider.ensures != 0 {
		t.Fatal("provisioned a tunnel despite unsupported class parameters")
	}
}

func TestClassMoveClearsParentStatus(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			j := newGatewayJourney(t)
			ctx := t.Context()
			j.createService("apps", "svc", "10.42.0.1")
			route := j.createHTTPRoute("svc", "/", "svc", "apps")
			foreign := route.Status.DeepCopy()
			p := systemPolicy("svc")
			j.requireNoError(j.r.Create(ctx, p))
			var gw v1.Gateway
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, &gw))
			if !accepted {
				gw.Spec.Addresses = []v1.GatewaySpecAddress{{Value: "192.0.2.1"}}
				j.requireNoError(j.r.Update(ctx, &gw))
			}
			req := ctrl.Request{NamespacedName: j.gatewayKey}
			j.reconcile([]ctrl.Request{req}, j.gatewayKey)
			j.get(route)
			j.get(p)
			if len(route.Status.Parents) != 2 || (accepted && len(p.Status.Ancestors) != 1) {
				t.Fatal("expected managed status before move")
			}
			j.get(&gw)
			gw.Spec.GatewayClassName = "other"
			j.requireNoError(j.r.Update(ctx, &gw))
			for range 2 {
				_, err := j.r.Reconcile(ctx, req)
				j.requireNoError(err)
			}
			j.get(route)
			j.get(p)
			if !reflect.DeepEqual(&route.Status, foreign) || len(p.Status.Ancestors) != 0 {
				t.Fatalf("status after move: %+v %+v", route.Status, p.Status)
			}
			if !accepted && (j.provider.ensures != 0 || j.provider.deleted != "") {
				t.Fatal("rejected Gateway touched provider")
			}
		})
	}
}
