package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	"github.com/go-logr/logr"
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type Client struct {
	accountID string
	zones     map[string]string
	tunnels   *zero_trust.TunnelCloudflaredService
	records   *dns.RecordService
}

// ValidZoneID checks an already normalized Cloudflare zone identifier.
func ValidZoneID(id string) bool { return identifier.MatchString(id) }

// New uses an API token scoped to the given account and DNS zones.
func New(token, accountID string, zones map[string]string) (*Client, error) {
	return newClient(token, accountID, zones)
}

func newClient(token, accountID string, zones map[string]string, options ...option.RequestOption) (*Client, error) {
	token = strings.TrimSpace(token)
	accountID = strings.TrimSpace(accountID)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("a valid Cloudflare API token is required")
	}
	if !identifier.MatchString(accountID) {
		return nil, errors.New("a valid Cloudflare account ID is required")
	}

	normalized := make(map[string]string, len(zones))
	for name, id := range zones {
		name = dnsName(name)
		id = strings.TrimSpace(id)
		if !validDNSName(name) || !ValidZoneID(id) {
			return nil, errors.New("invalid Cloudflare DNS zone name or ID")
		}
		if oldID, ok := normalized[name]; ok && oldID != id {
			return nil, fmt.Errorf("multiple Cloudflare zone IDs for %s", name)
		}
		normalized[name] = id
	}
	options = append([]option.RequestOption{
		option.WithEnvironmentProduction(),
		option.WithAPIToken(token),
		option.WithRequestTimeout(20 * time.Second),
		option.WithMiddleware(logAttempt),
	}, options...)
	return &Client{
		accountID: accountID,
		zones:     normalized,
		tunnels:   zero_trust.NewTunnelCloudflaredService(options...),
		records:   dns.NewRecordService(options...),
	}, nil
}

func withOperation(ctx context.Context, operation string) context.Context {
	log := logr.FromContextOrDiscard(ctx)
	if !log.V(4).Enabled() {
		return ctx
	}
	return logr.NewContext(ctx, log.WithValues("operation", operation))
}

func logAttempt(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	log := logr.FromContextOrDiscard(req.Context()).V(4)
	if !log.Enabled() {
		return next(req)
	}
	start := time.Now()
	res, err := next(req)
	elapsed := time.Since(start)
	if count, parseErr := strconv.ParseUint(req.Header.Get("X-Stainless-Retry-Count"), 10, 32); parseErr == nil {
		log = log.WithValues("retryCount", count)
	}
	if res != nil {
		log = log.WithValues("status", res.StatusCode)
	}
	log.Info("Cloudflare API attempt", "method", req.Method, "duration", elapsed.String(), "transportError", err != nil)
	return res, err
}

// AccountID identifies the account used for tunnel operations.
func (c *Client) AccountID() string { return c.accountID }

// Ensure returns the verified tunnel ID even when fetching the connector token fails.
func (c *Client) Ensure(ctx context.Context, uid, recordedID string) (string, string, error) {
	name, err := tunnelName(uid)
	if err != nil {
		return "", "", err
	}
	tunnel, err := c.resolveTunnel(ctx, name, recordedID)
	if err != nil {
		return "", "", err
	}
	createdTunnel := false
	if tunnel == nil {
		var created struct {
			responseStatus
			Result *shared.CloudflareTunnel `json:"result"`
		}
		_, err = c.tunnels.New(withOperation(ctx, "create tunnel"), zero_trust.TunnelCloudflaredNewParams{
			AccountID: cf.String(c.accountID),
			Name:      cf.String(name),
			ConfigSrc: cf.F(zero_trust.TunnelCloudflaredNewParamsConfigSrcCloudflare),
		}, option.WithMaxRetries(0), option.WithResponseBodyInto(&created))
		tunnel = created.Result
		if createErr := created.check("create tunnel", err); createErr != nil {
			if recordedID != "" {
				return "", "", createErr
			}
			tunnel, err = c.findTunnel(ctx, name)
			if err != nil || tunnel == nil {
				return "", "", errors.Join(createErr, err)
			}
		} else {
			createdTunnel = true
		}
	}
	if !matchesTunnel(tunnel, name) {
		return "", "", publicError("Cloudflare tunnel does not match the Gateway's remotely managed tunnel")
	}

	log := logr.FromContextOrDiscard(ctx).WithValues("tunnelID", tunnel.ID)
	switch {
	case createdTunnel:
		log.Info("Created tunnel")
	case recordedID != tunnel.ID:
		log.V(4).Info("Reused tunnel")
	default:
		log.V(4).Info("Tunnel association unchanged")
	}
	ctx = logr.NewContext(ctx, log)
	token, err := c.tunnels.Token.Get(withOperation(ctx, "get connector token"), tunnel.ID, zero_trust.TunnelCloudflaredTokenGetParams{AccountID: cf.String(c.accountID)})
	if err != nil {
		return tunnel.ID, "", apiFailure("get connector token", err)
	}
	if token == nil || strings.TrimSpace(*token) == "" {
		return tunnel.ID, "", publicError("Cloudflare returned an empty connector token")
	}
	return tunnel.ID, *token, nil
}

