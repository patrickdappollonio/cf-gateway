package controller

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

// Run starts the controller using the chart's environment settings and blocks until shutdown.
func Run(ctx context.Context) error {
	cfg, provider, err := loadConfig()
	if err != nil {
		return err
	}
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		return err
	}
	if err := v1.Install(s); err != nil {
		return err
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return resourceError("load Kubernetes configuration", err)
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Logger: ctrl.LoggerFrom(ctx),
		Scheme: s, LeaderElection: true, LeaderElectionNamespace: cfg.namespace, LeaderElectionID: cfg.class,
		HealthProbeBindAddress: ":8081", Metrics: metrics.Options{BindAddress: ":8080"},
		Cache: cfg.cacheOptions(),
	})
	if err != nil {
		return resourceError("create manager", err)
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("cache", func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), time.Second)
		defer cancel()
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return errors.New("cache not synchronized")
		}
		return nil
	}); err != nil {
		return err
	}
	r := &reconciler{Client: mgr.GetClient(), reader: mgr.GetAPIReader(), provider: provider, events: mgr.GetEventRecorder("cf-gateway"), config: cfg}
	if err := r.watch(ctx, mgr); err != nil {
		return resourceError("register watches", err)
	}
	return resourceError("run controller manager", mgr.Start(ctx))
}

func (cfg config) cacheOptions() cache.Options {
	scope := cache.ByObject{Namespaces: map[string]cache.Config{cfg.namespace: {}}}
	return cache.Options{ReaderFailOnMissingInformer: true, ByObject: map[client.Object]cache.ByObject{
		&appsv1.Deployment{}: scope, &policyv1.PodDisruptionBudget{}: scope, &corev1.Secret{}: scope, &corev1.Pod{}: scope,
	}}
}

func (r *reconciler) watch(ctx context.Context, mgr ctrl.Manager) error {
	for _, route := range []client.Object{&v1.HTTPRoute{}, &v1.TCPRoute{}} {
		if err := mgr.GetFieldIndexer().IndexField(ctx, route, parentIndex, indexParents); err != nil {
			return err
		}
		if err := mgr.GetFieldIndexer().IndexField(ctx, route, serviceIndex, indexServices); err != nil {
			return err
		}
		if err := mgr.GetFieldIndexer().IndexField(ctx, route, grantIndex, indexGrantNamespaces); err != nil {
			return err
		}
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &v1.BackendTLSPolicy{}, configMapIndex, indexConfigMaps); err != nil {
		return err
	}
	changed := builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		old, next := e.ObjectOld, e.ObjectNew
		return old.GetGeneration() != next.GetGeneration() ||
			!maps.Equal(old.GetAnnotations(), next.GetAnnotations()) || !maps.Equal(old.GetLabels(), next.GetLabels()) ||
			!old.GetDeletionTimestamp().Equal(next.GetDeletionTimestamp())
	}})
	gateways := handler.EnqueueRequestsFromMapFunc(r.gatewayRequests)
	parents := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []ctrl.Request { return routeRequests(obj) })
	connector := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []ctrl.Request {
		ns, name, ok := strings.Cut(obj.GetAnnotations()[gatewayKey], "/")
		if !ok || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return nil
		}
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: ns, Name: name}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: 2}).
		For(&v1.Gateway{}, changed).
		Watches(&v1.GatewayClass{}, gateways, changed).
		Watches(&v1.HTTPRoute{}, parents, changed).
		Watches(&v1.TCPRoute{}, parents, changed).
		Watches(&v1.ReferenceGrant{}, gateways, changed).
		Watches(&corev1.Namespace{}, gateways, changed).
		Watches(&v1.BackendTLSPolicy{}, handler.EnqueueRequestsFromMapFunc(r.policyRequests)).
		WatchesMetadata(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.configMapRequests)).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.serviceRequests)).
		Watches(&appsv1.Deployment{}, connector).
		Watches(&policyv1.PodDisruptionBudget{}, connector, changed).
		WatchesMetadata(&corev1.Secret{}, connector).
		WatchesMetadata(&corev1.Pod{}, connector).
		Complete(r)
}

