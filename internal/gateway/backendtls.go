package gateway

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	maxGatewayCABytes         = 512 * 1024
	maxRawCABytes             = 1 << 20
	PolicyReasonInvalidTarget = "InvalidTarget"
	invalidBackendTLS         = "BackendTLSPolicyInvalid"
	invalidCAContent          = "InvalidCACertificateContent"
	invalidCARef              = string(gatewayv1.BackendTLSPolicyReasonInvalidCACertificateRef)
	caPoolOption              = AnnotationPrefix + "ca-pool"
)

type tlsTarget struct {
	policy  *gatewayv1.BackendTLSPolicy
	section string
}

type tlsPortTarget struct {
	tlsTarget
	found, tcp bool
	conditions []metav1.Condition
}

type tlsService struct {
	ports                            map[gatewayv1.PortNumber]*tlsPort
	sharedTCP, sharedOther, shadowed tlsPort
}

type tlsPort struct {
	tcp     *corev1.ServicePort
	skipCA  bool
	targets []tlsPortTarget
	winners map[string]*tlsPolicy
}

type backendTLS struct {
	gateway       *gatewayv1.Gateway
	blocked       map[types.NamespacedName]bool
	targets       map[types.NamespacedName][]tlsTarget
	services      map[types.NamespacedName]*tlsService
	cas           *CAStore
	inline        bool
	routePolicies map[*gatewayv1.BackendTLSPolicy][]metav1.Condition
	bundleRoutes  map[*gatewayv1.BackendTLSPolicy][]*gatewayv1.HTTPRoute
}

type tlsPolicy struct {
	policy  *gatewayv1.BackendTLSPolicy
	ca      *caBundle
	failure *problem
}

type caResolution struct {
	bundle  *caBundle
	failure *problem
	pem     []byte
}

type caBundle struct {
	source    types.NamespacedName
	key, path string
	size      int
}

func newBackendTLS(s Snapshot) backendTLS {
	t := backendTLS{
		gateway:       s.Gateway,
		blocked:       s.BlockedPolicies,
		targets:       make(map[types.NamespacedName][]tlsTarget),
		services:      make(map[types.NamespacedName]*tlsService),
		cas:           s.CAStore,
		routePolicies: make(map[*gatewayv1.BackendTLSPolicy][]metav1.Condition),
		bundleRoutes:  make(map[*gatewayv1.BackendTLSPolicy][]*gatewayv1.HTTPRoute),
	}
	if t.cas == nil && len(s.ConfigMaps) != 0 {
		cms := make(map[types.NamespacedName]*corev1.ConfigMap, len(s.ConfigMaps))
		for i := range s.ConfigMaps {
			cm := &s.ConfigMaps[i]
			if cm.DeletionTimestamp.IsZero() {
				cms[objectKey(cm)] = cm
			}
		}
		t.inline = true
		t.cas = NewCAStore(nil, func(key types.NamespacedName) (*corev1.ConfigMap, metav1.StatusReason) { return cms[key], "" })
	}
	for i := range s.BackendTLSPolicies {
		p := &s.BackendTLSPolicies[i]
		if !p.DeletionTimestamp.IsZero() {
			continue
		}
		for _, ref := range p.Spec.TargetRefs {
			if ref.Group != "" || ref.Kind != "Service" {
				continue
			}
			key := types.NamespacedName{Namespace: p.Namespace, Name: string(ref.Name)}
			t.targets[key] = append(t.targets[key], tlsTarget{p, string(valueOr(ref.SectionName, ""))})
		}
	}
	for _, policies := range t.targets {
		slices.SortFunc(policies, func(a, b tlsTarget) int { return compareRoutes(a.policy, b.policy) })
	}
	return t
}

