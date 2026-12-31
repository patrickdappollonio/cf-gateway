# cf-gateway

`cf-gateway` is a Kubernetes Gateway API controller for Cloudflare Tunnel. It creates one remotely managed tunnel per Gateway, runs `cloudflared` connectors in the controller namespace, and forwards traffic to a Service's ClusterIP and port. For managed hostnames, it creates a proxied CNAME to the tunnel. Cloudflare terminates public HTTPS, and the connectors make outbound connections to Cloudflare. By default, `cf-gateway` requires [post-quantum key agreement](https://cf-gateway.dev/docs/operations/#post-quantum) on those tunnel connections.

[Project website](https://cf-gateway.dev) · [Documentation](https://cf-gateway.dev/docs/)

## Install

Use a Kubernetes cluster with working cluster DNS, kubectl, Helm, and a Cloudflare account with an active DNS zone. Allow the controller to reach the Cloudflare API. Allow connector pods to reach the Cloudflare Tunnel network and their origins. [Cloudflare Tunnel firewall requirements](https://developers.cloudflare.com/tunnel/configuration/#firewall-rules).

Install the Gateway API v1.7.1 Standard CRDs before installing the chart. This bundle includes both HTTPRoute and TCPRoute at `v1`. If the cluster already runs Gateway API, check the installed version first. [Gateway API installation guide](https://gateway-api.sigs.k8s.io/guides/getting-started/).

```sh
kubectl apply --server-side -f \
  https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml
```

Open the [`cf-gateway` API token template](https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=%5B%7B%22key%22%3A%22zone%22%2C%22type%22%3A%22read%22%7D%2C%7B%22key%22%3A%22dns%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22argotunnel%22%2C%22type%22%3A%22edit%22%7D%5D&name=cf-gateway&accountId=*&zoneId=all). It defaults to all accounts and all zones. Before creating the token, select the account and the specific zones (domains) `cf-gateway` will manage. Verify that the form grants **Account → Cloudflare Tunnel → Edit** and **Zone → DNS → Edit**. Add these permissions manually if they are missing. The template also includes **Zone → Zone → Read**, which you can remove because `cf-gateway` uses the zone IDs you provide.

Set `CF_TOKEN_FILE` to the path of a local file containing only the token. Put the token in a Kubernetes Secret so it stays out of your Helm values. If the `cf-gateway` namespace already exists, use it for the Secret.

```sh
kubectl create namespace cf-gateway
kubectl -n cf-gateway create secret generic cloudflare-credentials \
  --from-file=api-token="$CF_TOKEN_FILE"
```

Save these values as `values-private.yaml` and substitute the account ID, zone name, and zone ID.

```yaml
cloudflare:
  accountId: "YOUR_ACCOUNT_ID"
  existingSecret:
    name: cloudflare-credentials
    key: api-token
  zones:
    example.com: "YOUR_ZONE_ID"
```

Helm pulls the chart from the GitHub Container Registry (GHCR). Set `CF_GATEWAY_VERSION` to a stable tag from [GitHub Releases](https://github.com/patrickdappollonio/cf-gateway/releases) without the leading `v`.

```sh
helm upgrade --install cf-gateway oci://ghcr.io/patrickdappollonio/charts/cf-gateway \
  --version "$CF_GATEWAY_VERSION" --namespace cf-gateway -f values-private.yaml --wait
```

The chart creates GatewayClass `cf-gateway`. Create Gateways and routes in your application namespaces. [Chart reference](charts/cf-gateway/README.md).

## Publish an HTTP Service

Download [notes.yaml](website/src/examples/notes.yaml). It creates the `cf-gateway-demo` namespace, an HTTP demo Deployment and Service, a Gateway named `public`, and an HTTPRoute named `notes`. Replace `notes.example.com` with an unused hostname in a configured zone that your Cloudflare edge certificate covers.

```sh
kubectl apply -f notes.yaml
kubectl -n cf-gateway-demo rollout status deployment/notes --timeout=2m
kubectl -n cf-gateway-demo wait --for=condition=Programmed gateway/public --timeout=5m
kubectl -n cf-gateway-demo describe httproute notes
curl --fail --silent --show-error https://notes.example.com/notes
```

Use your hostname in the curl command. Once Cloudflare has applied the tunnel and DNS settings, the response is `Hello from cf-gateway`. The `/notes` prefix also matches requests such as `/notes/today`.

## Publish a TCP Service

Send a line of text from your laptop to a small echo server in the cluster. Run `cloudflared` on the laptop as well as in the cluster. The client [sends TCP over WebSocket](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/routing-to-tunnel/protocols/), so a direct connection with `nc tcp.example.com 9000` won't work. See the [TCPRoute guide](https://cf-gateway.dev/docs/routing/#tcp-route) for long-lived connections and the separate paid Spectrum option for public TCP. `cf-gateway` supports neither Spectrum nor UDP.

**The echo server is public by default.** TCPRoute adds no authentication or Cloudflare Access policy. For a private Service, [configure Access for arbitrary TCP](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/non-http/cloudflared-authentication/arbitrary-tcp/) and an Allow policy before publishing.

Download [tcp.yaml](website/src/examples/tcp.yaml). It includes the echo server, the `stream` Service, Gateway `tcp` and a TCPRoute in the same `cf-gateway-demo` namespace as the notes app. Replace `tcp.example.com` in `cf-gateway.dev/hostname` with an unused hostname in a configured zone that your Cloudflare edge certificate covers.

If you already use `cf-gateway-demo`, check for a Deployment, Service or TCPRoute named `stream` and a Gateway named `tcp`. Applying the file could update those resources. The Service also selects every pod labeled `app: stream`. If any names or labels overlap, use a fresh namespace throughout this example.

```sh
kubectl apply -f tcp.yaml
kubectl -n cf-gateway-demo rollout status deployment/stream --timeout=2m
kubectl -n cf-gateway-demo wait --for=condition=Programmed gateway/tcp --timeout=5m
kubectl -n cf-gateway-demo describe tcproute stream
```

Look for `Accepted=True` and `ResolvedRefs=True` under parent `tcp`. Once DNS and tunnel settings have propagated, use your hostname below and leave the local proxy running.

```sh
cloudflared access tcp --hostname tcp.example.com --url 127.0.0.1:9210
```

Open a second terminal and have `hello` ready to paste. The server closes idle connections after three seconds.

```sh
nc 127.0.0.1 9210
```

Complete any Access login, paste `hello` and press Enter right away. You should see the server echo `hello` and close the connection. Piping input can close the connection before the reply arrives. Stop the proxy with Ctrl+C and [remove the TCP demo](https://cf-gateway.dev/docs/routing/#tcp-cleanup) when you're done.

## Routing scope

- HTTP listeners use port 80. Cloudflare manages edge TLS. Set `appProtocol: https` on the Service port to use HTTPS from `cloudflared` to the backend selected by an HTTPRoute.
- HTTPRoute supports `Exact`, segment-aware `PathPrefix`, and `RegularExpression` paths. A prefix of `/notes` matches `/notes` and `/notes/today` at segment boundaries. `cloudflared` forwards the path unchanged. Unmatched requests receive a 404.
- `RegularExpression` uses Go regexp syntax (RE2) and accepts up to 1,024 characters. It matches anywhere in the decoded URL path by default, excluding the query string. An empty expression matches every path. Use anchors for whole-path matches such as `^/notes/[0-9]+$`. With equal hostname precedence, exact paths win first, then regular expressions, then the longest matching prefix. For supported matches on the same listener, overlapping regular expressions use the oldest route, then alphabetically first `namespace/name`, then first matching rule. [Cloudflare ingress path matching](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/do-more-with-tunnels/local-management/configuration-file/#how-traffic-is-matched).
- Each rule supports one active Service backend and an explicit TCP Service port. Cross-namespace backend references require a ReferenceGrant in the Service namespace. Headless Services are unsupported. ExternalName Services require a Gateway allow-list.
- Route attachment follows the listener's `allowedRoutes` policy and defaults to the Gateway's namespace. A listener and an HTTPRoute can each specify hostnames. When both do, only their intersection matches. Use a distinct hostname for TCP on the same tunnel.
- If both omit hostnames, the route matches any host by path. Named routes take priority. The controller creates no DNS record for this route. Once the Gateway reports `Programmed=True`, create a proxied CNAME for each public hostname you want to use, pointing to the tunnel hostname in the Gateway’s `status.addresses[0].value`.
- To change the HTTP `Host` header sent to the origin, set a single `URLRewrite` filter with `urlRewrite.hostname` on the rule or its active backend. Use an exact lowercase DNS hostname without a port. If both specify a rewrite, the names must match. The rewrite leaves the public hostname, path and TLS server name unchanged.
- Path rewrites and other filters are unsupported. The controller rejects a hostname rewrite if it conflicts with the `http-host-header` annotation or if `match-sni-to-host` is `"true"`. It ignores filters on zero-weight backends.
- The controller [skips matches](https://cf-gateway.dev/docs/routing/#rejected-rules) that use methods, headers or query parameters. Supported matches in the same rule still work. A skipped match creates no DNS record and cannot protect a path. Even requests that meet its conditions can reach a public catch-all or get `404` at the tunnel if nothing else matches.
- Weighted backend routing and Gateway TLS configuration are unsupported. For paths the tunnel can match, rejected rules can still return `500` and reserve a regular expression. For malformed expressions, the controller may reserve a wider prefix or every path on the hostname. These reservations take precedence over prefix matches and yield to valid regular expressions. Inspect Gateway listener and route parent conditions to diagnose unsupported settings.

### HTTPS to the backend

For a Service with a ClusterIP, `cloudflared` connects to the primary IP in `spec.clusterIP`. For HTTPS, it checks the Service DNS name by default (for example, `notes.cf-gateway-demo.svc.cluster.local`). Set the Helm value `clusterDomain` to your cluster's DNS suffix.

A [BackendTLSPolicy](https://cf-gateway.dev/docs/routing/#backend-tls-policy) for a named port takes precedence over one for the whole Service. Among policies with the same target, the oldest wins. The selected policy overrides these HTTPRoute annotations. If that policy is invalid or the port’s `appProtocol` is incompatible with HTTPS, the controller blocks traffic to the backend. Use `https` or `kubernetes.io/wss` if you set `appProtocol`. TCPRoute cannot use a covered port.

| `cf-gateway.dev/` annotation | Without a matching policy | With a matching policy |
| --- | --- | --- |
| `backend-protocol` | Selects HTTP or HTTPS and must agree with `appProtocol`. If you omit both, the default is HTTP. | Requires HTTPS. |
| `origin-server-name`, `match-sni-to-host` | Override the certificate name or derive [SNI](https://developers.cloudflare.com/tunnel/reference/origin-parameters/#matchsnitohost) from the origin Host, including an `http-host-header` override. | Uses the policy hostname. |
| `no-tls-verify`, `proxy-ssl-verify` | `true` or `off`, respectively, disables verification. | Verifies the certificate. |

If you delete or retarget the selected policy or rename the port, another policy can take over. If none applies, the route can revert to plain HTTP or skip verification. Keep `appProtocol: https`, remove unsafe overrides and [withdraw affected routes](https://cf-gateway.dev/docs/operations/#withdraw-tls-routes) before removing protection.

Follow [Backends via HTTPS](https://cf-gateway.dev/docs/backend-tls/) to issue a certificate with cert-manager. A private CA ConfigMap requires `cf-gateway.dev/ca-pool: append` under `spec.options`. The connector still trusts its default CAs for the same hostname. For `wellKnownCACertificates: System`, omit the option.

## Publish an ExternalName Service

ExternalName backends are disabled by default. To serve `/notes` from an HTTPS origin outside the cluster, ask a trusted Gateway administrator to allow its DNS name on Gateway `public`. Replace `origin.example.net` in both examples with a name you control and trust. The command replaces the entire allow-list, so include any other names you still need, separated by commas.

```sh
kubectl -n cf-gateway-demo annotate gateway public --overwrite \
  cf-gateway.dev/allowed-external-names=origin.example.net
```

Apply this Service in `cf-gateway-demo`, then set the HTTPRoute backend reference to `name: external-web` and `port: 443`.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: external-web
  namespace: cf-gateway-demo
spec:
  type: ExternalName
  externalName: origin.example.net
  ports:
    - port: 443
      protocol: TCP
      appProtocol: https
```

If several origins share a domain, the Gateway annotation can mix exact names and wildcards, for example `"static.example.org,*.example.net"`. The wildcard matches exactly one label. It allows `origin.example.net` and excludes `example.net` and `east.origin.example.net`. Keep `spec.externalName` exact. A route cannot expand the allow-list.

**Use a wildcard only if you control the entire DNS subtree and trust every CNAME chain.** If an untrusted party can create or change records under that domain, including through a delegation, list individual trusted names instead.

Each target must be a multi-label DNS hostname with valid labels and a final label that contains a non-digit. IP literals, URLs, ports, empty list entries and wildcards over public suffixes such as `*.co.uk` are invalid. Matching ignores case and one trailing dot. An invalid entry rejects the Gateway. An unlisted Service target results in `ResolvedRefs=False` for the route. HTTPRoute and TCPRoute still require a declared TCP Service port and any applicable ReferenceGrant. The connector dials the approved absolute hostname directly using that Service port. With an HTTPS origin, the default certificate verification applies.

An allowed name permits any TCP port declared by a referenced Service, including ports added later. It authorizes the addresses returned by connector DNS, including addresses reached through CNAMEs. A DNS change or rebinding can redirect traffic to private addresses. Allow names only when you trust their DNS operators and CNAME chain. Use connector egress policy to enforce destination restrictions.

## Troubleshooting

- If the route is rejected, inspect its parent conditions with `kubectl -n cf-gateway-demo describe httproute notes`. Check the listener attachment, the Service port, and any cross-namespace ReferenceGrant.
- If the hostname fails to resolve, check `cloudflare.zones`, token permissions, and existing DNS records for that hostname. Controller errors appear in `kubectl -n cf-gateway logs deployment/cf-gateway-cf-gateway`.
- If Cloudflare cannot reach the origin, check the connector pods in `cf-gateway`. For ClusterIP origins, check Service endpoints and whether NetworkPolicy allows the connector to reach the Service. For ExternalName origins, check connector DNS resolution and reachability to the resolved address. For HTTPS origins, check the origin certificate name.

## Security and cleanup

Protect the controller namespace, which holds the Cloudflare API credential and per-Gateway connector credentials. Use an existing Secret so the API token stays out of Helm release values. The controller reads the token at startup. When rotating the Secret, roll the controller Deployment and keep the replacement token's account and zone permissions in place. Restrict Gateway creation and edits to trusted administrators, who control route attachment and the ExternalName allow-list. Grant application teams route write access only where they can publish Services. For a private dashboard, [configure Cloudflare Access](https://cf-gateway.dev/docs/access/) and save an Allow policy before publishing. Set `cf-gateway.dev/access` on its HTTPRoute to require `cloudflared` to validate the application token.

Limit write access to published Services and their EndpointSlices to trusted operators. They can change where requests go by editing selectors or endpoints. If Kubernetes reassigns a released ClusterIP before connectors receive updated rules, traffic can reach the new Service. Before releasing a ClusterIP, remove its routes and verify that connectors have applied the updated configuration.

The controller tracks DNS ownership using the Gateway UID. Use hostnames reserved for `cf-gateway` and avoid concurrent edits to its managed DNS records. When a route sets `cf-gateway.dev/disable-dns-management: "true"`, configure and remove its DNS records yourself.

If you already uninstalled the controller, [restore the original release to finish cleanup](https://cf-gateway.dev/docs/operations/#recover-uninstall).

Delete managed Gateways while the controller and its Cloudflare credentials are still available. The `cf-gateway.dev/tunnel` finalizer waits for connector shutdown, then removes managed DNS records and the tunnel named `cfg-<Gateway UID>`. Keep the zone in `cloudflare.zones` and retain token access until cleanup finishes. For the examples above, delete the demo routes first.

```sh
kubectl -n cf-gateway-demo delete httproute notes --ignore-not-found
kubectl -n cf-gateway-demo delete tcproute stream --ignore-not-found
```

Check for other routes that use each Gateway, including routes in other namespaces. Keep shared Gateways. Run only the command for each unused Gateway.

```sh
kubectl -n cf-gateway-demo delete gateway public --ignore-not-found --timeout=5m
```

```sh
kubectl -n cf-gateway-demo delete gateway tcp --ignore-not-found --timeout=5m
```

**Optional. Delete the demo namespace.** This removes everything in `cf-gateway-demo`. Skip this step if you kept a Gateway. Otherwise, wait for Gateway cleanup and confirm the namespace contains no other workloads or resources you need.

```sh
kubectl delete namespace cf-gateway-demo --timeout=5m
```

Check the controller logs and Cloudflare permissions if Gateway deletion stalls. Verify the associated tunnels and managed DNS records are gone, then uninstall the release when all its Gateways have terminated.

```sh
helm uninstall cf-gateway --namespace cf-gateway
```

**Optional. Delete the API token Secret.** Confirm that no other workload uses `cloudflare-credentials`. If a secret manager owns it, manage it there.

```sh
kubectl -n cf-gateway delete secret cloudflare-credentials
```

Keep shared Gateway API CRDs if other workloads use them.

## License

`cf-gateway` is licensed under the [MIT License](LICENSE). The website’s Instrument Sans font is licensed separately under the [SIL Open Font License 1.1](website/src/assets/OFL-Instrument-Sans.txt).
