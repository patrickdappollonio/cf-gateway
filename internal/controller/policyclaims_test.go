package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func systemPolicy(name string) *v1.BackendTLSPolicy {
	p := tlsPolicyFor("apps", name)
	p.Spec.Options = nil
	p.Spec.Validation = v1.BackendTLSPolicyValidation{Hostname: "service.internal", WellKnownCACertificates: new(v1.WellKnownCACertificatesSystem)}
	return p
}

func TestPolicySnapshotWithDelayedCache(t *testing.T) {
	t.Parallel()
	for _, lag := range []string{"policy", "port"} {
		t.Run(lag, func(t *testing.T) {
			ctx := t.Context()
			j := newGatewayJourney(t)
			svc := j.createService("apps", "svc", "10.42.0.10")
			route := j.createHTTPRoute("svc", "/", "svc", "apps")
			p := systemPolicy("svc")
			if lag == "port" {
				svc.Spec.Ports[0].Name = "secure"
				j.requireNoError(j.r.Update(ctx, svc))
				p.Spec.TargetRefs[0].SectionName = new(v1.SectionName("secure"))
			}
			j.requireNoError(j.r.Create(ctx, p))
			base := j.r.Client.(client.WithWatch)
			j.r.Client = interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1.BackendTLSPolicyList); lag == "policy" && ok {
						return nil
					}
					if services, ok := list.(*corev1.ServiceList); lag == "port" && ok {
						old := svc.DeepCopy()
						old.Spec.Ports[0].Name = "plain"
						services.Items = []corev1.Service{*old}
						return nil
					}
					return c.List(ctx, list, opts...)
				},
			})
			j.r.reader = interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					_, policies := list.(*v1.BackendTLSPolicyList)
					_, services := list.(*corev1.ServiceList)
					if (lag == "policy" && policies) || (lag == "port" && services) {
						return errors.New("sensitive list failure")
					}
					return c.List(ctx, list, opts...)
				},
			})
			if _, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey}); err == nil || strings.Contains(err.Error(), "sensitive") || j.provider.ensures > 0 {
				t.Errorf("list failure = %v, tunnel ensures = %d", err, j.provider.ensures)
			}
			j.r.reader = base
			j.reconcile(routeRequests(route), j.gatewayKey)
			j.checkIngress("/", "https://10.42.0.10:8080")
		})
	}
}

