package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func testCertificate(t *testing.T, isCA bool, usage x509.KeyUsage) string {
	t.Helper()
	return paddedCertificate(t, isCA, usage, 0)
}

func paddedCertificate(t *testing.T, isCA bool, usage x509.KeyUsage, padding int) string {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), BasicConstraintsValid: true, IsCA: isCA, KeyUsage: usage,
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0)}
	if padding > 0 {
		cert.ExtraExtensions = []pkix.Extension{{Id: []int{1, 2, 3, 4}, Value: make([]byte, padding)}}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func tlsSnapshot(ca string) Snapshot {
	s := fixture(httpListener("http", ""))
	s.HTTPRoutes = []gatewayv1.HTTPRoute{httpRoute("app", "shop.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "app")}
	s.Services = []corev1.Service{service("infra", "app", 8080)}
	s.Services[0].Spec.Ports[0].Name = "web"
	s.ConfigMaps = []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "trust"}, Data: map[string]string{"ca.crt": ca}}}
	s.BackendTLSPolicies = []gatewayv1.BackendTLSPolicy{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "policy", Generation: 7},
		Spec: gatewayv1.BackendTLSPolicySpec{
			TargetRefs: []gatewayv1.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayv1.LocalPolicyTargetReference{Kind: "Service", Name: "app"},
			}},
			Options:    map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"cf-gateway.dev/ca-pool": "append"},
			Validation: gatewayv1.BackendTLSPolicyValidation{Hostname: "app.internal", CACertificateRefs: []gatewayv1.LocalObjectReference{{Kind: "ConfigMap", Name: "trust"}}},
		},
	}}
	return s
}

func TestBackendTLSPrivateCA(t *testing.T) {
	first, second := testCertificate(t, true, x509.KeyUsageCertSign), testCertificate(t, true, 0)
	s := tlsSnapshot("")
	r := &s.HTTPRoutes[0]
	r.Annotations = map[string]string{
		AnnotationPrefix + "backend-protocol": "http", AnnotationPrefix + "no-tls-verify": "true",
		AnnotationPrefix + "origin-server-name": "wrong.example.com", AnnotationPrefix + "http-host-header": "shop.example.com",
		AnnotationPrefix + "connect-timeout": "7s",
	}
	for _, bundle := range []string{first + second, second} {
		raw := "\n" + strings.ReplaceAll(bundle+bundle, "\n", "\r\n") + "\t"
		s.ConfigMaps[0].Data["ca.crt"] = raw + strings.Repeat(" ", (1<<20)-len(raw))
		res := Compile(s)
		key := fmt.Sprintf("%x.crt", sha256.Sum256([]byte("infra/trust")))
		rule := matchRule(t, res.Rules, "shop.example.com", "/")
		want := map[string]any{"originServerName": "app.internal", "httpHostHeader": "shop.example.com", "connectTimeout": "7s", "caPool": "/etc/cf-gateway/ca/" + key}
		if rule.Service != "https://10.96.0.27:8080" || !reflect.DeepEqual(rule.Origin, want) || len(res.CABundles) != 1 || string(res.CABundles[key]) != bundle {
			t.Fatalf("rule = %+v, bundle count = %d", rule, len(res.CABundles))
		}
		conds := res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])]
		checkCondition(t, conds, "Accepted", metav1.ConditionTrue, "Accepted", 7)
		checkCondition(t, conds, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 7)
		checkCondition(t, res.HTTPRoutes[objectKey(r)][0].Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 3)
	}
}

