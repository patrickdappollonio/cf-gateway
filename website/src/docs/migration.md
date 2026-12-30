---
label: Migrate from Ingress
section: guides
position: 45
description: Move one hostname from Ingress to cf-gateway while keeping the existing Service and a way to roll back.
---

# Migrate from Ingress to Gateway API

You can try Cloudflare Tunnel on a second hostname while your users keep reaching the notes app through Ingress. Both names lead to the same ClusterIP Service. Once you’ve tested the tunnel, you’ll switch production DNS and keep the old Ingress ready in case you need to switch back.

- [Existing Ingress](#before)
- [Gateway and test route](#test-route)
- [Verify the test hostname](#verify)
- [Switch production DNS](#cutover)
- [Rollback and cleanup](#cleanup)

<a id="before"></a>

## Start with the existing Ingress

Look up the hostname you want to move in your Ingress rules. Follow its path to the backend Service and note the Service port. Here, `notes.example.com/notes` leads to the `notes` HTTP Service on port `8080` in the `default` namespace.

Leave your Ingress in place. Use your own hostname, path, Service name, port and namespace as you work through the examples.

```yaml #migration-ingress Existing Ingress
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: notes
  namespace: default
spec:
  ingressClassName: existing
  tls:
    - hosts:
        - notes.example.com
      secretName: notes-tls
  rules:
    - host: notes.example.com
      http:
        paths:
          - path: /notes
            pathType: Prefix
            backend:
              service:
                name: notes
                port:
                  number: 8080
```

Does `notes.example.com` also serve a sign-in page at `/login`? Switching DNS moves every path on that hostname, including paths outside `/notes`. Check each one for authentication, redirects, rewrites and other controller annotations. These settings don’t transfer automatically. Compare them with the [supported routing features](/docs/routing/#attachment) and reproduce any required behavior before publishing.

<a id="test-route"></a>

## Create a Gateway and test route

[Install `cf-gateway`](/docs/install/) alongside your Ingress controller. Stop when the GatewayClass check succeeds. You already have the app, so skip the sample deployment. Make sure the `cloudflared` pods in the Helm release namespace can reach your Service on its ClusterIP and Service port.

Choose an unused test hostname in the same Cloudflare zone as production. Include that zone in `cloudflare.zones` and check that the edge certificate covers both names.

Set DNS automation such as ExternalDNS to ignore the new Gateway and routes. When you apply the test route, `cf-gateway` creates a proxied CNAME for the test hostname. You’ll switch production DNS yourself.

**The test hostname can expose your production app to the Internet.** For a private app, configure [Cloudflare Access](/docs/access/) or equivalent protection for both names **before applying either route**.

Save this as `notes-test.yaml`. Replace `notes-test.example.com` with your test hostname. If you use Access, add the [access annotation](/docs/routing/#annotation-access) to each HTTPRoute using the [audience tag](/docs/access/#identifiers) for the application protecting that hostname.

```yaml #migration-test notes-test.yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: notes-gateway
  namespace: default
spec:
  gatewayClassName: cf-gateway
  listeners:
    - name: web
      protocol: HTTP
      port: 80
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: notes-test
  namespace: default
spec:
  parentRefs:
    - name: notes-gateway
      sectionName: web
  hostnames:
    - notes-test.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /notes
      backendRefs:
        - name: notes
          port: 8080
```

Compare the two documents with your Ingress before you apply them.

- The Gateway selects the chart’s GatewayClass through `gatewayClassName`. The old `ingressClassName` stays on the Ingress.
- The HTTPRoute attaches to the Gateway through `parentRefs`. Its `sectionName` selects the `web` listener. The Ingress host moves to `hostnames` and the Service name and numeric Service port move to `backendRefs`.
- Ingress `Prefix` becomes `PathPrefix`. It matches `/notes` and `/notes/today`, but skips `/notebooks`. For an Ingress `Exact` path, use `type: Exact`.
- Cloudflare terminates public HTTPS at the edge. Use an HTTP listener on port 80 and leave the TLS Secret on the old Ingress. Configure any HTTPS redirect at the edge or in the app. For HTTPS from the connector to the Service, configure the [backend protocol](/docs/routing/#annotation-backend-protocol) separately.

See the [Gateway API migration guide](https://gateway-api.sigs.k8s.io/guides/getting-started/migrating-from-ingress/) for the general field mapping.

<a id="verify"></a>

## Verify the test hostname

You’re ready to publish the test hostname. Your users will still reach the app through Ingress on the production hostname.

```sh #migration-check Check the Gateway and route
kubectl apply -f notes-test.yaml
kubectl -n default describe gateway notes-gateway
kubectl -n default describe httproute notes-test
```

Before trying the test hostname, wait for `Accepted=True` and `Programmed=True` on the Gateway and `Accepted=True` and `ResolvedRefs=True` on the route’s parent. Stop if the route reports `PartiallyInvalid=True`. [Inspect conditions and events](/docs/operations/#troubleshooting) if any check fails.

Once DNS propagates, run `curl -i https://notes-test.example.com/notes`. Verify the certificate and compare the response with what you get through Ingress. For protected apps, check that signed-out users can’t see content, then sign in with an allowed account to test the paths.

Try `/notes/today` too. It should reach the app. With this single rule, an unrelated path like `/notebooks` should return the tunnel’s `404` once you’ve passed any access checks. Test any HTTP redirects.

<a id="requests"></a>

### Tell the two routes apart

Once you switch DNS, the notes page should look exactly the same. How will you know which way your request went? Pick an uncached URL that reaches the app and add a unique query value. For example, open `https://notes.example.com/notes?probe=before-1` on production. Sign in first if needed.

Find `before-1` in both the application logs and the old Ingress access logs. Try the test hostname with `?probe=test-1`. That request should appear only at the app. If your logs omit query strings, use a unique child path the app serves and both logs record. Check all replicas and allow for log delays. Use a fresh value for every request.

<a id="cutover"></a>

## Switch production DNS

A separate route keeps the test hostname online while you prepare production. Save this manifest as `notes-production.yaml` with your production hostname, all the path rules you tested and the access controls for production. [Disable DNS management](/docs/routing/#annotation-disable-dns-management) from the first apply so the route won’t conflict with an existing A, AAAA or externally managed CNAME.

```yaml #migration-production notes-production.yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: notes-production
  namespace: default
  annotations:
    cf-gateway.dev/disable-dns-management: "true"
spec:
  parentRefs:
    - name: notes-gateway
      sectionName: web
  hostnames:
    - notes.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /notes
      backendRefs:
        - name: notes
          port: 8080
```

Save the current DNS records, TTLs and proxy settings. Make sure ExternalDNS or any other automation will leave both hostnames alone without deleting the existing records.

Run `kubectl apply -f notes-production.yaml` and repeat the [status checks](#verify) for `notes-production` and `notes-gateway`. With production DNS unchanged, your users still reach the old Ingress.

<a id="connectors"></a>

### Check every active connector

The Gateway can report `Programmed=True` while a connector still has only the test rules. If you switch now, one visitor might see the notes page and the next might get a `404`.

Use the Gateway UID to find its pods in the Helm release namespace and read their logs. Replace `default` and `cf-gateway` if you used different namespaces.

```sh #migration-connectors Inspect each connector’s configuration
gateway_uid=$(kubectl -n default get gateway notes-gateway -o jsonpath='{.metadata.uid}')
kubectl -n cf-gateway get pods -l "cf-gateway.dev/gateway-uid=${gateway_uid:?}"
kubectl -n cf-gateway logs -l "cf-gateway.dev/gateway-uid=${gateway_uid:?}" -c cloudflared --prefix --tail=-1
```

Check the tunnel in Cloudflare and account for every connected replica. In each pod’s logs, find its latest [`Updated to new configuration`](https://github.com/cloudflare/cloudflared/blob/2026.12.2/orchestration/orchestrator.go#L139-L144) entry. Check that every active connector has applied the same current `version` and that its `config` includes the production hostname, all expected paths, destinations and any Access requirements. Recheck if pods change.

If you can’t verify every connector, postpone the switch. If you need to proceed despite the risk of an outage, schedule a maintenance window and be ready to test immediately and [roll back](#cleanup).

<a id="dns"></a>

### Point production at the tunnel

Read the tunnel hostname from the Gateway.

```sh #migration-address Get the CNAME target
kubectl -n default get gateway notes-gateway -o jsonpath='{.status.addresses[0].value}'
```

Wait for a value like `<tunnel ID>.cfargotunnel.com`. In Cloudflare DNS, replace the old address records or CNAME for `notes.example.com` with a **proxied CNAME** pointing to that tunnel hostname.

Immediately [trace a fresh request](#requests) to production using `?probe=cutover-1`. Once the change reaches you, the app should log it and the old Ingress should see no matching request. Repeat the HTTPS, path and access tests. Watch tunnel traffic and application errors while the old Ingress and controller stay available. Roll back if the new route fails.

<a id="cleanup"></a>

## Roll back or finish the move

**To roll back**, restore the saved DNS records, TTLs and proxy settings. Send a fresh production request with `?probe=rollback-1`. Look for it in both the old Ingress access logs and the app logs, then verify the response and access controls. Keep the tunnel serving cached traffic until DNS changes propagate.

**After a successful move**, wait for old DNS caches to expire and traffic to drain. Once the rollback window closes, remove the migrated host from the Ingress rules and TLS configuration. Delete the Ingress only if it serves no other hostnames. Keep its controller if other Ingresses still use it.

When you’re done comparing hostnames, delete only the test route with `kubectl -n default delete httproute notes-test` and confirm its managed DNS record disappears. Keep the Gateway and production route. You own the production CNAME and must update or remove it yourself when retiring the tunnel.
