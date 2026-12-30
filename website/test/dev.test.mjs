import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { cp, mkdir, mkdtemp, readFile, rm, symlink, writeFile } from 'node:fs/promises';
import { Agent, get as request } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { text } from 'node:stream/consumers';
import test from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { runInNewContext } from 'node:vm';
import { gunzipSync, gzipSync } from 'node:zlib';
import { buildInputs } from '../config.mjs';

test('dev rejects wildcard and public bind addresses', () => {
  for (const host of ['0.0.0.0', '::', '100.128.0.1']) {
    const result = spawnSync(process.execPath, ['dev.mjs', '--host', host, '--port', '0'], {
      cwd: new URL('../', import.meta.url), encoding: 'utf8', timeout: 3000,
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /Use 127\.0\.0\.1 or a Tailscale IPv4 address/);
  }
});

test('dev can advertise a public preview origin while listening on loopback', { timeout: 5000 }, async t => {
  const child = spawn(process.execPath, ['dev.mjs', '--port', '0', '--origin', 'https://preview.example'], {
    cwd: new URL('../', import.meta.url), env: { ...process.env, SITE_ORIGIN: 'https://other.example' },
  });
  t.after(() => child.kill());
  const output = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  const { value } = await output.next();
  const address = value.match(/http:\/\/127\.0\.0\.1:\d+/)[0];
  const response = await fetch(address, { signal: t.signal });
  assert.ok((await response.text()).includes('rel="canonical" href="https://preview.example/"'));
});

test('dev serves only the latest successful build and signals open pages', { timeout: 15000 }, async t => {
  const dir = await mkdtemp(join(tmpdir(), 'cf-gateway-dev-test-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  for (const path of ['dev.mjs', ...buildInputs]) {
    await cp(new URL(`../${path}`, import.meta.url), join(dir, path), { recursive: true });
  }
  await mkdir(join(dir, 'dist'));
  await writeFile(join(dir, 'dist/index.html'), 'untouched');
  await writeFile(join(dir, 'private.yaml'), 'private');
  await symlink(join(dir, 'private.yaml'), join(dir, 'dist/leak.png'));
  await symlink(join(dir, 'private.yaml'), join(dir, 'share/ignored.png'));
  await writeFile(join(dir, 'src/assets/.env'), 'private');
  await writeFile(join(dir, 'src/assets/.secret.png'), 'private');
  await writeFile(join(dir, 'src/assets/secret.yaml'), 'private');
  await writeFile(join(dir, 'src/assets/secret.YAML'), 'private');

  const layout = join(dir, 'src/layout.html');
  await writeFile(layout, (await readFile(layout, 'utf8')).replace('</body>', '<!-- </body> -->\n</BODY >'));
  const images = { PNG: 'png', jpg: 'jpeg', Jpeg: 'jpeg', webp: 'webp', GIF: 'gif', avif: 'avif' };
  const shots = Object.keys(images).map(ext => `![Shot](/assets/shot.${ext})`);
  for (const ext of Object.keys(images)) await writeFile(join(dir, `src/assets/shot.${ext}`), ext);
  await writeFile(join(dir, 'src/docs/shots.md'), '# Screenshots\n\n' + shots.join('\n\n'));

  const child = spawn(process.execPath, ['dev.mjs', '--port', '0'], {
    cwd: dir, env: { ...process.env, SITE_ORIGIN: undefined }, stdio: ['ignore', 'pipe', 'pipe'],
  });
  t.after(() => child.kill());
  const output = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  const errors = createInterface({ input: child.stderr })[Symbol.asyncIterator]();
  const { value: ready } = await output.next();
  if (!ready) assert.fail((await Array.fromAsync(errors)).join('\n'));
  assert.match(ready, /http:\/\/127\.0\.0\.1:\d+/);
  const origin = ready.match(/http:\/\/\S+/)[0];
  const get = path => fetch(origin + path, { signal: t.signal });
  const page = await get('/');
  assert.equal(page.headers.get('cache-control'), 'no-store');
  const html = await page.text();
  assert.ok(html.includes(`rel="canonical" href="${origin}/"`));
  const article = await new Promise((resolve, reject) => {
    request(origin + '/docs/', { headers: { host: 'unknown.example' }, signal: t.signal },
      response => resolve(text(response))).on('error', reject);
  });
  assert.ok(article.includes(`property="og:url" content="${origin}/docs/"`));
  const card = new URL(article.match(/property="og:image" content="([^"]+)"/)[1]);
  assert.equal(card.origin, origin);
  assert.match(card.search, /^\?v=[0-9a-f]+$/);
  assert.equal((await get(card.pathname + card.search)).headers.get('content-type'), 'image/png');
  assert.equal((await get('/assets/site.css')).headers.get('content-type'), 'text/css; charset=utf-8');
  assert.equal((await get('/docs/install?x=1')).url, origin + '/docs/install/?x=1');
  for (const path of ['/private.yaml', '/leak.png', '/build.mjs', '/.cf-gateway-build.json',
    '/share/ignored.png', '/share/card.mjs', '/share/docs.rgb.gz', '/_headers', '/assets/.env', '/assets/.secret.png', '/assets/secret.yaml', '/assets/secret.YAML',
    '/assets/..%2f..%2fprivate.yaml']) {
    const response = await get(path);
    assert.equal(response.status, 404, path);
    assert.doesNotMatch(await response.text(), />private<|^private$/);
  }

  await t.test('serves Markdown screenshots with their image types', async () => {
    const guide = await (await get('/docs/shots/')).text();
    for (const [ext, type] of Object.entries(images)) {
      const path = `/assets/shot.${ext}`;
      assert.ok(guide.includes(`<img src="${path}"`), path);
      const response = await get(path);
      assert.equal(response.status, 200, path);
      assert.equal(response.headers.get('content-type'), 'image/' + type);
      assert.equal(await response.text(), ext);
    }
  });

  await t.test('eight tabs leave room for page requests over six HTTP connections', async t => {
    const agent = new Agent({ keepAlive: true, maxSockets: 6 });
    t.after(() => agent.destroy());
    const read = path => new Promise((resolve, reject) => {
      request(origin + path, { agent, signal: AbortSignal.timeout(3000) }, response => {
        resolve(text(response));
      }).on('error', reject);
    });
    const checks = Array.from({ length: 8 }, () => read('/__reload'));
    const [page, ...revisions] = await Promise.all([read('/'), ...checks]);
    assert.equal(page, html);
    for (const revision of revisions) assert.match(revision, /^\d+$/);
  });

  function openTab(page) {
    const script = page.match(/<script>([\s\S]*?)<\/script><\/BODY >/);
    assert.ok(script, 'reload script before the closing body tag');
    const timers = [];
    const tab = { reloads: 0, check: () => timers.shift()() };
    runInNewContext(script[1], {
      fetch: get,
      setTimeout(callback) { timers.push(callback); },
      location: { reload() { tab.reloads++; } },
    });
    return tab;
  }
  async function waitForReload(tab) {
    while (!tab.reloads) {
      await delay(50, undefined, { signal: t.signal });
      await tab.check();
    }
    assert.equal(tab.reloads, 1);
  }
  const tab = openTab(html);
  await tab.check();
  assert.equal(tab.reloads, 0);
  const background = join(dir, 'share/docs.rgb.gz');
  const pixels = gunzipSync(await readFile(background));
  pixels[0] ^= 1;
  await writeFile(background, gzipSync(pixels));
  await waitForReload(tab);
  const refreshed = await (await get('/docs/')).text();
  assert.ok(!refreshed.includes(card.href));
  const doc = join(dir, 'src/docs/new.md');
  await writeFile(doc, '# New guide\n');
  await waitForReload(openTab(refreshed));
  const guide = await (await get('/docs/new/')).text();
  assert.match(guide, /New guide/);
  const updated = openTab(guide);

  await writeFile(doc, '---\nbroken\n');
  assert.match((await errors.next()).value, /Invalid front matter in new.md/);
  assert.match(await (await get('/docs/new/')).text(), /New guide/);
  await updated.check();
  assert.equal(updated.reloads, 0);
  await writeFile(doc, '# Fixed guide\n');
  await waitForReload(updated);
  assert.match(await (await get('/docs/new/')).text(), /Fixed guide/);
  await symlink(join(dir, 'private.yaml'), join(dir, 'src/assets/leak.png'));
  assert.match((await errors.next()).value, /Unsupported input: .*leak.png/);
  assert.equal((await get('/assets/leak.png')).status, 404);
  assert.equal(await readFile(join(dir, 'dist/index.html'), 'utf8'), 'untouched');
});
