---
label: Post-quantum encryption
section: guides
position: 70
description: Block requests from browsers that didn’t use post-quantum encryption and check that your tunnel requires it.
---

# Post-quantum encryption

When you open your notes on your phone, the browser and Cloudflare agree on how to encrypt the connection. They can use post-quantum encryption if your browser supports it. **Cloudflare doesn’t currently let you reject a TLS handshake that uses only classical encryption.** A firewall rule can still stop the request before it reaches your app.

- [Add a firewall rule for visitors](#visitor-rule)
- [Follow a request through the tunnel](#request)
- [Choose a Gateway](#gateway)
- [Require a strict tunnel for a route](#route)
- [Check the running connectors](#connectors)

<a id="visitor-rule"></a>

## Add a firewall rule for visitors

Let’s go back to the [notes app on your laptop](/docs/kind/#publish). When you **read** a note, a [Cloudflare firewall rule](https://developers.cloudflare.com/changelog/post/2026-12-11-tls-client-key-exchange-group/) can keep the app from sending it back over a classical connection. What happens when you **save** a note? By the time Cloudflare checks the rule, your phone has already sent the text.

> [!WARNING]
> **Your browser may already have sent private data**
>
> Even if you require TLS 1.3, your browser can still use classical key exchange. Someone who records that traffic today might one day be able to read your new note, a password or a session cookie. Blocking the request at Cloudflare can’t undo that first trip from your phone.
>
> If those details must never travel over a classical connection, use a client that requires post-quantum encryption before sending them.

### What the rule allows

The rule checks how your browser and Cloudflare agreed on encryption keys.

- It accepts only [`X25519MLKEM768`](https://developers.cloudflare.com/ruleset-engine/rules-language/fields/reference/cf.tls_client_key_exchange_group/), which combines classical and post-quantum methods.
- It blocks every other result, including missing or unknown values.
- It covers all HTTP requests to the hostname, including API calls on any path.
- It doesn’t cover TCPRoute traffic.

### Create the rule

1. In the Cloudflare dashboard, select your zone and open [Security rules](https://developers.cloudflare.com/waf/custom-rules/create-dashboard/).
2. Choose **Create rule** → **Custom rules**. Give it a name like `Require post-quantum encryption for notes`.
3. Under **When incoming requests match**, choose **Edit expression**. Paste this expression and replace `notes.example.com` with your hostname in lowercase.

```text #notes-waf WAF expression for the notes hostname
(lower(http.host) eq "notes.example.com" and not cf.tls_client_key_exchange_group in {"X25519MLKEM768"})
```

Choose **Block**, then check where the rule sits before you select **Deploy**. If a **Skip** rule bypasses the remaining custom rules for this hostname, put your new rule above it.

### Try it safely

A quick test shows whether the rule works. Open a public page on that hostname without sending cookies or credentials, so a classical connection has no private details to expose.

- With a client using classical encryption alone, expect a block. Look for your rule’s name in **Security Events**.
- With a client using `X25519MLKEM768`, you should see the page as usual.

If you need to undo the change, disable the rule in **Security rules**.

A TLS scanner may still report a classical connection to `notes.example.com`. That’s because it tests its own handshake with Cloudflare. To see what your visitors used, look for `ClientTLSKeyExchangeGroup` in [Cloudflare’s HTTP request logs](https://developers.cloudflare.com/ssl/post-quantum-cryptography/pqc-cloudflare-products/) if you have access.

<a id="request"></a>

## Follow a request through the tunnel

Now imagine your phone opens `https://notes.example.com/notes` and the request passes the firewall. How does it get to your laptop if you never opened a port on your router?

1. **Cloudflare to your cluster.** By the time you tap the link, `cloudflared` in your cluster has already opened an [outbound connection](https://developers.cloudflare.com/tunnel/) to Cloudflare. Cloudflare sends your request back through that tunnel.
2. **Connector to your app.** The connector sends the request to the notes Service over plain HTTP on port `8080`. To encrypt this last connection and verify the app’s certificate, follow [Backends via HTTPS](/docs/backend-tls/).

Your notes come back through the same tunnel. A TLS scanner on the public Internet can’t see either of these connections.

### The tunnel starts out strict

**By default, `cloudflared` won’t open the tunnel unless it can use post-quantum key exchange.** That’s the connection between your cluster and Cloudflare. Your browser and your app each have their own settings.

```yaml #strict-tunnel Default Helm values
cloudflared:
  run:
    postQuantum: true
```

- **`true` (strict mode)** starts each connector with [`--post-quantum`](https://developers.cloudflare.com/tunnel/reference/run-parameters/#post-quantum). Each connector refuses to open a tunnel connection if only classical key exchange is available. If they all fail, Cloudflare can’t reach your app through that tunnel.
- **`false`** lets connectors try post-quantum encryption first and fall back to classical encryption. This applies to **every Gateway in the Helm release** unless you require strict mode on a specific Gateway.

In strict mode, the [chart’s version of `cloudflared`](/docs/helm/#cloudflared.run.postQuantum) requires post-quantum key exchange over both QUIC and HTTP/2. It also enables ML-DSA-44 certificate authentication (beta).

If you just switched to `true`, older pods may still allow fallback. [Check the running connectors](#connectors) before relying on strict mode.

<a id="gateway"></a>

## Choose a Gateway

Each Gateway gets one tunnel. To publish a blog through the same tunnel as your notes app, point both routes’ `parentRefs` at the `public` Gateway. They can even use [different domains](/docs/multiple-domains/).

For high availability, increase [cloudflared.replicas](/docs/helm/#cloudflared.replicas). Another connector can then keep serving the same tunnel if a pod fails.

### Keep notes strict while the blog allows fallback

You might want to allow fallback for the blog while you [troubleshoot a connection problem](/docs/operations/#post-quantum) and still keep notes strict. That takes two Gateways.

Let’s keep notes on `public`. Add this annotation to that Gateway’s metadata and to any other Gateway that must stay strict.

```yaml #strict-gateway Gateway public
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

Next, the blog needs its own path into the cluster. Give it a Gateway named `blog` with a `web` listener like the one in the [notes example](/docs/routing/#http-route). Leave the Gateway annotation unset there. In the blog HTTPRoute, use the following fields alongside your existing rules.

```yaml #blog-route Blog HTTPRoute in the same namespace
spec:
  parentRefs:
    - name: blog
      sectionName: web
  hostnames:
    - blog.example.com
```

Replace `blog.example.com` with an unused hostname in your zone.

DNS points each hostname at a single tunnel, and a request can match a path only once it reaches the connector. Keep each hostname on one Gateway except during a move. If your blog lives at `notes.example.com/blog`, give it a separate hostname before splitting the two apps across Gateways.

Changing `parentRefs` directly can interrupt requests. To [move an existing hostname between Gateways](/docs/operations/#move-hostname), keep both routes serving temporarily if both tunnels meet the app’s requirements.

### Turn fallback on, then back off

Before you change Helm values, check which other Gateways share this release. **Every Gateway without the strict annotation will allow fallback**, even if you only had the blog in mind.

1. Apply the Gateway changes.
2. Set `cloudflared.run.postQuantum` to `false` in your saved values and [upgrade the release](/docs/install/#oci-chart).
3. [Check the connectors](#connectors) for both Gateways.
4. When the blog no longer needs the exception, restore `true` and repeat the upgrade and checks.

<a id="route"></a>

## Require a strict tunnel for a route

Another team might run your Gateway. You can still insist on a strict tunnel for notes by putting the [same annotation](/docs/routing/#annotation-require-post-quantum) on your HTTPRoute or TCPRoute.

The controller checks each Gateway listed in `parentRefs` separately. The annotation won’t create a tunnel or change the settings for the Gateway or other routes.

```yaml #strict-route Notes HTTPRoute metadata
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

The route’s status tells you whether the Gateway meets your requirement. After you apply the updated route, look for `public` under `status.parents`.

```sh #notes-parent Read the route conditions
kubectl -n cf-gateway-demo get httproute notes -o yaml
```

If you see `Accepted=False`, the reason points to your next step.

- **`UnsupportedValue`** can mean the parent allows fallback. In that case, ask its owner to enable strict mode or point `parentRefs` at a strict Gateway. A connector negotiating post-quantum keys on its own won’t satisfy the requirement.
- **`Pending`** can mean the Gateway already requires strict mode while older connectors still allow fallback. Wait for the Deployment to update, old ReplicaSets to scale down and old pods to exit.

In either case, the controller won’t add the route’s backend or create DNS records for it through that parent. You’re looking for `Accepted=True` and `ResolvedRefs=True` for the current route generation.

<a id="connectors"></a>

## Check the running connectors

An accepted route can’t tell you which keys a live connection used. The controller checks the connectors it manages for this Gateway, and you can check the settings on each pod yourself.

The command below uses the Gateway’s unique ID to find its pods and `jq` to print each name and flag. Replace `cf-gateway` if you installed the controller in another namespace.

```sh #connector-mode Show only the pod name and strict mode flag
gateway_uid=$(kubectl -n cf-gateway-demo get gateway public -o jsonpath='{.metadata.uid}') &&
kubectl -n cf-gateway get pods -l "cf-gateway.dev/gateway-uid=${gateway_uid:?}" \
  -o json | jq -r '.items[] | .metadata.name as $pod |
    .spec.containers[] | select(.name == "cloudflared") |
    [$pod, (.args[] | select(. == "--post-quantum"))] | @tsv'
```

Here’s how to read the result.

- In strict mode, every pod name should have `--post-quantum` beside it.
- A name alone means the flag is absent.
- If you see no pods, double-check both namespaces and the Gateway name.

A change takes time to reach every pod, so [verify the rollout](/docs/operations/#connector-rollout-check) before relying on it. Wait for all of these.

- The expected replicas are ready.
- All old pods have disappeared.
- The Gateway reports `Programmed=True`.

If the new pods can’t connect, [check outbound access](/docs/operations/#post-quantum) before relaxing the requirement.