func (r *reconciler) gatewayRequests(ctx context.Context, obj client.Object) []ctrl.Request {
	var requests []ctrl.Request
	if _, ok := obj.(*v1.GatewayClass); ok {
		if obj.GetName() != r.config.class {
			return nil
		}
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	}
	var affected map[client.ObjectKey]bool
	if grant, ok := obj.(*v1.ReferenceGrant); ok {
		parents, err := r.routeParents(ctx, client.MatchingFields{grantIndex: grant.Namespace})
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(resourceError("list affected routes", err), "Watch mapping failed")
		} else if len(parents) == 0 {
			return nil
		} else {
			affected = make(map[client.ObjectKey]bool, len(parents))
			for _, parent := range parents {
				affected[parent.NamespacedName] = true
			}
		}
	}
	var list v1.GatewayList
	if err := r.List(ctx, &list); err != nil {
		ctrl.LoggerFrom(ctx).Error(resourceError("list affected Gateways", err), "Watch mapping failed")
		return requests
	}
	_, namespaceEvent := obj.(*corev1.Namespace)
	for i := range list.Items {
		gw := &list.Items[i]
		if string(gw.Spec.GatewayClassName) != r.config.class {
			continue
		}
		if namespaceEvent && !slices.ContainsFunc(gw.Spec.Listeners, selectsNamespaces) {
			continue
		}
		key := client.ObjectKeyFromObject(gw)
		if affected == nil || affected[key] {
			requests = append(requests, ctrl.Request{NamespacedName: key})
		}
	}
	return requests
}

func selectsNamespaces(listener v1.Listener) bool {
	allowed := listener.AllowedRoutes
	return allowed != nil && allowed.Namespaces != nil && allowed.Namespaces.From != nil &&
		*allowed.Namespaces.From == v1.NamespacesFromSelector
}

func routeRequests(obj client.Object) []ctrl.Request {
	var refs []v1.ParentReference
	var statuses []v1.RouteParentStatus
	switch route := obj.(type) {
	case *v1.HTTPRoute:
		refs, statuses = route.Spec.ParentRefs, route.Status.Parents
	case *v1.TCPRoute:
		refs, statuses = route.Spec.ParentRefs, route.Status.Parents
	}
	var requests []ctrl.Request
	add := func(ref v1.ParentReference) {
		if key, ok := parentKey(obj.GetNamespace(), ref); ok {
			requests = append(requests, ctrl.Request{NamespacedName: key})
		}
	}
	for _, ref := range refs {
		add(ref)
	}
	for _, status := range statuses {
		if status.ControllerName == gateway.ControllerName {
			add(status.ParentRef)
		}
	}
	return requests
}

func parentKey(namespace string, ref v1.ParentReference) (client.ObjectKey, bool) {
	if (ref.Kind != nil && *ref.Kind != "Gateway") || (ref.Group != nil && *ref.Group != v1.GroupName) {
		return client.ObjectKey{}, false
	}
	if ref.Namespace != nil {
		namespace = string(*ref.Namespace)
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(string(ref.Name))) != 0 {
		return client.ObjectKey{}, false
	}
	return client.ObjectKey{Namespace: namespace, Name: string(ref.Name)}, true
}

const (
	configMapIndex = "policy.configMap"
	parentIndex    = "route.gateway"
	serviceIndex   = "route.service"
	grantIndex     = "route.grantNamespace"
)

func indexParents(obj client.Object) []string {
	var keys []string
	for _, req := range routeRequests(obj) {
		keys = append(keys, req.NamespacedName.String())
	}
	return keys
}

func indexServices(obj client.Object) []string {
	var keys []string
	eachBackend(obj, func(ref v1.BackendObjectReference) {
		ns := obj.GetNamespace()
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		keys = append(keys, ns+"/"+string(ref.Name))
	})
	return keys
}

func indexGrantNamespaces(obj client.Object) []string {
	var keys []string
	eachBackend(obj, func(ref v1.BackendObjectReference) {
		if ref.Namespace != nil && string(*ref.Namespace) != obj.GetNamespace() {
			keys = append(keys, string(*ref.Namespace))
		}
	})
	return keys
}

func eachBackend(obj client.Object, add func(v1.BackendObjectReference)) {
	switch route := obj.(type) {
	case *v1.HTTPRoute:
		for _, rule := range route.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				add(ref.BackendObjectReference)
			}
		}
	case *v1.TCPRoute:
		for _, rule := range route.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				add(ref.BackendObjectReference)
			}
		}
	}
}

func (r *reconciler) serviceRequests(ctx context.Context, obj client.Object) []ctrl.Request {
	requests, err := r.routeParents(ctx, client.MatchingFields{serviceIndex: client.ObjectKeyFromObject(obj).String()})
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(resourceError("list affected routes", err), "Watch mapping failed")
		return r.gatewayRequests(ctx, obj)
	}
	return requests
}

func (r *reconciler) routeParents(ctx context.Context, match client.MatchingFields) ([]ctrl.Request, error) {
	http, tcp, err := r.routes(ctx, match)
	if err != nil {
		return nil, err
	}
	var requests []ctrl.Request
	for i := range http {
		requests = append(requests, routeRequests(&http[i])...)
	}
	for i := range tcp {
		requests = append(requests, routeRequests(&tcp[i])...)
	}
	return requests, nil
}
