import { readFile } from 'node:fs/promises';
import { crc32, deflateSync, gunzipSync } from 'node:zlib';

const width = 1200;
const height = 630;
const stride = 1 + width * 3;
const load = async path => gunzipSync(await readFile(new URL(path, import.meta.url)));
const atlas = JSON.parse(await load('glyphs.json.gz'));
const rgb = await load('docs.rgb.gz');
if (rgb.length !== width * height * 3) throw new Error('Invalid social card background');

// Each PNG scanline starts with a zero filter byte.
const background = Buffer.alloc(stride * height);
for (let y = 0; y < height; y++) {
  rgb.copy(background, y * stride + 1, y * width * 3, (y + 1) * width * 3);
}
for (const face of [atlas.title, atlas.description]) {
  for (const glyph of Object.values(face.glyphs)) glyph.alpha = Buffer.from(glyph.alpha, 'base64');
}

export function wrap(text, face, limit) {
  const plain = Array.from(text.normalize().trim().replace(/\s+/g, ' '), c => face.glyphs[c] ? c : '?').join('');
  let lines = fit(plain, face, limit);
  if (lines.length < 2 || lines.join(' ') !== plain) return lines;

  // Balance the lines at the narrowest width that still fits the same whole words.
  let low = 0;
  while (limit - low > 1) {
    const mid = Math.floor((low + limit) / 2);
    const candidate = fit(plain, face, mid);
    if (candidate.length === lines.length && candidate.join(' ') === plain) {
      lines = candidate;
      limit = mid;
    } else {
      low = mid;
    }
  }
  return lines;
}

function fit(rest, { glyphs, maxLines }, limit) {
  const lines = [];
  while (rest) {
    let x = 0;
    let end = 0;
    for (const char of rest) {
      const glyph = glyphs[char];
      if (Math.round(x) + glyph.x + glyph.width > limit) break;
      x += glyph.advance;
      end++;
    }
    if (end === rest.length) {
      lines.push(rest);
      break;
    }
    if (lines.length + 1 === maxLines) {
      const ellipsis = glyphs['…'];
      while (end && Math.round(x) + ellipsis.x + ellipsis.width > limit) {
        x -= glyphs[rest[--end]].advance;
      }
      lines.push(rest.slice(0, end).trimEnd() + '…');
      break;
    }
    const space = rest.lastIndexOf(' ', end);
    const cut = space > 0 ? space : end;
    lines.push(rest.slice(0, cut));
    rest = rest.slice(cut).trimStart();
  }
  return lines;
}

function draw(pixels, text, face, left, top, color = face.color) {
  let pen = left;
  for (const char of text) {
    const glyph = face.glyphs[char];
    const x = Math.round(pen) + glyph.x;
    const y = top + face.baseline + glyph.y;
    let mask = 0;
    for (let row = 0; row < glyph.height; row++) {
      let offset = (y + row) * stride + 1 + x * 3;
      for (let col = 0; col < glyph.width; col++) {
        const alpha = glyph.alpha[mask++] / 255;
        for (let i = 0; i < 3; i++) {
          pixels[offset] = Math.round(pixels[offset] * (1 - alpha) + color[i] * alpha);
          offset++;
        }
      }
    }
    pen += glyph.advance;
  }
}

function chunk(type, data) {
  const bytes = Buffer.alloc(12 + data.length);
  bytes.writeUInt32BE(data.length);
  bytes.write(type, 4);
  data.copy(bytes, 8);
  bytes.writeUInt32BE(crc32(bytes.subarray(4, -4)), bytes.length - 4);
  return bytes;
}

export function renderCard(section, heading, summary) {
  const { title, description, label, gap, centerY } = atlas;
  const titles = wrap(heading, title, atlas.width);
  const summaries = wrap(summary, description, atlas.width);
  const block = titles.length * title.lineHeight + (summaries.length ? gap : 0) + summaries.length * description.lineHeight;
  let top = Math.round(centerY - block / 2);
  const pixels = Buffer.from(background);
  draw(pixels, section, description, label.x, label.y, label.color);
  for (const line of titles) {
    draw(pixels, line, title, atlas.x, top);
    top += title.lineHeight;
  }
  top += gap;
  for (const line of summaries) {
    draw(pixels, line, description, atlas.x, top);
    top += description.lineHeight;
  }

  const header = Buffer.alloc(13);
  header.writeUInt32BE(width);
  header.writeUInt32BE(height, 4);
  header[8] = 8;
  header[9] = 2;
  return Buffer.concat([
    Buffer.from('89504e470d0a1a0a', 'hex'),
    chunk('IHDR', header),
    chunk('IDAT', deflateSync(pixels, { level: 1 })),
    chunk('IEND', Buffer.alloc(0)),
  ]);
}