func TestBackendTLSPortAndConflict(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, x509.KeyUsageCertSign))
	s.Services[0].Spec.Ports = append(s.Services[0].Spec.Ports, corev1.ServicePort{Name: "other", Port: 8443})
	other := httpRoute("other", "other.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "app")
	other.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(8443))
	s.HTTPRoutes = append(s.HTTPRoutes, other)
	s.HTTPRoutes[0].Annotations = map[string]string{
		AnnotationPrefix + "proxy-ssl-verify": "off", AnnotationPrefix + "match-sni-to-host": "true",
		AnnotationPrefix + "http-host-header": "shop.example.com:443",
		AnnotationPrefix + "http2-origin":     "true", AnnotationPrefix + "tls-timeout": "7s",
	}
	for i, name := range []string{"aaa-new", "yyy", "xxx"} {
		p := s.BackendTLSPolicies[0].DeepCopy()
		p.Name = name
		p.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
		if i == 0 {
			p.CreationTimestamp = metav1.NewTime(time.Unix(20, 0))
		}
		p.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("web"))
		p.Spec.Options = nil
		p.Spec.Validation = gatewayv1.BackendTLSPolicyValidation{Hostname: gatewayv1.PreciseHostname(name + ".internal"), WellKnownCACertificates: new(gatewayv1.WellKnownCACertificatesSystem)}
		s.BackendTLSPolicies = append(s.BackendTLSPolicies, *p)
	}
	res := Compile(s)
	rule := matchRule(t, res.Rules, "shop.example.com", "/")
	if rule.Service != "https://10.96.0.27:8080" || !reflect.DeepEqual(rule.Origin, map[string]any{
		"originServerName": "xxx.internal", "httpHostHeader": "shop.example.com:443",
		"http2Origin": true, "tlsTimeout": "7s",
	}) {
		t.Fatalf("wrong winner or TLS override applied: %+v", rule)
	}
	if other := matchRule(t, res.Rules, "other.example.com", "/"); other.Origin["caPool"] == nil || other.Origin["originServerName"] != "app.internal" {
		t.Fatalf("other port = %+v", other)
	}
	whole := objectKey(&s.BackendTLSPolicies[0])
	checkCondition(t, res.BackendTLSPolicies[whole], "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 7)
	slices.Reverse(s.HTTPRoutes)
	if !reflect.DeepEqual(Compile(s), res) {
		t.Fatal("route order changed result")
	}
	for _, i := range []int{1, 2} {
		checkCondition(t, res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[i])], "Accepted", metav1.ConditionFalse, "Conflicted", 7)
	}
	slices.Reverse(s.BackendTLSPolicies)
	if !reflect.DeepEqual(Compile(s), res) {
		t.Fatal("order changed result")
	}
	s.BackendTLSPolicies[0].Spec.Validation.Hostname = ""
	if rule := matchRule(t, Compile(s).Rules, "shop.example.com", "/"); rule.Service != badUpstream {
		t.Fatalf("invalid winner fell through: %+v", rule)
	}
}

func fullPolicyAncestors() []gatewayv1.PolicyAncestorStatus {
	ancestors := make([]gatewayv1.PolicyAncestorStatus, 16)
	for i := range ancestors {
		ancestors[i] = gatewayv1.PolicyAncestorStatus{
			ControllerName: "other.io/controller",
			AncestorRef:    gatewayv1.ParentReference{Name: gatewayv1.ObjectName(fmt.Sprintf("other-%d", i))},
			Conditions: []metav1.Condition{{
				Type: "other.io/Monitored", Status: metav1.ConditionTrue, Reason: "Ready",
				Message: "Monitoring is running", LastTransitionTime: metav1.NewTime(time.Unix(1_700_000_000, 0)),
			}},
		}
	}
	return ancestors
}

