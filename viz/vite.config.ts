import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

// The build goes into the Go module, where cmd/anvil-viz embeds it. File names
// are fixed rather than hashed so a rebuild shows up in git as a change to two
// files instead of a delete and an add; the Go server sends no-cache instead.
export default defineConfig({
  plugins: [react()],
  server: {
    // 5181: one above the landing page, and well clear of Vite's default 5173,
    // where another project's service worker still answers. See web/README.md.
    port: 5181,
    strictPort: true,
    proxy: { '/api': { target: 'http://127.0.0.1:7077', changeOrigin: false } },
  },
  build: {
    outDir: '../internal/vizui/dist',
    emptyOutDir: true,
    rollupOptions: {
      output: {
        entryFileNames: 'assets/app.js',
        chunkFileNames: 'assets/[name].js',
        assetFileNames: 'assets/[name][extname]',
      },
    },
  },
});
