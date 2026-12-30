---
label: Homelabs
section: guides
position: 10
description: Publish a Kubernetes app from behind NAT or CGNAT without opening inbound ports on your router.
---

# Run a homelab behind NAT or CGNAT

Did you leave the lights on? [Home Assistant](https://www.home-assistant.io/) is open-source home automation software that lets you control lights and other devices from one dashboard. Let’s open it in your phone’s browser while you’re away. We’ll assume Home Assistant already runs in your Kubernetes cluster and you can reach it over home Wi-Fi. Even behind carrier-grade NAT (CGNAT), you can give it an HTTPS address without a public IP or port forwarding.

Want to try the tunnel with a disposable app first? [Tunnel from your laptop](/docs/kind/) walks you through that and a test over cellular.

<a id="service"></a>

## Find your dashboard

You’ll need the address and port the connector can use inside the cluster. List the Services in your home cluster to find them.

```sh #dashboard-service Find the dashboard Service
kubectl get svc -A
```

Find the Service for Home Assistant and note its namespace, name, ClusterIP and HTTP Service port. For example, if `home-assistant` in `home` shows `80/TCP`, use port `80` in your route even if the container listens on a different port.

Follow [Home Assistant’s reverse proxy instructions](https://www.home-assistant.io/integrations/http) for `use_x_forwarded_for` and `trusted_proxies`. Limit trust to the proxies that connect directly to Home Assistant. Keep Home Assistant’s own sign-in enabled.

<a id="firewall"></a>

## Configure your firewall

`cf-gateway` creates a Cloudflare Tunnel for your Gateway. The `cloudflared` pods open connections from inside your network, so you can reject unsolicited inbound Internet traffic. Keep established return traffic, internal cluster traffic, DNS resolution and trusted admin access working.

Check both your firewall and any Kubernetes NetworkPolicy that limits egress. The controller and connectors need different connections.

- The controller needs HTTPS to the Cloudflare API at `api.cloudflare.com` on TCP port `443`.
- Allow outbound TCP and UDP on port `7844` from `cloudflared` to [Cloudflare’s tunnel endpoints](https://developers.cloudflare.com/tunnel/configuration/#firewall-rules).
- In the default strict post-quantum mode, connectors need HTTPS at startup to `api.cftunnel.com` on TCP port `443`.
- To verify Access tokens, connectors need HTTPS on TCP port `443` to [your team domain](/docs/access/#identifiers), `<team-name>.cloudflareaccess.com`.
- Inside the cluster, let the connectors in the Helm release namespace reach the dashboard’s ClusterIP on the Service port you found earlier.

If a connector can’t start, check that it can reach `api.cftunnel.com` before [changing the post-quantum setting](/docs/operations/#post-quantum). The Gateway’s HTTP listener on port `80` needs no inbound rule on your router.

<a id="access"></a>

## Protect your dashboard

> [!WARNING]
> **Public by default**
>
> **Anyone on the Internet can reach a published web app through Cloudflare by default.** Set up [Cloudflare Access](/docs/access/) and an Allow policy limited to your users *before* applying the HTTPRoute. Add `cf-gateway.dev/access` to the route so `cloudflared` also checks each request.

Follow [Install](/docs/install/#requirements) through the GatewayClass check. Skip the sample workloads. Choose an unused hostname such as `dashboard.example.com` in your configured zone, covered by your Cloudflare edge certificate.

Now [create an Access application](/docs/access/#application) for that exact hostname. Leave the path blank to cover the whole dashboard. Save [your team name and the application’s audience tag (AUD)](/docs/access/#identifiers) for the HTTPRoute.

<a id="publish"></a>

## Connect the dashboard

Before you create the Gateway, limit Gateway and route changes to trusted publishers. Check that no other hostname, route, public LoadBalancer or forwarded port exposes the same Service without Access.

You already have a dashboard, so you’ll only need the Gateway from the [HTTPRoute example](/docs/routing/#http-route) and the protected route from the Access guide.

1. Copy just the Gateway document from [notes.yaml](/examples/notes.yaml) into `dashboard-gateway.yaml`. Give it a new name such as `dashboard` and use your Service’s namespace.
2. Under `spec.listeners`, add `hostname: dashboard.example.com` to the `web` entry. Use your own exact hostname. Save the file and run `kubectl apply -f dashboard-gateway.yaml`.
3. Copy only the protected `guestbook` HTTPRoute from the [Access example](/docs/access/#routes). Set its name to `dashboard` and use the same namespace and hostname as the Gateway. Under `parentRefs`, set `name` to your Gateway’s name. Keep `sectionName: web`.
4. Under `backendRefs`, enter the Service name and port from your dashboard’s row. Replace the sample annotation value with your own `team-name/AUD`. Omit the public `status` route.

With the policy in place, save just the edited HTTPRoute as `dashboard-route.yaml` and run `kubectl apply -f dashboard-route.yaml`.

<a id="verify"></a>

## Try it away from home

Switch your phone to cellular and [test sign-in](/docs/access/#verify) at your dashboard’s HTTPS URL in a private tab. While signed out, you should see a login prompt or a denial. Sign in with an allowed account, then sign in to Home Assistant and check the lights.

If the dashboard opens while you’re signed out, [withdraw the route](/docs/access/#withdraw) immediately using your namespace and the HTTPRoute name `dashboard`. If you can’t get in after signing in, [check the Access settings](/docs/access/#troubleshooting).
