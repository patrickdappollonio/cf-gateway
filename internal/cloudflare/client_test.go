package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/go-logr/logr"
)

const (
	accountTunnels = "/accounts/acct/cfd_tunnel"
	tunnelPath     = accountTunnels + "/tunnel"
	configPath     = tunnelPath + "/configurations"
	tunnelResult   = `{"id":"tunnel","name":"cfg-gateway","config_src":"cloudflare","deleted_at":null}`
	marker         = "cf-gateway.dev/gateway-uid=gateway"
)

type exchange struct {
	method string
	path   string
	query  map[string]string
	body   string
	reply  string
	status int
}

func apiTestClient(t *testing.T, zones map[string]string, script []exchange, opts ...option.RequestOption) *Client {
	t.Helper()

	var mu sync.Mutex
	next := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if next >= len(script) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		want := script[next]
		next++
		if r.Method != want.method || r.URL.Path != want.path {
			t.Errorf("request %d = %s %s, want %s %s", next, r.Method, r.URL, want.method, want.path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer api-secret" {
			t.Error("missing or incorrect authorization header")
		}
		for key, value := range want.query {
			if got := r.URL.Query().Get(key); got != value {
				t.Errorf("request %d query %q = %q, want %q", next, key, got, value)
			}
		}
		if want.body != "" {
			var gotBody, wantBody any
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("request %d decode body: %v", next, err)
			}
			if err := json.Unmarshal([]byte(want.body), &wantBody); err != nil {
				t.Errorf("request %d invalid expected body: %v", next, err)
			}
			if !reflect.DeepEqual(gotBody, wantBody) {
				t.Errorf("request %d body = %#v, want %#v", next, gotBody, wantBody)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if want.status != 0 {
			w.WriteHeader(want.status)
		}
		fmt.Fprint(w, want.reply)
	}))
	t.Cleanup(func() {
		server.Close()
		if next != len(script) {
			t.Errorf("completed %d of %d API requests", next, len(script))
		}
	})
	opts = append([]option.RequestOption{option.WithBaseURL(server.URL + "/"), option.WithHTTPClient(server.Client()), option.WithMaxRetries(0)}, opts...)
	client, err := newClient("api-secret", "acct", zones, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func result(value string) string {
	return `{"success":true,"errors":[],"result":` + value + `}`
}

func page(number, total int, value string) string {
	return fmt.Sprintf(`{"success":true,"errors":[],"result":%s,"result_info":{"page":%d,"total_pages":%d}}`, value, number, total)
}

func record(id, name, kind, content, comment string, proxied bool) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"type":%q,"content":%q,"comment":%q,"proxied":%t,"ttl":1}`,
		id, name, kind, content, comment, proxied)
}

func TestEnsureRecoversTunnelCreatedBeforeError(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, query: map[string]string{"is_deleted": "false", "name": "cfg-gateway", "page": "1"}, reply: page(1, 1, "[]")},
		{method: "POST", path: accountTunnels, body: `{"name":"cfg-gateway","config_src":"cloudflare"}`, status: 409, reply: `{"success":false,"errors":[{"code":1013,"message":"already exists"}]}`},
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "1"}, reply: page(1, 2, `[{"id":"other","name":"cfg-gateway-other","config_src":"cloudflare"}]`)},
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "2"}, reply: page(2, 2, "["+tunnelResult+"]")},
		{method: "GET", path: tunnelPath + "/token", reply: result(`"connector-secret"`)},
	})
	id, token, err := client.Ensure(context.Background(), "gateway", "")
	if err != nil || id != "tunnel" || token != "connector-secret" {
		t.Errorf("Ensure returned id %q, token present %t, error %v", id, token != "", err)
	}
}

func syncAllZones(ctx context.Context, client *Client, rules []Rule) error {
	plan, err := client.PublishIngress(ctx, "gateway", "tunnel", rules)
	if err != nil {
		return err
	}
	configured, _ := client.DNSZones(rules)
	_, err = plan(ctx, configured, true)
	return err
}

func TestSyncConvergesDNSAndOrderedIngress(t *testing.T) {
	const parentRecords = "/zones/parent/dns_records"
	const childRecords = "/zones/child/dns_records"
	const host = "api.apps.example.com"
	const target = "tunnel.cfargotunnel.com"
	const audience = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const config = `{"ingress":[
        {"hostname":"api.apps.example.com","path":"^/v1","service":"https://svc.ns.svc.cluster.local:443","originRequest":{
            "access":{"required":true,"teamName":"team-1","audTag":["` + audience + `"]},
            "connectTimeout":15,"noTLSVerify":false,"http2Origin":true
        }},
        {"hostname":"api.apps.example.com","service":"http_status:500"},
        {"service":"http_status:404"}
    ]}`
	driftedConfig := strings.Replace(config, `"required":true`, `"required":false`, 1)
	stale := record("stale", "off.example.com", "CNAME", target, marker, true)
	removed := record("removed", "old.example.com", "CNAME", target, marker, true)
	mail := record("mail", "off.example.com", "MX", "mail.example.com", marker, false)
	foreign := record("foreign", "foreign.example.com", "CNAME", target, marker+"-other", true)
	drift := record("managed", host, "CNAME", "old.cfargotunnel.com", marker, false)
	managed := record("managed", host, "CNAME", target, marker, true)
	client := apiTestClient(t, map[string]string{"example.com": "parent", "Apps.Example.Com.": "child"}, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":` + driftedConfig + `}`)},
		{method: "PUT", path: configPath, body: `{"config":` + config + `}`, reply: result(`{}`)},
		{method: "GET", path: childRecords, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+drift+"]")},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":` + config + `}`)},
		{method: "GET", path: childRecords, query: map[string]string{"comment.exact": marker, "type": "CNAME"}, reply: page(1, 1, "["+drift+"]")},
		{method: "GET", path: childRecords, query: map[string]string{"name.exact": host}, reply: page(1, 1, "["+drift+"]")},
		{method: "GET", path: childRecords + "/managed", reply: result(drift)},
		{method: "PATCH", path: childRecords + "/managed", body: `{"name":"` + host + `","type":"CNAME","content":"` + target + `","proxied":true,"ttl":1}`, reply: result(managed)},
		{method: "GET", path: parentRecords, query: map[string]string{"comment.exact": marker, "page": "1"}, reply: page(1, 2, "["+mail+","+foreign+"]")},
		{method: "GET", path: parentRecords, query: map[string]string{"comment.exact": marker, "page": "2"}, reply: page(2, 2, "["+stale+","+removed+"]")},
		{method: "GET", path: parentRecords + "/stale", reply: result(stale)},
		{method: "DELETE", path: parentRecords + "/stale", reply: result(`{"id":"stale"}`)},
		{method: "GET", path: parentRecords + "/removed", reply: result(removed)},
		{method: "DELETE", path: parentRecords + "/removed", reply: result(`{"id":"removed"}`)},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":` + config + `}`)},
		{method: "GET", path: childRecords, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+managed+"]")},
		{method: "GET", path: parentRecords, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "[]")},
	})
	rules := []Rule{
		{Hostname: "API.apps.example.com.", Path: "^/v1", Service: "https://svc.ns.svc.cluster.local:443", Origin: map[string]any{
			"access":         map[string]any{"required": true, "teamName": "team-1", "audTag": []string{audience}},
			"connectTimeout": "15s", "noTLSVerify": false, "http2Origin": true,
		}},
		{Hostname: host, Service: "http_status:500"},
	}
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)))
	plan, err := client.PublishIngress(ctx, "gateway", "tunnel", rules)
	if err != nil {
		t.Fatal(err)
	}
	if retired, err := plan(ctx, []string{"child"}, false); len(retired) != 0 || err != nil {
		t.Fatalf("pending connector: retired %v, error %v", retired, err)
	}
	if err := syncAllZones(ctx, client, rules); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Published tunnel configuration", "Updated DNS record", "Deleted DNS record", host, "old.example.com"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), audience) || strings.Contains(logs.String(), "/v1") {
		t.Fatal("logged ingress payload")
	}
	logs.Reset()
	if err := syncAllZones(ctx, client, rules); err != nil {
		t.Fatal(err)
	}
	if logs.Len() != 0 {
		t.Errorf("steady state logged %s", logs.String())
	}
}

