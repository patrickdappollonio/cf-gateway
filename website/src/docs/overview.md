---
label: Overview
position: 10
url: /docs/
description: How cf-gateway connects Kubernetes Gateway API to Cloudflare Tunnel.
---

# How `cf-gateway` works

`cf-gateway` gives an app in your private Kubernetes cluster a public HTTPS address. Your server opens an encrypted outbound tunnel to Cloudflare, so you don’t need a public IP address or open inbound ports on your router.

- [Request flow](#request-flow)
- [Homelabs](#homelabs)
- [Resource ownership](#resource-ownership)
- [Where to start](#where-to-start)

`cf-gateway` is a Kubernetes Gateway API controller. You give it a Gateway and an HTTPRoute that says where to send requests for `notes.example.com/notes`. It sets up a Cloudflare Tunnel, creates the DNS record by default and starts `cloudflared` in your cluster.

<a id="request-flow"></a>

## Request flow

You’re at the grocery store and your shopping list is in a notes app running on your server at home. You open `https://notes.example.com/notes/today` on your phone.

![DNS points notes.example.com to Cloudflare. Your phone’s HTTPS connection ends at the edge. The request crosses NAT over an encrypted tunnel opened by cloudflared, which forwards it to the notes Service over HTTP on port 8080.](/assets/request-flow.png)

First, your phone looks up `notes.example.com` in DNS and gets a Cloudflare IP address. The proxied CNAME that `cf-gateway` created in your zone tells Cloudflare which tunnel serves that hostname.

Your browser connects to Cloudflare over HTTPS. Cloudflare terminates TLS at the edge and can read the request. That’s why the Gateway in the [notes example](/docs/routing/#http-route) uses an HTTP listener on port `80` even though your browser shows `https://`.

Cloudflare sends the request through the encrypted tunnel to a **connector**, a copy of `cloudflared` running in your cluster. The connector matches the hostname and the `/notes` prefix to find the **origin**, the server that will answer the request.

By default, the connector uses plain HTTP for the last hop. Here it sends the full path, `/notes/today`, to the `notes` Service’s primary ClusterIP on port `8080`. You can [use HTTPS for that connection](/docs/backend-tls/) too.

What happens if you mistype the address? In the [route demo](/#trace), change the path to `/notes-old`. It falls outside the `/notes` prefix, so the tunnel returns `404`. Now choose `other.example.com`. This time there’s no DNS record in the demo to send you to the tunnel.

<a id="homelabs"></a>

## Homelabs behind NAT or CGNAT

The connectors open long-lived outbound connections from your server to Cloudflare. Requests travel back over those connections, so your phone can reach the app even if your ISP shares a public IP address among several homes. The [homelab guide](/docs/homelabs/) shows which outbound connections to allow.

If the shopping list is just for your household, decide who can sign in before you publish it.

> [!WARNING]
> **Public by default**
>
> **Anyone on the Internet can reach a published web app through Cloudflare by default.** To keep your app private, [set up Cloudflare Access](/docs/access/) for its exact hostname and save an Allow policy limited to your users *before* applying the HTTPRoute. Add `cf-gateway.dev/access` to the route so `cloudflared` also checks each request.

<a id="resource-ownership"></a>

## Resource ownership

Say you’d like to publish a calendar alongside your notes. Attach a second route to the same Gateway to share the tunnel. You can take the calendar offline by removing its route. Deleting the Gateway takes both apps offline, so give the calendar its own Gateway if you want to manage its tunnel separately.

GatewayClass
: The Helm chart creates the `cf-gateway` class by default. Its controller name is `cf-gateway.dev/controller`. Changes affect existing Gateways too. If you delete the class or add an unsupported `parametersRef`, the controller shuts down their connectors and removes their tunnels.
Gateway
: Each accepted Gateway gets its own remotely managed tunnel named `cfg-<Gateway UID>`.
Route
: An [HTTPRoute or TCPRoute](/docs/routing/) attaches to a Gateway listener and points to a Service.
Connector resources
: `cf-gateway` manages the connector workloads and credentials in the Helm release namespace. The pods there need network access to your Services. For an [ExternalName Service](/docs/routing/#externalname), they also need to resolve and reach the approved target.

<a id="where-to-start"></a>

## Where to start

To try this from your phone, follow [Tunnel from your laptop](/docs/kind/). The sample app serves a fixed greeting, so you can try it without sharing your own notes.

Already have a cluster? Check the [installation requirements](/docs/install/#requirements), set up [Cloudflare credentials](/docs/install/#credentials) and [install with Helm](/docs/install/#oci-chart). Then try the [HTTPRoute example](/docs/routing/#http-route).

Either way, once DNS and the tunnel are ready, you should see `Hello from cf-gateway`. If you get stuck, [check the Gateway and route status](/docs/operations/#troubleshooting).
