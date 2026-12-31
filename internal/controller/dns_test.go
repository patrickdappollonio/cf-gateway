package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
)

const historyKey = "cf-gateway.dev/dns-zone-ids"

func TestDNSCleanupHistory(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	route := j.createHTTPRoute("site", "/", "site", "apps")
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	reconcile := func(want string) {
		t.Helper()
		_, err := j.r.Reconcile(ctx, req)
		if want == "" {
			j.requireNoError(err)
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	check := func(want string) *v1.Gateway {
		t.Helper()
		gw := &v1.Gateway{}
		j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
		if gw.Annotations[historyKey] != want || len(gw.Finalizers) != 1 {
			t.Fatalf("history = %q, want %q, finalizers %v", gw.Annotations[historyKey], want, gw.Finalizers)
		}
		return gw
	}
	j.provider.zones = []string{"a", "b"}
	j.provider.required = []string{"b"}
	j.provider.syncErr = errors.New("sensitive")
	reconcile("synchronize")
	check(`["b"]`)
	j.provider.required = []string{"a"}
	reconcile("synchronize")
	check(`["a","b"]`)
	j.provider.syncErr = nil
	reconcile("")
	active := check(`["a"]`)
	for _, bad := range []string{`[" "]`, `[" a"]`, `["a/b"]`} {
		active.Annotations[historyKey] = bad
		j.requireNoError(j.r.Update(ctx, active))
		before := j.provider.ensures
		_, err := j.r.Reconcile(ctx, req)
		if err == nil || !strings.Contains(err.Error(), "invalid") || j.provider.ensures != before {
			t.Errorf("history %s: err=%v, provider calls=%d", bad, err, j.provider.ensures-before)
		}
		active = check(bad)
	}
	active.Annotations[historyKey] = `["a"]`
	j.requireNoError(j.r.Update(ctx, active))
	j.requireNoError(j.r.Delete(ctx, route))
	j.provider.zones = []string{"b"}
	reconcile("restore")
	gw := check(`["a"]`)
	if !j.checkIngress("/", "http_status:404").DisableDNS {
		t.Fatal("missing zone blocked withdrawal")
	}
	j.requireNoError(j.r.Delete(ctx, gw))
	reconcile("")
	reconcile("restore")
	gw = check(`["a"]`)
	j.provider.zones = []string{"a", "b"}
	for _, bad := range []string{"", "null", `[""]`, `["a",null]`, "invalid"} {
		gw.Annotations[historyKey] = bad
		if bad == "" {
			delete(gw.Annotations, historyKey)
		}
		j.requireNoError(j.r.Update(ctx, gw))
		reconcile(historyKey)
		gw = check(bad)
	}
	if j.provider.deleted != "" {
		t.Fatal("deleted tunnel without verified zones")
	}
	gw.Annotations[historyKey] = `["a"]`
	j.requireNoError(j.r.Update(ctx, gw))
	reconcile("")
	if j.provider.deleted != "1234" {
		t.Fatal("cleanup did not recover")
	}
}

type localAPI func(*http.Request) (*http.Response, error)

func (f localAPI) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestConnectorDuringDNSFailure(t *testing.T) {
	j := newGatewayJourney(t)
	j.createHTTPRoute("site", "/", "site", "apps")
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	gateway := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gateway))
	gateway.Spec.Listeners[0].Hostname = new(v1.Hostname("*.example.com"))
	j.requireNoError(j.r.Update(ctx, gateway))
	j.createService("apps", "site", "10.42.0.11")
	j.createService("apps", "healthy", "10.42.0.12")
	healthy := j.createHTTPRoute("healthy", "/", "healthy", "apps")
	healthy.Spec.Hostnames = []v1.Hostname{"healthy.example.com"}
	j.requireNoError(j.r.Update(ctx, healthy))
	published := false
	pruned := false
	var duringIngressSync func()
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cfg-1234", Namespace: "connectors"}}
	const original = `{"id":"abcd","name":"cfg-1234","config_src":"cloudflare"}`
	tunnel := original
	renamed := strings.Replace(original, "cfg-1234", "renamed", 1)
	denied := "/configurations"
	conflict := true
	created := false
	malformed := false
	deleted := false
	old := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = old })
	http.DefaultClient = &http.Client{Transport: localAPI(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		result := `{}`
		if tunnel == renamed && (r.Method != http.MethodGet || !strings.HasSuffix(path, "/abcd")) {
			t.Fatalf("unexpected %s %s after rename", r.Method, path)
		}
		switch {
		case denied != "" && strings.HasSuffix(path, denied):
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":1000,"message":"sensitive"}]}`)
			return w.Result(), nil
		case strings.HasSuffix(path, "/cfd_tunnel"):
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			if gw.Annotations[accountHistory] != j.r.accountHash() || len(gw.Finalizers) != 1 {
				t.Fatal("accessed tunnel before recording account and finalizer")
			}
			result = "[" + tunnel + "]"
		case strings.HasSuffix(path, "/abcd"):
			deleted = r.Method == http.MethodDelete
			result = tunnel
		case strings.HasSuffix(path, "/token"):
			result = `"sensitive"`
		case strings.HasSuffix(path, "/configurations"):
			if r.Method == http.MethodPut {
				if duringIngressSync != nil {
					j.get(d)
					if !connectorReady(d) {
						t.Fatal("expected a ready connector before ingress publication")
					}
					duringIngressSync()
				}
				var body struct {
					Config struct {
						Ingress []struct{ Hostname, Service string }
					}
				}
				j.requireNoError(json.NewDecoder(r.Body).Decode(&body))
				for _, rule := range body.Config.Ingress {
					if rule.Hostname == "healthy.example.com" && rule.Service == "http://10.42.0.12:8080" {
						published = true
					}
				}
			}
		case strings.Contains(path, "/zones/unused/"):
			t.Error("unrelated zone requested")
			w.WriteHeader(http.StatusForbidden)
			return w.Result(), nil
		case strings.Contains(path, "/zones/old/"):
			if pruned {
				t.Fatal("revisited retired zone")
			}
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			if gw.DeletionTimestamp.IsZero() {
				if err := j.r.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
					t.Errorf("cleanup before connector repair: %v", err)
				}
			}
			const stale = `{"id":"old","name":"app.old.test","type":"CNAME","comment":"cf-gateway.dev/gateway-uid=1234"}`
			switch {
			case strings.HasSuffix(path, "/dns_records"):
				result = "[" + stale + "]"
			case r.Method == http.MethodGet:
				result = stale
			case r.Method == http.MethodDelete:
				pruned = true
			default:
				t.Fatalf("unexpected cleanup request %s", path)
			}
		case strings.HasSuffix(path, "/dns_records"):
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			if gw.DeletionTimestamp.IsZero() {
				if err := j.r.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
					t.Errorf("DNS before connector repair: %v", err)
				}
			}
			if gw.Annotations[historyKey] != `["zone"]` && gw.Annotations[historyKey] != `["old","zone"]` {
				t.Fatal("accessed zone before recording it")
			}
			if malformed {
				fmt.Fprint(w, `{"success":true,"result":null}`)
				return w.Result(), nil
			}
			result = "[]"
			if gw.DeletionTimestamp.IsZero() && r.Method == http.MethodGet && r.URL.Query().Get("comment.exact") != "" {
				result = `[{"id":"stable","name":"healthy.example.com","type":"CNAME","content":"abcd.cfargotunnel.com","ttl":1,"proxied":true,"comment":"cf-gateway.dev/gateway-uid=1234"}]`
			} else if r.Method == http.MethodPost && !conflict {
				created = true
			} else if r.URL.Query().Get("name.exact") == "healthy.example.com" || r.Method != http.MethodGet {
				t.Fatal("unexpected DNS change during conflict")
			} else if conflict && r.URL.Query().Get("name.exact") == journeyHost {
				result = `[{"id":"foreign","name":"shop.example.com","type":"A"}]`
			}
		default:
			t.Fatalf("unexpected request %s", path)
		}
		fmt.Fprintf(w, `{"success":true,"result":%s,"result_info":{"total_pages":1}}`, result)
		return w.Result(), nil
	})}
	setZones := func(zones map[string]string) {
		provider, err := cloudflare.New("sensitive", "acct", zones)
		j.requireNoError(err)
		j.r.provider = provider
	}
	setZones(map[string]string{"unused.test": "unused"})
	fail := func(wants ...string) {
		t.Helper()
		_, err := j.r.Reconcile(ctx, req)
		if err == nil {
			t.Fatal("no retry")
		}
		gw := j.checkGateway(2, metav1.ConditionFalse, "Pending")
		if len(j.recorder.Events) == 0 {
			t.Fatal("missing warning")
		}
		for _, value := range []string{err.Error(), meta.FindStatusCondition(gw.Status.Conditions, "Programmed").Message, <-j.recorder.Events} {
			for _, want := range wants {
				if !strings.Contains(value, want) || strings.Contains(value, "sensitive") {
					t.Fatalf("got %q, want safe %q", value, want)
				}
			}
		}
	}
	base := j.r.Client.(client.WithWatch)
	j.r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if gw, ok := obj.(*v1.Gateway); ok && gw.Annotations["cf-gateway.dev/tunnel-id"] != "" {
				delete(gw.Annotations, "cf-gateway.dev/tunnel-id")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	if _, err := j.r.Reconcile(ctx, req); err == nil || !strings.Contains(err.Error(), "did not retain") || len(j.recorder.Events) == 0 || !strings.Contains(<-j.recorder.Events, "tunnel ID") {
		t.Fatalf("lost tunnel ID during admission: %v", err)
	}
	j.r.Client = base
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gateway))
	if gateway.Annotations[accountHistory] == "" || gateway.Annotations[historyKey] == "" || gateway.Annotations["cf-gateway.dev/tunnel-id"] != "" {
		t.Fatal("expected Gateway with only account and DNS history")
	}
	fail("get tunnel configuration: HTTP 403, API code 1000")
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gateway))
	if got := gateway.Annotations["cf-gateway.dev/tunnel-id"]; got != "abcd" {
		t.Errorf("tunnel ID after failed ingress = %q", got)
	}
	tunnel = renamed
	fail("restore", "cfg-1234")
	tunnel = original
	denied = "/token"
	fail("get connector token", "no configured Cloudflare zone for "+journeyHost)
	if err := j.r.Get(ctx, client.ObjectKeyFromObject(d), d); !apierrors.IsNotFound(err) {
		t.Fatalf("deployment before usable token: %v", err)
	}
	denied = ""
	fail("no configured Cloudflare zone for " + journeyHost)
	j.connectorVersions()
	j.get(d)
	j.requireNoError(j.r.Delete(ctx, d))
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gateway))
	gateway.Annotations[historyKey] = `["old"]`
	j.requireNoError(j.r.Update(ctx, gateway))
	setZones(map[string]string{"example.com": "zone", "old.test": "old", "unused.test": "unused"})
	var logs strings.Builder
	ctx = logr.NewContextWithSlogLogger(ctx, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	checkDeferral := func(wantReason string) {
		t.Helper()
		defer logs.Reset()
		found := false
		for line := range strings.Lines(logs.String()) {
			var entry map[string]any
			j.requireNoError(json.Unmarshal([]byte(line), &entry))
			if entry["msg"] != "Deferring new DNS publication" {
				continue
			}
			found = true
			if entry["level"] != "DEBUG" || entry["tunnelID"] != "abcd" || entry["reason"] != wantReason || entry["waitingForCA"] != false {
				t.Errorf("incorrect DNS deferral fields for %q", wantReason)
			}
			ready, checked := entry["connectorReady"]
			if checked != (wantReason == "connectorPending") || checked && ready != false {
				t.Errorf("incorrect connector readiness for %q", wantReason)
			}
			if strings.Contains(line, "sensitive") || strings.Contains(line, journeyHost) {
				t.Error("untrusted text in DNS deferral log")
			}
		}
		if found != (wantReason != "") {
			t.Fatalf("logged DNS deferral = %t, want reason %q", found, wantReason)
		}
	}
	reconcileWithDebug := func(reason string) {
		t.Helper()
		result, err := j.r.Reconcile(ctx, req)
		j.requireNoError(err)
		if result.RequeueAfter <= 0 {
			t.Fatalf("resync after %v", result.RequeueAfter)
		}
		checkDeferral(reason)
	}
	published = false
	conflict = false
	reconcileWithDebug("connectorPending")
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	if !published {
		t.Fatal("healthy upstream absent while connector pending")
	}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gateway))
	if got := gateway.Annotations[historyKey]; !pruned || got != `["zone"]` {
		t.Errorf("cleanup while pending: deleted=%v history=%s", pruned, got)
	}
	j.connectorVersions()
	j.get(d)
	d.Generation = 2
	d.UID = "original"
	j.requireNoError(j.r.Update(ctx, d))
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2}
	j.requireNoError(j.r.Status().Update(ctx, d))
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	d.Status.ObservedGeneration = d.Generation
	j.requireNoError(j.r.Status().Update(ctx, d))
	denied = "/token"
	fail("get connector token")
	checkDeferral("tokenUnavailable")
	denied = ""
	if created {
		t.Fatal("created DNS before connector readiness was verified")
	}
	conflict = true
	fail("existing A record conflicts")
	conflict = false
	j.get(gateway)
	gateway.Annotations[historyKey] = `["old","zone"]`
	j.requireNoError(j.r.Update(ctx, gateway))
	pruned = false
	duringIngressSync = func() {
		d.Status.ReadyReplicas, d.Status.AvailableReplicas = 0, 0
		j.requireNoError(j.r.Status().Update(ctx, d))
	}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	if created || !pruned {
		t.Fatalf("lost availability during ingress sync: DNS created=%t stale record removed=%t", created, pruned)
	}
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	j.get(d)
	d.Status.ReadyReplicas, d.Status.AvailableReplicas = 2, 2
	j.requireNoError(j.r.Status().Update(ctx, d))
	duringIngressSync = func() {
		j.requireNoError(j.r.Delete(ctx, d))
		d.UID, d.ResourceVersion = "replacement", ""
		j.requireNoError(j.r.Create(ctx, d))
	}
	j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	j.get(d)
	if d.UID != "replacement" || d.Generation != 2 || !connectorReady(d) {
		t.Fatal("expected a ready replacement at the same generation")
	}
	if created {
		t.Fatal("created DNS after connector replacement during ingress sync")
	}
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	duringIngressSync = nil
	published = false
	reconcileWithDebug("")
	j.checkGateway(2, metav1.ConditionTrue, "Programmed")
	if !published || !created {
		t.Fatalf("after recovery: upstream published=%t DNS created=%t", published, created)
	}
	j.checkProgrammedEvent()
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	gw.Annotations[historyKey] = `["old","zone"]`
	j.requireNoError(j.r.Update(ctx, gw))
	pruned = false
	j.requireNoError(j.r.Delete(ctx, gw))
	_, err := j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	tunnel = renamed
	_, err = j.r.Reconcile(ctx, req)
	if err == nil || !strings.Contains(err.Error(), "restore") || deleted || len(j.recorder.Events) == 0 || !strings.Contains(<-j.recorder.Events, "CleanupFailed") {
		t.Fatalf("cleanup after rename: err=%v deleted=%v", err, deleted)
	}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	if len(gw.Finalizers) == 0 || gw.Annotations["cf-gateway.dev/tunnel-id"] != "abcd" {
		t.Fatal("lost tunnel identity during cleanup")
	}
	tunnel = original
	malformed = true
	_, err = j.r.Reconcile(ctx, req)
	if err == nil || deleted || len(j.recorder.Events) == 0 || !strings.Contains(<-j.recorder.Events, "CleanupFailed") {
		t.Fatalf("malformed DNS inventory during cleanup: err=%v deleted=%v", err, deleted)
	}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	if got := gw.Annotations[historyKey]; !pruned || got != `["zone"]` {
		t.Fatalf("partial deletion: pruned=%v history=%s", pruned, got)
	}
	if len(gw.Finalizers) != 1 || gw.Finalizers[0] != finalizer {
		t.Fatalf("partial deletion: finalizers=%v", gw.Finalizers)
	}
	malformed = false
	_, err = j.r.Reconcile(ctx, req)
	j.requireNoError(err)
	if !deleted {
		t.Fatal("tunnel not deleted after DNS recovered")
	}
	if err := j.r.Get(ctx, j.gatewayKey, gw); !apierrors.IsNotFound(err) {
		t.Fatalf("Gateway after cleanup: got %v, want NotFound", err)
	}
}