func TestBackendTLSInvalid(t *testing.T) {
	ca := testCertificate(t, true, x509.KeyUsageCertSign)
	for _, tc := range []struct {
		name, accepted, refs string
		change               func(*Snapshot)
	}{
		{"missing ConfigMap", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) { s.ConfigMaps = nil }},
		{"wrong namespace", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) { s.ConfigMaps[0].Namespace = "other" }},
		{"missing key", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) { s.ConfigMaps[0].Data = nil }},
		{"unknown type", "NoValidCACertificate", "InvalidKind", func(s *Snapshot) { s.BackendTLSPolicies[0].Spec.Validation.CACertificateRefs[0].Kind = "Secret" }},
		{"PEM key", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) {
			s.ConfigMaps[0].Data["ca.crt"] += "-----BEGIN PRIVATE KEY-----\nAQID\n-----END PRIVATE KEY-----\n"
		}},
		{"skipped garbage", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) { s.ConfigMaps[0].Data["ca.crt"] = "-----BEGIN CERTIFICATE-----\ninvalid\n" + ca }},
		{"oversized raw CA", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) { s.ConfigMaps[0].Data["ca.crt"] = ca + strings.Repeat(" ", 1<<20) }},
		{"bad DER", "NoValidCACertificate", "InvalidCACertificateRef", func(s *Snapshot) {
			s.ConfigMaps[0].Data["ca.crt"] = "-----BEGIN CERTIFICATE-----\nAQID\n-----END CERTIFICATE-----\n"
		}},
		{"PEM headers", "NoValidCACertificate", "InvalidCACertificateContent", func(s *Snapshot) {
			s.ConfigMaps[0].Data["ca.crt"] = strings.Replace(ca, "\n", "\nSecret: sensitive\n\n", 1)
		}},
		{"no CertSign", "NoValidCACertificate", "InvalidCACertificateContent", func(s *Snapshot) {
			s.ConfigMaps[0].Data["ca.crt"] += testCertificate(t, true, x509.KeyUsageDigitalSignature)
		}},
		{"leaf", "NoValidCACertificate", "InvalidCACertificateContent", func(s *Snapshot) {
			s.ConfigMaps[0].Data["ca.crt"] = testCertificate(t, false, x509.KeyUsageDigitalSignature)
		}},
		{"all unknown types", "NoValidCACertificate", "InvalidKind", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Validation.CACertificateRefs = []gatewayv1.LocalObjectReference{{Kind: "Secret", Name: "first"}, {Kind: "Secret", Name: "second"}}
		}},
		{"mixed refs", "Invalid", "NotEvaluated", func(s *Snapshot) {
			v := &s.BackendTLSPolicies[0].Spec.Validation
			v.CACertificateRefs = append(v.CACertificateRefs, gatewayv1.LocalObjectReference{Kind: "ConfigMap", Name: "absent"})
		}},
		{"ambiguous trust", "Invalid", "NotEvaluated", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Validation.WellKnownCACertificates = new(gatewayv1.WellKnownCACertificatesSystem)
		}},
		{"SAN", "Invalid", "NotEvaluated", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Validation.SubjectAltNames = []gatewayv1.SubjectAltName{{Type: "Hostname", Hostname: "app.internal"}}
		}},
		{"bare private CA", "Invalid", "NotEvaluated", func(s *Snapshot) { s.BackendTLSPolicies[0].Spec.Options = nil }},
		{"wrong mode", "Invalid", "NotEvaluated", func(s *Snapshot) { s.BackendTLSPolicies[0].Spec.Options["cf-gateway.dev/ca-pool"] = "Append" }},
		{"extra option", "Invalid", "NotEvaluated", func(s *Snapshot) { s.BackendTLSPolicies[0].Spec.Options["example.com/extra"] = "on" }},
		{"append with System", "Invalid", "ResolvedRefs", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Validation = gatewayv1.BackendTLSPolicyValidation{Hostname: "app.internal", WellKnownCACertificates: new(gatewayv1.WellKnownCACertificatesSystem)}
		}},
		{"options", "Invalid", "NotEvaluated", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Options = map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"test": "value"}
		}},
		{"hostname", "Invalid", "NotEvaluated", func(s *Snapshot) { s.BackendTLSPolicies[0].Spec.Validation.Hostname = "*.example.com" }},
		{"unknown CA", "Invalid", "ResolvedRefs", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Spec.Validation = gatewayv1.BackendTLSPolicyValidation{Hostname: "app.internal", WellKnownCACertificates: new(gatewayv1.WellKnownCACertificatesType("Custom"))}
		}},
		{"multi-target", "Invalid", "NotEvaluated", func(s *Snapshot) {
			p := &s.BackendTLSPolicies[0].Spec
			p.TargetRefs = append(p.TargetRefs, p.TargetRefs[0])
			p.TargetRefs[1].Name = "other"
		}},
		{"full status", "Invalid", "NotEvaluated", func(s *Snapshot) {
			s.BackendTLSPolicies[0].Status.Ancestors = fullPolicyAncestors()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tlsSnapshot(ca)
			s.HTTPRoutes[0].Annotations = map[string]string{AnnotationPrefix + "no-tls-verify": "true", AnnotationPrefix + "backend-protocol": "http"}
			tc.change(&s)
			res := Compile(s)
			if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != badUpstream || rule.Origin != nil || len(res.CABundles) != 0 {
				t.Fatalf("unexpected backend: %+v", rule)
			}
			conds := res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])]
			checkCondition(t, conds, "Accepted", metav1.ConditionFalse, tc.accepted, 7)
			status := metav1.ConditionFalse
			switch tc.refs {
			case "ResolvedRefs":
				status = metav1.ConditionTrue
			case "NotEvaluated":
				status = metav1.ConditionUnknown
			}
			checkCondition(t, conds, "ResolvedRefs", status, tc.refs, 7)
			message := meta.FindStatusCondition(conds, "ResolvedRefs").Message
			want := map[string]string{"bad DER": "DER", "PEM headers": "headers", "no CertSign": "sign", "leaf": "not a CA", "skipped garbage": "PEM"}[tc.name]
			if tc.refs == "NotEvaluated" {
				s.ConfigMaps[0].Name = "unrelated"
				for _, cms := range [][]corev1.ConfigMap{s.ConfigMaps, nil} {
					s.ConfigMaps = cms
					if got := Compile(s).BackendTLSPolicies; !reflect.DeepEqual(got, res.BackendTLSPolicies) {
						t.Fatalf("ConfigMaps changed policy diagnostics: got %v, want %v", got, res.BackendTLSPolicies)
					}
				}
			}
			if tc.name == "bare private CA" {
				msg := meta.FindStatusCondition(conds, "Accepted").Message
				if !strings.Contains(msg, "cf-gateway.dev/ca-pool=append") || !strings.Contains(msg, "default roots") {
					t.Fatalf("missing trust scope in diagnostic %q", msg)
				}
			}
			if !strings.Contains(message, want) || strings.Contains(message, "sensitive") {
				t.Fatalf("certificate diagnostic = %q, want %q without content", message, want)
			}
			checkCondition(t, res.HTTPRoutes[objectKey(&s.HTTPRoutes[0])][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 3)
		})
	}
}

