package gateway

import (
	"cmp"
	"fmt"
	"net"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type listener struct {
	spec             gatewayv1.Listener
	status           gatewayv1.ListenerStatus
	accepted         bool
	referenceProblem *problem
	hostname         string
	namespaceFrom    gatewayv1.FromNamespaces
	selector         labels.Selector
	attached         map[types.NamespacedName]bool
	http             []httpCandidate
}

func makeListeners(gw *gatewayv1.Gateway, gatewayProblem *problem) []listener {
	listeners := make([]listener, 0, len(gw.Spec.Listeners))
	for i, spec := range gw.Spec.Listeners {
		l := listener{
			spec:          spec,
			hostname:      strings.ToLower(string(valueOr(spec.Hostname, ""))),
			status:        gatewayv1.ListenerStatus{Name: spec.Name},
			namespaceFrom: gatewayv1.NamespacesFromSame,
			attached:      make(map[types.NamespacedName]bool),
		}
		configProblem := l.configure()
		conflict := listenerConflict(gw.Spec.Listeners, i)
		if conflict != nil {
			configProblem = conflict
		}
		if gatewayProblem != nil {
			configProblem = &problem{string(gatewayv1.ListenerReasonUnsupportedValue), gatewayProblem.message}
		}
		l.accepted = configProblem == nil
		conflicted := metav1.Condition{
			Type: "Conflicted", Status: metav1.ConditionFalse, Reason: string(gatewayv1.ListenerReasonNoConflicts),
			Message: "Listener is distinct", ObservedGeneration: gw.Generation,
		}
		if conflict != nil {
			conflicted.Status, conflicted.Reason, conflicted.Message = metav1.ConditionTrue, conflict.reason, conflict.message
		}
		l.status.Conditions = []metav1.Condition{
			condition("Accepted", configProblem, "Listener is accepted", gw.Generation),
			condition("ResolvedRefs", l.referenceProblem, "Listener references are resolved", gw.Generation),
			conflicted,
		}
		listeners = append(listeners, l)
	}
	return listeners
}

func (l *listener) configure() *problem {
	var kind gatewayv1.Kind
	var configProblem *problem
	switch l.spec.Protocol {
	case gatewayv1.HTTPProtocolType:
		kind = httpRouteKind
		if l.spec.Port != 80 {
			configProblem = &problem{string(gatewayv1.ListenerReasonPortUnavailable), "HTTP listeners use port 80; Cloudflare handles HTTPS at the edge"}
		} else if l.spec.Hostname != nil && !validHostname(l.hostname, true) {
			configProblem = &problem{string(gatewayv1.ListenerReasonUnsupportedValue), "Listener hostname is invalid"}
		}
	case gatewayv1.TCPProtocolType:
		kind = tcpRouteKind
		if l.spec.Port < 1 || l.spec.Port > 65535 || l.spec.Hostname != nil {
			configProblem = &problem{string(gatewayv1.ListenerReasonUnsupportedValue), "TCP listeners require a valid port and no listener hostname"}
		}
	default:
		return &problem{string(gatewayv1.ListenerReasonUnsupportedProtocol), fmt.Sprintf("Listener protocol %q is unsupported", l.spec.Protocol)}
	}
	if l.spec.TLS != nil || l.spec.Filters != nil {
		configProblem = &problem{string(gatewayv1.ListenerReasonUnsupportedValue), "Listener TLS configuration and filters are unsupported"}
	}
	allowed := l.spec.AllowedRoutes
	group := gatewayv1.Group(gatewayv1.GroupName)
	if allowed == nil || len(allowed.Kinds) == 0 {
		l.status.SupportedKinds = []gatewayv1.RouteGroupKind{{Group: &group, Kind: kind}}
	} else {
		for _, k := range allowed.Kinds {
			if valueOr(k.Group, group) == group && k.Kind == kind {
				l.status.SupportedKinds = []gatewayv1.RouteGroupKind{{Group: &group, Kind: kind}}
			} else if l.referenceProblem == nil {
				l.referenceProblem = &problem{string(gatewayv1.ListenerReasonInvalidRouteKinds), fmt.Sprintf("Listener does not support route kind %q in group %q", k.Kind, valueOr(k.Group, group))}
			}
		}
	}
	if allowed == nil || allowed.Namespaces == nil {
		return configProblem
	}
	l.namespaceFrom = valueOr(allowed.Namespaces.From, gatewayv1.NamespacesFromSame)
	switch l.namespaceFrom {
	case gatewayv1.NamespacesFromAll, gatewayv1.NamespacesFromSame, "None":
	case gatewayv1.NamespacesFromSelector:
		if allowed.Namespaces.Selector == nil {
			return &problem{string(gatewayv1.ListenerReasonUnsupportedValue), "AllowedRoutes namespace selector is missing"}
		}
		selector, err := metav1.LabelSelectorAsSelector(allowed.Namespaces.Selector)
		if err != nil {
			return &problem{string(gatewayv1.ListenerReasonUnsupportedValue), fmt.Sprintf("Invalid AllowedRoutes namespace selector: %v", err)}
		}
		l.selector = selector
	default:
		return &problem{string(gatewayv1.ListenerReasonUnsupportedValue), "AllowedRoutes namespace policy is unsupported"}
	}
	return configProblem
}

func listenerConflict(listeners []gatewayv1.Listener, index int) *problem {
	current := listeners[index]
	var hostnameConflict *problem
	for i, other := range listeners {
		if i == index || other.Port != current.Port || other.Protocol == gatewayv1.UDPProtocolType || current.Protocol == gatewayv1.UDPProtocolType {
			continue
		}
		if current.Protocol != other.Protocol && (current.Protocol == gatewayv1.TCPProtocolType || other.Protocol == gatewayv1.TCPProtocolType) {
			return &problem{string(gatewayv1.ListenerReasonProtocolConflict), fmt.Sprintf("TCP and %s listeners share port %d", protocolBesidesTCP(current, other), current.Port)}
		}
		if current.Protocol == gatewayv1.TCPProtocolType && other.Protocol == gatewayv1.TCPProtocolType {
			return &problem{string(gatewayv1.ListenerReasonProtocolConflict), fmt.Sprintf("Multiple TCP listeners share port %d", current.Port)}
		}
		if current.Protocol == other.Protocol && strings.EqualFold(string(valueOr(current.Hostname, "")), string(valueOr(other.Hostname, ""))) {
			hostnameConflict = &problem{string(gatewayv1.ListenerReasonHostnameConflict), fmt.Sprintf("Multiple %s listeners share a hostname on port %d", current.Protocol, current.Port)}
		}
	}
	return hostnameConflict
}

func protocolBesidesTCP(a, b gatewayv1.Listener) gatewayv1.ProtocolType {
	if a.Protocol != gatewayv1.TCPProtocolType {
		return a.Protocol
	}
	return b.Protocol
}

func (c *compiler) matchingListeners(parent gatewayv1.ParentReference, route metav1.Object, kind gatewayv1.Kind) ([]*listener, *problem) {
	var listeners []*listener
	selected := false
	for i := range c.listeners {
		l := &c.listeners[i]
		if parent.SectionName != nil && *parent.SectionName != l.spec.Name || parent.Port != nil && *parent.Port != l.spec.Port {
			continue
		}
		selected = true
		if l.accepted && len(l.status.SupportedKinds) > 0 && l.status.SupportedKinds[0].Kind == kind && c.namespaceAllowed(l, route.GetNamespace()) {
			listeners = append(listeners, l)
		}
	}
	if !selected {
		return nil, &problem{string(gatewayv1.RouteReasonNoMatchingParent), "Parent reference selects no listener"}
	}
	if len(listeners) == 0 {
		return nil, &problem{string(gatewayv1.RouteReasonNotAllowedByListeners), "Selected listeners do not allow this route kind or namespace"}
	}
	if value, present := route.GetAnnotations()[RequirePostQuantumAnnotation]; present {
		switch value {
		case "true":
			if !c.postQuantum {
				return nil, unsupported("Annotation " + RequirePostQuantumAnnotation + " requires a Gateway with strict post-quantum mode enabled")
			}
			if c.postQuantumPending {
				return nil, &problem{string(gatewayv1.RouteReasonPending), "Waiting for strict post-quantum connectors"}
			}
		case "false":
		default:
			return nil, unsupported("Annotation " + RequirePostQuantumAnnotation + " must be true or false")
		}
	}
	return listeners, nil
}

func (c *compiler) namespaceAllowed(l *listener, namespace string) bool {
	switch l.namespaceFrom {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSame:
		return namespace == c.gateway.Namespace
	case gatewayv1.NamespacesFromSelector:
		ns := c.namespaces[namespace]
		return ns != nil && l.selector.Matches(labels.Set(ns.Labels))
	default:
		return false
	}
}

func validHostname(host string, allowWildcard bool) bool {
	if len(host) > validation.DNS1123SubdomainMaxLength {
		return false
	}
	if allowWildcard && strings.HasPrefix(host, "*.") {
		host = host[2:]
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return net.ParseIP(host) == nil
}

func wildcard(host string) bool {
	return strings.HasPrefix(host, "*.")
}

func compareHostname(a, b string) int {
	score := func(host string) int {
		switch {
		case host == "":
			return 0
		case wildcard(host):
			return 1
		default:
			return 2
		}
	}
	if order := cmp.Compare(score(b), score(a)); order != 0 {
		return order
	}
	if order := cmp.Compare(len(b), len(a)); order != 0 {
		return order
	}
	return cmp.Compare(a, b)
}

func hostnameIntersection(a, b string) (string, bool) {
	switch {
	case a == "" || a == b:
		return b, true
	case b == "":
		return a, true
	case wildcard(a) && strings.HasSuffix(b, a[1:]):
		return b, true
	case wildcard(b) && strings.HasSuffix(a, b[1:]):
		return a, true
	default:
		return "", false
	}
}
