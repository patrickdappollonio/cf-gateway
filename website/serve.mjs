import { createReadStream } from 'node:fs';
import { stat } from 'node:fs/promises';
import { createServer } from 'node:http';
import { extname, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('dist', import.meta.url));
const port = Number(process.argv[2] ?? 4173);
const mime = {
  '.css': 'text/css; charset=utf-8',
  '.html': 'text/html; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.png': 'image/png',
  '.txt': 'text/plain; charset=utf-8',
  '.xml': 'application/xml; charset=utf-8',
  '.woff2': 'font/woff2',
  '.yaml': 'text/yaml; charset=utf-8',
};

async function send(request, response) {
  if (request.method !== 'GET' && request.method !== 'HEAD') {
    response.writeHead(405, { Allow: 'GET, HEAD' }).end();
    return;
  }

  let path;
  try {
    const { pathname } = new URL(request.url, 'http://localhost');
    path = resolve(root, `.${decodeURIComponent(pathname)}`);
    if (path !== root && !path.startsWith(root + sep)) {
      response.writeHead(403).end();
      return;
    }
  } catch {
    response.writeHead(400).end();
    return;
  }

  let status = 200;
  try {
    if ((await stat(path)).isDirectory()) {
      const url = new URL(request.url, 'http://localhost');
      if (!url.pathname.endsWith('/')) {
        response.writeHead(308, { Location: `${url.pathname}/${url.search}` }).end();
        return;
      }
      path = resolve(path, 'index.html');
    }
    if (!(await stat(path)).isFile()) throw new Error('Asset missing');
  } catch {
    status = 404;
    path = resolve(root, '404.html');
  }

  response.writeHead(status, {
    'Content-Type': mime[extname(path)] ?? 'application/octet-stream',
    'X-Content-Type-Options': 'nosniff',
  });
  if (request.method === 'HEAD') {
    response.end();
    return;
  }

  const stream = createReadStream(path);
  stream.on('error', () => response.end());
  stream.pipe(response);
}

await stat(resolve(root, 'index.html'));
const server = createServer((request, response) => {
  send(request, response).catch(() => response.writeHead(500).end());
});
server.listen(port, '127.0.0.1', () => {
  console.log(`Preview at http://127.0.0.1:${server.address().port}`);
});
