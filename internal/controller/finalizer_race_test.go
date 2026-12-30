package controller

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestGatewayGoneDuringFinalizerRelease(t *testing.T) {
	j := newGatewayJourney(t)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	var gw v1.Gateway
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, &gw))
	j.requireNoError(j.r.Delete(ctx, &gw))
	_, err := j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		if err := c.Patch(ctx, obj, p, opts...); err != nil {
			return err
		}
		return apierrors.NewNotFound(schema.GroupResource{Group: v1.GroupName, Resource: "gateways"}, gw.Name)
	}})
	_, err = j.r.Reconcile(ctx, req)
	if readErr := j.r.Get(ctx, j.gatewayKey, &gw); !apierrors.IsNotFound(readErr) {
		t.Fatalf("gateway still present: %v", readErr)
	}
	if err != nil {
		t.Errorf("already removed Gateway triggered retry: %v", err)
	}
}

func TestClassFlipDuringRelease(t *testing.T) {
	j := newGatewayJourney(t)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	var gw v1.Gateway
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, &gw))
	gw.Spec.GatewayClassName = "other"
	j.requireNoError(j.r.Update(ctx, &gw))
	_, err := j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	base := j.r.Client.(client.WithWatch)
	j.r.Client = interceptor.NewClient(base, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		j.get(&gw)
		gw.Spec.GatewayClassName = "edge"
		j.requireNoError(c.Update(ctx, &gw))
		return c.Patch(ctx, obj, p, opts...)
	}})
	if _, err := j.r.Reconcile(ctx, req); err == nil {
		t.Fatal("stale release succeeded")
	}
	j.r.Client = base
	j.get(&gw)
	if gw.Annotations[classHistory] != "edge" || len(gw.Finalizers) == 0 || j.provider.deleted == "" {
		t.Fatal("release conflict lost cleanup history")
	}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	if j.provider.ensures != 2 {
		t.Fatal("retry did not restore tunnel")
	}
}

func TestClassChangeBeforePolicyClaim(t *testing.T) {
	j := newGatewayJourney(t)
	ctx := t.Context()
	j.createService("apps", "svc", "10.42.0.1")
	route := j.createHTTPRoute("svc", "/", "svc", "apps")
	policy := systemPolicy("svc")
	j.requireNoError(j.r.Create(ctx, policy))
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
		var gw v1.Gateway
		j.requireNoError(c.Get(ctx, j.gatewayKey, &gw))
		gw.Spec.GatewayClassName = "other"
		j.requireNoError(c.Update(ctx, &gw))
		return c.Patch(ctx, obj, p, opts...)
	}})
	if _, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey}); err == nil {
		t.Fatal("stale claim succeeded")
	}
	j.get(route)
	j.get(policy)
	if len(route.Status.Parents) != 1 || len(policy.Status.Ancestors) != 0 || j.provider.ensures != 0 {
		t.Fatal("stale owner wrote status or created tunnel")
	}
}

func TestMissingClassHistoryBlocksGateway(t *testing.T) {
	j := newGatewayJourney(t)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	var gw v1.Gateway
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, &gw))
	delete(gw.Annotations, classHistory)
	j.requireNoError(j.r.Update(ctx, &gw))
	before := j.connectorVersions()
	ensures := j.provider.ensures
	for _, deleting := range []bool{false, true} {
		if deleting {
			j.requireNoError(j.r.Delete(ctx, &gw))
		}
		j.get(&gw)
		version := gw.ResourceVersion
		_, err := j.r.Reconcile(ctx, req)
		if err == nil || !strings.Contains(err.Error(), classHistory) {
			t.Fatalf("deleting=%t: expected missing owner error, got %v", deleting, err)
		}
		j.get(&gw)
		if gw.ResourceVersion != version || j.connectorVersions() != before || j.provider.ensures != ensures || j.provider.deleted != "" {
			t.Fatalf("deleting=%t: reconciled Gateway without an owner", deleting)
		}
	}
}
