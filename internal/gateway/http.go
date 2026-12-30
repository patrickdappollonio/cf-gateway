package gateway

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type httpCandidate struct {
	rule         Rule
	policy       *tlsPolicy
	route        *gatewayv1.HTTPRoute
	originalHost string
	match        httpMatch
	ruleIndex    int
}

type httpMatch struct {
	pattern     string
	invalidUTF8 bool
	pathOrder   httpPathOrder
	length      int
}

type httpPathOrder uint8

const (
	httpPathExact httpPathOrder = iota
	httpPathGuard
	httpPathRegex
	httpPathRegexGuard
	httpPathPrefix
)

type httpRule struct {
	matches   []httpMatch
	backend   resolvedBackend
	ruleIndex int
	rejected  *problem
}

type hostMatch struct {
	effective string
	original  string
}

func (c *compiler) compileHTTP(route *gatewayv1.HTTPRoute, result *Result) []gatewayv1.RouteParentStatus {
	parents := c.parents(route.Namespace, route.Spec.ParentRefs)
	if len(parents) == 0 {
		return nil
	}
	clear(c.tls.routePolicies)
	settings, originProblem := parseOrigin(route.Annotations, false)
	rules, rejected, diagnostics, partial := c.compileHTTPRules(route, settings, originProblem)
	key := objectKey(route)
	seen := make(map[*listener]bool)
	statuses := make([]gatewayv1.RouteParentStatus, 0, len(parents))
	for _, parent := range parents {
		listeners, attachmentProblem := c.matchingListeners(parent, route.Namespace, httpRouteKind)
		if attachmentProblem != nil {
			statuses = append(statuses, parentStatus(parent, route.Generation, attachmentProblem, diagnostics, nil))
			continue
		}
		matched := false
		var hostnameProblem *problem
		for _, l := range listeners {
			hosts, failure := intersectHTTPHostnames(l.hostname, route.Spec.Hostnames)
			if len(hosts) == 0 {
				if hostnameProblem == nil || failure.reason == string(gatewayv1.RouteReasonUnsupportedValue) {
					hostnameProblem = failure
				}
				continue
			}
			matched = true
			if seen[l] {
				continue
			}
			seen[l] = true
			if rejected == nil {
				l.attached[key] = true
			}
			for _, host := range hosts {
				for _, rule := range rules {
					for _, match := range rule.matches {
						path := match.pattern
						if host.effective == "" && path == "" {
							path = "^/"
						}
						l.http = append(l.http, httpCandidate{
							policy: rule.backend.policy, route: route, originalHost: host.original, match: match, ruleIndex: rule.ruleIndex,
							rule: Rule{Hostname: host.effective, Path: path, Service: rule.backend.service,
								Origin: rule.backend.origin, DisableDNS: host.effective == "" || settings.disableDNS || rule.rejected != nil},
						})
					}
				}
			}
		}
		if !matched {
			statuses = append(statuses, parentStatus(parent, route.Generation, hostnameProblem, diagnostics, nil))
			continue
		}
		statuses = append(statuses, parentStatus(parent, route.Generation, rejected, diagnostics, partial))
	}
	if len(seen) > 0 && rejected == nil {
		for policy, conditions := range c.tls.routePolicies {
			key := objectKey(policy)
			result.BackendTLSPolicies[key] = mergePolicyStatus(policy, result.BackendTLSPolicies[key], conditions)
		}
		for policy := range diagnostics.bundlePolicies {
			c.tls.bundleRoutes[policy] = append(c.tls.bundleRoutes[policy], route)
		}
	}
	return statuses
}