func TestSyncDoesNotAdoptForeignRecordAndCleansDisabledDNS(t *testing.T) {
	const records = "/zones/parent/dns_records"
	const target = "tunnel.cfargotunnel.com"
	const host = "foreign.example.com"
	const disabled = "off.example.com"
	for _, foreign := range []string{
		record("foreign", host, "CNAME", target, "", true),
		record("foreign", host, "CNAME", "other.cfargotunnel.com", dnsMarker("other"), true),
	} {
		stale := record("stale", disabled, "CNAME", target, marker, true)
		client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
			{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
			{method: "GET", path: configPath, reply: result(`{"config":{"ingress":[{"hostname":"foreign.example.com","service":"http_status:500"},{"hostname":"off.example.com","service":"http_status:500"},{"hostname":"notexample.com","service":"http_status:500"},{"service":"http_status:404"}]}}`)},
			{method: "GET", path: records, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+stale+"]")},
			{method: "GET", path: records, query: map[string]string{"name.exact": host}, reply: page(1, 1, "["+foreign+"]")},
			{method: "GET", path: records + "/stale", reply: result(stale)},
			{method: "DELETE", path: records + "/stale", reply: result(`{"id":"stale"}`)},
		})
		err := syncAllZones(context.Background(), client, []Rule{
			{Hostname: host, Service: "http_status:500"},
			{Hostname: disabled, Service: "http_status:500", DisableDNS: true},
			{Hostname: "notexample.com", Service: "http_status:500"},
		})
		if msg := SafeMessage(err); !strings.Contains(msg, host) || !strings.Contains(msg, "owned outside") || !strings.Contains(msg, "no configured Cloudflare zone for notexample.com") {
			t.Errorf("DNS failure details %q", msg)
		}
		if err == nil || !strings.Contains(err.Error(), host) || !strings.Contains(err.Error(), "no configured Cloudflare zone for notexample.com") {
			t.Errorf("expected DNS conflict and missing zone errors, got %v", err)
		}
	}
}

