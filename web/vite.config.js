import { defineConfig } from 'vite';

export default defineConfig({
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
