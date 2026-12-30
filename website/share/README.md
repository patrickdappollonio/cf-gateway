# Social artwork

Open [the template](../share.html#home) in Chromium to preview the homepage.
[The docs preview](../share.html?title=Define+a+route&description=Configure+HTTPRoute+and+TCPRoute+for+Cloudflare+Tunnel.&section=Documentation#docs)
accepts URL-encoded plain text in `title`, `description` and `section`. Without
a title parameter, `#docs` shows the generic documentation card.

To refresh the assets, run `node website/share/render.cjs` from the repository
root with Playwright and its Chromium browser installed. For a separate
Playwright installation, set `NODE_PATH` to its `node_modules` directory.
Set `CHROMIUM` to select another local Chromium executable. The script
captures the 1200 × 630 homepage PNG and the inputs below. Only artwork
refreshes use the browser. Glyph rasterization can vary across systems.

- `docs.rgb.gz` holds the documentation background as opaque RGB bytes in
  row order, starting at the top left.
- `glyphs.json.gz` holds the layout and rasterized [Instrument Sans](../src/assets/OFL-Instrument-Sans.txt)
  title and description faces. Each glyph has a base64-encoded 8-bit alpha
  mask in row order, offsets relative to the pen and baseline, and a horizontal
  advance including letter spacing. Each face gives its baseline relative
  to the top of a line. The section label uses the description face at the
  label coordinates in its own color.