func TestBackendTLSMissingTargetWithMultipleRoutes(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, x509.KeyUsageCertSign))
	p := &s.BackendTLSPolicies[0]
	missing := p.Spec.TargetRefs[0]
	missing.Name = "missing"
	p.Spec.TargetRefs = append(p.Spec.TargetRefs, missing)
	s.HTTPRoutes = append(s.HTTPRoutes, httpRoute("missing", "missing.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "missing"))
	res := Compile(s)
	slices.Reverse(s.HTTPRoutes)
	if !reflect.DeepEqual(res, Compile(s)) {
		t.Fatal("route order changed multi-target policy status")
	}
	conds := res.BackendTLSPolicies[objectKey(p)]
	checkCondition(t, conds, "Accepted", metav1.ConditionFalse, "Invalid", 7)
	checkCondition(t, conds, "ResolvedRefs", metav1.ConditionFalse, "TargetNotFound", 7)
	for _, host := range []string{"shop.example.com", "missing.example.com"} {
		if rule := matchRule(t, res.Rules, host, "/"); rule.Service != badUpstream || rule.Origin != nil || len(res.CABundles) != 0 {
			t.Fatalf("unexpected backend for %s: %+v", host, rule)
		}
	}

	route := &s.HTTPRoutes[0]
	route.Spec.Rules = append(route.Spec.Rules, s.HTTPRoutes[1].Spec.Rules[0])
	s.HTTPRoutes = s.HTTPRoutes[:1]
	if got := Compile(s).BackendTLSPolicies[objectKey(p)]; !reflect.DeepEqual(got, conds) {
		t.Fatalf("multi-target status within one route = %+v, want %+v", got, conds)
	}
}

func TestBackendTLSGrantAndAttachment(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, x509.KeyUsageCertSign))
	s.Services[0].Namespace = "apps"
	s.ConfigMaps[0].Namespace = "apps"
	s.BackendTLSPolicies[0].Namespace = "apps"
	s.HTTPRoutes[0].Spec.Rules[0].BackendRefs[0].Namespace = new(gatewayv1.Namespace("apps"))
	res := Compile(s)
	if len(res.BackendTLSPolicies)+len(res.CABundles) != 0 {
		t.Fatal("published data for denied backend")
	}
	checkCondition(t, res.HTTPRoutes[objectKey(&s.HTTPRoutes[0])][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "RefNotPermitted", 3)
	s.ReferenceGrants = []gatewayv1.ReferenceGrant{grant("apps", "infra", "HTTPRoute", "app")}
	s.ConfigMaps[0].BinaryData = map[string][]byte{"ca.crt": []byte(s.ConfigMaps[0].Data["ca.crt"])}
	s.ConfigMaps[0].Data = nil
	p := &s.BackendTLSPolicies[0]
	p.Status.Ancestors = fullPolicyAncestors()
	p.Status.Ancestors[15].ControllerName = ControllerName
	p.Status.Ancestors[15].AncestorRef = gatewayv1.ParentReference{Name: "public", Namespace: new(gatewayv1.Namespace("infra"))}
	if rule := matchRule(t, Compile(s).Rules, "shop.example.com", "/"); rule.Origin["caPool"] == nil {
		t.Fatalf("granted backend: %+v", rule)
	}
	s.Services[0].Spec.Ports[0].AppProtocol = new("http")
	res = Compile(s)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != badUpstream || len(res.CABundles) != 0 {
		t.Fatalf("incompatible appProtocol: %+v", rule)
	}
	checkCondition(t, res.HTTPRoutes[objectKey(&s.HTTPRoutes[0])][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "UnsupportedProtocol", 3)
	s.HTTPRoutes[0].Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("absent"))
	withCA := Compile(s)
	s.ConfigMaps = nil
	res = Compile(s)
	if !reflect.DeepEqual(withCA.HTTPRoutes, res.HTTPRoutes) {
		t.Fatal("CA availability changed detached protocol diagnostics")
	}
	if len(res.BackendTLSPolicies)+len(res.CABundles) != 0 {
		t.Fatal("published data for unattached route")
	}
}