// DNSPlan reconciles recorded zones and returns confirmed retirements even on partial failure.
// With publish false, only stale records are removed and desired records stay untouched.
type DNSPlan func(ctx context.Context, history []string, publish bool) (retired []string, err error)

// PublishIngress returns a DNS plan only after verifying the tunnel and publishing its rules.
func (c *Client) PublishIngress(ctx context.Context, uid, id string, rules []Rule) (DNSPlan, error) {
	name, err := tunnelName(uid)
	if err != nil {
		return nil, err
	}
	config, desiredDNS, err := c.planIngress(rules)
	if err != nil {
		return nil, err
	}
	tunnel, err := c.getTunnel(ctx, name, id)
	if err != nil {
		return nil, err
	}
	if tunnel == nil {
		return nil, publicError("Cloudflare tunnel is missing")
	}
	log := logr.FromContextOrDiscard(ctx).WithValues("tunnelID", id)
	if err := c.syncIngress(logr.NewContext(ctx, log), id, config); err != nil {
		return nil, err
	}

	return func(ctx context.Context, history []string, publish bool) ([]string, error) {
		return c.syncDNS(ctx, uid, id, desiredDNS, history, publish)
	}, nil
}

// Delete can be retried after the Gateway's connectors have stopped.
func (c *Client) Delete(ctx context.Context, uid, recordedID string, history []string) ([]string, error) {
	name, err := tunnelName(uid)
	if err != nil {
		return nil, err
	}
	tunnel, err := c.resolveTunnel(ctx, name, recordedID)
	if err != nil {
		return nil, err
	}
	if tunnel != nil {
		ctx = logr.NewContext(ctx, logr.FromContextOrDiscard(ctx).WithValues("tunnelID", tunnel.ID))
	}
	retired, err := c.syncDNS(ctx, uid, "", nil, history, false)
	if err != nil || tunnel == nil {
		return retired, err
	}

	var deleted responseStatus
	_, err = c.tunnels.Delete(withOperation(ctx, "delete tunnel"), tunnel.ID, zero_trust.TunnelCloudflaredDeleteParams{AccountID: cf.String(c.accountID)}, option.WithResponseBodyInto(&deleted))
	if hasStatus(err, http.StatusNotFound) {
		return retired, nil
	}
	err = deleted.check("delete tunnel", err)
	if err == nil {
		logr.FromContextOrDiscard(ctx).Info("Deleted tunnel")
	}
	return retired, err
}

func tunnelName(uid string) (string, error) {
	if !identifier.MatchString(uid) {
		return "", publicError("a valid Gateway UID is required")
	}
	return "cfg-" + uid, nil
}

func matchesTunnel(tunnel *shared.CloudflareTunnel, name string) bool {
	return tunnel != nil && identifier.MatchString(tunnel.ID) && tunnel.Name == name && tunnel.DeletedAt.IsZero() &&
		(tunnel.ConfigSrc == shared.CloudflareTunnelConfigSrcCloudflare || (tunnel.ConfigSrc == "" && tunnel.RemoteConfig))
}