func indexTLSPorts(service *corev1.Service, targets []tlsTarget) *tlsService {
	var ports []corev1.ServicePort
	if service != nil {
		ports = service.Spec.Ports
	}
	s := &tlsService{}
	var byName map[string]*corev1.ServicePort
	if slices.ContainsFunc(targets, func(target tlsTarget) bool { return target.section != "" }) {
		s.ports = make(map[gatewayv1.PortNumber]*tlsPort, len(ports))
		byName = make(map[string]*corev1.ServicePort, len(ports))
		for i := range ports {
			p := &ports[i]
			if byName[p.Name] == nil {
				byName[p.Name] = p
			}
			port := s.ports[p.Port]
			if port == nil {
				port = &tlsPort{}
				s.ports[p.Port] = port
			}
			if port.tcp == nil && isTCP(*p) {
				port.tcp = p
			}
		}
	}
	for _, target := range targets {
		if p := byName[target.section]; target.section != "" && p != nil {
			port := s.ports[p.Port]
			port.targets = append(port.targets, tlsPortTarget{tlsTarget: target, found: true, tcp: isTCP(*p)})
			continue
		}
		whole := service != nil && target.section == ""
		s.sharedOther.targets = append(s.sharedOther.targets, tlsPortTarget{tlsTarget: target, found: whole})
		s.sharedTCP.targets = append(s.sharedTCP.targets, tlsPortTarget{tlsTarget: target, found: whole, tcp: whole})
	}
	if s.ports != nil {
		s.shadowed = tlsPort{targets: slices.Clone(s.sharedTCP.targets), skipCA: true}
	}
	return s
}

func (t *backendTLS) forService(key types.NamespacedName, service *corev1.Service, requestedPort gatewayv1.PortNumber) map[string]*tlsPolicy {
	s := t.services[key]
	if s == nil {
		targets := t.targets[key]
		if len(targets) == 0 {
			return nil
		}
		s = indexTLSPorts(service, targets)
		t.services[key] = s
	}
	port := s.ports[requestedPort]
	if port != nil && len(port.targets) > 0 {
		named := t.attach(key, port)
		if port.tcp != nil && named[port.tcp.Name] != nil {
			t.attach(key, &s.shadowed)
			return named
		}
	}
	tcp := port != nil && port.tcp != nil
	if s.ports == nil && service != nil {
		tcp = slices.ContainsFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == requestedPort && isTCP(p) })
	}
	if tcp {
		return t.attach(key, &s.sharedTCP)
	}
	return t.attach(key, &s.sharedOther)
}

func (t *backendTLS) attach(key types.NamespacedName, port *tlsPort) map[string]*tlsPolicy {
	if port.winners == nil && len(port.targets) > 0 {
		t.resolvePort(key, port)
	}
	for _, target := range port.targets {
		t.routePolicies[target.policy] = mergePolicyStatus(target.policy, t.routePolicies[target.policy], target.conditions)
	}
	return port.winners
}

func (t *backendTLS) resolvePort(key types.NamespacedName, port *tlsPort) {
	port.winners = make(map[string]*tlsPolicy)
	resolved := port.targets[:0]
	for _, target := range port.targets {
		policy := target.policy
		p := &tlsPolicy{policy: policy}
		var unresolved *problem
		skipped := false
		switch winner := port.winners[target.section]; {
		case !target.found:
			p.failure = &problem{string(gatewayv1.PolicyReasonTargetNotFound), fmt.Sprintf("Service %s or its selected port was not found", key)}
			unresolved = p.failure
		case !target.tcp:
			p.failure = &problem{string(gatewayv1.PolicyReasonInvalid), "Backend TLS requires a TCP Service port"}
			unresolved = &problem{PolicyReasonInvalidTarget, p.failure.message}
		case winner != nil:
			skipped = true
			p.failure = &problem{string(gatewayv1.PolicyReasonConflicted), fmt.Sprintf("BackendTLSPolicy %s takes precedence", objectKey(winner.policy))}
		default:
			port.winners[target.section] = p
			p.failure = t.validate(policy)
			for _, ref := range policy.Spec.Validation.CACertificateRefs {
				switch {
				case ref.Group != "" || ref.Kind != "ConfigMap":
					unresolved = cmp.Or(unresolved, &problem{
						string(gatewayv1.BackendTLSPolicyReasonInvalidKind),
						fmt.Sprintf("CA reference %s has unsupported group %q and kind %q", ref.Name, ref.Group, ref.Kind),
					})
				case p.failure != nil || port.skipCA:
					skipped = true
				default:
					p.ca, unresolved = t.resolveCA(types.NamespacedName{Namespace: policy.Namespace, Name: string(ref.Name)})
				}
			}
			if unresolved != nil && !skipped {
				p.failure = &problem{string(gatewayv1.BackendTLSPolicyReasonNoValidCACertificate), unresolved.message}
			}
		}
		target.conditions = []metav1.Condition{
			condition("Accepted", p.failure, "Backend TLS policy is accepted", policy.Generation),
			condition("ResolvedRefs", unresolved, "Backend TLS references are resolved", policy.Generation),
		}
		if skipped && unresolved == nil && len(policy.Spec.Validation.CACertificateRefs) > 0 {
			refs := &target.conditions[1]
			refs.Status, refs.Reason, refs.Message = metav1.ConditionUnknown, "NotEvaluated", "CA references were not evaluated"
		}
		if n := len(resolved); n > 0 && resolved[n-1].policy == policy {
			prev := &resolved[n-1]
			prev.conditions = mergePolicyStatus(policy, prev.conditions, target.conditions)
		} else {
			resolved = append(resolved, target)
		}
	}
	port.targets = resolved
}