func TestBackendTLSBundleLimit(t *testing.T) {
	first, second := paddedCertificate(t, true, x509.KeyUsageCertSign, 200<<10), paddedCertificate(t, true, x509.KeyUsageCertSign, 200<<10)
	s := tlsSnapshot(first)
	for _, name := range []string{"z", "copy"} {
		p := s.BackendTLSPolicies[0].DeepCopy()
		p.Name = name
		p.Spec.TargetRefs[0].Name = gatewayv1.ObjectName(name)
		p.Spec.Validation.CACertificateRefs[0].Name = gatewayv1.ObjectName(name)
		cm := s.ConfigMaps[0].DeepCopy()
		cm.Name = name
		if name == "z" {
			cm.Data["ca.crt"] = second
		}
		s.ConfigMaps = append(s.ConfigMaps, *cm)
		s.BackendTLSPolicies = append(s.BackendTLSPolicies, *p)
		s.Services = append(s.Services, service("infra", name, 8080))
		s.HTTPRoutes = append(s.HTTPRoutes, httpRoute(name, name+".example.com", "/", gatewayv1.PathMatchPathPrefix, "http", name))
	}
	duplicate := httpRoute("z-duplicate", "z.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "z")
	duplicate.Spec.ParentRefs = append(duplicate.Spec.ParentRefs, gatewayv1.ParentReference{Name: "public", SectionName: new(gatewayv1.SectionName("missing"))})
	s.HTTPRoutes = append(s.HTTPRoutes, duplicate)
	s.Gateway.Spec.Listeners[0].AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: new(gatewayv1.NamespacesFromAll)}}
	s.ReferenceGrants = []gatewayv1.ReferenceGrant{grant("infra", "tenant", "HTTPRoute", "z")}
	var inactive []gatewayv1.HTTPRoute
	for _, ns := range []string{"infra", "tenant"} {
		r := httpRoute("inactive", ns+".example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "z")
		r.Namespace = ns
		r.Spec.ParentRefs = slices.Clone(duplicate.Spec.ParentRefs)
		for i := range r.Spec.ParentRefs {
			r.Spec.ParentRefs[i].Namespace = new(gatewayv1.Namespace("infra"))
		}
		r.Spec.Rules[0].BackendRefs[0].Namespace = new(gatewayv1.Namespace("infra"))
		r.Spec.Rules[0].BackendRefs[0].Weight = new(int32(0))
		r.Spec.Rules[0].BackendRefs = append(r.Spec.Rules[0].BackendRefs, httpBackend("plain"))
		s.Services = append(s.Services, service(ns, "plain", 8080))
		inactive = append(inactive, r)
	}
	s.HTTPRoutes = append(s.HTTPRoutes, inactive...)
	res := Compile(s)
	for _, route := range inactive {
		t.Run(route.Namespace, func(t *testing.T) {
			statuses := res.HTTPRoutes[objectKey(&route)]
			checkCondition(t, statuses[0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 3)
			checkCondition(t, statuses[1].Conditions, "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", 3)
			msg := meta.FindStatusCondition(statuses[0].Conditions, "ResolvedRefs").Message
			if strings.Contains(msg, "infra/z") != (route.Namespace == "infra") {
				t.Fatalf("budget diagnostic = %q", msg)
			}
			if rule := matchRule(t, res.Rules, string(route.Spec.Hostnames[0]), "/"); rule.Service != "http://10.96.0.27:8080" || rule.Origin != nil {
				t.Fatalf("healthy backend = %+v", rule)
			}
		})
	}
	if len(res.CABundles) != 2 || matchRule(t, res.Rules, "z.example.com", "/").Service != badUpstream ||
		matchRule(t, res.Rules, "shop.example.com", "/").Origin["caPool"] == nil ||
		matchRule(t, res.Rules, "copy.example.com", "/").Origin["caPool"] == nil {
		t.Fatalf("budget rules: %+v", res.Rules)
	}
	checkCondition(t, res.HTTPRoutes[objectKey(&s.HTTPRoutes[1])][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 3)
	checkCondition(t, res.HTTPRoutes[objectKey(&duplicate)][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 3)
	checkCondition(t, res.HTTPRoutes[objectKey(&duplicate)][1].Conditions, "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", 3)
	checkCondition(t, res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[1])], "Accepted", metav1.ConditionFalse, "Invalid", 7)
	slices.Reverse(s.HTTPRoutes)
	if !reflect.DeepEqual(res, Compile(s)) {
		t.Fatal("route order changed budget outcome")
	}
	s.PreferredCABundles = res.CABundles
	s.HTTPRoutes = []gatewayv1.HTTPRoute{duplicate}
	if res = Compile(s); len(res.CABundles) != 1 || matchRule(t, res.Rules, "z.example.com", "/").Origin["caPool"] == nil {
		t.Fatal("unused policy exhausted budget")
	}
	s.PreferredCABundles = res.CABundles
	s.HTTPRoutes = append(s.HTTPRoutes, httpRoute("new", "long-hostname.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "app"))
	res = Compile(s)
	if matchRule(t, res.Rules, "long-hostname.example.com", "/").Service != badUpstream || matchRule(t, res.Rules, "z.example.com", "/").Origin["caPool"] == nil {
		t.Fatal("new hostname evicted the deployed bundle")
	}
	s.ConfigMaps[1].Data["ca.crt"] = paddedCertificate(t, true, x509.KeyUsageCertSign, 200<<10)
	res = Compile(s)
	if matchRule(t, res.Rules, "long-hostname.example.com", "/").Origin["caPool"] == nil || matchRule(t, res.Rules, "z.example.com", "/").Service != badUpstream {
		t.Fatal("changed contents inherited deployment priority")
	}
}

func TestBackendTLSServicePortScope(t *testing.T) {
	ca := testCertificate(t, true, x509.KeyUsageCertSign)
	s := tlsSnapshot(ca)
	s.Gateway.Spec.Listeners = append(s.Gateway.Spec.Listeners, gatewayv1.Listener{Name: "tcp", Protocol: gatewayv1.TCPProtocolType, Port: 5432})
	s.TCPRoutes = []gatewayv1.TCPRoute{tcpRoute("database", "db.example.net")}
	s.Services = append(s.Services, service("infra", "db", 5432))
	p := s.BackendTLSPolicies[0].DeepCopy()
	p.Name = "database"
	p.Spec.TargetRefs[0].Name = "db"
	s.BackendTLSPolicies = append(s.BackendTLSPolicies, *p)
	s.Services[0].Spec.Ports = append(s.Services[0].Spec.Ports, corev1.ServicePort{Name: "other", Port: 8443})
	s.BackendTLSPolicies[0].Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("other"))
	fallback := httpRoute("fallback", "", "/", gatewayv1.PathMatchPathPrefix, "http", "app")
	fallback.Spec.Hostnames = nil
	s.HTTPRoutes = append(s.HTTPRoutes, fallback)
	s.Services[1].Spec.Ports[0].Name = "database"
	tcpKey := objectKey(&s.TCPRoutes[0])
	db := &s.BackendTLSPolicies[1]
	for _, section := range []*gatewayv1.SectionName{nil, new(gatewayv1.SectionName("database"))} {
		db.Spec.TargetRefs[0].SectionName = section
		res := Compile(s)
		if rule := matchRule(t, res.Rules, "db.example.net", "/"); rule.Service != badUpstream || rule.Origin != nil {
			t.Fatalf("targeted TCP route = %+v", rule)
		}
		conditions := res.TCPRoutes[tcpKey][0].Conditions
		checkCondition(t, conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 4)
		if !strings.Contains(meta.FindStatusCondition(conditions, "ResolvedRefs").Message, "TCPRoute") {
			t.Fatalf("TCP diagnostic = %+v", conditions)
		}
		db.Spec.Validation.Hostname = ""
	}
	db.Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("other"))
	s.Services[1].Spec.Ports = append(s.Services[1].Spec.Ports, corev1.ServicePort{Name: "other", Port: 5433})
	res := Compile(s)
	if rule := matchRule(t, res.Rules, "db.example.net", "/"); rule.Service != "tcp://10.96.0.27:5432" || rule.Origin != nil {
		t.Fatalf("unselected TCP route = %+v", rule)
	}
	checkCondition(t, res.TCPRoutes[tcpKey][0].Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 4)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != "http://10.96.0.27:8080" || len(res.CABundles)+len(res.BackendTLSPolicies) != 0 {
		t.Fatalf("unrelated policy applied: %+v, %+v", rule, res.BackendTLSPolicies)
	}
	s.Services[0].Spec.Ports[1] = corev1.ServicePort{Name: "other", Port: 8080, Protocol: corev1.ProtocolUDP}
	res = Compile(s)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != "http://10.96.0.27:8080" {
		t.Fatalf("UDP policy affected TCP port: %+v", rule)
	}
	checkCondition(t, res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])], "Accepted", metav1.ConditionFalse, "Invalid", 7)
	s.BackendTLSPolicies[0].Spec.TargetRefs[0].SectionName = new(gatewayv1.SectionName("missing"))
	res = Compile(s)
	checkCondition(t, res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])], "Accepted", metav1.ConditionFalse, "TargetNotFound", 7)
}

