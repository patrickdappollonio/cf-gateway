package gateway

import (
	"cmp"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const ControllerName gatewayv1.GatewayController = "cf-gateway.dev/controller"
const RequirePostQuantumAnnotation = AnnotationPrefix + "require-post-quantum"

const (
	httpRouteKind = "HTTPRoute"
	tcpRouteKind  = "TCPRoute"
	badUpstream   = "http_status:500"
	notFound      = "http_status:404"
)

// Rule describes a Cloudflare Tunnel ingress match. An empty hostname matches any host.
type Rule struct {
	Hostname   string
	Path       string
	Service    string
	Origin     map[string]any
	DisableDNS bool
}

// Snapshot contains Kubernetes objects for a single Gateway, including objects in other namespaces.
type Snapshot struct {
	Gateway            *gatewayv1.Gateway
	HTTPRoutes         []gatewayv1.HTTPRoute
	TCPRoutes          []gatewayv1.TCPRoute
	Services           []corev1.Service
	ConfigMaps         []corev1.ConfigMap
	CAStore            *CAStore
	BackendTLSPolicies []gatewayv1.BackendTLSPolicy
	BlockedPolicies    map[types.NamespacedName]bool
	PreferredCABundles map[string][]byte
	Namespaces         []corev1.Namespace
	ReferenceGrants    []gatewayv1.ReferenceGrant
	ClusterDomain      string
	DefaultPostQuantum bool
	PostQuantumPending bool
}

// Result contains desired rules in first-match order and conditions owned by the compiler.
// The caller supplies transition times, programming conditions, and the tunnel-wide 404.
type Result struct {
	BackendTLSPolicies map[types.NamespacedName][]metav1.Condition
	CABundles          map[string][]byte
	Rules              []Rule
	GatewayConditions  []metav1.Condition
	Listeners          []gatewayv1.ListenerStatus
	HTTPRoutes         map[types.NamespacedName][]gatewayv1.RouteParentStatus
	TCPRoutes          map[types.NamespacedName][]gatewayv1.RouteParentStatus
}

type problem struct {
	reason  string
	message string
}

type compiler struct {
	gateway              *gatewayv1.Gateway
	clusterDomain        string
	postQuantum          bool
	postQuantumPending   bool
	allowedExternalNames map[string]struct{}
	namespaces           map[string]*corev1.Namespace
	services             map[types.NamespacedName]*corev1.Service
	grants               map[string][]*gatewayv1.ReferenceGrant
	listeners            []listener
	tls                  backendTLS
}

// Compile evaluates routes with explicit parent references to the supplied Gateway.
func Compile(snapshot Snapshot) Result {
	for {
		result := compile(snapshot)
		if snapshot.CAStore == nil || !snapshot.CAStore.changed {
			return result
		}
		snapshot.CAStore.changed = false
	}
}

func compile(snapshot Snapshot) Result {
	result := Result{
		BackendTLSPolicies: make(map[types.NamespacedName][]metav1.Condition),
		CABundles:          make(map[string][]byte),
		HTTPRoutes:         make(map[types.NamespacedName][]gatewayv1.RouteParentStatus),
		TCPRoutes:          make(map[types.NamespacedName][]gatewayv1.RouteParentStatus),
	}
	if snapshot.Gateway == nil || !snapshot.Gateway.DeletionTimestamp.IsZero() {
		return result
	}

	c := compiler{
		gateway:            snapshot.Gateway,
		postQuantum:        PostQuantumEnabled(snapshot.Gateway, snapshot.DefaultPostQuantum),
		postQuantumPending: snapshot.PostQuantumPending,
		clusterDomain:      strings.TrimSuffix(cmp.Or(snapshot.ClusterDomain, "cluster.local"), "."),
		namespaces:         make(map[string]*corev1.Namespace, len(snapshot.Namespaces)),
		services:           make(map[types.NamespacedName]*corev1.Service, len(snapshot.Services)),
		grants:             make(map[string][]*gatewayv1.ReferenceGrant),
	}
	for i := range snapshot.Namespaces {
		ns := &snapshot.Namespaces[i]
		if ns.DeletionTimestamp.IsZero() && ns.Status.Phase != corev1.NamespaceTerminating {
			c.namespaces[ns.Name] = ns
		}
	}
	for i := range snapshot.Services {
		service := &snapshot.Services[i]
		if service.DeletionTimestamp.IsZero() {
			c.services[objectKey(service)] = service
		}
	}
	for i := range snapshot.ReferenceGrants {
		grant := &snapshot.ReferenceGrants[i]
		if grant.DeletionTimestamp.IsZero() {
			c.grants[grant.Namespace] = append(c.grants[grant.Namespace], grant)
		}
	}

	c.tls = newBackendTLS(snapshot)
	gatewayProblem := c.validateGateway()
	if gatewayProblem == nil {
		c.allowedExternalNames, gatewayProblem = parseAllowedExternalNames(c.gateway.Annotations[allowedExternalNamesAnnotation])
	}
	c.listeners = makeListeners(c.gateway, gatewayProblem)
	for i := range snapshot.HTTPRoutes {
		route := &snapshot.HTTPRoutes[i]
		if route.DeletionTimestamp.IsZero() {
			if statuses := c.compileHTTP(route, &result); len(statuses) > 0 {
				result.HTTPRoutes[objectKey(route)] = statuses
			}
		}
	}
	result.Rules = c.httpRules(&result, snapshot.PreferredCABundles)
	c.compileTCPRoutes(snapshot.TCPRoutes, &result)
	result.GatewayConditions = c.gatewayConditions(gatewayProblem)
	for i := range c.listeners {
		l := &c.listeners[i]
		l.status.AttachedRoutes = int32(len(l.attached))
		result.Listeners = append(result.Listeners, l.status)
	}
	return result
}

// ValidClusterDomain expects a DNS suffix without the trailing dot.
func ValidClusterDomain(domain string) bool {
	return validHostname(domain, false)
}

func PostQuantumEnabled(gw *gatewayv1.Gateway, operator bool) bool {
	return operator || gw.Annotations[RequirePostQuantumAnnotation] == "true"
}

func (c *compiler) validateGateway() *problem {
	if value, present := c.gateway.Annotations[RequirePostQuantumAnnotation]; present && value != "true" && value != "false" {
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "Gateway annotation " + RequirePostQuantumAnnotation + " must be true or false"}
	}
	spec := c.gateway.Spec
	switch {
	case !ValidClusterDomain(c.clusterDomain):
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "The cluster DNS domain is invalid"}
	case len(spec.Addresses) > 0:
		return &problem{string(gatewayv1.GatewayReasonUnsupportedAddress), "Cloudflare Tunnel assigns public addresses"}
	case spec.TLS != nil:
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "Gateway TLS configuration is unsupported because Cloudflare terminates TLS at the edge"}
	case spec.DefaultScope != "" && spec.DefaultScope != gatewayv1.GatewayDefaultScopeNone:
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "Default Gateway attachment is unsupported"}
	case spec.AllowedListeners != nil && spec.AllowedListeners.Namespaces != nil &&
		valueOr(spec.AllowedListeners.Namespaces.From, "None") != "None":
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "ListenerSet attachment is unsupported"}
	case spec.Infrastructure != nil && spec.Infrastructure.ParametersRef != nil:
		return &problem{string(gatewayv1.GatewayReasonInvalidParameters), "Gateway infrastructure parameters are unsupported"}
	}
	return nil
}

