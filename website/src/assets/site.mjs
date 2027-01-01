import { traceRequest } from './routes.mjs';

const lab = document.querySelector('[data-route-lab]');
if (lab) {
  const form = lab.querySelector('form');
  const host = form.elements.namedItem('host');
  const path = form.elements.namedItem('path');
  const request = lab.querySelector('[data-request]');
  const rule = lab.querySelector('[data-rule]');
  const target = lab.querySelector('[data-target]');
  const stages = [...lab.querySelectorAll('[data-stage]')];

  form.hidden = false;
  function renderResult() {
    const result = traceRequest(host.value, path.value);
    request.textContent = `${host.value}${path.value}`;
    rule.textContent = result.rule;
    target.textContent = result.target;
    const lastStage = stages.findIndex((stage) => stage.dataset.stage === result.stage);
    stages.forEach((stage, index) => {
      stage.classList.toggle('is-reached', index <= lastStage);
      if (index === lastStage) stage.setAttribute('aria-current', 'step');
      else stage.removeAttribute('aria-current');
    });
  }

  form.addEventListener('change', renderResult);
  form.addEventListener('submit', (event) => event.preventDefault());
  window.addEventListener('pageshow', renderResult);
  renderResult();
}

function selectSnippet(snippet, selection) {
  const range = document.createRange();
  range.selectNodeContents(snippet);
  selection.removeAllRanges();
  selection.addRange(range);
}

function copyWithSelection(snippet) {
  const selection = window.getSelection();
  const previousRanges = Array.from({ length: selection.rangeCount }, (_, index) => selection.getRangeAt(index));
  selectSnippet(snippet, selection);
  try {
    if (document.execCommand('copy')) {
      selection.removeAllRanges();
      previousRanges.forEach((range) => selection.addRange(range));
      return true;
    }
  } catch {}

  snippet.parentElement.focus();
  selectSnippet(snippet, selection);
  return false;
}

function decodeMarkdown(encoded) {
  const bytes = Uint8Array.from(atob(encoded), char => char.charCodeAt(0));
  return new TextDecoder('utf-8', { ignoreBOM: true }).decode(bytes);
}

function copyPlainText(text) {
  let written = false;
  function onCopy(event) {
    event.preventDefault();
    if (!event.clipboardData) return;
    event.clipboardData.setData('text/plain', text);
    written = true;
  }

  document.addEventListener('copy', onCopy);
  try {
    return document.execCommand('copy') && written;
  } catch {
    return false;
  } finally {
    document.removeEventListener('copy', onCopy);
  }
}

async function copyText(text, snippet) {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {}

  return snippet ? copyWithSelection(snippet) : copyPlainText(text);
}

let copyQueue = Promise.resolve();
for (const button of document.querySelectorAll('[data-copy], [data-markdown]')) {
  const snippet = button.dataset.copy ? document.getElementById(button.dataset.copy) : null;
  const status = button.parentElement.querySelector('[role="status"]');
  let reset;
  button.hidden = false;
  async function copy() {
    status.textContent = '';
    const text = snippet ? snippet.textContent : decodeMarkdown(button.dataset.markdown);
    const copied = await copyText(text, snippet);
    clearTimeout(reset);
    if (copied) {
      status.textContent = snippet ? 'Snippet copied.' : 'Markdown copied.';
      reset = setTimeout(() => {
        status.textContent = '';
      }, 3000);
    } else if (snippet) {
      status.textContent = 'Code selected. Use your browser’s copy command.';
    } else {
      status.textContent = 'Could not copy Markdown.';
    }
  }

  button.addEventListener('click', () => {
    copyQueue = copyQueue.then(copy, copy);
  });
}

const viewer = document.querySelector('.viewer');
if (viewer?.showModal) {
  const image = new Image();
  const frame = viewer.querySelector('.viewer-frame');
  const newTab = viewer.querySelector('a');
  let thumbnail;
  let animation;
  let closing;

  function zoom() {
    if (image.hidden || !frame.animate || matchMedia('(prefers-reduced-motion: reduce)').matches) return;
    const small = thumbnail.getBoundingClientRect();
    const start = closing ? frame.getBoundingClientRect() : small;
    animation?.cancel();
    const full = frame.getBoundingClientRect();
    if (!small.width || !small.height || !full.width || !full.height) return;
    const frames = [start, closing ? small : full].map(rect => {
      const translate = `translate(${rect.left - full.left}px, ${rect.top - full.top}px)`;
      const scale = `scale(${rect.width / full.width}, ${rect.height / full.height})`;
      return { transform: `${translate} ${scale}` };
    });
    return frame.animate(frames, { duration: 200, easing: 'ease-in-out', fill: closing ? 'forwards' : 'none' });
  }

  function dismiss() {
    if (closing) return;
    closing = true;
    animation = zoom();
    if (animation) animation.onfinish = () => viewer.close();
    else viewer.close();
  }

  image.addEventListener('load', () => {
    image.style.setProperty('--image-ratio', image.naturalWidth / image.naturalHeight);
    image.hidden = false;
    if (viewer.open && !closing) animation = zoom();
  });
  image.addEventListener('error', () => { image.hidden = false; });
  viewer.querySelector('[data-close]').addEventListener('click', dismiss);
  viewer.addEventListener('cancel', event => {
    event.preventDefault();
    dismiss();
  });
  viewer.addEventListener('click', (event) => {
    if (event.target === viewer) dismiss();
  });

  for (const link of document.querySelectorAll('a.screenshot')) {
    link.setAttribute('aria-haspopup', 'dialog');
    link.addEventListener('click', (event) => {
      if (event.button || event.ctrlKey || event.metaKey || event.altKey || event.shiftKey) return;
      event.preventDefault();
      animation?.cancel();
      closing = false;
      thumbnail = link.querySelector('img');
      frame.replaceChildren(image);
      const watermark = link.querySelector('.watermark');
      if (watermark) frame.append(watermark.cloneNode());
      image.hidden = true;
      image.alt = thumbnail.alt;
      newTab.href = link.href;
      image.src = link.href;
      link.focus({ preventScroll: true });
      viewer.showModal();
    });
  }
}
