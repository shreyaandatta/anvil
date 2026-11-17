// Draws the scene onto a 2D canvas. Pure drawing: it reads the scene, eases a
// few positions, and reports whether anything is still moving.

import { bytes, int, tableLabel } from './format';
import { DYING_LIFE, FLUSH_LIFE, PROBE_LIFE, type Scene, type TableRow } from './scene';

export interface Hit {
  row: TableRow;
  y: number;
  h: number;
}

export interface Frame {
  animating: boolean;
  hits: Hit[];
  hidden: number;
}

const C = {
  ink: '#e8eaed',
  dim: '#a4acb6',
  faint: '#7a838e',
  line: 'rgba(255,255,255,0.10)',
  lineSoft: 'rgba(255,255,255,0.05)',
  hot: [255, 159, 61] as const,
  copper: [178, 112, 90] as const,
  steel: [86, 116, 160] as const,
  read: [127, 212, 224] as const,
  tomb: [229, 98, 106] as const,
};

const MONO = '11px ui-monospace, "SF Mono", SFMono-Regular, Menlo, Consolas, monospace';
const MONO_SMALL = '10px ui-monospace, "SF Mono", SFMono-Regular, Menlo, Consolas, monospace';

const rgba = (c: readonly [number, number, number], a: number) => `rgba(${c[0]},${c[1]},${c[2]},${a})`;
const lerp = (a: number, b: number, t: number) => a + (b - a) * t;
const clamp01 = (t: number) => (t < 0 ? 0 : t > 1 ? 1 : t);
const easeOut = (t: number) => 1 - Math.pow(1 - clamp01(t), 4);

/** Newest tables are hot, oldest are cold: amber, through copper, to steel. */
function heat(f: number): [number, number, number] {
  const [a, b, t] = f < 0.5 ? [C.hot, C.copper, f * 2] : [C.copper, C.steel, (f - 0.5) * 2];
  return [lerp(a[0], b[0], t), lerp(a[1], b[1], t), lerp(a[2], b[2], t)];
}

function clip(s: string, n: number): string {
  return s.length > n ? `${s.slice(0, n - 1)}…` : s;
}

