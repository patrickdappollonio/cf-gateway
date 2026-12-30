---
label: Tunnel from your laptop
section: guides
position: 5
description: Publish a notes app from a local kind cluster over HTTPS and open it on your phone over cellular.
---

# Tunnel from your laptop

Let’s put a tiny app on your laptop and open it on your phone over cellular. We’ll give it an HTTPS address on your own domain. You can leave your router settings alone.

- [Create a local cluster](#cluster)
- [Install the controller](#install)
- [Publish the notes app](#publish)
- [Try it on your phone](#phone)
- [Remove the tunnel and cluster](#cleanup)

<a id="cluster"></a>

## Create a local cluster

We’ll use [kind](https://kind.sigs.k8s.io/docs/user/quick-start/) to run Kubernetes inside Docker. That gives us a whole cluster we can throw away when we’re done. If you’d like to use a cluster you already have, start with the [installation guide](/docs/install/) and try the [same notes app](/docs/routing/#http-route) there.

Before you start, pick an active DNS zone in your Cloudflare account. On your laptop, start Docker and make sure you have kind, `kubectl`, Helm with OCI support and `curl`. If you’re on a restricted network, check that it allows [outbound tunnel connections](/docs/homelabs/#firewall).

> [!TIP]
> **Keep this terminal open**
>
> The next steps start a separate Bash shell and set `workdir`, `cluster` and `KUBECONFIG` there. Save the directory and cluster name printed below. A new terminal can point to your usual cluster. If you close this one, [restore the shell settings](#resume) before running any more commands.

```sh
bash --norc
```

The next block creates a temporary directory for kind and a kubeconfig just for this cluster. The first two lines of output are worth keeping. They tell you where to find the files and which cluster to come back to if you close the terminal.

```sh
umask 077
workdir=$(mktemp -d /tmp/cf-notes-XXXXXXXX) || exit 1
cd "$workdir" || exit 1
cluster=$(basename "$workdir" | tr '[:upper:]' '[:lower:]')
export KUBECONFIG="$workdir/config"
unset HELM_KUBECONTEXT HELM_KUBEAPISERVER HELM_KUBETOKEN
printf '%s\n' "$workdir" "$cluster"
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --wait 2m
kubectl config current-context
kubectl get nodes
```

Once kind finishes creating the cluster, look at the last two commands’ output. The context should be `kind-` followed by the cluster name you saved, and the node should say `Ready`. If either looks different or cluster creation failed, stop here and check the setup before installing anything.

<a id="install"></a>

## Install the controller

Before you can create a Gateway or an HTTPRoute, Kubernetes needs to recognize those resources. Install the custom resource definitions (CRDs) from the Gateway API v1.7.1 Standard bundle.

{{crds}}

Now let’s give the controller permission to create a tunnel and a DNS record for your app. Follow [Cloudflare credentials](/docs/install/#credentials) in this same shell. Create a token just for this experiment so you can revoke it when you’re done.

Make sure the [API token Secret](/docs/install/#save-the-token-in-kubernetes) exists in the `cf-gateway` namespace on your kind cluster. If you don’t use a secret manager here, use the [Bash prompt](/docs/install/#bash-prompt) in the installation guide. Then save `values-private.yaml` in your temporary directory. Continue through [Install with Helm](/docs/install/#oci-chart) until the GatewayClass check prints `condition met`. Come back here before publishing anything.

<a id="publish"></a>

## Publish the notes app

[Download notes.yaml](/examples/notes.yaml) into your temporary directory and open it in an editor. The file includes both the app and the directions for reaching it. Look for the HTTPRoute near the bottom. It tells the Gateway where to send a request for `/notes`.

Here’s where you get to pick the address you’ll open on your phone. Replace `notes.example.com` with an unused hostname covered by your Cloudflare certificate. If your zone is `example.org`, adding one label directly under it gives you `notes.example.org`.

The sample serves a fixed greeting. You can leave it public or try signing in with Cloudflare Access.

> [!WARNING]
> **Public by default**
>
> Anyone on the Internet can reach this sample once you apply it. For a private app, [configure Cloudflare Access](/docs/access/#application) and an Allow policy for the hostname before applying the route.

### Optional sign-in for notes

If you’re keeping the sample public, [skip ahead to publishing](#apply-notes). Otherwise, follow the [Access setup](/docs/access/#application) with your own notes hostname in place of the guestbook’s. Leave the path blank to protect the whole hostname and allow only your email address.

Copy your [team name and the notes application’s audience tag (AUD)](/docs/access/#identifiers), then come back here. Skip the guestbook and status routes in the Access guide.

In `notes.yaml`, add the [access annotation](/docs/routing/#annotation-access) under the HTTPRoute’s `metadata`, alongside `name` and `namespace`. Replace both placeholders with the values you just copied, keeping the slash between them.

```yaml #notes-access Add to the notes HTTPRoute
  annotations:
    cf-gateway.dev/access: "YOUR_TEAM_NAME/YOUR_NOTES_AUD"
```

<a id="apply-notes"></a>

### Send your first request

Run the `kubectl` commands below to deploy the app and wait for the Gateway. For a public route, run the last line too, replacing `notes.example.com` with your hostname and keeping `/notes`. For a private route, skip `curl` so you can sign in from a browser instead.

{{apply}}

In the HTTPRoute status, look under parent `public` for `Accepted=True` and `ResolvedRefs=True`. It can take a little longer for DNS and the tunnel to catch up. If the public route doesn’t return `Hello from cf-gateway` right away, give it a moment and retry the `curl` line. If it still fails, [check the route and Gateway](/docs/operations/#troubleshooting).

<a id="phone"></a>

## Try it on your phone

What would a visitor see from across town? You can find out without leaving your desk. If you have mobile data, switch your phone to cellular for a moment so it’s outside your home network. Any browser on another network works too.

Open a private browser window and visit your HTTPS address, including `/notes`. For the example domain, that’s `https://notes.example.org/notes`.

If you made the route public, you should see the same `Hello from cf-gateway` you saw on your laptop.

If you enabled Access, expect a login prompt or a denial while signed out. Sign in with the email address you allowed to see the greeting. If the greeting appears while you’re signed out, [take the route offline and check Access](/docs/access/#troubleshooting).

That message came all the way back from your laptop through Cloudflare. As long as you want the app to stay available, keep your laptop awake, online and running Docker.

<a id="cleanup"></a>

## Remove the tunnel and cluster

Deleting the local cluster first would leave the tunnel and DNS record in Cloudflare. Let’s give the controller a chance to remove them while it still has the credentials.

<a id="resume"></a>

> [!TIP]
> **Resume in a new terminal**
>
> If you closed the original shell, run `bash --norc` again. Set `workdir` to the saved directory and `cluster` to the saved name. Then run the following commands in that shell. If you still have the original shell, skip this block.

```sh #resume-kind Restore the kind environment
umask 077
cd "${workdir:?}" || exit 1
export KUBECONFIG="$workdir/config"
unset HELM_KUBECONTEXT HELM_KUBEAPISERVER HELM_KUBETOKEN
```

Before resuming or deleting anything, check that the context matches `kind-` followed by your saved cluster name. Stop if it differs or the lookup fails. If you’re resuming the walkthrough, return to the step where you left off.

```sh
kubectl config current-context
```

If you’re ready for cleanup, copy the Gateway UID. You’ll use it to find the right tunnel in Cloudflare.

```sh
kubectl --kubeconfig "${KUBECONFIG:?}" --context "kind-${cluster:?}" -n cf-gateway-demo get gateway public -o custom-columns=UID:.metadata.uid
```

With the controller still running and its token active, delete the Gateway. Kubernetes keeps the Gateway around while the controller stops the connectors and removes the managed DNS record and tunnel.

```sh
kubectl --kubeconfig "${KUBECONFIG:?}" --context "kind-${cluster:?}" -n cf-gateway-demo delete gateway public --wait=true --timeout=5m
kubectl --kubeconfig "${KUBECONFIG:?}" --context "kind-${cluster:?}" -n cf-gateway-demo get gateway public
```

Here, `NotFound` is the result you want from the last command. Once you see it, confirm in Cloudflare that the hostname’s CNAME and the `cfg-<Gateway UID>` tunnel are gone.

If deletion stalls, keep the cluster and finalizer intact. [Restore account and DNS access](/docs/operations/#dns-cleanup) and check again. If you already removed the controller, follow [recovery after an early uninstall](/docs/operations/#recover-uninstall).

Once you’ve confirmed both are gone, it’s safe to delete the local cluster. Its name should disappear from the list.

```sh
kind delete cluster --name "${cluster:?}" --kubeconfig "${KUBECONFIG:?}"
kind get clusters
```

Back in Cloudflare, revoke the token you created for the walkthrough. If you set up an Access application and policy just for notes, you can remove those too.

Run `exit` to return to your usual shell and Kubernetes settings. You can now remove the temporary directory you saved at the start, including its kubeconfig, private values and any token file you created there.
