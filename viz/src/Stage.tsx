import { useEffect, useRef, useState } from 'react';
import type { Engine } from './engine';
import { bytes, int, tableLabel } from './format';
import { draw, type Hit } from './render';
import type { TableRow } from './scene';

interface Tip {
  row: TableRow;
  x: number;
  y: number;
}

export function Stage({ engine, onStart }: { engine: Engine; onStart: () => void }) {
  const { scene, state } = engine;
  const wrap = useRef<HTMLDivElement>(null);
  const canvas = useRef<HTMLCanvasElement>(null);
  const hits = useRef<Hit[]>([]);
  const hover = useRef<string | null>(null);
  const [tip, setTip] = useState<Tip | null>(null);
  const [empty, setEmpty] = useState(true);

  useEffect(() => {
    const cv = canvas.current!;
    const box = wrap.current!;
    const ctx = cv.getContext('2d')!;
    const reduced = window.matchMedia('(prefers-reduced-motion: reduce)');
    let w = 0;
    let h = 0;
    let raf = 0;
    let last = performance.now();
    let moving = true;
    let wasEmpty = true;

    const resize = () => {
      const r = box.getBoundingClientRect();
      const dpr = Math.min(window.devicePixelRatio || 1, 2);
      w = Math.max(1, Math.floor(r.width));
      h = Math.max(1, Math.floor(r.height));
      cv.width = Math.floor(w * dpr);
      cv.height = Math.floor(h * dpr);
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      scene.dirty = true;
    };
    const ro = new ResizeObserver(resize);
    ro.observe(box);
    resize();

    const frame = (now: number) => {
      const dt = Math.min(100, now - last);
      last = now;
      const live = scene.prune(now);
      // Idle frames cost nothing: draw only when something changed or moves.
      if (scene.dirty || moving || live) {
        scene.dirty = false;
        const f = draw(ctx, scene, w, h, now, dt, hover.current, reduced.matches);
        hits.current = f.hits;
        moving = f.animating;
      }
      if (scene.isEmpty !== wasEmpty) {
        wasEmpty = scene.isEmpty;
        setEmpty(wasEmpty);
      }
      raf = requestAnimationFrame(frame);
    };
    raf = requestAnimationFrame(frame);
    return () => {
      cancelAnimationFrame(raf);
      ro.disconnect();
    };
  }, [scene]);

  const onMove = (e: React.PointerEvent) => {
    const r = wrap.current!.getBoundingClientRect();
    const x = e.clientX - r.left;
    const y = e.clientY - r.top;
    const hit = hits.current.find((t) => y >= t.y && y < t.y + t.h);
    const name = hit && !hit.row.dying ? hit.row.name : null;
    if (name !== hover.current) {
      hover.current = name;
      scene.dirty = true;
    }
    setTip(hit && name ? { row: hit.row, x: Math.min(x + 14, r.width - 236), y: Math.min(y + 14, r.height - 118) } : null);
  };
  const onLeave = () => {
    if (hover.current) {
      hover.current = null;
      scene.dirty = true;
    }
    setTip(null);
  };

  const tables = state?.tables.length ?? 0;
  return (
    <section className="stage" aria-label="The store, live">
      <div className="stage-canvas" ref={wrap} onPointerMove={onMove} onPointerLeave={onLeave}>
        <canvas ref={canvas} aria-hidden="true" />
        {empty && state && (
          <div className="stage-empty">
            <h2>Nothing has been written yet</h2>
            <p>
              Writes land in the log, then the memtable. When the memtable is full it is written out as a sorted,
              immutable table and the log is emptied. Start a workload and watch it happen.
            </p>
            <button className="btn primary" onClick={onStart}>
              Start writing
            </button>
          </div>
        )}
        {tip && (
          <div className="tip" style={{ left: Math.max(8, tip.x), top: Math.max(8, tip.y) }} role="status">
            <strong>{tableLabel(tip.row.name)}.sst</strong>
            <dl>
              <dt>Size</dt>
              <dd>{bytes(tip.row.bytes)}</dd>
              <dt>Entries</dt>
              <dd>
                {int(tip.row.entries)}
                {tip.row.tombstones > 0 && <span className="tomb"> · {int(tip.row.tombstones)} tombstones</span>}
              </dd>
              <dt>Keys</dt>
              <dd className="range">
                {tip.row.first} … {tip.row.last}
              </dd>
            </dl>
          </div>
        )}
      </div>
      <ul className="legend" aria-label="Legend">
        <li>
          <i className="k k-put" /> buffered key
        </li>
        <li>
          <i className="k k-tomb" /> tombstone
        </li>
        <li>
          <i className="k k-table" /> table, spanning its key range
        </li>
        <li>
          <i className="k k-read" /> read
        </li>
        <li>
          <i className="k k-reject">×</i> filter said no
        </li>
        <li>
          <i className="k k-fp" /> filter was wrong
        </li>
      </ul>
      <p className="sr-only" aria-live="polite">
        {state
          ? `Memtable holds ${int(state.memKeys)} keys, ${bytes(state.memBytes)} of ${bytes(state.memLimit)}. ${int(tables)} tables on disk.`
          : 'Connecting to the engine.'}
      </p>
    </section>
  );
}