func mergePolicyStatus(policy *gatewayv1.BackendTLSPolicy, current, conditions []metav1.Condition) []metav1.Condition {
	if current == nil {
		return slices.Clone(conditions)
	}
	if len(policy.Spec.TargetRefs) == 1 && policy.Spec.TargetRefs[0].SectionName == nil {
		if meta.FindStatusCondition(current, "ResolvedRefs").Reason == PolicyReasonInvalidTarget {
			copy(current, conditions)
			return current
		}
		if meta.FindStatusCondition(conditions, "ResolvedRefs").Reason == PolicyReasonInvalidTarget {
			return current
		}
	}
	const conflict = string(gatewayv1.PolicyReasonConflicted)
	const missing = string(gatewayv1.PolicyReasonTargetNotFound)
	for i, next := range conditions {
		prev := current[i]
		if cmp.Or(
			trueFirst(next.Status == metav1.ConditionFalse, prev.Status == metav1.ConditionFalse),
			trueFirst(next.Status == metav1.ConditionTrue, prev.Status == metav1.ConditionTrue),
			trueFirst(next.Reason == conflict, prev.Reason == conflict),
			trueFirst(next.Reason != missing, prev.Reason != missing),
			cmp.Compare(next.Reason, prev.Reason),
			cmp.Compare(next.Message, prev.Message),
		) < 0 {
			current[i] = next
		}
	}
	return current
}

func (t *backendTLS) validate(p *gatewayv1.BackendTLSPolicy) *problem {
	v := p.Spec.Validation
	trust := valueOr(v.WellKnownCACertificates, "")
	systemTrust := trust == gatewayv1.WellKnownCACertificatesSystem && len(v.CACertificateRefs) == 0
	referencedTrust := trust == "" && len(v.CACertificateRefs) == 1
	invalid := func(message string) *problem { return &problem{string(gatewayv1.PolicyReasonInvalid), message} }
	switch {
	case len(p.Spec.TargetRefs) != 1:
		return invalid("Only a single Service target is supported")
	case !validHostname(string(v.Hostname), false):
		return invalid("Backend TLS requires a precise DNS hostname")
	case len(v.SubjectAltNames) > 0:
		return invalid("Backend TLS subjectAltNames are unsupported")
	case !systemTrust && !referencedTrust:
		return invalid("Backend TLS requires System trust or one ConfigMap reference")
	case systemTrust && len(p.Spec.Options) != 0:
		return invalid("System trust does not support Backend TLS options")
	case referencedTrust && (len(p.Spec.Options) != 1 || p.Spec.Options[caPoolOption] != "append"):
		return invalid("ConfigMap trust requires the sole option " + caPoolOption + "=append because cloudflared also trusts its default roots")
	case t.blocked[objectKey(p)]:
		return invalid("Could not claim an ancestor status slot")
	}
	if _, problem := PolicyAncestor(t.gateway, p); problem != "" {
		return invalid(problem)
	}
	return nil
}

