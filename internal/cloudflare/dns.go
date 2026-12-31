package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/go-logr/logr"
)

const automaticTTL = dns.TTL(1)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type dnsRecordKey struct {
	zoneID string
	name   string
}

func dnsName(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

func validDNSName(name string) bool {
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (c *Client) zoneForHost(host string) string {
	host = strings.TrimPrefix(host, "*.")
	var bestName, bestID string
	for zoneName, id := range c.zones {
		if len(zoneName) > len(bestName) && (host == zoneName || strings.HasSuffix(host, "."+zoneName)) {
			bestName, bestID = zoneName, id
		}
	}
	return bestID
}

func dnsMarker(uid string) string {
	return "cf-gateway.dev/gateway-uid=" + uid
}

func missingOwnership(record dns.RecordResponse) bool {
	return record.Type == dns.RecordResponseTypeCNAME && (record.JSON.Comment.IsMissing() || record.JSON.Comment.IsInvalid())
}

func isOwnedCNAME(record dns.RecordResponse, marker string) bool {
	return record.Type == dns.RecordResponseTypeCNAME && record.Comment == marker
}

func (c *Client) desiredDNS(rules []Rule) map[dnsRecordKey]struct{} {
	desired := make(map[dnsRecordKey]struct{})
	for _, rule := range rules {
		name := dnsName(rule.Hostname)
		if !rule.DisableDNS && name != "" && name != "*" {
			desired[dnsRecordKey{zoneID: c.zoneForHost(name), name: name}] = struct{}{}
		}
	}
	return desired
}

// DNSZones returns distinct configured IDs and the subset needed for publication, in sorted order.
func (c *Client) DNSZones(rules []Rule) (configured, required []string) {
	configured = slices.Compact(slices.Sorted(maps.Values(c.zones)))
	for key := range c.desiredDNS(rules) {
		if key.zoneID != "" {
			required = append(required, key.zoneID)
		}
	}
	slices.Sort(required)
	return configured, slices.Compact(required)
}

func (c *Client) syncDNS(ctx context.Context, uid, id string, desired map[dnsRecordKey]struct{}, history []string, publish bool) ([]string, error) {
	if id != "" {
		ctx = logr.NewContext(ctx, logr.FromContextOrDiscard(ctx).WithValues("tunnelID", id))
	}
	marker := dnsMarker(uid)
	target := id + ".cfargotunnel.com"
	hosts := make(map[string][]string)
	for key := range desired {
		hosts[key.zoneID] = append(hosts[key.zoneID], key.name)
	}
	var problems []error
	slices.Sort(hosts[""])
	for _, host := range hosts[""] {
		problems = append(problems, publicError("no configured Cloudflare zone for "+host))
	}
	configured, _ := c.DNSZones(nil)
	var retired []string
	for _, zone := range history {
		if _, ok := slices.BinarySearch(configured, zone); !ok {
			problems = append(problems, publicError("restore the zone mappings and token access for all recorded DNS zones"))
			continue
		}
		records, err := c.listDNS(ctx, dns.RecordListParams{
			ZoneID:  cf.String(zone),
			Comment: cf.F(dns.RecordListParamsComment{Exact: cf.String(marker)}),
			Type:    cf.F(dns.RecordListParamsTypeCNAME),
			PerPage: cf.Float(100),
		})
		if err != nil {
			problems = append(problems, publicErrorf("zone %s: %w", zone, err))
			continue
		}
		owned := make(map[string]dns.RecordResponse)
		var stale []dns.RecordResponse
		duplicates := make(map[string]bool)
		for _, record := range records {
			if !isOwnedCNAME(record, marker) {
				continue
			}
			name := dnsName(record.Name)
			if _, keep := desired[dnsRecordKey{zoneID: zone, name: name}]; !keep {
				stale = append(stale, record)
				continue
			}
			if _, found := owned[name]; found {
				duplicates[name] = true
			}
			owned[name] = record
		}
		slices.Sort(hosts[zone])
		for _, host := range hosts[zone] {
			if duplicates[host] {
				problems = append(problems, publicError("more than one CNAME has the Gateway's ownership marker for "+host))
				continue
			}
			if !publish {
				continue
			}
			if record, found := owned[host]; found && dnsMatches(record, target) {
				logr.FromContextOrDiscard(ctx).V(4).Info("DNS record unchanged", "hostname", host)
				continue
			}
			if err := c.ensureDNS(ctx, dnsRecordKey{zoneID: zone, name: host}, target, marker); err != nil {
				problems = append(problems, publicErrorf("reconcile DNS for %s: %w", host, err))
			}
		}
		clean := true
		for _, record := range stale {
			if err := c.deleteDNS(ctx, zone, record, marker); err != nil {
				clean = false
				name := dnsName(record.Name)
				if !validDNSName(strings.TrimPrefix(name, "*.")) {
					name = "<invalid hostname>"
				}
				problems = append(problems, publicErrorf("zone %s, record %s: %w", zone, name, err))
			}
		}
		if clean && len(hosts[zone]) == 0 {
			retired = append(retired, zone)
		}
	}
	return retired, errors.Join(problems...)
}

func (c *Client) ensureDNS(ctx context.Context, key dnsRecordKey, target, marker string) error {
	records, err := c.listDNS(ctx, dns.RecordListParams{
		ZoneID: cf.String(key.zoneID),
		Name:   cf.F(dns.RecordListParamsName{Exact: cf.String(key.name)}),
	})
	if err != nil {
		return err
	}
	var owned *dns.RecordResponse
	for _, record := range records {
		if dnsName(record.Name) != key.name {
			continue
		}
		switch record.Type {
		case dns.RecordResponseTypeCNAME:
			if !isOwnedCNAME(record, marker) {
				return errors.New("an existing CNAME is owned outside this Gateway")
			}
			if owned != nil && owned.ID != record.ID {
				return errors.New("more than one CNAME has the Gateway's ownership marker")
			}
			owned = &record
		case dns.RecordResponseTypeA, dns.RecordResponseTypeAAAA, dns.RecordResponseTypeNS:
			return fmt.Errorf("an existing %s record conflicts with the Gateway's CNAME", record.Type)
		}
	}

	body := dns.CNAMERecordParam{
		Name:    cf.String(key.name),
		Type:    cf.F(dns.CNAMERecordTypeCNAME),
		Content: cf.String(target),
		Proxied: cf.Bool(true),
		TTL:     cf.F(automaticTTL),
	}
	if owned == nil {
		body.Comment = cf.String(marker)
		var status responseStatus
		_, err := c.records.New(withOperation(ctx, "create CNAME"), dns.RecordNewParams{ZoneID: cf.String(key.zoneID), Body: body}, option.WithMaxRetries(0), option.WithResponseBodyInto(&status))
		if err := status.check("create CNAME", err); err != nil {
			return err
		}
		logr.FromContextOrDiscard(ctx).Info("Created DNS record", "hostname", key.name)
		return nil
	}
	if dnsMatches(*owned, target) {
		return nil
	}

	current, err := c.readOwnedDNS(ctx, key.zoneID, *owned, marker)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("the Gateway's CNAME changed during reconciliation")
	}
	if dnsMatches(*current, target) {
		return nil
	}

	var status responseStatus
	_, err = c.records.Edit(withOperation(ctx, "edit CNAME"), current.ID, dns.RecordEditParams{ZoneID: cf.String(key.zoneID), Body: body}, option.WithMaxRetries(0), option.WithResponseBodyInto(&status))
	if err := status.check("edit CNAME", err); err != nil {
		return err
	}
	logr.FromContextOrDiscard(ctx).Info("Updated DNS record", "hostname", key.name)
	return nil
}

func dnsMatches(record dns.RecordResponse, target string) bool {
	return record.Proxied && record.TTL == automaticTTL && dnsName(record.Content) == dnsName(target)
}

func (c *Client) deleteDNS(ctx context.Context, zoneID string, record dns.RecordResponse, marker string) error {
	current, err := c.readOwnedDNS(ctx, zoneID, record, marker)
	if err != nil || current == nil {
		return err
	}
	var status responseStatus
	_, err = c.records.Delete(withOperation(ctx, "delete CNAME"), current.ID, dns.RecordDeleteParams{ZoneID: cf.String(zoneID)}, option.WithMaxRetries(0), option.WithResponseBodyInto(&status))
	if hasStatus(err, http.StatusNotFound) {
		return nil
	}
	if err := status.check("delete CNAME", err); err != nil {
		return err
	}
	name := dnsName(current.Name)
	if !validDNSName(strings.TrimPrefix(name, "*.")) {
		name = "<invalid hostname>"
	}
	logr.FromContextOrDiscard(ctx).Info("Deleted DNS record", "hostname", name)
	return nil
}

func (c *Client) readOwnedDNS(ctx context.Context, zoneID string, record dns.RecordResponse, marker string) (*dns.RecordResponse, error) {
	if !identifier.MatchString(record.ID) {
		return nil, publicError("Cloudflare returned an invalid DNS record ID")
	}
	current, err := c.records.Get(withOperation(ctx, "get DNS record"), record.ID, dns.RecordGetParams{ZoneID: cf.String(zoneID)})
	if hasStatus(err, http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, apiFailure("get DNS record", err)
	}
	if current == nil || current.ID != record.ID || current.Name == "" || current.Type == "" || missingOwnership(*current) {
		return nil, publicError("Cloudflare get DNS record: invalid response")
	}
	if !isOwnedCNAME(*current, marker) {
		return nil, nil
	}
	if dnsName(current.Name) != dnsName(record.Name) {
		return nil, publicError("the Gateway's CNAME changed during reconciliation")
	}
	return current, nil
}

func (c *Client) listDNS(ctx context.Context, params dns.RecordListParams) ([]dns.RecordResponse, error) {
	records, err := listPages(func(page float64) (*pagination.V4PagePaginationArray[dns.RecordResponse], error) {
		params.Page = cf.Float(page)
		return c.records.List(withOperation(ctx, "list DNS records"), params)
	})
	if err != nil {
		return nil, apiFailure("list DNS records", err)
	}
	for _, record := range records {
		if record.Name == "" || record.Type == "" || (params.Comment.Present && missingOwnership(record)) {
			return nil, publicError("Cloudflare list DNS records: incomplete record")
		}
	}
	return records, nil
}
