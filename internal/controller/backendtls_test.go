package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

func newTestCA(t *testing.T) string {
	t.Helper()
	return sizedTestCA(t, 0)
}

func sizedTestCA(t *testing.T, sizeKiB int) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0)}
	if sizeKiB > 0 {
		// A 65-byte PEM line encodes 48 bytes. Leave room for the certificate and headers.
		cert.ExtraExtensions = []pkix.Extension{{Id: []int{1, 2, 3, 4}, Value: make([]byte, (sizeKiB-1)*1024*48/65)}}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func tlsPolicyFor(ns, name string) *v1.BackendTLSPolicy {
	return &v1.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Generation: 1},
		Spec: v1.BackendTLSPolicySpec{
			TargetRefs: []v1.LocalPolicyTargetReferenceWithSectionName{{LocalPolicyTargetReference: v1.LocalPolicyTargetReference{Kind: "Service", Name: v1.ObjectName(name)}}},
			Options:    map[v1.AnnotationKey]v1.AnnotationValue{"cf-gateway.dev/ca-pool": "append"},
			Validation: v1.BackendTLSPolicyValidation{Hostname: "service.internal", CACertificateRefs: []v1.LocalObjectReference{{Kind: "ConfigMap", Name: v1.ObjectName(name)}}},
		},
	}
}

