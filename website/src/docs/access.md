---
label: Cloudflare Access
section: guides
position: 50
description: Protect a guestbook with Cloudflare Access while keeping a status page public on the same Gateway.
---

# Protect an HTTPRoute with Cloudflare Access

Your status page is for everyone. Your guestbook is for invited visitors. Both sites can share a Gateway. We’ll give each one its own hostname and ask Cloudflare Access to check who’s visiting the guestbook.

- [Access application](#application)
- [Team and audience](#identifiers)
- [HTTPRoutes](#routes)
- [Test sign-in](#verify)
- [Withdraw the guestbook](#withdraw)
- [Troubleshooting](#troubleshooting)

<a id="application"></a>

## Set the policy before publishing

**A tunnel alone leaves the guestbook open to the Internet.** We’ll set up a [self-hosted application](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/) in Access first. Then we’ll tell `cloudflared` to check the visitor’s Access token on every guestbook request.

If you’re new to `cf-gateway`, follow [Install](/docs/install/#requirements) through the GatewayClass check. Skip the sample notes app. You can use your own HTTP Services here.

Choose a dedicated hostname for the guestbook and a second one for the public status page. Both should be unused, covered by your Cloudflare edge certificate and in a zone listed in `cloudflare.zones`. Replace `example.com` throughout with your domain.

Go to **Zero Trust → Access controls → Applications → Create new application**. Choose **Self-hosted and private → Public DNS**. Cloudflare’s illustration shows **All authenticated users**. For your first test, you’ll limit the guestbook to your own email address.

![Cloudflare Access application types with Self-hosted and private selected and Public DNS highlighted](/assets/cloudflare/access-type.png)

Click **Continue with Self-hosted and private**.

1. Under **Destinations**, enter `guestbook` for **Subdomain** and select `example.com` for **Domain**. Leave **Path** blank to cover all of `guestbook.example.com`. Keep `status.example.com` outside this application.
2. Under **Access policies**, click **Create new policy**. In **Include**, set **Selector** to **Emails**. Enter your exact sign-in address, such as `alex@example.com`, and press Enter to add it.
3. Set **Policy Name** to `Guestbook visitors` and **Action** to **Allow**. Click **Save policy**. Check that the preview lists only this policy. Remove any unintended Allow or Bypass policies from this application.
4. Under **Identity**, check that the user can sign in with an available login method. Under **Details**, set **Name** to `Guestbook` and click **Create**.

You manage the application and its policies in Access. `cf-gateway` manages the tunnel and DNS, so its API token needs no additional Access permissions.

<a id="identifiers"></a>

## Find the team name and audience tag

Now you’ll need two values for the guestbook route. Together they let `cloudflared` check that the token came from your team and belongs to this application.

Team name
: Under **Zero Trust → Settings**, find [Team domain](https://developers.cloudflare.com/cloudflare-one/faq/getting-started-faq/). For `home-lab.cloudflareaccess.com`, use only `home-lab`.
Application audience (AUD)
: Return to **Access controls → Applications**, click the application name (`Guestbook`), then open **Additional settings → AUD tag**. Copy the [Application Audience (AUD) Tag](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/#get-your-aud-tag). The application ID is a separate identifier.

<a id="routes"></a>

## Publish the two HTTPRoutes

The YAML below connects two existing HTTP Services to the `public` Gateway. It assumes `guestbook` listens on Service port `80` and `status` on `8080`. Run `kubectl get svc -A` to find the names, namespaces and ports for your apps.

In this example the routes can find the Gateway and Services by name because all of them share a namespace. If your apps already share one, use it in place of `cf-gateway-demo` throughout.

Need a Gateway? Open [notes.yaml](/examples/notes.yaml) from the [HTTPRoute example](/docs/routing/#http-route). If you need to create `cf-gateway-demo`, apply the `kind: Namespace` document first. Then copy just the `kind: Gateway` document, set its namespace and apply it. Applying the whole file would also publish the notes app.

Save the routes as `access-routes.yaml`. If you only want to protect one app, keep just the first document and skip the public status page test.

{{access-routes}}

Before you apply the file, make these changes for your apps.

- Set each route’s `metadata.namespace` and replace the Service name and numeric Service port under `backendRefs`. For example, if your Service is `guestbook-web` on port `3000`, use those values in the first route. You can keep `guestbook` as the route name.
- If you’re reusing a different Gateway, set `parentRefs.name` and `sectionName` to the Gateway and listener that accept your hostnames.
- Replace each hostname. The protected one must match the Access application’s destination exactly.
- In the [access annotation](/docs/routing/#annotation-access), replace `home-lab` and the sample AUD with [your two values](#identifiers). Keep the slash between the team name (a lowercase DNS label) and the 64-character lowercase hexadecimal AUD.

When someone opens the guestbook, the matching rule tells `cloudflared` to [check the token](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/origin-parameters/#access). A visit to the status page matches a different rule, so the connector skips that check.

Keep the guestbook on its own hostname. In `cloudflared` 2026.12.2, [path normalization](https://developers.cloudflare.com/tunnel/reference/run-parameters/#disable-path-normalization) is disabled by default. When enabled, it affects [rule matching across the tunnel](https://github.com/cloudflare/cloudflared/blob/2026.12.2/ingress/ingress.go#L48) if any rule requires Access, including matches for public routes. Don’t rely on path matching alone to protect an app.

Check for other ways into the guestbook. An overlapping route, another hostname, a public LoadBalancer or a forwarded port could bypass validation. Restrict direct access to the Service and limit route changes to trusted publishers.

Once the policy is in place and you’ve restricted direct access, run `kubectl apply -f access-routes.yaml`.

<a id="verify"></a>

## Test sign-in

First [check the Gateway and route conditions](/docs/operations/#troubleshooting) using your route names in place of `notes`. Look for `Programmed=True` on the Gateway and `Accepted=True` and `ResolvedRefs=True` on each route. Then try the sites in your browser to see who can get in.

1. After DNS and tunnel updates propagate, open `https://guestbook.example.com` in a private browser window while signed out. Expect the Access login page or a denial. You should see no guestbook entries.
2. Sign in with an allowed account. You should reach the guestbook. An account outside the policy should be denied.
3. Open `https://status.example.com` in a fresh signed-out session. The status page should load without an Access prompt.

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
