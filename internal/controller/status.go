package controller

import (
	"context"
	"errors"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func mergeCondition(conditions *[]metav1.Condition, c metav1.Condition) bool {
	if old := meta.FindStatusCondition(*conditions, c.Type); old != nil && old.ObservedGeneration > c.ObservedGeneration {
		return false
	}
	return meta.SetStatusCondition(conditions, c)
}

func mergeConditions(previous, desired []metav1.Condition) []metav1.Condition {
	out := slices.Clone(previous)
	for _, c := range desired {
		mergeCondition(&out, c)
	}
	return out
}

func (p programming) condition(generation int64, conditions []metav1.Condition) metav1.Condition {
	c := metav1.Condition{Type: "Programmed", ObservedGeneration: generation, Status: metav1.ConditionFalse, Reason: "Pending", Message: p.message}
	switch {
	case !meta.IsStatusConditionTrue(conditions, "Accepted"):
		c.Reason, c.Message = "Invalid", "Configuration is not accepted"
	case p.ready:
		c.Status, c.Reason, c.Message = metav1.ConditionTrue, "Programmed", "Tunnel configuration is synchronized and cloudflared is available"
	}
	return c
}

func (r *reconciler) gatewayStatus(ctx context.Context, gw *v1.Gateway, result gateway.Result, p programming) error {
	old := gw.Status.DeepCopy()
	gw.Status.Conditions = mergeConditions(old.Conditions, result.GatewayConditions)
	programmed := p.condition(gw.Generation, result.GatewayConditions)
	if programmed.Reason == "Invalid" && p.message != "" {
		programmed.Message += ". Reconciliation error: " + p.message
	}
	transition := mergeCondition(&gw.Status.Conditions, programmed)
	gw.Status.Addresses = nil
	if programmed.Status == metav1.ConditionTrue && p.id != "" {
		gw.Status.Addresses = []v1.GatewayStatusAddress{{Type: new(v1.AddressType("Hostname")), Value: p.id + ".cfargotunnel.com"}}
	}
	gw.Status.Listeners = result.Listeners
	for i := range gw.Status.Listeners {
		l := &gw.Status.Listeners[i]
		var previous []metav1.Condition
		for _, prior := range old.Listeners {
			if prior.Name == l.Name {
				previous = prior.Conditions
				break
			}
		}
		l.Conditions = mergeConditions(previous, append(l.Conditions, p.condition(gw.Generation, l.Conditions)))
	}
	if equality.Semantic.DeepEqual(*old, gw.Status) {
		return nil
	}
	if err := r.Status().Update(ctx, gw); err != nil {
		return err
	}
	if transition && programmed.Status == metav1.ConditionTrue {
		r.events.Eventf(gw, nil, corev1.EventTypeNormal, "Programmed", "Sync", "%s", programmed.Message)
	}
	return nil
}

func (r *reconciler) rejectGateway(ctx context.Context, gw *v1.Gateway) error {
	result := gateway.Compile(gateway.Snapshot{Gateway: gw, ClusterDomain: r.config.domain})
	rejected := metav1.Condition{
		Type: "Accepted", Status: metav1.ConditionFalse, Reason: "InvalidParameters",
		ObservedGeneration: gw.Generation, Message: "GatewayClass is unavailable or unsupported",
	}
	mergeCondition(&result.GatewayConditions, rejected)
	rejected.Reason = "UnsupportedValue"
	for i := range result.Listeners {
		mergeCondition(&result.Listeners[i].Conditions, rejected)
	}
	return r.gatewayStatus(ctx, gw, result, programming{})
}

func (r *reconciler) routeStatuses(ctx context.Context, snapshot gateway.Snapshot, result gateway.Result) error {
	var errs []error
	for i := range snapshot.HTTPRoutes {
		obj := &snapshot.HTTPRoutes[i]
		if err := r.routeStatus(ctx, obj, &obj.Status.Parents, snapshot.Gateway, result.HTTPRoutes[client.ObjectKeyFromObject(obj)]); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range snapshot.TCPRoutes {
		obj := &snapshot.TCPRoutes[i]
		if err := r.routeStatus(ctx, obj, &obj.Status.Parents, snapshot.Gateway, result.TCPRoutes[client.ObjectKeyFromObject(obj)]); err != nil {
			errs = append(errs, err)
		}
	}
	for i := range snapshot.BackendTLSPolicies {
		p := &snapshot.BackendTLSPolicies[i]
		policyKey := client.ObjectKeyFromObject(p)
		if snapshot.BlockedPolicies[policyKey] {
			continue
		}
		if err := client.IgnoreNotFound(r.policyStatus(ctx, p, snapshot.Gateway, result.BackendTLSPolicies[policyKey])); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *reconciler) routeStatus(ctx context.Context, obj client.Object, parents *[]v1.RouteParentStatus, gw *v1.Gateway, desired []v1.RouteParentStatus) error {
	key := client.ObjectKeyFromObject(gw)
	if !obj.GetDeletionTimestamp().IsZero() {
		return nil
	}
	updated := make([]v1.RouteParentStatus, 0, len(*parents)+len(desired))
	for _, previous := range *parents {
		parent, ok := parentKey(obj.GetNamespace(), previous.ParentRef)
		if !ok || parent != key || previous.ControllerName != gateway.ControllerName {
			updated = append(updated, previous)
			continue
		}
		i := slices.IndexFunc(desired, func(next v1.RouteParentStatus) bool {
			return equality.Semantic.DeepEqual(next.ParentRef, previous.ParentRef)
		})
		if i < 0 {
			continue
		}
		next := desired[i]
		next.Conditions = mergeConditions(previous.Conditions, next.Conditions)
		if meta.FindStatusCondition(desired[i].Conditions, "PartiallyInvalid") == nil {
			meta.RemoveStatusCondition(&next.Conditions, "PartiallyInvalid")
		}
		updated = append(updated, next)
		desired = slices.Delete(desired, i, i+1)
	}
	for _, next := range desired {
		next.Conditions = mergeConditions(nil, next.Conditions)
		updated = append(updated, next)
	}
	if equality.Semantic.DeepEqual(*parents, updated) {
		return nil
	}
	if err := r.checkGateway(ctx, gw); err != nil {
		return err
	}
	*parents = updated
	err := client.IgnoreNotFound(r.Status().Update(ctx, obj))
	return r.logObjectError(ctx, "update status", obj, err)
}

// Route and policy writes carry their own resource versions, independent of the Gateway.
func (r *reconciler) checkGateway(ctx context.Context, gw *v1.Gateway) error {
	var current v1.Gateway
	err := r.reader.Get(ctx, client.ObjectKeyFromObject(gw), &current)
	if apierrors.IsNotFound(err) && gw.ResourceVersion == "" {
		return nil
	}
	if err != nil {
		return resourceError("verify Gateway ownership", err)
	}
	if current.ResourceVersion != gw.ResourceVersion {
		return errors.New("Gateway changed during reconciliation")
	}
	return nil
}