func (c *Client) getTunnel(ctx context.Context, name, id string) (*shared.CloudflareTunnel, error) {
	if !identifier.MatchString(id) {
		return nil, publicError("restore the verified Cloudflare tunnel ID")
	}
	var response struct {
		responseStatus
		Result *shared.CloudflareTunnel `json:"result"`
	}
	_, err := c.tunnels.Get(withOperation(ctx, "get tunnel"), id, zero_trust.TunnelCloudflaredGetParams{AccountID: cf.String(c.accountID)}, option.WithResponseBodyInto(&response))
	if hasStatus(err, http.StatusNotFound) {
		return nil, nil
	}
	if err := response.check("get tunnel", err); err != nil {
		return nil, err
	}
	tunnel := response.Result
	if tunnel != nil && tunnel.ID == id && !tunnel.DeletedAt.IsZero() {
		return nil, nil
	}
	if !matchesTunnel(tunnel, name) || tunnel.ID != id {
		return nil, publicErrorf("Cloudflare tunnel identity mismatch: verify the recorded ID and restore the remotely managed tunnel name %s", name)
	}
	return tunnel, nil
}

func (c *Client) resolveTunnel(ctx context.Context, name, recordedID string) (*shared.CloudflareTunnel, error) {
	if recordedID == "" {
		return c.findTunnel(ctx, name)
	}
	tunnel, err := c.getTunnel(ctx, name, recordedID)
	if err != nil || tunnel != nil {
		return tunnel, err
	}
	other, err := c.findTunnel(ctx, name)
	if other != nil {
		return nil, publicErrorf("recorded Cloudflare tunnel is missing but %s is occupied: verify the original tunnel ID and resolve the name conflict", name)
	}
	return nil, err
}

func (c *Client) findTunnel(ctx context.Context, name string) (*shared.CloudflareTunnel, error) {
	tunnels, err := listPages(func(page float64) (*pagination.V4PagePaginationArray[shared.CloudflareTunnel], error) {
		return c.tunnels.List(withOperation(ctx, "list tunnels"), zero_trust.TunnelCloudflaredListParams{
			AccountID: cf.String(c.accountID),
			Name:      cf.String(name),
			IsDeleted: cf.Bool(false),
			Page:      cf.Float(page),
		})
	})
	if err != nil {
		return nil, apiFailure("list tunnels", err)
	}
	var match *shared.CloudflareTunnel
	for _, tunnel := range tunnels {
		if tunnel.Name == "" {
			return nil, publicError("Cloudflare list tunnels: incomplete tunnel")
		}
		if tunnel.Name != name || !tunnel.DeletedAt.IsZero() {
			continue
		}
		if !matchesTunnel(&tunnel, name) || (match != nil && match.ID != tunnel.ID) {
			return nil, publicError("Cloudflare tunnel name is occupied by an ambiguous or unmanaged tunnel")
		}
		match = &tunnel
	}
	return match, nil
}

func listPages[T any](load func(float64) (*pagination.V4PagePaginationArray[T], error)) ([]T, error) {
	var results []T
	seen := make(map[string]bool)
	totals := pageTotals{}
	for number := 1; ; number++ {
		page, err := load(float64(number))
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("invalid Cloudflare pagination response")
		}
		var envelope struct {
			Success bool `json:"success"`
			Result  []struct {
				ID string `json:"id"`
			} `json:"result"`
			Info map[string]json.RawMessage `json:"result_info"`
		}
		envelope.Info = make(map[string]json.RawMessage)
		if err := json.Unmarshal([]byte(page.JSON.RawJSON()), &envelope); err != nil || !envelope.Success ||
			envelope.Info == nil || envelope.Result == nil || len(envelope.Result) != len(page.Result) {
			return nil, errors.New("invalid Cloudflare list response")
		}
		for _, item := range envelope.Result {
			if !identifier.MatchString(item.ID) || seen[item.ID] {
				return nil, errors.New("invalid or repeated Cloudflare record ID")
			}
			seen[item.ID] = true
		}
		results = append(results, page.Result...)
		done, err := totals.check(envelope.Info, number, len(page.Result), len(results))
		if err != nil {
			return nil, err
		}
		if done {
			return results, nil
		}
	}
}

