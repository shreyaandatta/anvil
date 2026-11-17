# Anvil — live engine view

The front end of `cmd/anvil-viz`. React, TypeScript and a 2D canvas, built with Vite.

You do not need any of this to run the visualizer. The built bundle is committed in
`internal/vizui/dist` and embedded in the Go binary:

```bash
go run ./cmd/anvil-viz          # from the repository root, then open http://127.0.0.1:7077
```

## Working on it

```bash
go run ./cmd/anvil-viz          # the engine and API, on :7077
cd viz && npm install
npm run dev                     # http://localhost:5181, proxies /api to :7077, hot reload
npm run build                   # typecheck, then write the bundle into internal/vizui/dist
```

**Commit `internal/vizui/dist` after a build.** `go build` embeds whatever is in that
folder and never runs Vite, so a change here that is not rebuilt and committed does not
reach anyone who runs the Go command. File names in the bundle are fixed rather than hashed,
so a rebuild shows up as a change to two files.

Port 5181 is one above the landing page's 5180, and both stay off Vite's default 5173,
where another project's service worker still answers. See `web/README.md`.

## How it is put together

| File | Job |
|---|---|
| `src/api.ts` | Types for the server's JSON, and one function per endpoint |
| `src/scene.ts` | The model the canvas draws: memtable keys, tables, reads in flight, the log of what happened |
| `src/render.ts` | Draws a scene. Pure drawing: no React, no fetches |
| `src/engine.ts` | Connects them: the event stream, a half-second poll of `/api/state`, and the actions |
| `src/Stage.tsx` | The canvas, its animation loop, hover and the empty state |
| `src/Workload.tsx`, `TryIt.tsx`, `StoreControls.tsx`, `Metrics.tsx`, `EventLog.tsx` | The panels |

**Events arrive thousands of times a second, so they never touch React state.** They
update `Scene`, a plain mutable object, and the canvas redraws from it on the next frame.
It draws only when something changed or is still moving, so an idle page costs nothing.
React reads the scene on slow timers for the panels.

**The server is the source of truth for the table list.** Events say a table was created
the moment it happens, which is what makes the animation feel live, but only the engine
knows the true order. The poll corrects the picture against it every half second. When the
engine reports dropped events, the next poll takes the memtable from the server too, so a
lossy stream cannot leave the picture wrong for long.

**Keys are placed on the axis by the characters actually seen** at each position, not as
raw bytes. Raw bytes would squeeze `k000000`..`k999999` into a sliver, since digits use ten
of 256 possible values. Order is always preserved.

Reads are drawn up to a readable number at a time; past that they are counted in the
numbers but not drawn. A read you ask for by hand is always drawn.

## Design

The landing page's palette, tuned for a tool: near-black steel, amber for writes and the
primary action, cyan for reads, red for tombstones. Tables shade from amber to steel by age,
because in an LSM tree the data really does get colder as it sinks. One sans family for the
interface and a monospace for keys, sizes and numbers. Motion only ever shows something the
engine did, and `prefers-reduced-motion` turns it off.