func TestPrivateCAJourney(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	j.createService("apps", "svc", "10.42.0.10")
	route := j.createHTTPRoute("svc", "/secure", "svc", "apps")
	j.createService("apps", "public", "10.42.0.11")
	public := j.createHTTPRoute("public", "/", "public", "apps")
	p := tlsPolicyFor("apps", "svc")
	j.requireNoError(j.r.Create(ctx, p))
	foreign := []v1.PolicyAncestorStatus{
		{ControllerName: "other.io/controller", AncestorRef: v1.ParentReference{Name: "public"}, Conditions: []metav1.Condition{j.foreign}},
		{ControllerName: gateway.ControllerName, AncestorRef: v1.ParentReference{Name: "other"}, Conditions: []metav1.Condition{j.foreign}},
	}
	p.Status.Ancestors = foreign
	j.requireNoError(j.r.Status().Update(ctx, p))
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "svc"}, Data: map[string]string{"ca.crt": newTestCA(t)}}
	j.requireNoError(j.r.Create(ctx, cm))
	req := ctrl.Request{NamespacedName: j.gatewayKey}
	sync := func() {
		t.Helper()
		j.reconcile([]ctrl.Request{req}, j.gatewayKey)
	}
	wait := func(attached int32) {
		t.Helper()
		result, err := j.r.Reconcile(ctx, req)
		j.requireNoError(err)
		if result.RequeueAfter != resync {
			t.Fatalf("unexpected rollout requeue: %v", result)
		}
		if rule := j.checkIngress("/secure", "http_status:503"); len(rule.Origin) != 0 {
			t.Fatalf("interim origin = %v", rule.Origin)
		}
		j.checkGateway(attached, metav1.ConditionFalse, "Pending")
	}
	checkPolicy := func(status metav1.ConditionStatus, accepted, refs string) {
		t.Helper()
		j.get(p)
		a := p.Status.Ancestors
		if len(a) != 3 || !equality.Semantic.DeepEqual(a[:2], foreign) || a[2].ControllerName != gateway.ControllerName || a[2].AncestorRef.Name != "public" {
			t.Fatalf("ancestors = %+v", a)
		}
		c := checkJourneyCondition(t, a[2].Conditions, "Accepted", status, accepted, p.Generation)
		if c.LastTransitionTime.IsZero() {
			t.Fatal("missing policy transition time")
		}
		checkJourneyCondition(t, a[2].Conditions, "ResolvedRefs", status, refs, p.Generation)
	}
	m := metav1.ObjectMeta{Namespace: "connectors", Name: "cfg-1234"}
	checkPublished := func() {
		t.Helper()
		j.checkCA("/secure", "https://10.42.0.10:8080", "svc", string(p.Spec.Validation.Hostname), cm.Data["ca.crt"])
	}
	wait(2)
	j.checkIngress("/", "http://10.42.0.11:8080")
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	j.readyConnector()
	checkPublished()
	d := &appsv1.Deployment{ObjectMeta: m}
	j.get(d)
	d.Status.TerminatingReplicas = new(int32(1))
	j.requireNoError(j.r.Status().Update(ctx, d))
	sync()
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	checkPublished()
	d.Status.AvailableReplicas = 0
	d.Status.ReadyReplicas = 0
	j.requireNoError(j.r.Status().Update(ctx, d))
	sync()
	checkPublished()
	j.readyConnector()

	old := metav1.NewTime(time.Unix(1700000100, 0))
	meta.FindStatusCondition(p.Status.Ancestors[2].Conditions, "Accepted").LastTransitionTime = old
	j.requireNoError(j.r.Status().Update(ctx, p))
	p.Generation++
	j.requireNoError(j.r.Update(ctx, p))
	second := tlsPolicyFor("apps", "public")
	j.requireNoError(j.r.Create(ctx, second))
	cm2 := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "public"}, Data: map[string]string{"ca.crt": cm.Data["ca.crt"]}}
	j.requireNoError(j.r.Create(ctx, cm2))
	sync()
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	if !meta.FindStatusCondition(p.Status.Ancestors[2].Conditions, "Accepted").LastTransitionTime.Equal(&old) {
		t.Fatal("unchanged policy acceptance reset transition time")
	}
	j.checkIngress("/", "http_status:503")
	j.readyConnector()
	nextCA := newTestCA(t)
	cm.Data["ca.crt"] += nextCA
	j.requireNoError(j.r.Update(ctx, cm))
	j.provider.tokenErr = errors.New("sensitive")
	if _, err := j.r.Reconcile(ctx, req); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("token failure = %v", err)
	}
	j.checkIngress("/secure", "https://10.42.0.10:8080")
	j.checkIngress("/", "https://10.42.0.11:8080")
	j.provider.tokenErr = nil
	sync()
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	checkPublished()
	j.get(d)
	d.Status.TerminatingReplicas = new(int32(1))
	j.requireNoError(j.r.Status().Update(ctx, d))
	p.Spec.Validation.Hostname = "new.internal"
	p.Generation++
	j.requireNoError(j.r.Update(ctx, p))
	j.r = &reconciler{Client: j.r.Client, reader: j.r.reader, events: j.r.events, provider: j.provider, config: j.r.config}
	sync()
	j.checkGateway(2, metav1.ConditionFalse, "Pending")
	checkPublished()
	j.checkIngress("/", "https://10.42.0.11:8080")
	j.requireNoError(j.r.Delete(ctx, public))
	sync()
	if len(j.provider.rules) != 2 {
		t.Fatalf("withdrawn sibling during rollout: %+v", j.provider.rules)
	}
	j.checkIngress("/", "http_status:404")
	j.readyConnector()
	checkPublished()
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")

	cm.Data["ca.crt"] = nextCA
	j.requireNoError(j.r.Update(ctx, cm))
	wait(1)
	j.readyConnector()
	checkPublished()
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	j.requireNoError(j.r.Delete(ctx, cm))
	sync()
	checkPolicy(metav1.ConditionFalse, "NoValidCACertificate", "InvalidCACertificateRef")
	if meta.FindStatusCondition(p.Status.Ancestors[2].Conditions, "Accepted").LastTransitionTime.Equal(&old) {
		t.Fatal("status change retained previous transition time")
	}
	j.checkRoute(route, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	j.checkIngress("/secure", "http_status:500")
	cm.ResourceVersion = ""
	j.requireNoError(j.r.Create(ctx, cm))
	sync()
	j.checkIngress("/secure", "http_status:503")
	j.readyConnector()
	checkPublished()
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	p.Spec.Validation.CACertificateRefs[0].Kind = "Secret"
	j.requireNoError(j.r.Update(ctx, p))
	sync()
	checkPolicy(metav1.ConditionFalse, "NoValidCACertificate", "InvalidKind")
	j.checkIngress("/secure", "http_status:500")
	p.Spec.Validation.CACertificateRefs[0].Kind = "ConfigMap"
	j.requireNoError(j.r.Update(ctx, p))
	j.requireNoError(j.r.Delete(ctx, route))
	sync()
	j.get(p)
	if !equality.Semantic.DeepEqual(p.Status.Ancestors, foreign) {
		t.Fatalf("stale status: %+v", p.Status)
	}
	j.createHTTPRoute("svc", "/secure", "svc", "apps")
	sync()
	checkPolicy(metav1.ConditionTrue, "Accepted", "ResolvedRefs")
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	j.requireNoError(j.r.Delete(ctx, gw))
	sync()
	j.get(p)
	if !equality.Semantic.DeepEqual(p.Status.Ancestors, foreign) {
		t.Fatalf("deleted Gateway status: %+v", p.Status)
	}
}