func (c *compiler) gatewayConditions(gatewayProblem *problem) []metav1.Condition {
	var accepted, invalid, unresolved []string
	for i := range c.listeners {
		l := &c.listeners[i]
		if l.accepted {
			accepted = append(accepted, string(l.spec.Name))
		} else {
			invalid = append(invalid, string(l.spec.Name))
		}
		if l.referenceProblem != nil {
			unresolved = append(unresolved, string(l.spec.Name))
		}
	}
	generation := c.gateway.Generation
	acceptedCondition := condition("Accepted", gatewayProblem, "Gateway is accepted", generation)
	if gatewayProblem == nil && (len(invalid) > 0 || len(accepted) == 0) {
		status := metav1.ConditionFalse
		message := "Gateway has no supported listeners"
		if len(accepted) > 0 {
			status = metav1.ConditionTrue
			message = fmt.Sprintf("Accepted listeners %s. Invalid listeners %s", strings.Join(accepted, ", "), strings.Join(invalid, ", "))
		} else if len(invalid) > 0 {
			message = fmt.Sprintf("Invalid listeners %s", strings.Join(invalid, ", "))
		}
		acceptedCondition.Status = status
		acceptedCondition.Reason = string(gatewayv1.GatewayReasonListenersNotValid)
		acceptedCondition.Message = message
	}
	var refProblem *problem
	if len(unresolved) > 0 {
		refProblem = &problem{string(gatewayv1.GatewayReasonListenersNotResolved), "Unresolved listener references on " + strings.Join(unresolved, ", ")}
	}
	return []metav1.Condition{acceptedCondition, condition("ResolvedRefs", refProblem, "Gateway listener references are resolved", generation)}
}

