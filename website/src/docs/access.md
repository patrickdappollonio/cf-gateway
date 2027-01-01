---
label: Cloudflare Access
section: guides
position: 50
description: Create a self-hosted Cloudflare Access application, choose who can sign in and add the team name and audience tag to your HTTPRoute.
---

# Protect an HTTPRoute with Cloudflare Access

Want to share a site with just your team? Cloudflare Access asks visitors to sign in, and you decide who gets in. You’ll also add one line to your HTTPRoute so `cloudflared` checks that visitors signed in to the right application.

- [Access application](#application)
- [Team and audience](#identifiers)
- [Annotate your HTTPRoute](#routes)
- [Example routes](#example-routes)
- [Test sign-in](#verify)
- [Take the guestbook offline](#withdraw)
- [Troubleshooting](#troubleshooting)

**Already have an HTTPRoute?** Use your own hostname wherever you see `guestbook.example.com`. Once you’ve added the annotation and applied your route, skip the example routes and [test sign-in](#verify).

<a id="application"></a>

## Create a Cloudflare Access application

**Set up Access before publishing a private site.** A tunnel on its own lets anyone visit. If your site is already public and you need to keep it private during setup, [take it offline](#withdraw) first.

If you’re new to `cf-gateway`, follow [Install](/docs/install/#requirements) through the GatewayClass check. You can skip the sample notes app.

### Choose the site to protect

Give your private site its own hostname, like `guestbook.example.com`. Protecting just one path on a public site can leave other paths open. If you already have a route, you’ll find its hostname under `spec.hostnames`.

In Cloudflare, select your domain and open **SSL/TLS → Edge Certificates**. Check that an [active certificate](https://developers.cloudflare.com/ssl/edge-certificates/) covers your hostname. In your `cf-gateway` settings, look for the domain (`example.com` in this guide) under `cloudflare.zones`.

In the [Cloudflare dashboard](https://dash.cloudflare.com/), select the account that owns your domain. Go to **Zero Trust → Access controls → Applications** and click **Create new application**.

The screenshots use sample values, so follow along with your own account and domain.

![Create new application button above the list of applications in the Home Lab account](/assets/cloudflare/access-create.png)

Choose **Self-hosted and private → Public DNS**. The [public hostname](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/self-hosted-public-app/) lets people reach the sign-in page from their browser. **All authenticated users** is just Cloudflare’s example. You’ll choose who gets in next.

![Public DNS selected under Self-hosted and private in the Add an application dialog](/assets/cloudflare/access-type.png)

Click **Continue with Self-hosted and private**. Under **Destinations → Public hostnames**, enter `guestbook` for **Subdomain** and select `example.com` for **Domain**. Leave **Path** blank to protect the whole site.

![Public hostname set to guestbook.example.com with the Path field left blank](/assets/cloudflare/access-destinations.png)

### Choose who can sign in

Under **Access policies**, click **Create new policy**. In **Include**, choose **one** of these rules. If you add both, visitors can get in by matching either one.

**Just you or a few guests.** Set **Selector** to **Emails**. Type your own sign-in address, such as `patrick@example.com`, and press Enter. To invite friends, add each address to that same rule, pressing Enter after each one. Anyone on the list can sign in. Choose **Emails ending in** only if you want to allow a whole domain.

![Guestbook visitors policy with patrick@example.com in the Emails rule and Allow selected](/assets/cloudflare/access-policy.png)

If your guests don’t have a login they can use, Cloudflare can [email them a one-time PIN](https://developers.cloudflare.com/cloudflare-one/integrations/identity-providers/one-time-pin/). To add that option, go to **Zero Trust → Integrations → Identity providers → Add new identity provider → One-time PIN**.

**Everyone in your Cloudflare account.** Choose **Cloudflare Account Member** instead and select your account. Anyone who signs in through Cloudflare and belongs to that account can visit. Having a Cloudflare login alone won’t get someone in.

![Cloudflare Account Member rule with the Home Lab account selected](/assets/cloudflare/access-account-member.png)

If you don’t see **Cloudflare Account Member**, [add Cloudflare as a login method](https://developers.cloudflare.com/cloudflare-one/integrations/identity-providers/cloudflare/). Go to **Zero Trust → Integrations → Identity providers → Add new identity provider**, choose **Cloudflare** and click **Save**. Then return to the policy.

### Save the policy and application

1. Set **Policy Name** to `Guestbook visitors` and **Action** to **Allow**. Click **Save policy**.
2. Back in the application, check that the policy you just created is the only one attached. Another Allow or Bypass policy could let more people in.
3. Under **Identity**, check the login methods for this application. Enable **One-time PIN** if your guests will sign in by email. For the account member rule, enable **Cloudflare**.
4. Under **Details**, set **Name** to `Guestbook` and click **Create**.

You manage who can sign in through Access. Your existing `cf-gateway` API token needs no new permissions.

<a id="identifiers"></a>

## Find the team name and audience tag

You’ll need two values from the same Cloudflare account. The first identifies your team and the second identifies the application you just created.

### Team name

Go to **Zero Trust → Settings** and find [Team domain](https://developers.cloudflare.com/cloudflare-one/faq/getting-started-faq/). Copy the name above **Full domain**. For `home-lab.cloudflareaccess.com`, use just `home-lab`.

![Team name home-lab above the full domain home-lab.cloudflareaccess.com](/assets/cloudflare/access-team-domain.png)

### Application audience tag

Return to **Access controls → Applications** and click the application name (`Guestbook`). Open **Additional settings → AUD tag**.

Under [Application Audience (AUD) Tag](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/authorization-cookie/validating-json/#get-your-aud-tag), click the copy icon beside **Token**. The application ID is a different value.

![Guestbook’s AUD tag under Additional settings, with the copy icon to the right of the Token value](/assets/cloudflare/access-aud.png)

<a id="routes"></a>

## Annotate your HTTPRoute

Add the [access annotation](/docs/routing/#annotation-access) to the protected HTTPRoute. If it already has an `annotations` block, add just the last line to that block.

```yaml #access-annotation HTTPRoute annotation
metadata:
  annotations:
    cf-gateway.dev/access: "your-team/your-aud"
```

Replace `your-team` with your team name, such as `home-lab`. Replace `your-aud` with all 64 characters you copied (digits and lowercase letters `a` through `f`). Keep the slash between them.

Check that the hostname on your route matches the one you entered in Access. The annotation covers every rule on this HTTPRoute, so put any public site on a separate route with its own hostname.

Make sure visitors can’t reach the Service another way, such as through a second route, a public LoadBalancer or a forwarded port. Only let people you trust edit routes.

**Already have an HTTPRoute?** Save your change, run `kubectl apply -f route.yaml` using your own filename, then [test sign-in](#verify).

<a id="example-routes"></a>

## Example routes for a private guestbook and a public status page

If you’re starting from scratch, you can use the first route below for your private site. The second route is optional. It shows how a public status page can share the same Gateway.

Run `kubectl get svc -A` to find your apps’ Service names, namespaces and ports. This example uses two existing Services, `guestbook` on port `80` and `status` on port `8080`. Both share a namespace with the routes and the `public` Gateway. Use that namespace in place of `cf-gateway-demo`.

Need a Gateway? Open [notes.yaml](/examples/notes.yaml) from the [HTTPRoute example](/docs/routing/#http-route). If you need to create `cf-gateway-demo`, apply the `kind: Namespace` document first. Then copy just the `kind: Gateway` document, set its namespace and apply it. Applying the whole file would also publish the notes app.

Save the routes as `access-routes.yaml`. If you only want to protect one app, keep just the first document and skip the public status page test.

{{access-routes}}

Before you apply the file, make these changes for your apps.

- Set each route’s `metadata.namespace` and replace the Service name and numeric Service port under `backendRefs`. For example, if your Service is `guestbook-web` on port `3000`, use those values in the first route. You can keep `guestbook` as the route name.
- If you’re reusing a different Gateway, set `parentRefs.name` and `sectionName` to the Gateway and listener that accept your hostnames.
- Replace each hostname. The protected one must match the Access application’s destination exactly.
- Replace `home-lab` and the sample AUD with [your two values](#identifiers).

For the guestbook, `cloudflared` [checks that the visitor signed in through Access](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/origin-parameters/#access). The status page has no Access policy or annotation, so visitors can open it without signing in.

Once the policy is in place and you’ve restricted direct access, run `kubectl apply -f access-routes.yaml`.

<a id="verify"></a>

## Test sign-in

First [check the Gateway and route conditions](/docs/operations/#troubleshooting) using your route names in place of `notes`. Look for `Programmed=True` on the Gateway and `Accepted=True` and `ResolvedRefs=True` on each route. Then try the sites in your browser to see who can get in.

1. Give DNS and the tunnel a moment to update. Open `https://guestbook.example.com` in a private browser window while signed out. You should see a sign-in page or an access denied message. You shouldn’t see any guestbook entries.
2. For **Emails**, sign in with an address on your list. If you chose **One-time PIN**, enter the code Cloudflare sends you. For **Cloudflare Account Member**, choose Cloudflare and sign in as a member of the account you selected. You should reach the guestbook.
3. If you have a second login outside the policy, try it in a fresh private session. Access should turn it away.
4. If you published the public status page, open `https://status.example.com` while signed out. It should load without an Access prompt.

If the guestbook opens while you’re signed out, [take the route offline](#withdraw) immediately.

<a id="withdraw"></a>

## Take the guestbook offline

To take down just the guestbook, delete its HTTPRoute. Substitute the namespace and route name you used in `metadata`. This leaves the Service running and the shared Gateway available to the status page.

```sh #withdraw-guestbook Remove the protected route
kubectl -n cf-gateway-demo delete httproute guestbook
```

Keep the Access policy in place while the change propagates. Check that the managed DNS record disappears and that you can no longer reach the guestbook through the tunnel, even when signed in. Check any other routes to the Service too.

<a id="troubleshooting"></a>

## Troubleshooting

- **The guestbook loads while signed out.** [Take the route offline](#withdraw). Check the hostname, application coverage, Bypass policies and alternate routes before publishing again.
- **A guest can’t sign in.** Check the spelling of their email address in the Allow policy. If they’re using a PIN, check that **One-time PIN** is enabled under **Identity**. For account members, check that they chose **Cloudflare** and belong to the account you selected.
- **You see a 403 error.** Check that the hostname and path you opened match the Access application. When Access lets someone in, it adds a sign-in token to the request in the `Cf-Access-Jwt-Assertion` header. If that token is missing, `cloudflared` can return 403.
- **You see a 502 error after signing in.** Compare the team name and audience in the annotation with the values in Access. Make sure `cloudflared` can [reach your team domain over HTTPS](/docs/homelabs/#firewall). If `cloudflared` reports a 404 while fetching verification keys, compare the full team name with the hostname on the Access sign-in page. For example, `home-lab.cloudflareaccess.com` needs `home-lab`, including the hyphen. An invalid token can also cause a 502. Recreating an application changes its AUD.
- **The hostname fails to resolve or the route is rejected.** Check the annotation format and inspect [Gateway and HTTPRoute conditions](/docs/operations/#troubleshooting).