func TestPolicyClaimFailureWithdrawsPlaintext(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"Conflict", "NotFound", "Forbidden"} {
		t.Run(failure, func(t *testing.T) {
			var logs strings.Builder
			ctx := ctrl.LoggerInto(t.Context(), funcr.New(func(_, line string) { logs.WriteString(line) }, funcr.Options{}))
			j := newGatewayJourney(t)
			j.createService("apps", "svc", "10.42.0.10")
			route := j.createHTTPRoute("svc", "/svc", "svc", "apps")
			j.reconcile(routeRequests(route), j.gatewayKey)
			j.checkIngress("/svc", "http://10.42.0.10:8080")
			j.createService("apps", "peer", "10.42.0.11")
			j.createHTTPRoute("peer", "/peer", "peer", "apps")
			j.requireNoError(j.r.Create(ctx, systemPolicy("peer")))
			p := systemPolicy("svc")
			j.requireNoError(j.r.Create(ctx, p))
			p.Status.Ancestors = otherPolicyAncestors(15, j.foreign)
			j.requireNoError(j.r.Status().Update(ctx, p))
			base := j.r.Client.(client.WithWatch)
			attempts := make(map[string]int)
			j.r.Client = interceptor.NewClient(base, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					policy, ok := obj.(*v1.BackendTLSPolicy)
					if ok {
						attempts[policy.Name]++
						if policy.ResourceVersion == "" || j.provider.ensures != 1 {
							t.Errorf("unexpected claim for %s at version %q after %d tunnel ensures", policy.Name, policy.ResourceVersion, j.provider.ensures)
						}
					}
					if ok && policy.Name == p.Name {
						resource := schema.GroupResource{Group: v1.GroupName, Resource: "backendtlspolicies"}
						switch failure {
						case "Conflict":
							p.Status.Ancestors = otherPolicyAncestors(16, j.foreign)
							j.requireNoError(c.Status().Update(ctx, p))
						case "NotFound":
							return apierrors.NewNotFound(resource, "sensitive")
						case "Forbidden":
							return apierrors.NewForbidden(resource, p.Name, errors.New("sensitive"))
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
			if attempts["peer"] != 1 || attempts["svc"] != 1 || err == nil || !strings.Contains(err.Error(), failure) || strings.Contains(err.Error(), "sensitive") {
				t.Errorf("attempts = %v, retry error = %v", attempts, err)
			}
			if msg := logs.String(); !strings.Contains(msg, "apps/svc") || !strings.Contains(msg, failure) || strings.Contains(msg, "sensitive") {
				t.Errorf("policy update log = %q", msg)
			}
			j.checkIngress("/svc", "http_status:500")
			j.checkIngress("/peer", "https://10.42.0.11:8080")
			j.checkRoute(route, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
			j.r.Client = base
			j.reconcile(routeRequests(route), j.gatewayKey)
			if failure == "Conflict" {
				j.checkIngress("/svc", "http_status:500")
				j.get(p)
				if len(p.Status.Ancestors) != 16 || p.Status.Ancestors[15].AncestorRef.Name != "other-15" {
					t.Fatalf("lost competing claim: %+v", p.Status)
				}
			} else {
				j.checkIngress("/svc", "https://10.42.0.10:8080")
			}
		})
	}
}

func TestRecompiledPoliciesClaimBeforePublication(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	for i, name := range []string{"first", "next", "read-error"} {
		j.createService("apps", name, fmt.Sprintf("10.42.0.%d", i+1))
		j.createHTTPRoute(name, "/"+name, name, "apps")
		j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", name)))
		// Only one bundle fits. Losing the first claim promotes the next policy.
		j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name},
			Data:       map[string]string{"ca.crt": sizedTestCA(t, 512)},
		}))
	}
	probe := &caReadProbe{Reader: j.r.reader, fail: "read-error"}
	j.r.reader = probe
	var claims []string
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if p, ok := obj.(*v1.BackendTLSPolicy); ok && p.Name != "read-error" {
				claims = append(claims, p.Name)
				return errors.New("sensitive claim failure")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if err == nil || !strings.Contains(err.Error(), "ConfigMap") || !strings.Contains(err.Error(), "BackendTLSPolicy") || strings.Contains(err.Error(), "sensitive") {
		t.Errorf("retry error = %v", err)
	}
	var reads []string
	for _, key := range probe.reads {
		reads = append(reads, key.Name)
	}
	if strings.Join(claims, ",") != "first,next" || !slices.Equal(reads, []string{"first", "next", "read-error", "next"}) {
		t.Errorf("claims = %v, reads = %v", claims, probe.reads)
	}
	for _, path := range []string{"/first", "/next", "/read-error"} {
		j.checkIngress(path, "http_status:500")
	}
}

func TestPolicyClaimConflictPreservesLiveBundle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		liveKiB       int
		conflict      bool
		first, second string
	}{
		{"control", 250, false, "http_status:503", "http_status:500"},
		{"conflict", 250, true, "http_status:500", "http_status:500"},
		{"room for promotion", 100, true, "http_status:500", "http_status:503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			j := newGatewayJourney(t)
			add := func(name, path, ip string, sizeKiB int) *v1.BackendTLSPolicy {
				t.Helper()
				j.createService("apps", name, ip)
				j.createHTTPRoute(name, path, name, "apps")
				p := tlsPolicyFor("apps", name)
				j.requireNoError(j.r.Create(ctx, p))
				j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name},
					Data:       map[string]string{"ca.crt": sizedTestCA(t, sizeKiB)},
				}))
				return p
			}
			add("live", "/c", "10.42.0.3", tc.liveKiB)
			req := ctrl.Request{NamespacedName: j.gatewayKey}
			j.reconcile([]ctrl.Request{req}, j.gatewayKey)
			j.readyConnector()
			j.checkIngress("/c", "https://10.42.0.3:8080")

			first := add("first", "/aaa", "10.42.0.1", 200)
			add("second", "/bb", "10.42.0.2", 400)
			if tc.conflict {
				j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if p, ok := obj.(*v1.BackendTLSPolicy); ok && p.Name == first.Name {
							first.Status.Ancestors = otherPolicyAncestors(1, j.foreign)
							j.requireNoError(c.Status().Update(ctx, first))
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					},
				})
			}
			_, err := j.r.Reconcile(ctx, req)
			if tc.conflict {
				if err == nil || !strings.Contains(err.Error(), "Conflict") {
					t.Fatalf("expected claim conflict, got %v", err)
				}
			} else {
				j.requireNoError(err)
			}
			j.checkIngress("/c", "https://10.42.0.3:8080")
			j.checkIngress("/aaa", tc.first)
			j.checkIngress("/bb", tc.second)
		})
	}
}