func TestDeleteSkipsRecordWithChangedOwnershipAndToleratesMissingTunnel(t *testing.T) {
	const records = "/zones/parent/dns_records"
	owned := record("changed", "app.example.com", "CNAME", "tunnel.cfargotunnel.com", marker, true)
	foreign := record("changed", "app.example.com", "CNAME", "tunnel.cfargotunnel.com", "", true)
	client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
		{method: "GET", path: records, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+owned+"]")},
		{method: "GET", path: records + "/changed", reply: result(foreign)},
		{method: "DELETE", path: tunnelPath, status: 404, reply: `{"success":false,"errors":[{"code":1003,"message":"missing"}]}`},
		{method: "GET", path: accountTunnels, reply: page(1, 1, "[]")},
		{method: "GET", path: records, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "[]")},
	})
	if _, err := client.Delete(context.Background(), "gateway", "", []string{"parent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Delete(context.Background(), "gateway", "", []string{"parent"}); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureDoesNotExposeCloudflareErrorBody(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, status: 500, reply: failedResponse},
		{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
		{method: "GET", path: tunnelPath + "/token", status: 403, reply: `{"success":false,"errors":[{"code":1000,"message":"echoed api-secret, connector-secret"}]}`},
	}, option.WithMaxRetries(1))
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	id, token, err := client.Ensure(ctx, "gateway", "")
	for _, bad := range []string{"secret", "/token", "/accounts", "Bearer", "Authorization", "http://"} {
		if strings.Contains(logs.String(), bad) {
			t.Fatalf("unsafe log contains %q", bad)
		}
	}
	if strings.Count(logs.String(), `"operation":"list tunnels"`) != 2 || strings.Count(logs.String(), `"operation":"get connector token"`) != 1 {
		t.Errorf("missing attempt operation labels in %s", logs.String())
	}
	for _, want := range []string{"403", `"retryCount":1`, "duration", `"level":"DEBUG","msg":"Reused tunnel"`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %s", want, logs.String())
		}
	}
	if id != "tunnel" || token != "" {
		t.Errorf("token failure returned id %q, token present %t", id, token != "")
	}
	if msg := SafeMessage(fmt.Errorf("secret: %w", err)); msg != "Cloudflare get connector token: HTTP 403, API code 1000" || SafeMessage(fmt.Errorf("secret")) != "" {
		t.Errorf("token failure details %q", msg)
	}
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "secret") {
		t.Errorf("expected safe HTTP 403 error, got %v", err)
	}
}

func TestSyncRetriesDNSCreateThroughRead(t *testing.T) {
	const records = "/zones/parent/dns_records"
	const host = "example.com"
	const target = "tunnel.cfargotunnel.com"
	const config = `{"config":{"ingress":[{"hostname":"example.com","service":"http://svc.ns.svc.cluster.local:8080"},{"service":"http_status:404"}]}}`
	mail := record("mail", host, "MX", "mail.example.com", "", false)
	managed := record("managed", host, "CNAME", target, marker, true)
	client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, status: 404, reply: `{"success":false,"errors":[{"code":1003,"message":"missing"}]}`},
		{method: "PUT", path: configPath, body: config, reply: result(`{}`)},
		{method: "GET", path: records, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "[]")},
		{method: "GET", path: records, query: map[string]string{"name.exact": host}, reply: page(1, 1, "["+mail+"]")},
		{
			method: "POST", path: records,
			body:   `{"name":"` + host + `","type":"CNAME","content":"` + target + `","comment":"` + marker + `","proxied":true,"ttl":1}`,
			status: 500, reply: `{"success":false,"errors":[{"code":1000,"message":"CNAME was created before an upstream error"}]}`,
		},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(config)},
		{method: "GET", path: records, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+managed+"]")},
	}, option.WithMaxRetries(1))
	rules := []Rule{
		{Hostname: host, Service: "http://svc.ns.svc.cluster.local:8080"},
	}
	if err := syncAllZones(context.Background(), client, rules); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("Sync error = %v, want HTTP 500", err)
	}
	if err := syncAllZones(context.Background(), client, rules); err != nil {
		t.Fatal(err)
	}
}

func TestSyncClearsGlobalOriginOverrides(t *testing.T) {
	const ingress = `"ingress":[{"hostname":"example.com","service":"https://svc"},{"service":"http_status:404"}]`
	const clean = `{"config":{` + ingress + `}}`
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":{"originRequest":{"noTLSVerify":true},` + ingress + `}}`)},
		{method: "PUT", path: configPath, body: clean, reply: result(clean)},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":{"originRequest":{},` + ingress + `}}`)},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(clean)},
	})
	for range 3 {
		if err := syncAllZones(t.Context(), client, []Rule{{Hostname: "example.com", Service: "https://svc", DisableDNS: true}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnsureWithoutTotalPages(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "1"}, reply: result(`[{"id":"other","name":"other"}]`)},
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "2"}, reply: result("[" + tunnelResult + "]")},
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "3"}, reply: result("[]")},
		{method: "GET", path: tunnelPath + "/token", reply: result(`"secret"`)},
	})
	if id, _, err := client.Ensure(t.Context(), "gateway", ""); err != nil || id != "tunnel" {
		t.Fatalf("Ensure returned id %q, error %v", id, err)
	}
}