func otherPolicyAncestors(n int, condition metav1.Condition) []v1.PolicyAncestorStatus {
	ancestors := make([]v1.PolicyAncestorStatus, n)
	for i := range ancestors {
		ancestors[i] = v1.PolicyAncestorStatus{
			ControllerName: "other.io/controller",
			AncestorRef:    v1.ParentReference{Name: v1.ObjectName(fmt.Sprintf("other-%d", i))},
			Conditions:     []metav1.Condition{condition},
		}
	}
	return ancestors
}

func TestPolicyAncestorLimit(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	j.createService("apps", "svc", "10.42.0.10")
	route := j.createHTTPRoute("svc", "/", "svc", "apps")
	p := systemPolicy("svc")
	j.requireNoError(j.r.Create(ctx, p))
	p.Status.Ancestors = otherPolicyAncestors(16, j.foreign)
	j.requireNoError(j.r.Status().Update(ctx, p))
	before := p.ResourceVersion
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.get(p)
	if p.ResourceVersion != before {
		t.Fatalf("rewrote full ancestors: %+v", p.Status)
	}
	j.checkIngress("/", "http_status:500")
	checkCapacityWarning := func(kind string) {
		t.Helper()
		select {
		case event := <-j.recorder.Events:
			if !strings.HasPrefix(event, "Warning PolicyStatusFull") || !strings.Contains(event, kind) || !strings.Contains(event, "apps/svc") {
				t.Errorf("capacity warning = %q", event)
			}
		default:
			t.Error("missing policy capacity warning")
		}
	}
	checkCapacityWarning("ancestor")
	other := p.Status.DeepCopy().Ancestors[1:]
	var foreign []metav1.Condition
	for i := range 7 {
		c := j.foreign
		c.Type = fmt.Sprintf("platform.example.com/Check%d", i)
		foreign = append(foreign, c)
	}
	p.Status.Ancestors[0] = v1.PolicyAncestorStatus{
		ControllerName: gateway.ControllerName, AncestorRef: v1.ParentReference{Name: "public"}, Conditions: foreign,
	}
	j.requireNoError(j.r.Status().Update(ctx, p))
	before = p.ResourceVersion
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.get(p)
	if p.ResourceVersion != before {
		t.Errorf("wrote overflowing ancestor conditions: %+v", p.Status.Ancestors[0])
	}
	j.checkIngress("/", "http_status:500")
	refs := j.checkRoute(route, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	if !strings.Contains(refs.Message, "Gateway events") || !strings.Contains(refs.Message, "apps/svc") {
		t.Errorf("missing policy or event guidance in route status: %s", refs.Message)
	}
	checkCapacityWarning("condition")
	p.Status.Ancestors[0].Conditions = foreign[:6]
	j.requireNoError(j.r.Status().Update(ctx, p))
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.get(p)
	p.Generation++
	j.requireNoError(j.r.Update(ctx, p))
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.get(p)
	if len(p.Status.Ancestors) != 16 || !equality.Semantic.DeepEqual(other, p.Status.Ancestors[1:]) {
		t.Fatalf("changed unrelated ancestors: %+v", p.Status)
	}
	conditions := p.Status.Ancestors[0].Conditions
	if len(conditions) != 8 || !equality.Semantic.DeepEqual(foreign[:6], conditions[:6]) {
		t.Fatalf("changed unrelated conditions: %+v", conditions)
	}
	checkJourneyCondition(t, conditions, "Accepted", metav1.ConditionTrue, "Accepted", p.Generation)
	checkJourneyCondition(t, conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", p.Generation)
	j.checkIngress("/", "https://10.42.0.10:8080")
}

type caReadProbe struct {
	client.Reader
	reads []client.ObjectKey
	fail  string
}

func (p *caReadProbe) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.ConfigMap); ok {
		p.reads = append(p.reads, key)
		if key.Name == p.fail {
			return apierrors.NewForbidden(corev1.Resource("configmaps"), key.Name, errors.New("sensitive read failure"))
		}
	}
	return p.Reader.Get(ctx, key, obj, opts...)
}

