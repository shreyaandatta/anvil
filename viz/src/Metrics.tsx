import { HISTORY, type Engine, type Sample } from './engine';
import { bytes, int, percent, rate, ratio } from './format';

function Spark({ values, tone }: { values: number[]; tone: 'hot' | 'read' | 'steel' }) {
  const W = 88;
  const H = 22;
  const finite = values.filter(Number.isFinite);
  if (finite.length < 2) return <svg className="spark" width={W} height={H} aria-hidden="true" />;
  const max = Math.max(...finite);
  const min = Math.min(0, ...finite);
  const span = max - min || 1;
  // Right-aligned: the newest sample is always at the right edge.
  const offset = HISTORY - values.length;
  let d = '';
  let pen = false;
  values.forEach((v, i) => {
    if (!Number.isFinite(v)) {
      pen = false;
      return;
    }
    const x = ((i + offset) / (HISTORY - 1)) * W;
    const y = H - 2 - ((v - min) / span) * (H - 4);
    d += `${pen ? 'L' : 'M'}${x.toFixed(1)},${y.toFixed(1)}`;
    pen = true;
  });
  return (
    <svg className={`spark ${tone}`} width={W} height={H} viewBox={`0 0 ${W} ${H}`} aria-hidden="true">
      <path d={d} fill="none" strokeWidth="1.25" strokeLinejoin="round" strokeLinecap="round" />
    </svg>
  );
}

function lastFinite(h: Sample[], k: keyof Sample): number {
  for (let i = h.length - 1; i >= 0 && i >= h.length - 6; i--) {
    const v = h[i]![k];
    if (Number.isFinite(v)) return v;
  }
  return NaN;
}

export function Metrics({ engine }: { engine: Engine }) {
  const { state: st, history: h } = engine;
  const series = (k: keyof Sample) => h.map((s) => s[k]);
  const now = h[h.length - 1];

  const rows: { label: string; value: string; note: string; spark?: React.ReactNode }[] = [
    {
      label: 'Writes',
      value: now ? `${rate(now.writes)} / s` : '–',
      note: 'Puts and deletes appended to the log.',
      spark: <Spark values={series('writes')} tone="hot" />,
    },
    {
      label: 'Reads',
      value: now ? `${rate(now.reads)} / s` : '–',
      note: 'Gets, found or not.',
      spark: <Spark values={series('reads')} tone="read" />,
    },
    {
      label: 'Tables skipped',
      value: percent(lastFinite(h, 'skipped')),
      note: 'Of the tables a read reached, the share a Bloom filter ruled out without a disk read.',
      spark: <Spark values={series('skipped')} tone="read" />,
    },
    {
      label: 'Block reads per get',
      value: Number.isFinite(lastFinite(h, 'blockReads')) ? lastFinite(h, 'blockReads').toFixed(2) : '–',
      note: 'How many times a read went to disk. Without filters it would be one per table.',
      spark: <Spark values={series('blockReads')} tone="read" />,
    },
    {
      label: 'Tables on disk',
      value: st ? int(st.tables.length) : '–',
      note: st ? `${bytes(st.sstBytes)} in total.` : '',
      spark: <Spark values={series('tables')} tone="steel" />,
    },
    {
      label: 'Write amplification',
      value: ratio(lastFinite(h, 'writeAmp')),
      note: 'Bytes written to disk for each byte you asked to store: once in the log, once in a table.',
      spark: <Spark values={series('writeAmp')} tone="hot" />,
    },
    {
      label: 'Space amplification',
      value: ratio(lastFinite(h, 'spaceAmp')),
      note: 'Bytes on disk for each byte of live data. Old versions and tombstones push it up.',
      spark: <Spark values={series('spaceAmp')} tone="steel" />,
    },
    {
      label: 'Live keys',
      value: st ? (st.liveKeys >= 0 ? int(st.liveKeys) : 'too many to count live') : '–',
      note: st && st.liveKeys >= 0 ? `${bytes(st.liveBytes)} of keys and values.` : '',
    },
  ];

  return (
    <section className="panel" aria-labelledby="num-h">
      <div className="panel-head">
        <h2 id="num-h">Numbers</h2>
        <span className="panel-sub">last minute</span>
      </div>
      <dl className="metrics">
        {rows.map((r) => (
          <div className="metric" key={r.label} title={r.note}>
            <dt>{r.label}</dt>
            <dd>
              {r.spark}
              <span className="metric-v">{r.value}</span>
            </dd>
          </div>
        ))}
      </dl>
    </section>
  );
}
