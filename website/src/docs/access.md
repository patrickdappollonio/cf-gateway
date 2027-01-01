---
label: Cloudflare Access
section: guides
position: 50
description: Create a self-hosted Cloudflare Access application, choose who can sign in and add the team name and audience tag to your HTTPRoute.
---

# Protect an HTTPRoute with Cloudflare Access

Cloudflare Access checks who can visit your site. The `cf-gateway.dev/access` annotation tells `cloudflared` to check each request for a valid token from your Access application. You’ll set up both for `guestbook.example.com`. Substitute your own hostname throughout.

- [Access application](#application)
- [Team and audience](#identifiers)
- [Annotate your HTTPRoute](#routes)
- [Example routes](#example-routes)
- [Test sign-in](#verify)
- [Withdraw the guestbook](#withdraw)
- [Troubleshooting](#troubleshooting)

<a id="application"></a>

## Create a Cloudflare Access application

**Set up Access before publishing a private site.** A tunnel alone leaves the guestbook open to the Internet. If your route is already public and can’t stay public during setup, [take it offline](#withdraw) first.

If you’re new to `cf-gateway`, follow [Install](/docs/install/#requirements) through the GatewayClass check. Skip the sample notes app. You can use your own HTTP Services here.

Choose a dedicated hostname covered by your Cloudflare edge certificate in a zone listed in `cloudflare.zones`. If you already have an HTTPRoute, use the hostname from `spec.hostnames`.

In the [Cloudflare dashboard](https://dash.cloudflare.com/), select the account that owns your domain. Go to **Zero Trust → Access controls → Applications → Create new application**. Choose **Self-hosted and private → Public DNS**. This [application type](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/) lets visitors sign in through a browser.

![Cloudflare Access application types with Self-hosted and private selected and Public DNS highlighted](/assets/cloudflare/access-type.png)

Click **Continue with Self-hosted and private**.

1. Under **Destinations**, add a public hostname. Enter `guestbook` for **Subdomain** and select `example.com` for **Domain**. Leave **Path** blank to cover all of `guestbook.example.com`.
2. Under **Access policies**, click **Create new policy**. In **Include**, set **Selector** to **Emails**. Enter your exact sign-in address, such as `alex@example.com`, and press Enter to add it.
3. Set **Policy Name** to `Guestbook visitors` and **Action** to **Allow**. Click **Save policy**. For this first test, check that the only policy attached to the application allows just your email address. **All authenticated users** would let anyone who can sign in visit the guestbook.
4. Under **Identity**, check that the user can sign in with an available login method. Under **Details**, set **Name** to `Guestbook` and click **Create**.

You manage the application and its policies in Access. `cf-gateway` manages the tunnel and DNS, so its API token needs no additional Access permissions.

<a id="identifiers"></a>

## Find the team name and audience tag

Copy these two values from the same Cloudflare account.

Team name (`your-team`)
: Under **Zero Trust → Settings**, find [Team domain](https://developers.cloudflare.com/cloudflare-one/faq/getting-started-faq/). For `home-lab.cloudflareaccess.com`, use only `home-lab`.
Application audience (`your-aud`)
: Return to **Access controls → Applications**, click the application name (`Guestbook`), then open **Additional settings → AUD tag**. Copy the [Application Audience (AUD) Tag](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/#get-your-aud-tag). The application ID is a separate identifier.

<a id="routes"></a>

## Annotate your HTTPRoute

Add the [access annotation](/docs/routing/#annotation-access) to the protected HTTPRoute. If it already has an `annotations` block, add just the last line to that block.

```yaml #access-annotation HTTPRoute annotation
metadata:
  annotations:
    cf-gateway.dev/access: "your-team/your-aud"
```

Replace `your-team` with the team name (a lowercase DNS label) and `your-aud` with the application’s 64 lowercase hexadecimal characters. Keep the slash between them. The annotation applies to every rule on this HTTPRoute. Put public sites on separate routes with their own hostnames.

Check that the protected hostname matches the Access destination exactly. Restrict direct access to the Service and limit route changes to trusted publishers. Check for other routes, public LoadBalancers or forwarded ports that could let visitors reach the Service without signing in.

If you already have a route, run `kubectl apply -f route.yaml` with your manifest’s filename and [test sign-in](#verify).

<a id="example-routes"></a>

## Example routes for a private guestbook and a public status page

The YAML below connects two existing HTTP Services to the `public` Gateway. It assumes `guestbook` listens on Service port `80` and `status` on `8080`. Run `kubectl get svc -A` to find the names, namespaces and ports for your apps.

In this example the routes can find the Gateway and Services by name because all of them share a namespace. If your apps already share one, use it in place of `cf-gateway-demo` throughout.

Need a Gateway? Open [notes.yaml](/examples/notes.yaml) from the [HTTPRoute example](/docs/routing/#http-route). If you need to create `cf-gateway-demo`, apply the `kind: Namespace` document first. Then copy just the `kind: Gateway` document, set its namespace and apply it. Applying the whole file would also publish the notes app.

Save the routes as `access-routes.yaml`. If you only want to protect one app, keep just the first document and skip the public status page test.

{{access-routes}}

Before you apply the file, make these changes for your apps.

- Set each route’s `metadata.namespace` and replace the Service name and numeric Service port under `backendRefs`. For example, if your Service is `guestbook-web` on port `3000`, use those values in the first route. You can keep `guestbook` as the route name.
- If you’re reusing a different Gateway, set `parentRefs.name` and `sectionName` to the Gateway and listener that accept your hostnames.
- Replace each hostname. The protected one must match the Access application’s destination exactly.
- Replace `home-lab` and the sample AUD with [your two values](#identifiers).

When someone opens the guestbook, the matching rule tells `cloudflared` to [check the token](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/origin-parameters/#access). A visit to the status page matches a different rule, so the connector skips that check.

Keep the guestbook on its own hostname. In `cloudflared` 2026.12.2, [path normalization](https://developers.cloudflare.com/tunnel/reference/run-parameters/#disable-path-normalization) is disabled by default. When enabled, it affects [rule matching across the tunnel](https://github.com/cloudflare/cloudflared/blob/2026.12.2/ingress/ingress.go#L48) if any rule requires Access, including matches for public routes. Don’t rely on path matching alone to protect an app.

Once the policy is in place and you’ve restricted direct access, run `kubectl apply -f access-routes.yaml`.

<a id="verify"></a>

## Test sign-in

First [check the Gateway and route conditions](/docs/operations/#troubleshooting) using your route names in place of `notes`. Look for `Programmed=True` on the Gateway and `Accepted=True` and `ResolvedRefs=True` on each route. Then try the sites in your browser to see who can get in.

1. After DNS and tunnel updates propagate, open `https://guestbook.example.com` in a private browser window while signed out. Expect the Access login page or a denial. You should see no guestbook entries.
2. Sign in with an allowed account. You should reach the guestbook. An account outside the policy should be denied.
3. If you published the public status page, open `https://status.example.com` in a fresh signed-out session. It should load without an Access prompt.

If the guestbook opens while you’re signed out, take the route offline immediately.

<a id="withdraw"></a>

## Withdraw the guestbook

To take down just the guestbook, delete its HTTPRoute. Substitute the namespace and route name you used in `metadata`. This leaves the Service running and the shared Gateway available to the status page.

```sh #withdraw-guestbook Remove the protected route
kubectl -n cf-gateway-demo delete httproute guestbook
```

Keep the Access policy in place while the change propagates. Check that the managed DNS record disappears and that you can no longer reach the guestbook through the tunnel, even when signed in. Check any other routes to the Service too.

<a id="troubleshooting"></a>

## Troubleshooting

- **The guestbook loads while signed out.** [Withdraw the exposed route](#withdraw). Check the hostname, application coverage, Bypass policies and alternate routes before publishing again.
- **Access denies a user at sign-in.** Check the identity used to sign in against the application’s Allow policy.
- **The connector returns 403.** `cloudflared` 2026.12.2 can return 403 when the Access JWT is missing. Check that the application covers the hostname and path and that the request carries the `Cf-Access-Jwt-Assertion` header.
- **Sign-in succeeds but the connector returns 502.** Compare the team name and audience in the annotation with the values in Access. Make sure the connector can [reach your team domain over HTTPS](/docs/homelabs/#firewall). If `cloudflared` reports a 404 while fetching verification keys, compare the full team name with the hostname on the Access sign-in page. For example, `home-lab.cloudflareaccess.com` needs `home-lab`, including the hyphen. An invalid token can also cause a 502. Recreating an application changes its AUD.
- **The hostname fails to resolve or the route is rejected.** Check the annotation format and inspect [Gateway and HTTPRoute conditions](/docs/operations/#troubleshooting).