func TestCAReadsRequireAttachmentAndPermission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	j.createService("apps", "live", "10.42.0.10")
	live := j.createHTTPRoute("live", "/live", "live", "apps")
	j.createService("payments", "billing", "10.42.0.11")
	denied := j.createHTTPRoute("billing", "/billing", "billing", "payments")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("payments", "billing")))
	j.createService("apps", "detached", "10.42.0.12")
	detached := j.createHTTPRoute("detached", "/detached", "detached", "apps")
	detached.Spec.ParentRefs[0].SectionName = new(v1.SectionName("absent"))
	j.requireNoError(j.r.Update(ctx, detached))
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "detached")))
	external := j.createService("apps", "external", "")
	external.Spec.Type, external.Spec.ExternalName = corev1.ServiceTypeExternalName, "denied.example.com"
	j.requireNoError(j.r.Update(ctx, external))
	j.createHTTPRoute("external", "/external", "external", "apps")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "external")))
	missing := tlsPolicyFor("apps", "missing")
	j.createHTTPRoute("missing", "/missing", "missing", "apps")
	j.requireNoError(j.r.Create(ctx, missing))
	j.reconcile(routeRequests(live), j.gatewayKey)
	j.checkIngress("/live", "http://10.42.0.10:8080")
	j.requireNoError(j.r.Delete(ctx, live))
	j.createService("apps", "invalid", "10.42.0.13")
	j.createHTTPRoute("invalid", "/invalid", "invalid", "apps")
	invalid := tlsPolicyFor("apps", "invalid")
	invalid.Spec.Options = nil
	j.requireNoError(j.r.Create(ctx, invalid))
	j.createService("apps", "contested", "10.42.0.14")
	j.createHTTPRoute("contested", "/contested", "contested", "apps")
	j.requireNoError(j.r.Create(ctx, systemPolicy("contested")))
	for i := range 24 {
		loser := tlsPolicyFor("apps", fmt.Sprintf("loser-%d", i))
		loser.Spec.TargetRefs[0].Name = "contested"
		j.requireNoError(j.r.Create(ctx, loser))
	}
	probe := &caReadProbe{Reader: j.r.reader, fail: "billing"}
	j.r.reader = probe
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if len(probe.reads) > 0 {
		t.Errorf("unexpected CA reads: %v", probe.reads)
	}
	j.checkIngress("/live", "http_status:404")
	j.requireNoError(err)
	j.checkRoute(denied, metav1.ConditionFalse, "RefNotPermitted")
	for _, p := range []*v1.BackendTLSPolicy{invalid, tlsPolicyFor("apps", "loser-0")} {
		j.get(p)
		if len(p.Status.Ancestors) != 1 {
			t.Fatalf("policy status: %+v", p.Status)
		}
		checkJourneyCondition(t, p.Status.Ancestors[0].Conditions, "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", p.Generation)
	}
	j.get(missing)
	if len(missing.Status.Ancestors) != 1 {
		t.Fatalf("missing target ancestors: %+v", missing.Status.Ancestors)
	}
	checkJourneyCondition(t, missing.Status.Ancestors[0].Conditions, "Accepted", metav1.ConditionFalse, "TargetNotFound", missing.Generation)
}

