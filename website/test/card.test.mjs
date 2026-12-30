import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import test from 'node:test';
import { gunzipSync, inflateSync } from 'node:zlib';
import { renderCard, wrap } from '../share/card.mjs';
import { parseArticle } from '../src/markdown.mjs';

const readArtwork = async path => gunzipSync(await readFile(new URL('../share/' + path, import.meta.url)));
const atlas = JSON.parse(await readArtwork('glyphs.json.gz'));

test('published headings and descriptions fit their cards without truncation', async () => {
  const docs = new URL('../src/docs/', import.meta.url);
  for (const file of await readdir(docs)) {
    if (!file.endsWith('.md')) continue;
    const body = await readFile(new URL(file, docs), 'utf8');
    const { heading: title } = parseArticle(body, file);
    const description = body.match(/^description: (.+)$/m)?.[1];
    for (const [text, face] of [[title, atlas.title], [description, atlas.description]]) {
      if (text) assert.equal(wrap(text, face, atlas.width).join(' '), text, file);
    }
  }
});

test('long and unsupported text stays in the card text area', async () => {
  const { title, description, width } = atlas;
  assert.deepEqual(wrap(' E\u0301cole   ☃ 🚀', title, width), ['École ? ?']);
  const balanced = wrap('A sentence that would otherwise end with a single word', description, width);
  assert.ok(balanced.length > 1 && balanced.at(-1).includes(' '));
  const long = 'Åg'.repeat(500);
  for (const face of [title, description]) {
    const lines = wrap(long, face, width);
    assert.equal(lines.length, 3);
    assert.ok(lines.at(-1).endsWith('…'));
    for (const line of lines) {
      let x = 0;
      for (const char of line) {
        const glyph = face.glyphs[char];
        assert.ok(Math.round(x) + glyph.x + glyph.width <= width);
        x += glyph.advance;
      }
    }
  }

  const png = renderCard('Guide', long, long);
  const background = await readArtwork('docs.rgb.gz');
  const pixels = inflateSync(png.subarray(41, 41 + png.readUInt32BE(33)));
  const stride = 1200 * 3;
  assert.equal(pixels.length, (stride + 1) * 630);
  const changed = new Set();
  for (let y = 0; y < 630; y++) {
    const start = y * (stride + 1);
    assert.equal(pixels[start], 0);
    for (let i = 0; i < stride; i++) {
      if (pixels[start + 1 + i] === background[y * stride + i]) continue;
      const x = Math.floor(i / 3);
      assert.ok(x >= 65 && x < 752 && y >= 70 && y < 520);
      changed.add(y < 140 ? 'label' : y < 370 ? 'title' : 'description');
    }
  }
  assert.deepEqual([...changed], ['label', 'title', 'description']);
});