func TestEnsureWithTotalCountOnly(t *testing.T) {
	const match = `{"success":true,"result":[` + tunnelResult + `],"result_info":{"count":1,"per_page":1000,"total_count":1,"page":1}}`
	const empty = `{"success":true,"result":[],"result_info":{"count":0,"per_page":1000,"total_count":0,"page":1}}`
	for name, script := range map[string][]exchange{
		"match": {
			{method: "GET", path: accountTunnels, query: map[string]string{"name": "cfg-gateway", "page": "1"}, reply: match},
		},
		"empty": {
			{method: "GET", path: accountTunnels, query: map[string]string{"name": "cfg-gateway", "page": "1"}, reply: empty},
			{method: "POST", path: accountTunnels, reply: result(tunnelResult)},
		},
		"short first page": {
			{method: "GET", path: accountTunnels, query: map[string]string{"page": "1"}, reply: `{"success":true,"result":[{"id":"other","name":"other"}],"result_info":{"count":1,"per_page":1000,"total_count":2,"page":1}}`},
			{method: "GET", path: accountTunnels, query: map[string]string{"page": "2"}, reply: `{"success":true,"result":[` + tunnelResult + `],"result_info":{"count":1,"per_page":1000,"total_count":2,"page":2}}`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := apiTestClient(t, nil, append(script, exchange{method: "GET", path: tunnelPath + "/token", reply: result(`"token"`)}))
			if id, token, err := client.Ensure(t.Context(), "gateway", ""); err != nil || id != "tunnel" || token != "token" {
				t.Fatalf("Ensure returned id %q, token present %t, error %v", id, token != "", err)
			}
		})
	}
}

func TestEnsureRejectsRepeatedPageWithoutTotals(t *testing.T) {
	reply := result("[" + tunnelResult + "]")
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "1"}, reply: reply},
		{method: "GET", path: accountTunnels, query: map[string]string{"page": "2"}, reply: reply},
	})
	if _, _, err := client.Ensure(t.Context(), "gateway", ""); err == nil {
		t.Fatal("accepted repeated page")
	}
}

func TestDeleteRequiresCompleteDNSInventory(t *testing.T) {
	const records = "/zones/parent/dns_records"
	owned := record("stale", "old.example.com", "CNAME", "tunnel.cfargotunnel.com", marker, true)
	for _, reply := range []string{
		`{"success":true}`, result("null"), result("{}"),
		`{"success":true,"result":[],"result_info":null}`,
		page(0, 1, "[]"), page(2, 2, "[]"), page(1, -1, "[]"), page(1, 2, "[]"),
		`{"success":true,"result":[],"result_info":{"count":1}}`,
		`{"success":true,"result":[],"result_info":{"total_count":1}}`,
		`{"success":true,"result":[],"result_info":{"total_count":1,"total_pages":1}}`,
		`{"success":true,"result":[],"result_info":{"total_pages":null}}`,
		page(1, 1, "["+owned+",{}]"), page(1, 1, "["+owned+","+owned+"]"),
		page(1, 1, `[{"id":"../invalid"}]`),
		page(1, 1, `[{"id":"stale"}]`),
	} {
		t.Run(reply, func(t *testing.T) {
			client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
				{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
				{method: "GET", path: records, reply: reply},
			})
			if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err == nil {
				t.Fatal("accepted malformed inventory")
			}
		})
	}
	for _, second := range []string{
		page(2, 2, "["+record("other", "other.example.com", "CNAME", "target", marker, true)+","+owned+"]"),
		page(2, 3, "["+record("other", "other.example.com", "CNAME", "target", marker, true)+"]"),
		page(2, 2, "[]"),
	} {
		client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
			{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
			{method: "GET", path: records, reply: page(1, 2, "["+owned+"]")},
			{method: "GET", path: records, reply: second},
		})
		if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err == nil {
			t.Fatal("accepted inconsistent inventory")
		}
	}
	for _, reply := range []string{result("[]"), page(1, 0, "[]"), page(1, 1, "[]")} {
		client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
			{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
			{method: "GET", path: records, reply: reply},
			{method: "DELETE", path: tunnelPath, reply: result("{}")},
		})
		if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStableDNSUsesOneInventory(t *testing.T) {
	var records []string
	var rules []Rule
	for i := range 100 {
		host := fmt.Sprintf("app%d.example.com", i)
		records = append(records, record(fmt.Sprint(i), strings.ToUpper(host)+".", "CNAME", "tunnel.cfargotunnel.com", marker, true))
		rules = append(rules, Rule{Hostname: host, Service: "http_status:500"})
	}
	client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
		{method: "GET", path: "/zones/parent/dns_records", query: map[string]string{"comment.exact": marker, "type": "CNAME", "per_page": "100"}, reply: page(1, 1, "["+strings.Join(records, ",")+"]")},
	})
	_, desired, err := client.planIngress(rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.syncDNS(t.Context(), "gateway", "tunnel", desired, []string{"parent"}, true); err != nil {
		t.Fatal(err)
	}
}

