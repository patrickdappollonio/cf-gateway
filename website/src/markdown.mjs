const escapeText = (text) => text.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;');
export const escape = text => escapeText(text).replaceAll('"', '&quot;');

const token = (type, text) => `<span class="${type}">${escapeText(text)}</span>`;

function highlightYAML(code) {
  let scalarIndent = Infinity;
  return code.split('\n').map(line => {
    if (!line.trim()) return line;
    if (line.search(/\S/) > scalarIndent) return token('yaml-value', line);
    const [, prefix, key, rest] = /^(\s*(?:- )?)(?:([\w./-]+:)(?=\s|$))?(.*)$/s.exec(line);
    const parts = rest.matchAll(/"(?:\\.|[^"\\])*"|'[^']*'|(?<!\S)#.*/gs);
    const comment = Array.from(parts).find(([part]) => part.startsWith('#'));
    const value = rest.slice(0, comment?.index);
    scalarIndent = /^[|>][-+]?$/.test(value.trim()) ? prefix.length : Infinity;
    const type = /^(---|\.\.\.)$/.test(value.trim()) ? 'yaml-marker' : 'yaml-value';
    return prefix + (key ? token('yaml-key', key) : '') + (value ? token(type, value) : '')
      + (comment ? token('yaml-comment', comment[0]) : '');
  }).join('\n');
}

function highlightShell(code) {
  const parts = /\\\n|[^\S\n]+|\n|(?<!\S)#.*|'[^'\n]*'|"(?:\\.|[^"\\\n])*"|\$\(|\$\{[^}\n]*\}|\$\w+|[|&;()<>]+|\\.|[^\s\\'"$|&;()<>]+|./g;
  let command = true;
  return code.replace(parts, part => {
    if (part === '\n') command = true;
    if (!part.trim()) return part;
    if (part.startsWith('#')) return token('sh-comment', part);
    if (part === '\\\n') return token('sh-operator', '\\') + '\n';
    if (part === '$(' || /^[|&;()<>]/.test(part)) {
      command = part === '$(' || /^[|&;(]/.test(part);
      return token('sh-operator', part);
    }
    if (part.startsWith("'")) return token('sh-string', part);
    if (part.startsWith('"')) {
      const content = part.split(/(\\.|\$\{[^}]*\}|\$\w+)/)
        .map(piece => piece.startsWith('$') ? token('sh-variable', piece) : escapeText(piece));
      return `<span class="sh-string">${content.join('')}</span>`;
    }
    if (part.startsWith('$')) return token('sh-variable', part);
    const assignment = /^([a-zA-Z_]\w*|--?[\w-]+)=(.*)$/.exec(part);
    if (assignment) {
      const [, name, value] = assignment;
      const type = name.startsWith('-') ? 'sh-flag' : 'sh-variable';
      return token(type, name) + '=' + (value ? token('sh-string', value) : '');
    }
    if (/^--?[\w-]+$/.test(part)) return token('sh-flag', part);
    const first = command;
    command = false;
    return token(first ? 'sh-command' : 'sh-argument', part);
  });
}

export function snippet(id, label, code, language, copyLabel = label) {
  let source = code.replaceAll('\r\n', '\n');
  if (language === 'sh') source = source.replace(/\n+$/, '');
  else if (language !== 'yaml') source = source.replace(/\n$/, '');
  const html = language === 'yaml' ? highlightYAML(source) : language === 'sh' ? highlightShell(source) : escapeText(source);
  return `<div class="snippet">
    <div class="snippet-head"><span>${escape(label)}</span><span class="copy-status" role="status"></span><button type="button" data-copy="${id}" aria-label="Copy ${escape(copyLabel)}" hidden>Copy</button></div>
    <pre tabindex="0"><code id="${id}">${html}</code></pre>
  </div>`;
}

function inline(text, plain = false) {
  const token = /`([^`]+)`|\[([^\]]+)\]\((\/(?!\/)[^\s)]*|(?:https?:\/\/|#)[^\s)]+)\)|(\*\*|\*)((?:`[^`]+`|[^`])+?)\4/g;
  return text.replace(token, (_, code, label, href, marker, content) => {
    if (plain) return code ?? inline(label ?? content, true);
    if (code) return `<code>${code}</code>`;
    if (href) {
      const download = href.startsWith('/examples/') ? ' download' : '';
      return `<a href="${href.replaceAll('"', '&quot;')}"${download}>${inline(label)}</a>`;
    }
    const tag = marker === '**' ? 'strong' : 'em';
    return `<${tag}>${inline(content)}</${tag}>`;
  });
}

