import assert from 'node:assert/strict';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { build } from '../build.mjs';

test('Ingress migration keeps the Service and stages production without changing DNS', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-migration-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  await build(output);
  const overview = await readFile(join(output, 'docs/index.html'), 'utf8');
  assert.ok(overview.includes('href="/docs/migration/">Migrate from Ingress</a>'));
  const page = await readFile(join(output, 'docs/migration/index.html'), 'utf8');
  const examples = new Map([...page.matchAll(/<code id="migration-([^"]+)">([\s\S]*?)<\/code>/g)]
    .map(([, id, markup]) => [id, markup.replaceAll(/<[^>]+>/g, '').replaceAll('&quot;', '"')]));
  assert.match(examples.get('ingress'), /service:\s+name: notes\s+port:\s+number: 8080/);
  assert.match(examples.get('check'), /kubectl apply -f notes-test.yaml/);
  const [gateway, route] = examples.get('test').split(/^---$/m);
  assert.match(gateway, /kind: Gateway\s+metadata:\s+name: notes-gateway/);
  assert.match(gateway, /listeners:\s+- name: web/);
  assert.match(route, /hostnames:\s+- notes-test\.example\.com/);
  const production = examples.get('production');
  assert.match(production, /hostnames:\s+- notes\.example\.com/);
  assert.match(production, /cf-gateway\.dev\/disable-dns-management: "true"/);
  for (const manifest of [route, production]) {
    assert.match(manifest, /kind: HTTPRoute/);
    assert.match(manifest, /parentRefs:\s+- name: notes-gateway\s+sectionName: web/);
    assert.match(manifest, /type: PathPrefix\s+value: \/notes/);
    assert.match(manifest, /backendRefs:\s+- name: notes\s+port: 8080/);
  }
});
