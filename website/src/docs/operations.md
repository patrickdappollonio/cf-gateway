---
label: Operations
position: 60
description: Configure, inspect and troubleshoot the cf-gateway controller and connectors.
---

# Operate `cf-gateway`

Where do you look when the notes app stops responding? Start with [the route in the app’s namespace](#troubleshooting). Then follow it to the Gateway’s tunnel. You’ll find its `cloudflared` pods alongside the controller in the Helm release namespace, even if the Gateway lives elsewhere.

- [Helm settings](#settings)
- [Health and metrics](#health-and-metrics)
- [Security](#security)
- [Downgrade a controller that verifies backend TLS](#withdraw-tls-routes)
- [Rotate the Cloudflare API token](#rotate-the-cloudflare-api-token)
- [Troubleshooting](#troubleshooting)
- [Post-quantum connection failures](#post-quantum)
- [Move a hostname between Gateways](#move-hostname)
- [Change a Gateway’s class](#change-class)
- [Tell ExternalDNS to skip a Gateway](#external-dns)
- [Restore account and DNS access](#dns-cleanup)
- [Retire a DNS zone](#retire-zone)
- [Take over a managed DNS record](#dns-handover)
- [Uninstall](#uninstall)
- [Recover after an early uninstall](#recover-uninstall)

<a id="settings"></a>

## Helm settings

`cloudflare.accountId`\
`cloudflare.zones`
: Select the account and map zone names to zone IDs. Use `cloudflare.existingSecret` to reference an API token in the release namespace.
`gatewayClass.name`\
`clusterDomain`
: Defaults to `cf-gateway` and `cluster.local`. Match `clusterDomain` to the cluster’s DNS suffix for HTTPS origin certificate verification.
`cloudflared.image`\
`cloudflared.replicas`\
`cloudflared.protocol`
: Defaults to `cloudflare/cloudflared:2026.12.2`, two connector replicas per Gateway, and `auto` transport selection. The protocol can be `auto`, `quic` or `http2`.
`cloudflared.podSpec`
: Pass a partial PodSpec for connector scheduling, security and resources. Use the container name `cloudflared` for container overrides.
`replicaCount`
: Defaults to one controller replica. Leader election runs at every replica count.
`serviceMonitor.enabled`\
`connectorServiceMonitor.enabled`
: Both Prometheus Operator ServiceMonitors are disabled by default. Install the ServiceMonitor CRD before enabling either one.

See the [chart reference](/docs/helm/) for controller scheduling, security context, disruption budget and remaining settings.

<a id="health-and-metrics"></a>

## Health and metrics

The controller can pass its readiness probe as soon as it syncs its Kubernetes cache, even before it makes its first call to Cloudflare. To check an app, [inspect its route and try the public URL](#troubleshooting).

Both probes use port `8081`. Use `/healthz` for liveness and `/readyz` for readiness.

The controller exposes `/metrics` on port `8080`. The optional connector monitor scrapes metrics from this release’s `cloudflared` pods on port `2000` by default.

<a id="security"></a>

## Security

The release namespace holds the Cloudflare API token and a separate tunnel credential for each Gateway. Limit access to that namespace. Restrict Gateway creation and edits to trusted administrators. They decide which routes can attach and which [ExternalName targets](/docs/routing/#externalname) connectors can reach.

**Published web apps are public by default.** For private apps, [configure Cloudflare Access](/docs/access/#application) before publishing. Allow connector pods to reach each backend’s ClusterIP and port. For ExternalName Services, the pods also need DNS and a path to the resolved address.

<a id="before-you-release-a-clusterip"></a>

### Before you release a ClusterIP

Imagine you delete the notes Service and Kubernetes gives its IP to a different app. A connector with the old rules could now send requests for notes to that app. Anyone who can edit the Service selector or its EndpointSlices can also redirect traffic, so limit those writes to trusted operators.

Keep the Service in place while you remove every route to it. For each affected Gateway, [find its connector pods](#troubleshooting) and check each pod’s logs for the applied configuration version and rules. Match them to the updated tunnel configuration in Cloudflare and confirm the old IP and port are gone. Include any pods still shutting down. A single request can reach an updated replica while another still has the old rules.

If you can’t verify every connector, keep the IP reserved and block connector access to the origin until you can. If you’re retiring the entire Gateway, [wait for its connectors to stop](#uninstall) before deleting the Service.

<a id="withdraw-tls-routes"></a>

### Downgrade a controller that verifies backend TLS

A controller without BackendTLSPolicy support can ignore the policy and send plain HTTP or skip certificate checks. An older version might also lack support for [private CA bundles](/docs/backend-tls/#serve).

1. While the current controller is running, find every route referencing the protected Services and ports, including cross-namespace routes and blocked TCPRoutes. Keep `appProtocol: https` on HTTPS ports and remove [unsafe route overrides](/docs/routing/#backend-tls-policy).
2. Pause any automation that would recreate the routes. Save their manifests, then remove the affected routes. Leave the Services, policies and CA ConfigMaps in place.
3. For every affected Gateway, [verify withdrawal on every connector](#before-you-release-a-clusterip). Confirm the tunnel rules no longer forward to the old backend and that requests cannot reach the app. Close existing sessions. If you can’t confirm withdrawal, stop here.
4. Install the older version. Keep the routes withdrawn until a compatible controller is running again. Check the policy targets and CA references before restoring routes. Then [check policy, route and Gateway status and verify HTTPS](/docs/backend-tls/#status) before resuming automation.

<a id="rotate-the-cloudflare-api-token"></a>

### Rotate the Cloudflare API token

A working app can keep serving requests even if the controller has lost permission to edit DNS. We’ll publish a temporary hostname with the replacement token so you can check that permission before giving up the old one.

Keep the old token active and stored securely for rollback. In the Cloudflare dashboard, compare the new token’s policies with the [required permissions](/docs/install/#credentials). Check **Cloudflare Tunnel Write** for the original account and **DNS Write** for every required zone, including any still in [Gateway history](#dns-cleanup).

Update the token in your secret manager and wait for the sync controller to update the [Secret in the release namespace](/docs/install/#save-the-token-in-kubernetes). Check the sync status and that the Secret changed without printing the token. The name and key must match [`cloudflare.existingSecret`](/docs/helm/#cloudflare.existingSecret).

> [!NOTE]
> **Update a standalone Secret**
>
> If you created the Secret by hand, [patch just the token](#patch-token). For a managed Secret, make changes at the source so the next sync keeps them.

<details id="patch-token"><summary>Patch the token with Bash and jq</summary>

For the standalone Secret from Install, point `CF_TOKEN_FILE` at a private file containing only the new token, with no trailing newline. Run this in Bash with `jq`. It updates just the `api-token` key and keeps the token out of command arguments and terminal output.

```sh #rotate-token Update the standalone Secret
(
  set -eo pipefail
  jq -Rse '
    if length == 0 or test("\\s") then error("Expected one nonempty token")
    else {data: {"api-token": @base64}} end
  ' < "${CF_TOKEN_FILE:?}" |
    kubectl -n cf-gateway patch secret cloudflare-credentials \
      --type=merge --patch-file=/dev/stdin
)
```

Look for `secret/cloudflare-credentials patched`. **Stop if the update failed or reported no change.** Check the file and Secret before continuing.

Remove the temporary token file if you made it just for this update.

</details>

The controller reads the token at startup. Once the Secret has changed, restart the controller. These commands assume the default release.

```sh #restart-controller Load the replacement token
kubectl -n cf-gateway rollout restart deployment/cf-gateway-cf-gateway &&
kubectl -n cf-gateway rollout status deployment/cf-gateway-cf-gateway --timeout=5m &&
kubectl -n cf-gateway get pods -l app.kubernetes.io/name=cf-gateway,app.kubernetes.io/instance=cf-gateway
```

Continue only after the rollout succeeds and the old controller pods have exited. An existing Gateway can still show `Programmed=True` from before the restart, and `cf-gateway` skips writes when a CNAME already matches.

Try the [notes example](/docs/routing/#http-route) in a fresh namespace. Replace `cf-gateway-demo` throughout the manifest, including the Namespace name. The greeting is public, so use only a harmless test backend.

**If you manage DNS**, use one unused test hostname in every zone the controller still needs. The Gateway API v1.7.1 HTTPRoute CRD limits `spec.hostnames` to 16 hostnames per route. For more zones, add routes with distinct names on the same test Gateway. Check that the Gateway reports `Programmed=True` and that Cloudflare shows the new tunnel and a proxied CNAME for each hostname. Open `/notes` on each and look for `Hello from cf-gateway`.

**If you only manage tunnels** and no current or historical zones require DNS access, set [`cf-gateway.dev/disable-dns-management`](/docs/routing/#annotation-disable-dns-management) to `"true"` on the test HTTPRoute before applying it. Use an unused hostname you control. Check that the new Gateway reports `Programmed=True`, the tunnel is connected and its published configuration includes that hostname and the notes Service address. You can skip the CNAME and browser checks.

Remove every test route from the fresh namespace. Confirm any managed test CNAMEs disappear. Delete only the new Gateway in that namespace and verify the tunnel is gone before removing the temporary namespace. Keep the Helm release running.

Revoke the old token only after all checks pass. If any step fails, keep the old token active, [inspect the Gateway events](#troubleshooting) and correct the permissions. To roll back, restore the saved token through the same Secret update and restart the controller again. Finish any test cleanup before retrying.

<a id="troubleshooting"></a>

## Troubleshooting

The [notes example](/docs/routing/#http-route) uses a Gateway called `public`. Other namespaces can have a `public` Gateway too, so we’ll use its unique ID to find the right connector Deployment, `cfg-<Gateway UID>`, and its pods.

These commands assume the Helm release and namespace are both named `cf-gateway`. Substitute your application namespace, resource names, release namespace and controller Deployment. Keep the logs private, especially if you’ve enabled [connector debug logging](/docs/helm/#cloudflared.run.logLevel).

{{diagnose}}

Start with `status.parents` on the HTTPRoute. Under the intended Gateway, look for `Accepted=True` and `ResolvedRefs=True`. Even an accepted route can have `PartiallyInvalid=True`. Its message tells you which part the controller rejected.

Next, check the Gateway. `Programmed=True` means the controller synchronized the tunnel configuration and saw at least one available connector. For managed DNS, the controller applies the tunnel configuration first. Before creating or retargeting a CNAME, it waits for the connector Deployment to be ready. All replicas must be up to date and at least one must be available. If the connectors temporarily lose readiness, the controller keeps records that routes still need and continues removing stale records.

Connector readiness alone can’t tell you whether every Cloudflare edge has the new rules, DNS resolves or the backend responds. Try your public URL with the expected path. For notes, you should see `Hello from cf-gateway` at `/notes`.

If the request fails, use the pod names at the start of each log line to see which connector reported the error. For a longer history, run `kubectl -n cf-gateway logs <connector-pod> -c cloudflared`.

Route is rejected
: Check the [parent reference, listener and `allowedRoutes` policy](/docs/routing/#attachment).
Backend reference fails
: Confirm the Service exists and that its `spec.ports[].port` matches `backendRefs[].port`. Check the backend namespace and ReferenceGrant. For ExternalName Services, check that the target matches an entry on the Gateway’s [DNS allow-list](/docs/routing/#externalname).
Hostname does not resolve
: Check that the hostname belongs to a zone configured in `cloudflare.zones`, DNS management is enabled, and the token can manage records in that zone. Inspect any existing record at the same name. Read the Gateway’s `Programmed` condition and `ProgrammingFailed` events for the affected hostname or Cloudflare operation. When ingress succeeds but DNS fails, the controller continues to repair the connector. Other hostnames can still work while `Programmed` remains false.
Public request returns a 500
: Check the route conditions for unresolved backends, TLS policy failures or unsupported weighted routing. The tunnel can return a 500 for those requests before they reach the application.
Public request reaches a 404
: Check the hostname and path against the route. The controller [skips matches](/docs/routing/#rejected-rules) that specify methods, headers or query parameters. Another rule can still serve the request. The tunnel ends with a 404 catch-all, and the application can also return its own 404 after a successful match. If the 404 appeared during a cutover, [compare timestamps](#cutover-404).
Public request returns a 503 after a CA change
: Check the [connector rollout for the new CA bundle](/docs/backend-tls/#rotation). Removing a root can interrupt the affected routes. Adding a root can also interrupt traffic if the controller can’t confirm the old bundle is still safe.
Origin cannot be reached
: For a ClusterIP Service, check connector readiness, Service endpoints, and network policy between the connector and the Service. For ExternalName, check DNS resolution and connectivity to the resolved address from the connector. For HTTPS, [check the certificate name and trust chain](/docs/backend-tls/#verify).

<a id="cutover-404"></a>

### Trace a 404 during a cutover

Record the time, hostname and path of the failed request. Using the connector selector from [Troubleshooting](#troubleshooting), collect logs from all controller and connector pods. Adjust `--since` to cover the cutover.

```sh #cutover-logs Compare controller and connector timestamps
kubectl -n cf-gateway logs deployment/cf-gateway-cf-gateway --all-pods=true --prefix --timestamps --since=30m --tail=-1
kubectl -n cf-gateway logs -l "${selector:?}" -c cloudflared --prefix --timestamps --since=30m --tail=-1
```

Compare the request time with tunnel and DNS changes and when each connector applied the configuration. Check the last transition times for `Accepted` and `ResolvedRefs` on the route and `Programmed` on the Gateway. Check the application logs for the same request to see whether the backend returned the 404.

If you can reproduce the problem, set the controller’s [`logLevel`](/docs/helm/#logLevel) to `debug` before the next attempt to see why it made or skipped changes and how long reconciliation took. Keep logs private and restore the previous level afterward.

<a id="post-quantum"></a>

### Connectors can’t establish a post-quantum tunnel

If a new pod stays unready, look for handshake or certificate errors in the [connector logs](#troubleshooting). The chart requires post-quantum key agreement by default. Its pinned `cloudflared` version also enables [ML-DSA-44 certificate authentication (beta)](https://developers.cloudflare.com/tunnel/reference/run-parameters/#post-quantum).

Check the [firewall rules](https://developers.cloudflare.com/tunnel/configuration/#firewall-rules) from the connector pods. They need DNS and outbound port `7844` to Cloudflare over UDP for QUIC or TCP for HTTP/2. Allow both for `auto`. Strict mode also needs HTTPS to `api.cftunnel.com` on TCP port `443` at startup. If you use Access token validation, allow HTTPS to `<team-name>.cloudflareaccess.com` on the same port.

If your network or image still requires a temporary exception, set [`cloudflared.run.postQuantum`](/docs/helm/#cloudflared.run.postQuantum) to `false` and [upgrade with your saved values](/docs/install/#oci-chart). Gateways with `cf-gateway.dev/require-post-quantum: "true"` stay in strict mode. Other connectors still prefer post-quantum key agreement but can fall back to classical key agreement. Traffic recorded during fallback loses the extra protection against future quantum attacks.

Before allowing fallback, check which [routes require strict mode](/docs/post-quantum/#route). A route with that requirement loses its attachment to any parent that starts allowing fallback.

<a id="connector-rollout-check"></a>

### Check the connector rollout

Helm can finish an upgrade while your apps still use the old settings. Its `--wait` covers the controller, which updates each Gateway’s connectors separately. If Cloudflare rejects a tunnel update, the old pods can stay ready and keep serving traffic.

Check the rollout after changing the Helm value or Gateway annotation. Once you fix the connection issue, set `cloudflared.run.postQuantum` back to `true`, upgrade again and repeat the check.

For each Gateway in the release, substitute its namespace and name below. Wait for `OBSERVED` to match `GEN` and inspect the arguments in the Deployment’s pod template. Expect `--post-quantum` when either the Helm value or the Gateway annotation is true. Confirm it’s absent only when both allow fallback.

```sh #connector-template Find the connector revision
gateway_uid=$(kubectl -n cf-gateway-demo get gateway public -o jsonpath='{.metadata.uid}')
selector="cf-gateway.dev/gateway-uid=${gateway_uid:?}"
kubectl -n cf-gateway get deployments -l "$selector" \
  -o custom-columns='NAME:.metadata.name,GEN:.metadata.generation,OBSERVED:.status.observedGeneration,REVISION:.metadata.annotations.deployment\.kubernetes\.io/revision,ARGS:.spec.template.spec.containers[?(@.name=="cloudflared")].args'
```

Once the arguments match, copy the `REVISION` number into a shell variable. For example, if you see `3`, run `revision=3` in the same terminal. Now you can wait for that exact revision and check the running pods.

```sh #connector-rollout Verify the running connectors
kubectl -n cf-gateway rollout status "deployment/cfg-${gateway_uid:?}" \
  --revision="${revision:?}" --timeout=5m &&
kubectl -n cf-gateway get pods -l "${selector:?}" \
  -o custom-columns='NAME:.metadata.name,READY:.status.containerStatuses[?(@.name=="cloudflared")].ready,DELETING:.metadata.deletionTimestamp,ARGS:.spec.containers[?(@.name=="cloudflared")].args'
```

Wait for all expected replicas to show `READY=true` with the intended arguments and for all retiring pods to disappear. Check `Programmed=True` on the Gateway. If the revision changes, repeat the check. If the rollout stalls or the template never changes, [inspect Gateway events and controller logs](#troubleshooting) before assuming the new setting is in effect.

<a id="move-hostname"></a>

## Move a hostname between Gateways

**Keep both routes serving while traffic moves.** In a local kind test against Cloudflare, changing only the HTTPRoute’s `parentRefs` caused about two minutes of 404s in each direction. Both Gateways had reported `Programmed=True`. The controller recreated the CNAME within a second of deleting it, and the new connectors applied the expected rules within two seconds. Neither tells you when traffic has moved. Your timing may differ.

If you only need to require post-quantum connections, keep the same Gateway, [set its annotation](/docs/post-quantum/#gateway) and [verify the rollout](#connector-rollout-check).

### Prepare the second route

Suppose you’re moving `notes.example.com` from Gateway A to Gateway B. Start with one HTTPRoute for just that hostname and no other routes or DNS tools managing it. The DNS annotation affects every hostname on a route.

1. Leave `notes` on A. Copy its manifest as `notes-next` with B as its only parent. Keep the same hostname, `/notes` path, Service and protections. For controller-managed DNS, set `cf-gateway.dev/disable-dns-management: "true"` **only on the copy** before applying it.
2. [Check both routes and Gateways](#troubleshooting). Verify B’s connectors are ready and each pod’s logs show the expected hostname, path and backend.

Cloudflare can still send requests through A during the move. Only overlap if both tunnels meet all current requirements. You can’t rely on stricter settings on B while A still serves requests.

### Switch DNS and watch both tunnels

**For controller-managed DNS**, enable management on B’s route and immediately disable it on A’s. Expect a temporary ownership conflict. The controller deletes and recreates the record, so a DNS gap is possible.

```sh #move-notes-dns Transfer DNS management to notes-next
kubectl -n cf-gateway-demo annotate httproute notes-next cf-gateway.dev/disable-dns-management- &&
kubectl -n cf-gateway-demo annotate httproute notes cf-gateway.dev/disable-dns-management=true --overwrite
```

**If you already manage DNS yourself**, keep DNS management disabled on both routes and edit the existing proxied CNAME in place to target B’s tunnel.

Confirm the CNAME points to B. Open `/notes` repeatedly over Wi-Fi and cellular. A `200` alone can’t tell you which tunnel served it. Use connector logs or application logs that identify the connector to confirm requests reach B.

**Keep A running after the first response from B.** In the staged test, Cloudflare sent some requests back to A after B had already served the same hostname. This happened both when we edited the CNAME in place and when the controller recreated it. Retire `notes` on A only after you see sustained traffic on B and no requests for that hostname on A.

**To roll back**, keep both routes serving and repeat the commands with the route names swapped, or point your manual CNAME back to A. Watch both tunnels again before removing the copy.

<a id="change-class"></a>

## Change a Gateway’s class

**Plan for an interruption.** When `cf-gateway` first accepts a Gateway, it saves the owning class in `cf-gateway.dev/gateway-class` alongside the `cf-gateway.dev/tunnel` finalizer. A Gateway that has never been accepted receives status updates only.

If you change `spec.gatewayClassName`, keep the original release running in its original namespace with its account and DNS access intact. It stops the connector, removes its managed CNAMEs and tunnel, and clears its route and policy status entries. It then releases the finalizer and cleanup annotations together. Deleting the Gateway during this handoff still requires the original release.

A second `cf-gateway` installation waits for that release before creating a new tunnel. Check the owning class and `Programmed` condition with `kubectl -n cf-gateway-demo get gateway public -o yaml`. Verify that `observedGeneration` matches `metadata.generation` and update any manual CNAMEs to the new tunnel. If the old class remains recorded, check the original controller’s events and [restore its access](#dns-cleanup). Leave the ownership annotation and finalizer in place.

### Restore a missing owning class

If the `cf-gateway.dev/tunnel` finalizer is present but `cf-gateway.dev/gateway-class` is missing, reconciliation and cleanup stop. Existing connectors can keep serving traffic. After reassignment, `spec.gatewayClassName` may already name the new class.

1. Pause all affected controller replicas. Use a backup or Kubernetes audit history for this Gateway UID to verify the last owning class. Cross-check the original release’s `gatewayClass.name`, [connector namespace](#recover-uninstall) and [Cloudflare account and tunnel](#dns-cleanup). If ownership is uncertain, leave the Gateway unchanged.
2. Restore only the `cf-gateway.dev/gateway-class` annotation to the verified class name, even if the Gateway is terminating. Keep the finalizer and other cleanup annotations intact.
3. Resume the original release in its original namespace. For deletion, wait for the Gateway to disappear and verify removal of its connectors, managed CNAMEs and tunnel. For reassignment, wait for the original owner to release the Gateway before resuming the new release. Check the new ownership annotation and status as described above.

<a id="external-dns"></a>

## Tell ExternalDNS to skip a Gateway

If ExternalDNS watches Gateway API routes and you want `cf-gateway` to create the tunnel CNAMEs, add this annotation to the **Gateway** before applying the [notes example](/docs/routing/#http-route).

```yaml
metadata:
  annotations:
    external-dns.kubernetes.io/controller: "cf-gateway"
```

[ExternalDNS v0.24.0](https://github.com/kubernetes-sigs/external-dns/blob/v0.24.0/source/gateway.go#L182-L220) checks both the Gateway and the route. It skips a resource when the [controller annotation](https://kubernetes-sigs.github.io/external-dns/latest/docs/annotations/annotations/#external-dnskubernetesiocontroller) has any value other than `dns-controller`. We chose `cf-gateway` to name the owner. An arbitrary label like `ignore: "true"` has no effect by default.

Check your ExternalDNS version and `--annotation-prefix` if you use a custom prefix or an older release. Before v0.22.0 the default was `external-dns.alpha.kubernetes.io/`.

Check other Gateways, Services, Ingresses and DNS tools for the same hostname. This annotation only excludes this Gateway. **For a live hostname**, check the records in Cloudflare and the ExternalDNS ownership registry before changing anything. With `--policy=sync`, ExternalDNS can delete records it owns when you exclude them. `cf-gateway` won’t adopt another owner’s CNAME. Plan the handover first or [leave DNS with the current owner](/docs/routing/#annotation-disable-dns-management).

<a id="dns-cleanup"></a>

## Restore the Cloudflare account and DNS access

If a Gateway gets stuck during deletion, start with the account that owns its tunnel. Even with DNS disabled, `cf-gateway` saves a fingerprint of that account in `cf-gateway.dev/account-sha256`. A mismatch blocks tunnel updates and deletion, and the finalizer stays in place.

Planning to move to another account? [Delete the old Gateways](#uninstall) and wait for cleanup before changing `cloudflare.accountId`. Then recreate the Gateways. If you’ve already switched, restore the original account ID and token access first.

Missing or invalid account or zone history on a finalized Gateway also blocks ingress updates. **Removed routes can keep serving traffic.** If withdrawal is urgent, disable access at the origin while you recover the history.

### Check the original account

Pause all controller replicas before repairing annotations. Verify the account that owns `cfg-<Gateway UID>` using Cloudflare and your deployment history. To restore a missing account fingerprint, use the lowercase hexadecimal SHA-256 digest of the original trimmed account ID without a trailing newline. Keep write access to these annotations restricted. Changing the fingerprint to match a new account can orphan the old tunnel.

### Verify the tunnel name and ID

The controller saves the verified tunnel ID in `cf-gateway.dev/tunnel-id` before publishing ingress. Without a recorded ID, it looks up the remotely managed tunnel by its exact name, `cfg-<Gateway UID>`. If an existing tunnel was renamed before its ID was recorded, restore the name before the first sync or deletion. To repair a lost or incorrect annotation, restore the original ID from verified Cloudflare and deployment records.

Once the ID is recorded, a rename blocks updates and cleanup. Verify the ID and restore the exact name in Cloudflare. If the original tunnel was deleted and the name is free, the controller creates a replacement on sync or finishes cleanup during deletion. Update any manual CNAMEs to point to the replacement. If another tunnel occupies the name, verify ownership and resolve the conflict before retrying.

If the controller stops after creating a replacement but before saving its ID, the Gateway still points to the deleted tunnel. Pause all controller replicas. Use Cloudflare audit logs and deployment records to confirm that the controller created the replacement for this Gateway in the original account. Verify its exact name and remote management mode. If you can verify ownership, set `cf-gateway.dev/tunnel-id` to the **replacement ID**, resume the controller and check Gateway events. If ownership is uncertain, leave the annotation and tunnel untouched while you investigate.

### Restore the zone history

The Gateway annotation `cf-gateway.dev/dns-zone-ids` records a JSON array of zone IDs. The controller uses only zones configured in Helm. If the DNS annotation is missing or invalid on a finalized Gateway, restore the array from a verified backup or deployment history. Include every zone that may still have a CNAME marked `cf-gateway.dev/gateway-uid=<Gateway UID>`. Use `[]` only after verifying that no such records remain. Restart the controller and check the Gateway’s events. Removing the finalizer by hand can leave records and tunnels behind.

<a id="retire-zone"></a>

## Retire a DNS zone

Keep the controller’s access to the zone long enough to remove its last CNAME. You’ll know it’s finished when the zone ID drops out of each Gateway’s history.

1. Leave the zone mapping in place. Remove the routes that manage records in that zone or [disable DNS management](#dns-handover) on them.
2. Wait until Cloudflare shows that the managed CNAMEs are gone and the zone ID has disappeared from each affected Gateway’s `cf-gateway.dev/dns-zone-ids` annotation.
3. Remove the zone from `cloudflare.zones` and upgrade the Helm release. Wait for all controller replicas to load the new configuration. For the default release, run `kubectl -n cf-gateway rollout status deployment/cf-gateway-cf-gateway`.
4. Revoke the token’s access to the retired zone only after the rollout completes. An old replica can still request access and block cleanup if Cloudflare denies it.

If you removed the mapping or permissions too soon, restore the original zone mappings and DNS permissions, then roll out the controller again. Check the Gateway’s warning events. The controller retries automatically. Repeat the steps above once it can check every recorded zone.

<a id="dns-handover"></a>

## Take over a managed DNS record

When you switch to manual DNS, make sure only one tool or person manages the hostname at a time. The controller checks ownership and changes the record in separate Cloudflare API calls. A manual edit between those calls can be overwritten or deleted.

If you can allow a brief gap in DNS service, let the controller remove the record before you recreate it.

1. In Cloudflare, save the CNAME target and proxy setting. Check which routes share the hostname.
2. Set [`cf-gateway.dev/disable-dns-management`](/docs/routing/#annotation-disable-dns-management) to `"true"` on every route that manages the hostname. This setting applies to every hostname on the route.
3. Leave the controller running. Wait until Cloudflare shows that the controller has deleted the managed CNAME.
4. Create the replacement record without the ownership comment. Keep DNS management disabled on those routes.

If you need to keep the existing record in place, coordinate the handover with every DNS writer.

1. Pause other DNS tools and scale every controller deployment managing the hostname to zero. Wait for the controller pods to exit and outstanding Cloudflare requests to finish.
2. While the controllers are stopped, disable DNS management on all affected routes as above.
3. Verify the zone, hostname, CNAME target and `cf-gateway.dev/gateway-uid=<Gateway UID>` comment in Cloudflare. Remove the ownership comment only after confirming the record belongs to that Gateway.
4. Confirm the route settings and the new owner’s configuration before restoring the controller replicas. Allow only the new owner to edit the record.

<a id="uninstall"></a>

## Uninstall

Done with the notes demo? You can remove just its route and keep other apps online.

To remove the whole release, leave the controller running until it has cleaned up **every Gateway** it manages. If you’ve already run `helm uninstall`, [recover the controller first](#recover-uninstall).

### Remove the notes route

Confirm your Kubernetes context and the demo namespace. This command removes the `notes` HTTPRoute from `cf-gateway-demo`.

{{remove}}

Before deleting `public`, check who else uses it. List HTTPRoutes and TCPRoutes across **all namespaces**. This Bash example uses `jq` to check every `spec.parentRefs` entry. When a reference omits `namespace`, it points to the route’s own namespace.

```sh #check-shared-gateway Find routes that reference the demo Gateway
(
  set -eo pipefail
  kubectl get httproutes.gateway.networking.k8s.io,tcproutes.gateway.networking.k8s.io -A -o json |
    jq -r '.items[] | .metadata.namespace as $ns |
      select(any(.spec.parentRefs[]?;
        (.group // "gateway.networking.k8s.io") == "gateway.networking.k8s.io" and
        (.kind // "Gateway") == "Gateway" and
        (.namespace // $ns) == "cf-gateway-demo" and .name == "public")) |
      [.kind, $ns, .metadata.name] | @tsv'
)
```

If the command prints any routes or fails, keep the Gateway and namespace. [Check each connector before releasing the notes Service’s IP](#before-you-release-a-clusterip).

### Delete an unused Gateway

If the check succeeded with no matches, run `kubectl -n cf-gateway-demo get gateway public -o yaml`. Save the Gateway UID and [verify the tunnel ID and name](#dns-cleanup) before deleting the Gateway.

The `cf-gateway.dev/tunnel` finalizer waits for connectors to stop, then removes managed CNAMEs and the `cfg-<Gateway UID>` tunnel. Keep the zone mappings, token permissions and hostnames reserved until cleanup finishes. Remove any manually managed DNS records yourself.

```sh #remove-gateway Delete the unused demo Gateway
kubectl -n cf-gateway-demo delete gateway public --ignore-not-found --timeout=5m
```

Confirm in Cloudflare that the tunnel and managed records are gone. If deletion stalls, leave the finalizer and controller in place and [restore account and DNS access](#dns-cleanup).

**Optional. Delete the demo namespace.** This removes everything in `cf-gateway-demo`. Skip this step if you kept a Gateway. Otherwise, wait for Gateway cleanup and confirm the namespace contains no other workloads or resources you need.

```sh #remove-namespace Optional — delete the demo namespace
kubectl delete namespace cf-gateway-demo --timeout=5m
```

### Remove the Helm release

List Gateways across the cluster with `kubectl get gateways.gateway.networking.k8s.io -A`. Check both `spec.gatewayClassName` and the `cf-gateway.dev/gateway-class` annotation against [`gatewayClass.name`](/docs/helm/#gatewayClass.name). If any still use this class, keep the controller running. After the last Gateway disappears, confirm its Cloudflare resources are gone too. Then uninstall the release.

{{uninstall}}

You may still see a leader election Lease named after the GatewayClass in the release namespace. It’s harmless to leave it there. The Lease carries no traffic and a future controller can reuse it.

**Optional. Delete the API token Secret.** Confirm that no other workload uses `cloudflare-credentials`. If a secret manager owns it, manage it there.

```sh #remove-secret Optional — delete the unused Secret
kubectl -n cf-gateway delete secret cloudflare-credentials
```

Leave shared Gateway API CRDs installed if other workloads or controllers use them.

<a id="recover-uninstall"></a>

## Recover after an early uninstall

If you ran `helm uninstall` first, connectors can keep serving traffic and Gateways can stay in `Terminating`. Leave the `cf-gateway.dev/tunnel` finalizer in place. Reinstalling the controller in its original namespace lets it finish the cleanup.

Find Gateways that still reference the original class in their spec or ownership annotation and record their UIDs. For each Gateway, find its connector resources across namespaces. Replace the demo namespace and Gateway name below.

```sh #find-connectors Locate the original release namespace
kubectl get gateways.gateway.networking.k8s.io -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,CLASS:.spec.gatewayClassName,OWNER:.metadata.annotations.cf-gateway\.dev/gateway-class,UID:.metadata.uid,FINALIZERS:.metadata.finalizers'
gateway_uid=$(kubectl -n cf-gateway-demo get gateway public -o jsonpath='{.metadata.uid}')
kubectl get deployments,pods,secrets,poddisruptionbudgets -A -l "cf-gateway.dev/gateway-uid=${gateway_uid:?}"
```

Use the namespace of the `cfg-<Gateway UID>` connector Deployment, Secret and PodDisruptionBudget. Confirm it against your release history, especially if the lookup returns no matches or multiple namespaces. Installing elsewhere can create duplicate connectors and leave the originals running.

1. Verify the original Cloudflare account and tunnel ID against your deployment records. If someone renamed the tunnel, restore its exact name `cfg-<Gateway UID>` in Cloudflare before restarting reconciliation. If another tunnel already has that name, resolve the conflict before continuing.
2. Request deletion only for Gateways you intend to retire. For example, run `kubectl -n cf-gateway-demo delete gateway public --wait=false`. Skip Gateways already terminating. Restoring the controller can publish routes again on surviving Gateways.
3. Restore the [API token Secret](/docs/install/#credentials) in the original release namespace. [Reinstall with Helm](/docs/install/#oci-chart) using the original release name, namespace, chart version and saved values. Check `gatewayClass.name`, `cloudflare.accountId`, `cloudflare.zones` and `cloudflare.existingSecret`. Grant tunnel access and DNS access to every required zone, including those in [Gateway history](#dns-cleanup).
4. Wait for each retiring Gateway to disappear. Rerun only the last command with its saved UID and verify that no connector resources remain. In Cloudflare, verify that the original tunnel ID and managed CNAMEs are gone. If cleanup stalls, check controller logs and [restore account and DNS access](#dns-cleanup).
5. Keep the controller running for any remaining Gateways. [Uninstall the release](#uninstall) only after cleanup finishes for all of them.