const headingPattern = /^(#{1,3}) (.+)$/;
const boldTitle = /^\*\*((?:`[^`]+`|(?!\*\*)[^`])+)\*\*$/;
const calloutLabel = type => type[0] + type.slice(1).toLowerCase();
const fenceLabel = info => /^#([\w-]+)(?:[ \t]+(.+))?$/.exec(info.trim()) ?? [];

function parseCallout(block) {
  const type = /^> \[!(WARNING|NOTE|TIP)\]\n>/.exec(block)?.[1];
  if (!type) return;
  const [, first, next] = block.split('\n', 3);
  const line = first.replace(/^> ?/, '').trimEnd();
  const title = line.startsWith('### ') ? line.slice(4) : boldTitle.exec(line)?.[1];
  return { type, title, first, next };
}

export function parseArticle(source, file) {
  const body = source.trimEnd();
  const parts = body.split(/(\r?\n\r?\n)/);
  const blocks = [];
  let heading, anchor;
  for (let i = 0; i < parts.length; i += 2) {
    const index = i;
    let block = parts[i].trimStart().replaceAll('\r\n', '\n');
    if (!block) continue;
    const target = /^<a id="([\w.-]+)"><\/a>$/.exec(block.trim());
    if (target && !anchor) {
      anchor = target[1];
      continue;
    }
    const fence = /^(`{3,}|~{3,})[ \t]*([^# \t]*)[ \t]*(.*)$/.exec(block.split('\n')[0]);
    const closing = fence && new RegExp(`\\n {0,3}${fence[1][0]}{${fence[1].length},}[ \\t]*$`);
    while (fence && !closing.test(block)) {
      i += 2;
      if (i >= parts.length) throw new Error(`Unclosed fence in ${file}`);
      block += '\n\n' + parts[i].replaceAll('\r\n', '\n');
    }
    const match = headingPattern.exec(block.trim());
    const callout = parseCallout(block);
    if (anchor && !callout && !['##', '###'].includes(match?.[1])) {
      throw new Error(`Expected heading after #${anchor} in ${file}`);
    }
    if (match?.[1] === '#') heading ??= inline(match[2], true);
    const raw = parts.slice(index, i + 2).join('');
    const summary = /^<details( id="[\w.-]+")?><summary>([^<>\n]+)<\/summary>$/.exec(block.trim());
    const example = /^\{\{([\w-]+)\}\}$/.exec(block.trim())?.[1];
    blocks.push({ raw, block, fence, heading: match, anchor, callout, summary, example });
    anchor = undefined;
  }
  if (anchor) throw new Error(`Missing heading after #${anchor} in ${file}`);
  return { blocks, heading, trailing: source.slice(body.length) };
}

