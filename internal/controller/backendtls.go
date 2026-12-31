package controller

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func configMapKeys(p *v1.BackendTLSPolicy) []client.ObjectKey {
	var keys []client.ObjectKey
	for _, ref := range p.Spec.Validation.CACertificateRefs {
		if ref.Group == "" && ref.Kind == "ConfigMap" && len(validation.IsDNS1123Subdomain(string(ref.Name))) == 0 {
			keys = append(keys, client.ObjectKey{Namespace: p.Namespace, Name: string(ref.Name)})
		}
	}
	return keys
}

func indexConfigMaps(obj client.Object) []string {
	var keys []string
	for _, key := range configMapKeys(obj.(*v1.BackendTLSPolicy)) {
		keys = append(keys, key.String())
	}
	return keys
}

func policyServices(p *v1.BackendTLSPolicy) []string {
	var services []string
	for _, target := range p.Spec.TargetRefs {
		if target.Group == "" && target.Kind == "Service" {
			services = append(services, p.Namespace+"/"+string(target.Name))
		}
	}
	return services
}

func hasNamedServiceTarget(policies []v1.BackendTLSPolicy) bool {
	for i := range policies {
		for _, target := range policies[i].Spec.TargetRefs {
			if target.Group == "" && target.Kind == "Service" && target.SectionName != nil {
				return true
			}
		}
	}
	return false
}

func (r *reconciler) prepareCAs(ctx context.Context, snapshot *gateway.Snapshot) gateway.Result {
	// Missing CA data identifies eligible policies on attached, permitted backends.
	result := gateway.Compile(*snapshot)
	var needed []client.ObjectKey
	for i := range snapshot.BackendTLSPolicies {
		p := &snapshot.BackendTLSPolicies[i]
		accepted := meta.FindStatusCondition(result.BackendTLSPolicies[client.ObjectKeyFromObject(p)], "Accepted")
		if accepted == nil || accepted.Reason != string(v1.BackendTLSPolicyReasonNoValidCACertificate) || len(p.Spec.Validation.CACertificateRefs) != 1 {
			continue
		}
		needed = append(needed, configMapKeys(p)...)
	}
	if len(needed) > 0 {
		snapshot.CAStore = gateway.NewCAStore(needed, func(key client.ObjectKey) (*corev1.ConfigMap, metav1.StatusReason) {
			var cm corev1.ConfigMap
			if err := r.reader.Get(ctx, key, &cm); err != nil {
				if client.IgnoreNotFound(err) == nil {
					return nil, ""
				}
				reason := resourceReason(err)
				if reason == "" {
					reason = "Unknown"
				}
				ctrl.LoggerFrom(ctx).Error(errors.New(string(reason)), "Failed to read backend CA ConfigMap", "configMap", key.String())
				return nil, reason
			}
			return &cm, ""
		})
	}
	return result
}