func TestCAReadsRequireSelectedPort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	svc := j.createService("apps", "svc", "10.42.0.10")
	svc.Spec.Ports[0].Name = "web"
	svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: "other", Port: 8443})
	j.requireNoError(j.r.Update(ctx, svc))
	route := j.createHTTPRoute("svc", "/", "svc", "apps")
	whole := tlsPolicyFor("apps", "svc")
	loser := whole.DeepCopy()
	loser.Name = "zzz"
	named := systemPolicy("svc")
	named.Name = "named"
	named.Spec.TargetRefs[0].SectionName = new(v1.SectionName("web"))
	for _, p := range []*v1.BackendTLSPolicy{whole, loser, named} {
		j.requireNoError(j.r.Create(ctx, p))
	}
	probe := &caReadProbe{Reader: j.r.reader, fail: "svc"}
	j.r.reader = probe
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if len(probe.reads) != 0 || err != nil {
		t.Fatalf("shadowed CA reads = %v, reconcile error = %v", probe.reads, err)
	}
	j.checkIngress("/", "https://10.42.0.10:8080")
	j.checkRoute(route, metav1.ConditionTrue, "ResolvedRefs")
	for _, p := range []*v1.BackendTLSPolicy{whole, loser} {
		j.get(p)
		if len(p.Status.Ancestors) != 1 {
			t.Fatalf("policy %s status = %+v", p.Name, p.Status)
		}
		checkJourneyCondition(t, p.Status.Ancestors[0].Conditions, "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", p.Generation)
	}
	checkJourneyCondition(t, whole.Status.Ancestors[0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", whole.Generation)
	checkJourneyCondition(t, loser.Status.Ancestors[0].Conditions, "Accepted", metav1.ConditionFalse, "Conflicted", loser.Generation)

	rule := &route.Spec.Rules[0]
	other := rule.BackendRefs[0]
	other.Port, other.Weight = new(v1.PortNumber(8443)), new(int32(0))
	rule.BackendRefs = append(rule.BackendRefs, other)
	j.requireNoError(j.r.Update(ctx, route))
	_, err = j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if len(probe.reads) != 1 || probe.reads[0] != client.ObjectKeyFromObject(whole) || err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("selected CA reads = %v, reconcile error = %v", probe.reads, err)
	}
	j.checkRoute(route, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	j.get(whole)
	checkJourneyCondition(t, whole.Status.Ancestors[0].Conditions, "Accepted", metav1.ConditionFalse, "NoValidCACertificate", whole.Generation)
	checkJourneyCondition(t, whole.Status.Ancestors[0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "InvalidCACertificateRef", whole.Generation)
}

func TestCAReadFailureWithdrawsPlaintextAndUpdatesSiblings(t *testing.T) {
	t.Parallel()
	var logs strings.Builder
	ctx := ctrl.LoggerInto(t.Context(), funcr.New(func(_, line string) { logs.WriteString(line) }, funcr.Options{}))
	j := newGatewayJourney(t)
	j.createService("apps", "billing", "10.42.0.10")
	billing := j.createHTTPRoute("billing", "/billing", "billing", "apps")
	removed := j.createHTTPRoute("remove", "/remove", "billing", "apps")
	j.createService("apps", "secure", "10.42.0.11")
	j.createHTTPRoute("secure", "/secure", "secure", "apps")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "secure")))
	for _, name := range []string{"billing", "secure"} {
		j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name}, Data: map[string]string{"ca.crt": newTestCA(t)}}))
	}
	j.reconcile(routeRequests(billing), j.gatewayKey)
	j.readyConnector()
	j.checkIngress("/billing", "http://10.42.0.10:8080")
	j.checkIngress("/remove", "http://10.42.0.10:8080")
	j.requireNoError(j.r.Delete(ctx, removed))
	p := tlsPolicyFor("apps", "billing")
	p.Spec.Validation.Hostname = "billing.internal"
	j.requireNoError(j.r.Create(ctx, p))
	probe := &caReadProbe{Reader: j.r.reader, fail: "billing"}
	j.r.reader = probe
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if err == nil || strings.Contains(err.Error(), "sensitive") || !strings.Contains(err.Error(), "ConfigMap") {
		t.Errorf("expected sanitized retry error, got %v", err)
	}
	j.checkIngress("/billing", "http_status:500")
	j.checkIngress("/remove", "http_status:404")
	j.checkIngress("/secure", "https://10.42.0.11:8080")
	j.checkRoute(billing, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	j.checkGateway(2, metav1.ConditionTrue, "Programmed")
	j.get(p)
	if len(p.Status.Ancestors) != 1 {
		t.Fatalf("policy ancestors: %+v", p.Status.Ancestors)
	}
	checkJourneyCondition(t, p.Status.Ancestors[0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "InvalidCACertificateRef", p.Generation)
	for label, msg := range map[string]string{
		"policy": meta.FindStatusCondition(p.Status.Ancestors[0].Conditions, "ResolvedRefs").Message,
		"log":    logs.String(),
		"retry":  fmt.Sprint(err),
	} {
		if !strings.Contains(msg, "read") || !strings.Contains(msg, "apps/billing") || !strings.Contains(msg, "Forbidden") || strings.Contains(msg, "sensitive") {
			t.Errorf("%s = %q", label, msg)
		}
	}
	probe.fail = ""
	j.reconcile(routeRequests(billing), j.gatewayKey)
	j.checkIngress("/billing", "http_status:503")
	j.readyConnector()
	for _, svc := range []struct{ name, url, sni string }{
		{"billing", "https://10.42.0.10:8080", "billing.internal"},
		{"secure", "https://10.42.0.11:8080", "service.internal"},
	} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: svc.name}}
		j.get(cm)
		j.checkCA("/"+svc.name, svc.url, svc.name, svc.sni, cm.Data["ca.crt"])
	}
	j.checkRoute(billing, metav1.ConditionTrue, "ResolvedRefs")
}

