import { execFile } from 'node:child_process';
import { cp, lstat, mkdtemp, readFile, readdir, rm } from 'node:fs/promises';
import { createServer } from 'node:http';
import { isIPv4 } from 'node:net';
import { tmpdir } from 'node:os';
import { extname, join, relative, sep } from 'node:path';
import { parseArgs, promisify } from 'node:util';
import { buildInputs, siteOrigin } from './config.mjs';

const { values: { host, port, origin = process.env.SITE_ORIGIN } } = parseArgs({ options: {
  host: { type: 'string', default: '127.0.0.1' },
  port: { type: 'string', default: '4173' },
  origin: { type: 'string' },
} });
const [first, second] = host.split('.').map(Number);
const tailscale = isIPv4(host) && first === 100 && second >= 64 && second <= 127;
if (host !== '127.0.0.1' && !tailscale) {
  throw new Error('Use 127.0.0.1 or a Tailscale IPv4 address');
}
if (!/^\d+$/.test(port) || Number(port) > 65535) throw new Error('Invalid port');
if (origin !== undefined) siteOrigin(origin);

const mime = {
  '.css': 'text/css; charset=utf-8',
  '.html': 'text/html; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.txt': 'text/plain; charset=utf-8',
  '.xml': 'application/xml; charset=utf-8',
  '.woff2': 'font/woff2',
  '.yaml': 'text/yaml; charset=utf-8',
};

const imageMime = {
  '.avif': 'image/avif',
  '.gif': 'image/gif',
  '.jpeg': 'image/jpeg',
  '.jpg': 'image/jpeg',
  '.png': 'image/png',
  '.webp': 'image/webp',
};

async function sourceState() {
  if (!(await lstat('share')).isDirectory()) throw new Error('Unsupported input: share');
  const paths = [...buildInputs];
  const state = [];
  for (const path of paths) {
    const info = await lstat(path);
    if (info.isDirectory()) {
      const names = await readdir(path);
      for (const name of names.sort()) paths.push(join(path, name));
    }
    state.push([path, info.ctimeMs, info.size]);
  }
  return JSON.stringify(state);
}

async function regularInput(path) {
  const info = await lstat(path);
  if (!info.isFile() && !info.isDirectory()) throw new Error(`Unsupported input: ${path}`);
  return true;
}

async function build() {
  const dir = await mkdtemp(join(tmpdir(), 'cf-gateway-dev-'));
  try {
    for (const path of buildInputs) {
      await cp(path, join(dir, path), { recursive: true, filter: regularInput });
    }
    await promisify(execFile)(process.execPath, ['build.mjs', '--origin', origin ?? address()], { cwd: dir });
    const dist = join(dir, 'dist');
    const files = new Map();
    for (const entry of await readdir(dist, { recursive: true, withFileTypes: true })) {
      if (!entry.isFile()) continue;
      const path = join(entry.parentPath, entry.name);
      const url = '/' + relative(dist, path).split(sep).join('/');
      const extension = extname(url);
      const type = mime[extension] ?? imageMime[extension.toLowerCase()];
      if (!type || url.includes('/.')) continue;
      if (url.endsWith('.yaml') && !['/examples/notes.yaml', '/examples/tcp.yaml'].includes(url)) continue;
      files.set(url, { type, body: await readFile(path) });
    }
    return files;
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
}

let files;
let revision = Date.now();
let previous;

async function rebuild() {
  try {
    const current = await sourceState();
    if (current === previous) return;
    previous = current;
    files = await build();
    revision++;
  } catch (error) {
    console.error(error.stderr?.match(/^Error: .+/m)?.[0] ?? error.message);
  } finally {
    setTimeout(rebuild, 500);
  }
}

function serve(request, response) {
  response.setHeader('Cache-Control', 'no-store');
  response.setHeader('X-Content-Type-Options', 'nosniff');
  if (!['GET', 'HEAD'].includes(request.method)) {
    response.writeHead(405, { Allow: 'GET, HEAD' }).end();
    return;
  }
  let url, path;
  try {
    url = new URL(request.url, 'http://localhost');
    path = decodeURIComponent(url.pathname);
  } catch {
    response.writeHead(400).end();
    return;
  }
  if (path === '/__reload') {
    response.writeHead(200, { 'Content-Type': mime['.txt'] });
    response.end(String(revision));
    return;
  }
  if (files?.has(path + '/index.html')) {
    response.writeHead(308, { Location: `${url.pathname}/${url.search}` }).end();
    return;
  }
  const file = files?.get(path.endsWith('/') ? path + 'index.html' : path);
  const { type, body } = file ?? files?.get('/404.html') ?? {
    type: mime['.html'], body: '<body>Build failed. Check the development server log.</body>',
  };
  response.writeHead(file ? 200 : files ? 404 : 503, { 'Content-Type': type });
  if (type !== mime['.html']) return response.end(body);
  const script = `<script>setTimeout(async function check() {
    try {
      const response = await fetch('/__reload');
      if (response.ok && await response.text() !== '${revision}') return location.reload();
    } catch {}
    setTimeout(check, 1000);
  }, 1000);</script>`;
  const closingTags = /(?:<\/body\s*>\s*)?(?:<\/html\s*>\s*)?$/i;
  response.end(body.toString().replace(closingTags, script + '$&'));
}

process.chdir(import.meta.dirname);
const server = createServer(serve);
const address = () => `http://${host}:${server.address().port}`;
server.listen(Number(port), host, async () => {
  await rebuild();
  console.log(`Development site at ${address()}`);
});
