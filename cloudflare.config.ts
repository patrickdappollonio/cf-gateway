import { defineConfig } from 'cf/config';

export default defineConfig({
  worker: {
    name: 'cf-gateway',
    compatibilityDate: '2026-12-30',
    workersDev: false,
    previewUrls: false,
    domains: [
      { hostname: 'cf-gateway.dev', production: true, previews: false },
      { hostname: 'previews.cf-gateway.dev', production: false, previews: true },
    ],
    assets: {
      htmlHandling: 'auto-trailing-slash',
      notFoundHandling: '404-page',
    },
  },
});
