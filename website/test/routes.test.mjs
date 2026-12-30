import assert from 'node:assert/strict';
import test from 'node:test';
import { traceRequest } from '../src/assets/routes.mjs';

test('routes the exact path and descendants to the Service', () => {
  for (const path of ['/notes', '/notes/', '/notes/42', '/notes?view=list']) {
    const result = traceRequest('notes.example.com', path);
    assert.equal(result.rule, 'PathPrefix /notes');
    assert.equal(result.target, 'http://10.96.0.27:8080');
    assert.equal(result.stage, 'service');
  }
});

test('sends unmatched paths on the configured host to the tunnel fallback', () => {
  for (const path of ['/', '/notebook', '/notes-old', '/Notes']) {
    const result = traceRequest('notes.example.com', path);
    assert.equal(result.rule, 'Catch-all');
    assert.equal(result.target, 'http_status:404');
    assert.equal(result.stage, 'tunnel');
  }
});

test('stops other hosts at the DNS example', () => {
  for (const host of ['other.example.com', 'my.notes.example.com']) {
    assert.deepEqual(traceRequest(host, '/notes'), {
      rule: 'No matching DNS record',
      target: 'No tunnel selected',
      stage: 'dns',
    });
  }
});
