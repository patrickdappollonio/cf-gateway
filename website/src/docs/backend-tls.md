---
label: Backends via HTTPS
section: guides
position: 60
description: Issue a certificate for the notes app with cert-manager and verify the last HTTPS connection with a BackendTLSPolicy.
---

# Verify HTTPS from `cloudflared` to your app

When you open the [notes app](/docs/kind/#publish) over HTTPS, your browser checks the certificate Cloudflare presents at the edge. How can you check that the connector reached the right app inside your cluster? We’ll give notes its own certificate and ask `cloudflared` to verify it on every new TLS connection.

- [Choose the name on the certificate](#name)
- [Issue a certificate for notes](#issue)
- [Serve the greeting over HTTPS](#serve)
- [Check the name locally](#verify)
- [Publish the route](#publish)
- [Check the connection](#status)
- [Renew or replace certificates](#rotation)
- [Check which CAs the connectors use](#check-ca-rollout)
- [Remove the demo](#cleanup)

<a id="name"></a>

## Choose the name on the certificate

Cloudflare terminates HTTPS at the edge, where it can read your request, and sends it through an encrypted tunnel to `cloudflared`. In the original notes example, the connector sends the request to the app over plain HTTP.

We’ll use HTTPS for that last connection too. The connector will check the app’s certificate. The app won’t ask for a client certificate, so this is one-way TLS.

Your browser and the connector each check a different name.

- Visitors open `https://secure-notes.example.com/notes`. You’ll pick an unused hostname in your Cloudflare zone before publishing.
- `cloudflared` connects to the Service’s ClusterIP and checks the certificate for `notes.notes-tls.svc.cluster.local`. If your cluster uses a different DNS suffix, replace `cluster.local` throughout this guide.

You can leave the original notes app running. We’ll use a separate namespace and hostname for this copy.

You’ll need a test cluster with [the Gateway API Standard CRDs and `cf-gateway`](/docs/install/), managed DNS for your zone and [cert-manager](https://cert-manager.io/docs/installation/) running. Open a terminal in an empty local directory with `kubectl` and `curl` available.

First, check which cluster your commands will reach.

```sh
kubectl config current-context
```

Once you’ve confirmed it’s your test cluster, create a fresh namespace.

```sh
kubectl create namespace notes-tls
```

Stop if creation fails or the namespace already exists. We’ll keep the demo’s signing key here and delete the whole namespace at the end. Use a namespace where only trusted administrators can read Secrets, create workloads, request certificates or change the policy and its ConfigMaps.

<a id="issue"></a>

## Issue a certificate for notes

We’ll create a small certificate authority (CA) just for this demo. A [SelfSigned issuer](https://cert-manager.io/docs/configuration/selfsigned/) creates the root certificate. Then a [CA issuer](https://cert-manager.io/docs/configuration/ca/) uses that root to sign the app’s certificate. Both issuers are local to `notes-tls`.

Save this as `certificates.yaml`. Look for `dnsNames` on the last Certificate. That’s where cert-manager gets the DNS subject alternative name (SAN) that the connector will check.

```yaml #notes-certificates certificates.yaml
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: bootstrap
  namespace: notes-tls
spec:
  selfSigned: {}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: notes-root
  namespace: notes-tls
spec:
  isCA: true
  commonName: Notes demo root
  duration: 8760h
  secretName: notes-root
  issuerRef:
    name: bootstrap
    kind: Issuer
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata:
  name: notes-ca
  namespace: notes-tls
spec:
  ca:
    secretName: notes-root
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: notes-server
  namespace: notes-tls
spec:
  secretName: notes-server
  dnsNames:
    - notes.notes-tls.svc.cluster.local
  issuerRef:
    name: notes-ca
    kind: Issuer
```

Apply the file and wait for both certificates. If either times out, use `kubectl -n notes-tls describe certificate` to check the events before continuing.

```sh
kubectl apply -f certificates.yaml
kubectl -n notes-tls wait --for=condition=Ready \
  certificate/notes-root certificate/notes-server --timeout=3m
```

The `notes-server` Secret now holds the certificate and key the app will use. To verify that certificate, the connector needs a copy of the public root.

Extract just `tls.crt` from `notes-root` and put it under the key `ca.crt` in a ConfigMap in the Service’s namespace. Keep both private keys in their Secrets.

```sh
kubectl -n notes-tls get secret notes-root \
  -o go-template='{{index .data "tls.crt" | base64decode}}' > ca.crt &&
kubectl -n notes-tls create configmap notes-trust --from-file=ca.crt
```

<a id="serve"></a>

## Serve the greeting over HTTPS

Let’s bring back the greeting from [notes.yaml](/examples/notes.yaml). This time NGINX reads the server certificate and key from a read-only volume and listens on port `8443`. The Service offers HTTPS on port `443`.

Save this as `app.yaml`. At the bottom, the [BackendTLSPolicy](https://gateway-api.sigs.k8s.io/reference/api-types/policy/backendtlspolicy/) targets the Service port named `https`. Its `hostname` tells `cloudflared` which name to send during the TLS handshake and check against the certificate.

> [!NOTE]
> **Trust the demo root alongside the default CAs**
>
> The ConfigMap reference requires `cf-gateway.dev/ca-pool: append` under `spec.options`. This lets [`cloudflared` add the root](https://developers.cloudflare.com/tunnel/reference/origin-parameters/#capool) to its default trust pool. A certificate for the same name signed by another trusted CA can still pass. If you need to trust **only** your CA, this setup won’t provide that guarantee.
>
> For an app whose certificate already chains to a default root, use `wellKnownCACertificates: System` under `validation` in place of `caCertificateRefs` and omit `options`.

```yaml #notes-app app.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: notes
  namespace: notes-tls
data:
  default.conf: |
    server {
      listen 8443 ssl;
      ssl_certificate /etc/notes/tls.crt;
      ssl_certificate_key /etc/notes/tls.key;
      location / {
        default_type text/plain;
        return 200 "Hello from cf-gateway\n";
      }
    }
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: notes
  namespace: notes-tls
spec:
  selector:
    matchLabels:
      app: notes
  template:
    metadata:
      labels:
        app: notes
    spec:
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: nginx
          image: nginxinc/nginx-unprivileged:stable-alpine
          securityContext:
            allowPrivilegeEscalation: false
            capabilities:
              drop: [ALL]
          ports:
            - name: https
              containerPort: 8443
          readinessProbe:
            httpGet:
              scheme: HTTPS
              path: /notes
              port: https
          volumeMounts:
            - name: config
              mountPath: /etc/nginx/conf.d
              readOnly: true
            - name: server
              mountPath: /etc/notes
              readOnly: true
      volumes:
        - name: config
          configMap:
            name: notes
        - name: server
          secret:
            secretName: notes-server
---
apiVersion: v1
kind: Service
metadata:
  name: notes
  namespace: notes-tls
spec:
  selector:
    app: notes
  ports:
    - name: https
      port: 443
      targetPort: https
      appProtocol: https
---
apiVersion: gateway.networking.k8s.io/v1
kind: BackendTLSPolicy
metadata:
  name: notes
  namespace: notes-tls
spec:
  options:
    cf-gateway.dev/ca-pool: append
  targetRefs:
    - group: ""
      kind: Service
      name: notes
      sectionName: https
  validation:
    hostname: notes.notes-tls.svc.cluster.local
    caCertificateRefs:
      - group: ""
        kind: ConfigMap
        name: notes-trust
```

What if another policy covers all of `notes`? The policy for the named port takes precedence over the one for the whole Service. Among policies with the same target, the oldest wins. If the selected policy is invalid, the controller blocks traffic to the backend.

Why keep `appProtocol: https`? The selected policy enforces verified HTTPS with its own hostname, overriding the route’s `backend-protocol`, `origin-server-name`, `match-sni-to-host`, `no-tls-verify` and `proxy-ssl-verify` settings. An incompatible Service protocol such as `http` still fails.

If the selected policy disappears or stops matching the port, another policy can take over. If none applies, [ordinary routing settings](/docs/routing/#backend-tls-policy) apply again. Those can allow plain HTTP or skip verification. Keep the explicit HTTPS protocol and remove unsafe overrides. [Withdraw the routes](/docs/operations/#withdraw-tls-routes) before deleting or retargeting the policy or renaming the port.

```sh
kubectl apply -f app.yaml
kubectl -n notes-tls rollout status deployment/notes --timeout=2m
```

<a id="verify"></a>

## Check the name locally

Once the rollout finishes, you can check the certificate before publishing the app. Forward a local port to the Service and leave this command running.

```sh
kubectl -n notes-tls port-forward service/notes 8443:443
```

In a second terminal, open the directory containing `ca.crt`. The certificate names `notes.notes-tls.svc.cluster.local`, so we’ll keep that name in the URL. The `--resolve` option tells `curl` to connect to `127.0.0.1` for this test.

```sh
curl --noproxy '*' --cacert ca.crt \
  --resolve notes.notes-tls.svc.cluster.local:8443:127.0.0.1 \
  https://notes.notes-tls.svc.cluster.local:8443/notes
```

You should see `Hello from cf-gateway`. To see what a name mismatch looks like, change the first `notes` to `wrong` in both hostnames and try again. Keep `/notes` as it is. You’re reaching the same server and trusting the same root, so `curl` should fail specifically on the name.

Return to the first terminal and stop the port forward with Ctrl+C.

<a id="publish"></a>

## Publish the route

Now choose the address you’ll open in your browser. Pick an unused hostname covered by your Cloudflare edge certificate. Save the next file as `route.yaml` and replace `secure-notes.example.com` there and in the public `curl` command. Leave the internal name on the certificate and policy alone.

> [!WARNING]
> **Public by default**
>
> Anyone on the Internet can read the greeting once you publish the route. For a private app, [configure Cloudflare Access](/docs/access/) and save an Allow policy for the hostname before applying this file. Add the [access annotation](/docs/routing/#annotation-access) to the HTTPRoute so the connector also checks each request.

```yaml #notes-public route.yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: public
  namespace: notes-tls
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
  name: notes
  namespace: notes-tls
spec:
  parentRefs:
    - name: public
      sectionName: web
  hostnames:
    - secure-notes.example.com
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /notes
      backendRefs:
        - name: notes
          port: 443
```

The Gateway still listens for HTTP on port `80` because Cloudflare handles HTTPS for visitors. Look at `backendRefs` to see where the policy comes in. Port `443` selects the Service port named `https`, the one we chose in the BackendTLSPolicy.

```sh
kubectl apply -f route.yaml
```

<a id="status"></a>

## Check the connection

Now that a route uses the Service, look for Gateway `public` under the policy’s `status.ancestors` and the route’s `status.parents`. Both should show `Accepted=True` and `ResolvedRefs=True`.

```sh
kubectl -n notes-tls get backendtlspolicy notes -o yaml
kubectl -n notes-tls get httproute notes -o yaml
kubectl -n notes-tls describe gateway public
```

Once the Gateway reports `Programmed=True` and DNS resolves, try the full trip through Cloudflare. This time you can leave out `--cacert`. Your browser or `curl` checks Cloudflare’s public certificate, and the connector checks the private one inside the cluster.

If you enabled Access, open the URL in a browser and sign in. For a public route, run the command below.

```sh
curl -i https://secure-notes.example.com/notes
```

Look for a `200` and the same greeting.

A policy can pass its configuration checks even when the app serves an expired certificate or the wrong name. A failed handshake can produce a `5xx` response. [Check the connector logs](/docs/operations/#troubleshooting) for certificate errors and repeat the local check.

If the policy shows `ResolvedRefs=False`, check the ConfigMap name, namespace and PEM certificates in `ca.crt`. Keep verification enabled while you fix the cause.

<a id="rotation"></a>

## Renew or replace certificates

When cert-manager [renews the server certificate](https://cert-manager.io/docs/usage/certificate/), it updates `notes-server`. This NGINX configuration reads the files at startup. Once the Secret has the new certificate, restart the app and repeat the local and public checks.

```sh
kubectl -n notes-tls rollout restart deployment/notes
kubectl -n notes-tls rollout status deployment/notes --timeout=2m
```

If you keep the demo running, plan for [CA rotation](https://cert-manager.io/docs/configuration/ca/) well before the root renews or expires. The copy in `notes-trust` won’t update when the root Secret changes. Changing that Secret alone won’t reissue the app’s certificate either.

### Rotate the root

A change to the CA bundle replaces the Gateway’s connector pods. Plan for two rollouts.

- **Adding the new root.** Keep serving the old certificate. Existing connectors can continue to verify it while the new ones start, as long as the controller can confirm that every mounted bundle contains only roots you still trust. Otherwise, requests can return `503`.
- **Removing the old root.** Allow for an interruption. Routes using the bundle can return `503` until the old connectors are gone and the updated tunnel rules reach the new ones. Changes take time to propagate, so editing the ConfigMap doesn’t revoke trust immediately.

> [!WARNING]
> **Long-lived connections can drop during either rollout**
>
> Even with extra pods starting first, retiring a connector can disconnect WebSocket and TCP sessions on **any** route sharing that Gateway. Plan for clients to reconnect. Give session-sensitive apps a dedicated Gateway with its own connectors and no shared rotating CA bundles.

1. Create a second root and CA issuer with new names and a separate signing Secret. Save both public roots in your local `ca.crt` as consecutive PEM certificates. Update `notes-trust` from that file.
2. [Check every connector](#check-ca-rollout) for the two-root bundle. Repeat the [public request](#status) with the old certificate. Wait for both checks to pass before switching issuers.
3. Point the `notes-server` Certificate’s `issuerRef` at the new issuer. Confirm reissuance and restart NGINX as above. Keep just the new public root in your local `ca.crt`. Repeat the [local check](#verify) and public request. Leave both roots in the ConfigMap until every backend serves the new chain.
4. Update `notes-trust` from the file containing just the new root. [Check every connector again](#check-ca-rollout) against that file and repeat the public request before retiring the old issuer and key.

Use this command for the ConfigMap updates in steps 1 and 4.

```sh
kubectl -n notes-tls create configmap notes-trust --from-file=ca.crt \
  --dry-run=client -o yaml | kubectl apply -f -
```

<a id="check-ca-rollout"></a>

## Check which CAs the connectors use

A previous rollout can still look ready. Find the `cfg-<Gateway UID>` Deployment in the Helm release namespace. In its `cf-gateway-ca` volume, check both fields on the **same** `secret.items` entry in the Deployment’s pod template and every active connector pod.

- `path` stays the same. Hash the ConfigMap’s `namespace/name` (`notes-tls/notes-trust`) without a newline. Use the lowercase SHA-256 hex digest followed by `.crt`.
- `key` identifies the contents in an immutable Secret. Hash the normalized PEM bundle the same way and add `.crt`. Keep the first copy of each distinct DER certificate in order, wrap base64 at 64 characters and end each block with one newline.

Wait for that exact Deployment revision to finish. Count only pods that haven’t reached `Failed` or `Succeeded`. You need exactly the desired number, all ready, with no old or terminating connectors. Check that the `cf-gateway.dev/ca-uid` annotation on each pod matches the template and the Gateway reports `Programmed=True` for its current generation.

<details><summary>Check the rollout with Node.js (optional)</summary>

Run this check with Node.js 22 or later from the directory containing the intended `ca.crt`. Adjust the release namespace and Gateway details for each Gateway using the ConfigMap.

```sh #check-ca Check the connector CA bundle
node - <<'NODE'
const { execFileSync } = require('node:child_process');
const { createHash, X509Certificate } = require('node:crypto');
const { readFileSync } = require('node:fs');

const release = 'cf-gateway';
const gateway = ['notes-tls', 'gateway', 'public'];
const caUID = 'cf-gateway.dev/ca-uid';

function fail(message) {
  console.error(message);
  process.exit(1);
}

function kubectl(namespace, ...args) {
  try {
    return execFileSync('kubectl', ['-n', namespace, ...args], { encoding: 'utf8', maxBuffer: Infinity });
  } catch (error) {
    fail(error.message + '\nCheck kubectl access and rollout status, then retry.');
  }
}

function get(namespace, ...args) {
  return JSON.parse(kubectl(namespace, 'get', ...args, '-o', 'json'));
}

function digest(data) {
  return createHash('sha256').update(data).digest('hex') + '.crt';
}

const certs = new Set();
try {
  const end = '-----END CERTIFICATE-----';
  const blocks = readFileSync('ca.crt', 'utf8').trim().split(end);
  if (blocks.pop() || !blocks.length) throw Error('Expected complete PEM certificates.');
  for (const block of blocks) {
    const pem = block.trimStart() + end;
    if (!pem.startsWith('-----BEGIN CERTIFICATE-----')) throw Error('Invalid PEM block.');
    certs.add(new X509Certificate(pem).toString());
  }
} catch (error) {
  fail('Check ca.crt and retry. ' + error.message);
}
const key = digest([...certs].join(''));
const path = digest('notes-tls/notes-trust');
console.log('Expected path and key:', path, key);

function matches(spec) {
  return spec.volumes?.some(volume => volume.name === 'cf-gateway-ca' &&
    volume.secret?.items?.some(item => item.path === path && item.key === key));
}

const uid = get(...gateway).metadata.uid;
const name = 'deployment/cfg-' + uid;
const deployment = get(release, name);
const { generation, annotations } = deployment.metadata;
const revision = annotations?.['deployment.kubernetes.io/revision'];
const template = deployment.spec.template;
const expectedUID = template.metadata.annotations?.[caUID];
if (!revision || !expectedUID || !matches(template.spec) ||
    deployment.status?.observedGeneration !== generation) {
  fail('Wait for the expected bundle in the Deployment, then retry.');
}
kubectl(release, 'rollout', 'status', name, '--revision=' + revision, '--timeout=5m');
const result = get(release, 'pods', '-l', 'cf-gateway.dev/gateway-uid=' + uid);
const pods = (result.items ?? []).filter(p => !['Failed', 'Succeeded'].includes(p.status?.phase));
if (!pods.length || pods.length !== deployment.spec.replicas) {
  fail('Wait for the desired replica count, then retry.');
}
for (const pod of pods) {
  const ready = pod.status?.conditions?.some(c => c.type === 'Ready' && c.status === 'True');
  if (pod.metadata.deletionTimestamp || !ready || !matches(pod.spec) ||
      pod.metadata.annotations?.[caUID] !== expectedUID) {
    fail('Wait for old pods to leave and new pods to be ready, then retry.');
  }
}
const gw = get(...gateway);
if (gw.metadata.uid !== uid || !gw.status?.conditions?.some(c =>
    c.type === 'Programmed' && c.status === 'True' && c.observedGeneration === gw.metadata.generation)) {
  fail('Check Gateway programming, then retry.');
}
if (get(release, name).metadata.generation !== generation) {
  fail('Deployment changed during the check. Retry with the new revision.');
}
console.log('All connectors have the expected bundle and the Gateway is programmed');
NODE
```

</details>

If the rollout stalls, [inspect events and connector logs](/docs/operations/#troubleshooting). Confirm the tunnel rule uses `/etc/cf-gateway/ca/<path>` for `caPool` and [test the public URL](#status).

<a id="cleanup"></a>

## Remove the demo

Check your context again and record the Gateway UID. Keep the controller running with its Cloudflare credentials while it removes the DNS record and tunnel.

```sh
kubectl config current-context
kubectl -n notes-tls get gateway public -o custom-columns=UID:.metadata.uid
```

If the context and Gateway are the ones you used here, delete the Gateway first.

```sh
kubectl -n notes-tls delete gateway public --wait=true --timeout=5m
```

Confirm in Cloudflare that the hostname’s CNAME and the `cfg-<Gateway UID>` tunnel are gone. If deletion stalls, leave the namespace and finalizer intact and [restore account and DNS access](/docs/operations/#dns-cleanup).

After cleanup succeeds, delete the namespace you created for this demo. This also removes the signing key and server Secret.

```sh
kubectl delete namespace notes-tls
```

Remove the local demo files and any Access application you created just for this hostname.