func (c *compiler) compileHTTPRules(route *gatewayv1.HTTPRoute, settings originSettings, originProblem *problem) ([]httpRule, *problem, backendDiagnostics, *problem) {
	spec := route.Spec.Rules
	if len(spec) == 0 {
		spec = []gatewayv1.HTTPRouteRule{{}}
	}
	rules := make([]httpRule, 0, len(spec))
	var issues []string
	accepted := false
	var diagnostics backendDiagnostics
	for index, rule := range spec {
		r := httpRule{ruleIndex: index, backend: resolvedBackend{service: badUpstream}, rejected: originProblem}
		var rewriteHostname string
		if r.rejected == nil {
			rewriteHostname, r.rejected = httpRuleRewriteHostname(rule, settings)
		}
		skipped := r.compileMatches(rule.Matches)
		if len(skipped) > 0 {
			issues = append(issues, fmt.Sprintf("%d matches [%s] (method, header and query matching are unsupported)", index+1, strings.Join(skipped, ", ")))
		}
		refs := make([]gatewayv1.BackendRef, 0, len(rule.BackendRefs))
		for _, ref := range rule.BackendRefs {
			refs = append(refs, ref.BackendRef)
		}
		backend, unsupportedBackend := diagnostics.resolveBackends(c, route.Namespace, httpRouteKind, refs, settings)
		if r.rejected == nil {
			r.rejected = unsupportedBackend
		}
		if r.rejected == nil && backend.service != badUpstream {
			r.rejected = settings.validateTLS(backend)
		}
		if r.rejected == nil {
			if rewriteHostname != "" && backend.service != badUpstream {
				origin := make(map[string]any, len(backend.origin)+1)
				maps.Copy(origin, backend.origin)
				origin["httpHostHeader"] = rewriteHostname
				backend.origin = origin
			}
			r.backend = backend
			accepted = accepted || len(r.matches) > 0
		} else {
			issues = append(issues, fmt.Sprintf("%d (%s)", index+1, r.rejected.message))
		}
		rules = append(rules, r)
	}
	if !accepted {
		return rules, unsupported("Unsupported rules " + strings.Join(issues, ", ")), diagnostics, nil
	}
	if len(issues) > 0 {
		return rules, nil, diagnostics, unsupported("Dropped Rule " + strings.Join(issues, ", "))
	}
	return rules, nil, diagnostics, nil
}

func (r *httpRule) compileMatches(matches []gatewayv1.HTTPRouteMatch) []string {
	if len(matches) == 0 {
		matches = []gatewayv1.HTTPRouteMatch{{}}
	}
	var skipped []string
	for i, match := range matches {
		if match.Method != nil || len(match.Headers) > 0 || len(match.QueryParams) > 0 {
			skipped = append(skipped, fmt.Sprint(i+1))
			continue
		}
		path, failure := compileHTTPPath(match.Path)
		if failure != nil && r.rejected == nil {
			r.rejected = failure
		}
		r.matches = append(r.matches, path)
	}
	return skipped
}

func httpRuleRewriteHostname(rule gatewayv1.HTTPRouteRule, settings originSettings) (string, *problem) {
	hostname, failure := httpRewriteHostname(rule.Filters, "HTTPRoute")
	if failure != nil {
		return "", failure
	}
	switch {
	case rule.Timeouts != nil:
		return "", unsupported("HTTPRoute request timeouts are unsupported")
	case rule.Retry != nil:
		return "", unsupported("HTTPRoute retry is unsupported")
	case rule.SessionPersistence != nil:
		return "", unsupported("HTTPRoute session persistence is unsupported")
	}
	for _, ref := range rule.BackendRefs {
		if valueOr(ref.Weight, 1) == 0 {
			continue
		}
		backendHostname, failure := httpRewriteHostname(ref.Filters, "HTTPRoute backend")
		if failure != nil {
			return "", failure
		}
		if backendHostname == "" {
			continue
		}
		if hostname != "" && hostname != backendHostname {
			return "", unsupported("HTTPRoute rule and backend URLRewrite hostnames conflict")
		}
		hostname = backendHostname
	}
	if hostname != "" {
		if header, present := settings.request["httpHostHeader"].(string); present && !strings.EqualFold(header, hostname) {
			return "", unsupported("URLRewrite hostname conflicts with annotation " + AnnotationPrefix + "http-host-header")
		}
		if settings.request["matchSNItoHost"] == true {
			return "", unsupported("URLRewrite hostname cannot be combined with " + AnnotationPrefix + "match-sni-to-host: the rewritten Host would also set SNI")
		}
	}
	return hostname, nil
}

func httpRewriteHostname(filters []gatewayv1.HTTPRouteFilter, scope string) (string, *problem) {
	if len(filters) == 0 {
		return "", nil
	}
	filter := filters[0]
	rewrite := filter.URLRewrite
	switch {
	case filter.Type != gatewayv1.HTTPRouteFilterURLRewrite:
		return "", unsupported(fmt.Sprintf("%s filter %q is unsupported", scope, filter.Type))
	case len(filters) > 1:
		return "", unsupported(scope + " URLRewrite cannot be combined with another filter")
	case rewrite == nil || filter.RequestHeaderModifier != nil || filter.ResponseHeaderModifier != nil ||
		filter.RequestMirror != nil || filter.RequestRedirect != nil || filter.CORS != nil ||
		filter.ExternalAuth != nil || filter.ExtensionRef != nil:
		return "", unsupported(scope + " URLRewrite filter configuration is invalid")
	case rewrite.Path != nil:
		return "", unsupported(scope + " URLRewrite path is unsupported")
	}
	hostname := string(valueOr(rewrite.Hostname, ""))
	if !validHostname(hostname, false) {
		return "", unsupported(scope + " URLRewrite requires a precise DNS hostname")
	}
	return hostname, nil
}