type pageTotals map[string]int

func (totals pageTotals) update(info map[string]json.RawMessage, page, count int) bool {
	for _, key := range []string{"page", "count", "total_pages", "total_count", "per_page"} {
		raw, present := info[key]
		if !present {
			continue
		}
		var value *int
		if json.Unmarshal(raw, &value) != nil || value == nil || *value < 0 {
			return false
		}
		switch key {
		case "page":
			if *value != page {
				return false
			}
		case "count":
			if *value != count {
				return false
			}
		default:
			if prior, ok := totals[key]; ok && prior != *value {
				return false
			}
			totals[key] = *value
		}
	}
	return true
}

func (totals pageTotals) check(info map[string]json.RawMessage, page, count, loaded int) (bool, error) {
	invalid := errors.New("inconsistent Cloudflare pagination response")
	if !totals.update(info, page, count) {
		return false, invalid
	}
	done := count == 0
	if pages, ok := totals["total_pages"]; ok {
		switch {
		case loaded == 0 && pages <= 1:
			done = true
		case count == 0 || page > pages:
			return false, invalid
		default:
			done = page == pages
		}
	}
	size, hasSize := totals["per_page"]
	if hasSize && (size < count || size == 0) {
		return false, invalid
	}
	if total, ok := totals["total_count"]; ok {
		if loaded > total || (done && loaded != total) {
			return false, invalid
		}
		if pages, ok := totals["total_pages"]; ok && total > 0 {
			if pages-page > total-loaded || (hasSize && pages != 1+(total-1)/size) {
				return false, invalid
			}
		}
		done = loaded == total
	}
	return done, nil
}

type responseStatus struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code int `json:"code"`
	} `json:"errors"`
}

func (r responseStatus) check(operation string, err error) error {
	if err != nil {
		return apiFailure(operation, err)
	}
	if r.Success {
		return nil
	}
	if len(r.Errors) > 0 {
		return publicErrorf("Cloudflare %s: API code %d", operation, r.Errors[0].Code)
	}
	return publicErrorf("Cloudflare %s: unsuccessful response", operation)
}

func hasStatus(err error, code int) bool {
	var apiErr *cf.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == code
}

func apiFailure(operation string, err error) error {
	var apiErr *cf.Error
	switch {
	case errors.Is(err, context.Canceled):
		return publicErrorf("Cloudflare %s: %w", operation, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return publicErrorf("Cloudflare %s: %w", operation, context.DeadlineExceeded)
	case errors.As(err, &apiErr):
		if len(apiErr.Errors) > 0 {
			return publicErrorf("Cloudflare %s: HTTP %d, API code %d", operation, apiErr.StatusCode, apiErr.Errors[0].Code)
		}
		return publicErrorf("Cloudflare %s: HTTP %d", operation, apiErr.StatusCode)
	default:
		return publicErrorf("Cloudflare %s: request or response failed", operation)
	}
}

type publicFailure struct{ error }

func (e publicFailure) Unwrap() error { return e.error }

func publicError(message string) error { return publicFailure{errors.New(message)} }

func publicErrorf(format string, args ...any) error {
	return publicFailure{fmt.Errorf(format, args...)}
}

// SafeMessage returns bounded provider diagnostics or an empty string for unknown errors.
func SafeMessage(err error) string {
	const limit = 512
	var messages []string
	var collect func(error)
	collect = func(err error) {
		if len(messages) >= 3 {
			return
		}
		switch e := err.(type) {
		case publicFailure:
			messages = append(messages, e.Error())
		case interface{ Unwrap() []error }:
			for _, item := range e.Unwrap() {
				collect(item)
			}
		case interface{ Unwrap() error }:
			collect(e.Unwrap())
		}
	}
	collect(err)
	message := strings.Join(messages, ". ")
	if len(message) > limit {
		return message[:limit-3] + "..."
	}
	return message
}
