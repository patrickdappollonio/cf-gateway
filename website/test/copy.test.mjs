import assert from 'node:assert/strict';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';

const code = 'data: |+\n  value  \n\n';
const markdown = '\ufeff---\r\nlabel: ✨\r\n---\r\n# Hi\n{{full-example}}  \n\n';

for (const { name, modern, legacy, expected, page } of [
  { name: 'copies on plain HTTP', legacy: true, expected: 'Snippet copied.' },
  { name: 'uses the Clipboard API when available', modern: 'writes', expected: 'Snippet copied.' },
  { name: 'copies after a Clipboard API rejection', modern: 'rejects', legacy: true, expected: 'Snippet copied.' },
  { name: 'selects the code when the browser blocks copying', legacy: false, expected: 'Code selected.' },
  { name: 'copies raw Markdown via the Clipboard API', page: true, modern: 'writes', expected: 'Markdown copied.' },
  { name: 'copies raw Markdown on HTTP', page: true, legacy: true, expected: 'Markdown copied.' },
  { name: 'copies raw Markdown after rejection', page: true, modern: 'rejects', legacy: true, expected: 'Markdown copied.' },
  { name: 'reports blocked Markdown copy', page: true, legacy: false, expected: 'Could not copy' },
  { name: 'reports missing copy event', page: true, legacy: 'no event', expected: 'Could not copy' },
]) {
  test(name, async (t) => {
    let copied, focused;
    const commands = [];
    const status = { textContent: '' };
    const pre = { focus: () => { focused = pre; } };
    const snippet = { textContent: code, parentElement: pre };
    const button = Object.assign(new EventTarget(), {
      hidden: true,
      dataset: page ? { markdown: Buffer.from(markdown).toString('base64') } : { copy: 'example' },
      parentElement: { querySelector: selector => selector === '[role="status"]' ? status : null },
    });
    const original = { text: 'unrelated selection' };
    const ranges = page ? [original] : [];
    let onCopy;
    const selection = {
      get rangeCount() { return ranges.length; },
      getRangeAt: (index) => ranges[index],
      removeAllRanges: () => { ranges.length = 0; },
      addRange: (range) => ranges.push(range),
    };

    const navigatorDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'navigator');
    Object.defineProperty(globalThis, 'navigator', {
      configurable: true,
      value: {
        clipboard: modern && {
          async writeText(text) {
            if (modern === 'rejects') throw new Error('Clipboard access denied');
            copied = text;
          },
        },
      },
    });
    globalThis.document = {
      querySelector: () => null,
      querySelectorAll: selector => selector === '[data-copy], [data-markdown]' ? [button] : [],
      getElementById: () => snippet,
      createRange: () => ({
        selectNodeContents(node) { this.text = node.textContent; },
      }),
      addEventListener(type, fn) { if (type === 'copy') onCopy = fn; },
      removeEventListener(type, fn) { if (type === 'copy' && fn === onCopy) onCopy = undefined; },
      execCommand(command) {
        commands.push(command);
        if (legacy === 'no event') return true;
        if (onCopy && legacy) {
          let data, prevented;
          onCopy({
            clipboardData: { setData(type, text) { if (type === 'text/plain') data = text; } },
            preventDefault() { prevented = true; },
          });
          copied = prevented ? data : ranges[0]?.text;
          return true;
        }
        if (legacy) copied = ranges[0]?.text;
        return legacy;
      },
    };
    globalThis.window = { getSelection: () => selection };
    t.after(() => {
      Object.defineProperty(globalThis, 'navigator', navigatorDescriptor);
      delete globalThis.document;
      delete globalThis.window;
    });
    t.mock.timers.enable({ apis: ['setTimeout'] });

    await import('../src/assets/site.mjs?case=' + encodeURIComponent(name));
    assert.equal(button.hidden, false);
    button.dispatchEvent(new Event('click'));
    await setImmediate();
    assert.ok(status.textContent.startsWith(expected));
    assert.deepEqual(commands, modern === 'writes' ? [] : ['copy']);

    if (page) {
      assert.deepEqual(ranges, [original]);
      assert.equal(focused, undefined);
      assert.equal(onCopy, undefined);
      if (modern === 'writes' || legacy === true) assert.equal(copied, markdown);
    } else if (legacy === false) {
      assert.equal(focused, pre);
      assert.equal(ranges[0]?.text, code);
    } else {
      assert.equal(copied, code);
      assert.equal(ranges.length, 0);
    }
  });
}

test('a delayed Markdown rejection cannot overwrite a later snippet copy', async (t) => {
  const first = Promise.withResolvers();
  const writes = [];
  const snippetStatus = {};
  const markdownStatus = {};
  const snippet = Object.assign(new EventTarget(), {
    dataset: { copy: 'example' },
    parentElement: { querySelector: selector => selector === '[role="status"]' ? snippetStatus : null },
  });
  const page = Object.assign(new EventTarget(), {
    dataset: { markdown: Buffer.from(markdown).toString('base64') },
    parentElement: { querySelector: selector => selector === '[role="status"]' ? markdownStatus : null },
  });
  navigator.clipboard = {
    async writeText(text) {
      if (text === markdown) return first.promise;
      writes.push(text);
    },
  };
  globalThis.document = Object.assign(new EventTarget(), {
    querySelector: () => null,
    querySelectorAll: selector => selector === '[data-copy], [data-markdown]' ? [page, snippet] : [],
    getElementById: () => ({ textContent: code }),
    execCommand(command) {
      const event = new Event(command, { cancelable: true });
      event.clipboardData = { setData: (_, text) => writes.push(text) };
      this.dispatchEvent(event);
      return event.defaultPrevented;
    },
  });
  t.after(() => {
    delete navigator.clipboard;
    delete globalThis.document;
  });
  t.mock.timers.enable({ apis: ['setTimeout'] });

  await import('../src/assets/site.mjs?overlap');
  for (const control of [page, snippet]) {
    control.dispatchEvent(new Event('click'));
    await setImmediate();
  }
  assert.deepEqual(writes, []);
  first.reject(new Error('Clipboard access denied'));
  await setImmediate();
  assert.deepEqual(writes, [markdown, code]);
  assert.equal(snippetStatus.textContent, 'Snippet copied.');
  assert.equal(markdownStatus.textContent, 'Markdown copied.');
});
