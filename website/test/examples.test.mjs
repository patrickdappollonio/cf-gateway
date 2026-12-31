import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createHash, X509Certificate } from 'node:crypto';
import { once } from 'node:events';
import { readFile } from 'node:fs/promises';
import net from 'node:net';
import test from 'node:test';
import { rootCertificates } from 'node:tls';
import { runInNewContext } from 'node:vm';

test('TCP example echoes only the first newline-terminated line within 256 bytes', async t => {
  const yaml = await readFile(new URL('../src/examples/tcp.yaml', import.meta.url), 'utf8');
  const code = yaml.match(/command: \["node", "-e"\]\s+args:\s+- \|\n([\s\S]*?)\n +ports:/)[1];
  assert.match(code, /\.listen\(9000, '0.0.0.0'\)/);
  const server = runInNewContext(code.replace("9000, '0.0.0.0'", "0, '127.0.0.1'"), {
    Buffer, require: name => name === 'node:net' && net,
  });
  t.after(() => server.close());
  await once(server, 'listening');
  async function echo(message) {
    const socket = net.connect(server.address().port, '127.0.0.1');
    socket.setTimeout(5000, () => socket.destroy(new Error('echo timed out')));
    socket.write(message);
    const chunks = [];
    for await (const chunk of socket) chunks.push(chunk);
    return Buffer.concat(chunks).toString();
  }
  const limit = 'é'.repeat(127) + 'x\n';
  assert.equal(await echo(limit + 'ignored\n'), limit);
  assert.equal(await echo('é'.repeat(128) + '\n'), '');
  assert.equal(await echo('partial'), '');
});

test('connector CA check verifies canonical PEM, revision, active pods and Gateway generation', async () => {
  const guide = await readFile(new URL('../src/docs/backend-tls.md', import.meta.url), 'utf8');
  const code = guide.match(/node - <<'NODE'\n([\s\S]*?)\nNODE/)[1];
  const digest = text => createHash('sha256').update(text).digest('hex') + '.crt';
  const [first, second] = rootCertificates.slice(0, 2).map(cert => cert.trim() + '\n');
  const path = digest('notes-tls/notes-trust');
  function canonical(cert) {
    const base64 = new X509Certificate(cert).raw.toString('base64');
    return '-----BEGIN CERTIFICATE-----\n' + base64.match(/.{1,64}/g).join('\n') + '\n-----END CERTIFICATE-----\n';
  }
  const key = digest(canonical(first) + canonical(second));
  const items = [{ path, key }];
  const spec = { volumes: [{ name: 'cf-gateway-ca', secret: { items } }] };
  const metadata = { annotations: { 'cf-gateway.dev/ca-uid': 'bundle' } };
  const pod = { metadata, spec: structuredClone(spec), status: { conditions: [{ type: 'Ready', status: 'True' }] } };
  const deployment = {
    metadata: { generation: 4, annotations: { 'deployment.kubernetes.io/revision': '3' } },
    status: { observedGeneration: 4 }, spec: { replicas: 1, template: { metadata, spec } },
  };
  const programmed = { type: 'Programmed', status: 'True', observedGeneration: 2 };
  const gateway = { metadata: { uid: 'demo', generation: 2 }, status: { conditions: [programmed] } };
  const commands = [
    '-n notes-tls get gateway public -o json',
    '-n cf-gateway get deployment/cfg-demo -o json',
    '-n cf-gateway rollout status deployment/cfg-demo --revision=3 --timeout=5m',
    '-n cf-gateway get pods -l cf-gateway.dev/gateway-uid=demo -o json',
    '-n notes-tls get gateway public -o json',
    '-n cf-gateway get deployment/cfg-demo -o json',
  ];
  function check({ finalGateway = gateway, finalDeployment = deployment, active = [pod] } = {}) {
    const calls = [];
    const pods = { items: [...active, { status: { phase: 'Succeeded' } }, { status: { phase: 'Failed' } }] };
    const replies = [gateway, deployment, '', pods, finalGateway, finalDeployment];
    const modules = {
      'node:crypto': { createHash, X509Certificate },
      'node:fs': { readFileSync: () => (first + second + first).replaceAll('\n', '\r\n') },
      'node:child_process': { execFileSync(file, args, options) {
        assert.equal(file, 'kubectl');
        calls.push(args.join(' '));
        const reply = replies.shift();
        const input = JSON.stringify(reply);
        if (reply !== pods) return input;
        return execFileSync(process.execPath, ['-e', 'process.stdin.pipe(process.stdout)'], { ...options, input });
      } },
    };
    let message;
    runInNewContext(code, {
      require: name => modules[name],
      console: { log() {}, error(text) { message = text; } },
      process: { exit() { throw Error(message); } },
    });
    assert.deepEqual(calls, commands);
  }
  check();
  assert.throws(() => check({ finalGateway: { ...gateway, metadata: { uid: 'new', generation: 2 } } }), /Gateway programming/);
  assert.throws(() => check({ finalDeployment: { metadata: { generation: 5 } } }), /Deployment changed/);
  assert.throws(() => check({ active: [pod, pod] }), /replica count/);
  const largePod = { ...pod, status: { ...pod.status, message: 'x'.repeat(16384) } };
  deployment.spec.replicas = 64;
  check({ active: Array(64).fill(largePod) });
  deployment.spec.replicas = 1;
  programmed.observedGeneration--;
  assert.throws(check, /Gateway programming/);
  programmed.observedGeneration++;
  pod.metadata = { annotations: { 'cf-gateway.dev/ca-uid': 'old' } };
  assert.throws(check, /old pods/);
  pod.metadata = { ...metadata, deletionTimestamp: '2026-01-01T00:00:00Z' };
  assert.throws(check, /old pods/);
  pod.metadata = metadata;
  pod.status.conditions[0].status = 'False';
  assert.throws(check, /old pods/);
  pod.status.conditions[0].status = 'True';
  const podItems = pod.spec.volumes[0].secret.items;
  podItems.splice(0, 1, { path, key: 'old' }, { path: 'other', key });
  assert.throws(check, /old pods/);
  podItems.splice(0, 2, { path, key });
  items.splice(0, 1, { path, key: 'old' }, { path: 'other', key });
  assert.throws(check, /expected bundle/);
});