func (j *gatewayJourney) checkCA(route, url, name, sni, ca string) {
	j.t.Helper()
	file, key := digestName("apps/"+name), digestName(ca)
	rule := j.checkIngress(route, url)
	if rule.Origin["caPool"] != "/etc/cf-gateway/ca/"+file || rule.Origin["originServerName"] != sni || len(rule.Origin) != 2 {
		j.t.Fatalf("TLS origin = %+v", rule.Origin)
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: "cfg-1234"}}
	j.get(d)
	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.Name != caVolume || v.Secret == nil {
			continue
		}
		for _, item := range v.Secret.Items {
			if item.Path != file || item.Key != key {
				continue
			}
			s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: v.Secret.SecretName}}
			j.get(s)
			if string(s.Data[key]) != ca || s.Immutable == nil || !*s.Immutable || string(s.UID) != d.Spec.Template.Annotations[caUID] {
				j.t.Fatalf("unverified CA revision for %s", name)
			}
			return
		}
	}
	j.t.Fatalf("missing projection %s from %s", file, key)
}

type failingMountReader struct{ client.Reader }

func (p failingMountReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.SecretList); ok {
		return errors.New("sensitive list error")
	}
	return p.Reader.List(ctx, list, opts...)
}

func TestIngressAndCAMountErrors(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	j.createService("apps", "svc", "10.42.0.10")
	j.createHTTPRoute("svc", "/", "svc", "apps")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "svc")))
	j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "svc"}, Data: map[string]string{"ca.crt": newTestCA(t)}}))
	j.r.reader = failingMountReader{j.r.reader}
	j.provider.syncErr = errors.New("sensitive publish error")
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if err == nil || !strings.Contains(err.Error(), "CA mounts") || !strings.Contains(err.Error(), "Cloudflare ingress") || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("combined sanitized error: %v", err)
	}
	j.checkIngress("/", "http_status:503")
}

