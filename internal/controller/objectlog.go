package controller

import (
	"context"
	"errors"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *reconciler) logObjectError(ctx context.Context, operation string, obj client.Object, err error) error {
	key := client.ObjectKeyFromObject(obj)
	if key.Name == "" {
		key.Name = obj.GetGenerateName() + "*"
	}
	return r.logResourceError(ctx, operation, obj, key, err)
}

func (r *reconciler) logResourceError(ctx context.Context, operation string, obj runtime.Object, key client.ObjectKey, err error) error {
	if err == nil {
		return nil
	}
	gvk, kindErr := r.GroupVersionKindFor(obj)
	kind := strings.TrimSuffix(gvk.Kind, "List")
	if kindErr != nil {
		kind = "Unknown"
	}
	reason := resourceReason(err)
	if reason == "" {
		reason = "Unknown"
	}
	ctrl.LoggerFrom(ctx).Error(errors.New(string(reason)), "Kubernetes operation failed",
		"operation", operation, "kind", kind, "object", key.String(), "reason", reason)
	return err
}
