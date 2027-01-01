import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { cp, mkdtemp, readFile, readdir, rm, unlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { build } from '../build.mjs';
import { buildInputs } from '../config.mjs';
import { renderCard } from '../share/card.mjs';
import { traceRequest } from '../src/assets/routes.mjs';

delete process.env.SITE_ORIGIN;
delete process.env.SITE_ANALYTICS;
delete process.env.CF_GATEWAY_VERSION;
const hash = bytes => createHash('sha256').update(bytes).digest('hex').slice(0, 16);
const arrow = '<span class="external-arrow" aria-hidden="true">↗</span>';
const copiedMarkdown = page => Buffer.from(page.match(/data-markdown="([^"]+)"/)[1], 'base64').toString();

async function files(directory) {
  const entries = await readdir(directory, { recursive: true, withFileTypes: true });
  return entries
    .filter((entry) => entry.isFile())
    .map((entry) => join(entry.parentPath, entry.name).slice(directory.length + 1))
    .sort();
}

function checkHighlighting(html, language, source) {
  const literal = html.replaceAll(/<span class="[\w-]+">|<\/span>/g, '').replaceAll('&quot;', '"');
  assert.equal(literal, source.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;'));
  if (language === 'text') return assert.equal(html, literal);
  for (const line of html.split('\n')) {
    if (line.trim()) assert.ok(line.includes(`<span class="${language}-`), line);
  }
}

test('install command pins the release in the rendered page and copied Markdown', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-version-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  t.after(() => { delete process.env.CF_GATEWAY_VERSION; });
  process.env.CF_GATEWAY_VERSION = '0.12.3';
  await build(output);
  const page = await readFile(join(output, 'docs/install/index.html'), 'utf8');
  const command = page.match(/<code id="cmd-oci-install">([\s\S]*?)<\/code>/)[1].replace(/<[^>]+>/g, '');
  assert.match(command, /--version 0\.12\.3 --namespace/);
  assert.equal(command.match(/--version/g).length, 1);
  assert.ok(copiedMarkdown(page).includes(command));
  assert.doesNotMatch(page, /CF_GATEWAY_VERSION/);
  assert.doesNotMatch(copiedMarkdown(page), /CF_GATEWAY_VERSION/);
});

test('unversioned install requires a chart version before invoking Helm', async () => {
  const command = await readFile(new URL('../src/examples/oci-install.sh', import.meta.url), 'utf8');
  const run = env => spawnSync('sh', ['-c', 'helm() { echo "$@"; }\n' + command], { env, encoding: 'utf8' });
  for (const env of [{}, { CF_GATEWAY_VERSION: '' }]) {
    const result = run(env);
    assert.notEqual(result.status, 0);
    assert.equal(result.stdout, '');
    assert.match(result.stderr, /CF_GATEWAY_VERSION.*GitHub Releases.*without the leading v/);
  }
  const result = run({ CF_GATEWAY_VERSION: '0.1.0' });
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /--version 0\.1\.0 --namespace/);
});

test('build rejects invalid or unstable chart versions', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-version-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  t.after(() => { delete process.env.CF_GATEWAY_VERSION; });
  for (const version of ['', 'v1.2.3', '1.2', '01.2.3', '1.2.3-rc.1', '1.2.3+dev', '1.2.3\n', '1.2.3; echo bad', '1.2.' + '9'.repeat(125)]) {
    process.env.CF_GATEWAY_VERSION = version;
    await assert.rejects(build(output), /CF_GATEWAY_VERSION/, version);
  }
});

test('production builds include analytics once in the head of every page', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-analytics-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  t.after(() => { delete process.env.SITE_ANALYTICS; });
  process.env.SITE_ANALYTICS = 'true';
  await build(output);
  const script = '<script defer src="https://m.blogmetrics.fyi/script.js" data-website-id="d42288e6-71c2-4c57-ac7f-0dc679db5500"></script>';
  const pages = (await files(output)).filter(name => name.endsWith('.html'));
  assert.ok(pages.includes('404.html'));
  for (const name of pages) {
    const html = await readFile(join(output, name), 'utf8');
    assert.ok(html.match(/<head>([\s\S]*?)<\/head>/)[1].includes(script), name);
    assert.equal(html.match(/m\.blogmetrics\.fyi/g).length, 1, name);
  }
});

