import { createHash } from 'node:crypto';
import { lstat, mkdir, readFile, readdir, unlink, writeFile } from 'node:fs/promises';
import { normalize, relative, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { siteOrigin } from './config.mjs';
import { renderCard } from './share/card.mjs';
import { articleMarkdown, elementIDs, escape, parseArticle, renderArticle, snippet } from './src/markdown.mjs';

const website = fileURLToPath(new URL('.', import.meta.url));
const source = resolve(website, 'src');
const read = (path) => readFile(resolve(source, path), 'utf8');
const production = 'https://cf-gateway.dev';
const homeImage = '/assets/share-home.png';

async function articles() {
  const docs = [];
  const paths = new Set();
  for (const file of (await readdir(resolve(source, 'docs'))).sort()) {
    if (!file.endsWith('.md')) continue;
    const markdown = await read(`docs/${file}`);
    const front = /^---\r?\n([\s\S]*?)\r?\n---\r?\n/.exec(markdown);
    if (/^---\r?\n/.test(markdown) && !front) throw new Error(`Invalid front matter in ${file}`);
    const meta = Object.create(null);
    for (const line of front ? front[1].split(/\r?\n/) : []) {
      const field = /^(label|section|position|description|url|layout|image|imageAlt): +(.+)$/.exec(line);
      if (!field || field[1] in meta) throw new Error(`Invalid field in ${file}: ${line}`);
      meta[field[1]] = field[2].trim();
    }
    const body = parseArticle(markdown.slice(front?.[0].length ?? 0), file);
    const { heading } = body;
    const name = meta.label ?? heading;
    if (!name) throw new Error(`Missing label or title in ${file}`);
    const path = meta.url ?? `/docs/${file.slice(0, -3)}/`;
    if (!/^\/docs\/(?:[a-z0-9-]+\/)*$/.test(path)) throw new Error(`Invalid URL in ${file}: ${path}`);
    if (paths.has(path)) throw new Error(`Duplicate URL: ${path}`);
    paths.add(path);
    const section = meta.section ?? 'documentation';
    if (!['documentation', 'guides'].includes(section)) throw new Error(`Invalid section in ${file}: ${section}`);
    const position = meta.position === undefined ? Infinity : Number(meta.position);
    if (meta.position !== undefined && (meta.position === '' || !Number.isFinite(position))) {
      throw new Error(`Invalid position in ${file}`);
    }
    if ('image' in meta || 'imageAlt' in meta) {
      if (!meta.image || !meta.imageAlt) throw new Error(`Expected image and imageAlt in ${file}`);
    }
    docs.push({
      ...meta, name, path, file, body, section, position,
      heading: heading ?? name, description: meta.description ?? name,
    });
  }
  return docs.sort((a, b) => a.position - b.position);
}

function fill(template, values) {
  return template.replace(/\{\{([\w-]+)\}\}/g, (_, key) => {
    if (!(key in values)) throw new Error(`Unknown placeholder ${key}`);
    return values[key];
  });
}

function sidebar(docs, current, section) {
  return docs.filter(doc => doc.section === section).map(({ name, path }) => (
    `<li><a href="${path}"${path === current ? ' aria-current="page"' : ''}>${escape(name)}</a></li>`
  )).join('');
}

function externalLinks(html, origin) {
  const anchor = /<a\b((?:[^>"']|"[^"]*"|'[^']*')*)>([\s\S]*?)<\/a>/gi;
  const attribute = /\s([\w:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s]+))/g;
  const arrow = '<span class="external-arrow" aria-hidden="true">↗</span>';
  return html.replace(anchor, (link, attrs, label) => {
    let href, hasRel;
    attrs = attrs.replace(attribute, (attr, name, double, single, bare) => {
      const value = double ?? single ?? bare;
      if (name.toLowerCase() === 'href') href = value;
      if (name.toLowerCase() !== 'rel') return attr;
      hasRel = true;
      const tokens = new Set(value.toLowerCase().match(/\S+/g));
      tokens.add('nofollow');
      tokens.add('noopener');
      return ` rel="${[...tokens].join(' ').replaceAll('"', '&quot;')}"`;
    });
    if (!href) return link;
    const url = new URL(href, origin);
    if (!['http:', 'https:'].includes(url.protocol) || url.origin === origin || url.origin === production
      || url.hostname === 'patrickdap.com' || url.hostname === 'www.patrickdap.com') return link;

    if (!hasRel) attrs += ' rel="nofollow noopener"';
    label = label.replace(/(?:<span\b[^>]*>↗<\/span>|↗)\s*$/, '');
    return `<a${attrs}>${label.trimEnd()}${arrow}</a>`;
  });
}

function isSocialCard(bytes) {
  if (bytes.length < 33 || bytes.toString('hex', 0, 8) !== '89504e470d0a1a0a'
    || bytes.readUInt32BE(8) !== 13 || bytes.toString('ascii', 12, 16) !== 'IHDR'
    || bytes.readUInt32BE(16) !== 1200 || bytes.readUInt32BE(20) !== 630) return false;

  let hasData = false;
  for (let offset = 33; offset + 12 <= bytes.length;) {
    const length = bytes.readUInt32BE(offset);
    const type = bytes.toString('ascii', offset + 4, offset + 8);
    offset += length + 12;
    if (type === 'IDAT' && length > 0) hasData = true;
    if (type === 'IEND') return hasData && length === 0 && offset === bytes.length;
  }
  return false;
}

const digest = (contents) => createHash('sha256').update(contents).digest('hex');

export async function build(out = resolve(website, 'dist'), base = process.env.SITE_ORIGIN ?? production) {
  const origin = siteOrigin(base);
  const analytics = process.env.SITE_ANALYTICS === 'true'
    ? '\n  <script defer src="https://m.blogmetrics.fyi/script.js" data-website-id="d42288e6-71c2-4c57-ac7f-0dc679db5500"></script>'
    : '';
  const chartVersion = process.env.CF_GATEWAY_VERSION;
  if (chartVersion !== undefined && (chartVersion.length > 128 || !/^(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}$/.test(chartVersion))) {
    throw new Error('CF_GATEWAY_VERSION must be a stable X.Y.Z version of at most 128 characters');
  }
  const output = resolve(out);
  await mkdir(output, { recursive: true });
  if (!(await lstat(output)).isDirectory()) throw new Error('Expected an output directory');
  const entries = await readdir(output, { recursive: true, withFileTypes: true });
  if (entries.some((entry) => entry.isSymbolicLink())) throw new Error('Unexpected symlink in output');

  const manifestPath = resolve(output, '.cf-gateway-build.json');
  const previous = new Map(entries.some((entry) => resolve(entry.parentPath, entry.name) === manifestPath)
    ? JSON.parse(await readFile(manifestPath, 'utf8')) : []);
  const generated = new Map();

  async function save(path, contents) {
    const file = resolve(output, path);
    await mkdir(resolve(file, '..'), { recursive: true });
    await writeFile(file, contents);
    generated.set(relative(output, file), digest(contents));
  }

  const [layout, home, docsLayout, manifest, notFound, social] = await Promise.all([
    read('layout.html'), read('home.html'), read('docs/layout.html'), read('examples/notes.yaml'), read('404.html'), read('social.html'),
  ]);
  const routes = manifest.split(/^---[ \t]*\r?\n/m).filter(document => /^kind: HTTPRoute[ \t]*$/m.test(document));
  if (routes.length !== 1) throw new Error('Expected exactly one HTTPRoute in notes.yaml');
  function example(id, label, code, language = 'yaml') {
    return {
      html: snippet(id, label, code, language),
      markdown: '```' + language + '\n' + code + (code.endsWith('\n') ? '' : '\n') + '```',
    };
  }
  const examples = {
    'route-snippet': example('notes-route', 'HTTPRoute · notes', routes[0]),
    'full-example': example('notes-example', 'notes.yaml', manifest),
    'tcp-example': example('tcp-example', 'tcp.yaml', await read('examples/tcp.yaml')),
  };
  for (const file of ['credentials', 'crds', 'oci-install', 'diagnose', 'remove', 'uninstall', 'apply']) {
    let code = await read(`examples/${file}.sh`);
    if (file === 'oci-install' && chartVersion) {
      code = code.replace(/"\$\{CF_GATEWAY_VERSION:\?[^}]+\}"/, chartVersion);
    }
    examples[file] = example(`cmd-${file}`, `${file}.sh`, code, 'sh');
  }
  for (const [id, file] of Object.entries({
    'externalname-service': 'external-web.yaml',
    'access-routes': 'access-routes.yaml',
    'helm-values': 'values-private.yaml',
    'helm-ha': 'values-ha.yaml',
    'helm-connector': 'values-connector.yaml',
    'helm-monitoring': 'values-monitoring.yaml',
  })) {
    examples[id] = example(id, file, await read(`examples/${file}`));
  }

  const assets = resolve(source, 'assets');
  const cards = new Set();
  for (const path of (await readdir(assets, { recursive: true })).sort()) {
    const file = resolve(assets, path);
    if (!(await lstat(file)).isFile()) continue;
    const bytes = await readFile(file);
    await save(`assets/${path}`, bytes);
    const asset = path.replaceAll('\\', '/');
    if (/^[\w./-]+\.png$/.test(asset) && isSocialCard(bytes)) {
      cards.add(`/assets/${asset}`);
    }
  }
  const staticAssets = new Set(generated.keys());
  const hasAsset = url => staticAssets.has(normalize(url.slice(1)));
  function checkCard(image, file) {
    if (!cards.has(image)) throw new Error(`Expected a local 1200×630 PNG social image in ${file}`);
  }
  checkCard(homeImage, 'home.html');

  const urls = [];
  function page(path, content, title, description, doc) {
    const text = { title: escape(title), description: escape(description) };
    let metadata = '<meta name="robots" content="noindex">';
    if (path) {
      const url = new URL(path, origin).href;
      urls.push(url);
      const image = doc?.image ?? homeImage;
      const alt = doc?.imageAlt ?? 'cf-gateway · Kubernetes Gateway API controller · Put your app online. Keep your server private.';
      const version = generated.get(normalize(image.slice(1))).slice(0, 16);
      metadata = fill(social.trim(), {
        ...text, url, type: doc ? 'article' : 'website', image: `${origin}${image}?v=${version}`, alt: escape(alt),
      });
    }
    const html = fill(layout, {
      ...text, content, metadata, analytics,
      class: doc ? 'docs-page' : 'home-page',
      'docs-current': doc ? ' aria-current="true"' : '',
    });
    const ids = new Set();
    for (const id of elementIDs(html)) {
      if (ids.has(id)) throw new Error(`Duplicate ID "${id}" on ${path ?? '/404.html'}`);
      ids.add(id);
    }
    return externalLinks(html, origin);
  }

  const snippets = Object.fromEntries(Object.entries(examples).map(([key, value]) => [key, value.html]));
  await save('index.html', page('/', fill(home, snippets), 'cf-gateway · Put your app online. Keep your server private.', 'Give your Kubernetes app an HTTPS address on your own domain. cf-gateway sets up Cloudflare Tunnel and DNS for you. No public IP or port forwarding required, even behind CGNAT.'));
  await save('404.html', page(null, notFound, 'Page not found · cf-gateway', 'Find a page in the cf-gateway documentation.'));
  const docs = await articles();
  const templateIDs = [...elementIDs(layout + docsLayout)];
  for (const doc of docs) {
    const { name, path, file, description, body, layout } = doc;
    const { intro, article } = renderArticle(body, file, examples, layout, hasAsset, templateIDs);
    const markdown = articleMarkdown(body, examples, new URL(path, origin));
    if (doc.image) {
      checkCard(doc.image, file);
    } else {
      const section = doc.section === 'guides' ? 'Guide' : 'Documentation';
      const summary = description === doc.heading ? '' : description;
      doc.image = `/assets/share${path}card.png`;
      if (hasAsset(doc.image)) throw new Error(`Duplicate asset: ${doc.image}`);
      doc.imageAlt = ['cf-gateway', section, doc.heading, summary].filter(Boolean).join(' · ');
      await save(doc.image.slice(1), renderCard(section, doc.heading, summary));
    }
    const content = fill(docsLayout, {
      documentation: sidebar(docs, path, 'documentation'),
      guides: sidebar(docs, path, 'guides'),
      current: escape(name), intro, article,
      filename: encodeURIComponent(file),
      markdown: Buffer.from(markdown).toString('base64'),
    });
    await save(`${path.slice(1)}index.html`, page(path, content, `${name} · cf-gateway documentation`, description, doc));
  }
  await save('sitemap.xml', `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
${urls.map(url => `  <url><loc>${escape(url)}</loc></url>`).join('\n')}
</urlset>
`);
  await save('robots.txt', `User-agent: *\nAllow: /\n\nSitemap: ${origin}/sitemap.xml\n`);
  await save('examples/notes.yaml', manifest);
  await save('examples/tcp.yaml', await read('examples/tcp.yaml'));
  await save('_headers', await read('_headers'));
  for (const entry of entries) {
    if (!entry.isFile()) continue;
    const file = resolve(entry.parentPath, entry.name);
    const path = relative(output, file);
    if (previous.has(path) && !generated.has(path) && previous.get(path) === digest(await readFile(file))) {
      await unlink(file);
    }
  }
  await writeFile(manifestPath, JSON.stringify([...generated]));
  return output;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const { positionals, values } = parseArgs({ allowPositionals: true, options: { origin: { type: 'string' } } });
  if (positionals.length > 1) throw new Error('Expected at most one output directory');
  console.log(`Built cf-gateway website in ${await build(positionals[0], values.origin)}`);
}
