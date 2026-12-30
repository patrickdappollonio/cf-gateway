package gateway

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

const AnnotationPrefix = "cf-gateway.dev/"

const TCPHostnameAnnotation = AnnotationPrefix + "hostname"

var validAccessAUD = regexp.MustCompile(`^[0-9a-f]{64}$`)

type originSettings struct {
	protocol   string
	request    map[string]any
	disableDNS bool
}

func parseOrigin(annotations map[string]string, tcp bool) (originSettings, *problem) {
	var settings originSettings
	settings.protocol = annotations[AnnotationPrefix+"backend-protocol"]
	if tcp {
		switch settings.protocol {
		case "":
			settings.protocol = "tcp"
		case "tcp", "ssh", "rdp", "smb":
		default:
			return settings, unsupported(AnnotationPrefix + "backend-protocol must be tcp, ssh, rdp, or smb on TCPRoute")
		}
	} else if settings.protocol != "" && settings.protocol != "http" && settings.protocol != "https" {
		return settings, unsupported(AnnotationPrefix + "backend-protocol must be http or https on HTTPRoute")
	}

	lookup := func(key string) (string, bool) {
		value, present := annotations[AnnotationPrefix+key]
		return value, present
	}
	set := func(key string, value any) {
		if settings.request == nil {
			settings.request = make(map[string]any)
		}
		settings.request[key] = value
	}
	if value, present := lookup("access"); present {
		team, audience, ok := strings.Cut(value, "/")
		if tcp || !ok || len(validation.IsDNS1123Label(team)) != 0 || !validAccessAUD.MatchString(audience) {
			return settings, annotationProblem("access", "requires an HTTPRoute and team-name/AUD with a lowercase DNS label and 64 lowercase hexadecimal digits")
		}
		set("access", map[string]any{"required": true, "teamName": team, "audTag": []string{audience}})
	}
	if value, present := lookup("http-host-header"); present {
		if tcp || !validHostHeader(value) {
			return settings, annotationProblem("http-host-header", "requires an HTTPRoute and a valid hostname with an optional port")
		}
		set("httpHostHeader", value)
	}
	if value, present := lookup("origin-server-name"); present {
		if tcp || !validHostname(strings.ToLower(value), false) {
			return settings, annotationProblem("origin-server-name", "requires an HTTPRoute and a valid DNS hostname")
		}
		set("originServerName", strings.ToLower(value))
	}
	if legacy, present := lookup("proxy-ssl-verify"); present {
		_, modern := lookup("no-tls-verify")
		if tcp || modern || (legacy != "on" && legacy != "off") {
			return settings, annotationProblem("proxy-ssl-verify", "requires an HTTPRoute, on or off, and no no-tls-verify annotation")
		}
		set("noTLSVerify", legacy == "off")
	}
	for _, option := range []struct {
		annotation string
		field      string
		httpOnly   bool
	}{
		{"no-happy-eyeballs", "noHappyEyeballs", true},
		{"no-tls-verify", "noTLSVerify", true},
		{"match-sni-to-host", "matchSNItoHost", true},
		{"disable-chunked-encoding", "disableChunkedEncoding", true},
		{"http2-origin", "http2Origin", true},
		{"disable-dns-management", "", false},
	} {
		value, present := lookup(option.annotation)
		if !present {
			continue
		}
		if (value != "true" && value != "false") || (tcp && option.httpOnly) {
			return settings, annotationProblem(option.annotation, "requires true or false on a compatible route type")
		}
		enabled := value == "true"
		if option.field == "" {
			settings.disableDNS = enabled
		} else {
			set(option.field, enabled)
		}
	}
	if settings.request["matchSNItoHost"] == true && settings.request["originServerName"] != nil {
		return settings, annotationProblem("match-sni-to-host", "cannot be combined with origin-server-name")
	}
	for _, option := range []struct {
		annotation string
		field      string
		httpOnly   bool
	}{
		{"connect-timeout", "connectTimeout", false},
		{"tls-timeout", "tlsTimeout", true},
		{"tcp-keepalive", "tcpKeepAlive", false},
		{"keepalive-timeout", "keepAliveTimeout", true},
	} {
		value, present := lookup(option.annotation)
		if !present {
			continue
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration < 0 || duration%time.Second != 0 || (tcp && option.httpOnly) {
			return settings, annotationProblem(option.annotation, "requires a nonnegative duration in whole seconds on a compatible route type")
		}
		set(option.field, duration.String())
	}
	if value, present := lookup("keepalive-connections"); present {
		count, err := strconv.ParseUint(value, 10, 31)
		if err != nil || tcp {
			return settings, annotationProblem("keepalive-connections", "requires a nonnegative integer on HTTPRoute")
		}
		set("keepAliveConnections", int(count))
	}
	return settings, nil
}

func (s originSettings) validateTLS(backend resolvedBackend) *problem {
	if !strings.HasPrefix(backend.service, "https://") {
		if s.requiresTLS() {
			return unsupported("Origin TLS annotations require an HTTPS backend")
		}
		return nil
	}
	if backend.origin["matchSNItoHost"] != true {
		return nil
	}
	const alternative = ". Use origin-server-name instead of match-sni-to-host"
	header, _ := backend.origin["httpHostHeader"].(string)
	if _, _, err := net.SplitHostPort(header); err == nil {
		return annotationProblem("match-sni-to-host", "cannot use an http-host-header with a port"+alternative)
	}
	if backend.origin["http2Origin"] == true {
		return annotationProblem("match-sni-to-host", "cannot negotiate HTTP/2 with http2-origin enabled"+alternative)
	}
	if backend.origin["tlsTimeout"] != nil {
		return annotationProblem("match-sni-to-host", "bypasses tls-timeout and the default TLS handshake timeout"+alternative)
	}
	return nil
}

func (s originSettings) requiresTLS() bool {
	return s.request["http2Origin"] == true || s.request["originServerName"] != nil || s.request["noTLSVerify"] != nil ||
		s.request["tlsTimeout"] != nil || s.request["matchSNItoHost"] != nil
}

func annotationProblem(key, message string) *problem {
	return unsupported(fmt.Sprintf("Annotation %s%s %s", AnnotationPrefix, key, message))
}

func validHostHeader(value string) bool {
	if !strings.Contains(value, ":") {
		return validHostname(strings.ToLower(value), false) || net.ParseIP(value) != nil
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		return net.ParseIP(value[1:len(value)-1]) != nil
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil || (!validHostname(strings.ToLower(host), false) && net.ParseIP(host) == nil) {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number > 0
}