func TestDeployedCAHasPriorityAcrossNamespaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	j := newGatewayJourney(t)
	gw := &v1.Gateway{}
	j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
	gw.Spec.Listeners[0].Hostname = nil
	j.requireNoError(j.r.Update(ctx, gw))
	j.createService("apps", "live", "10.42.0.10")
	live := j.createHTTPRoute("live", "/", "live", "apps")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "live")))
	j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "live"}, Data: map[string]string{"ca.crt": sizedTestCA(t, 300)}}))
	j.reconcile(routeRequests(live), j.gatewayKey)
	j.readyConnector()
	j.checkIngress("/", "https://10.42.0.10:8080")
	j.createService("payments", "billing", "10.42.0.11")
	billing := j.createHTTPRoute("billing", "/", "billing", "payments")
	billing.Spec.Hostnames = []v1.Hostname{"billing-long.example.com"}
	j.requireNoError(j.r.Update(ctx, billing))
	j.requireNoError(j.r.Create(ctx, &v1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "allow-apps"},
		Spec: v1.ReferenceGrantSpec{
			From: []v1.ReferenceGrantFrom{{Group: v1.GroupName, Kind: "HTTPRoute", Namespace: "apps"}},
			To:   []v1.ReferenceGrantTo{{Kind: "Service"}},
		},
	}))
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("payments", "billing")))
	j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "payments", Name: "billing"}, Data: map[string]string{"ca.crt": sizedTestCA(t, 300)}}))
	j.r = &reconciler{Client: j.r.Client, reader: j.r.reader, events: j.r.events, provider: j.provider, config: j.r.config}
	j.reconcile(routeRequests(billing), j.gatewayKey)
	j.checkIngress("/", "https://10.42.0.10:8080")
	cond := j.checkRoute(billing, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	if strings.Contains(cond.Message, "payments/") {
		t.Fatalf("foreign diagnostic: %q", cond.Message)
	}
	j.requireNoError(j.r.Delete(ctx, live))
	j.reconcile(routeRequests(billing), j.gatewayKey)
	j.checkRoute(billing, metav1.ConditionTrue, "ResolvedRefs")
	j.readyConnector()
	for _, rule := range j.provider.rules {
		if rule.Hostname == "billing-long.example.com" && rule.Service == "https://10.42.0.11:8080" {
			return
		}
	}
	t.Fatal("freed budget did not admit billing")
}

func TestCARecheckWithInactiveBackends(t *testing.T) {
	t.Parallel()
	j := newGatewayJourney(t)
	ctx := t.Context()
	route := j.createHTTPRoute("fanout", "/", "live", "apps")
	rule := &route.Spec.Rules[0]
	live := rule.BackendRefs[0]
	rule.BackendRefs = nil
	for i := range 15 {
		name := fmt.Sprintf("inactive-%d", i)
		ref := live
		ref.Name = v1.ObjectName(name)
		ref.Weight = new(int32(0))
		j.createService("apps", name, fmt.Sprintf("10.42.0.%d", i+1))
		j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", name)))
		rule.BackendRefs = append(rule.BackendRefs, ref)
	}
	j.createService("apps", "live", "10.42.0.16")
	j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "live")))
	rule.BackendRefs = append(rule.BackendRefs, live)
	j.requireNoError(j.r.Update(ctx, route))
	reads := map[string]int{}
	stable := sizedTestCA(t, 300)
	j.r.reader = interceptor.NewClient(j.r.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			cm, ok := obj.(*corev1.ConfigMap)
			if !ok {
				return c.Get(ctx, key, obj, opts...)
			}
			reads[key.Name]++
			ca := stable
			if key.Name != "live" || reads[key.Name] == 2 {
				ca = sizedTestCA(t, 300)
			}
			cm.Namespace, cm.Name = key.Namespace, key.Name
			cm.BinaryData = map[string][]byte{"ca.crt": []byte(ca), "other": make([]byte, (1<<20)-len(ca))}
			return nil
		},
	})
	_, err := j.r.Reconcile(ctx, ctrl.Request{NamespacedName: j.gatewayKey})
	if err == nil || !strings.Contains(err.Error(), "apps/live") || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("retry error: %v", err)
	}
	j.checkIngress("/", "http_status:500")
	j.checkRoute(route, metav1.ConditionFalse, "BackendTLSPolicyInvalid")
	if len(reads) != 16 || reads["live"] != 2 {
		t.Fatalf("CA reads: %v", reads)
	}
	for name, n := range reads {
		if name != "live" && n != 1 {
			t.Errorf("inactive reads: %v", reads)
		}
	}
	j.reconcile(routeRequests(route), j.gatewayKey)
	j.checkIngress("/", "http_status:503")
	j.readyConnector()
	j.checkCA("/", "https://10.42.0.16:8080", "live", "service.internal", stable)
}
