---
label: Routing
layout: routing
position: 40
description: Configure HTTPRoute and TCPRoute for Cloudflare Tunnel.
---

# Define a route

Use an HTTPRoute to open the notes app in a browser or a TCPRoute to send a line of text to an echo server from your terminal. In both examples, `cf-gateway` creates a Cloudflare Tunnel for the Gateway. The route tells the connector which Kubernetes Service should receive your request.

- [HTTPRoute](#http-route)
- [Multiple domains](#multiple-domains)
- [Attachment and matching](#attachment)
- [Backend TLS policies](#backend-tls-policy)
- [TCPRoute](#tcp-route)
- [ExternalName backends](#externalname)
- [Route annotations](#annotations)

[Install the controller](/docs/install/#oci-chart) before applying either example. If you changed the chart’s `gatewayClass.name`, replace `cf-gateway` in each Gateway’s `spec.gatewayClassName` with that name.

<a id="http-route"></a>

## HTTPRoute example

Let’s give the notes app an address you can open from anywhere. [Download notes.yaml](/examples/notes.yaml) and look for the HTTPRoute near the bottom. It sends requests for `notes.example.com/notes` and its child paths to the `notes` Service on port `8080`. The file also includes the Deployment, Service and Gateway in `cf-gateway-demo`.

Pick an unused hostname in a configured zone that your Cloudflare edge certificate covers. Replace `notes.example.com` in the file and the `curl` command below. Keep the `/notes` path so the request matches the route.

> [!WARNING]
> **Public by default**
>
> Anyone can reach the greeting once you publish it. For a private app, [configure Cloudflare Access and an Allow policy](/docs/access/#application) before applying the HTTPRoute.

{{apply}}

In the HTTPRoute status, look for `Accepted=True` and `ResolvedRefs=True` under parent `public`. DNS and the tunnel settings can take a little longer to catch up.

On a public route, retry the last line if `curl` doesn’t return `Hello from cf-gateway` right away. If you enabled Access, open the URL in a browser and sign in. If the greeting still doesn’t appear, [check the route and Gateway](/docs/operations/#troubleshooting).

{{full-example}}

<a id="multiple-domains"></a>

> [!NOTE]
> **Multiple domains**
>
> Have another app on a different domain? You can reuse the same Gateway and tunnel. The [Multiple domains guide](/docs/multiple-domains/) shows how to send requests for three domains to separate Services.

<a id="attachment"></a>

## Attachment and matching

Suppose you open `https://notes.example.com/notes/today`. How does the request find the `notes` Service? Follow it through the [HTTPRoute example](#http-route).

<a id="attach-route"></a>

### Attach the route

Cloudflare handles public HTTPS at the edge, so the Gateway uses an HTTP listener on port `80`. In `parentRefs`, the route names Gateway `public` and uses the optional `sectionName` to select listener `web`.

By default, only routes in the Gateway’s namespace can attach. If you move the Gateway to another namespace, set `parentRefs.namespace` to that namespace and allow the route’s namespace in the listener’s `allowedRoutes.namespaces`.

<a id="match-request"></a>

### Match the request

The route names `notes.example.com`, and `web` accepts any hostname. If both specify hostnames, only names they have in common match.

Now look at `/notes/today`. A `PathPrefix` of `/notes` matches whole path segments, so it covers both `/notes` and `/notes/today`. It stops short of `/notebooks`. An `Exact` match on `/notes` would cover only `/notes`. If no rule matches the host and path, the tunnel returns `404`.

<a id="reach-service"></a>

### Reach the Service

The matching rule sends `/notes/today` to `notes` on port `8080`. For a Service with a ClusterIP, `cloudflared` connects to `spec.clusterIP`. Each rule needs one active Service backend and an explicit TCP Service port.

What if you move the `notes` Service to another namespace? Set `backendRefs.namespace` to its new namespace and create a `ReferenceGrant` there to let the route use it.

Headless Services are unsupported. [ExternalName Services](#externalname) require a Gateway allow-list.

<a id="origin-https"></a>

### Use HTTPS to the origin

Your browser already uses HTTPS to reach Cloudflare. To use HTTPS from the connector to your app too, choose a Service port that serves HTTPS and set its `appProtocol` or the route’s [`cf-gateway.dev/backend-protocol`](#annotation-backend-protocol) annotation to `https`.

For ClusterIP backends, `cloudflared` verifies the certificate against the Service DNS name by default, such as `notes.cf-gateway-demo.svc.cluster.local`. Override it with [`origin-server-name`](#annotation-origin-server-name) or use [`match-sni-to-host`](#annotation-match-sni-to-host) to set SNI from the HTTP `Host` header sent to the origin.

<a id="backend-tls-policy"></a>

### Verify the backend with a BackendTLSPolicy

To give the notes app a private certificate, follow [Backends via HTTPS](/docs/backend-tls/). Put the policy in the Service’s namespace. Target one Service and use `sectionName` to select a named port. Omit it to cover the whole Service.

A policy for a named port takes precedence over one for the whole Service. If several policies target the same named port or all cover the whole Service, the oldest wins. If their creation times match, the alphabetically first policy name wins.

The selected policy requires HTTPS and verifies the certificate against `validation.hostname`. It takes precedence over `backend-protocol`, `origin-server-name`, `match-sni-to-host`, `no-tls-verify` and its alias `proxy-ssl-verify`. Invalid annotations and conflicting annotation pairs can still reject the route. If you set `appProtocol`, use `https` or `kubernetes.io/wss`. Incompatible values such as `http` fail with `UnsupportedProtocol`.

For the default roots, use `validation.wellKnownCACertificates: System` without policy options. A single same-namespace ConfigMap reference requires `cf-gateway.dev/ca-pool: append` under `spec.options`. Its `ca.crt` adds trusted CAs. The connector still accepts certificates for the same name from its default CAs.

How much room do you have for a [CA rotation](/docs/backend-tls/#rotation)? Each ConfigMap can supply up to 1 MiB of raw `ca.crt` data. All routes on a Gateway share **512 KiB** after the controller removes duplicate certificates within each bundle and normalizes the PEM. Identical bundles count once.

Unchanged bundles already in use get first claim on that space. If a new bundle won’t fit, the affected backend stays unavailable until you free up space. Leave room for both roots during rotation, or give teams separate Gateways so each has its own allowance.

> [!WARNING]
> **Keep the port protected**
>
> If the selected policy is invalid, the controller blocks traffic to the backend even if another policy could verify it. Deleting or retargeting the selected policy or renaming the port can let another policy take over. If none applies, the route annotations and Service settings apply again. A route can fall back to HTTP or skip verification.
>
> Keep `appProtocol: https`, remove insecure protocol and verification overrides, and [withdraw traffic first](/docs/operations/#withdraw-tls-routes). HTTPS alone won’t restore the policy’s hostname or private CA trust.

<a id="rewrite-host"></a>

### Rewrite the Host header

Suppose your origin serves several sites and expects `origin.example.net` in the HTTP `Host` header. Set `urlRewrite.hostname` to that name in a single `URLRewrite` filter on the rule or its active backend.

For a request to `notes.example.com/notes`, `cloudflared` puts the incoming host, `notes.example.com`, in `X-Forwarded-Host` and sends `origin.example.net` as `Host`. Check which header your app uses to build redirects. The public hostname, path and TLS server name stay the same.

Use an exact lowercase DNS hostname without a port. If both the rule and backend specify a rewrite, the names must match. A rewrite conflicts with a different [`http-host-header`](#annotation-http-host-header) value or with `match-sni-to-host` set to `"true"`. The controller rejects conflicts, path rewrites and other filters. It ignores filters on zero-weight backends.

<a id="any-host"></a>

### Match any host

If both the listener and route omit hostnames, the route matches any host by path. Routes with matching hostnames take priority.

The controller creates no DNS record for this route. Once the Gateway reports `Programmed=True`, create a proxied CNAME for each public hostname you want to use. Point it at the tunnel hostname in the Gateway’s `status.addresses[0].value`.

<a id="regex-paths"></a>

### Match a regular expression

To match numeric note IDs like `/notes/42`, use `RegularExpression` with `^/notes/[0-9]+$`. The anchors require a whole-path match. By default, expressions match anywhere in the decoded URL path, excluding the query string. An empty expression matches every path. Use up to 1,024 characters of Go regexp syntax (RE2).

For supported matches on the same listener with equal hostname precedence, exact paths win first, then regular expressions, then the longest matching prefix. If two supported expressions overlap, the oldest route wins. Ties go to the alphabetically first `namespace/name`, then the first matching rule.

<a id="rejected-rules"></a>

### Rejected rules

The controller skips each match that specifies a method, header or query parameter. That match creates no DNS record and reserves no path. Supported matches in the same rule still work. Check the [route status](/docs/operations/#troubleshooting) for `PartiallyInvalid=True` when some matches work or `Accepted=False` when none do.

**A skipped match cannot protect a path.** Suppose a public rule serves every path under `/`. You add a rule for `GET /notes/42` pointing to a private backend. The tunnel still sends both `GET /notes/42` and `POST /notes/42` to the public backend. If no other rule matches, requests that reach the tunnel get `404`.

For paths the tunnel can match, an invalid backend, a failed TLS policy or unsupported weighted routing can still return `500` before traffic reaches a broader rule. A rejected rule with a valid regular expression reserves that pattern. For a malformed expression, the controller may reserve a wider prefix or every path on the hostname. These fallback reservations take priority over prefix matches but yield to valid regular expressions.

<a id="tcp-route"></a>

## TCPRoute example

Let’s send `hello` from your laptop to a tiny echo server in the cluster. When the same line comes back, you’ll know the connection reached the server.

> [!NOTE]
> **Both ends need `cloudflared`**
>
> On your laptop, `nc` connects to a local proxy. The proxy streams TCP over a WebSocket to Cloudflare. On the other end of the tunnel, the cluster’s `cloudflared` connector opens a TCP connection to the Service.
>
> That means `nc tcp.example.com 9000` won’t work. The tunnel opens no public TCP port. Each client needs to run the proxy and point its application at the local address.

A TCPRoute can’t use a port covered by a [BackendTLSPolicy](#backend-tls-policy), even if the policy is invalid. For raw TCP, choose a separate port outside the policy. If you need TLS, the client must establish it and verify the server.

- Give session-sensitive workloads their own Gateway and connectors, separate from apps with [rotating CA bundles](/docs/backend-tls/#rotation). Clients need to reconnect if a connector restarts.
- For long-lived sessions that need a reliable connection, [Cloudflare recommends Client-to-Tunnel](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/routing-to-tunnel/protocols/).
- If clients need a public TCP port, [Cloudflare Spectrum](https://developers.cloudflare.com/spectrum/protocols-per-plan/) offers arbitrary TCP with an IP origin as a paid Enterprise add-on. [Using a tunnel directly as a Spectrum origin](https://developers.cloudflare.com/spectrum/reference/limitations/) requires a single private IP reachable through a virtual network. `cf-gateway` does not configure Spectrum or support UDP.

<a id="tcp-publish"></a>

### Publish the echo server

Before publishing, [install the `cloudflared` CLI](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/) on your laptop. Follow the instructions for your operating system, then run `cloudflared --version` in your terminal. You’ll also need `nc` (netcat) to send the test message.

The [Gateway API v1.7.1 Standard bundle](/docs/install/#requirements) includes TCPRoute v1. Arbitrary TCP has no URL path to match, so we’ll use one exact hostname for the route. Choose an unused hostname in a configured zone and check that your Cloudflare edge certificate covers it. Avoid any overlap with HTTP listener or route hostnames on the same tunnel.

> [!WARNING]
> **Public by default**
>
> Anyone with a client can reach this demo once you publish it. TCPRoute adds no authentication and creates no Cloudflare Access policy. For a private Service, [configure Access for arbitrary TCP](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/non-http/cloudflared-authentication/arbitrary-tcp/) and an Allow policy before publishing. The `cf-gateway.dev/access` annotation applies only to HTTPRoute.

[Download tcp.yaml](/examples/tcp.yaml) and replace `tcp.example.com` in `cf-gateway.dev/hostname` with the name you chose. The file creates the `cf-gateway-demo` namespace, an echo server and its `stream` Service. If you tried the notes app, the examples share that namespace.

If you already use `cf-gateway-demo`, check for a Deployment, Service or TCPRoute named `stream` and a Gateway named `tcp`. Applying the file could update those resources. The Service also selects every pod labeled `app: stream`. If any names or labels overlap, use a fresh namespace throughout this example.

Why does `9000` appear twice near the bottom of the file? The first port belongs to the `stream` listener on Gateway `tcp`. The TCPRoute attaches to that listener by name. The second port, `backendRefs.port`, tells the connector which Service port to dial. The two ports can differ.

```sh #tcp-apply Publish the server and check the route
kubectl apply -f tcp.yaml
kubectl -n cf-gateway-demo rollout status deployment/stream --timeout=2m
kubectl -n cf-gateway-demo wait --for=condition=Programmed gateway/tcp --timeout=5m
kubectl -n cf-gateway-demo describe tcproute stream
```

Look for `Accepted=True` and `ResolvedRefs=True` under parent `tcp`. If either is missing or false, [check the Gateway and route](/docs/operations/#troubleshooting). Give DNS and the tunnel settings time to propagate.

{{tcp-example}}

<a id="tcp-connect"></a>

### Send a line from your laptop

Use your hostname in the command below and leave the proxy running. If loopback port `9210` is busy, choose another free port and change it in both commands.

```sh #tcp-proxy Terminal 1 · Start the local proxy
cloudflared access tcp --hostname tcp.example.com --url 127.0.0.1:9210
```

Open a second terminal on the same laptop. Have `hello` ready to paste. The server closes idle connections after three seconds. It echoes one line of up to 256 bytes including the newline, then disconnects.

```sh #tcp-client Terminal 2 · Connect to the proxy
nc 127.0.0.1 9210
```

Complete any Access login in your browser, then paste `hello` and press Enter right away. With terminal echo enabled, you’ll see `hello` twice. If you missed the timeout, run `nc` again. Keep the session interactive. With Ncat 7.92, piping a line into `nc` can send EOF immediately and leave you with no output even when the route works. For other backends, use their own protocol client.

<a id="tcp-cleanup"></a>

### Remove the TCP demo

Stop the local proxy with Ctrl+C. Keep the controller running with its Cloudflare credentials so it can remove the DNS record and tunnel. Check your context and save the Gateway UID.

```sh
kubectl config current-context
kubectl -n cf-gateway-demo get gateway tcp -o custom-columns=UID:.metadata.uid
```

Once you’ve confirmed this is your demo and no other route uses Gateway `tcp`, remove the route and Gateway first.

```sh
kubectl -n cf-gateway-demo delete tcproute stream
kubectl -n cf-gateway-demo delete gateway tcp --wait=true --timeout=5m
```

Confirm in Cloudflare that the hostname’s CNAME and the `cfg-<Gateway UID>` tunnel are gone. If deletion stalls, leave the finalizer and namespace intact and [restore account and DNS access](/docs/operations/#dns-cleanup).

After cleanup succeeds, remove the echo server and Service.

```sh
kubectl -n cf-gateway-demo delete deployment/stream service/stream
```

Keep `cf-gateway-demo` if the notes app or anything else still uses it. If you created it just for this demo, you can now run `kubectl delete namespace cf-gateway-demo`. Remove any Access application you created solely for this hostname.

<a id="externalname"></a>

## ExternalName backends

What if the app serving `/notes` runs outside the cluster? You can keep the public address and point the [notes route](#http-route) at an ExternalName Service. For this example, choose an HTTPS origin you control and trust. It should serve `/notes` on port `443` and accept the public `Host` header. If it expects its own hostname, [rewrite the header](#rewrite-host).

ExternalName backends are disabled by default. A trusted Gateway administrator can opt in with `cf-gateway.dev/allowed-external-names`, a comma-separated list of DNS names on the Gateway. A route cannot expand that list. For the notes app, start with the exact name of your origin.

> [!WARNING]
> **Check the origin before you allow it**
>
> An approved name permits any TCP port declared by a referenced Service, including ports added later. The allow-list trusts the DNS answers and CNAME chain for each approved name. DNS changes or rebinding can send traffic to private addresses. Restrict Gateway edits to trusted administrators and apply connector egress restrictions appropriate for those origins.

Replace `origin.example.net` in both the command and the Service below. The command replaces the entire allow-list on the demo Gateway. If you already have entries, include the ones you still need.

```sh #externalname-annotation Gateway annotation
kubectl -n cf-gateway-demo annotate gateway public --overwrite \
  cf-gateway.dev/allowed-external-names=origin.example.net
```

Save the Service as `external-web.yaml` and apply it before changing the route.

{{externalname-service}}

```sh
kubectl apply -f external-web.yaml
```

In `notes.yaml`, change just the HTTPRoute’s `backendRefs` entry to `name: external-web` and `port: 443`. Reapply the file and check the same public URL you used earlier, substituting your hostname.

```sh
kubectl apply -f notes.yaml
kubectl -n cf-gateway-demo describe httproute notes
curl --fail --silent --show-error https://notes.example.com/notes
```

Look for `Accepted=True` and `ResolvedRefs=True` under parent `public`. Once the tunnel updates, you should see your external origin’s response. The connector dials the approved absolute DNS hostname using the Service port. TCPRoute can also use an ExternalName Service. The route still needs an explicit TCP Service port and any applicable ReferenceGrant.

If the Gateway rejects the allow-list, check every entry. Use multi-label hostnames with valid DNS labels and a final label that contains a non-digit. Matching ignores case and one trailing dot. IP literals, URLs, ports and empty list entries are invalid. An unlisted target results in `ResolvedRefs=False` for the route.

<a id="externalname-wildcard"></a>

### Allow several origins under one domain

Suppose the notes app moves between `east.example.net` and `west.example.net`. You can allow both names explicitly. To allow every direct child of `example.net`, use a wildcard on the Gateway.

**Use a wildcard only if you control the entire DNS subtree and trust every CNAME chain.** If you delegate any part of it to an untrusted party, stick to exact names you control. A new DNS record could otherwise give a route access to an unintended destination.

For example, this Gateway annotation also keeps an existing exact entry for `static.example.org`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/allowed-external-names: "static.example.org,*.example.net"
```

The `*` replaces exactly one label. It matches `east.example.net` and `west.example.net`. It excludes `example.net`, `notes.east.example.net` and `east.otherexample.net`. Wildcards over public suffixes such as `*.co.uk` and `*.github.io` are invalid. Set the Service’s `spec.externalName` to one exact hostname, such as `east.example.net`.

<a id="annotations"></a>

## Route annotations

Add the settings you need under `metadata.annotations` on the route. For example, once you’ve set up [Cloudflare Access](/docs/access/) for notes, copy `cf-gateway.dev/access` into the notes HTTPRoute and fill in your team name and audience tag.

Quote annotation values as strings. Duration settings take nonnegative whole-second Go durations such as `"15s"` or `"2m"`.

For settings that require an HTTPS backend, use a Service port that serves HTTPS and set `appProtocol: https`. A [BackendTLSPolicy](#backend-tls-policy) takes precedence over the protocol, certificate name and verification annotations below.

Hostname and DNS
- [`hostname`](#annotation-hostname)
- [`disable-dns-management`](#annotation-disable-dns-management)

Backend and HTTP
- [`access`](#annotation-access)
- [`backend-protocol`](#annotation-backend-protocol)
- [`http-host-header`](#annotation-http-host-header)
- [`disable-chunked-encoding`](#annotation-disable-chunked-encoding)

Origin TLS
- [`origin-server-name`](#annotation-origin-server-name)
- [`match-sni-to-host`](#annotation-match-sni-to-host)
- [`no-tls-verify`](#annotation-no-tls-verify)
- [`proxy-ssl-verify`](#annotation-proxy-ssl-verify)
- [`tls-timeout`](#annotation-tls-timeout)
- [`http2-origin`](#annotation-http2-origin)

Connection settings
- [`require-post-quantum`](#annotation-require-post-quantum)
- [`connect-timeout`](#annotation-connect-timeout)
- [`tcp-keepalive`](#annotation-tcp-keepalive)
- [`keepalive-timeout`](#annotation-keepalive-timeout)
- [`keepalive-connections`](#annotation-keepalive-connections)
- [`no-happy-eyeballs`](#annotation-no-happy-eyeballs)

<a id="annotation-hostname"></a>

### `hostname`

TCPRoute

Required. Set one exact DNS hostname in a configured Cloudflare zone. Use a hostname that no other TCPRoute owns and that does not overlap HTTP listener or route hostnames on the same tunnel. See the [TCPRoute example](#tcp-route) for listener attachment and client setup.

```yaml
metadata:
  annotations:
    cf-gateway.dev/hostname: "tcp.example.com"
```

<a id="annotation-disable-dns-management"></a>

### `disable-dns-management`

HTTPRoute or TCPRoute

By default, `cf-gateway` manages DNS for you. Set this annotation to `"true"` to manage DNS yourself. The route still tells the tunnel where to send requests. You’ll need a proxied CNAME pointing to `<tunnel ID>.cfargotunnel.com` for each hostname on the route.

> [!WARNING]
> **Turning off DNS management can delete a live DNS record**
>
> If no other rule on this tunnel needs the managed CNAME, `cf-gateway` deletes it. Visitors may lose access to your app even while the tunnel stays connected.
>
> To keep the existing record, [follow the DNS handover steps](/docs/operations/#dns-handover) **before applying this annotation**.

```yaml
metadata:
  annotations:
    cf-gateway.dev/disable-dns-management: "true"
```

Want `cf-gateway` to keep managing DNS? Leave this annotation off and [tell ExternalDNS to skip the Gateway](/docs/operations/#external-dns).

<a id="annotation-access"></a>

### `access`

HTTPRoute

Set `team-name/AUD` to require `cloudflared` to validate the Access JWT for every rule on this route. Use the team slug and a single application audience tag of 64 lowercase hexadecimal characters. Omitting the annotation leaves connector validation off. [Configure the Access application and Allow policy](/docs/access/) before publishing.

```yaml
metadata:
  annotations:
    cf-gateway.dev/access: "home-lab/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
```

<a id="annotation-backend-protocol"></a>

### `backend-protocol`

HTTPRoute or TCPRoute

Selects the protocol `cloudflared` uses to reach the backend. HTTPRoute accepts `http` or `https`. Without a [BackendTLSPolicy](#backend-tls-policy), the Service port’s `appProtocol` and the annotation must agree when both are set. `kubernetes.io/ws` maps to HTTP, and `kubernetes.io/wss` maps to HTTPS. With neither setting nor a policy, HTTPRoute defaults to `http`. A matching policy selects HTTPS even if this annotation says `http`. TCPRoute accepts `tcp`, `ssh`, `rdp`, or `smb` and defaults to `tcp`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/backend-protocol: "https"
```

<a id="annotation-http-host-header"></a>

### `http-host-header`

HTTPRoute

Overrides the `Host` header sent to the origin. Supply a DNS hostname or an IP address, optionally followed by a port from `1` to `65535`. Use brackets for IPv6. By default, the connector forwards the incoming host unchanged. With an override, it preserves the original host in `X-Forwarded-Host`. Omit the port when [the Host header supplies SNI](#annotation-match-sni-to-host). The connector includes the port in the certificate name check.

```yaml
metadata:
  annotations:
    cf-gateway.dev/http-host-header: "origin.example.net"
```

<a id="annotation-disable-chunked-encoding"></a>

### `disable-chunked-encoding`

HTTPRoute

Set to `true` for an HTTP/1.1 origin that requires requests without chunked transfer encoding. The default is `false`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/disable-chunked-encoding: "true"
```

<a id="annotation-origin-server-name"></a>

### `origin-server-name`

HTTPRoute · HTTPS backend

Sets the DNS name expected on the origin certificate unless a [BackendTLSPolicy](#backend-tls-policy) supplies the name. Without an override, `cf-gateway` uses the Kubernetes Service DNS name for ClusterIP backends and lets the connector use the target hostname for ExternalName backends. Use an exact DNS hostname. To derive the name from the request, use [`match-sni-to-host`](#annotation-match-sni-to-host) alone.

```yaml
metadata:
  annotations:
    cf-gateway.dev/origin-server-name: "origin.example.net"
```

<a id="annotation-match-sni-to-host"></a>

### `match-sni-to-host`

HTTPRoute · HTTPS backend

Set to `true` to derive TLS Server Name Indication (SNI) from the `Host` header sent to the origin, including an [`http-host-header`](#annotation-http-host-header) override. The default is `false`. Enabling it conflicts with [`origin-server-name`](#annotation-origin-server-name). A [BackendTLSPolicy](#backend-tls-policy) uses its own hostname for SNI.

When the connector derives SNI from `Host`, the controller rejects a port in `http-host-header`, [`http2-origin`](#annotation-http2-origin) set to `"true"` or any explicit [`tls-timeout`](#annotation-tls-timeout), including `"0s"`. If you need any of these settings, replace `match-sni-to-host` with `origin-server-name` and supply the DNS name on the certificate.

```yaml
metadata:
  annotations:
    cf-gateway.dev/match-sni-to-host: "true"
```

<a id="annotation-no-tls-verify"></a>

### `no-tls-verify`

HTTPRoute · HTTPS backend

The default `false` verifies the origin certificate. Setting `true` accepts certificates without verification unless a [BackendTLSPolicy](#backend-tls-policy) applies. Use this key by itself or use [`proxy-ssl-verify`](#annotation-proxy-ssl-verify).

```yaml
metadata:
  annotations:
    cf-gateway.dev/no-tls-verify: "false"
```

<a id="annotation-proxy-ssl-verify"></a>

### `proxy-ssl-verify`

HTTPRoute · HTTPS backend

Controls origin certificate verification. `on` keeps verification enabled, which is the default. `off` accepts certificates without verification unless a [BackendTLSPolicy](#backend-tls-policy) applies. Use this key by itself or use [`no-tls-verify`](#annotation-no-tls-verify).

```yaml
metadata:
  annotations:
    cf-gateway.dev/proxy-ssl-verify: "on"
```

<a id="annotation-tls-timeout"></a>

### `tls-timeout`

HTTPRoute · HTTPS backend

Sets the maximum time to complete an origin TLS handshake. The connector defaults to `10s`. When [the Host header supplies SNI](#annotation-match-sni-to-host), the connector skips this default and the controller rejects explicit handshake timeouts.

```yaml
metadata:
  annotations:
    cf-gateway.dev/tls-timeout: "15s"
```

<a id="annotation-http2-origin"></a>

### `http2-origin`

HTTPRoute · HTTPS backend when enabled

Set to `true` to let `cloudflared` negotiate HTTP/2 with an HTTPS origin. The origin must support HTTP/2 to use it. The connector defaults to `false` and uses HTTP/1.1. It cannot negotiate HTTP/2 when [the Host header supplies SNI](#annotation-match-sni-to-host), so the controller rejects `"true"` in that case.

```yaml
metadata:
  annotations:
    cf-gateway.dev/http2-origin: "true"
```

<a id="annotation-require-post-quantum"></a>

### `require-post-quantum`

HTTPRoute or TCPRoute

Set to `"true"` to attach only to Gateways configured for [strict post-quantum tunnels](/docs/post-quantum/#gateway). A parent that allows fallback gets `Accepted=False` for this route. The route cannot change the tunnel settings. Omit the annotation or use `"false"` to accept either mode. Other values are rejected.

```yaml
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

<a id="annotation-connect-timeout"></a>

### `connect-timeout`

HTTPRoute or TCPRoute

Sets the maximum time to open a TCP connection to the origin. The connector defaults to `30s`. HTTPS handshake timing is configured through [`tls-timeout`](#annotation-tls-timeout).

```yaml
metadata:
  annotations:
    cf-gateway.dev/connect-timeout: "10s"
```

<a id="annotation-tcp-keepalive"></a>

### `tcp-keepalive`

HTTPRoute or TCPRoute

Sets the interval for TCP keepalive probes from the connector to the origin. The connector defaults to `30s`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/tcp-keepalive: "15s"
```

<a id="annotation-keepalive-timeout"></a>

### `keepalive-timeout`

HTTPRoute

Sets how long an idle keepalive connection can stay in the origin connection pool. The connector defaults to `1m30s`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/keepalive-timeout: "2m"
```

<a id="annotation-keepalive-connections"></a>

### `keepalive-connections`

HTTPRoute

Limits the number of idle keepalive connections in the origin pool. The connector defaults to `100`. Supply a base-10 integer from `0` to `2147483647`. Setting `0` keeps connection reuse enabled. It removes the overall idle connection limit and uses Go’s default of two idle connections per host.

```yaml
metadata:
  annotations:
    cf-gateway.dev/keepalive-connections: "50"
```

<a id="annotation-no-happy-eyeballs"></a>

### `no-happy-eyeballs`

HTTPRoute

Set to `true` to disable the connector’s Happy Eyeballs IPv4/IPv6 fallback when dialing an origin. The default is `false`.

```yaml
metadata:
  annotations:
    cf-gateway.dev/no-happy-eyeballs: "true"
```

See Cloudflare’s [origin configuration reference](https://developers.cloudflare.com/tunnel/reference/origin-parameters/) for the connector’s transport settings.

[Back to annotation index](#annotations)
