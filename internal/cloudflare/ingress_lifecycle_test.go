package cloudflare

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v7/option"
)

func TestLastRouteWithdrawal(t *testing.T) {
	const empty = `{"config":{"ingress":[{"service":"http_status:404"}]}}`
	const active = `{"config":{"ingress":[{"hostname":"example.org","service":"http://10.1.1.1:80"},{"service":"http_status:404"}]}}`
	tunnel := exchange{method: "GET", path: tunnelPath, reply: result(tunnelResult)}
	c := apiTestClient(t, nil, []exchange{
		tunnel,
		{method: "GET", path: configPath, reply: result(active)},
		{method: "PUT", path: configPath, body: empty, reply: result(empty)},
	})
	if err := syncAllZones(t.Context(), c, nil); err != nil {
		t.Fatal(err)
	}
	restarted := apiTestClient(t, nil, []exchange{
		tunnel,
		{method: "GET", path: configPath, reply: result(empty)},
	})
	if err := syncAllZones(t.Context(), restarted, nil); err != nil {
		t.Fatal(err)
	}
}

func TestIngressCatchAllPlacement(t *testing.T) {
	c := apiTestClient(t, nil, nil)
	for _, h := range []string{"", "*"} {
		if _, err := c.PublishIngress(t.Context(), "gateway", "tunnel", []Rule{{Hostname: h, Service: "http://10.1.1.1:80"}}); err == nil || !strings.Contains(err.Error(), "catch-all") {
			t.Errorf("hostname %q: %v", h, err)
		}
	}
	rules := make([]Rule, 1001)
	for i := range rules {
		rules[i] = Rule{Hostname: "example.org", Path: fmt.Sprintf("^/p%d$", i), Service: "http://10.1.1.1:80"}
	}
	plan, _, err := c.planIngress(rules)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Ingress) != len(rules)+1 {
		t.Fatalf("got %d ingress rules, want %d", len(plan.Ingress), len(rules)+1)
	}
	if last := plan.Ingress[len(rules)]; last.Hostname != "" || last.Path != "" || last.Service != "http_status:404" {
		t.Fatalf("unexpected terminal rule %+v", last)
	}
	for i, r := range rules {
		if plan.Ingress[i].Path != r.Path {
			t.Fatalf("path %d = %q", i, plan.Ingress[i].Path)
		}
	}
}

func TestAccountTokenWhitespace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Path != accountTunnels {
			t.Error("unexpected token or endpoint")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"success":false,"errors":[{"code":10000,"message":"denied"}]}`)
	}))
	defer server.Close()
	c, err := newClient("  fixture\n", " acct ", nil, option.WithBaseURL(server.URL+"/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.Ensure(t.Context(), "gateway", "")
	if message := SafeMessage(err); !strings.Contains(message, "HTTP 403") || !strings.Contains(message, "10000") {
		t.Errorf("diagnostic = %q", message)
	}
}
