import { defineConfig } from 'vite';

export default defineConfig({
  // Off Vite's default 5173 on purpose. The Pulse wellness app is a PWA that
  // was dev-served on that port, and its service worker is still registered
  // against http://localhost:5173 — it intercepts navigations there and serves
  // Pulse's cached shell no matter which project Vite is actually running.
  // strictPort so a clash fails loudly instead of silently sliding to another
  // port and leaving you looking at a stale tab.
  server: { port: 5180, strictPort: true },
  build: {
    // three is the only heavy dependency; splitting it keeps the entry chunk
    // small enough that the copy paints before the canvas is ready.
    rollupOptions: {
      output: {
        manualChunks: { three: ['three'] },
      },
    },
  },
});