export function articleMarkdown({ blocks, trailing }, examples, url) {
  const tokens = /\\.|(`+)[\s\S]*?\1|(\[[^\[\]\n]*\]\()([^\s)]+)\)/g;
  const markdown = blocks.map(({ raw, block, fence, heading, callout, summary, example }) => {
    if (example) return raw.replace(`{{${example}}}`, () => examples[example].markdown);
    const newline = raw.includes('\r\n') ? '\r\n' : '\n';
    if (fence) {
      const [, marker, language, info] = fence;
      const [, , label] = fenceLabel(info);
      const caption = /^title="([^"]+)"$/.exec(label ?? info.trim())?.[1] ?? label;
      const prefix = caption ? caption + newline + newline : '';
      return raw.replace(fence[0], () => prefix + marker + language);
    }
    if (block.trim() === '</details>') return '';
    let text = raw;
    if (summary) text = raw.replace(summary[0], () => `**${summary[2]}**`);
    if (heading) text = raw.replace(/[ \t]+\{#[\w.-]+\}(?=\s*$)/, '');
    if (callout?.title) {
      const { first, title, next } = callout;
      const bold = boldTitle.test(title) ? title : `**${title}**`;
      const separator = next && next.trim() !== '>' ? newline + '>' : '';
      text = raw.replace(first, () => `> ${bold}${separator}`);
    }
    return text.replace(tokens, (match, code, label, href) => {
      if (!href || URL.canParse(href)) return match;
      return label + new URL(href, url).href + ')';
    });
  });
  return markdown.join('').trimStart() + trailing;
}

function list(lines, flow = false) {
  const tag = lines[0].startsWith('- ') ? 'ul' : 'ol';
  const items = lines.map(line => `<li>${inline(line.replace(/^(?:-|\d+\.) /, ''))}</li>`);
  return `<${tag}${flow ? ' class="request-flow"' : ''}>${items.join('\n')}</${tag}>`;
}

function annotationGroup(block) {
  const [title, ...links] = block.trim().split('\n');
  if (/^(?:-|\d+\.) /.test(title) || !links.length) return;
  if (!links.every(line => /^- \[`[\w-]+`\]\(#annotation-[\w-]+\)$/.test(line))) return;
  return `<div><p>${inline(escapeText(title))}</p>${list(links)}</div>`;
}

function calloutIcon(type) {
  const shape = {
    WARNING: '<path d="M12 3 22 21H2Z M12 10v4 M12 17h.01"/>',
    NOTE: '<circle cx="12" cy="12" r="10"/><path d="M12 11v5 M12 7h.01"/>',
    TIP: '<path d="M9 16c0-3-4-3-4-8a7 7 0 0 1 14 0c0 5-4 5-4 8Z M9 19h6 M11 22h2"/>',
  }[type];
  return `<svg aria-hidden="true" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linejoin="round" stroke-linecap="round">${shape}</svg>`;
}

function definitions(text) {
  const entries = text.replaceAll('\\\n', '<br>').split(/\n(?!: )/).map(entry => {
    const [term, description] = entry.split('\n: ');
    return `<div><dt>${inline(term)}</dt><dd>${inline(description)}</dd></div>`;
  });
  return `<dl class="doc-definitions">${entries.join('\n')}</dl>`;
}

export function* elementIDs(html) {
  const markup = html.replace(/<!--[\s\S]*?-->/g, '');
  const elementID = /<[a-z](?:"[^"]*"|'[^']*'|[^<>"'])*?\sid\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>]+))/gi;
  for (const [, quoted, single, bare] of markup.matchAll(elementID)) {
    yield quoted ?? single ?? bare;
  }
}

function renderHeading(tag, title, id, { linked = false, icon = '' } = {}) {
  const label = inline(title, true).replaceAll('"', '&quot;');
  const text = linked ? `<a href="#${id}">${inline(title)}</a>` : inline(title);
  const permalink = `<a class="permalink" href="#${id}" aria-label="Go to ${label}">#</a>`;
  return `<${tag} id="${id}" aria-label="${label}">${icon}${text}${permalink}</${tag}>`;
}

export function renderArticle({ blocks }, file, examples, layout, hasAsset, templateIDs = []) {
  const unanchored = [];
  const helm = layout === 'helm';
  const html = [];
  let topic, annotation, paragraphClass;
  let disclosure = false;
  let introEnd = 0;
  let counter = 0;

  function addHeading(tag, title, anchor, options) {
    if (anchor) html.push(renderHeading(tag, title, anchor, options));
    else {
      unanchored.push({ tag, title, index: html.length, options });
      html.push('');
    }
  }

  for (let i = 0; i < blocks.length; i++) {
    const { block, fence, heading, anchor, callout, summary, example } = blocks[i];
    if (fence) {
      const [, , language, info] = fence;
      const [, id, label] = fenceLabel(info);
      const body = block.slice(fence[0].length + 1, block.lastIndexOf('\n') + 1);
      if (annotation) {
        html.push(snippet(`yaml-${annotation}`, 'Route YAML', body, language, `${annotation} example`), '</section>');
        annotation = undefined;
      } else {
        html.push(snippet(id ?? `example-${++counter}`, label ?? language, body, language));
      }
      continue;
    }

    if (callout) {
      const label = calloutLabel(callout.type);
      const lines = block.split('\n').slice(callout.title ? 2 : 1).map(line => line.replace(/^> ?/, ''));
      html.push(`<div class="doc-${label.toLowerCase()}" role="note" aria-label="${label}">`);
      addHeading('h3', escapeText(callout.title ?? label), anchor, { icon: calloutIcon(callout.type) });
      for (const text of lines.join('\n').trim().split(/\n\s*\n/)) {
        html.push(`<p>${inline(escapeText(text))}</p>`);
      }
      html.push('</div>');
      continue;
    }

    if (summary || block.trim() === '</details>') {
      if (Boolean(summary) === disclosure) throw new Error(`Unexpected details tag in ${file}`);
      disclosure = Boolean(summary);
      html.push(summary ? `<details${summary[1] ?? ''}><summary>${escapeText(summary[2])}</summary>` : '</details>');
      continue;
    }

    if (layout === 'routing' && topic === 'annotations' && !annotation) {
      const groups = [];
      while (i + groups.length < blocks.length) {
        const group = annotationGroup(blocks[i + groups.length].block);
        if (!group) break;
        groups.push(group);
      }
      if (groups.length) {
        i += groups.length - 1;
        html.push(`<nav class="annotation-index" aria-label="Route annotation index">${groups.join('\n')}</nav>`);
        continue;
      }
    }

    const text = escapeText(block.trim());
    const image = /^!\[([^\]\n]*)\]\((.*)\)$/.exec(block.trim());
    if (image) {
      const [, alt, url] = image;
      if (!alt.trim() || !/^\/assets\/(?:[\w-]+\/)*[\w.-]+\.(?:png|jpe?g|webp|gif|avif)$/i.test(url) || !hasAsset(url)) {
        throw new Error(`Invalid or missing image in ${file}: ${url}`);
      }
      const watermark = url.startsWith('/assets/cloudflare/') ? '<span class="watermark" aria-hidden="true"></span>' : '';
      html.push(`<a class="screenshot" target="_blank" rel="noopener" href="${url}" aria-label="View image: ${escape(alt)}"><img src="${url}" alt="${escape(alt)}" loading="lazy">${watermark}</a>`);
    } else if (example) {
      if (!Object.hasOwn(examples, example)) throw new Error(`Unknown example ${example}`);
      const shared = examples[example];
      html.push(example === 'full-example'
        ? `<details><summary>View notes.yaml</summary>${shared.html}</details>`
        : shared.html);
    } else if (heading) {
      if (annotation) throw new Error(`Missing YAML example for ${annotation}`);
      const [, hashes, rawTitle] = heading;
      const title = escapeText(rawTitle);
      const tag = 'h' + hashes.length;
      const key = /^`([\w.-]+)`$/.exec(title)?.[1];
      if (tag === 'h3' && key && (helm || (layout === 'routing' && topic === 'annotations'))) {
        const id = helm ? key : `annotation-${key}`;
        if (anchor !== id) throw new Error(`Expected anchor #${id} in ${file}`);
        if (!helm) {
          annotation = key;
          paragraphClass = 'annotation-scope';
          html.push(`<section class="route-annotation" aria-labelledby="${id}">`);
        }
        addHeading(tag, title, id, { linked: true });
        continue;
      }
      paragraphClass = undefined;
      if (tag === 'h1' && !introEnd) {
        introEnd = html.length + 1;
        paragraphClass = 'doc-lead';
      }
      if (tag === 'h2') {
        if (helm && !anchor) throw new Error(`Missing Helm section ID for ${title}`);
        if (helm && topic) html.push('</section>');
        topic = anchor;
        if (helm) html.push(`<section aria-labelledby="${topic}">`);
      }
      addHeading(tag, title, anchor);
    } else if (/^(?:-|\d+\.) /.test(text)) {
      const lines = text.split('\n');
      if (introEnd && html.length === introEnd && lines.every(line => /^- \[[^\]]+\]\(#[\w.-]+\)$/.test(line))) {
        const label = helm ? 'Helm settings by topic' : 'On this page';
        html.push(`<nav class="on-page" aria-label="${label}">${inline(text.replace(/^- /gm, ''))}</nav>`);
      } else {
        html.push(list(lines, topic === 'request-flow'));
      }
    } else if (text.includes('\n: ')) {
      html.push(definitions(text));
    } else {
      if (paragraphClass === 'doc-lead' && html.length !== introEnd) paragraphClass = undefined;
      if (paragraphClass === 'doc-lead') introEnd++;
      else if (helm && text.startsWith('Default `')) paragraphClass = 'helm-default';
      html.push(`<p${paragraphClass ? ` class="${paragraphClass}"` : ''}>${inline(text)}</p>`);
      paragraphClass = undefined;
    }
  }
  if (annotation) throw new Error(`Missing YAML example for ${annotation}`);
  if (disclosure) throw new Error(`Unclosed details in ${file}`);
  if (helm && topic) html.push('</section>');
  const ids = new Set([...templateIDs, ...elementIDs(html.join('\n'))]);
  for (const { tag, title, index, options } of unanchored) {
    const slug = inline(title, true).toLowerCase().replace(/&(amp|lt|gt);/g, ' ')
      .replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'section';
    let id = slug;
    for (let suffix = 2; ids.has(id); suffix++) id = `${slug}-${suffix}`;
    ids.add(id);
    html[index] = renderHeading(tag, title, id, options);
  }
  const intro = html.splice(0, introEnd).join('\n');
  const article = helm ? `<div class="helm-reference">${html.join('\n  ')}</div>` : html.join('\n');
  return { intro, article };
}