var validHTTPPath = regexp.MustCompile(`^(?:[-A-Za-z0-9/._~!$&'()*+,;=:@]|%[0-9a-fA-F]{2})+$`)

func compileHTTPPath(match *gatewayv1.HTTPPathMatch) (httpMatch, *problem) {
	pathType, value := gatewayv1.PathMatchPathPrefix, "/"
	if match != nil {
		pathType = valueOr(match.Type, pathType)
		value = valueOr(match.Value, value)
	}
	var result httpMatch
	var invalid *problem
	switch pathType {
	case gatewayv1.PathMatchRegularExpression:
		result.pattern, result.pathOrder, invalid = compileHTTPRegex(value)
		if invalid != nil {
			return result, invalid
		}
	case gatewayv1.PathMatchExact, gatewayv1.PathMatchPathPrefix:
		path, err := url.PathUnescape(value)
		if err != nil || len(value) > 1024 || !strings.HasPrefix(path, "/") {
			result.pattern, result.pathOrder = "^", httpPathGuard
			return result, unsupported("HTTPRoute path is invalid")
		}
		result.invalidUTF8 = !utf8.ValidString(path)
		if !validHTTPPath.MatchString(value) || result.invalidUTF8 ||
			strings.Contains(strings.ToLower(value), "%2f") || invalidDecodedPath(path) {
			// Go's regexp matcher reads each invalid UTF-8 byte as one replacement rune.
			path = string([]rune(path))
			invalid = unsupported("HTTPRoute path is invalid")
		}
		result.pathOrder = httpPathPrefix
		if pathType == gatewayv1.PathMatchExact {
			result.pattern, result.pathOrder = "^"+regexp.QuoteMeta(path)+"$", httpPathExact
		} else if path != "/" {
			path = strings.TrimSuffix(path, "/")
			result.pattern = "^" + regexp.QuoteMeta(path) + "(?:/|$)"
		}
		if path != "/" {
			result.length = len(path)
		}
	default:
		result.pattern, result.pathOrder = "^", httpPathGuard
		return result, unsupported(fmt.Sprintf("HTTPRoute path match type %q is unsupported", pathType))
	}
	return result, invalid
}