// PolicyAncestor returns the owned status index (-1 if absent) and any capacity error.
func PolicyAncestor(gw *gatewayv1.Gateway, p *gatewayv1.BackendTLSPolicy) (int, string) {
	i := slices.IndexFunc(p.Status.Ancestors, func(a gatewayv1.PolicyAncestorStatus) bool {
		return a.ControllerName == ControllerName && a.AncestorRef.SectionName == nil && a.AncestorRef.Port == nil && targetsGateway(gw, p.Namespace, a.AncestorRef)
	})
	if i < 0 {
		if len(p.Status.Ancestors) >= 16 {
			return i, "No available ancestor status slot"
		}
		return i, ""
	}
	conditions := p.Status.Ancestors[i].Conditions
	count := len(conditions)
	for _, kind := range []string{"Accepted", "ResolvedRefs"} {
		if meta.FindStatusCondition(conditions, kind) == nil {
			count++
		}
	}
	if count > 8 {
		return i, "The ancestor needs space for Accepted and ResolvedRefs within the eight-condition limit"
	}
	return i, ""
}

func (t *backendTLS) resolveCA(key types.NamespacedName) (*caBundle, *problem) {
	if t.inline {
		t.cas.load(key)
	}
	if t.cas != nil {
		if result, ok := t.cas.refs[key]; ok {
			return result.bundle, result.failure
		}
	}
	return nil, &problem{invalidCARef, fmt.Sprintf("ConfigMap %s is unavailable", key)}
}

// CAStore shares validation results across policy claim retries within one reconciliation.
type CAStore struct {
	read      func(types.NamespacedName) (*corev1.ConfigMap, metav1.StatusReason)
	refs      map[types.NamespacedName]caResolution
	cache     map[string][]byte
	remaining int
	err       error
	changed   bool
}

// NewCAStore rechecks uncached bundles on admission. A nonempty read reason is published on the policy.
func NewCAStore(keys []types.NamespacedName, read func(types.NamespacedName) (*corev1.ConfigMap, metav1.StatusReason)) *CAStore {
	s := &CAStore{
		read: read, refs: make(map[types.NamespacedName]caResolution),
		cache: make(map[string][]byte), remaining: maxGatewayCABytes,
	}
	for _, key := range keys {
		s.load(key)
	}
	return s
}

func (s *CAStore) load(key types.NamespacedName) {
	if _, ok := s.refs[key]; ok {
		return
	}
	result := s.fetch(key)
	if b := result.bundle; b != nil && b.size <= s.remaining && s.cache[b.key] == nil {
		s.cache[b.key] = result.pem
		s.remaining -= b.size
	}
	result.pem = nil
	s.refs[key] = result
}

func (s *CAStore) Err() error {
	if s == nil {
		return nil
	}
	return s.err
}

func (s *CAStore) fetch(key types.NamespacedName) caResolution {
	cm, reason := s.read(key)
	if reason != "" {
		err := fmt.Errorf("failed to read backend CA ConfigMap %s: %s", key, reason)
		s.err = cmp.Or(s.err, err)
		return caResolution{failure: &problem{invalidCARef, err.Error()}}
	}
	result := readCA(cm)
	if result.failure != nil {
		result.failure.message = fmt.Sprintf("ConfigMap %s %s", key, result.failure.message)
	} else {
		result.bundle.source = key
		result.bundle.path = fmt.Sprintf("%x.crt", sha256.Sum256([]byte(key.String())))
	}
	return result
}

func (s *CAStore) preferred(bundle *caBundle, preferred map[string][]byte) bool {
	data := preferred[bundle.path]
	if len(data) != bundle.size {
		return false
	}
	if current := s.cache[bundle.key]; current != nil {
		return bytes.Equal(current, data)
	}
	return fmt.Sprintf("%x.crt", sha256.Sum256(data)) == bundle.key
}

func (s *CAStore) materialize(bundle *caBundle) []byte {
	if data := s.cache[bundle.key]; data != nil {
		return data
	}
	if s.refs[bundle.source].failure != nil {
		return nil
	}
	fresh := s.fetch(bundle.source)
	if fresh.bundle != nil && fresh.bundle.key == bundle.key {
		return fresh.pem
	}
	err := fmt.Errorf("backend CA ConfigMap %s changed during reconciliation", bundle.source)
	s.err = cmp.Or(s.err, err)
	failure := cmp.Or(fresh.failure, &problem{invalidCARef, err.Error()})
	s.refs[bundle.source] = caResolution{failure: failure}
	s.changed = true
	return nil
}

