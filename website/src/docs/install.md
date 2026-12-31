---
label: Install
position: 20
description: Install cf-gateway from a GHCR chart using Helm.
---

# Install `cf-gateway`

You can install `cf-gateway` while your apps keep running. We’ll give it permission to create tunnels and update DNS for your domain. You’ll choose which app to publish when you create a route.

- [Requirements](#requirements)
- [Cloudflare credentials](#credentials)
- [Install with Helm](#oci-chart)

<a id="requirements"></a>

## Requirements

Start with a domain or subdomain you control, such as `example.com` or `notes.example.com`. Its DNS zone needs to be active in Cloudflare.

You’ll also need a Kubernetes cluster with working cluster DNS. On your machine, you’ll use `kubectl` and a version of Helm that supports OCI charts. If you’d like a temporary cluster to experiment with, try [Tunnel from your laptop](/docs/kind/).

Check which cluster `kubectl` is pointing to. You’ll need permission to create a GatewayClass, a ClusterRole and a ClusterRoleBinding at the cluster level, and to grant the permissions in that role to the controller’s ServiceAccount.

With the release name and namespace in this guide, Helm creates the GatewayClass `cf-gateway`. The ClusterRole and ClusterRoleBinding are both named `cf-gateway.cf-gateway-cf-gateway`.

The controller’s permissions depend on where the resources live.

- **Cluster-wide**, it can get, list and watch Services, Namespaces, ConfigMaps, GatewayClasses, Gateways, HTTPRoutes, TCPRoutes, ReferenceGrants and BackendTLSPolicies. It writes Events, updates Gateway finalizers and updates status on the classes, Gateways, routes and BackendTLSPolicies.
- **In the release namespace**, it manages Secrets, Deployments, PodDisruptionBudgets and leader election Leases. It also has permission to list and watch pods and list ReplicaSets. The controller watches pod metadata and checks the pod and ReplicaSet specifications during connector rollouts.

The controller watches ConfigMap metadata and fetches full ConfigMaps for referenced CA bundles. The RBAC grant permits reading **any** ConfigMap in the cluster. Keep credentials in Secrets and protect the release namespace.

```sh #check-crds Check the cluster and Gateway API version
kubectl config current-context
kubectl get crd -o custom-columns='NAME:.metadata.name,BUNDLE:.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version'
```

Look for names ending in `.gateway.networking.k8s.io`. These custom resource definitions (CRDs) let Kubernetes recognize Gateways and routes. This guide uses the Gateway API **v1.7.1** Standard bundle, which includes both HTTPRoute and TCPRoute at `v1`.

If you already have that bundle, skip ahead to [Cloudflare credentials](#credentials). If the versions differ or some are missing, check the [Gateway API installation guide](https://gateway-api.sigs.k8s.io/guides/getting-started/) with whoever manages those CRDs. Other controllers may depend on them.

If the lookup succeeded and you found no Gateway API CRDs, install the bundle now.

{{crds}}

> [!NOTE]
> **What this installs**
>
> The v1.7.1 Standard bundle registers ten resource types across the cluster. They are `GatewayClass`, `Gateway`, `ListenerSet`, `HTTPRoute`, `TCPRoute`, `TLSRoute`, `UDPRoute`, `GRPCRoute`, `ReferenceGrant` and `BackendTLSPolicy`.
>
> You need cluster-wide permission to create those CRDs, the `safe-upgrades.gateway.networking.k8s.io` ValidatingAdmissionPolicy and its binding. The policy guards upgrades to the definitions.
>
> You’ll install the controller separately and create your own Gateways, routes and apps. Of these route types, `cf-gateway` supports only HTTPRoute and TCPRoute.

<a id="credentials"></a>

## Cloudflare credentials

Think of the address you want to open in your browser. For `notes.example.com`, you’d usually give the controller access to the `example.com` zone. It’ll use the Cloudflare API to create a tunnel in your account and a DNS record in that zone.

If you use Kubernetes NetworkPolicies or a firewall to restrict outbound traffic, check your [egress rules](/docs/homelabs/#firewall). The controller needs to reach the Cloudflare API. The `cloudflared` pods need to reach Cloudflare and the Services you want to publish.

### Create a token for your domain

Open the [`cf-gateway` API token template](https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=%5B%7B%22key%22%3A%22zone%22%2C%22type%22%3A%22read%22%7D%2C%7B%22key%22%3A%22dns%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22argotunnel%22%2C%22type%22%3A%22edit%22%7D%5D&name=cf-gateway&accountId=*&zoneId=all). Under **Policies**, you’ll see **All zones** and **All accounts**. **Narrow both policies before creating the token.**

![Cloudflare token template with Include All zones and Include All accounts selected and a pencil beside each policy](/assets/cloudflare/token.png)

Click the pencil beside each policy. Older dashboards call **Write** permissions **Edit**.

Zone policy
: Select only the zones you want `cf-gateway` to manage and grant **DNS Write**. You can remove **Zone Read** because you’ll supply the zone IDs.
Account policy
: Select only the account that owns those zones and grant **Cloudflare Tunnel Write**.

Once you’ve checked both policies, create the token and store it securely.

<a id="save-the-token-in-kubernetes"></a>

### Save the token in Kubernetes

The controller reads a Kubernetes Secret in the Helm release namespace. For the values below, create the `cf-gateway` namespace and make sure it contains a Secret named `cloudflare-credentials`. Its `api-token` key should hold just the token, with no trailing newline.

If you use Vault, Infisical or 1Password, have your usual sync controller write that Secret and wait for it to sync. Kubernetes passes the key’s value to the controller through the `CF_API_TOKEN` environment variable. The chart can’t use a vault path or a mounted file directly.

Using another name or key? Set [`cloudflare.existingSecret`](/docs/helm/#cloudflare.existingSecret) in [your Helm values](#values) to match. Leave `cloudflare.apiToken` unset so Helm never stores the token in the release. When the token changes, [restart the controller and verify its permissions](/docs/operations/#rotate-the-cloudflare-api-token).

> [!NOTE]
> **Create a standalone Secret**
>
> For a quick trial, use the [Bash prompt](#bash-prompt) or a [private token file](#already-have-a-private-token-file). Skip the namespace command if the namespace already exists. If the Secret exists too, follow the [rotation steps](/docs/operations/#rotate-the-cloudflare-api-token) instead.

<details id="bash-prompt"><summary>Create the Secret in Bash</summary>

Wait for the prompt, paste the token and press Enter. It’s normal for the prompt to stay blank as you paste.

```sh #token-prompt Create the Secret in Bash
kubectl create namespace cf-gateway
(
  set +ax
  unset token
  umask 077
  CF_TOKEN_FILE=$(mktemp) || exit 1
  trap 'rm -f -- "$CF_TOKEN_FILE"' EXIT
  IFS= read -rs -p 'Cloudflare API token: ' token || exit 1
  printf '\n'
  [[ -n "$token" ]] || exit 1
  printf '%s' "$token" > "$CF_TOKEN_FILE" || exit 1
  kubectl -n cf-gateway create secret generic cloudflare-credentials \
    --from-file=api-token="$CF_TOKEN_FILE"
)
```

Bash writes the token to a private temporary file without a trailing newline. Only the file path goes to `kubectl`, so the token stays out of your command history and the process list. Bash removes the file when the block ends, even if `kubectl` fails.

Check for `secret/cloudflare-credentials created` before continuing.

</details>

<details id="already-have-a-private-token-file"><summary>Create the Secret from a private file</summary>

Set `CF_TOKEN_FILE` to the path of a private file containing only the token, with no trailing newline.

{{credentials}}

Check for `secret/cloudflare-credentials created`. Remove the file after creating the Secret if you made it just for this installation.

</details>

<a id="values"></a>

### Prepare your Helm values

In the Cloudflare dashboard, open your domain’s **Overview** page. Near the bottom, the **API** section has both your [account ID and zone ID](https://developers.cloudflare.com/fundamentals/account/find-account-and-zone-ids/).

Save the example below as `values-private.yaml` and fill in both IDs. Under `zones`, replace `example.com` with the zone name from your dashboard. Save the full hostname, such as `notes.example.com`, for the HTTPRoute.

{{helm-values}}

<a id="oci-chart"></a>

## Install with Helm

Helm pulls the chart from the GitHub Container Registry. The chart version matches the [GitHub release](https://github.com/patrickdappollonio/cf-gateway/releases) tag without its leading `v`. Run Helm from the directory where you saved `values-private.yaml`.

{{oci-install}}

By default, the chart creates a GatewayClass named `cf-gateway`. This is the name you’ll use in your Gateway to tell Kubernetes which controller should handle it. Let’s check that the controller recognizes its class.

```sh #check-gatewayclass Check the GatewayClass
kubectl wait --for=condition=Accepted gatewayclass/cf-gateway --timeout=60s
```

When you see `condition met`, you’re ready to create your first Gateway. That’s when the controller will first use the token to create a tunnel and start the `cloudflared` connectors.

If you run ExternalDNS and want `cf-gateway` to manage DNS, [tell ExternalDNS to skip the Gateway](/docs/operations/#external-dns) before you create it.

The [HTTPRoute example](/docs/routing/#http-route) includes a Gateway and a tiny notes app you can try. **The example is public by default.** If you’d like to require sign-in, [configure Cloudflare Access](/docs/access/) before applying the HTTPRoute.

If the greeting doesn’t appear, [check the Gateway and route status](/docs/operations/#troubleshooting). To adjust the number of connectors or add monitoring, see the [Helm settings reference](/docs/helm/).
