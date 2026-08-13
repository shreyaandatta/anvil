# Anvil — landing page

Scroll story for the storage engine. Vite + three.js + Lenis, no framework, no backend.

```bash
npm install
npm run dev      # http://localhost:5180
npm run build    # static dist/, deploys anywhere
```

**Port 5180, not Vite's default 5173, and `strictPort` is on.** The Pulse wellness app is a
PWA that was dev-served on 5173, and a service worker is registered against that origin.
Service workers are scoped to an origin, not a project, so it intercepts navigations to
`localhost:5173` and serves Pulse's cached shell no matter which project Vite is running
there — a stale header and an otherwise blank page, since the JS it references is gone.
`strictPort` makes a clash fail loudly instead of quietly moving to another port.

To clear that service worker: DevTools → Application → Service Workers → Unregister, or
visit `chrome://serviceworker-internals`.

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

### Verified by reading pixels

A hidden tab throttles `requestAnimationFrame` to ~3fps, so watching it there proves
nothing. Forcing a synchronous render and calling `readPixels` does work, and the formation
shows up in the pixel statistics:

| Scroll progress | Canvas lit | Mean colour of lit pixels |
|---|---|---|
| 0.0 — scattered | 7.6% | `(13, 12, 13)` — near black, sparse dust |
| 0.35 — forming | 17.4% | `(60, 45, 40)` — warm, amber-leaning |
| 1.0 — formed | 33.6% | `(127, 137, 154)` — steel |

51,200 points in **one** draw call, `getError()` clean at every step. The endpoint reads
steel rather than amber because the deepest levels hold half the particles, which is the
shape being drawn.

## Three bugs this page had

Recorded because each one is the kind that looks like "the animation is broken" and is
actually something else.

- **`lenis/dist/lenis.css` was never imported.** Lenis documents it as required, and it was
  missing. `html { scroll-behavior: smooth }` was also fighting it — Lenis sets the scroll
  position every frame and the CSS property makes the browser animate toward each of those
  positions independently.
- **A temporal-dead-zone `ReferenceError` blanked the page.** `apply()` ran before
  `const dots` was initialized, which threw and aborted the rest of `boot()` — so the
  `IntersectionObserver` was never created and every chapter stayed at `opacity: 0`. The
  hidden state is now keyed off a `js-reveal` class that JS adds itself, so a failure
  leaves the copy readable instead of leaving a blank page.
- **Scroll position was read from the wrong place.** `window.scrollY` lags Lenis, and
  Lenis's own `scroll` event only fires for scrolls Lenis originated. The frame loop now
  samples `lenis.scroll` once per frame as the single source of truth.