func (r *reconciler) configMapRequests(ctx context.Context, obj client.Object) []ctrl.Request {
	var policies v1.BackendTLSPolicyList
	if err := r.List(ctx, &policies, client.MatchingFields{configMapIndex: client.ObjectKeyFromObject(obj).String()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(resourceError("list affected policies", err), "Watch mapping failed")
		return r.gatewayRequests(ctx, obj)
	}
	return r.affectedGateways(ctx, obj, policies.Items)
}

func (r *reconciler) policyRequests(ctx context.Context, obj client.Object) []ctrl.Request {
	return r.affectedGateways(ctx, obj, []v1.BackendTLSPolicy{*obj.(*v1.BackendTLSPolicy)})
}

func (r *reconciler) affectedGateways(ctx context.Context, obj client.Object, policies []v1.BackendTLSPolicy) []ctrl.Request {
	services := map[string]bool{}
	parents := map[ctrl.Request]bool{}
	for i := range policies {
		p := &policies[i]
		for _, svc := range policyServices(p) {
			services[svc] = true
		}
		for _, a := range p.Status.Ancestors {
			if key, ok := policyGateway(p.Namespace, a); ok {
				parents[ctrl.Request{NamespacedName: key}] = true
			}
		}
	}
	for svc := range services {
		requests, err := r.routeParents(ctx, client.MatchingFields{serviceIndex: svc})
		if err != nil {
			ctrl.LoggerFrom(ctx).Error(resourceError("list affected routes", err), "Watch mapping failed")
			return r.gatewayRequests(ctx, obj)
		}
		for _, req := range requests {
			parents[req] = true
		}
	}
	return slices.Collect(maps.Keys(parents))
}

func policyGateway(namespace string, a v1.PolicyAncestorStatus) (client.ObjectKey, bool) {
	if a.ControllerName != gateway.ControllerName || a.AncestorRef.SectionName != nil || a.AncestorRef.Port != nil {
		return client.ObjectKey{}, false
	}
	return parentKey(namespace, a.AncestorRef)
}

func (r *reconciler) claimPolicyAncestors(ctx context.Context, snapshot *gateway.Snapshot, result gateway.Result) (gateway.Result, error) {
	var errs []error
	snapshot.BlockedPolicies = make(map[client.ObjectKey]bool)
	for {
		before := len(snapshot.BlockedPolicies)
		for i := range snapshot.BackendTLSPolicies {
			p := &snapshot.BackendTLSPolicies[i]
			key := client.ObjectKeyFromObject(p)
			desired := result.BackendTLSPolicies[key]
			if snapshot.BlockedPolicies[key] || !meta.IsStatusConditionTrue(desired, "Accepted") {
				continue
			}
			if index, _ := gateway.PolicyAncestor(snapshot.Gateway, p); index >= 0 {
				continue
			}
			next := p.DeepCopy()
			err := r.policyStatus(ctx, next, snapshot.Gateway, desired)
			if err == nil {
				index, problem := gateway.PolicyAncestor(snapshot.Gateway, next)
				if index >= 0 && problem == "" {
					p.Status, p.ResourceVersion = next.Status, next.ResourceVersion
					continue
				}
				err = errors.New("ancestor status was not retained")
			}
			snapshot.BlockedPolicies[key] = true
			errs = append(errs, resourceError("claim BackendTLSPolicy "+key.String()+" ancestor", err))
		}
		if len(snapshot.BlockedPolicies) == before {
			return result, errors.Join(errs...)
		}
		snapshot.PreferredCABundles = result.CABundles
		result = gateway.Compile(*snapshot)
	}
}

func (r *reconciler) policyStatus(ctx context.Context, p *v1.BackendTLSPolicy, gw *v1.Gateway, desired []metav1.Condition) error {
	if !p.DeletionTimestamp.IsZero() {
		return nil
	}
	ancestors := p.Status.Ancestors
	i, problem := gateway.PolicyAncestor(gw, p)
	var previous []metav1.Condition
	if i >= 0 {
		previous = ancestors[i].Conditions
	}
	switch {
	case i < 0 && len(desired) == 0:
		return nil
	case len(desired) > 0 && problem != "":
		r.events.Eventf(gw, p, corev1.EventTypeWarning, "PolicyStatusFull", "Sync", "BackendTLSPolicy %s: %s", client.ObjectKeyFromObject(p), problem)
		return nil
	case i < 0:
		ref := v1.ParentReference{
			Group: new(v1.Group(v1.GroupName)), Kind: new(v1.Kind("Gateway")),
			Namespace: new(v1.Namespace(gw.Namespace)), Name: v1.ObjectName(gw.Name),
		}
		p.Status.Ancestors = append(ancestors, v1.PolicyAncestorStatus{
			ControllerName: gateway.ControllerName, AncestorRef: ref, Conditions: mergeConditions(nil, desired),
		})
	case len(desired) == 0:
		p.Status.Ancestors = slices.Delete(ancestors, i, i+1)
	default:
		merged := mergeConditions(ancestors[i].Conditions, desired)
		if equality.Semantic.DeepEqual(ancestors[i].Conditions, merged) {
			return nil
		}
		ancestors[i].Conditions = merged
	}
	if err := r.checkGateway(ctx, gw); err != nil {
		return err
	}
	if err := r.Status().Update(ctx, p); err != nil {
		return r.logObjectError(ctx, "update status", p, err)
	}
	if c := meta.FindStatusCondition(desired, "Accepted"); c != nil && c.Reason == string(v1.PolicyReasonConflicted) && conditionChanged(previous, *c) {
		slog.New(logr.ToSlogHandler(ctrl.LoggerFrom(ctx))).Warn("BackendTLSPolicy conflict", "policy", client.ObjectKeyFromObject(p).String(), "reason", c.Reason)
	}
	return nil
}