func targetsGateway(gateway *gatewayv1.Gateway, namespace string, ref gatewayv1.ParentReference) bool {
	return valueOr(ref.Group, gatewayv1.GroupName) == gatewayv1.GroupName && valueOr(ref.Kind, "Gateway") == "Gateway" &&
		string(ref.Name) == gateway.Name && string(valueOr(ref.Namespace, gatewayv1.Namespace(namespace))) == gateway.Namespace
}

func (c *compiler) parents(namespace string, refs []gatewayv1.ParentReference) []gatewayv1.ParentReference {
	var parents []gatewayv1.ParentReference
	for _, ref := range refs {
		if targetsGateway(c.gateway, namespace, ref) {
			parents = append(parents, ref)
		}
	}
	return parents
}

func parentStatus(ref gatewayv1.ParentReference, generation int64, rejected *problem, diagnostics backendDiagnostics, partial *problem) gatewayv1.RouteParentStatus {
	resolved := condition("ResolvedRefs", cmp.Or(diagnostics.reference, diagnostics.tls), "Route backend references are resolved", generation)
	if rejected != nil && diagnostics.reference == nil && diagnostics.hasPolicy {
		resolved.Status = metav1.ConditionUnknown
		resolved.Reason = "NotEvaluated"
		resolved.Message = "Backend references were not fully evaluated for this unattached route"
	}
	status := gatewayv1.RouteParentStatus{ParentRef: *ref.DeepCopy(), ControllerName: ControllerName, Conditions: []metav1.Condition{
		condition("Accepted", rejected, "Route is accepted", generation),
		resolved,
	}}
	if partial != nil {
		status.Conditions = append(status.Conditions, metav1.Condition{
			Type: "PartiallyInvalid", Status: metav1.ConditionTrue, Reason: partial.reason, Message: partial.message, ObservedGeneration: generation,
		})
	}
	return status
}

func condition(typ string, failure *problem, message string, generation int64) metav1.Condition {
	c := metav1.Condition{Type: typ, Status: metav1.ConditionTrue, Reason: typ, Message: message, ObservedGeneration: generation}
	if failure != nil {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, failure.reason, failure.message
	}
	return c
}

func objectKey(object metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

func compareRoutes(a, b metav1.Object) int {
	if order := a.GetCreationTimestamp().Time.Compare(b.GetCreationTimestamp().Time); order != 0 {
		return order
	}
	return cmp.Compare(objectKey(a).String(), objectKey(b).String())
}
