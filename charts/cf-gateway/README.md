# `cf-gateway` Helm chart

This chart deploys the `cf-gateway` controller and the `cf-gateway` GatewayClass. Install the [Gateway API v1.7.1 Standard CRDs](https://gateway-api.sigs.k8s.io/guides/getting-started/) first. The release namespace contains the controller and the connector resources it creates.

[Project documentation](https://cf-gateway.dev/docs/)

## Install

Use the [`cf-gateway` API token template](https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=%5B%7B%22key%22%3A%22zone%22%2C%22type%22%3A%22read%22%7D%2C%7B%22key%22%3A%22dns%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22argotunnel%22%2C%22type%22%3A%22edit%22%7D%5D&name=cf-gateway&accountId=*&zoneId=all) to create a token. It defaults to all accounts and all zones. Before creating the token, select your account and only the zones (domains) `cf-gateway` will manage. Verify that it grants **Account → Cloudflare Tunnel → Edit** and **Zone → DNS → Edit**. The template's additional **Zone → Zone → Read** permission is optional because the chart takes explicit zone IDs.

Set `CF_TOKEN_FILE` to the path of a file containing only the token. Create the namespace if needed, then create the Secret.

```sh
kubectl create namespace cf-gateway
kubectl -n cf-gateway create secret generic cloudflare-credentials \
  --from-file=api-token="$CF_TOKEN_FILE"
```

Save the following as `values-private.yaml`. Replace the account ID, zone name, and zone ID.

```yaml
cloudflare:
  accountId: "YOUR_ACCOUNT_ID"
  existingSecret:
    name: cloudflare-credentials
    key: api-token
  zones:
    example.com: "YOUR_ZONE_ID"
```

Set `CF_GATEWAY_VERSION` to a stable tag from [GitHub Releases](https://github.com/patrickdappollonio/cf-gateway/releases) without the leading `v`.

```sh
helm upgrade --install cf-gateway oci://ghcr.io/patrickdappollonio/charts/cf-gateway \
  --version "$CF_GATEWAY_VERSION" --namespace cf-gateway -f values-private.yaml --wait
```

Use `cloudflare.existingSecret` to keep the API token out of Helm release data. The chart also accepts `cloudflare.apiToken` to create a Secret from a token stored in the release values. See the [quickstart](https://github.com/patrickdappollonio/cf-gateway/blob/main/README.md#publish-an-http-service) for a complete example.

## Configuration

| Value | Default | Purpose |
| --- | --- | --- |
| `replicaCount` | `1` | Controller replicas. Leader election runs even with one replica to coordinate rolling updates. |
| `image.repository`, `image.tag`, `image.pullPolicy` | `ghcr.io/patrickdappollonio/cf-gateway`, `""`, `IfNotPresent` | Controller image. An empty tag uses the chart's `appVersion`. |
| `imagePullSecrets` | `[]` | Image pull Secret references. |
| `nameOverride`, `fullnameOverride` | `""` | Override generated names. With `nameOverride=cloudflared`, the controller keeps `app.kubernetes.io/name=cf-gateway` to separate it from connectors. If an existing controller Deployment selects `cloudflared`, recreate it to change its immutable selector. |
| `cloudflare.accountId` | `""` | Required Cloudflare account ID. |
| `cloudflare.apiToken` | `""` | Inline token, mutually exclusive with `existingSecret.name`. |
| `cloudflare.existingSecret.name`, `cloudflare.existingSecret.key` | `""`, `api-token` | Existing Secret in the release namespace and its token key. |
| `cloudflare.zones` | `{}` | Map of DNS zone names to Cloudflare zone IDs. |
| `gatewayClass.name` | `cf-gateway` | GatewayClass name. Use distinct names for separate installations. |
| `clusterDomain` | `cluster.local` | Kubernetes cluster DNS domain. |
| `cloudflared.image` | `cloudflare/cloudflared:2026.12.2` | Connector image. |
| `cloudflared.replicas` | `2` | Connector replicas per Gateway. |
| `cloudflared.protocol` | `auto` | Connector transport. Choose `auto`, `quic`, or `http2`. |
| `cloudflared.run` | See [connector settings](#connector-settings) | Connection security, networking, shutdown, logging, and tags. |
| `cloudflared.podSpec` | `{}` | Partial PodSpec for connectors. Use the container name `cloudflared` for container overrides. |
| `serviceAccount.create`, `serviceAccount.name` | `true`, `""` | Create the controller ServiceAccount or specify a dedicated existing one. |
| `podAnnotations`, `podLabels` | `{}` | Extra controller pod metadata. The chart ignores overrides for its name and instance labels. |
| `podSecurityContext`, `securityContext` | See values.yaml | Controller pod and container security settings. |
| `resources` | `{}` | Controller container resource requests and limits. |
| `nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName` | Empty | Controller scheduling settings. |
| `terminationGracePeriodSeconds` | `30` | Controller termination grace period. |
| `livenessProbe`, `readinessProbe` | See values.yaml | Controller health probes on port 8081. |
| `podDisruptionBudget.enabled`, `podDisruptionBudget.minAvailable` | `false`, `1` | Optional controller PDB. Set replicas and availability to suit the cluster. |
| `service.annotations`, `service.port` | `{}`, `8080` | Controller metrics Service annotations and port. |
| `serviceMonitor.enabled`, `serviceMonitor.labels`, `serviceMonitor.interval` | `false`, `{}`, `""` | Optional controller metrics ServiceMonitor. |
| `connectorServiceMonitor.enabled`, `connectorServiceMonitor.labels`, `connectorServiceMonitor.interval`, `connectorServiceMonitor.port` | `false`, `{}`, `""`, `2000` | Optional connector metrics Service and ServiceMonitor. Selects pods in the release namespace with `app.kubernetes.io/name=cloudflared` and `app.kubernetes.io/instance` matching the release name. |

The release namespace Role grants access to Secrets, Deployments, PDBs and Leases, plus pod list/watch and ReplicaSet list for connector rollouts. Protect access to this namespace.

The ClusterRole grants get/list/watch on Gateway API resources (including BackendTLSPolicies), Services, Namespaces and ConfigMaps across all namespaces. The controller watches ConfigMap metadata and reads full ConfigMaps for referenced CA bundles. RBAC permits full reads of any ConfigMap. The controller also updates Gateway API status (including BackendTLSPolicy status) and Gateway finalizers, and writes Events. The ClusterRole and ClusterRoleBinding names are prefixed with the release namespace.

Install the Prometheus Operator ServiceMonitor CRD before enabling either ServiceMonitor.

## Connector settings

### `cloudflared.run`

These [Cloudflare Tunnel run parameters](https://developers.cloudflare.com/tunnel/reference/run-parameters/) apply to every connector managed by this release. If you override `cloudflared.image`, choose a version that supports every selected flag. The chart limits the serialized `cloudflared.run` JSON to 120 KiB, including defaults.

Save this example as `values-run.yaml` and add `-f values-run.yaml` after `-f values-private.yaml` when installing or upgrading. It enables JSON logs and gives connections a minute to drain.

```yaml
cloudflared:
  run:
    logOutput: json
    gracePeriod: 1m
    tags:
      environment: production
  podSpec:
    terminationGracePeriodSeconds: 75
```

### `cloudflared.run.postQuantum`

Default `true`

The chart requires post-quantum key agreement for both QUIC and HTTP/2. With the pinned `cloudflared` version 2026.12.2, this also enables ML-DSA-44 certificate authentication (beta). If either requirement cannot be met, the connector fails to connect.

**Before upgrading**, check that your connector image and network support this mode. If you need compatibility, set `cloudflared.run.postQuantum` to `false` in your upgrade values. This restores the `cloudflared` preference for post-quantum key agreement and allows fallback to classical encryption.

### `cloudflared.run.edgeIPVersion`

Default `"4"`

Choose `"4"` for IPv4, `"6"` for IPv6, or `auto` to let the connector select the IP version for connections to Cloudflare. Quote numeric values in YAML.

### `cloudflared.run.region`

Default `""`

Leave empty to use Cloudflare’s global network. Set `us` to connect only through US data centers. Check that your firewall allows the US-specific tunnel endpoints.

### `cloudflared.run.gracePeriod`

Default `30s`

How long a connector waits for active requests to finish during shutdown. Use a Go duration from `1ns` through `3m`, such as `45s` or `1m30s`. Go truncates fractional nanoseconds in each component before adding them. Set `cloudflared.podSpec.terminationGracePeriodSeconds` higher than this duration to leave time for shutdown. The connector pod default is 45 seconds.

### `cloudflared.run.retries`

Default `5`

Set the retry limit for connection or protocol errors to an integer from 0 through 255. Delays use exponential backoff with random jitter. During initial connection, the connector keeps trying after this limit and caps the backoff exponent.

### `cloudflared.run.logLevel`

Default `info`

Choose `debug`, `info`, `warn`, `error`, or `fatal`. Debug logs can expose sensitive request URLs and request and response headers. Limit access to those logs and switch back after troubleshooting.

### `cloudflared.run.logOutput`

Default `default`

The standard format omits the `--output` flag. Choose `json` for structured logs with `cloudflared` 2025.6.1 or later.

### `cloudflared.run.dnsResolverAddrs`

Default `[]`

These resolvers serve the connector’s virtual DNS service. Published HTTP and TCP origins still use the pod’s DNS settings.

Leave the list empty for the system resolver. With `cloudflared` 2025.7.0 or later, specify up to ten IPv4 or bracketed IPv6 addresses with ports from 1 through 65535, such as `1.1.1.1:53` or `[2606:4700:4700::1111]:53`. IPv6 zone identifiers are unsupported.

### `cloudflared.run.tags`

Default `{}`

Attach labels to identify connectors. Keys and values must be nonempty strings containing only ASCII letters, digits, dots, underscores, or hyphens. Keep secrets out of tags.

## Uninstall

If you already uninstalled the controller, [restore the original release to finish cleanup](https://cf-gateway.dev/docs/operations/#recover-uninstall).

Delete the routes, then delete all Gateways managed by this release. Keep the controller running with its zone configuration and Cloudflare credentials intact until Gateway deletion finishes. Verify that the managed DNS records and tunnels are gone, then uninstall the chart and remove any dedicated credentials. See the [cleanup steps](https://github.com/patrickdappollonio/cf-gateway/blob/main/README.md#security-and-cleanup) for example commands.