func TestDNSInventoryAcrossZones(t *testing.T) {
	zones := map[string]string{"unused.test": "unused", "app.test": "app", "old.test": "denied"}
	var rules []Rule
	var records []string
	for i := range 101 {
		host := fmt.Sprintf("site%d.app.test", i)
		rules = append(rules, Rule{Hostname: host})
		records = append(records, record(fmt.Sprint(i), host, "CNAME", "tunnel.cfargotunnel.com", marker, true))
	}
	history := []string{"denied", "app"}
	denied := exchange{method: "GET", path: "/zones/denied/dns_records", status: 403, reply: failedResponse}
	healthy := []exchange{
		{method: "GET", path: "/zones/app/dns_records", query: map[string]string{"page": "1", "comment.exact": marker}, reply: page(1, 2, "["+strings.Join(records[:100], ",")+"]")},
		{method: "GET", path: "/zones/app/dns_records", query: map[string]string{"page": "2", "comment.exact": marker}, reply: page(2, 2, "["+records[100]+"]")},
	}
	for i := range 158 {
		zone := fmt.Sprintf("other%d", i)
		host := zone + ".test"
		zones[host] = zone
		history = append(history, zone)
		rules = append(rules, Rule{Hostname: host})
		current := record(zone, host, "CNAME", "tunnel.cfargotunnel.com", marker, true)
		healthy = append(healthy, exchange{method: "GET", path: "/zones/" + zone + "/dns_records", query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+current+"]")})
	}
	script := append([]exchange{denied}, healthy...)
	script = append(script, exchange{method: "GET", path: denied.path, reply: page(1, 1, "[]")})
	client := apiTestClient(t, zones, append(script, healthy...))
	desired := client.desiredDNS(rules)
	if retired, err := client.syncDNS(t.Context(), "gateway", "tunnel", desired, history, true); len(retired) != 0 || !strings.Contains(SafeMessage(err), "403") {
		t.Fatalf("denied zone: retired %v, error %v", retired, err)
	}
	if retired, err := client.syncDNS(t.Context(), "gateway", "tunnel", desired, history, true); !reflect.DeepEqual(retired, []string{"denied"}) || err != nil {
		t.Fatalf("restored zone: retired %v, error %v", retired, err)
	}
}

func TestDNSZones(t *testing.T) {
	client, err := New("api-secret", "acct", map[string]string{"example.com": "z", "sub.example.com": "a", "other.com": "z", "unused.com": "b"})
	if err != nil {
		t.Fatal(err)
	}
	configured, required := client.DNSZones([]Rule{{Hostname: "*.SUB.example.com."}, {Hostname: "example.com"}, {Hostname: "OTHER.com"}, {Hostname: "unused.com", DisableDNS: true}, {Hostname: "*"}, {Hostname: "none.test"}})
	if !reflect.DeepEqual(configured, []string{"a", "b", "z"}) || !reflect.DeepEqual(required, []string{"a", "z"}) {
		t.Fatalf("configured %v, required %v", configured, required)
	}
	for host, want := range map[string]string{
		"example.com": "z", "sub.example.com": "a", "*.sub.example.com": "a",
		"app.example.com": "z", "anotherexample.com": "",
	} {
		_, zones := client.DNSZones([]Rule{{Hostname: host}})
		if strings.Join(zones, ",") != want {
			t.Errorf("zones for %s = %v, want %q", host, zones, want)
		}
	}
}

func TestSyncRejectsDuplicateOwnership(t *testing.T) {
	host := "example.com"
	first := record("first", host, "CNAME", "tunnel.cfargotunnel.com", marker, true)
	second := record("second", host, "CNAME", "tunnel.cfargotunnel.com", marker, true)
	client := apiTestClient(t, map[string]string{host: "parent"}, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":{"ingress":[{"hostname":"example.com","service":"http_status:500"},{"service":"http_status:404"}]}}`)},
		{method: "GET", path: "/zones/parent/dns_records", reply: page(1, 2, "["+first+"]")},
		{method: "GET", path: "/zones/parent/dns_records", reply: page(2, 2, "["+second+"]")},
	})
	err := syncAllZones(t.Context(), client, []Rule{{Hostname: host, Service: "http_status:500"}})
	if !strings.Contains(SafeMessage(err), "more than one") {
		t.Fatal(err)
	}
}

func TestSyncFailedIngressIsNotDNSFailure(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result("{}")},
		{method: "PUT", path: configPath, reply: `{"success":false,"errors":[{"message":"connector-secret"}]}`},
	})
	plan, err := client.PublishIngress(t.Context(), "gateway", "tunnel", []Rule{{Hostname: "example.com", Service: "http_status:500"}})
	if err == nil || plan != nil || !strings.Contains(SafeMessage(err), "update tunnel configuration") || strings.Contains(SafeMessage(err), "secret") {
		t.Fatalf("unexpected ingress result %v", err)
	}
}

