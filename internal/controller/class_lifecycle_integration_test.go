//go:build integration

package controller

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

type classProvider struct {
	watchProvider
	previous *classProvider
	ensured  sync.Map
	deleted  sync.Map
}

func (p *classProvider) Ensure(ctx context.Context, uid, id string) (string, string, error) {
	released := true
	if p.previous != nil {
		_, released = p.previous.deleted.Load(uid)
	}
	p.ensured.LoadOrStore(uid, released)
	return p.watchProvider.Ensure(ctx, uid, id)
}

func (p *classProvider) Delete(_ context.Context, uid, _ string, _ []string) ([]string, error) {
	p.deleted.Store(uid, true)
	return nil, nil
}

func TestClassLifecycle(t *testing.T) {
	ctx := t.Context()
	cfg := config{class: "edge", namespace: "connectors", domain: "cluster.local", image: "cloudflared:dev", protocol: "quic", replicas: 2, run: defaultRunOptions()}
	mgr, c := testManager(t, cfg)
	create := func(t *testing.T, obj client.Object) {
		t.Helper()
		checkManagerError(t, c.Create(ctx, obj))
	}
	for _, ns := range []string{"apps", cfg.namespace, "second"} {
		create(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	for name, controller := range map[string]v1.GatewayController{"edge": gateway.ControllerName, "other": "example.org/controller", "second": gateway.ControllerName} {
		create(t, &v1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.GatewayClassSpec{ControllerName: controller}})
	}
	p := new(classProvider)
	r := &reconciler{Client: mgr.GetClient(), reader: mgr.GetAPIReader(), provider: p, events: mgr.GetEventRecorder("cf-gateway"), config: cfg}
	startWatchManager(t, mgr, r)
	nextCfg := cfg
	nextCfg.class, nextCfg.namespace = "second", "second"
	second, err := ctrl.NewManager(mgr.GetConfig(), ctrl.Options{
		Scheme: mgr.GetScheme(), Cache: nextCfg.cacheOptions(), Metrics: metrics.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: new(true)},
	})
	checkManagerError(t, err)
	nextProvider := &classProvider{previous: p}
	next := &reconciler{Client: second.GetClient(), reader: second.GetAPIReader(), provider: nextProvider, events: second.GetEventRecorder("cf-gateway"), config: nextCfg}
	startWatchManager(t, second, next)

	for _, target := range []string{"other", "second", "deleted", "invalid"} {
		t.Run(target, func(t *testing.T) {
			gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: target}, Spec: v1.GatewaySpec{
				GatewayClassName: "edge", Listeners: []v1.Listener{{Name: "http", Protocol: "HTTP", Port: 80}},
			}}
			if target == "invalid" {
				gw.Spec.Addresses = []v1.GatewaySpecAddress{{Value: "192.0.2.1"}}
			}
			create(t, gw)
			uid := string(gw.UID)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)}
			p.await(t, c, gw, "initial Gateway status", func() bool {
				cond := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
				return cond != nil && cond.ObservedGeneration == gw.Generation && (cond.Reason == "Pending" || cond.Reason == "Invalid")
			})
			if target == "invalid" {
				_, original := p.ensured.Load(uid)
				_, incoming := nextProvider.ensured.Load(uid)
				if original || incoming {
					t.Fatal("never-accepted Gateway triggered tunnel creation")
				}
				if gw.Annotations[classHistory] != "" || slices.Contains(gw.Finalizers, finalizer) || !meta.IsStatusConditionFalse(gw.Status.Conditions, "Accepted") {
					t.Fatalf("invalid Gateway acquired ownership: %+v", gw)
				}
				return
			}
			m := cfg.connectorMeta(gw)
			key := client.ObjectKey{Namespace: m.Namespace, Name: m.Name}
			d := &appsv1.Deployment{}
			checkManagerError(t, c.Get(ctx, key, d))
			d.Finalizers = append(d.Finalizers, "example.org/hold")
			checkManagerError(t, c.Update(ctx, d))
			if _, called := p.ensured.Load(uid); !called {
				t.Fatal("original installation did not ensure the tunnel")
			}
			gw.Spec.GatewayClassName = "other"
			if target == "second" {
				gw.Spec.GatewayClassName = "second"
			}
			checkManagerError(t, c.Update(ctx, gw))
			if target == "deleted" {
				checkManagerError(t, c.Delete(ctx, gw))
			}
			p.await(t, c, d, "old connector shutdown", func() bool { return !d.DeletionTimestamp.IsZero() })
			checkManagerError(t, c.Get(ctx, req.NamespacedName, gw))
			if gw.Annotations[classHistory] != "edge" || !slices.Contains(gw.Finalizers, finalizer) {
				t.Fatalf("ownership lost during cleanup: %+v", gw.ObjectMeta)
			}
			if target == "second" {
				result, err := next.Reconcile(ctx, req)
				checkManagerError(t, err)
				if result.RequeueAfter <= 0 {
					t.Fatal("new installation did not wait")
				}
				if _, called := nextProvider.ensured.Load(uid); called {
					t.Fatal("new installation ensured the tunnel during cleanup")
				}
			}
			// Envtest has no garbage collector to finish foreground deletions.
			checkManagerError(t, wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
				for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Secret{}, &policyv1.PodDisruptionBudget{}} {
					err := c.Get(ctx, key, obj)
					if apierrors.IsNotFound(err) {
						continue
					}
					if err != nil {
						return false, err
					}
					if !obj.GetDeletionTimestamp().IsZero() {
						obj.SetFinalizers(nil)
						return false, c.Update(ctx, obj)
					}
					return false, nil
				}
				err := c.Get(ctx, req.NamespacedName, gw)
				if target == "deleted" {
					return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
				}
				if err != nil {
					return false, err
				}
				if target == "second" {
					condition := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
					return gw.Annotations[classHistory] == "second" && condition != nil && condition.ObservedGeneration == gw.Generation, nil
				}
				return !slices.Contains(gw.Finalizers, finalizer), nil
			}))
			_, deleted := p.deleted.Load(uid)
			_, deletedByNext := nextProvider.deleted.Load(uid)
			if !deleted || deletedByNext {
				t.Fatal("wrong installation removed tunnel")
			}
			switch target {
			case "second":
				if released, called := nextProvider.ensured.Load(uid); !called || released != true {
					t.Fatal("expected first Ensure after original tunnel deletion")
				}
				key.Namespace = nextCfg.namespace
				checkManagerError(t, c.Get(ctx, key, &appsv1.Deployment{}))
			case "other":
				condition := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
				if gw.Annotations[classHistory] != "" || gw.Annotations[accountHistory] != "" || gw.Annotations[tunnelHistory] != "" || gw.Annotations[zoneHistory] != "" || condition == nil || condition.ObservedGeneration == gw.Generation {
					t.Fatalf("former owner retained history or wrote new status: %+v", gw)
				}
			}
		})
	}
}
