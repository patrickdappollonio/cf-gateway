export const buildInputs = [
  'build.mjs', 'config.mjs', 'src', 'share/card.mjs', 'share/docs.rgb.gz', 'share/glyphs.json.gz',
];

export function siteOrigin(value) {
  if (!/^https?:\/\/(?:[\w-]+(?:\.[\w-]+)*\.?|\[[\da-f:.]+\])(?::\d+)?\/?$/i.test(value) || !URL.canParse(value)) {
    throw new Error('Invalid site origin. Use an HTTP or HTTPS URL without a path.');
  }
  const url = new URL(value);
  if (url.port === '0') throw new Error('Invalid site origin port');
  return url.origin;
}
