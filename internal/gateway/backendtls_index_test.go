package gateway

import (
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestBackendTLSRepeatedPort(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, 0))
	policy := &s.BackendTLSPolicies[0]
	policy.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("web"))
	missing := policy.Spec.TargetRefs[0]
	missing.Name = "missing"
	policy.Spec.TargetRefs = append(policy.Spec.TargetRefs, missing)
	service := &s.Services[0]
	key := objectKey(service)
	tls := newBackendTLS(s)
	first := tls.forService(key, service, 8080)["web"]
	if first == nil || first.policy != policy {
		t.Fatalf("first winner = %+v", first)
	}
	other := key
	other.Name = "missing"
	tls.forService(other, nil, 8080)
	checkCondition(t, tls.routePolicies[policy], "ResolvedRefs", metav1.ConditionFalse, "TargetNotFound", 7)

	clear(tls.routePolicies)
	again := tls.forService(key, service, 8080)["web"]
	checkCondition(t, tls.routePolicies[policy], "Accepted", metav1.ConditionFalse, "Invalid", 7)
	checkCondition(t, tls.routePolicies[policy], "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", 7)
	if first != again {
		t.Fatal("repeated Service port resolved the winner twice")
	}
}

func TestBackendTLSRepeatedPortAttachment(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, 0))
	p := s.BackendTLSPolicies[0].DeepCopy()
	p.Name = "web"
	p.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("web"))
	p.Spec.Validation.Hostname = "web.internal"
	conflict := p.DeepCopy()
	conflict.Name = "z"
	missing := p.DeepCopy()
	missing.Name = "missing"
	missing.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("gone"))
	multi := missing.DeepCopy()
	multi.Name = "z-multi"
	multi.Spec.TargetRefs = append(multi.Spec.TargetRefs, s.BackendTLSPolicies[0].Spec.TargetRefs[0])
	s.BackendTLSPolicies = append(s.BackendTLSPolicies, *conflict, *missing, *p, *multi)
	detached := httpRoute("detached", "else.example.com", "/", gatewayv1.PathMatchPathPrefix, "absent", "app")
	s.HTTPRoutes = append([]gatewayv1.HTTPRoute{detached}, s.HTTPRoutes...)
	res := Compile(s)
	checkCondition(t, res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])], "Accepted", metav1.ConditionTrue, "Accepted", 7)
	checkCondition(t, res.BackendTLSPolicies[objectKey(p)], "Accepted", metav1.ConditionTrue, "Accepted", 7)
	checkCondition(t, res.BackendTLSPolicies[objectKey(conflict)], "Accepted", metav1.ConditionFalse, "Conflicted", 7)
	checkCondition(t, res.BackendTLSPolicies[objectKey(missing)], "Accepted", metav1.ConditionFalse, "TargetNotFound", 7)
	checkCondition(t, res.BackendTLSPolicies[objectKey(multi)], "Accepted", metav1.ConditionFalse, "Conflicted", 7)
	checkCondition(t, res.BackendTLSPolicies[objectKey(multi)], "ResolvedRefs", metav1.ConditionFalse, "TargetNotFound", 7)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Origin["originServerName"] != "web.internal" {
		t.Fatalf("wrong winner on attached route: %+v", rule)
	}
}

func BenchmarkBackendTLSPorts(b *testing.B) {
	for _, tc := range []struct{ ports, refs int }{{1, 1}, {1, 256}, {256, 256}, {256, 512}} {
		b.Run(fmt.Sprintf("%d-ports/%d-refs", tc.ports, tc.refs), func(b *testing.B) {
			s := tlsSnapshot("")
			service := &s.Services[0]
			service.Spec.Ports = nil
			base := s.BackendTLSPolicies[0]
			base.Spec.Options = nil
			base.Spec.Validation = gatewayv1.BackendTLSPolicyValidation{Hostname: "app.internal", WellKnownCACertificates: new(gatewayv1.WellKnownCACertificatesSystem)}
			s.BackendTLSPolicies = nil
			for i := range tc.ports {
				name := fmt.Sprintf("port-%d", i)
				service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Name: name, Port: int32(8080 + i)})
				p := base.DeepCopy()
				p.Name = name
				p.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName(name))
				s.BackendTLSPolicies = append(s.BackendTLSPolicies, *p)
			}
			key := objectKey(service)
			b.ReportAllocs()
			for b.Loop() {
				tls := newBackendTLS(s)
				for i := range tc.refs {
					tls.forService(key, service, gatewayv1.PortNumber(8080+i%tc.ports))
				}
				if len(tls.routePolicies) != tc.ports {
					b.Fatal("missing policy status")
				}
			}
		})
	}
}
