package gateway

import (
	"maps"
	"slices"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func (c *compiler) compileTCPRoutes(routes []gatewayv1.TCPRoute, result *Result) {
	ordered := make([]*gatewayv1.TCPRoute, 0, len(routes))
	for i := range routes {
		if routes[i].DeletionTimestamp.IsZero() {
			ordered = append(ordered, &routes[i])
		}
	}
	slices.SortFunc(ordered, func(a, b *gatewayv1.TCPRoute) int { return compareRoutes(a, b) })
	firstHostless := slices.IndexFunc(result.Rules, func(rule Rule) bool { return rule.Hostname == "" })
	if firstHostless == -1 {
		firstHostless = len(result.Rules)
	}
	namedHTTP := result.Rules[:firstHostless]
	winners := make(map[string]Rule)
	for _, route := range ordered {
		if statuses := c.compileTCP(route, namedHTTP, winners); len(statuses) > 0 {
			result.TCPRoutes[objectKey(route)] = statuses
		}
	}
	tcpRules := make([]Rule, 0, len(winners))
	for _, host := range slices.Sorted(maps.Keys(winners)) {
		tcpRules = append(tcpRules, winners[host])
	}
	result.Rules = slices.Insert(result.Rules, firstHostless, tcpRules...)
}

func (c *compiler) compileTCP(route *gatewayv1.TCPRoute, httpRules []Rule, winners map[string]Rule) []gatewayv1.RouteParentStatus {
	parents := c.parents(route.Namespace, route.Spec.ParentRefs)
	if len(parents) == 0 {
		return nil
	}
	hostname := strings.ToLower(route.Annotations[TCPHostnameAnnotation])
	settings, rejected := parseOrigin(route.Annotations, true)
	var diagnostics backendDiagnostics
	var backend resolvedBackend
	switch {
	case !validHostname(hostname, false):
		rejected = unsupported("Annotation " + TCPHostnameAnnotation + " requires a precise DNS hostname on TCPRoute")
	case overlapsHTTP(httpRules, hostname):
		rejected = unsupported("TCPRoute hostname overlaps an HTTP listener or route on this tunnel")
	case len(route.Spec.Rules) != 1:
		rejected = unsupported("Cloudflare Tunnel requires one rule per TCPRoute")
	}
	for _, rule := range route.Spec.Rules {
		upstream, unsupportedBackend := diagnostics.resolveBackends(c, route.Namespace, tcpRouteKind, rule.BackendRefs, settings)
		if rejected == nil {
			backend, rejected = upstream, unsupportedBackend
		}
	}
	if _, taken := winners[hostname]; taken && rejected == nil {
		rejected = unsupported("Another TCPRoute owns hostname " + hostname + " on this tunnel")
	}
	rule := Rule{Hostname: hostname, Service: backend.service, Origin: backend.origin, DisableDNS: settings.disableDNS}
	key := objectKey(route)
	statuses := make([]gatewayv1.RouteParentStatus, 0, len(parents))
	for _, parent := range parents {
		listeners, attachmentProblem := c.matchingListeners(parent, route.Namespace, tcpRouteKind)
		if attachmentProblem != nil {
			statuses = append(statuses, parentStatus(parent, route.Generation, attachmentProblem, diagnostics, nil))
			continue
		}
		if rejected != nil {
			statuses = append(statuses, parentStatus(parent, route.Generation, rejected, diagnostics, nil))
			continue
		}
		attached := false
		for _, l := range listeners {
			if len(l.attached) != 0 && !l.attached[key] {
				continue
			}
			attached = true
			l.attached[key] = true
		}
		if attached {
			winners[hostname] = rule
		} else {
			attachmentProblem = unsupported("Another TCPRoute owns each selected listener")
		}
		statuses = append(statuses, parentStatus(parent, route.Generation, attachmentProblem, diagnostics, nil))
	}
	return statuses
}

func overlapsHTTP(rules []Rule, host string) bool {
	for _, rule := range rules {
		if _, matches := hostnameIntersection(rule.Hostname, host); matches {
			return true
		}
	}
	return false
}
