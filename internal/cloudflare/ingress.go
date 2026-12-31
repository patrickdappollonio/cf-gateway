package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	"github.com/go-logr/logr"
)

// Rule describes one ordered ingress match and whether it needs DNS publication.
type Rule struct {
	Hostname   string
	Path       string
	Service    string
	Origin     map[string]any
	DisableDNS bool
}

type ingressRule struct {
	Hostname string         `json:"hostname,omitempty"`
	Path     string         `json:"path,omitempty"`
	Service  string         `json:"service"`
	Origin   map[string]any `json:"originRequest,omitempty"`
}

type tunnelConfig struct {
	Ingress []ingressRule  `json:"ingress"`
	Origin  map[string]any `json:"originRequest,omitempty"`
}

func (c *Client) planIngress(rules []Rule) (tunnelConfig, map[dnsRecordKey]struct{}, error) {
	config := tunnelConfig{Ingress: make([]ingressRule, 0, len(rules)+1)}

	for i, rule := range rules {
		name := dnsName(rule.Hostname)
		if name != "" && name != "*" && !validDNSName(strings.TrimPrefix(name, "*.")) {
			return tunnelConfig{}, nil, publicErrorf("ingress rule %d has an invalid hostname", i+1)
		}
		if (name == "" || name == "*") && rule.Path == "" {
			return tunnelConfig{}, nil, publicErrorf("ingress rule %d matches every request before the final catch-all", i+1)
		}
		if _, err := regexp.Compile(rule.Path); err != nil {
			return tunnelConfig{}, nil, publicErrorf("ingress rule %d has an invalid path expression", i+1)
		}
		if strings.TrimSpace(rule.Service) == "" {
			return tunnelConfig{}, nil, publicErrorf("ingress rule %d has an empty service", i+1)
		}
		origin, err := originRequest(rule.Origin)
		if err != nil {
			return tunnelConfig{}, nil, publicErrorf("ingress rule %d: %w", i+1, err)
		}
		config.Ingress = append(config.Ingress, ingressRule{Hostname: name, Path: rule.Path, Service: rule.Service, Origin: origin})
	}
	config.Ingress = append(config.Ingress, ingressRule{Service: "http_status:404"})
	return config, c.desiredDNS(rules), nil
}

func originRequest(input map[string]any) (map[string]any, error) {
	origin := maps.Clone(input)
	for _, key := range []string{"connectTimeout", "tlsTimeout", "tcpKeepAlive", "keepAliveTimeout"} {
		value, exists := origin[key]
		if !exists {
			continue
		}
		text, ok := value.(string)
		duration, err := time.ParseDuration(text)
		if !ok || err != nil || duration < 0 || duration%time.Second != 0 {
			return nil, publicErrorf("originRequest %s requires a whole-second duration", key)
		}
		origin[key] = int64(duration / time.Second)
	}
	return origin, nil
}

func (c *Client) syncIngress(ctx context.Context, id string, desired tunnelConfig) error {
	config := struct {
		Config tunnelConfig `json:"config"`
	}{Config: desired}
	body, err := json.Marshal(config)
	if err != nil {
		return publicError("cannot encode the Cloudflare ingress configuration")
	}

	var current struct {
		Success bool `json:"success"`
		Result  struct {
			Config tunnelConfig `json:"config"`
		} `json:"result"`
	}
	_, err = c.tunnels.Configurations.Get(withOperation(ctx, "get tunnel configuration"), id, zero_trust.TunnelCloudflaredConfigurationGetParams{
		AccountID: cf.String(c.accountID),
	}, option.WithResponseBodyInto(&current))
	switch {
	case hasStatus(err, http.StatusNotFound):
	case err != nil:
		return apiFailure("get tunnel configuration", err)
	case !current.Success:
		return publicError("Cloudflare did not return a successful tunnel configuration response")
	default:
		config.Config = current.Result.Config
		currentBody, err := json.Marshal(config)
		if err != nil {
			return publicError("cannot compare the current Cloudflare ingress configuration")
		}
		if bytes.Equal(body, currentBody) {
			logr.FromContextOrDiscard(ctx).V(4).Info("Tunnel configuration unchanged")
			return nil
		}
	}

	var updated struct {
		Success bool `json:"success"`
	}
	_, err = c.tunnels.Configurations.Update(withOperation(ctx, "update tunnel configuration"), id, zero_trust.TunnelCloudflaredConfigurationUpdateParams{
		AccountID: cf.String(c.accountID),
	}, option.WithRequestBody("application/json", body), option.WithResponseBodyInto(&updated))
	if err != nil {
		return apiFailure("update tunnel configuration", err)
	}
	if !updated.Success {
		return publicError("Cloudflare update tunnel configuration: unsuccessful response")
	}
	logr.FromContextOrDiscard(ctx).Info("Published tunnel configuration", "rules", len(desired.Ingress)-1)
	return nil
}
