import { useEffect, useRef, useState } from 'react';
import type { WorkloadConfig, WorkloadMode } from './api';
import type { Engine } from './engine';
import { int } from './format';

type Running = Exclude<WorkloadMode, 'off'>;

const MODES: { id: Running; label: string; watch: string }[] = [
  {
    id: 'write',
    label: 'Random writes',
    watch: 'Keys land anywhere, so every table spans the whole key range and they all overlap.',
  },
  {
    id: 'sequential',
    label: 'Sequential',
    watch: 'Keys only ever go up, so tables line up side by side and never overlap.',
  },
  {
    id: 'mixed',
    label: 'Mixed',
    watch: 'Half reads, the rest writes and a few deletes. The shape of ordinary use.',
  },
  {
    id: 'read',
    label: 'Reads',
    watch: 'Half of these keys were never written. Watch the filters turn them away without a disk read.',
  },
  {
    id: 'churn',
    label: 'Overwrites',
    watch: 'The same few keys, written again and again. Every flush keeps another copy of them.',
  },
  {
    id: 'delete',
    label: 'Deletes',
    watch: 'A delete is a write. Tombstones (red) pile up, and only compaction can clear them.',
  },
];

// The slider is logarithmic: the difference between 10 and 20 a second matters
// as much as the one between 1,000 and 2,000.
const MIN_RATE = 5;
const MAX_RATE = 5000;
const toSlider = (rate: number) => Math.round((Math.log(rate / MIN_RATE) / Math.log(MAX_RATE / MIN_RATE)) * 100);
const fromSlider = (v: number) => {
  const r = MIN_RATE * Math.pow(MAX_RATE / MIN_RATE, v / 100);
  const stepSize = r < 50 ? 5 : r < 500 ? 25 : 250;
  return Math.max(MIN_RATE, Math.round(r / stepSize) * stepSize);
};

export function Workload({ engine, startSignal }: { engine: Engine; startSignal: number }) {
  const server = engine.state?.workload;
  const running = !!server && MODES.some((m) => m.id === server.mode);
  const [mode, setMode] = useState<Running>('write');
  const [rate, setRate] = useState(200);
  const [keys, setKeys] = useState(2000);
  const [pending, setPending] = useState(false);
  const seen = useRef('');

  // The server is the source of truth for what is running. Whenever its
  // configuration changes (this page started it, another tab did, or it was
  // already running when the page loaded) the controls follow.
  const serverKey = server ? `${server.mode}|${server.rate}|${server.keys}` : '';
  useEffect(() => {
    if (!server || serverKey === seen.current) return;
    seen.current = serverKey;
    if (MODES.some((m) => m.id === server.mode)) {
      setMode(server.mode as Running);
      setRate(server.rate);
      setKeys(server.keys);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [serverKey]);

  const send = async (cfg: WorkloadConfig) => {
    setPending(true);
    try {
      await engine.setWorkload(cfg);
    } finally {
      setPending(false);
    }
  };
  const config = (over: Partial<WorkloadConfig> = {}): WorkloadConfig => ({ mode, rate, keys, valueSize: 64, ...over });

  // The empty-state button on the stage starts the default workload.
  useEffect(() => {
    if (startSignal > 0) void send(config());
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [startSignal]);

  // While running, a change to any setting takes effect straight away. The
  // slider is debounced so dragging it does not restart the load at every step.
  const debounce = useRef(0);
  const change = (over: Partial<WorkloadConfig>, delay = 0) => {
    if (over.mode && over.mode !== 'off') setMode(over.mode);
    if (over.rate !== undefined) setRate(over.rate);
    if (over.keys !== undefined) setKeys(over.keys);
    if (!running) return;
    window.clearTimeout(debounce.current);
    debounce.current = window.setTimeout(() => void send(config(over)), delay);
  };

  const active = MODES.find((m) => m.id === mode) ?? MODES[0]!;
  const achieved = server?.achieved ?? 0;
  const writing = mode !== 'read';
  const behind = running && achieved > 0 && achieved < rate * 0.8;

  return (
    <section className="panel" aria-labelledby="wl-h">
      <div className="panel-head">
        <h2 id="wl-h">Workload</h2>
        <button
          className={running ? 'btn' : 'btn primary'}
          disabled={pending || !engine.state}
          onClick={() => void send(running ? config({ mode: 'off' }) : config())}
        >
          {running ? 'Stop' : 'Start'}
        </button>
      </div>

      <div className="modes" role="radiogroup" aria-label="Kind of load">
        {MODES.map((m) => (
          <button
            key={m.id}
            role="radio"
            aria-checked={m.id === mode}
            className={m.id === mode ? 'mode on' : 'mode'}
            onClick={() => change({ mode: m.id })}
          >
            {m.label}
          </button>
        ))}
      </div>
      <p className="hint">{active.watch}</p>

      <label className="field">
        <span className="field-label">
          Target rate <output>{int(rate)} / s</output>
        </span>
        <input
          type="range"
          min={0}
          max={100}
          value={toSlider(rate)}
          onChange={(e) => change({ rate: fromSlider(Number(e.target.value)) }, 250)}
        />
      </label>

      <label className="field row">
        <span className="field-label">Key space</span>
        <select value={keys} onChange={(e) => change({ keys: Number(e.target.value) })}>
          <option value={200}>200 keys</option>
          <option value={2000}>2,000 keys</option>
          <option value={20000}>20,000 keys</option>
          <option value={200000}>200,000 keys</option>
        </select>
      </label>

      {running && (
        <p className={behind ? 'readout behind' : 'readout'} role="status">
          <span className="readout-n">{int(achieved)} / s</span> achieved
          {behind && writing && engine.state?.sync && (
            <span className="readout-why"> Each write waits for the disk to confirm it. That wait is the durability contract.</span>
          )}
          {behind && !(writing && engine.state?.sync) && <span className="readout-why"> The store cannot go faster than this here.</span>}
        </p>
      )}
    </section>
  );
}
