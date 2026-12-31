import assert from 'node:assert/strict';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { build } from '../build.mjs';

const annotations = [
  'hostname',
  'require-post-quantum',
  'access',
  'backend-protocol',
  'http-host-header',
  'origin-server-name',
  'match-sni-to-host',
  'proxy-ssl-verify',
  'no-tls-verify',
  'connect-timeout',
  'tls-timeout',
  'tcp-keepalive',
  'keepalive-timeout',
  'keepalive-connections',
  'no-happy-eyeballs',
  'disable-chunked-encoding',
  'http2-origin',
  'disable-dns-management',
];

test('route annotations have stable index links, permalinks, and copyable YAML', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-annotations-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  await build(output);
  const routing = await readFile(join(output, 'docs/routing/index.html'), 'utf8');

  const index = routing.match(/<nav[^>]+aria-label="Route annotation index"[^>]*>([\s\S]*?)<\/nav>/);
  assert.ok(index, 'route annotation index is missing');
  assert.deepEqual([...index[1].matchAll(/<div><p>([^<]+)<\/p><ul>/g)].map(([, title]) => title),
    ['Hostname and DNS', 'Backend and HTTP', 'Origin TLS', 'Connection settings']);
  const indexLinks = Array.from(index[1].matchAll(/href="#([^"]+)"/g), ([, id]) => id);
  assert.deepEqual(indexLinks.sort(), annotations.map((key) => `annotation-${key}`).sort());

  const exampleIds = new Set();
  for (const key of annotations) {
    const id = `annotation-${key}`;
    const section = routing.match(new RegExp(`<section[^>]+aria-labelledby="${id}"[^>]*>([\\s\\S]*?)</section>`));
    assert.ok(section, `${key} needs a labeled reference section`);
    assert.match(section[1], new RegExp(`<h3 id="${id}" aria-label="${key}">\\s*<a href="#${id}"`));

    const example = section[1].match(/<code id="([^"]+)">([\s\S]*?)<\/code>/);
    assert.ok(example, `${key} needs a YAML example`);
    const [, exampleId, markup] = example;
    assert.ok(!exampleIds.has(exampleId), `duplicate example ID ${exampleId}`);
    exampleIds.add(exampleId);
    assert.match(section[1], new RegExp(`<button[^>]+data-copy="${exampleId}"[^>]* hidden>`));
    assert.match(section[1], /role="status"/);

    const yaml = markup.replaceAll(/<[^>]+>/g, '');
    assert.match(yaml, new RegExp(`^metadata:\\n  annotations:\\n    cf-gateway\\.dev/${key}: "[^"]+"\\n$`));
  }
});
