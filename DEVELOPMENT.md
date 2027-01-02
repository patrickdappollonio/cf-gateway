# Development

## Build and run from a checkout

Use Go 1.27 or later to build the controller binary.

```sh
go build -o cf-gateway ./cmd/cf-gateway
```

For a cluster running your local build, use the Gateway API CRDs, Cloudflare Secret and `values-private.yaml` from the [installation guide](README.md#install).

From a source checkout, build the controller image and push it to a registry your cluster can pull from. Set `IMAGE_REPOSITORY` to the destination, such as `registry.example.com/team/cf-gateway`. For a private registry, configure the chart's `imagePullSecrets`.

```sh
docker build -t "$IMAGE_REPOSITORY:local" .
docker push "$IMAGE_REPOSITORY:local"
helm upgrade --install cf-gateway ./charts/cf-gateway --namespace cf-gateway \
  -f values-private.yaml --set-string image.repository="$IMAGE_REPOSITORY" \
  --set-string image.tag=local --wait
```

## Tests

[CI](.github/workflows/ci.yml) runs Go, Helm and release checks on pull requests and pushes to `main`. The chart and release tests use Helm, Node.js 22.19 or later, Bash and jq.

```sh
go test ./...
go test -race ./...
go vet ./...
helm lint --strict charts/cf-gateway --set cloudflare.accountId=test --set cloudflare.apiToken=test
npm ci
node --test charts/cf-gateway/tests/render.test.mjs
bash scripts/test-website-release.sh
bash scripts/test-public-release.sh
shellcheck test/e2e/http.sh
```

## GitHub Actions dependencies

Use major version tags such as `actions/checkout@v7` in workflows. [actions.lock](.github/workflows/actions.lock) records the exact commits that GitHub runs.

Install the extension once with `gh extension install github/gh-actions-lock`. After changing action references, run `gh actions-lock --no-narrow` to keep the major tags. Run `gh actions-lock --verify` and review the lockfile changes before committing them with the workflows.

## Manager integration test

The manager test starts a disposable Kubernetes API server and etcd on loopback and uses a fake Cloudflare provider. It keeps one Gateway blocked while checking how another responds to HTTPRoute, ReferenceGrant, Service and Deployment changes. It ignores the current kubeconfig and `USE_EXISTING_CLUSTER`.

On first use, envtest downloads Kubernetes 1.37.0 test binaries into the local setup-envtest cache. The standard Gateway API CRDs come from the module pinned in `go.mod`. Run the same check as CI from the repository root.

```sh
GATEWAY_API_DIR="$(go list -f '{{.Module.Dir}}' sigs.k8s.io/gateway-api/apis/v1)" \
  go test -tags=integration -count=1 -timeout=2m ./internal/controller
```

## Live HTTP test

The [live HTTP test](test/e2e/http.sh) requires a running kind cluster with the CRDs and a working Helm installation of the controller. It uses Bash, kind, kubectl, curl, an explicit kubeconfig with the `kind-<name>` context, and an unused hostname in a zone watched by the controller. The hostname must be covered by a Cloudflare edge certificate. The controller uses its installed credentials.

```sh
E2E_KUBECONFIG=/absolute/path/to/kind.kubeconfig \
E2E_KIND_CLUSTER=cf-gateway-e2e \
E2E_HOST=cf-gateway-e2e.example.com \
bash test/e2e/http.sh
```

Set `E2E_RELEASE_NAMESPACE`, `E2E_HELM_RELEASE`, or `E2E_GATEWAY_CLASS` if you changed the corresponding Helm defaults. If your local resolver caches NXDOMAIN for a new test hostname while a public DNS-over-HTTPS resolver already returns its records, set `E2E_DOH_URL` to that resolver's HTTPS URL (for example, `https://cloudflare-dns.com/dns-query`). Both the resolver and test hostname still require valid TLS certificates. The test creates a temporary namespace, checks HTTPS forwarding and the path-prefix boundary, updates and removes a route, then waits for Gateway finalization and checks connector resources. It removes the namespace on exit. Use a separate hostname for each concurrent run and allow old DNS state to expire before reusing a hostname.

## OCI release

[The release workflow](.github/workflows/release.yml) runs when you publish a GitHub release tagged `vMAJOR.MINOR.PATCH` with an optional SemVer prerelease suffix. It uses the repository owner's lowercase name for the GHCR package paths, sets the chart and app versions from the tag, and checks the packaged chart renders its matching image. It pushes the Linux amd64 and arm64 images before pushing the chart. The workflow uses the repository's `GITHUB_TOKEN` with package write access.

To package and verify an archive locally with the checkout's default versions, run these commands from the repository root.

```sh
helm package charts/cf-gateway
bash scripts/test-release-chart.sh cf-gateway-0.1.0.tgz ghcr.io/patrickdappollonio/cf-gateway:0.1.0
```

To publish the verified archive manually, first publish the matching controller image and sign in to GHCR with package write access. Helm appends the chart name and version to the destination.

```sh
helm registry login ghcr.io --username "$GITHUB_USER"
helm push cf-gateway-0.1.0.tgz oci://ghcr.io/patrickdappollonio/charts
```

## Website

The site uses static HTML, CSS and JavaScript. Node.js 22.19.0 or later is enough to build, test and preview it.

For live editing, run this from the repository root and open <http://127.0.0.1:4173>.

```sh
npm --prefix website run dev
```

The development server watches the source files, build scripts and bundled card artwork listed in [website/config.mjs](website/config.mjs). It rebuilds the site in a temporary directory. Open pages reload after each successful build. If a build fails, the terminal shows the error and the previous site stays available until you fix it. Development mode leaves `website/dist` untouched.

To share the preview on your tailnet, set `TAILSCALE_IP` to this machine's Tailscale IPv4 address. The server accepts only `127.0.0.1` and addresses in `100.64.0.0/10`.

```sh
npm --prefix website run dev -- --host "$TAILSCALE_IP" --port 18889
```

The development server uses its listening address for canonical links, social metadata, the sitemap and robots.txt. With `--port 0`, it uses the port assigned by the OS. Static builds default to `https://cf-gateway.dev`. To use another origin, set `SITE_ORIGIN` or pass `--origin` to either command. The flag takes precedence and leaves the listening address unchanged. Supply an HTTP or HTTPS origin with an optional port and no credentials, path, query or fragment.

```sh
npm --prefix website run dev -- --origin https://preview.example.com
node website/build.mjs /path/to/output --origin http://127.0.0.1:8080
```

To preview the production files on the same port, stop the development server first.

```sh
npm --prefix website test
npm --prefix website run build
npm --prefix website run preview
```

Open <http://127.0.0.1:4173>. Re-run the build after editing the source. The output in `website/dist` can be served by a static host that supports directory indexes. The build accepts an output path through `node website/build.mjs /path/to/output`.

Use a dedicated output directory without symlinks. Rebuilds use `.cf-gateway-build.json` to remove obsolete files that still match their generated contents. Files from builds before the first manifest are left in place.

The landing page extracts its HTTPRoute from the same YAML used by the routing guide and download. The browser demo represents only that manifest. Instrument Sans is bundled under its SIL Open Font License.

### Editing documentation

Add a file such as `website/src/docs/quick-start.md` and rebuild. The builder publishes it at `/docs/quick-start/` and adds it to the sidebar and sitemap. The homepage uses `website/src/home.html`.

```md
---
label: Quick start
position: 15
description: Publish your first route.
---

# Publish your first route

Follow the [installation guide](/docs/install/).

<a id="verify"></a>

## Verify the route
```

Front matter is optional. Use one unquoted value per line. The label defaults to the plain text of the first level-one heading and the description defaults to the label. Use `section: guides` for walkthroughs or omit it for the default `documentation` section. Within each section, lower numeric positions come first, followed by unnumbered pages in filename order. Set `url` to override the path under `/docs/`, including the trailing slash.

Each page gets a 1200 × 630 PNG under `assets/share/docs/` using its section, first level-one heading and description. The label stands in for a missing heading. Long text wraps to three lines per field and ends with an ellipsis if needed. The bundled font covers Latin text and common punctuation. Unsupported characters appear as `?` in the image.

To supply your own card, set `image` to a local 1200 × 630 PNG path such as `/assets/guide.png` and add `imageAlt` with a description. Social image URLs include a hash of the PNG bytes, including the homepage and custom images. See [Social artwork](website/share/README.md) to preview the template or refresh the bundled assets.

Separate blocks with blank lines. The renderer supports headings through level three, flat lists, links to site paths, fragments and HTTPS URLs, emphasis, inline code and fences of at least three backticks or tildes. Use `sh` for shell commands, `yaml` for manifests and `text` for plain output. See `helm.md` for the Helm reference layout.

For a table of contents, put a bullet list immediately after the title and optional lead paragraph. Each line should contain a single link to a heading on the page, such as `- [Verify the route](#verify)`. The site displays these links below the page actions. Place an empty anchor such as `<a id="verify"></a>` in its own block immediately before the level-two or level-three heading or callout it names. The site moves the ID to the heading.

**Copy for AI agents** starts with the article title and omits front matter and HTML anchors. The build resolves links and images against the page URL, so even a link like `#verify` points back to the right section on the site. Callouts keep their GitHub alert markers. Callout titles and summaries of optional instructions appear in bold.

Standalone examples such as `{{remove}}` expand into fenced `sh` or `yaml` blocks. Captions appear above the fences. Code keeps its literal content, including placeholders and relative paths.

In `routing.md`, the routing layout groups links under `<a id="annotations"></a>` into an index. Put each group name on a line directly above its list of annotation links and leave a blank line between groups. The code headings that follow start individual annotation sections with YAML examples. Use `annotation-` plus the key as each anchor ID. In the Helm reference, use the exact setting name including dots.

To collapse optional instructions, put `<details id="commands"><summary>Plain text label</summary>` and `</details>` in separate blocks around the content. The ID is optional.

Start a callout with `> [!WARNING]`, `> [!NOTE]` or `> [!TIP]`. To replace the default “Warning”, “Note” or “Tip” title, put a bold title on its own quoted line immediately below the marker. The site also accepts a quoted level-three heading there. Quote each paragraph and separate the title and paragraphs with a line containing only `>`. Inline Markdown works in the title and body.

```markdown
> [!WARNING]
> **Public by default**
>
> Set up [Cloudflare Access](/docs/access/) *before* applying the HTTPRoute.
```

### Cloudflare Workers

The `cf-gateway` Worker serves `website/dist` at <https://cf-gateway.dev>. [cloudflare.config.ts](cloudflare.config.ts) defines the domains and static asset handling. Static builds use the production origin by default, including on previews. Set `SITE_ORIGIN` to override it.

To check the deployment locally without uploading files, use Node.js 22.19.0 or later and run the following from the repository root. `npm ci` installs the pinned `cf` CLI and the YAML parser for the chart and workflow tests.

```sh
npm ci
npm --prefix website test
npm --prefix website run build
CF_SEND_TELEMETRY=false npx cf deploy website/dist --dry-run
```

#### Deployment workflows

- [publish.yaml](.github/workflows/publish.yaml) deploys the website to `Production`. Automatic deployments build from the latest stable release tag. Put `[deploy-skip]` in the tagged commit message to skip automatic deployment. Both automatic and manual deployments use the latest stable release for installation instructions and verify public access to its image and chart.
- [check.yaml](.github/workflows/check.yaml) tests and builds pull requests. For same-repository pull requests opened by anyone except Dependabot, it also deploys a Cloudflare preview and posts `https://pr-N.previews.cf-gateway.dev` in a comment, where `N` is the pull request number.
- [preview-cleanup.yaml](.github/workflows/preview-cleanup.yaml) deletes the Cloudflare preview when the pull request closes or merges.

Pushing to `main` or pushing a tag alone does not publish the website. Website deployments have no schedule or cache purge step.

#### Publish a branch or tag

In **Publish website**, select **Run workflow**. Keep **Use workflow from** set to `main` so the workflow and deployment tools come from `main`. In **Branch or tag to deploy**, enter a name from this repository. Leave the default `main` to publish the commit that started the run.

An empty field also selects `main`. For any other name, the workflow looks up the commit once before the build. It stops if the name does not exist or matches both a branch and a tag. Only select code you trust to publish to production.

```sh
# Publish the current website from main.
gh workflow run publish.yaml --ref main

# Publish the website from an older tag with the current deployment tools.
gh workflow run publish.yaml --ref main -f ref=v0.1.0
```

#### First deployment and verification

Preview jobs use deployment tools from the pull request’s base commit. A pull request introducing these workflows to an empty repository can pass the site build but fail at `npm ci` in the preview job. Once the deployment files are on `main`, run the first production deployment before expecting preview URLs.

1. Confirm the `cf-gateway.dev` zone is active in Cloudflare. Check existing domain bindings, routes and redirects for both hostnames in the config. Save their DNS records privately before switching hosts.
2. Open the [website token template](https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=%5B%7B%22key%22%3A%22workers_scripts%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22page%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22account_settings%22%2C%22type%22%3A%22read%22%7D%2C%7B%22key%22%3A%22workers_routes%22%2C%22type%22%3A%22edit%22%7D%2C%7B%22key%22%3A%22cache%22%2C%22type%22%3A%22purge%22%7D%2C%7B%22key%22%3A%22memberships%22%2C%22type%22%3A%22read%22%7D%2C%7B%22key%22%3A%22user_details%22%2C%22type%22%3A%22read%22%7D%5D&accountId=*&mode=zone&zoneId=&name=cf-gateway%20website). Remove Pages Write and Cache Purge, which this site doesn’t use. Check that Workers Scripts Write and Account Settings Read apply only to the owning account and Workers Routes Write only to the `cf-gateway.dev` zone. Keep read access to user details and memberships for account discovery. Store this dedicated website token through the hidden prompt of `gh secret set CLOUDFLARE_TOKEN`. Cleanup runs outside the deployment environments, so use a repository Actions secret. Keep credentials out of files and chat.
3. Publish a stable release. The first production deploy binds both domains. Until then the preview job may fail to obtain a URL. Check that `curl -sSI https://cf-gateway.dev/` returns `200` and `X-Content-Type-Options: nosniff`.
4. **Previews are public until protected.** Enable Zero Trust and open **Workers & Pages → cf-gateway → Access**. Enable [Cloudflare Access](https://developers.cloudflare.com/workers/configuration/cloudflare-access/) for **Previews only**, choose **Cloudflare account** to admit account members, then apply the policy.
5. Check every preview URL without credentials, for example `curl -sSI https://pr-12.previews.cf-gateway.dev/`. Expect a `302` to `*.cloudflareaccess.com`, a `401` or a `403`. A `200` means the preview is public. Retry inconclusive responses after DNS and TLS are ready. Sign in as a member to verify the page and its `X-Robots-Tag: noindex` header.
