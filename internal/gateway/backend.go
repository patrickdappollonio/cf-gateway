package gateway

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/publicsuffix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const allowedExternalNamesAnnotation = AnnotationPrefix + "allowed-external-names"

type resolvedBackend struct {
	service string
	policy  *tlsPolicy
	origin  map[string]any
}

func isTCP(port corev1.ServicePort) bool {
	return port.Protocol == "" || port.Protocol == corev1.ProtocolTCP
}

func (c *compiler) resolveBackend(routeNamespace string, routeKind gatewayv1.Kind, ref gatewayv1.BackendObjectReference, settings originSettings) (resolvedBackend, *problem) {
	invalid := resolvedBackend{service: badUpstream}
	if valueOr(ref.Group, "") != "" || valueOr(ref.Kind, "Service") != "Service" {
		return invalid, &problem{string(gatewayv1.RouteReasonInvalidKind), fmt.Sprintf("Backend %q must reference a core Service", ref.Name)}
	}
	namespace := string(valueOr(ref.Namespace, gatewayv1.Namespace(routeNamespace)))
	key := types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}
	if namespace != routeNamespace && !c.permitsBackend(routeNamespace, routeKind, key) {
		return invalid, &problem{string(gatewayv1.RouteReasonRefNotPermitted), fmt.Sprintf("No ReferenceGrant permits %s in %q to reference Service %s", routeKind, routeNamespace, key)}
	}
	service := c.services[key]
	requestedPort := valueOr(ref.Port, 0)
	if service == nil {
		if routeKind == httpRouteKind {
			c.tls.forService(key, nil, requestedPort)
		}
		return invalid, &problem{string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Service %s does not exist", key)}
	}
	host, serverName, failure := c.backendHost(service)
	if failure != nil {
		return invalid, failure
	}
	if requestedPort < 1 || requestedPort > 65535 {
		return invalid, &problem{string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Backend Service %s requires a valid Service port number", key)}
	}
	nonTCPPort := false
	for _, port := range service.Spec.Ports {
		if port.Port != requestedPort {
			continue
		}
		if !isTCP(port) {
			nonTCPPort = true
			continue
		}
		if routeKind == tcpRouteKind && slices.ContainsFunc(c.tls.targets[key], func(target tlsTarget) bool {
			return target.section == "" || target.section == port.Name
		}) {
			return invalid, &problem{invalidBackendTLS, "TCPRoute cannot originate verified TLS for a backend covered by BackendTLSPolicy. Use a separate Service port outside the policy."}
		}
		var policy *tlsPolicy
		protocol := settings.protocol
		if routeKind == httpRouteKind {
			policies := c.tls.forService(key, service, requestedPort)
			policy = cmp.Or(policies[port.Name], policies[""])
			if policy != nil {
				settings = policy.origin(settings)
			}
			var supported bool
			protocol, supported = httpBackendProtocol(settings.protocol, valueOr(port.AppProtocol, ""))
			if !supported {
				return invalid, &problem{string(gatewayv1.RouteReasonUnsupportedProtocol), fmt.Sprintf("Service %s port %d has incompatible appProtocol %q", key, requestedPort, valueOr(port.AppProtocol, ""))}
			}
			if policy != nil && policy.failure != nil {
				return invalid, policy.backendProblem(routeNamespace)
			}
		}
		origin := settings.request
		if protocol == "https" && serverName != "" && origin["originServerName"] == nil && origin["matchSNItoHost"] != true {
			origin = map[string]any{"originServerName": serverName}
			maps.Copy(origin, settings.request)
		}
		return resolvedBackend{
			service: protocol + "://" + net.JoinHostPort(host, strconv.Itoa(int(requestedPort))),
			origin:  origin,
			policy:  policy,
		}, nil
	}
	if nonTCPPort {
		if routeKind == httpRouteKind {
			c.tls.forService(key, service, requestedPort)
		}
		return invalid, &problem{string(gatewayv1.RouteReasonUnsupportedProtocol), fmt.Sprintf("Service %s port %d does not expose TCP", key, requestedPort)}
	}
	return invalid, &problem{string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Service %s has no port %d", key, requestedPort)}
}

func (c *compiler) backendHost(service *corev1.Service) (host, serverName string, failure *problem) {
	key := objectKey(service)
	if service.Spec.Type == corev1.ServiceTypeExternalName {
		host, valid := externalHostname(service.Spec.ExternalName, false)
		if !valid {
			return "", "", &problem{string(gatewayv1.RouteReasonInvalidKind), fmt.Sprintf("ExternalName Service %s requires a valid DNS target", key)}
		}
		if !c.allowsExternalName(host) {
			return "", "", &problem{string(gatewayv1.RouteReasonRefNotPermitted), fmt.Sprintf("ExternalName Service %s targets %q, which does not match Gateway annotation %s", key, host, allowedExternalNamesAnnotation)}
		}
		// An absolute DNS name bypasses the connector's DNS search list.
		return host + ".", "", nil
	}
	if net.ParseIP(service.Spec.ClusterIP) == nil {
		return "", "", &problem{string(gatewayv1.RouteReasonInvalidKind), fmt.Sprintf("Service %s must be a non-headless Service with a cluster IP", key)}
	}
	serverName = service.Name + "." + service.Namespace + ".svc." + c.clusterDomain
	if !validHostname(serverName, false) {
		return "", "", &problem{string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Service %s does not have a valid Kubernetes DNS name", key)}
	}
	return service.Spec.ClusterIP, serverName, nil
}

func (c *compiler) allowsExternalName(host string) bool {
	if _, exact := c.allowedExternalNames[host]; exact {
		return true
	}
	_, parent, _ := strings.Cut(host, ".")
	_, allowed := c.allowedExternalNames["*."+parent]
	return allowed
}

func parseAllowedExternalNames(value string) (map[string]struct{}, *problem) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	names := make(map[string]struct{})
	for i, entry := range strings.Split(value, ",") {
		host, valid := externalHostname(strings.TrimSpace(entry), true)
		if !valid {
			return nil, &problem{string(gatewayv1.GatewayReasonInvalidParameters), fmt.Sprintf("Entry %d in Gateway annotation %s must be a DNS hostname or a wildcard like *.example.net", i+1, allowedExternalNamesAnnotation)}
		}
		if domain, ok := strings.CutPrefix(host, "*."); ok {
			if suffix, _ := publicsuffix.PublicSuffix(host); suffix == domain || suffix == host {
				return nil, &problem{string(gatewayv1.GatewayReasonInvalidParameters), fmt.Sprintf("Entry %d in Gateway annotation %s cannot use a wildcard over a public suffix", i+1, allowedExternalNamesAnnotation)}
			}
		}
		names[host] = struct{}{}
	}
	return names, nil
}

func externalHostname(value string, allowWildcard bool) (string, bool) {
	if strings.ContainsFunc(value, func(r rune) bool { return r > unicode.MaxASCII }) {
		return "", false
	}
	host := strings.ToLower(strings.TrimSuffix(value, "."))
	dot := strings.LastIndexByte(host, '.')
	return host, dot > 0 && strings.Trim(host[dot+1:], "0123456789") != "" && validHostname(host, allowWildcard)
}

func httpBackendProtocol(override, application string) (string, bool) {
	switch application {
	case "":
		return cmp.Or(override, "http"), true
	case "http", "kubernetes.io/ws":
		return "http", override == "" || override == "http"
	case "https", "kubernetes.io/wss":
		return "https", override == "" || override == "https"
	default:
		return "", false
	}
}

func (c *compiler) permitsBackend(namespace string, kind gatewayv1.Kind, target types.NamespacedName) bool {
	for _, grant := range c.grants[target.Namespace] {
		fromMatches := false
		for _, from := range grant.Spec.From {
			if from.Group == gatewayv1.GroupName && from.Kind == kind && string(from.Namespace) == namespace {
				fromMatches = true
				break
			}
		}
		if !fromMatches {
			continue
		}
		for _, to := range grant.Spec.To {
			if to.Group == "" && to.Kind == "Service" && (to.Name == nil || string(*to.Name) == target.Name) {
				return true
			}
		}
	}
	return false
}

type backendDiagnostics struct {
	reference, tls *problem
	hasPolicy      bool
	bundlePolicies map[*gatewayv1.BackendTLSPolicy]bool
}

func (d *backendDiagnostics) resolveBackends(c *compiler, namespace string, kind gatewayv1.Kind, refs []gatewayv1.BackendRef, settings originSettings) (resolvedBackend, *problem) {
	backend := resolvedBackend{service: badUpstream}
	active := 0
	for _, ref := range refs {
		weight := valueOr(ref.Weight, 1)
		if weight < 0 || weight > 1000000 {
			return resolvedBackend{service: badUpstream}, unsupported("Backend weight is out of range")
		}
		upstream, failure := c.resolveBackend(namespace, kind, ref.BackendObjectReference, settings)
		if failure != nil && failure.reason == invalidBackendTLS {
			d.hasPolicy = true
			d.tls = cmp.Or(d.tls, failure)
		} else {
			d.hasPolicy = d.hasPolicy || upstream.policy != nil
			d.reference = cmp.Or(d.reference, failure)
		}
		if upstream.policy != nil && upstream.policy.ca != nil {
			if d.bundlePolicies == nil {
				d.bundlePolicies = make(map[*gatewayv1.BackendTLSPolicy]bool)
			}
			d.bundlePolicies[upstream.policy.policy] = true
		}
		if weight > 0 {
			active++
			backend = upstream
		}
	}
	if active > 1 {
		return resolvedBackend{service: badUpstream}, unsupported("Cloudflare Tunnel requires one active backend per rule")
	}
	return backend, nil
}

func unsupported(message string) *problem {
	return &problem{string(gatewayv1.RouteReasonUnsupportedValue), message}
}