func invalidDecodedPath(path string) bool {
	return strings.Contains(path, "//") || strings.Contains(path, "\\") ||
		strings.Contains(path, "/./") || strings.Contains(path, "/../") || strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..") ||
		strings.ContainsFunc(path, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func compileHTTPRegex(value string) (string, httpPathOrder, *problem) {
	if utf8.RuneCountInString(value) > 1024 {
		return "^", httpPathRegexGuard, unsupported("HTTPRoute regular expression path exceeds 1024 characters")
	}
	if _, err := regexp.Compile(value); err != nil {
		return regexRejection(value), httpPathRegexGuard, unsupported("HTTPRoute regular expression path is invalid Go regexp syntax")
	}
	if value == "" {
		value = "^"
	}
	return value, httpPathRegex, nil
}

var anchoredLiteral = regexp.MustCompile(`^\^/[-A-Za-z0-9_/]*`)
var literalLookahead = regexp.MustCompile(`\(\?[=!][-A-Za-z0-9_/]+\)`)

func regexRejection(value string) string {
	// Ignoring literal lookaheads widens the rejection. Compiling the whole
	// expression preserves flags across alternatives, including case folding.
	if !strings.ContainsAny(value, `[\`) && literalLookahead.MatchString(value) {
		guard := literalLookahead.ReplaceAllString(value, "(?:)")
		if _, err := regexp.Compile(guard); err == nil {
			return guard
		}
	}
	// Unknown syntax can reserve a whole prefix, or all paths for alternation.
	prefix := anchoredLiteral.FindString(value)
	if prefix == "" || strings.Contains(value, "|") {
		return "^"
	}
	if len(prefix) < len(value) && strings.ContainsRune("*?{", rune(value[len(prefix)])) {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix
}

func intersectHTTPHostnames(listenerHost string, routeHosts []gatewayv1.Hostname) ([]hostMatch, *problem) {
	if len(routeHosts) == 0 {
		return []hostMatch{{effective: listenerHost}}, nil
	}
	var matches []hostMatch
	seen := make(map[string]bool)
	for _, hostname := range routeHosts {
		routeHost := strings.ToLower(string(hostname))
		if !validHostname(routeHost, true) {
			return nil, unsupported(fmt.Sprintf("HTTPRoute hostname %q is invalid", hostname))
		}
		effective, intersects := hostnameIntersection(listenerHost, routeHost)
		if intersects && !seen[routeHost] {
			matches = append(matches, hostMatch{effective, routeHost})
			seen[routeHost] = true
		}
	}
	if len(matches) == 0 {
		return nil, &problem{string(gatewayv1.RouteReasonNoMatchingListenerHostname), "HTTPRoute hostnames do not intersect with the selected listener"}
	}
	return matches, nil
}

func (c *compiler) httpRules(result *Result, preferred map[string][]byte) []Rule {
	var listeners []*listener
	for i := range c.listeners {
		l := &c.listeners[i]
		if l.accepted && l.spec.Protocol == gatewayv1.HTTPProtocolType && l.spec.Port == 80 {
			listeners = append(listeners, l)
		}
	}
	slices.SortFunc(listeners, func(a, b *listener) int {
		return cmp.Or(compareHostname(a.hostname, b.hostname), cmp.Compare(a.spec.Name, b.spec.Name))
	})
	var rules []Rule
	var reserved []string
	seen := make(map[[2]string]int)
	remaining := maxGatewayCABytes
	admitted := map[string][]byte{}
	rejected := make(map[*gatewayv1.BackendTLSPolicy]bool)
	applyBundle := func(p *tlsPolicy, rule *Rule) {
		if admitted[p.ca.key] == nil {
			if p.ca.size > remaining {
				rejected[p.policy] = true
				rule.Service, rule.Origin = badUpstream, nil
				return
			}
			data := c.tls.cas.materialize(p.ca)
			if data == nil {
				rule.Service, rule.Origin = badUpstream, nil
				return
			}
			remaining -= len(data)
			admitted[p.ca.key] = data
		}
		result.CABundles[p.ca.path] = admitted[p.ca.key]
	}
	type bundleRule struct {
		index  int
		policy *tlsPolicy
	}
	var pending []bundleRule
	priorities := make(map[*caBundle]bool)
	add := func(candidate httpCandidate) {
		rule := candidate.rule
		key := [2]string{rule.Hostname, rule.Path}
		if i, ok := seen[key]; ok {
			rules[i].DisableDNS = rules[i].DisableDNS && rule.DisableDNS
			return
		}
		seen[key] = len(rules)
		if p := candidate.policy; p != nil && p.ca != nil {
			priority, checked := priorities[p.ca]
			if !checked && len(preferred) > 0 {
				priority = c.tls.cas.preferred(p.ca, preferred)
				priorities[p.ca] = priority
			}
			if len(preferred) == 0 || priority {
				applyBundle(p, &rule)
			} else {
				pending = append(pending, bundleRule{len(rules), p})
			}
		}
		rules = append(rules, rule)
	}
	for _, l := range listeners {
		slices.SortFunc(l.http, compareHTTP)
		for _, candidate := range l.http {
			if !hostnameReserved(reserved, candidate.rule.Hostname) {
				add(candidate)
			}
		}
		// An accepted listener owns its hostname space even when every attached route misses the path.
		if validHostname(l.hostname, true) && !hostnameReserved(reserved, l.hostname) {
			add(httpCandidate{rule: Rule{Hostname: l.hostname, Service: notFound, DisableDNS: true}})
			reserved = append(reserved, l.hostname)
		}
	}
	for _, ref := range pending {
		applyBundle(ref.policy, &rules[ref.index])
	}
	if c.tls.cas != nil {
		c.tls.cas.cache = admitted
		c.tls.cas.remaining = remaining
	}
	if len(rejected) > 0 {
		for _, l := range listeners {
			for _, candidate := range l.http {
				if p := candidate.policy; p != nil && rejected[p.policy] {
					for _, route := range c.tls.bundleRoutes[p.policy] {
						p.rejectBundle(result, route)
					}
					delete(rejected, p.policy)
				}
			}
		}
	}
	return rules
}

func hostnameReserved(reserved []string, hostname string) bool {
	for _, host := range reserved {
		if effective, matches := hostnameIntersection(host, hostname); matches && effective == hostname {
			return true
		}
	}
	return false
}

func compareHTTP(a, b httpCandidate) int {
	return cmp.Or(
		compareHostname(a.rule.Hostname, b.rule.Hostname),
		trueFirst(a.match.invalidUTF8, b.match.invalidUTF8),
		compareHostname(a.originalHost, b.originalHost),
		cmp.Compare(a.match.pathOrder, b.match.pathOrder),
		cmp.Compare(b.match.length, a.match.length),
		compareRoutes(a.route, b.route),
		cmp.Compare(a.ruleIndex, b.ruleIndex),
		cmp.Compare(a.rule.Path, b.rule.Path),
	)
}

func trueFirst(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return -1
	}
	return 1
}
