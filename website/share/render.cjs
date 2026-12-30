const { writeFile } = require('node:fs/promises');
const { join } = require('node:path');
const { pathToFileURL } = require('node:url');
const { gzipSync } = require('node:zlib');
const { chromium } = require('playwright');

async function artwork(png) {
  const image = new Image();
  image.src = 'data:image/png;base64,' + png;
  await image.decode();
  const canvas = document.createElement('canvas');
  canvas.width = image.width;
  canvas.height = image.height;
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  ctx.drawImage(image, 0, 0);
  const rgb = [];
  for (let y = 0; y < image.height; y++) {
    const row = ctx.getImageData(0, y, image.width, 1).data;
    rgb.push(String.fromCharCode(...row.filter((_, i) => i % 4 !== 3)));
  }
  return btoa(rgb.join(''));
}

async function atlas() {
  const canvas = document.createElement('canvas');
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  const chars = Array.from({ length: 224 }, (_, i) => String.fromCharCode(i + 32))
    .filter(c => c < '\x7f' || c >= '\xa0').join('') + 'ŒœŠšŸŽž–—‘’‚“”„•…‹›€™←↑→↓−';

  async function face(element) {
    const style = getComputedStyle(element);
    const font = `${style.fontWeight} ${style.fontSize} ${style.fontFamily}`;
    await document.fonts.load(font);
    ctx.font = font;
    const tracking = parseFloat(style.letterSpacing);
    const glyphs = {};
    for (const char of chars) {
      const metrics = ctx.measureText(char);
      const x = -metrics.actualBoundingBoxLeft - 1;
      const y = -metrics.actualBoundingBoxAscent - 1;
      const width = metrics.actualBoundingBoxRight - x + 1;
      const height = metrics.actualBoundingBoxDescent - y + 1;
      ctx.clearRect(0, 0, width, height);
      ctx.fillText(char, -x, -y);
      const alpha = ctx.getImageData(0, 0, width, height).data.filter((_, i) => i % 4 === 3);
      const advance = metrics.width ? metrics.width + tracking : 0;
      glyphs[char] = { x, y, width, height, advance, alpha: btoa(String.fromCharCode(...alpha)) };
    }
    const lineHeight = parseInt(style.lineHeight);
    const { fontBoundingBoxAscent, fontBoundingBoxDescent } = ctx.measureText('Ag');
    const baseline = Math.round((lineHeight + fontBoundingBoxAscent - fontBoundingBoxDescent) / 2);
    return {
      color: style.color.match(/\d+/g).map(Number),
      maxLines: parseInt(style.webkitLineClamp), lineHeight, baseline, glyphs,
    };
  }

  const article = document.querySelector('#docs article');
  const label = document.querySelector('#docs header span');
  const style = getComputedStyle(label);
  return {
    x: article.offsetLeft, width: article.offsetWidth, centerY: article.offsetTop + article.offsetHeight / 2,
    gap: parseInt(getComputedStyle(article).gap),
    label: {
      x: label.offsetLeft + label.clientLeft + parseInt(style.paddingLeft), y: label.offsetTop,
      color: style.color.match(/\d+/g).map(Number),
    },
    title: await face(article.querySelector('h1')),
    description: await face(article.querySelector('p')),
  };
}

async function render() {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM });
  try {
    const page = await browser.newPage({ viewport: { width: 1200, height: 630 }, deviceScaleFactor: 1, offline: true });
    const template = pathToFileURL(join(__dirname, '../share.html')).href;
    await page.goto(template + '#home');
    await page.evaluate(() => document.fonts.ready);
    const home = await page.screenshot();
    await page.goto(template + '?title=&section=#docs');
    await page.evaluate(() => document.fonts.ready);
    const base = await page.evaluate(artwork, (await page.screenshot()).toString('base64'));
    const glyphs = await page.evaluate(atlas);
    await writeFile(join(__dirname, 'docs.rgb.gz'), gzipSync(Buffer.from(base, 'base64'), { level: 9 }));
    await writeFile(join(__dirname, 'glyphs.json.gz'), gzipSync(JSON.stringify(glyphs), { level: 9 }));
    await writeFile(join(__dirname, '../src/assets/share-home.png'), home);
  } finally {
    await browser.close();
  }
}

render();
