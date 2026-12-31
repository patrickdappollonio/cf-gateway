---
label: Post-quantum encryption
section: guides
position: 70
description: Block requests from browsers that didn’t use post-quantum encryption and check that your tunnel requires it.
---

# Post-quantum encryption

Your browser can use post-quantum encryption when it connects to Cloudflare, but it depends on what your browser supports. **Cloudflare doesn’t currently offer a setting to reject the TLS handshake if the browser connects without it.** You can still use a firewall rule to stop the request before it reaches your app.

- [Add a firewall rule for visitors](#visitor-rule)
- [Follow a request through the tunnel](#request)
- [Choose a Gateway](#gateway)
- [Require a strict tunnel for a route](#route)
- [Check the running connectors](#connectors)

<a id="visitor-rule"></a>

## Add a firewall rule for visitors

Let’s say you open the [notes app on your laptop](/docs/kind/#publish) from your phone. You want the app to send your notes only if your browser used post-quantum encryption. A [Cloudflare firewall rule](https://developers.cloudflare.com/changelog/post/2026-12-11-tls-client-key-exchange-group/) can block the request after your browser connects, before it reaches the app.

> [!WARNING]
> **Your browser may already have sent private data**
>
> Even with TLS 1.3 as the minimum, your browser can connect using only traditional (classical) encryption. Blocking the request can’t protect a session cookie, password or new note your browser already sent. Someone who recorded the connection might be able to read it later.
>
> If those details must never travel over a classical connection, use a client that requires post-quantum encryption before sending them.

The rule below checks how the browser and Cloudflare agreed on encryption keys. It accepts only [`X25519MLKEM768`](https://developers.cloudflare.com/ruleset-engine/rules-language/fields/reference/cf.tls_client_key_exchange_group/), which combines classical and post-quantum methods. The rule blocks every other result, including missing or unknown values. It covers all HTTP requests to the hostname, including API calls on any path. It doesn’t cover TCPRoute traffic.

1. In the Cloudflare dashboard, select your zone and open [Security rules](https://developers.cloudflare.com/waf/custom-rules/create-dashboard/).
2. Choose **Create rule** → **Custom rules**. Give it a name like `Require post-quantum encryption for notes`.
3. Under **When incoming requests match**, choose **Edit expression**. Paste this expression and replace `notes.example.com` with your hostname in lowercase.

```text #notes-waf WAF expression for the notes hostname
(lower(http.host) eq "notes.example.com" and not cf.tls_client_key_exchange_group in {"X25519MLKEM768"})
```

Choose **Block**. Place the rule before any **Skip** rule that could skip the remaining custom rules for this hostname. Select **Deploy**.

Try opening a public page on that hostname without sending cookies or credentials.

- With a client using classical encryption alone, expect a block. Look for your rule’s name in **Security Events**.
- With a client using `X25519MLKEM768`, you should see the page as usual.

To undo the change, disable the rule in **Security rules**.

A TLS scanner may still report a classical connection to `notes.example.com`. It tests its own handshake with Cloudflare. To see what your visitors used, look for `ClientTLSKeyExchangeGroup` in [Cloudflare’s HTTP request logs](https://developers.cloudflare.com/ssl/post-quantum-cryptography/pqc-cloudflare-products/) if you have access.

<a id="request"></a>

## Follow a request through the tunnel

Now open `https://notes.example.com/notes` on your phone. Once your request passes the firewall, it has two more connections to cross. A TLS scanner outside your cluster can’t see either one.

1. **Cloudflare to your cluster.** Cloudflare sends the request through the tunnel. The connector (`cloudflared`) in your cluster has already opened this [outbound connection](https://developers.cloudflare.com/tunnel/) to Cloudflare.
2. **Connector to your app.** The connector sends the request to the notes Service over plain HTTP on port `8080`. To encrypt this last connection and verify the app’s certificate, follow [Backends via HTTPS](/docs/backend-tls/).

Your notes come back through the same tunnel. **By default, the tunnel requires post-quantum encryption.** This setting affects only the connection between `cloudflared` and Cloudflare.

```yaml #strict-tunnel Default Helm values
cloudflared:
  run:
    postQuantum: true
```

- **`true` (strict mode)** starts each connector with [`--post-quantum`](https://developers.cloudflare.com/tunnel/reference/run-parameters/#post-quantum). Each connector refuses to open a tunnel connection if only classical key exchange is available. If they all fail, Cloudflare can’t reach your app through that tunnel.
- **`false`** means connectors still try post-quantum encryption first, but they can fall back to classical encryption. This applies to **every Gateway in the Helm release** unless you require strict mode on a specific Gateway.

In strict mode, the [chart’s version of `cloudflared`](/docs/helm/#cloudflared.run.postQuantum) requires post-quantum key exchange over both QUIC and HTTP/2 and enables ML-DSA-44 certificate authentication (beta).

If you just switched to `true`, older pods may still allow fallback. [Check the running connectors](#connectors) before relying on strict mode.

<a id="gateway"></a>

## Choose a Gateway

You can publish a blog through the same tunnel as your notes app. Each Gateway gets one tunnel. To share it, point both routes’ `parentRefs` at the `public` Gateway. They can even use [different domains](/docs/multiple-domains/). For high availability, increase [cloudflared.replicas](/docs/helm/#cloudflared.replicas) so another connector can keep serving the same tunnel if a pod fails.

To allow fallback for the blog while you [troubleshoot a connection problem](/docs/operations/#post-quantum) and keep notes strict, you’ll need two Gateways.

Before allowing fallback, keep notes on `public` and add this to the existing Gateway’s metadata. Do the same for any other Gateway that must stay strict.

```yaml #strict-gateway Gateway public
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

Give the blog its own Gateway named `blog` with a `web` listener like the one in the [notes example](/docs/routing/#http-route). Leave the Gateway annotation unset there. In the blog HTTPRoute, use the following fields alongside your existing rules.

```yaml #blog-route Blog HTTPRoute in the same namespace
spec:
  parentRefs:
    - name: blog
      sectionName: web
  hostnames:
    - blog.example.com
```

Replace `blog.example.com` with an unused hostname in your zone. Keep each hostname on one Gateway except during a move. DNS points the hostname at a single tunnel. Only once a request reaches the connector can it match a path. If your blog lives at `notes.example.com/blog`, give it a separate hostname before splitting the two apps across Gateways.

Changing `parentRefs` directly can interrupt requests. To [move an existing hostname between Gateways](/docs/operations/#move-hostname), keep both routes serving temporarily if both tunnels meet the app’s requirements.

Once you’ve applied the Gateway changes, set `cloudflared.run.postQuantum` to `false` in your saved values and [upgrade the release](/docs/install/#oci-chart). [Check the connectors](#connectors) for both Gateways. When the blog no longer needs the exception, restore `true` and repeat the upgrade and checks.

<a id="route"></a>

## Require a strict tunnel for a route

If another team runs your Gateway, you can still require a strict tunnel for notes. Put the [same annotation](/docs/routing/#annotation-require-post-quantum) on your HTTPRoute or TCPRoute. The controller checks each Gateway listed in `parentRefs` separately. The annotation won’t create a tunnel or change the settings for the Gateway or other routes.

```yaml #strict-route Notes HTTPRoute metadata
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

After you apply the updated route, look for `public` under `status.parents`.

```sh #notes-parent Read the route conditions
kubectl -n cf-gateway-demo get httproute notes -o yaml
```

If you see `Accepted=False`, look at the reason.

- **`UnsupportedValue`** — If the parent allows fallback, ask its owner to enable strict mode or point `parentRefs` at a strict Gateway. A connector negotiating post-quantum keys on its own won’t satisfy the requirement.
- **`Pending`** — The Gateway may already require strict mode while older connectors still allow fallback. Wait for the Deployment to update, old ReplicaSets to scale down and old pods to exit.

In either case, the controller won’t add the route’s backend or create DNS records for it through that parent. Look for `Accepted=True` and `ResolvedRefs=True` for the current route generation.

<a id="connectors"></a>

## Check the running connectors

The controller checks the connectors it manages for this Gateway. An accepted route can’t tell you which keys a live connection used. To check the settings on each pod, use the Gateway’s unique ID to find its pods and `jq` to print each name and flag. Replace `cf-gateway` if you installed the controller in another namespace.

```sh #connector-mode Show only the pod name and strict mode flag
gateway_uid=$(kubectl -n cf-gateway-demo get gateway public -o jsonpath='{.metadata.uid}') &&
kubectl -n cf-gateway get pods -l "cf-gateway.dev/gateway-uid=${gateway_uid:?}" \
  -o json | jq -r '.items[] | .metadata.name as $pod |
    .spec.containers[] | select(.name == "cloudflared") |
    [$pod, (.args[] | select(. == "--post-quantum"))] | @tsv'
```

In strict mode, every pod name should have `--post-quantum` beside it. A name alone means the flag is absent. If you see no pods, double-check both namespaces and the Gateway name.

[Verify the rollout](/docs/operations/#connector-rollout-check) before relying on a change. Wait for the expected replicas to be ready, all old pods to disappear and the Gateway to report `Programmed=True`. If the new pods can’t connect, [check outbound access](/docs/operations/#post-quantum) before relaxing the requirement.