export function draw(
  ctx: CanvasRenderingContext2D,
  scene: Scene,
  w: number,
  h: number,
  now: number,
  dt: number,
  hover: string | null,
  reducedMotion: boolean,
): Frame {
  ctx.clearRect(0, 0, w, h);

  const narrow = w < 560;
  const padL = narrow ? 70 : 96;
  const padR = narrow ? 12 : 66;
  const x0 = padL;
  const x1 = w - padR;
  const W = Math.max(40, x1 - x0);
  const X = (num: number) => x0 + scene.pos(num) * W;
  let animating = false;

  ctx.textBaseline = 'middle';
  ctx.lineCap = 'butt';

  // ------------------------------------------------------------ the log

  const walY = 22;
  const walH = 8;
  ctx.font = MONO;
  ctx.textAlign = 'right';
  ctx.fillStyle = C.dim;
  ctx.fillText('log', x0 - 14, walY - 3);
  ctx.fillStyle = C.faint;
  ctx.font = MONO_SMALL;
  ctx.fillText(bytes(scene.walBytes), x0 - 14, walY + 11);

  ctx.fillStyle = C.lineSoft;
  ctx.fillRect(x0, walY, W, walH);
  // The log holds what the memtable holds, plus a header per record, so it
  // fills at about the same pace and empties at the same moment.
  const walFrac = scene.memLimit > 0 ? clamp01(scene.walBytes / (scene.memLimit * 1.6)) : 0;
  if (walFrac > 0) {
    ctx.fillStyle = rgba(C.hot, 0.5);
    ctx.fillRect(x0, walY, W * walFrac, walH);
    const pulse = 1 - clamp01((now - scene.walPulse) / 260);
    if (pulse > 0 && !reducedMotion) {
      ctx.fillStyle = `rgba(255,236,210,${0.9 * pulse})`;
      ctx.fillRect(x0 + W * walFrac - 3, walY - 2, 3, walH + 4);
      animating = true;
    }
  }

  // ------------------------------------------------------------ memtable

  const memY = 58;
  const memH = narrow ? 56 : 68;
  const memFrac = scene.memLimit > 0 ? clamp01(scene.memBytes / scene.memLimit) : 0;

  ctx.textAlign = 'right';
  ctx.font = MONO;
  ctx.fillStyle = C.dim;
  ctx.fillText('memtable', x0 - 14, memY + 10);
  ctx.font = MONO_SMALL;
  ctx.fillStyle = C.faint;
  ctx.fillText(`${int(scene.mem.size)} keys`, x0 - 14, memY + 26);
  ctx.fillText(`${bytes(scene.memBytes)}`, x0 - 14, memY + 40);
  if (!narrow) ctx.fillText(`of ${bytes(scene.memLimit)}`, x0 - 14, memY + 54);

  ctx.fillStyle = 'rgba(255,255,255,0.025)';
  ctx.fillRect(x0, memY, W, memH);
  if (memFrac > 0) {
    const level = memY + memH - memFrac * memH;
    ctx.fillStyle = rgba(C.hot, 0.1);
    ctx.fillRect(x0, level, W, memY + memH - level);
    ctx.fillStyle = rgba(C.hot, memFrac > 0.85 ? 0.9 : 0.5);
    ctx.fillRect(x0, level, W, 1);
  }
  ctx.strokeStyle = C.line;
  ctx.lineWidth = 1;
  ctx.strokeRect(x0 + 0.5, memY + 0.5, W - 1, memH - 1);

  // One tick per buffered key, at its place in key order.
  const baseAlpha = scene.mem.size > 2500 ? 0.3 : scene.mem.size > 800 ? 0.45 : 0.62;
  const tTop = memY + 5;
  const tBot = memY + memH - 5;
  ctx.lineWidth = 1;
  ctx.beginPath();
  for (const t of scene.mem.values()) {
    if (t.del || now - t.born < 480) continue;
    const x = Math.round(X(t.num)) + 0.5;
    ctx.moveTo(x, tTop);
    ctx.lineTo(x, tBot);
  }
  ctx.strokeStyle = rgba(C.hot, baseAlpha);
  ctx.stroke();
  ctx.beginPath();
  for (const t of scene.mem.values()) {
    if (!t.del || now - t.born < 480) continue;
    const x = Math.round(X(t.num)) + 0.5;
    ctx.moveTo(x, tTop);
    ctx.lineTo(x, tBot);
  }
  ctx.strokeStyle = rgba(C.tomb, Math.min(1, baseAlpha + 0.25));
  ctx.stroke();
  // Fresh writes land bright and settle.
  for (const t of scene.mem.values()) {
    const age = now - t.born;
    if (age >= 480) continue;
    const k = reducedMotion ? 0 : 1 - age / 480;
    const x = Math.round(X(t.num)) + 0.5;
    const base = t.del ? C.tomb : C.hot;
    ctx.strokeStyle = `rgba(${lerp(base[0], 255, k)},${lerp(base[1], 240, k)},${lerp(base[2], 220, k)},${lerp(baseAlpha, 1, k)})`;
    ctx.lineWidth = 1 + k;
    ctx.beginPath();
    ctx.moveTo(x, tTop - 3 * k);
    ctx.lineTo(x, tBot + 3 * k);
    ctx.stroke();
    animating = true;
  }
  ctx.lineWidth = 1;

  // ------------------------------------------------------------ key axis

  const axisY = memY + memH + 18;
  ctx.fillStyle = C.line;
  ctx.fillRect(x0, axisY, W, 1);
  ctx.fillRect(x0, axisY - 3, 1, 7);
  ctx.fillRect(x1 - 1, axisY - 3, 1, 7);
  ctx.font = MONO_SMALL;
  ctx.fillStyle = C.faint;
  ctx.textAlign = 'right';
  ctx.fillText('key order', x0 - 14, axisY);
  const axis = scene.axis;
  if (axis) {
    ctx.textAlign = 'left';
    ctx.fillText(clip(axis.lo, narrow ? 12 : 22), x0, axisY + 13);
    ctx.textAlign = 'right';
    ctx.fillText(clip(axis.hi, narrow ? 12 : 22), x1, axisY + 13);
  }

  // ------------------------------------------------------------ tables

  const top = axisY + 46;
  const bottom = h - 22;
  const avail = Math.max(20, bottom - top);
  const rows = scene.tables;
  const n = rows.length;

  let rowH = 18;
  let gap = 4;
  let visible = n;
  if (n > 0) {
    const fit = avail / n;
    if (fit >= 22) {
      rowH = 18;
      gap = 4;
    } else if (fit >= 9) {
      gap = 3;
      rowH = Math.floor(fit) - gap;
    } else if (fit >= 4) {
      gap = 1;
      rowH = Math.floor(fit) - gap;
    } else {
      gap = 1;
      rowH = 3;
      visible = Math.max(1, Math.floor((avail - 16) / (rowH + gap)));
    }
  }
  const step = rowH + gap;
  const hidden = n - visible;
  const labelEvery = rowH >= 11 ? 1 : Math.ceil(13 / step);
  const k = reducedMotion ? 1 : 1 - Math.exp(-dt / 85);

  if (n > 0) {
    ctx.font = MONO_SMALL;
    ctx.textAlign = 'right';
    ctx.fillStyle = C.dim;
    ctx.fillText(n === 1 ? '1 table' : `${int(n)} tables`, x0 - 14, top - 14);
    ctx.textAlign = 'left';
    ctx.fillStyle = C.faint;
    const order = narrow ? 'newest on top' : 'on disk, newest on top. A read checks them in this order.';
    ctx.fillText(n === 1 ? 'on disk' : order, x0, top - 14);
  }

  const hits: Hit[] = [];
  const where = new Map<string, { y: number; h: number }>();

  for (let i = 0; i < visible; i++) {
    const r = rows[i]!;
    const target = top + i * step;
    if (!r.placed) {
      r.y = r.born > 0 && !reducedMotion ? target - step : target;
      r.placed = true;
    }
    if (Math.abs(target - r.y) > 0.4) {
      r.y += (target - r.y) * k;
      animating = true;
    } else {
      r.y = target;
    }

    let alpha = 0.86;
    let grow = 1;
    const age = now - r.born;
    if (r.born > 0 && age < 380 && !reducedMotion) {
      grow = easeOut(age / 380);
      alpha *= grow;
      animating = true;
    }
    if (r.dying) {
      const d = clamp01((now - r.dying) / DYING_LIFE);
      alpha *= 1 - d;
      grow *= 1 - d * 0.6;
      animating = true;
    }

    const y = r.y;
    const hh = Math.max(1, rowH * grow);
    const yy = y + (rowH - hh) / 2;
    where.set(r.name, { y: yy, h: hh });
    hits.push({ row: r, y, h: step });

    // A faint track across the whole axis, so the bar reads as a range of it.
    ctx.fillStyle = hover === r.name ? 'rgba(255,255,255,0.07)' : C.lineSoft;
    ctx.fillRect(x0, Math.round(y + rowH / 2), W, 1);

    const f = n > 1 ? i / (n - 1) : 0;
    const col = heat(f);
    const bx0 = X(r.lo);
    const bw = Math.max(4, X(r.hi) - bx0);
    ctx.fillStyle = rgba(col, alpha);
    roundRect(ctx, bx0, yy, bw, hh, Math.min(3, hh / 2));
    ctx.fill();

    // The share of this table that is tombstones.
    if (r.tombstones > 0 && r.entries > 0 && hh >= 4) {
      const th = hh >= 10 ? 2 : 1;
      ctx.fillStyle = rgba(C.tomb, alpha);
      ctx.fillRect(bx0, yy + hh - th, Math.max(2, bw * (r.tombstones / r.entries)), th);
    }

    const flash = 1 - clamp01((now - r.flash) / 420);
    if (r.flash > 0 && flash > 0 && !reducedMotion) {
      ctx.fillStyle = `rgba(255,255,255,${0.35 * flash})`;
      roundRect(ctx, bx0, yy, bw, hh, Math.min(3, hh / 2));
      ctx.fill();
      animating = true;
    }
    if (hover === r.name) {
      ctx.strokeStyle = 'rgba(255,255,255,0.75)';
      ctx.lineWidth = 1;
      roundRect(ctx, bx0 - 1.5, yy - 1.5, bw + 3, hh + 3, Math.min(4, hh / 2 + 1.5));
      ctx.stroke();
    }
    if (r.compacting) {
      ctx.save();
      ctx.strokeStyle = rgba(C.hot, 0.95);
      ctx.lineWidth = 1.5;
      ctx.setLineDash([5, 4]);
      ctx.lineDashOffset = reducedMotion ? 0 : -(now / 40) % 9;
      roundRect(ctx, bx0 - 2, yy - 2, bw + 4, hh + 4, 4);
      ctx.stroke();
      ctx.restore();
      animating = true;
    }

    if (i % labelEvery === 0 && !r.dying) {
      ctx.font = MONO_SMALL;
      ctx.fillStyle = hover === r.name ? C.ink : C.faint;
      ctx.textAlign = 'right';
      ctx.fillText(tableLabel(r.name), x0 - 14, y + rowH / 2);
      if (!narrow) {
        ctx.textAlign = 'left';
        ctx.fillText(bytes(r.bytes), x1 + 10, y + rowH / 2);
      }
    }
  }

  if (hidden > 0) {
    ctx.font = MONO_SMALL;
    ctx.fillStyle = C.faint;
    ctx.textAlign = 'center';
    ctx.fillText(`and ${int(hidden)} older tables below`, x0 + W / 2, h - 10);
  }

  // ------------------------------------------------------------ a flush, falling

  for (const f of scene.flushes) {
    const p = clamp01((now - f.t0) / FLUSH_LIFE);
    if (reducedMotion || f.ticks.length === 0) continue;
    const dest = where.get(f.table);
    const yB = dest ? dest.y : top;
    const hB = dest ? dest.h : rowH;
    const e = easeOut(p);
    const y = lerp(tTop, yB, e);
    const hh = lerp(tBot - tTop, hB, e);
    const stride = Math.max(1, Math.ceil(f.ticks.length / 700));
    ctx.beginPath();
    for (let i = 0; i < f.ticks.length; i += stride) {
      const x = Math.round(X(f.ticks[i]!.num)) + 0.5;
      ctx.moveTo(x, y);
      ctx.lineTo(x, y + hh);
    }
    ctx.strokeStyle = `rgba(255,214,160,${0.7 * (1 - p)})`;
    ctx.lineWidth = 1;
    ctx.stroke();
    animating = true;
  }

  // ------------------------------------------------------------ reads

  const floor = n > 0 ? Math.min(bottom + 6, top + visible * step + 4) : top + 4;
  for (const pr of scene.probes) {
    const age = now - pr.t0;
    if (age >= PROBE_LIFE) continue;
    animating = true;
    const x = Math.round(X(pr.num)) + 0.5;
    const fade = age < 520 ? 1 : 1 - (age - 520) / (PROBE_LIFE - 520);

    let yEnd: number;
    const answered = where.get(pr.end);
    if (pr.end === 'memtable') yEnd = memY + memH / 2;
    else if (answered) yEnd = answered.y + answered.h / 2;
    else yEnd = floor;

    const head = reducedMotion ? yEnd : lerp(memY, yEnd, easeOut(age / 240));
    ctx.strokeStyle = rgba(C.read, 0.55 * fade);
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.moveTo(x, memY);
    ctx.lineTo(x, head);
    ctx.stroke();

    for (const m of pr.marks) {
      const at = where.get(m.table);
      if (!at) continue;
      const my = at.y + at.h / 2;
      if (my > head) continue;
      if (m.kind === 'reject') {
        // The filter said no. The read moves on without touching the disk.
        if (at.h < 6) {
          ctx.fillStyle = rgba(C.read, 0.8 * fade);
          ctx.fillRect(x - 1.5, my - 0.5, 3, 1);
        } else {
          ctx.strokeStyle = rgba(C.read, 0.9 * fade);
          ctx.lineWidth = 1.2;
          ctx.beginPath();
          ctx.moveTo(x - 2.5, my - 2.5);
          ctx.lineTo(x + 2.5, my + 2.5);
          ctx.moveTo(x + 2.5, my - 2.5);
          ctx.lineTo(x - 2.5, my + 2.5);
          ctx.stroke();
        }
      } else {
        // The filter said maybe and was wrong: a block was read for nothing.
        ctx.strokeStyle = rgba(C.hot, fade);
        ctx.lineWidth = 1.5;
        ctx.beginPath();
        ctx.arc(x, my, 3.5, 0, Math.PI * 2);
        ctx.stroke();
      }
    }

    if (head >= yEnd - 0.5) {
      if (pr.end === 'miss' || (!answered && pr.end !== 'memtable')) {
        ctx.strokeStyle = rgba(C.read, 0.6 * fade);
        ctx.lineWidth = 1;
        ctx.beginPath();
        ctx.arc(x, yEnd + 3, 2.5, 0, Math.PI * 2);
        ctx.stroke();
      } else {
        const c = pr.tombstone ? C.tomb : C.read;
        ctx.fillStyle = rgba(c, fade);
        ctx.beginPath();
        ctx.arc(x, yEnd, 3.2, 0, Math.PI * 2);
        ctx.fill();
        const ring = clamp01((age - 200) / 420);
        if (ring > 0 && ring < 1 && !reducedMotion) {
          ctx.strokeStyle = rgba(c, 0.7 * (1 - ring));
          ctx.lineWidth = 1;
          ctx.beginPath();
          ctx.arc(x, yEnd, 3.2 + ring * 7, 0, Math.PI * 2);
          ctx.stroke();
        }
      }
    }
  }

  return { animating, hits, hidden };
}

function roundRect(ctx: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number): void {
  const rr = Math.max(0, Math.min(r, w / 2, h / 2));
  ctx.beginPath();
  ctx.moveTo(x + rr, y);
  ctx.lineTo(x + w - rr, y);
  ctx.arcTo(x + w, y, x + w, y + rr, rr);
  ctx.lineTo(x + w, y + h - rr);
  ctx.arcTo(x + w, y + h, x + w - rr, y + h, rr);
  ctx.lineTo(x + rr, y + h);
  ctx.arcTo(x, y + h, x, y + h - rr, rr);
  ctx.lineTo(x, y + rr);
  ctx.arcTo(x, y, x + rr, y, rr);
  ctx.closePath();
}
