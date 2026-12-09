import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import { viteSingleFile } from 'vite-plugin-singlefile';
import path from 'node:path';

// Single self-contained file: CLIProxyAPI serves it as static/management.html.
export default defineConfig({
  base: './',
  plugins: [react(), viteSingleFile({ removeViteModuleLoader: true })],
  define: { __APP_VERSION__: JSON.stringify('prox-0.1.0') },
  resolve: {
    alias: {
      '@': path.resolve(import.meta.dirname, 'src/core'),
      '~': path.resolve(import.meta.dirname, 'src/app'),
    },
  },
  server: {
    proxy: { '/v8': 'http://127.0.0.1:8317', '/v0': 'http://127.0.0.1:8317' },
  },
  build: { target: 'es2020', outDir: 'dist', assetsInlineLimit: 100000000, cssCodeSplit: false },
});