func TestConnectorErrorRedaction(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	j.createService("apps", "store", "10.42.0.10")
	route := j.createHTTPRoute("store", "/", "store", "apps")
	base := j.r.Client
	j.r.Client = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
		return &apierrors.StatusError{ErrStatus: metav1.Status{Message: "sensitive", Reason: "sensitive"}}
	}})
	_, err := j.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: j.gatewayKey})
	if err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("unsafe connector failure: %v", err)
	}
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	gw := j.checkGateway(1, metav1.ConditionFalse, "Pending")
	message := meta.FindStatusCondition(gw.Status.Conditions, "Programmed").Message
	select {
	case event := <-j.recorder.Events:
		if !strings.HasPrefix(event, "Warning ProgrammingFailed ") || strings.Contains(event, "sensitive") {
			t.Fatalf("unsafe connector failure event: %q", event)
		}
	default:
		t.Fatal("missing connector failure event")
	}
	if !strings.Contains(message, "reconcile cloudflared connector resources") || strings.Contains(message, "sensitive") {
		t.Fatalf("missing or unsafe diagnostic for connector failure: %q", message)
	}
	j.r.Client = base
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.readyConnector()
	j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.checkProgrammedEvent()
}

func TestDetachedRouteCleanupAfterTunnelReplacement(t *testing.T) {
	ctx := t.Context()
	j := newGatewayJourney(t)
	j.provider.zones = []string{"zone"}
	j.provider.required = []string{"zone"}
	j.createService("apps", "shop", "10.42.0.11")
	route := j.createHTTPRoute("shop", "/", "shop", "apps")
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.readyConnector()
	j.checkGateway(1, metav1.ConditionTrue, "Programmed")
	j.requireNoError(j.r.Delete(ctx, route))
	const replacement = `{"id":"next","name":"cfg-1234","config_src":"cloudflare"}`
	const stale = `{"id":"old","name":"shop.example.com","type":"CNAME","comment":"cf-gateway.dev/gateway-uid=1234"}`
	const records = "/zones/zone/dns_records"
	denied := true
	created := false
	rechecked := false
	old := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = old })
	http.DefaultClient = &http.Client{Transport: localAPI(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		result := "{}"
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/abcd"):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"success":false}`)
			return w.Result(), nil
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/cfd_tunnel") && !created:
			result = "[]"
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/cfd_tunnel") && !created:
			created = true
			result = replacement
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/next"):
			result = replacement
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/next/token"):
			result = `"replacement-token"`
		case strings.HasSuffix(path, "/next/configurations"):
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			if gw.Annotations[tunnelHistory] != "next" {
				t.Fatal("published before recording replacement ID")
			}
		case r.Method == http.MethodGet && strings.HasSuffix(path, records):
			if denied {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"success":false}`)
				return w.Result(), nil
			}
			result = "[" + stale + "]"
		case r.Method == http.MethodGet && strings.HasSuffix(path, records+"/old"):
			rechecked = true
			result = strings.Replace(stale, "uid=1234", "uid=5678", 1)
		default:
			t.Fatalf("unexpected %s %s", r.Method, path)
		}
		fmt.Fprintf(w, `{"success":true,"result":%s,"result_info":{"total_pages":1}}`, result)
		return w.Result(), nil
	})}
	restart := func() {
		provider, err := cloudflare.New("test-token", "acct", map[string]string{"example.com": "zone"})
		j.requireNoError(err)
		j.r = &reconciler{Client: j.r.Client, reader: j.r.reader, config: j.r.config, provider: provider, events: j.recorder}
	}
	restart()
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	if _, err := j.r.Reconcile(ctx, req); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("denied zone error = %v", err)
	}
	gw := j.checkGateway(0, metav1.ConditionFalse, "Pending")
	if !created || gw.Annotations[tunnelHistory] != "next" || gw.Annotations[zoneHistory] != `["zone"]` {
		t.Fatalf("lost replacement or cleanup state: %v", gw.Annotations)
	}
	denied = false
	restart()
	j.readyConnector()
	j.get(gw)
	if !rechecked || gw.Annotations[tunnelHistory] != "next" || gw.Annotations[zoneHistory] != "[]" ||
		len(gw.Status.Addresses) != 1 || gw.Status.Addresses[0].Value != "next.cfargotunnel.com" {
		t.Fatalf("cleanup after restart: rechecked=%t annotations=%v status=%+v", rechecked, gw.Annotations, gw.Status)
	}
}