func readCA(cm *corev1.ConfigMap) caResolution {
	if cm == nil || !cm.DeletionTimestamp.IsZero() {
		return caResolution{failure: &problem{invalidCARef, "is unavailable"}}
	}
	if len(cm.Data["ca.crt"]) > maxRawCABytes || len(cm.BinaryData["ca.crt"]) > maxRawCABytes {
		return caResolution{failure: &problem{invalidCARef, "ca.crt exceeds 1 MiB"}}
	}
	raw := []byte(cm.Data["ca.crt"])
	if len(raw) == 0 {
		raw = cm.BinaryData["ca.crt"]
	}
	if len(raw) == 0 {
		return caResolution{failure: &problem{invalidCARef, "has no ca.crt data"}}
	}
	return parseCA(raw)
}

func parseCA(raw []byte) caResolution {
	invalid := func(reason, message string) caResolution {
		return caResolution{failure: &problem{reason, "ca.crt " + message}}
	}
	var normalized bytes.Buffer
	seen := make(map[[sha256.Size]byte]bool)
	for raw = bytes.TrimSpace(raw); len(raw) > 0; raw = bytes.TrimSpace(raw) {
		// pem.Decode skips malformed blocks and leading text.
		const begin = "-----BEGIN CERTIFICATE-----"
		block, rest := pem.Decode(raw)
		if block == nil || block.Type != "CERTIFICATE" || !bytes.HasPrefix(raw, []byte(begin)) ||
			bytes.Count(raw[:len(raw)-len(rest)], []byte("-----BEGIN")) != 1 {
			return invalid(invalidCARef, "must contain only PEM certificate blocks")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		switch {
		case err != nil:
			return invalid(invalidCARef, "contains invalid DER certificate data")
		case len(block.Headers) > 0:
			return invalid(invalidCAContent, "contains unsupported PEM headers")
		case !cert.IsCA:
			return invalid(invalidCAContent, "contains a certificate that is not a CA")
		case cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0:
			return invalid(invalidCAContent, "contains a CA whose key usage does not permit certificate signing")
		}
		digest := sha256.Sum256(block.Bytes)
		if !seen[digest] {
			seen[digest] = true
			if err := pem.Encode(&normalized, block); err != nil {
				return invalid(invalidCARef, "cannot be encoded as PEM")
			}
		}
		raw = rest
	}
	if normalized.Len() == 0 {
		return invalid(invalidCARef, "contains no PEM certificates")
	}
	return caResolution{bundle: &caBundle{key: fmt.Sprintf("%x.crt", sha256.Sum256(normalized.Bytes())), size: normalized.Len()}, pem: normalized.Bytes()}
}

func (p *tlsPolicy) origin(settings originSettings) originSettings {
	settings.protocol = "https"
	request := make(map[string]any, len(settings.request)+2)
	maps.Copy(request, settings.request)
	delete(request, "noTLSVerify")
	delete(request, "matchSNItoHost")
	request["originServerName"] = string(p.policy.Spec.Validation.Hostname)
	if p.ca != nil {
		request["caPool"] = "/etc/cf-gateway/ca/" + p.ca.path
	}
	settings.request = request
	return settings
}

func (p *tlsPolicy) backendProblem(routeNamespace string) *problem {
	if p.policy.Namespace != routeNamespace {
		return &problem{invalidBackendTLS, "Cannot satisfy the backend TLS policy in the Service namespace"}
	}
	return &problem{invalidBackendTLS, fmt.Sprintf("Cannot satisfy BackendTLSPolicy %s. Check its status and Gateway events for details.", objectKey(p.policy))}
}

func (p tlsPolicy) rejectBundle(result *Result, route *gatewayv1.HTTPRoute) {
	p.failure = &problem{string(gatewayv1.PolicyReasonInvalid), "The Gateway shares a 512 KiB CA bundle limit. Use a dedicated Gateway for an independent allowance."}
	accepted := meta.FindStatusCondition(result.BackendTLSPolicies[objectKey(p.policy)], "Accepted")
	*accepted = condition("Accepted", p.failure, "", p.policy.Generation)
	for _, status := range result.HTTPRoutes[objectKey(route)] {
		resolved := meta.FindStatusCondition(status.Conditions, "ResolvedRefs")
		if resolved.Status == metav1.ConditionTrue {
			*resolved = condition("ResolvedRefs", p.backendProblem(route.Namespace), "", route.Generation)
		}
	}
}