func TestDeleteRejectsAmbiguousOwnershipRead(t *testing.T) {
	const records = "/zones/parent/dns_records"
	owned := record("changed", "app.example.com", "CNAME", "tunnel.cfargotunnel.com", marker, true)
	for _, value := range []string{"null", record("other", "app.example.com", "CNAME", "tunnel.cfargotunnel.com", marker, true), record("changed", "new.example.com", "CNAME", "tunnel.cfargotunnel.com", marker, true)} {
		client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
			{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
			{method: "GET", path: records, reply: page(1, 1, "["+owned+"]")},
			{method: "GET", path: records + "/changed", reply: result(value)},
		})
		if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err == nil || SafeMessage(err) == "" {
			t.Fatalf("expected retry for %s", value)
		}
	}
}

const failedResponse = `{"success":false,"errors":[{"code":1000,"message":"api-secret"}]}`

func TestDeleteRejectsIncompleteCleanup(t *testing.T) {
	const records = "/zones/parent/dns_records"
	owned := record("old", "old.example.com", "CNAME", "target", marker, true)
	missing := `{"id":"old","type":"CNAME","name":"old.example.com","content":"target"}`
	list := exchange{method: "GET", path: records, reply: page(1, 1, "["+owned+"]")}
	read := exchange{method: "GET", path: records + "/old", reply: result(owned)}
	for name, script := range map[string][]exchange{
		"missing list comment": {{method: "GET", path: records, reply: page(1, 1, "["+missing+"]")}},
		"missing read comment": {list, {method: "GET", path: records + "/old", reply: result(missing)}},
		"contradictory totals": {{method: "GET", path: records, reply: `{"success":true,"result":[` + owned + `],"result_info":{"per_page":100,"total_count":2,"page":1,"total_pages":2,"count":1}}`}},
		"failed DNS delete":    {list, read, {method: "DELETE", path: records + "/old", reply: failedResponse}},
		"failed tunnel delete": {{method: "GET", path: records, reply: page(1, 1, "[]")}, {method: "DELETE", path: tunnelPath, reply: failedResponse}},
	} {
		t.Run(name, func(t *testing.T) {
			script = append([]exchange{{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")}}, script...)
			client := apiTestClient(t, map[string]string{"example.com": "parent"}, script)
			if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err == nil || SafeMessage(err) == "" || strings.Contains(SafeMessage(err), "secret") {
				t.Fatalf("unexpected cleanup result %v", err)
			}
		})
	}
}

func TestFailedDNSWrites(t *testing.T) {
	const records = "/zones/parent/dns_records"
	owned := record("old", "example.com", "CNAME", "target", marker, true)
	for method, script := range map[string][]exchange{
		"POST": {
			{method: "GET", path: records, reply: page(1, 1, "[]")},
			{method: "POST", path: records, reply: failedResponse},
		},
		"PATCH": {
			{method: "GET", path: records, reply: page(1, 1, "["+owned+"]")},
			{method: "GET", path: records + "/old", reply: result(owned)},
			{method: "PATCH", path: records + "/old", reply: failedResponse},
		},
	} {
		t.Run(method, func(t *testing.T) {
			client := apiTestClient(t, nil, script)
			err := client.ensureDNS(t.Context(), dnsRecordKey{zoneID: "parent", name: "example.com"}, "tunnel.cfargotunnel.com", marker)
			if msg := SafeMessage(err); !strings.Contains(msg, "1000") || strings.Contains(msg, "secret") {
				t.Fatalf("unexpected DNS result %v", err)
			}
		})
	}
}

func TestFailedTunnelCreationRequiresVerification(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 1, "[]")},
		{method: "POST", path: accountTunnels, reply: `{"success":false,"result":` + tunnelResult + `}`},
		{method: "GET", path: accountTunnels, reply: page(1, 1, "[]")},
	})
	if _, _, err := client.Ensure(t.Context(), "gateway", ""); !strings.Contains(SafeMessage(err), "create tunnel") {
		t.Fatalf("unexpected create result %v", err)
	}
}

func TestDeleteAllowsShortPagesAndClearedComments(t *testing.T) {
	const records = "/zones/parent/dns_records"
	const format = `{"success":true,"result":[%s],"result_info":{"page":%d,"total_pages":2,"per_page":2,"total_count":3}}`
	const cleared = `{"id":"old","type":"CNAME","name":"old.example.com","comment":null}`
	owned := record("old", "old.example.com", "CNAME", "target", marker, true)
	foreign := record("other", "other.example.com", "CNAME", "target", "foreign", true)
	client := apiTestClient(t, map[string]string{"example.com": "parent"}, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
		{method: "GET", path: records, reply: fmt.Sprintf(format, owned, 1)},
		{method: "GET", path: records, reply: fmt.Sprintf(format, foreign+","+record("more", "more.example.com", "CNAME", "target", "", true), 2)},
		{method: "GET", path: records + "/old", reply: result(cleared)},
		{method: "DELETE", path: tunnelPath, reply: result("{}")},
	})
	if _, err := client.Delete(t.Context(), "gateway", "", []string{"parent"}); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureCreatedTunnel(t *testing.T) {
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 0, "[]")},
		{method: "POST", path: accountTunnels, reply: result(tunnelResult)},
		{method: "GET", path: tunnelPath + "/token", reply: result(`"token"`)},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: tunnelPath + "/token", reply: result(`"token"`)},
	})
	var logs strings.Builder
	ctx := logr.NewContextWithSlogLogger(t.Context(), slog.New(slog.NewJSONHandler(&logs, nil)))
	if id, token, err := client.Ensure(ctx, "gateway", ""); err != nil || id != "tunnel" || token != "token" {
		t.Fatalf("unexpected tunnel creation result %v", err)
	}
	if !strings.Contains(logs.String(), "Created tunnel") {
		t.Errorf("missing creation log: %s", logs.String())
	}
	logs.Reset()
	if _, _, err := client.Ensure(ctx, "gateway", "tunnel"); err != nil || logs.Len() != 0 {
		t.Errorf("unchanged tunnel: err=%v, logs=%s", err, logs.String())
	}
}