func TestBackendTLSWholeServiceMixedPorts(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, x509.KeyUsageCertSign))
	s.Services[0].Spec.Ports[0].Protocol = corev1.ProtocolUDP
	s.Services[0].Spec.Ports = append(s.Services[0].Spec.Ports, corev1.ServicePort{Name: "tcp", Port: 8081, Protocol: corev1.ProtocolTCP})
	policy := objectKey(&s.BackendTLSPolicies[0])
	udp := objectKey(&s.HTTPRoutes[0])
	tcp := httpRoute("tcp", "tcp.example.com", "/", gatewayv1.PathMatchPathPrefix, "missing", "app")
	tcp.Spec.Rules[0].BackendRefs[0].Port = new(gatewayv1.PortNumber(8081))
	s.HTTPRoutes = append(s.HTTPRoutes, tcp)
	res := Compile(s)
	checkCondition(t, res.BackendTLSPolicies[policy], "Accepted", metav1.ConditionFalse, "Invalid", 7)
	checkCondition(t, res.BackendTLSPolicies[policy], "ResolvedRefs", metav1.ConditionFalse, "InvalidTarget", 7)
	checkCondition(t, res.HTTPRoutes[udp][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "UnsupportedProtocol", 3)

	s.HTTPRoutes[1].Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("http"))
	res = Compile(s)
	checkCondition(t, res.BackendTLSPolicies[policy], "Accepted", metav1.ConditionTrue, "Accepted", 7)
	checkCondition(t, res.BackendTLSPolicies[policy], "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 7)
	checkCondition(t, res.HTTPRoutes[udp][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "UnsupportedProtocol", 3)
	if rule := matchRule(t, res.Rules, "tcp.example.com", "/"); rule.Service != "https://10.96.0.27:8081" || rule.Origin["caPool"] == nil {
		t.Fatalf("TCP backend = %+v", rule)
	}
	slices.Reverse(s.HTTPRoutes)
	if !reflect.DeepEqual(res, Compile(s)) {
		t.Fatal("route order changed mixed-port policy status")
	}
	s.ConfigMaps = nil
	res = Compile(s)
	checkCondition(t, res.BackendTLSPolicies[policy], "ResolvedRefs", metav1.ConditionFalse, "InvalidCACertificateRef", 7)
}

func TestBackendTLSOnlyPublishesWinningRules(t *testing.T) {
	s := tlsSnapshot(testCertificate(t, true, x509.KeyUsageCertSign))
	s.Services = append(s.Services, service("infra", "plain", 8080))
	s.HTTPRoutes = append(s.HTTPRoutes, httpRoute("a", "shop.example.com", "/", gatewayv1.PathMatchPathPrefix, "http", "plain"))
	res := Compile(s)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != "http://10.96.0.27:8080" || len(res.CABundles) != 0 {
		t.Fatalf("duplicate rule: %+v, %d bundles", rule, len(res.CABundles))
	}
	s.HTTPRoutes = s.HTTPRoutes[:1]
	s.HTTPRoutes[0].Spec.Rules[0].BackendRefs[0].Weight = new(int32(0))
	s.HTTPRoutes[0].Spec.Rules[0].BackendRefs = append(s.HTTPRoutes[0].Spec.Rules[0].BackendRefs, httpBackend("plain"))
	res = Compile(s)
	if rule := matchRule(t, res.Rules, "shop.example.com", "/"); rule.Service != "http://10.96.0.27:8080" || len(res.CABundles) != 0 {
		t.Fatalf("zero-weight backend: %+v, %d bundles", rule, len(res.CABundles))
	}
}

func TestBackendTLSRouteDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*Snapshot)
	}{
		{"no listener", "NoMatchingParent", func(s *Snapshot) {
			s.HTTPRoutes[0].Spec.ParentRefs[0].SectionName = new(gatewayv1.SectionName("missing"))
		}},
		{"denied", "NotAllowedByListeners", func(s *Snapshot) {
			s.HTTPRoutes[0].Namespace = "tenant"
			s.Services = append(s.Services, service("tenant", "plain", 8080))
			s.HTTPRoutes[0].Spec.ParentRefs[0].Namespace = new(gatewayv1.Namespace("infra"))
			s.ReferenceGrants = append(s.ReferenceGrants, grant("apps", "tenant", "HTTPRoute", "app"))
		}},
		{"no host", "NoMatchingListenerHostname", func(s *Snapshot) { s.HTTPRoutes[0].Spec.Hostnames = []gatewayv1.Hostname{"other.example.com"} }},
		{"rejected", "UnsupportedValue", func(s *Snapshot) {
			s.HTTPRoutes[0].Annotations = map[string]string{AnnotationPrefix + "backend-protocol": "unknown"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tlsSnapshot("")
			s.Gateway.Spec.Listeners[0] = httpListener("http", "shop.example.com")
			s.Services[0].Namespace = "apps"
			s.BackendTLSPolicies[0].Namespace = "apps"
			s.ConfigMaps = nil
			s.ReferenceGrants = []gatewayv1.ReferenceGrant{grant("apps", "infra", "HTTPRoute", "app")}
			r := &s.HTTPRoutes[0]
			ref := &r.Spec.Rules[0].BackendRefs[0]
			ref.Namespace = new(gatewayv1.Namespace("apps"))
			ref.Weight = new(int32(0))
			s.Services = append(s.Services, service("infra", "plain", 8080))
			r.Spec.Rules[0].BackendRefs = append(r.Spec.Rules[0].BackendRefs, httpBackend("plain"))
			attached := r.DeepCopy()
			attached.Name = "attached"
			tc.change(&s)
			rejected := func(res Result) {
				t.Helper()
				conditions := res.HTTPRoutes[objectKey(r)][0].Conditions
				checkCondition(t, conditions, "Accepted", metav1.ConditionFalse, tc.reason, 3)
				checkCondition(t, conditions, "ResolvedRefs", metav1.ConditionUnknown, "NotEvaluated", 3)
				msg := meta.FindStatusCondition(conditions, "ResolvedRefs").Message
				if strings.Contains(msg, "policy") || strings.Contains(msg, "trust") || strings.Contains(msg, "ConfigMap") {
					t.Errorf("leaked diagnostic %q", msg)
				}
			}
			res := Compile(s)
			rejected(res)
			if len(res.BackendTLSPolicies) != 0 {
				t.Fatal("detached route published policy")
			}
			s.HTTPRoutes = append(s.HTTPRoutes, *attached)
			res = Compile(s)
			rejected(res)
			conditions := res.HTTPRoutes[objectKey(attached)][0].Conditions
			checkCondition(t, conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendTLSPolicyInvalid", 3)
			msg := meta.FindStatusCondition(conditions, "ResolvedRefs").Message
			if strings.Contains(msg, "apps/policy") || strings.Contains(msg, "trust") || strings.Contains(msg, "ConfigMap") {
				t.Errorf("leaked foreign details %q", msg)
			}
			policy := res.BackendTLSPolicies[objectKey(&s.BackendTLSPolicies[0])]
			checkCondition(t, policy, "ResolvedRefs", metav1.ConditionFalse, "InvalidCACertificateRef", 7)
			if !strings.Contains(meta.FindStatusCondition(policy, "ResolvedRefs").Message, "apps/trust") {
				t.Fatal("policy lost diagnostic")
			}
			s.HTTPRoutes[0].Spec.Rules[0].BackendRefs[1].Name = "missing"
			checkCondition(t, Compile(s).HTTPRoutes[objectKey(r)][0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendNotFound", 3)
			s.HTTPRoutes[0].Spec.Rules[0].BackendRefs[1].Name = "plain"
			s.ConfigMaps = []corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "trust"}, Data: map[string]string{"ca.crt": testCertificate(t, true, x509.KeyUsageCertSign)}}}
			res = Compile(s)
			rejected(res)
			checkCondition(t, res.HTTPRoutes[objectKey(attached)][0].Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 3)
		})
	}
}