test('build produces deterministic static pages with working local links and anchors', async (t) => {
  const temp = await mkdtemp(join(tmpdir(), 'cf-gateway-site-'));
  t.after(() => rm(temp, { recursive: true, force: true }));
  const output = [join(temp, 'first'), join(temp, 'second')];
  for (const directory of output) {
    await build(directory);
  }

  const names = await files(output[0]);
  assert.deepEqual(names, await files(output[1]));
  for (const expected of ['index.html', 'docs/index.html', 'docs/install/index.html', 'docs/kind/index.html',
    'docs/routing/index.html', 'docs/access/index.html', 'docs/backend-tls/index.html', 'docs/operations/index.html', 'examples/notes.yaml', '404.html']) {
    assert.ok(names.includes(expected), expected);
  }

  const examples = {};
  for (const [key, file] of Object.entries({
    'full-example': 'notes.yaml', 'tcp-example': 'tcp.yaml', 'externalname-service': 'external-web.yaml',
    'access-routes': 'access-routes.yaml', 'helm-values': 'values-private.yaml', 'helm-ha': 'values-ha.yaml',
    'helm-connector': 'values-connector.yaml', 'helm-monitoring': 'values-monitoring.yaml',
    crds: 'crds.sh', credentials: 'credentials.sh', 'oci-install': 'oci-install.sh', apply: 'apply.sh',
    diagnose: 'diagnose.sh', remove: 'remove.sh', uninstall: 'uninstall.sh',
  })) {
    const code = await readFile(new URL(`../src/examples/${file}`, import.meta.url), 'utf8');
    examples[key] = ['```' + file.split('.').at(-1), code.replace(/\n$/, ''), '```'].join('\n');
  }
  const markdown = new Map();
  const docs = new URL('../src/docs/', import.meta.url);
  for (const file of await readdir(docs)) {
    if (!file.endsWith('.md')) continue;
    const raw = await readFile(new URL(file, docs), 'utf8');
    const front = raw.replaceAll('\r\n', '\n').match(/^---\n([\s\S]*?)\n---\n/)?.[1];
    const path = front?.match(/^url: +(.+)$/m)?.[1].trim() ?? `/docs/${file.slice(0, -3)}/`;
    markdown.set(path.slice(1) + 'index.html', { file, raw });
  }
  const requiredSections = [
    ['Documentation', ['/docs/', '/docs/install/', '/docs/helm/', '/docs/routing/', '/docs/operations/']],
    ['Guides', ['/docs/kind/', '/docs/homelabs/', '/docs/multiple-domains/', '/docs/migration/', '/docs/access/', '/docs/backend-tls/', '/docs/post-quantum/']],
  ];
  const requiredPaths = new Set(requiredSections.flatMap(([, paths]) => paths));
  const css = await readFile(join(output[0], 'assets/site.css'), 'utf8');
  const urls = [];
  const hashes = new Set();
  for (const name of names) {
    const source = await readFile(join(output[0], name));
    assert.deepEqual(source, await readFile(join(output[1], name)), name);
    if (!name.endsWith('.html')) continue;

    const markup = source.toString();
    assert.doesNotMatch(markup, /m\.blogmetrics\.fyi/, name);
    for (const [link, attrs, label] of markup.matchAll(/<a\b([^>]*)>([\s\S]*?)<\/a>/g)) {
      const href = attrs.match(/\shref="([^"]+)"/)?.[1];
      const url = new URL(href ?? '', 'https://cf-gateway.dev');
      if (['cf-gateway.dev', 'www.patrickdap.com', 'patrickdap.com'].includes(url.hostname)) {
        assert.doesNotMatch(link, /nofollow|↗/);
      } else {
        assert.match(attrs, / rel="nofollow noopener"/);
        assert.ok(label.endsWith(arrow), link);
        assert.equal(label.match(/↗/g)?.length, 1, link);
      }
    }
    for (const [, type] of markup.matchAll(/<span class="((?:yaml|sh)-[\w-]+)">/g)) {
      assert.ok(css.includes('.' + type), `Missing style for ${type}`);
    }
    if (['docs/index.html', 'docs/homelabs/index.html', 'docs/kind/index.html', 'docs/backend-tls/index.html'].includes(name)) {
      assert.match(markup, /role="note" aria-label="Warning">[\s\S]*?<h3 id="public-by-default"[^>]*><svg[\s\S]*?<\/svg>Public by default<a class="permalink"/);
      assert.doesNotMatch(markup, /\[!WARNING\]/);
    }
    assert.match(markup, /<html lang="en">/);
    const canonicalPath = name.replace(/index\.html$/, '');
    const canonical = [...markup.matchAll(/<link rel="canonical" href="([^"]+)">/g)].map(([, href]) => href);
    assert.deepEqual(canonical, name === '404.html' ? [] : [`https://cf-gateway.dev/${canonicalPath}`], name);
    if (name === '404.html') {
      assert.doesNotMatch(markup, /<meta (?:property="og:|name="twitter:)/);
      assert.match(markup, /<meta name="robots" content="noindex">/);
    } else {
      urls.push(...canonical);
      const tags = Object.fromEntries([...markup.matchAll(/<meta (?:property="(og:[^"]+)"|name="([^"]+)") content="([^"]+)">/g)]
        .map(([, property, key, value]) => [property ?? key, value]));
      const image = new URL(tags['og:image']).pathname;
      assert.match(image, /^\/assets\/.+\.png$/);
      assert.ok(names.includes(image.slice(1)), image);
      if (name === 'index.html') assert.equal(image, '/assets/share-home.png');
      const png = await readFile(join(output[0], image.slice(1)));
      const version = hash(png);
      assert.ok(!hashes.has(version), `Duplicate social card on ${name}`);
      hashes.add(version);
      assert.equal(tags['og:url'], canonical[0]);
      assert.equal(tags['twitter:card'], 'summary_large_image');
      for (const prefix of ['twitter', 'og']) {
        assert.equal(tags[prefix + ':title'], markup.match(/<title>(.+)<\/title>/)[1]);
        assert.equal(tags[prefix + ':description'], tags.description);
        assert.equal(tags[prefix + ':image'], `https://cf-gateway.dev${image}?v=${version}`);
        assert.ok(tags[prefix + ':image:alt']);
        if (name === 'index.html') assert.match(tags[prefix + ':image:alt'], /Kubernetes Gateway API controller/);
      }
      assert.equal(png.toString('hex', 0, 8), '89504e470d0a1a0a');
      assert.equal(tags['og:image:type'], 'image/png');
      assert.equal(tags['og:image:width'], String(png.readUInt32BE(16)));
      assert.equal(tags['og:image:height'], String(png.readUInt32BE(20)));
      assert.equal(png.readUInt32BE(16), 1200);
      assert.equal(png.readUInt32BE(20), 630);
    }
    assert.match(markup, /<a class="skip-link" href="#main">/);
    assert.doesNotMatch(markup.replace(/<code\b[\s\S]*?<\/code>/g, ''), /\{\{[\w-]+\}\}/);
    const ids = [...markup.matchAll(/<[a-z][^>]*\sid="([^"]+)"/g)].map((match) => match[1]);
    assert.equal(new Set(ids).size, ids.length, name);

    const controls = [...markup.matchAll(/<button[^>]* data-markdown="([^"]*)" hidden>([\s\S]*?)<\/button>/g)];
    assert.equal(controls.length, markdown.has(name) ? 1 : 0, name);
    if (!markdown.has(name)) assert.ok(!markup.includes('class="permalink"'), name);
    if (markdown.has(name)) {
      const article = markup.match(/<article\b[^>]*>([\s\S]*?)<\/article>/)[1];
      const headings = [...article.matchAll(/<h[123]([^>]*)>([\s\S]*?)<\/h[123]>/g)];
      assert.ok(headings.length, name);
      for (const [, attrs, title] of headings) {
        const id = attrs.match(/id="([^"]+)"/)?.[1];
        assert.ok(id, title);
        const label = attrs.match(/aria-label="([^"]+)"/)?.[1];
        assert.ok(label, title);
        assert.ok(title.includes(`<a class="permalink" href="#${id}" aria-label="Go to ${label}"`), title);
      }
      assert.equal(markup.match(/class="permalink"/g).length, headings.length);
      const sidebar = markup.match(/<aside class="docs-sidebar">([\s\S]*?)<\/aside>/)[1];
      const sections = [...sidebar.matchAll(/<nav aria-label="([^"]+)">([\s\S]*?)<\/nav>/g)];
      assert.deepEqual(sections.map(([, label, links]) => [
        label, [...links.matchAll(/href="([^"]+)"/g)].map(([, href]) => href)
          .filter((href) => requiredPaths.has(href)),
      ]), requiredSections, name);
      assert.deepEqual([...sidebar.matchAll(/href="([^"]+)" aria-current="page"/g)].map(([, href]) => href),
        ['/' + canonicalPath], name);
      const { file, raw } = markdown.get(name);
      const afterTitle = markup.split('</h1>')[1].trimStart();
      const afterIntro = afterTitle.replace(/^<p class="doc-lead">[\s\S]*?<\/p>\s*/, '');
      const actions = afterIntro.match(/^<div class="doc-actions">([\s\S]*?)<\/div>/)?.[1];
      assert.ok(actions?.includes(controls[0][0]), name);
      const edit = actions.match(/<a href="([^"]+)" rel="nofollow noopener">([\s\S]*?)<\/a>/);
      assert.equal(edit?.[1], `https://github.com/patrickdappollonio/cf-gateway/blob/main/website/src/docs/${encodeURIComponent(file)}`, name);
      assert.match(edit[2].replace(arrow, ''), /^\s*<svg\b[^>]*aria-hidden="true"[^>]*>[\s\S]*?<\/svg>\s*Suggest edit\s*$/, name);
      assert.match(controls[0][2], /^\s*<svg\b[^>]*aria-hidden="true"[^>]*>[\s\S]*?<\/svg>\s*Copy for AI agents\s*$/, name);
      const copy = copiedMarkdown(markup);
      const tokens = /^(`{3,}|~{3,}).*\r?\n[\s\S]*?^ {0,3}\1[`~]*[ \t]*$|^\{\{([\w-]+)\}\}$/gm;
      const expected = raw.replace(tokens, (block, delimiter, key) => {
        if (!key) return block;
        assert.ok(Object.hasOwn(examples, key), key);
        return examples[key];
      });
      const fence = /^(`{3,}|~{3,})[ \t]*([\w-]*).*\n([\s\S]*?)^ {0,3}\1[`~]*[ \t]*$/gm;
      const normalized = expected.replaceAll('\r\n', '\n');
      const prose = normalized.replace(fence, '');
      const fences = [...normalized.matchAll(fence)];
      const exported = copy.replaceAll('\r\n', '\n');
      assert.ok(exported.startsWith(prose.match(/^# .+$/m)[0] + '\n'), file);
      assert.deepEqual([...exported.matchAll(fence)].map(match => match[0]),
        fences.map(([, marker, language, code]) => marker + language + '\n' + code + marker), file);
      const reader = exported.replace(fence, '');
      assert.doesNotMatch(reader, /<a id=|<\/?(?:details|summary)\b|^> ### |^#{1,3} .*\{#.+\}$/m, file);
      const markers = /^> \[!\w+\]$/gm;
      assert.deepEqual(reader.match(markers), prose.match(markers), file);
      for (const line of prose.slice(prose.indexOf('# ')).split('\n')) {
        if (!line || /^(?:<|> ### )/.test(line)) continue;
        const absolute = line.replace(/\]\(([\/#][^)]*)\)/g, (_, href) => '](' + new URL(href, canonical[0]).href + ')');
        assert.ok(reader.includes(absolute), `${file} → ${absolute}`);
      }
      for (const [, caption] of normalized.matchAll(/^```\w+ #\S+ (.+)$/gm)) assert.ok(reader.includes(caption), caption);
      for (const [, summary] of prose.matchAll(/<summary>(.+)<\/summary>/g)) assert.ok(reader.includes(summary), summary);
      const blocks = [...markup.matchAll(/<pre\b[^>]*><code\b[^>]*>([\s\S]*?)<\/code>/g)];
      assert.equal(blocks.length, fences.length, file);
      fences.forEach(([, , language, source], i) => {
        const html = blocks[i][1].replaceAll('\r\n', '\n');
        const literal = language === 'sh' ? source.replace(/\n+$/, '') : source;
        checkHighlighting(html, language, language === 'text' ? literal.slice(0, -1) : literal);
      });
      const toc = article.match(/<nav class="on-page" aria-label="([^"]+)">([\s\S]*?)<\/nav>/);
      if (['access.md', 'backend-tls.md', 'helm.md', 'install.md', 'kind.md', 'migration.md', 'operations.md', 'overview.md', 'post-quantum.md', 'routing.md'].includes(file)) {
        assert.ok(toc, file);
        assert.equal(toc[1], file === 'helm.md' ? 'Helm settings by topic' : 'On this page');
        const links = [...toc[2].matchAll(/<a href="#([^"]+)">([^<]+)<\/a>/g)];
        assert.ok(links.length, file);
        assert.ok(raw.replaceAll('\r\n', '\n').includes('\n\n' + links.map(([, id, label]) => `- [${label}](#${id})`).join('\n') + '\n\n'), file);
      } else if (file === 'homelabs.md' || file === 'multiple-domains.md') {
        assert.equal(toc, null, file);
      }
      markdown.delete(name);
    }

    const codeBlocks = [...markup.matchAll(/<pre\b[^>]*>\s*<code\b([^>]*)>/g)]
      .map(([, attributes]) => attributes.match(/\bid="([^"]+)"/)?.[1]);
    const copyButtons = [...markup.matchAll(/<button\b[^>]*\bdata-copy="([^"]+)"/g)]
      .map(([, target]) => target);
    assert.deepEqual(copyButtons.sort(), codeBlocks.sort(), `Copy button targets on ${name}`);

    for (const [, href] of markup.matchAll(/\b(?:href|src)="([^"]+)"/g)) {
      const url = new URL(href, `https://site.invalid/${name}`);
      if (url.origin !== 'https://site.invalid') continue;
      const target = url.pathname.slice(1) + (url.pathname.endsWith('/') ? 'index.html' : '');
      assert.ok(names.includes(target), `${name} → ${href}`);
      if (url.hash) {
        const html = await readFile(join(output[0], target), 'utf8');
        assert.ok(html.includes(`id="${url.hash.slice(1)}"`), `${name} → ${href}`);
      }
    }
  }

  assert.equal(markdown.size, 0);
  const sitemap = await readFile(join(output[0], 'sitemap.xml'), 'utf8');
  assert.ok(sitemap.includes('<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">'));
  assert.deepEqual([...sitemap.matchAll(/<loc>(.+?)<\/loc>/g)].map(([, url]) => url).sort(), urls.sort());
  const robots = await readFile(join(output[0], 'robots.txt'), 'utf8');
  assert.ok(robots.includes('Sitemap: https://cf-gateway.dev/sitemap.xml'));
  const headers = await readFile(join(output[0], '_headers'), 'utf8');
  assert.equal(headers, await readFile(new URL('../src/_headers', import.meta.url), 'utf8'));
  assert.match(headers, /^https:\/\/:preview\.previews\.cf-gateway\.dev\/\*\r?\n +X-Robots-Tag: noindex$/m);

  const routing = await readFile(join(output[0], 'docs/routing/index.html'), 'utf8');
  const helm = await readFile(join(output[0], 'docs/helm/index.html'), 'utf8');
  const overview = await readFile(join(output[0], 'docs/index.html'), 'utf8');
  const homelabs = await readFile(join(output[0], 'docs/homelabs/index.html'), 'utf8');
  const multiple = await readFile(join(output[0], 'docs/multiple-domains/index.html'), 'utf8');
  assert.ok(overview.includes('id="homelabs"'));
  assert.ok(overview.split('<article')[1].includes('href="/docs/homelabs/"'));
  assert.ok(homelabs.split('<article')[1].includes('href="/docs/kind/"'));
  assert.match(homelabs, /outbound TCP and UDP on port <code>7844<\/code>/);
  assert.doesNotMatch(overview, /7844/);
  assert.ok(helm.split('<article')[1].includes('href="/docs/multiple-domains/"'));
  assert.match(routing, /<details><summary>View notes\.yaml<\/summary>/);
  assert.match(routing, /class="doc-note" role="note" aria-label="Note">\s*<h3 id="multiple-domains"[^>]*><svg/);
  assert.match(routing, /<h3 id="public-by-default-2"[^>]*><svg/);
  assert.match(routing, /class="doc-note"[^>]*>\s*<h3 id="both-ends-need-cloudflared"[\s\S]*?Both ends need <code>cloudflared<\/code>/);
  assert.ok(routing.split('<article')[1].includes('href="/docs/multiple-domains/"'));
  assert.doesNotMatch(routing, /id="domain-(values|routes)"/);
  assert.ok(routing.includes('href="#multiple-domains"'));
  assert.match(multiple, /class="doc-note"[^>]*>\s*<h3 id="one-token-for-all-zones"[\s\S]*?<strong>DNS Write<\/strong>/);
  const values = multiple.match(/<code id="domain-values">([\s\S]*?)<\/code>/)?.[1];
  const domains = multiple.match(/<code id="domain-routes">([\s\S]*?)<\/code>/)?.[1];
  assert.match(values, /<span class="yaml-key">zones:<\/span>/);
  assert.match(domains, /<span class="yaml-key">listeners:<\/span>/);
  const [gateway, ...domainRoutes] = domains.replaceAll(/<[^>]+>/g, '').split(/^---$/m);
  assert.match(gateway, /kind: Gateway\s+metadata:\s+name: sites\s+namespace: default/);
  assert.match(gateway, /listeners:\s+- name: web\s+protocol: HTTP\s+port: 80\s*$/);
  assert.equal(domainRoutes.length, 3);
  const zoneMap = values.replaceAll(/<[^>]+>/g, '');
  const backends = new Map([['example.com', 'shop'], ['example.net', 'blog'], ['example.org', 'docs']]);
  for (const route of domainRoutes) {
    assert.match(route, /kind: HTTPRoute\s+metadata:\s+name: \S+\s+namespace: default/);
    assert.match(route, /parentRefs:\s+- name: sites\s+sectionName: web\s+hostnames:/);
    const hostname = route.match(/hostnames:\s+- (\S+)/)?.[1];
    assert.ok(zoneMap.includes(`    ${hostname}: `));
    assert.ok(backends.has(hostname), `unexpected or duplicate domain: ${hostname}`);
    assert.equal(route.match(/backendRefs:\s+- name: (\S+)\s+port: 80$/m)?.[1], backends.get(hostname));
    backends.delete(hostname);
  }

  const tls = await readFile(join(output[0], 'docs/backend-tls/index.html'), 'utf8');
  const app = tls.match(/<code id="notes-app">([\s\S]*?)<\/code>/)?.[1].replaceAll(/<[^>]+>/g, '');
  const [tlsService, policy] = app.split(/^---$/m).slice(-2);
  assert.match(tlsService, /kind: Service\b[\s\S]+- name: https\s+port: 443\s+targetPort: https\s+appProtocol: https/);
  assert.match(policy, /kind: BackendTLSPolicy\b[\s\S]+spec:\s+options:\s+cf-gateway\.dev\/ca-pool: append\s+targetRefs:/);
  assert.match(policy, /kind: Service\s+name: notes\s+sectionName: https/);
  assert.match(policy, /caCertificateRefs:[\s\S]+kind: ConfigMap\s+name: notes-trust/);
  assert.ok(tls.includes('href="/docs/operations/#withdraw-tls-routes"'));
  const rotation = tls.split('id="rotation"')[1].split('id="check-ca-rollout"')[0];
  assert.equal(rotation.match(/href="#check-ca-rollout"/g)?.length, 2);
  const check = tls.match(/<details><summary>[^<]*Node\.js[^<]*<\/summary>([\s\S]*?)<\/details>/)?.[1];
  assert.ok(check?.includes('id="check-ca"'), 'optional Node.js check for the connector rollout');
  assert.match(copiedMarkdown(tls), /node - <<'NODE'/);

  const tcp = await readFile(join(output[0], 'examples/tcp.yaml'), 'utf8');
  assert.match(tcp, /kind: Deployment\s+metadata:\s+name: stream\s+namespace: cf-gateway-demo/);
  assert.match(tcp, /kind: Service\s+metadata:\s+name: stream\s+namespace: cf-gateway-demo/);
  assert.match(tcp, /backendRefs:\s+- name: stream\s+port: 9000/);
  const tcpGuide = routing.split('id="tcp-route"')[1].split('id="externalname"')[0];
  assert.match(tcpGuide, /role="note" aria-label="Warning"[\s\S]*?href="\/examples\/tcp\.yaml"/);

  const external = routing.match(/<code id="externalname-service">([\s\S]*?)<\/code>/)?.[1];
  assert.ok(external, 'missing ExternalName Service');
  assert.match(external, /<span class="yaml-key">type:<\/span><span class="yaml-value"> ExternalName<\/span>/);
  const serviceYaml = await readFile(new URL('../src/examples/external-web.yaml', import.meta.url), 'utf8');
  assert.equal(external.replaceAll(/<[^>]+>/g, ''), serviceYaml.replaceAll('\r\n', '\n'));
  const externalGuide = routing.split('id="externalname"')[1].replaceAll(/<[^>]+>/g, '');
  assert.match(externalGuide, /kubectl apply -f external-web\.yaml[\s\S]*?kubectl apply -f notes\.yaml/);

  const access = await readFile(join(output[0], 'docs/access/index.html'), 'utf8');
  assert.ok(access.includes('href="/docs/access/" aria-current="page"'));
  const guide = access.replaceAll(/<[^>]+>/g, '');
  let step = -1;
  for (const label of [
    'Access controls → Applications', 'Create new application', 'Self-hosted and private', 'Public DNS', 'Continue with Self-hosted and private',
    'Destinations', 'Subdomain', 'Domain', 'Path', 'Access policies', 'Create new policy', 'Include',
    'Selector', 'Emails', 'Policy Name', 'Action', 'Allow', 'Save policy', 'Identity', 'Details',
    'Additional settings', 'AUD tag', 'Application Audience (AUD) Tag',
  ]) {
    step = guide.indexOf(label, step + 1);
    assert.ok(step >= 0, `missing or out-of-order Access setup step: ${label}`);
  }
  const routes = access.match(/<code id="access-routes">([\s\S]*?)<\/code>/)?.[1];
  assert.ok(routes, 'missing Access route examples');
  assert.match(routes, /<span class="yaml-key">cf-gateway\.dev\/access:<\/span>/);
  assert.match(routes, /- <span class="yaml-value">guestbook\.example\.com<\/span>/);
  const [guestbook, status] = routes.replaceAll(/<[^>]+>/g, '').replaceAll('&quot;', '"').split(/^---$/m);
  assert.match(guestbook, /cf-gateway\.dev\/access: "[a-z0-9-]+\/[a-f0-9]{64}"/);
  assert.match(guestbook, /- name: guestbook\s+port: 80$/m);
  assert.match(status, /kind: HTTPRoute/);
  assert.match(status, /- status\.example\.com/);
  assert.match(status, /- name: status\s+port: 8080$/m);
  assert.doesNotMatch(status, /cf-gateway\.dev\/access/);

  const install = await readFile(join(output[0], 'docs/install/index.html'), 'utf8');
  assert.match(install, /<span class="sh-command">helm<\/span>/);
  assert.match(install, /<span class="sh-operator">\\<\/span>\n  <span class="sh-argument">oci:/);
  const kind = await readFile(join(output[0], 'docs/kind/index.html'), 'utf8');
  const operations = await readFile(join(output[0], 'docs/operations/index.html'), 'utf8');
  assert.match(install, /id="cmd-crds"[\s\S]*?<\/div>\s*<div class="doc-note"[^>]*>\s*<h3 id="what-this-installs"[^>]*><svg/);
  assert.ok(install.includes('safe-upgrades.gateway.networking.k8s.io'));
  assert.ok(install.includes('href="/docs/helm/#cloudflare.existingSecret"'));
  assert.ok(install.includes('href="/docs/operations/#rotate-the-cloudflare-api-token"'));
  assert.ok(kind.includes('href="/docs/install/#save-the-token-in-kubernetes"'));
  assert.ok(install.includes('<details id="already-have-a-private-token-file">'));
  for (const [doc, command] of [[install, 'token-prompt'], [install, 'cmd-credentials'], [operations, 'rotate-token']]) {
    const details = [...doc.matchAll(/<details[^>]*><summary>.+?<\/summary>([\s\S]*?)<\/details>/g)];
    assert.ok(details.some(([, body]) => body.includes(`id="${command}"`)), command);
  }
  assert.ok(operations.indexOf('id="restart-controller"') > operations.indexOf('</details>'));
  const lead = homelabs.match(/<p class="doc-lead">([\s\S]*?)<\/p>/)[1];
  assert.match(lead, /<a href="https:\/\/www\.home-assistant\.io\/"[^>]*>Home Assistant/);
  assert.ok(homelabs.includes('href="https://www.home-assistant.io/integrations/http"'));
  const kindSource = copiedMarkdown(kind);
  assert.match(kind, /class="doc-tip" role="note" aria-label="Tip">\s*<h3 id="keep-this-terminal-open"[^>]*><svg[^>]*aria-hidden="true"[^>]*>.*?<\/svg>Keep this terminal open<a class="permalink"/);
  assert.match(kind, /class="doc-tip"[^>]*>\s*<h3 id="resume"/);
  const tip = kindSource.slice(0, kindSource.indexOf('bash --norc'));
  for (const variable of ['workdir', 'cluster', 'KUBECONFIG']) assert.ok(tip.includes('`' + variable + '`'));
  assert.ok(kindSource.includes('kubectl --kubeconfig "${KUBECONFIG:?}" --context "kind-${cluster:?}" -n cf-gateway-demo delete gateway public'));
  assert.ok(kindSource.includes('kind delete cluster --name "${cluster:?}" --kubeconfig "${KUBECONFIG:?}"'));
  for (const command of ['kind', 'mktemp', 'tr', 'exit', 'kubectl']) {
    assert.ok(kind.includes(`<span class="sh-command">${command}</span>`), command);
  }
  assert.match(kind, /<span class="sh-flag">--name<\/span> <span class="sh-string">"<span class="sh-variable">\$cluster<\/span>"/);
  assert.match(kind, /<span class="sh-variable">KUBECONFIG<\/span>=/);
  assert.ok(copiedMarkdown(install).includes('--version "${CF_GATEWAY_VERSION:?'));
  assert.ok(install.includes('oci://ghcr.io/patrickdappollonio/charts/cf-gateway'));
  assert.ok(!install.includes('id="cmd-source-install"'), 'install page exposes a source build');
  const tokenLink = install.match(/href="(https:\/\/dash\.cloudflare\.com\/profile\/api-tokens\?[^"]+)"/);
  assert.ok(tokenLink, 'Cloudflare token template is missing');
  const { searchParams } = new URL(tokenLink[1].replaceAll('&amp;', '&'));
  assert.equal(searchParams.get('name'), 'cf-gateway');
  assert.equal(searchParams.get('accountId'), '*');
  assert.equal(searchParams.get('zoneId'), 'all');
  assert.deepEqual(JSON.parse(searchParams.get('permissionGroupKeys')), [
    { key: 'zone', type: 'read' },
    { key: 'dns', type: 'edit' },
    { key: 'argotunnel', type: 'edit' },
  ]);

  const manifest = (await readFile(join(output[0], 'examples/notes.yaml'), 'utf8')).replaceAll('\r\n', '\n');
  const kinds = [...manifest.matchAll(/^kind: (\w+)$/gm)].map((match) => match[1]);
  assert.deepEqual(kinds.sort(), ['ConfigMap', 'Deployment', 'Gateway', 'HTTPRoute', 'Namespace', 'Service']);

  const documents = manifest.split(/^---$/m);
  const service = documents.find((doc) => /^kind: Service$/m.test(doc));
  const httpRoute = documents.find((doc) => /^kind: HTTPRoute$/m.test(doc));
  const serviceName = service.match(/^  name: (\S+)$/m)?.[1];
  const servicePort = service.match(/^    - port: (\d+)$/m)?.[1];
  const backend = httpRoute.match(/backendRefs:\n +- name: (\S+)\n +port: (\d+)$/m);
  assert.ok(backend, 'demo HTTPRoute needs a backend name and port');
  assert.equal(backend[1], serviceName, 'HTTPRoute backend must name the demo Service');
  assert.equal(backend[2], servicePort, 'HTTPRoute backend must use the demo Service port');
  const demo = traceRequest('notes.example.com', '/notes');
  assert.equal(new URL(demo.target).port, servicePort, 'browser demo must use the Service port');

  const home = await readFile(join(output[0], 'index.html'), 'utf8');
  assert.ok(home.includes('href="/docs/backend-tls/"'));
  assert.match(home, /href="\/docs\/install\/"><span>[^<\s][^<]*<\/span><span aria-hidden="true">→<\/span>/);
  assert.match(home, /href="#trace">[^<\s][^<]*<span aria-hidden="true">↓<\/span>/);
  const caption = home.match(/<figcaption>([\s\S]*?)<\/figcaption>/)?.[1];
  assert.ok(caption?.includes('href="/docs/homelabs/"'));
  assert.ok(caption.includes('href="/docs/access/"'));
  assert.match(caption, /outbound to Cloudflare/);
  assert.match(caption, /public by default/);
  const route = home.match(/<code id="notes-route">([\s\S]*?)<\/code>/);
  assert.ok(route, 'home page route snippet is missing');
  checkHighlighting(route[1], 'yaml', httpRoute.trimStart());
  assert.match(route[1].replaceAll(/<[^>]+>/g, ''), /^apiVersion: gateway.networking.k8s.io\/v1\nkind: HTTPRoute\n/);
});

test('build origin applies to the whole site and rejects non-origin URLs', async (t) => {
  const temp = await mkdtemp(join(tmpdir(), 'cf-gateway-origin-'));
  t.after(() => rm(temp, { recursive: true, force: true }));
  const command = ['website/build.mjs', temp];
  for (const args of [[], ['--origin', 'http://localhost:8080/']]) {
    const env = { ...process.env, SITE_ORIGIN: 'https://preview.example/' };
    const origin = args.length ? 'http://localhost:8080' : 'https://preview.example';
    execFileSync(process.execPath, [...command, ...args], { cwd: new URL('../../', import.meta.url), env });
    for (const path of ['/', '/docs/', '/docs/install/']) {
      const html = await readFile(join(temp, path, 'index.html'), 'utf8');
      assert.ok(html.includes(`rel="canonical" href="${origin}${path}"`));
      assert.ok(html.includes(`property="og:url" content="${origin}${path}"`));
      for (const key of ['og:image', 'twitter:image']) assert.ok(html.includes(`"${key}" content="${origin}/assets/`));
      assert.ok((await readFile(join(temp, 'sitemap.xml'), 'utf8')).includes(`<loc>${origin}${path}</loc>`));
    }
    assert.ok((await readFile(join(temp, 'robots.txt'), 'utf8')).includes(`Sitemap: ${origin}/sitemap.xml`));
  }
  for (const origin of ['', 'host', 'ftp://host', 'https://x@host', 'https://host?', 'https://host#',
    'https://.', 'https://host/path', 'https://host/..', 'https://host:65536', 'https://host:0', 'https://host\\test']) {
    await assert.rejects(build(temp, origin), /invalid site origin/i, origin);
  }
});

test('rebuilding removes obsolete generated assets and preserves unrelated files', async (t) => {
  const { build, temp } = await editableSite(t);
  const asset = join(temp, 'src/assets/old.txt');
  await writeFile(asset, 'obsolete');
  const editedAsset = join(temp, 'src/assets/edited.txt');
  await writeFile(editedAsset, 'original');
  const output = await build();
  const unrelated = join(output, 'assets/local.txt');
  await writeFile(unrelated, 'keep');
  await unlink(asset);
  const edited = join(output, 'assets/edited.txt');
  await writeFile(edited, 'local edit');
  await unlink(editedAsset);
  await build();
  assert.equal(await readFile(unrelated, 'utf8'), 'keep');
  assert.equal(await readFile(edited, 'utf8'), 'local edit');
  await assert.rejects(readFile(join(output, 'assets/old.txt')), { code: 'ENOENT' });
});

async function editableSite(t) {
  const temp = await mkdtemp(join(tmpdir(), 'cf-gateway-markdown-'));
  t.after(() => rm(temp, { recursive: true, force: true }));
  for (const path of buildInputs) {
    await cp(new URL(`../${path}`, import.meta.url), join(temp, path), { recursive: true });
  }
  const { build } = await import(join(temp, 'build.mjs'));
  return { build, temp, docs: join(temp, 'src/docs') };
}

test('editing Markdown changes the built article and keeps code literal', async (t) => {
  const { build, docs } = await editableSite(t);
  const source = join(docs, 'overview.md');
  const metadata = '---\nlabel: Sample\nurl: /docs/\nposition: 1\ndescription: Sample page\n---\n';
  await writeFile(source, metadata + [
    '# Sample', '', 'Use **[this link](/docs/)** and *this*', 'with `<tag> & **literal**`.',
    '', '<a id="stable"></a>', '', '## More', '', '- One', '- Two', '',
    '> [!WARNING]', '> See [docs](/docs/) *before* using `<tag>`.', '',
    '```sh', 'echo "<script>"', '', '> [!WARNING]', '> literal', '', '  echo **literal**', '```',
  ].join('\n'));
  const page = await readFile(join(await build(), 'docs/index.html'), 'utf8');
  assert.match(page, /<h1 id="sample" aria-label="Sample">Sample<a class="permalink" [^>]+>#<\/a><\/h1>\s*<p class="doc-lead">[\s\S]*?<\/p>\s*<div class="doc-actions">/);
  assert.ok(page.includes('<strong><a href="/docs/">this link</a></strong> and <em>this</em>'));
  assert.ok(page.includes('<code>&lt;tag&gt; &amp; **literal**</code>'));
  assert.ok(page.includes('<h2 id="stable" aria-label="More">More<a class="permalink" href="#stable"'));
  assert.match(page, /<ul>\s*<li>One<\/li>\s*<li>Two<\/li>\s*<\/ul>/);
  assert.match(page, /role="note" aria-label="Warning">[\s\S]*?Warning<a class="permalink" href="#warning"/);
  assert.ok(page.includes('<p>See <a href="/docs/">docs</a> <em>before</em> using <code>&lt;tag&gt;</code>.</p>'));
  const code = page.match(/<code id="example-1">([\s\S]*?)<\/code>/)[1];
  checkHighlighting(code, 'sh', 'echo "<script>"\n\n> [!WARNING]\n> literal\n\n  echo **literal**');
  assert.ok(copiedMarkdown(page).includes('> [!WARNING]\n> See [docs](https://cf-gateway.dev/docs/) *before* using `<tag>`.'));
  const shell = 'x=value echo \'<script> & $x\' "$x # value" # </code>';
  const yaml = 'key: "<tag> # value" # & </code>';
  await writeFile(source, metadata + [
    '```sh', shell, '```', '', '```yaml', yaml, '```', '', '```text', 'ok & <done>', '```',
  ].join('\n'));
  const sample = await readFile(join(await build(), 'docs/index.html'), 'utf8');
  const blocks = [...sample.matchAll(/<code id="example-\d+">([\s\S]*?)<\/code>/g)].map(([, html]) => html);
  checkHighlighting(blocks[0], 'sh', shell);
  assert.match(blocks[0], /<span class="sh-command">echo<\/span>/);
  assert.match(blocks[0], /<span class="sh-string">'&lt;script&gt; &amp; \$x'<\/span>/);
  assert.match(blocks[0], /<span class="sh-comment"># &lt;\/code&gt;<\/span>/);
  checkHighlighting(blocks[1], 'yaml', yaml + '\n');
  assert.match(blocks[1], /<span class="yaml-comment"># &amp; &lt;\/code&gt;<\/span>/);
  assert.equal(blocks[2], 'ok &amp; &lt;done&gt;');
  for (const [invalid, message] of [
    ['```yaml\nkey: value', /unclosed.*fence/i],
    ['<a id="orphan"></a>', /heading after #orphan/],
    ['<a id="wrong"></a>\n\nText', /heading after #wrong/],
    ['<details><summary>Unclosed</summary>', /unclosed details/i],
    ['</details>', /unexpected details/i],
  ]) {
    await writeFile(source, metadata + invalid);
    await assert.rejects(build(), message);
  }
});

test('links use exact host exceptions, preserve existing attributes and leave code and Markdown alone', async (t) => {
  const { build, docs } = await editableSite(t);
  const layout = join(docs, 'layout.html');
  const title = 'title="Using rel=nofollow"';
  await writeFile(layout, await readFile(layout, 'utf8') +
    `<a ${title} target="_blank" rel="ugc noopener" href="//outside.test/">More <span aria-hidden="true">↗</span></a>`);
  const plain = ['https://patrickdap.com', 'https://www.patrickdap.com/about', 'https://cf-gateway.dev/docs/', 'http://localhost:8080/docs/'];
  const raw = ['# Links', ...plain.map(href => '[Read](' + href + ')'),
    '[Other](https://blog.patrickdap.com)', '[Another](https://patrickdap.com.example)',
    '`<a href="https://example.org">Link</a>`'].join('\n\n');
  await writeFile(join(docs, 'links.md'), raw);
  const page = await readFile(join(await build(undefined, 'http://localhost:8080'), 'docs/links/index.html'), 'utf8');
  for (const href of plain) assert.ok(page.includes(`<a href="${href}">Read</a>`), href);
  assert.ok(page.includes(`<a href="https://blog.patrickdap.com" rel="nofollow noopener">Other${arrow}</a>`));
  assert.ok(page.includes(`<a href="https://patrickdap.com.example" rel="nofollow noopener">Another${arrow}</a>`));
  assert.ok(page.includes(`<a ${title} target="_blank" rel="ugc noopener nofollow" href="//outside.test/">More${arrow}</a>`));
  assert.ok(page.includes('<code>&lt;a href="https://example.org"&gt;Link&lt;/a&gt;</code>'));
  assert.equal(copiedMarkdown(page), raw);
});

test('new Markdown files supply sidebar order, page metadata and safe URLs', async (t) => {
  const { build, docs } = await editableSite(t);
  const source = join(docs, 'extra.md');
  const article = (url = '') => `---
label: Q & A
position: 15
description: Questions & answers
${url}---

# Questions
`;
  await writeFile(join(docs, 'numbered.md'), '---\nposition: 1e16\n---\n# Numbered\n');
  const external = '[Other](https://Example.org/path?name=%2f&filter=%5B%5D#Test)';
  const inline = 'Literal `[docs](/)`, ``[code](#part)``, `#part`, \\[escaped](/docs/) and /docs/.';
  const command = 'echo "[docs](/docs/)" # $(echo ok)\n\n<a id="literal"></a>\n\n> [!TIP]\n> ### Literal\n> [link](#part)';
  await writeFile(join(docs, 'A #1.md'), [
    '---', 'url: /docs/custom/', '---', '', '# Custom', '',
    '- [Go](#part)', '- [File](../file?x=%2F#example)', '- [Run](run.sh)', '',
    '<a id="part"></a>', '', '## Part', '', inline, '', external, '',
    '![Flow](/assets/request-flow.png)', '', '[Download](/examples/notes.yaml)', '',
    '<details><summary>Read more</summary>', '', '### Steps {#steps}', '',
    '```sh #cmd Run it', command, '```', '', '</details>', '', 'Done.',
  ].join('\n'));
  await writeFile(join(docs, 'more.md'), '# More help\n');
  const literal = [
    '> [!TIP]', '> **See [docs](/docs/)**', '>', '> Keep `[docs](/docs/)` literal.', '',
    '`</script></button> "& ☃ 🚀`  ', '', 'Use `{{remove}}` and {{full-example}}.', '',
    '``` sh #sample Sample', 'echo literal', '', '{{remove}}', '', '{{unknown}}', '', '```  ', '',
    '``` sh #id', 'echo literal', '', '{{remove}}', '', '```', '',
    '````text #long', '```', '', '{{unknown}}', '', '`````', '',
    '~~~text #tilde', '', '{{unknown}}', '', '~~~', '',
    '``` yaml title="sample.yaml"  ', 'data: |+', '', '{{remove}}', '', '  value  ', '', '```', '',
  ].join('\n');
  const raw = (article() + '\n{{full-example}}\n\n' + literal + '\n{{route-snippet}}  \n\n').replaceAll('\n', '\r\n');
  const notesPath = join(docs, '../examples/notes.yaml');
  const route = 'kind: HTTPRoute\r\ndata: |+\r\n  value  \r\n\r\n';
  const notes = 'kind: Service\r\n---\r\n' + route + '---\r\nkind: Gateway';
  await writeFile(notesPath, notes);
  await writeFile(source, raw);
  const output = await build();
  const overview = await readFile(join(output, 'docs/index.html'), 'utf8');
  assert.match(overview, /Overview<\/a>.*href="\/docs\/extra\/">Q &amp; A<\/a>.*Install<\/a>/);
  assert.match(overview, /Operations<\/a>.*Numbered<\/a>.*href="\/docs\/more\/">More help<\/a>/);
  const custom = await readFile(join(output, 'docs/custom/index.html'), 'utf8');
  assert.match(custom, /<h1 id="custom" aria-label="Custom">Custom<a class="permalink" [^>]+>#<\/a><\/h1>\s*<div class="doc-actions">/);
  assert.ok(custom.includes('href="https://github.com/patrickdappollonio/cf-gateway/blob/main/website/src/docs/A%20%231.md"'));
  const page = await readFile(join(output, 'docs/extra/index.html'), 'utf8');
  const expected = raw.slice(raw.indexOf('# Questions'))
    .replace('> **See [docs](/docs/)**', '> **See [docs](https://cf-gateway.dev/docs/)**')
    .replace('``` sh #sample Sample', 'Sample\r\n\r\n```sh')
    .replace('``` sh #id', '```sh').replace('````text #long', '````text').replace('~~~text #tilde', '~~~text')
    .replace('``` yaml title="sample.yaml"  ', 'sample.yaml\r\n\r\n```yaml')
    .replace('{{full-example}}', '```yaml\n' + notes + '\n```')
    .replace('{{route-snippet}}', '```yaml\n' + route + '```');
  assert.equal(copiedMarkdown(page), expected);
  const origin = 'http://localhost:8080';
  const preview = await readFile(join(await build(undefined, origin), 'docs/custom/index.html'), 'utf8');
  assert.equal(copiedMarkdown(preview), [
    '# Custom', '', `- [Go](${origin}/docs/custom/#part)`, `- [File](${origin}/docs/file?x=%2F#example)`,
    `- [Run](${origin}/docs/custom/run.sh)`, '', '## Part', '', inline, '', external, '',
    `![Flow](${origin}/assets/request-flow.png)`, '', `[Download](${origin}/examples/notes.yaml)`, '',
    '**Read more**', '', '### Steps', '', 'Run it', '', '```sh', command, '```', '', 'Done.',
  ].join('\n'));
  for (const html of [page, await readFile(join(output, 'index.html'), 'utf8')]) {
    const snippet = html.match(/<code id="notes-route">([\s\S]*?)<\/code>/)[1];
    checkHighlighting(snippet, 'yaml', route.replaceAll('\r\n', '\n'));
  }
  assert.ok(page.includes('<code id="long">```\n\n{{unknown}}\n</code>'));
  assert.ok(page.includes('<code id="tilde">\n{{unknown}}\n</code>'));
  assert.match(page, /data-copy="sample" aria-label="Copy Sample"/);
  checkHighlighting(page.match(/<code id="id">([\s\S]*?)<\/code>/)[1], 'sh', 'echo literal\n\n{{remove}}');
  checkHighlighting(page.match(/<code id="example-1">([\s\S]*?)<\/code>/)[1], 'yaml',
    'data: |+\n\n{{remove}}\n\n  value  \n\n');
  for (const invalid of ['kind: Service', route + '---\r\n' + route]) {
    await writeFile(notesPath, invalid);
    await assert.rejects(build(), /exactly one HTTPRoute.*notes\.yaml/);
  }
  await writeFile(notesPath, notes);
  assert.doesNotMatch(page, /<\/script><\/button>/);
  assert.match(page, /content="Questions &amp; answers"/);
  assert.match(page, /href="\/docs\/extra\/" aria-current="page"/);
  const image = html => html.match(/property="og:image" content="([^"]+)"/)[1];
  const cardPath = join(output, 'assets/share/docs/extra/card.png');
  const generated = await readFile(cardPath);
  assert.deepEqual(generated, renderCard('Documentation', 'Questions', 'Questions & answers'));
  assert.equal(image(page), `https://cf-gateway.dev/assets/share/docs/extra/card.png?v=${hash(generated)}`);
  assert.ok(page.includes('property="og:image:alt" content="cf-gateway · Documentation · Questions · Questions &amp; answers"'));
  for (const before of ['```sh\n# Copy the sample\n\n# More\n```\n\n', '   ']) {
    await writeFile(source, article().replace('# Questions', before + '# **Start** & `go`'));
    await build();
    const updated = await readFile(join(output, 'docs/extra/index.html'), 'utf8');
    assert.ok(updated.includes('<h1 id="start-go" aria-label="Start &amp; go">'));
    assert.ok(updated.includes('content="cf-gateway · Documentation · Start &amp; go · Questions &amp; answers"'));
    assert.equal(hash(await readFile(cardPath)), hash(renderCard('Documentation', 'Start & go', 'Questions & answers')));
  }
  await writeFile(source, article('section: guides\n'));
  await build();
  assert.notEqual(hash(await readFile(cardPath)), hash(generated));
  const grouped = await readFile(join(output, 'docs/index.html'), 'utf8');
  const guides = grouped.split('<nav aria-label="Guides">')[1].split('</nav>')[0];
  assert.match(guides, /Homelabs<\/a>.*Q &amp; A<\/a>.*Multiple domains<\/a>/);
  assert.doesNotMatch(grouped.split('<nav aria-label="Documentation">')[1].split('</nav>')[0], /Q &amp; A/);
  await writeFile(source, article('section: other\n'));
  await assert.rejects(build(), /invalid section.*extra\.md/i);
  for (const position of ['first', 'Infinity']) {
    await writeFile(source, article().replace('position: 15', `position: ${position}`));
    await assert.rejects(build(), /invalid position.*extra\.md/i);
  }
  const card = join(docs, '../assets/cards/questions.png');
  await cp(join(docs, '../assets/share-home.png'), card);
  await writeFile(source, article('url: /docs/other/\nimage: /assets/cards/questions.png\nimageAlt: A & B\n'));
  await build();
  await assert.rejects(readFile(join(output, 'docs/extra/index.html')), { code: 'ENOENT' });
  assert.match(await readFile(join(output, 'docs/other/index.html'), 'utf8'), /<h1 id="questions" aria-label="Questions">Questions<a class="permalink" [^>]+>#<\/a><\/h1>/);
  const other = await readFile(join(output, 'docs/other/index.html'), 'utf8');
  await assert.rejects(readFile(cardPath), { code: 'ENOENT' });
  const customURL = `https://cf-gateway.dev/assets/cards/questions.png?v=${hash(await readFile(card))}`;
  assert.equal(image(other), customURL);
  assert.ok(other.includes(`name="twitter:image" content="${customURL}"`));
  assert.ok(other.includes('name="twitter:image:alt" content="A &amp; B"'));
  const sitemap = await readFile(join(output, 'sitemap.xml'), 'utf8');
  assert.ok(sitemap.includes('<loc>https://cf-gateway.dev/docs/other/</loc>'));
  assert.ok(!sitemap.includes('/docs/extra/'));
  const png = await readFile(card);
  assert.deepEqual(await readFile(join(output, 'assets/cards/questions.png')), png);
  await writeFile(card, generated);
  await build();
  assert.equal(image(await readFile(join(output, 'docs/other/index.html'), 'utf8')),
    `https://cf-gateway.dev/assets/cards/questions.png?v=${hash(generated)}`);
  for (const truncated of [png.subarray(0, 24), png.subarray(0, -12)]) {
    await writeFile(card, truncated);
    await assert.rejects(build(), /image.*extra\.md/i);
  }
  for (const fields of ['image: /assets/share-home.png', 'image: /assets/missing.png\nimageAlt: Missing',
    'image: /assets/mark.png\nimageAlt: Too small', 'image: https://example.org/card.png\nimageAlt: External']) {
    await writeFile(source, article(fields + '\n'));
    await assert.rejects(build(), /image.*extra\.md/i);
  }
  await writeFile(source, article('url: /docs/../\n'));
  await assert.rejects(build(), /invalid.*url/i);
  await writeFile(source, article('url: /docs/install/\n'));
  await assert.rejects(build(), /duplicate.*url/i);
});

test('formatted headings provide plain labels and ordinary sections allow code headings', async (t) => {
  const { build, docs } = await editableSite(t);
  await writeFile(join(docs, 'guide.md'), [
    '# A **guide**', '', '', 'Use `<main id="main">`.', '',
    '- [Test](#test)', '- [Home](/)', '',
    '```yaml', 'key: value', '```', '',
    '<a id="annotations"></a>', '', '## Annotations', '', '### `test`', '',
    '- [Test](#test)', '- [Guide](#a-guide)', '',
    '**Use `**` here** or go [Home](/).', '',
    '## [Main](/)', '', '## Main', '', '<a id="main-2"></a>', '', '## Reserved', '', '### Example 1', '',
    '## "A" & **B**', '',
    '> [!NOTE]', '> ### **Main**', '> One', '>', '> Two', '',
    '> [!WARNING]', '> ### Main', '> Three', '',
    '> [!TIP]', '> **Save** this and **that**', '',
    '> [!NOTE]', '> **Use `tools`**', '>', '> See [Home](/).', '',
    '<a id="main-7"></a>', '', '### Reserved', '',
    '<a id="unsafe" onclick="alert()"></a>', '', '### Safe',
  ].join('\n'));
  const page = await readFile(join(await build(), 'docs/guide/index.html'), 'utf8');
  assert.ok(page.includes('<ul><li><a href="#test">Test</a></li>\n<li><a href="/">Home</a></li></ul>'));
  assert.ok(page.includes('<ul><li><a href="#test">Test</a></li>\n<li><a href="#a-guide">Guide</a></li></ul>'));
  assert.ok(page.includes('<title>A guide · cf-gateway documentation</title>'));
  assert.ok(page.includes('content="A guide"'));
  assert.ok(page.includes('aria-current="page">A guide</a>'));
  assert.ok(page.includes('<h1 id="a-guide" aria-label="A guide">A <strong>guide</strong><a class="permalink" href="#a-guide"'));
  assert.ok(page.includes('<h2 id="main-3" aria-label="Main"><a href="/">Main</a><a class="permalink" href="#main-3"'));
  assert.ok(page.includes('<h2 id="main-4" aria-label="Main">Main'));
  assert.ok(page.includes('<h3 id="main-5" aria-label="Main"><svg'));
  assert.ok(page.includes('<strong>Main</strong><a class="permalink" href="#main-5"'));
  assert.ok(page.includes('<h3 id="main-6" aria-label="Main"><svg'));
  assert.match(page, /<h3 id="tip" aria-label="Tip"><svg.*?<\/svg>Tip<a class="permalink" href="#tip"/);
  assert.ok(page.includes('<p><strong>Save</strong> this and <strong>that</strong></p>'));
  assert.match(page, /<h3 id="use-tools" aria-label="Use tools"><svg.*?<\/svg>Use <code>tools<\/code><a class="permalink"/);
  assert.ok(copiedMarkdown(page).includes([
    '> [!NOTE]', '> **Main**', '>', '> One', '>', '> Two', '',
    '> [!WARNING]', '> **Main**', '>', '> Three', '',
    '> [!TIP]', '> **Save** this and **that**', '',
    '> [!NOTE]', '> **Use `tools`**', '>', '> See [Home](https://cf-gateway.dev/).',
  ].join('\n')));
  assert.ok(page.includes('<h3 id="main-7" aria-label="Reserved">'));
  assert.ok(!page.includes('<a id="unsafe"'));
  assert.ok(page.includes('<h3 id="example-1-2" aria-label="Example 1">Example 1'));
  assert.ok(page.includes('href="#a-b" aria-label="Go to &quot;A&quot; &amp; B"'));
  assert.ok(page.includes('data-copy="example-1"'));
  assert.ok(page.includes('<span class="yaml-key">key:</span>'));
  assert.ok(page.includes('<h3 id="test" aria-label="test"><code>test</code><a class="permalink" href="#test"'));
  assert.ok(page.includes('<p><strong>Use <code>**</code> here</strong> or go <a href="/">Home</a>.</p>'));
});

test('duplicate IDs across the page layout, headings and examples fail the build', async (t) => {
  const { build, docs } = await editableSite(t);
  for (const [id, body] of [
    ['example-1', '```sh #example-1 First\nfirst\n```\n\n```sh\nsecond\n```'],
    ['notes-example', '<a id="notes-example"></a>\n\n## Notes\n\n{{full-example}}'],
    ['main', '<a id="main"></a>\n\n## Contents'],
  ]) {
    await writeFile(join(docs, 'collision.md'), `# Collisions\n\n${body}\n`);
    await assert.rejects(build(), { message: `Duplicate ID "${id}" on /docs/collision/` });
  }
});

test('generated cards cannot be used as overrides before or after their article', async (t) => {
  const { build, docs } = await editableSite(t);
  for (const position of [1, 100]) {
    await writeFile(join(docs, 'extra.md'), [
      '---', `position: ${position}`, 'image: /assets/share/docs/helm/card.png', 'imageAlt: Borrowed', '---', '# Extra',
    ].join('\n'));
    await assert.rejects(build(), /image.*extra\.md/i);
  }
});

test('standalone screenshots open the full image in a new tab and escape alt text', async (t) => {
  const { build, docs } = await editableSite(t);
  await writeFile(join(docs, 'screen.md'), '# Screen\n\n![Route "A" & <B> id=main selected](/assets/mark.png)\n\n![Token settings](/assets/cloudflare/token.png)');
  const page = await readFile(join(await build(), 'docs/screen/index.html'), 'utf8');
  assert.match(page, /<img src="\/assets\/cloudflare\/token.png"[^>]*><span class="watermark" aria-hidden="true"><\/span>/);
  assert.match(page, /<a class="screenshot" target="_blank" rel="noopener" href="\/assets\/mark.png"[^>]*><img src="\/assets\/mark.png" alt="Route &quot;A&quot; &amp; &lt;B&gt; id=main selected"[^>]*><\/a>/);
});

test('screenshots require alt text and an existing local image asset', async (t) => {
  const { build, docs } = await editableSite(t);
  for (const image of [
    '![Route](/assets/missing.png)', '![Route](https://example.org/route.png)',
    '![Route](/assets/../mark.png)', '![Route](/assets/site.css)', '![ ](/assets/mark.png)',
  ]) {
    await writeFile(join(docs, 'screen.md'), '# Screen\n\n' + image);
    await assert.rejects(build(), /image.*screen\.md/i, image);
  }
});

test('template IDs can be unquoted', async (t) => {
  const { build, docs } = await editableSite(t);
  const layout = join(docs, 'layout.html');
  await writeFile(layout, await readFile(layout, 'utf8') + '<section id=main></section>');
  await assert.rejects(build(), /Duplicate ID "main" on \/docs\//);
});

test('template IDs inside comments are ignored', async (t) => {
  const { build, docs } = await editableSite(t);
  const layout = join(docs, 'layout.html');
  await writeFile(layout, await readFile(layout, 'utf8') + '<!--\n<section id="main"></section>\n-->');
  await build();
});
