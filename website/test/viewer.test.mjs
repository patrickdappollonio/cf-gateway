import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';

test('the viewer labels both icons and focuses Close', async () => {
  const layout = await readFile(new URL('../src/docs/layout.html', import.meta.url), 'utf8');
  const dialog = layout.match(/<dialog\b[\s\S]*?<\/dialog>/)[0];
  assert.equal(dialog.match(/<(button|a)\b/g).length, 2);
  const button = dialog.match(/<button\b[\s\S]*?<\/button>/)[0];
  assert.match(button, /\bautofocus\b/);
  assert.match(button, /<svg\b[\s\S]*<\/svg>\s*Close\s*<\/button>/);
  const link = dialog.match(/<a\b[\s\S]*?<\/a>/)[0];
  assert.match(link, /target="_blank"/);
  assert.match(link, /rel="noopener"/);
  assert.match(link, /<svg\b[\s\S]*<\/svg>\s*Open in new tab\s*<\/a>/);
});

test('screenshots open a dialog with close and backdrop dismissal, preserving modified clicks', async (t) => {
  let watermark = { cloneNode: () => ({ className: 'watermark' }) };
  const link = Object.assign(new EventTarget(), {
    href: 'https://host/assets/route.png',
    querySelector: selector => selector === 'img' ? {
      alt: 'Route details',
      getBoundingClientRect: () => ({ left: 20, top: 45, width: 150, height: 75 }),
    } : selector === '.watermark' ? watermark : null,
    setAttribute(name, value) { this[name] = value; },
    focus() { document.activeElement = this; },
  });
  const close = new EventTarget();
  const newTab = {};
  const frame = {
    replaceChildren(image) { this.image = image; this.overlay = null; },
    append(overlay) { this.overlay = overlay; },
    getBoundingClientRect() { return this.image.getBoundingClientRect(); },
  };
  const viewer = Object.assign(new EventTarget(), {
    open: false,
    querySelector: selector => selector === '[data-close]' ? close : selector === 'a' ? newTab : selector === '.viewer-frame' ? frame : null,
    showModal() {
      this.opener = document.activeElement;
      this.open = true;
    },
    close() { this.open = false; },
  });
  globalThis.document = {
    querySelector: selector => selector === '.viewer' ? viewer : null,
    querySelectorAll: selector => selector === 'a.screenshot' ? [link] : [],
  };
  globalThis.Image = class extends EventTarget {
    style = { setProperty(name, value) { this[name] = String(value); } };
    getBoundingClientRect() { return { left: 10, top: 15, width: 300, height: 150 }; }
  };
  const motion = { matches: false };
  globalThis.matchMedia = query => query === '(prefers-reduced-motion: reduce)' ? motion : { matches: false };
  t.after(() => {
    delete globalThis.document;
    delete globalThis.Image;
    delete globalThis.matchMedia;
  });

  await import('../src/assets/site.mjs?viewer');
  assert.equal(link['aria-haspopup'], 'dialog');
  for (const modifier of ['ctrlKey', 'metaKey', 'shiftKey', 'altKey', 'button']) {
    const event = Object.assign(new Event('click', { cancelable: true }), { [modifier]: 1 });
    assert.ok(link.dispatchEvent(event));
    assert.equal(viewer.open, false);
  }

  const event = new Event('click', { cancelable: true });
  link.dispatchEvent(event);
  assert.ok(event.defaultPrevented);
  assert.ok(viewer.open);
  assert.equal(viewer.opener, link);
  assert.equal(frame.overlay?.className, 'watermark');
  assert.equal(frame.image.src, link.href);
  assert.equal(newTab.href, link.href);
  assert.equal(frame.image.alt, 'Route details');
  for (const [naturalWidth, naturalHeight] of [[960, 527], [300, 600]]) {
    Object.assign(frame.image, { naturalWidth, naturalHeight });
    frame.image.dispatchEvent(new Event('load'));
    assert.equal(frame.image.style['--image-ratio'], String(naturalWidth / naturalHeight));
  }

  const imageClick = new Event('click', { bubbles: true });
  Object.defineProperty(imageClick, 'target', { value: frame.image });
  viewer.dispatchEvent(imageClick);
  assert.ok(viewer.open);
  viewer.dispatchEvent(new Event('click'));
  assert.equal(viewer.open, false);

  link.dispatchEvent(new Event('click', { cancelable: true }));
  assert.ok(viewer.open);
  close.dispatchEvent(new Event('click'));
  assert.equal(viewer.open, false);

  const animations = [];
  frame.animate = frames => {
    const animation = { frames, cancel() {} };
    animations.push(animation);
    return animation;
  };
  watermark = null;
  link.href = 'https://host/assets/other.png';
  link.dispatchEvent(new Event('click', { cancelable: true }));
  assert.equal(newTab.href, link.href);
  frame.image.dispatchEvent(new Event('load'));
  assert.equal(frame.overlay, null);
  assert.equal(animations.length, 1);
  assert.deepEqual(animations[0].frames, [
    { transform: 'translate(10px, 30px) scale(0.5, 0.5)' },
    { transform: 'translate(0px, 0px) scale(1, 1)' },
  ]);
  const escape = new Event('cancel', { cancelable: true });
  viewer.dispatchEvent(escape);
  assert.ok(escape.defaultPrevented);
  close.dispatchEvent(new Event('click'));
  assert.ok(viewer.open);
  assert.equal(animations.length, 2);
  assert.deepEqual(animations[1].frames, animations[0].frames.toReversed());
  animations[1].onfinish();
  assert.equal(viewer.open, false);

  motion.matches = true;
  link.dispatchEvent(new Event('click', { cancelable: true }));
  frame.image.dispatchEvent(new Event('load'));
  viewer.dispatchEvent(new Event('click'));
  assert.equal(viewer.open, false);
  assert.equal(animations.length, 2);
});
