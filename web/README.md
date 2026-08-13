# Anvil — landing page

Scroll story for the storage engine. Vite + three.js + Lenis, no framework, no backend.

```bash
npm install
npm run dev      # http://localhost:5173
npm run build    # static dist/, deploys anywhere
```

## The hero

Scattered points settle into the levels of an LSM tree as you scroll. Every particle
carries two positions — a scattered one and a formed one — and the vertex shader mixes
between them by a scroll-driven uniform. One draw call, ~51k points, no image assets, so
it renders at the display's native resolution instead of decoding frames.

The formation is not decoration. The points land in horizontal bands: a small hot one at
the top for the memtable, then each level below wider, colder and more numerous. Colour
runs amber to steel because in an LSM tree the data really does get colder as it sinks.
Upper levels land first, since the memtable fills before anything is flushed beneath it.

Degrades in two steps: `prefers-reduced-motion` renders one static formed frame and skips
Lenis entirely, and a machine without WebGL gets a CSS gradient with no canvas.

## Note on verifying it

The WebGL hero cannot be checked in a headless or hidden browser tab: the browser
collapses the drawing buffer to 1x1 and suspends `requestAnimationFrame`, so nothing
renders regardless of whether the code is right. Run `npm run dev` and look at it.
