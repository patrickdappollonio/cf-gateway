---
label: Helm settings
position: 30
layout: helm
description: Look up cf-gateway Helm chart values, defaults, and configuration examples.
---

# Helm settings

The `cloudflared` connectors carry requests to your apps. Increase [`cloudflared.replicas`](#cloudflared.replicas) to add connections to each Gateway’s tunnel. To give `cf-gateway` a standby controller for route and DNS changes, adjust [`replicaCount`](#replicaCount) separately.

- [Prepare your values files](#setup)
- [Cloudflare account](#account)
- [Controller](#controller)
- [Controller pods](#controller-pods)
- [Connectors](#connectors)
- [Health probes](#probes)
- [Metrics](#metrics)

<a id="setup"></a>

## Prepare your values files

Start with the [installation requirements](/docs/install/#requirements) and save your [Cloudflare settings](#account) in `values-private.yaml`. You can try any example below by adding one `-f` flag to the [Helm command](/docs/install/#oci-chart) for each extra file. For example, `-f values-private.yaml -f values-ha.yaml` adds a standby controller while keeping your account settings.

Each setting title links to its exact key. Dots show how to nest the fields in YAML. For example, [`cloudflare.accountId`](#cloudflare.accountId) goes under `cloudflare`.

<a id="account"></a>

## Cloudflare account

Use a token scoped to the account and zones the controller manages. The [credential setup](/docs/install/#credentials) shows the required permissions and how to create a Secret in the release namespace.

{{helm-values}}

<a id="cloudflare"></a>

### `cloudflare`

Groups the Cloudflare account, API credential, and DNS zone settings.

<a id="cloudflare.accountId"></a>

### `cloudflare.accountId`

Default `""`

Required. Cloudflare account ID used for tunnel creation and cleanup.

<a id="cloudflare.apiToken"></a>

### `cloudflare.apiToken`

Default `""`

Creates a Secret containing the supplied token. Helm stores this value in its release data. Set exactly one of this key and [`cloudflare.existingSecret.name`](#cloudflare.existingSecret.name).

<a id="cloudflare.existingSecret"></a>

### `cloudflare.existingSecret`

References a Secret in the release namespace and keeps the token out of Helm values. The controller reads it at startup. When you [rotate the API token](/docs/operations/#rotate-the-cloudflare-api-token), restart the controller and test the new permissions before revoking the old token.

<a id="cloudflare.existingSecret.name"></a>

### `cloudflare.existingSecret.name`

Default `""`

Name of the existing Secret. Required when [`cloudflare.apiToken`](#cloudflare.apiToken) is empty.

<a id="cloudflare.existingSecret.key"></a>

### `cloudflare.existingSecret.key`

Default `api-token`

Secret data key holding the token. Supply a nonempty key when using an existing Secret.

<a id="cloudflare.zones"></a>

### `cloudflare.zones`

Default `{}`

Map of DNS zone names to Cloudflare zone ID strings. For each hostname it manages, `cf-gateway` uses the most specific matching zone. For example, `notes.home.example.com` uses `home.example.com` if both that zone and `example.com` are listed. With an empty map, DNS reconciliation reports `no configured Cloudflare zone` for each managed hostname.

Follow the [zone retirement steps](/docs/operations/#retire-zone) before revoking token access.

See [Multiple domains](/docs/multiple-domains/) for a three-zone configuration with one Gateway and one tunnel.

<a id="controller"></a>

## Controller

With multiple controller replicas, another pod can take over if the leader goes down. This example spreads pods across nodes and sets a disruption budget for voluntary evictions. Adjust the selector labels if your chart or release name differs. `ScheduleAnyway` prefers spreading and can still place replicas together when capacity is limited.

{{helm-ha}}

<a id="replicaCount"></a>

### `replicaCount`

Default `1`

Number of controller pods. Leader election runs even with one replica because old and new pods can overlap during a rolling update. Only the leader reconciles Gateways. The Lease lives in the release namespace and takes the GatewayClass name. Use [`cloudflared.replicas`](#cloudflared.replicas) to scale tunnel connections.

<a id="logLevel"></a>

### `logLevel`

Default `info`

Sets the controller’s minimum log level. Use `info` for changes to tunnels and DNS records, `warn` for warnings such as conflicts, or `error` for errors only. Choose `debug` to include reconciliation decisions and timing.

To [trace a cutover](/docs/operations/#cutover-404), add `--set logLevel=debug` to your usual Helm upgrade command. Keep the logs private and return to `info` when you’re done. Connector logs have a separate setting, [`cloudflared.run.logLevel`](#cloudflared.run.logLevel).

<a id="podDisruptionBudget"></a>

### `podDisruptionBudget`

Controls voluntary evictions of controller pods during operations such as node drains. The controller manages a separate budget for each [Gateway’s connectors](#cloudflared.replicas).

<a id="podDisruptionBudget.enabled"></a>

### `podDisruptionBudget.enabled`

Default `false`

Creates a controller PodDisruptionBudget when enabled.

<a id="podDisruptionBudget.minAvailable"></a>

### `podDisruptionBudget.minAvailable`

Default `1`

Minimum available controller pods for voluntary evictions when the budget is enabled. Use a count or a quoted percentage. A budget of one with one replica can block a node drain.

<a id="gatewayClass"></a>

### `gatewayClass`

Configures the cluster-scoped GatewayClass that the chart creates for `cf-gateway`. Leave its `spec.parametersRef` unset.

<a id="gatewayClass.name"></a>

### `gatewayClass.name`

Default `cf-gateway`

Set your Gateways’ `spec.gatewayClassName` to this value. Use a different name per installation in the same cluster. [Clean up Gateways under the old class](/docs/operations/#uninstall) before changing this value or uninstalling the release.

<a id="clusterDomain"></a>

### `clusterDomain`

Default `cluster.local`

Set this to your cluster’s Kubernetes DNS suffix. The controller uses it to form the default TLS server name for HTTPS connections to ClusterIP Services, such as `notes.default.svc.cluster.local`. To use a different certificate name on an HTTPRoute, set `cf-gateway.dev/origin-server-name` on the route. The [backend TLS guide](/docs/backend-tls/) shows how to verify a Service with a private CA.

<a id="nameOverride"></a>

### `nameOverride`

Default `""`

Replaces the chart name used in generated resource names and the `app.kubernetes.io/name` selector label. With `nameOverride=cloudflared`, generated names include `cloudflared`, but the controller keeps `app.kubernetes.io/name=cf-gateway` to separate it from connectors. If an existing controller Deployment selects `cloudflared`, recreate it to change its immutable selector.

<a id="fullnameOverride"></a>

### `fullnameOverride`

Default `""`

Replaces the generated resource name, which normally combines the release and chart names. The chart truncates the name to 63 characters and strips a trailing hyphen. Choose name overrides when installing, since changing them can create differently named Kubernetes objects on upgrade.

<a id="serviceAccount"></a>

### `serviceAccount`

Controls the dedicated ServiceAccount used by the controller and its chart-managed RBAC bindings.

<a id="serviceAccount.create"></a>

### `serviceAccount.create`

Default `true`

Creates a ServiceAccount in the release namespace. Set to `false` to supply a dedicated existing ServiceAccount.

<a id="serviceAccount.name"></a>

### `serviceAccount.name`

Default `""`

Uses the generated full name when creation is enabled and this value is empty. Required when creation is disabled. The chart rejects the Kubernetes `default` ServiceAccount.

<a id="controller-pods"></a>

## Controller pods

These values configure the controller Deployment in the release namespace. For per-Gateway connector pod settings, see [`cloudflared.podSpec`](#cloudflared.podSpec).

<a id="image"></a>

### `image`

Groups the controller container image repository, tag, and pull policy.

<a id="image.repository"></a>

### `image.repository`

Default `ghcr.io/patrickdappollonio/cf-gateway`

Controller image repository. Supply the repository path and set the tag separately.

<a id="image.tag"></a>

### `image.tag`

Default `""`

Leave empty to use the chart’s `appVersion`. Use a compatible controller version when overriding the tag.

<a id="image.pullPolicy"></a>

### `image.pullPolicy`

Default `IfNotPresent`

Kubernetes image pull policy for the controller container.

<a id="imagePullSecrets"></a>

### `imagePullSecrets`

Default `[]`

List of Secret references by `name` for pulling the controller image. Create the Secrets in the release namespace.

<a id="podAnnotations"></a>

### `podAnnotations`

Default `{}`

Extra controller pod annotations, supplied as a map of string values.

<a id="podLabels"></a>

### `podLabels`

Default `{}`

Extra controller pod labels. The chart ignores overrides for `app.kubernetes.io/name` and `app.kubernetes.io/instance` because these labels identify the controller pods.

<a id="podSecurityContext"></a>

### `podSecurityContext`

Kubernetes PodSecurityContext for the controller pods.

<a id="podSecurityContext.runAsNonRoot"></a>

### `podSecurityContext.runAsNonRoot`

Default `true`

Requires the controller to run with a non-root UID.

<a id="podSecurityContext.seccompProfile"></a>

### `podSecurityContext.seccompProfile`

Pod-level seccomp profile for the controller.

<a id="podSecurityContext.seccompProfile.type"></a>

### `podSecurityContext.seccompProfile.type`

Default `RuntimeDefault`

Uses the container runtime’s default seccomp profile.

<a id="securityContext"></a>

### `securityContext`

Kubernetes SecurityContext for the controller container.

<a id="securityContext.allowPrivilegeEscalation"></a>

### `securityContext.allowPrivilegeEscalation`

Default `false`

Controls whether the controller process can gain additional privileges.

<a id="securityContext.readOnlyRootFilesystem"></a>

### `securityContext.readOnlyRootFilesystem`

Default `true`

Mounts the controller’s root filesystem read-only.

<a id="securityContext.capabilities"></a>

### `securityContext.capabilities`

Linux capability configuration for the controller container.

<a id="securityContext.capabilities.drop"></a>

### `securityContext.capabilities.drop`

Default `[ALL]`

List of capabilities to remove from the controller container.

<a id="resources"></a>

### `resources`

Default `{}`

Controller container resource requests and limits.

<a id="nodeSelector"></a>

### `nodeSelector`

Default `{}`

Node label map that limits where controller pods can schedule.

<a id="tolerations"></a>

### `tolerations`

Default `[]`

Taints that controller pods may tolerate.

<a id="affinity"></a>

### `affinity`

Default `{}`

Node affinity, pod affinity, or anti-affinity rules for the controller.

<a id="topologySpreadConstraints"></a>

### `topologySpreadConstraints`

Default `[]`

List of rules for distributing controller pods across nodes or zones. Use a selector matching this release’s controller pods and check that the cluster offers enough eligible domains for the chosen constraints.

<a id="priorityClassName"></a>

### `priorityClassName`

Default `""`

Name of an existing Kubernetes PriorityClass for the controller pods.

<a id="terminationGracePeriodSeconds"></a>

### `terminationGracePeriodSeconds`

Default `30`

Seconds Kubernetes allows for controller pod shutdown. Set connector shutdown time in [`cloudflared.podSpec`](#cloudflared.podSpec).

<a id="connectors"></a>

## Connectors

Each active Gateway gets its own `cloudflared` Deployment. If your shop and blog share a Gateway, size the replicas for their combined traffic. Spreading replicas across nodes can keep the shared tunnel open during a node outage.

This example requests CPU and memory for each pod. It uses `matchLabelKeys` to count only pods with the same Gateway UID. With `ScheduleAnyway`, Kubernetes prefers separate nodes but can still put replicas together when capacity is tight.

{{helm-connector}}

<a id="cloudflared"></a>

### `cloudflared`

Applies to the connector Deployment the controller creates for each active Gateway in the release namespace.

<a id="cloudflared.image"></a>

### `cloudflared.image`

Default `cloudflare/cloudflared:2026.12.2`

Full connector image. It must support token-based tunnels as a non-root user with a read-only root filesystem. If you override the image, check that it supports every [run parameter](#cloudflared.run) you select.

<a id="cloudflared.replicas"></a>

### `cloudflared.replicas`

Default `2`

Connector pods per Gateway. Set an integer from 1 through 2,147,483,647. The controller creates a per-Gateway PodDisruptionBudget with `minAvailable: 1` for multiple replicas and `minAvailable: 0` for a single replica.

<a id="cloudflared.protocol"></a>

### `cloudflared.protocol`

Default `auto`

Transport from `cloudflared` to Cloudflare. With `auto`, the connector tries `quic` over UDP first and can switch to `http2` over TCP. Both use outbound port `7844`. Set `quic` or `http2` to require one transport.

<a id="cloudflared.run"></a>

### `cloudflared.run`

These [Cloudflare Tunnel run parameters](https://developers.cloudflare.com/tunnel/reference/run-parameters/) apply to every connector in the release. The complete `cloudflared.run` object, including defaults and tags, must fit in 120 KiB when encoded as JSON. If Helm reports that it’s too large, start by trimming [tags](#cloudflared.run.tags).

For JSON logs and a minute to finish active requests during shutdown, save this as `values-run.yaml`. Add `-f values-run.yaml` after `-f values-private.yaml` when installing or upgrading. The extra 15 seconds in the pod’s shutdown window give `cloudflared` time to exit.

```yaml #helm-run values-run.yaml
cloudflared:
  run:
    logOutput: json
    gracePeriod: 1m
    tags:
      environment: production
  podSpec:
    terminationGracePeriodSeconds: 75
```

<a id="cloudflared.run.postQuantum"></a>

### `cloudflared.run.postQuantum`

Default `true`

Requires post-quantum key agreement for QUIC and HTTP/2. With the pinned `cloudflared` version 2026.12.2, [strict mode](https://developers.cloudflare.com/tunnel/reference/run-parameters/#post-quantum) also enables ML-DSA-44 certificate authentication (beta). If either requirement fails, the connector can’t connect.

**Before upgrading**, check that the connector pods can reach `api.cftunnel.com` over HTTPS on TCP port `443`. If you override the image, post-quantum key agreement over HTTP/2 needs version 2026.5.0 or later.

The operator sets this for every Gateway in the release. The default, `true`, requires strict mode on every tunnel. Setting it to `false` lets connectors fall back to classical key agreement while still preferring post-quantum key agreement.

A Gateway owner can require strict mode for their tunnel even when the operator allows fallback. Add this annotation to the Gateway’s metadata.

```yaml #gateway-post-quantum Gateway metadata
metadata:
  annotations:
    cf-gateway.dev/require-post-quantum: "true"
```

To inherit the operator’s setting, use `"false"` or remove the annotation. The controller rejects other values, including an empty string, with `InvalidParameters`. Routes share the Gateway’s tunnel. A route owner can [require a strict Gateway](/docs/post-quantum/#route) without changing its settings.

This only controls the connection from `cloudflared` to Cloudflare. Visitor TLS and connections to origins are unchanged. [Verify the connector rollout](/docs/operations/#post-quantum) after changing either setting. Old pods can still serve traffic after Helm’s `--wait` finishes.

<a id="cloudflared.run.edgeIPVersion"></a>

### `cloudflared.run.edgeIPVersion`

Default `"4"`

Choose `"4"` for IPv4, `"6"` for IPv6, or `auto` to let the connector select the IP version for connections to Cloudflare. Quote numeric values in YAML.

<a id="cloudflared.run.region"></a>

### `cloudflared.run.region`

Default `""`

Leave empty to use Cloudflare’s global network. Set `us` to connect only through US data centers. Check that your firewall allows the US-specific tunnel endpoints.

<a id="cloudflared.run.gracePeriod"></a>

### `cloudflared.run.gracePeriod`

Default `30s`

How long a connector waits for active requests to finish during shutdown. Use a positive Go duration up to `3m`, such as `45s` or `1m30s`. Set `cloudflared.podSpec.terminationGracePeriodSeconds` higher than this duration to leave time for shutdown. The connector pod default is 45 seconds.

<a id="cloudflared.run.retries"></a>

### `cloudflared.run.retries`

Default `5`

Retry limit for connection or protocol errors, from 0 through 255. The delay varies randomly within a window that grows exponentially. At startup, `cloudflared` caps that growth and keeps trying until it connects or you stop it.

<a id="cloudflared.run.logLevel"></a>

### `cloudflared.run.logLevel`

Default `info`

Choose `debug`, `info`, `warn`, `error`, or `fatal`. Debug logs can expose sensitive request URLs and request and response headers. Limit access to those logs and switch back after troubleshooting.

<a id="cloudflared.run.logOutput"></a>

### `cloudflared.run.logOutput`

Default `default`

The default uses the connector’s own format and omits `--output`. For structured logs, choose `json` with [`cloudflared` 2025.6.1 or later](https://developers.cloudflare.com/tunnel/reference/run-parameters/#output).

<a id="cloudflared.run.dnsResolverAddrs"></a>

### `cloudflared.run.dnsResolverAddrs`

Default `[]`

Custom resolvers for the `cloudflared` virtual DNS service. Leave empty for system defaults or supply up to 10 addresses with ports from 1 through 65535, such as `1.1.1.1:53` or `[2606:4700:4700::1111]:53`. Custom addresses require [`cloudflared` 2025.7.0 or later](https://developers.cloudflare.com/tunnel/reference/run-parameters/#dns-resolver-addrs).

HTTP and TCP origin lookups still use the connector pod’s DNS. If an [ExternalName backend](/docs/routing/#externalname) resolves to the wrong address, check the pod’s DNS settings.

<a id="cloudflared.run.tags"></a>

### `cloudflared.run.tags`

Default `{}`

Attach labels to identify connectors. Keys and values must be nonempty strings containing only ASCII letters, digits, dots, underscores, or hyphens. Keep secrets out of tags.

<a id="cloudflared.podSpec"></a>

### `cloudflared.podSpec`

Default `{}`

Partial PodSpec applied to every connector Deployment. Supported pod fields are `affinity`, `nodeSelector`, `tolerations`, `priorityClassName`, `topologySpreadConstraints`, `imagePullSecrets`, `terminationGracePeriodSeconds`, `containers`, `securityContext`, and `runtimeClassName`. Connector termination grace defaults to 45 seconds.

For container overrides, provide a single entry named `cloudflared` with `resources`, `imagePullPolicy`, or `securityContext`. The controller owns the connector image, arguments, tunnel credential, ports, and readiness probe. It rejects sidecars, volumes, and host networking, and enforces non-root execution, runtime-default seccomp, and a read-only root filesystem.

<a id="probes"></a>

## Health probes

The controller exposes both endpoints on its named `health` port, `8081`.

<a id="livenessProbe"></a>

### `livenessProbe`

Kubernetes liveness probe for the controller process.

<a id="livenessProbe.httpGet"></a>

### `livenessProbe.httpGet`

HTTP GET action used for the controller’s liveness probe.

<a id="livenessProbe.httpGet.path"></a>

### `livenessProbe.httpGet.path`

Default `/healthz`

Path of the liveness endpoint.

<a id="livenessProbe.httpGet.port"></a>

### `livenessProbe.httpGet.port`

Default `health`

Named port or number used to reach the liveness endpoint.

<a id="livenessProbe.initialDelaySeconds"></a>

### `livenessProbe.initialDelaySeconds`

Default `10`

Seconds after container start before liveness checks begin.

<a id="livenessProbe.periodSeconds"></a>

### `livenessProbe.periodSeconds`

Default `10`

Seconds between liveness checks.

<a id="readinessProbe"></a>

### `readinessProbe`

Kubernetes readiness probe for the controller. The endpoint checks whether the controller’s Kubernetes cache has synchronized. If the controller is ready but a hostname is unreachable, [check the Gateway, route and connectors](/docs/operations/#troubleshooting).

<a id="readinessProbe.httpGet"></a>

### `readinessProbe.httpGet`

HTTP GET action used for the controller’s readiness probe.

<a id="readinessProbe.httpGet.path"></a>

### `readinessProbe.httpGet.path`

Default `/readyz`

Path of the readiness endpoint.

<a id="readinessProbe.httpGet.port"></a>

### `readinessProbe.httpGet.port`

Default `health`

Named port or number used to reach the readiness endpoint.

<a id="readinessProbe.initialDelaySeconds"></a>

### `readinessProbe.initialDelaySeconds`

Default `5`

Seconds after container start before readiness checks begin.

<a id="readinessProbe.periodSeconds"></a>

### `readinessProbe.periodSeconds`

Default `10`

Seconds between readiness checks.

<a id="metrics"></a>

## Metrics

Use `serviceMonitor` to watch the controller and `connectorServiceMonitor` to watch the pods that carry your traffic. Install the Prometheus Operator ServiceMonitor CRD before enabling either one. Configure Prometheus to discover ServiceMonitors in the release namespace and add any labels its selector requires.

{{helm-monitoring}}

<a id="service"></a>

### `service`

Configures the controller’s ClusterIP Service for its `/metrics` endpoint.

<a id="service.annotations"></a>

### `service.annotations`

Default `{}`

Extra annotations on the controller metrics Service.

<a id="service.port"></a>

### `service.port`

Default `8080`

Service port that forwards to the controller’s named `metrics` port on container port `8080`.

<a id="serviceMonitor"></a>

### `serviceMonitor`

Controls the optional Prometheus Operator ServiceMonitor for controller metrics.

<a id="serviceMonitor.enabled"></a>

### `serviceMonitor.enabled`

Default `false`

Creates a ServiceMonitor that discovers the controller metrics Service and scrapes `/metrics`.

<a id="serviceMonitor.labels"></a>

### `serviceMonitor.labels`

Default `{}`

Extra metadata labels on the controller ServiceMonitor, for matching the Prometheus selector.

<a id="serviceMonitor.interval"></a>

### `serviceMonitor.interval`

Default `""`

Controller metrics scrape interval, for example `30s`. When empty, the chart omits the interval and Prometheus uses its configured default.

<a id="connectorServiceMonitor"></a>

### `connectorServiceMonitor`

The headless Service selects pods in the release namespace with `app.kubernetes.io/name: cloudflared` and `app.kubernetes.io/instance` set to the Helm release name. The controller adds these labels to each connector pod template.

<a id="connectorServiceMonitor.enabled"></a>

### `connectorServiceMonitor.enabled`

Default `false`

Creates the headless Service and its ServiceMonitor, which scrapes `/metrics` on the selected pods.

<a id="connectorServiceMonitor.labels"></a>

### `connectorServiceMonitor.labels`

Default `{}`

Extra metadata labels on the connector ServiceMonitor, for matching the Prometheus selector.

<a id="connectorServiceMonitor.interval"></a>

### `connectorServiceMonitor.interval`

Default `""`

Connector metrics scrape interval, for example `30s`. When empty, the chart omits the interval and Prometheus uses its configured default.

<a id="connectorServiceMonitor.port"></a>

### `connectorServiceMonitor.port`

Default `2000`

Port declared on the headless Service. Its target remains the connector’s named `metrics` port on container port `2000`.
