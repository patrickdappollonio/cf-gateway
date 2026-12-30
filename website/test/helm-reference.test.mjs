import assert from 'node:assert/strict';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { build } from '../build.mjs';

function chartSettings(values) {
  const parents = [];
  const settings = new Map();
  for (const line of values.split('\n')) {
    if (!line.trim() || line.trimStart().startsWith('#')) continue;
    const property = /^( *)([\w-]+):(?: +([^#]+?))?(?: +#.*)?$/.exec(line);
    assert.ok(property, `Expected a chart setting with an inline default or nested settings: ${line}`);
    const [, indent, key, value] = property;
    while (parents.length && parents.at(-1).indent >= indent.length) parents.pop();
    assert.equal(indent.length, parents.length * 2, `Unexpected indent for ${key}`);
    const path = [...parents.map((parent) => parent.key), key].join('.');
    settings.set(path, value);
    if (value === undefined) parents.push({ key, indent: indent.length });
  }
  return settings;
}

test('Helm reference publishes every chart setting and its default at a matching fragment', async (t) => {
  const output = await mkdtemp(join(tmpdir(), 'cf-gateway-helm-'));
  t.after(() => rm(output, { recursive: true, force: true }));
  await build(output);

  const [values, reference, install, operations] = await Promise.all([
    readFile(new URL('../../charts/cf-gateway/values.yaml', import.meta.url), 'utf8'),
    readFile(join(output, 'docs/helm/index.html'), 'utf8'),
    readFile(join(output, 'docs/install/index.html'), 'utf8'),
    readFile(join(output, 'docs/operations/index.html'), 'utf8'),
  ]);
  const afterActions = reference.split('<div class="doc-actions">')[1].split('</div>')[1].trim();
  assert.ok(afterActions.startsWith('<div class="helm-reference"><nav class="on-page"'));
  assert.ok(afterActions.includes('href="#setup"'));
  const setup = afterActions.split('</nav>')[1].trim().split('</section>')[0];
  assert.ok(setup.startsWith('<section aria-labelledby="setup">'));
  assert.ok(setup.includes('values-private.yaml'));
  assert.ok(setup.includes('href="#cloudflare.accountId"'));

  const settings = chartSettings(values);
  const headings = [...reference.matchAll(/<h3 id="([\w.-]+)" aria-label="\1"><a href="#([\w.-]+)"><code>([\w.-]+)<\/code><\/a><a class="permalink" href="#\1" [^>]+>#<\/a><\/h3>/g)];
  assert.deepEqual(headings.map((heading) => heading[1]).sort(), [...settings.keys()].sort());
  for (const [heading, id, fragment, title] of headings) {
    assert.equal(fragment, id);
    assert.equal(title, id);
    const value = settings.get(id);
    if (value !== undefined) {
      assert.ok(reference.includes(`${heading}\n  <p class="helm-default">Default <code>${value}</code></p>`), `Default for ${id}`);
    }
  }

  const connector = reference.match(/<code id="helm-connector">([\s\S]*?)<\/code>/)?.[1].replace(/<[^>]+>/g, '');
  assert.match(connector, /^        matchLabelKeys:\n          - cf-gateway\.dev\/gateway-uid$/m);
  assert.ok(operations.includes('<a href="/docs/helm/">chart reference</a>'));
  assert.ok(reference.includes('href="/docs/operations/#retire-zone"'));
  for (const fragment of ['retire-zone', 'recover-uninstall']) {
    assert.ok(operations.includes(`id="${fragment}"`));
    assert.ok(operations.includes(`href="#${fragment}"`));
  }
  for (const path of ['README.md', 'charts/cf-gateway/README.md']) {
    const readme = await readFile(new URL(`../../${path}`, import.meta.url), 'utf8');
    assert.ok(readme.includes('(https://cf-gateway.dev/docs/operations/#recover-uninstall)'), path);
  }
  assert.match(install, /href="\/docs\/helm\/"/);
  assert.match(reference, /<a href="\/docs\/helm\/" aria-current="page">Helm settings<\/a>/);
  for (const id of ['helm-values', 'helm-ha', 'helm-connector', 'helm-monitoring']) {
    assert.match(reference, new RegExp(`<div class="snippet-head">[^\n]*role="status"[^\n]*data-copy="${id}"[^\n]*</div>\n    <pre tabindex="0"><code id="${id}">`));
  }
});