func TestDNSCleanupDiagnostics(t *testing.T) {
	const path = "/zones/stale/dns_records"
	owned := record("old", "old.example.com", "CNAME", "target", marker, true)
	client := apiTestClient(t, map[string]string{"denied.test": "denied", "example.com": "stale"}, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 1, "[]")},
		{method: "GET", path: "/zones/denied/dns_records", status: 403, reply: failedResponse},
		{method: "GET", path: path, reply: page(1, 1, "["+owned+"]")},
		{method: "GET", path: path + "/old", reply: result(owned)},
		{method: "DELETE", path: path + "/old", reply: failedResponse},
	})
	retired, err := client.Delete(t.Context(), "gateway", "", []string{"denied", "stale"})
	if len(retired) != 0 {
		t.Errorf("retired zones after errors: %v", retired)
	}
	msg := SafeMessage(err)
	if !strings.Contains(msg, "denied") || !strings.Contains(msg, "stale") || !strings.Contains(msg, "old.example.com") || strings.Contains(msg, "secret") {
		t.Fatalf("cleanup diagnostics %q", msg)
	}
}

func TestManualDNSLeavesUnrelatedZoneUntouched(t *testing.T) {
	client := apiTestClient(t, map[string]string{"example.com": "denied"}, []exchange{
		{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
		{method: "GET", path: tunnelPath + "/token", reply: result(`"token"`)},
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(`{"config":{"ingress":[{"hostname":"example.com","service":"http_status:500"},{"service":"http_status:404"}]}}`)},
		{method: "GET", path: accountTunnels, reply: page(1, 1, "["+tunnelResult+"]")},
		{method: "DELETE", path: tunnelPath, reply: result("{}")},
	})
	if id, token, err := client.Ensure(t.Context(), "gateway", ""); id != "tunnel" || token != "token" || err != nil {
		t.Fatalf("manual DNS tunnel ID %q, error %v", id, err)
	}
	rules := []Rule{{Hostname: "example.com", Service: "http_status:500", DisableDNS: true}}
	_, history := client.DNSZones(rules)
	plan, err := client.PublishIngress(t.Context(), "gateway", "tunnel", rules)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan(t.Context(), history, true); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Delete(t.Context(), "gateway", "", history); err != nil {
		t.Fatal(err)
	}
}

