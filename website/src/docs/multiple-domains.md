---
label: Multiple domains
section: guides
position: 20
description: Route three domains to different Kubernetes Services through one Cloudflare Tunnel.
---

# Serve multiple domains through one tunnel

Say your shop already runs at `example.com` and now you’d like to bring your blog and docs online. You can reuse the shop’s Gateway and tunnel. Each domain gets its own HTTPRoute, so a visit to `example.net` reaches the blog and `example.org` opens the docs.

> [!WARNING]
> **Public by default**
>
> Each route below publishes every path on its domain. Anyone on the Internet can reach the site by default. For a private site, [configure Cloudflare Access](/docs/access/#application) for the whole hostname and add the [access annotation](/docs/routing/#annotation-access) to its route before you apply it.

<a id="services"></a>

## Check your Services

Start with the apps you already run. This example uses three HTTP Services in the `default` namespace. Substitute your namespace and Service names in the command.

```sh #domain-services Check the Service addresses and ports
kubectl -n default get svc shop blog docs
```

Look for a ClusterIP and a TCP port that serves HTTP in each row. Here all three Services use port `80`. If your blog uses `8080`, you’ll put that port in the blog route. Allow the `cloudflared` pods in the Helm release namespace to reach each address and port.

<a id="zones"></a>

## Give the controller access to your zones

Check that all three zones are active in the same Cloudflare account. Follow the [installation requirements](/docs/install/#requirements), including the Gateway API CRDs.

> [!NOTE]
> **One token for all zones**
>
> Give the same [API token](/docs/install/#credentials) **Cloudflare Tunnel Write** on the account and **DNS Write** on each zone you manage. A token limited to `example.com` can’t create DNS records for `example.net` or `example.org`.

Already serving a domain? Add the new entries to `cloudflare.zones` in your current values file, keeping your other zones and settings. For a fresh install, save the following as `values-private.yaml` in place of the single-zone example. Replace the account ID, domain names and zone IDs with your own.

```yaml #domain-values values-private.yaml
cloudflare:
  accountId: "YOUR_ACCOUNT_ID"
  existingSecret:
    name: cloudflare-credentials
    key: api-token
  zones:
    example.com: "YOUR_COM_ZONE_ID"
    example.net: "YOUR_NET_ZONE_ID"
    example.org: "YOUR_ORG_ZONE_ID"
```

Run the [Helm install or upgrade command](/docs/install/#oci-chart) with your values file. If you replaced the token in an existing Secret, [restart the controller](/docs/operations/#rotate-the-cloudflare-api-token) to load it.

<a id="routes"></a>

## Choose a Gateway and attach the routes

All three domains will point to the same tunnel through separate proxied CNAMEs. Check that Cloudflare edge certificates cover each domain. Resolve conflicting A, AAAA or CNAME records before publishing. If a name already serves traffic through Ingress, [plan the DNS switch](/docs/migration/#cutover) first.

Save the manifest below as `sites.yaml`. The new Gateway’s `web` listener omits `hostname` so each route can choose its own domain.

**Using an existing Gateway?** Check that its HTTP listener accepts each new hostname and allows routes from your namespace. Omit the Gateway document and any routes you already have. For example, if the shop is online, keep only the blog and docs routes. In each `parentRefs` entry, replace `sites` and `web` with your Gateway and listener names.

Use your own domains under `hostnames`. Set each `metadata.namespace` to the namespace you checked earlier and enter the matching Service name and port under `backendRefs`. This example keeps the Gateway, routes and Services together. For separate namespaces, [check listener permissions](#teams) before applying.

```yaml #domain-routes sites.yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: sites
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
  name: shop
  namespace: default
spec:
  parentRefs:
    - name: sites
      sectionName: web
  hostnames:
    - example.com
  rules:
    - backendRefs:
        - name: shop
          port: 80
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: blog
  namespace: default
spec:
  parentRefs:
    - name: sites
      sectionName: web
  hostnames:
    - example.net
  rules:
    - backendRefs:
        - name: blog
          port: 80
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: docs
  namespace: default
spec:
  parentRefs:
    - name: sites
      sectionName: web
  hostnames:
    - example.org
  rules:
    - backendRefs:
        - name: docs
          port: 80
```

<a id="verify"></a>

## Visit each site

Run `kubectl apply -f sites.yaml`. While the DNS records and tunnel update, check the Gateway and routes. Substitute your namespace, Gateway and route names if they differ.

```sh
kubectl -n default describe gateway sites
kubectl -n default describe httproute shop blog docs
```

Look for `Accepted=True` and `Programmed=True` on the Gateway and `Accepted=True` and `ResolvedRefs=True` on each route’s Gateway parent.

Now visit each domain over HTTPS. You should see the shop at `example.com`, the blog at `example.net` and the docs at `example.org`. For private sites, [test sign-in](/docs/access/#verify) as well. If one domain fails, [check its route conditions and the Gateway events](/docs/operations/#troubleshooting).

If you retire one site later, remove only its HTTPRoute. Deleting the shared Gateway removes the tunnel and managed DNS records for all three domains. Use separate Gateways if you need to retire each tunnel independently.

<a id="teams"></a>

## Give each team its own domain

By default, any HTTPRoute in the Gateway’s namespace can attach to `web`. That means someone who can publish a blog route there can also publish one for the shop.

To give each team its own namespace and domain, replace the shared listener with one HTTP listener per domain. Give each listener a distinct name and set its `hostname` to the exact domain.

On each listener, set `allowedRoutes.namespaces.from` to `Selector`. Under `allowedRoutes.namespaces.selector.matchLabels`, use a label such as `kubernetes.io/metadata.name: blog-team` to select only that team’s namespace.

Reserve Gateway edits and namespace writes, including creation and label changes, for trusted administrators. A team that can assign itself another team’s label could publish on that team’s domain. Restrict route writes in each namespace to its trusted publishers.

In each HTTPRoute’s `parentRefs` entry, specify the Gateway’s `namespace` and the listener’s `sectionName`. Keep the route with its Service so it can [refer to the backend by name](/docs/routing/#reach-service).
