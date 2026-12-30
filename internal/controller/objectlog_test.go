package controller

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func TestObjectFailureLogs(t *testing.T) {
	t.Parallel()
	type record struct{ Operation, Kind, Object, Reason string }
	var logs []record
	ctx := ctrl.LoggerInto(t.Context(), funcr.NewJSON(func(line string) {
		if strings.Contains(line, "sensitive") {
			t.Error("untrusted text in log")
		}
		var entry record
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		logs = append(logs, entry)
	}, funcr.Options{}))
	j := newGatewayJourney(t)
	denied := apierrors.NewUnauthorized("sensitive body")
	unknown := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: "sensitive reason", Message: "sensitive message"}}
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return denied },
		SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			if obj.GetName() == "db" {
				return unknown
			}
			return denied
		},
	})
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	if _, err := j.r.ensureConnector(ctx, gw, "sensitive token", caRollout{}); !errors.Is(err, denied) {
		t.Fatalf("connector error = %v", err)
	}
	j.r.reader = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return denied },
	})
	if _, err := j.r.caState(ctx, gw); !errors.Is(err, denied) {
		t.Fatalf("CA list error = %v", err)
	}
	snapshot := gateway.Snapshot{
		Gateway:            gw,
		HTTPRoutes:         []v1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}}},
		TCPRoutes:          []v1.TCPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "db"}}},
		BackendTLSPolicies: []v1.BackendTLSPolicy{*systemPolicy("tls")},
	}
	result := gateway.Result{
		HTTPRoutes:         map[client.ObjectKey][]v1.RouteParentStatus{{Namespace: "apps", Name: "web"}: {{}}},
		TCPRoutes:          map[client.ObjectKey][]v1.RouteParentStatus{{Namespace: "apps", Name: "db"}: {{}}},
		BackendTLSPolicies: map[client.ObjectKey][]metav1.Condition{{Namespace: "apps", Name: "tls"}: {{Type: "Accepted", Status: metav1.ConditionTrue}}},
	}
	err := j.r.routeStatuses(ctx, snapshot, result)
	if !errors.Is(err, denied) || !errors.Is(err, unknown) {
		t.Fatalf("status errors = %v", err)
	}
	want := []record{
		{"create", "Secret", "connectors/cfg-1234", "Unauthorized"},
		{"list", "Secret", "connectors/*", "Unauthorized"},
		{"update status", "HTTPRoute", "apps/web", "Unauthorized"},
		{"update status", "TCPRoute", "apps/db", "Unknown"},
		{"update status", "BackendTLSPolicy", "apps/tls", "Unauthorized"},
	}
	if !slices.Equal(logs, want) {
		t.Errorf("logs = %+v, want %+v", logs, want)
	}
}