func TestRecordedTunnelIdentity(t *testing.T) {
	missing := exchange{method: "GET", path: tunnelPath, status: 404, reply: `{"success":false,"errors":[{"code":1003}]}`}
	empty := exchange{method: "GET", path: accountTunnels, reply: page(1, 1, "[]")}
	replacement := strings.Replace(tunnelResult, "tunnel", "replacement", 1)
	for _, tc := range []struct {
		name, id string
		script   []exchange
	}{
		{"invalid ID", "../other", nil},
		{"foreign name", "tunnel", []exchange{{method: "GET", path: tunnelPath, reply: result(strings.Replace(tunnelResult, "cfg-gateway", "cfg-other", 1))}}},
		{"wrong ID", "tunnel", []exchange{{method: "GET", path: tunnelPath, reply: result(replacement)}}},
		{"local", "tunnel", []exchange{{method: "GET", path: tunnelPath, reply: result(strings.Replace(tunnelResult, "cloudflare", "local", 1))}}},
		{"denied", "tunnel", []exchange{{method: "GET", path: tunnelPath, status: 403, reply: `{"success":false}`}}},
		{"name reused", "tunnel", []exchange{missing, {method: "GET", path: accountTunnels, reply: page(1, 1, "["+replacement+"]")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := apiTestClient(t, nil, tc.script)
			if id, token, err := c.Ensure(t.Context(), "gateway", tc.id); id != "" || token != "" || SafeMessage(err) == "" {
				t.Fatalf("unexpected ensure result for %s: %v", tc.name, err)
			}
			c = apiTestClient(t, nil, tc.script)
			if _, err := c.Delete(t.Context(), "gateway", tc.id, nil); SafeMessage(err) == "" {
				t.Fatalf("unexpected cleanup result for %s: %v", tc.name, err)
			}
		})
	}
	t.Run("replace missing tunnel", func(t *testing.T) {
		c := apiTestClient(t, nil, []exchange{missing, empty,
			{method: "POST", path: accountTunnels, reply: result(replacement)},
			{method: "GET", path: accountTunnels + "/replacement/token", reply: result(`"token"`)},
		})
		if id, token, err := c.Ensure(t.Context(), "gateway", "tunnel"); id != "replacement" || token != "token" || err != nil {
			t.Fatalf("replacement ID %q, err %v", id, err)
		}
	})
	t.Run("already deleted", func(t *testing.T) {
		c := apiTestClient(t, nil, []exchange{
			{method: "GET", path: tunnelPath, reply: result(strings.Replace(tunnelResult, "null", `"2025-01-01T00:00:00Z"`, 1))}, empty,
		})
		if _, err := c.Delete(t.Context(), "gateway", "tunnel", nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublishIngressRotatesOnlySelectedCAPool(t *testing.T) {
	const desired = `{"config":{"ingress":[
        {"hostname":"api.example.com","service":"https://10.42.0.10:443","originRequest":{"caPool":"/etc/cf-gateway/ca/new.crt","originServerName":"api.internal"}},
        {"hostname":"shop.example.com","service":"https://10.42.0.11:8443","originRequest":{"caPool":"/etc/cf-gateway/ca/shop.crt","originServerName":"shop.internal"}},
        {"hostname":"plain.example.com","service":"http://10.42.0.12:80"},
        {"service":"http_status:404"}
    ]}}`
	previous := strings.Replace(desired, "new.crt", "old.crt", 1)
	client := apiTestClient(t, nil, []exchange{
		{method: "GET", path: tunnelPath, reply: result(tunnelResult)},
		{method: "GET", path: configPath, reply: result(previous)},
		{method: "PUT", path: configPath, body: desired, reply: result(desired)},
	})
	rules := []Rule{
		{Hostname: "api.example.com", Service: "https://10.42.0.10:443", Origin: map[string]any{"caPool": "/etc/cf-gateway/ca/new.crt", "originServerName": "api.internal"}},
		{Hostname: "shop.example.com", Service: "https://10.42.0.11:8443", Origin: map[string]any{"caPool": "/etc/cf-gateway/ca/shop.crt", "originServerName": "shop.internal"}},
		{Hostname: "plain.example.com", Service: "http://10.42.0.12:80"},
	}
	if _, err := client.PublishIngress(t.Context(), "gateway", "tunnel", rules); err != nil {
		t.Fatal(err)
	}
}

func TestDNSRenameAcrossZones(t *testing.T) {
	const oldZone = "/zones/old/dns_records"
	const newZone = "/zones/new/dns_records"
	const target = "tunnel.cfargotunnel.com"
	const host = "shop.example.net"
	stale := record("stale", "shop.example.com", "CNAME", target, marker, true)
	sibling := record("sibling", "news.example.net", "CNAME", target, marker, true)
	previous := record("previous", host, "CNAME", "old.cfargotunnel.com", dnsMarker("previous"), true)
	current := record("current", host, "CNAME", target, marker, true)
	inventory := exchange{method: "GET", path: newZone, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+sibling+"]")}
	client := apiTestClient(t, map[string]string{"example.com": "old", "example.net": "new"}, []exchange{
		inventory,
		{method: "GET", path: newZone, query: map[string]string{"name.exact": host}, reply: page(1, 1, "["+previous+"]")},
		{method: "GET", path: oldZone, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+stale+"]")},
		{method: "GET", path: oldZone + "/stale", reply: result(stale)},
		{method: "DELETE", path: oldZone + "/stale", reply: result(`{"id":"stale"}`)},
		inventory,
		{method: "GET", path: newZone, query: map[string]string{"name.exact": host}, reply: page(1, 1, "[]")},
		{method: "POST", path: newZone, body: `{"name":"shop.example.net","type":"CNAME","content":"tunnel.cfargotunnel.com","comment":"` + marker + `","proxied":true,"ttl":1}`, status: 500, reply: failedResponse},
		{method: "GET", path: newZone, query: map[string]string{"comment.exact": marker}, reply: page(1, 1, "["+sibling+","+current+"]")},
	})
	desired := client.desiredDNS([]Rule{{Hostname: host}, {Hostname: "news.example.net"}})
	retired, err := client.syncDNS(t.Context(), "gateway", "tunnel", desired, []string{"new", "old"}, true)
	if !reflect.DeepEqual(retired, []string{"old"}) || !strings.Contains(SafeMessage(err), "owned outside") {
		t.Fatalf("rename with existing owner: retired %v, error %v", retired, err)
	}
	retired, err = client.syncDNS(t.Context(), "gateway", "tunnel", desired, []string{"new"}, true)
	if len(retired) != 0 || !strings.Contains(SafeMessage(err), "HTTP 500") {
		t.Fatalf("failed create: retired %v, error %v", retired, err)
	}
	if retired, err = client.syncDNS(t.Context(), "gateway", "tunnel", desired, []string{"new"}, true); len(retired) != 0 || err != nil {
		t.Fatalf("retry: retired %v, error %v", retired, err)
	}
}
